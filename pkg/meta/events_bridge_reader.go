//go:build !noredis
// +build !noredis

/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package meta

import (
	"context"
	"encoding/json"
	"net"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/pkg/errors"
	"github.com/redis/go-redis/v9"
)

// runReader is the single reader goroutine of the bridge (D-01): it preloads
// the newest retained entries into a fresh ring, then tails the stream with
// XREAD BLOCK, appending every entry to the ring and waking the subscribers.
// It never blocks on a subscriber (I1) and survives Redis errors (D-20): it
// retries with a 1s→30s backoff, resuming from the last id of the ring
// without a new preload. An idle window (isQuietXRead) is not an error: it is
// counted as a liveness tick (D3) and resets the backoff before the next
// poll. A cancelled context (unsubscribe of the last subscription or Close)
// ends the loop quietly (D2). The preload outcome is recorded on the run
// before started closes; on failure the goroutine exits (the registering
// subscriber reports it). Only the reader appends to the ring.
func (b *EventsBridge) runReader(ctx context.Context, run *eventsReaderRun) {
	defer close(run.done)

	last, err := b.preload(ctx)
	b.mu.Lock()
	run.err = err
	run.resolved = true
	b.mu.Unlock()
	close(run.started)
	if err != nil {
		// No URL, no stream name, no error detail (I8); the registrant maps
		// the failure to the "events: stream unavailable" status.
		loggerEvents.Warn("events bridge: preload failed")
		return
	}
	loggerEvents.Info("events bridge: reader started")

	backoff := eventsReaderMinBackoff
	for {
		res, err := b.rdb.XRead(ctx, &redis.XReadArgs{
			Streams: []string{b.stream, last},
			Count:   int64(b.ringCap()),
			Block:   b.xReadBlock,
		}).Result()
		if err != nil && !isQuietXRead(err) {
			// A graceful cancellation of the blocking XREAD is not a failure
			// (fix-events-bridge-reader-live-tail, D2): it is what closing the
			// last subscription or Close does to a blocked read — the stage
			// diagnostics of 01.12 found every normal bridge shutdown logging
			// this cancel artifact as a "reader error". Exit quietly instead.
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				loggerEvents.Debug("events bridge: reader stopped")
				return
			}
			b.metrics.readerErrors.Inc()
			// No URL, no stream name, no error detail (I8): the address of a
			// dial failure or a stream name must not reach the log.
			loggerEvents.Warn("events bridge: reader error")
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, eventsReaderMaxBackoff)
			continue
		}
		if err != nil {
			// Quiet cycle (isQuietXRead): no data within the block window. Not
			// a failure — no warning; the backoff resets below and the loop
			// re-polls from the same id. The window is counted (D3): the
			// counter is the liveness signal of the reader loop.
			b.metrics.readerIdleWindows.Inc()
			loggerEvents.Debug("events bridge: reader idle window")
		}
		backoff = eventsReaderMinBackoff
		if len(res) > 0 {
			ring := b.currentRing()
			for _, xs := range res {
				for i := range xs.Messages {
					rec := b.decode(&xs.Messages[i])
					rec.seq = ring.nextSeq()
					ring.Append(rec)
					last = rec.id
					b.metrics.streamEntries.Inc()
				}
			}
			b.fanout()
		}
	}
}

// isQuietXRead reports whether the error of the reader's blocking XREAD means
// "no data within the block window" rather than a Redis failure (a dial
// refusal, a connection reset and the like stay reader errors). redis.Nil is
// the regular empty answer. A read timeout of this one command is the same
// benign outcome: the go-redis fork of this build pins the command's read
// timeout to the block window (prOOrc/go-redis stream_commands.go,
// cmd.setReadTimeout(a.Block)), and the live verification of
// add-meta-events-bridge §6 showed an idle stream answering with that read's
// i/o timeout instead of redis.Nil — the same benign error class the outbox
// relay already lives with across its ticker retries (redis_outbox.go
// pollAndPublish).
func isQuietXRead(err error) bool {
	if errors.Is(err, redis.Nil) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// preload fills a fresh ring with the newest retained entries of the stream
// (XREVRANGE + - COUNT ringSize, D-04) in stream order and returns the id of
// the newest entry for the following XREAD — or "0-0" when the stream is
// empty.
func (b *EventsBridge) preload(ctx context.Context) (string, error) {
	msgs, err := b.rdb.XRevRangeN(ctx, b.stream, "+", "-", int64(b.ringCap())).Result()
	if err != nil {
		return "", errors.Wrap(err, "events bridge: preload")
	}
	ring := newEventsRing(b.ringCap())
	for i := len(msgs) - 1; i >= 0; i-- { // oldest first, so seq grows with the stream order
		rec := b.decode(&msgs[i])
		rec.seq = ring.nextSeq()
		ring.Append(rec)
		b.metrics.streamEntries.Inc()
	}
	b.ring.Store(ring)
	if len(msgs) == 0 {
		return eventsCursorWindowStart, nil
	}
	return msgs[0].ID, nil
}

// fanout drops one token into every subscriber's wake channel. The send is
// non-blocking: a subscriber that has not drained its token yet is still
// holding the "there is work" signal, so nobody is ever waited on (I1).
func (b *EventsBridge) fanout() {
	for _, s := range *b.subs.Load() {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// volumeEventPath rebases a writer-relative outbox path onto volume-absolute
// coordinates (fix-events-volume-coordinates): subdir is the writer's engine
// root as published in the event (canonical form, may be empty for a
// volume-root writer). Empty paths stay empty — the "Unresolvable path yields
// empty path" contract of domain-outbox must survive the rebase. path.Clean
// tolerates every legacy form of subdir ("", "a/b", "/a/b", "/").
func volumeEventPath(subdir, p string) string {
	if p == "" || subdir == "" {
		return p
	}
	return path.Clean("/" + subdir + p)
}

// decode converts one stream entry into a ring record. An entry without a
// string "data" field or with an undecodable payload yields a record with
// ev == nil (malformed): the slot is still occupied, so cursors keep moving
// (D-12). Filter-reason counters are incremented by the subscriber's filter,
// not here.
func (b *EventsBridge) decode(msg *redis.XMessage) *eventsRecord {
	rec := &eventsRecord{
		id:  msg.ID,
		typ: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN,
	}
	rec.ms, rec.sid, _ = parseStreamID(msg.ID)

	raw, ok := msg.Values["data"].(string)
	if !ok {
		return rec
	}
	var ev JuiceFsEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		return rec
	}
	rec.volume = ev.Volume
	rec.typ = watchEventTypeOf(ev.Type)
	rec.path = volumeEventPath(ev.Subdir, ev.Path)
	rec.oldPath = volumeEventPath(ev.Subdir, ev.OldPath)
	tmpl := watchEventFromJuiceFs(&ev, rec.typ)
	// The frame template carries volume-absolute paths, not raw writer paths:
	// every subscriber-visible frame is built from rec coordinates, even for
	// classes that keep the template fields (fix-events-volume-coordinates).
	tmpl.Path, tmpl.OldPath = rec.path, rec.oldPath
	rec.ev = tmpl
	return rec
}

// watchEventTypeOf maps the outbox event type onto the WatchEventType enum
// (mapping of add-watch-events-rpc); an unknown type maps to UNKNOWN.
func watchEventTypeOf(t EventType) pb.WatchEventType {
	switch t {
	case FileCreated:
		return pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED
	case DirCreated:
		return pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED
	case FileDeleted:
		return pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED
	case DirDeleted:
		return pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED
	case FileMoved:
		return pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED
	case DirMoved:
		return pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED
	case FileWritten:
		return pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN
	default:
		return pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN
	}
}

// watchEventFromJuiceFs builds the pb template carried by the record; the
// subscriber filter copies and adjusts it per session.
func watchEventFromJuiceFs(ev *JuiceFsEvent, typ pb.WatchEventType) *pb.WatchEvent {
	var xattrs map[string][]byte
	if len(ev.Xattrs) > 0 {
		xattrs = make(map[string][]byte, len(ev.Xattrs))
		for k, v := range ev.Xattrs {
			xattrs[k] = []byte(v)
		}
	}
	return &pb.WatchEvent{
		Type:    typ,
		Inode:   uint64(ev.Inode),
		Parent:  uint64(ev.Parent),
		Name:    ev.Name,
		Path:    ev.Path,
		OldPath: ev.OldPath,
		Size:    ev.Size,
		MtimeNs: ev.Mtime, // Unix nanoseconds carried over unchanged
		Mode:    uint32(ev.Mode),
		Uuid:    ev.Uuid,
		Xattrs:  xattrs,
	}
}

// parseStreamID parses a canonical Redis stream id "<ms>-<seq>": exactly one
// dash and two decimal parts.
func parseStreamID(id string) (uint64, uint64, bool) {
	msStr, seqStr, ok := strings.Cut(id, "-")
	if !ok || msStr == "" || seqStr == "" || strings.Contains(seqStr, "-") {
		return 0, 0, false
	}
	ms, err := strconv.ParseUint(msStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	sid, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return ms, sid, true
}

// sleepCtx waits for d; it returns false when ctx is done first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
