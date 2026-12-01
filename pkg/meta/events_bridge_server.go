//go:build !noredis
// +build !noredis

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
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
	"errors"
	"sync"
	"time"

	kmpb "github.com/juicedata/juicefs/pkg/meta/keymanager_pb"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/oidc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// eventsStreamRegistry tracks the live WatchEvents subscription of every
// proxy session (I10): a newer stream of the same session supersedes the
// older one instead of waiting for a half-open TCP timeout to free the slot
// (D-16). A superseded stream removes itself on exit only while it is still
// the registered one, so it never drops its successor's entry.
type eventsStreamRegistry struct {
	mu   sync.Mutex
	live map[uint64]*eventsSubscriber // proxy session id → current subscriber
}

func newEventsStreamRegistry() *eventsStreamRegistry {
	return &eventsStreamRegistry{live: make(map[uint64]*eventsSubscriber)}
}

// get returns the session's current subscriber, if any.
func (r *eventsStreamRegistry) get(sessionID uint64) *eventsSubscriber {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live[sessionID]
}

// take installs sub as the session's current subscriber and returns the
// previous one (nil — there was none).
func (r *eventsStreamRegistry) take(sessionID uint64, sub *eventsSubscriber) *eventsSubscriber {
	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.live[sessionID]
	r.live[sessionID] = sub
	return prev
}

// remove forgets sub, but only while it is still the session's registered
// subscriber.
func (r *eventsStreamRegistry) remove(sessionID uint64, sub *eventsSubscriber) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live[sessionID] == sub {
		delete(r.live, sessionID)
	}
}

// subscriptionCount returns the number of registered subscriptions (the
// length of the copy-on-write slice; lock-free read).
func (b *EventsBridge) subscriptionCount() int {
	return len(*b.subs.Load())
}

// eventsSubtreeRoot converts the session's volume-absolute root (rootPath:
// "/" or "/a/b") into the subtreeRel form: "" is the volume root.
func eventsSubtreeRoot(rootPath string) string {
	if rootPath == "/" {
		return ""
	}
	return rootPath
}

// eventsFilterFunc builds the per-record filter of one subscription: the
// classification of events_bridge_filter.go plus the reason counters. The
// visibility callback binds the shared predicate (pathsVisibleByAuthz) to the
// stream context and the subscriber's user; a predicate error is the
// fail-closed nil map (D-15). Filtering runs in the subscriber's goroutine
// (D-09): a slow authz client delays only this stream, and no authz call ever
// happens under the bridge lock (I7).
func (s *MetaProxyServer) eventsFilterFunc(b *EventsBridge, ctx context.Context, userID, root string) func(*eventsRecord) *pb.WatchEvent {
	return func(rec *eventsRecord) *pb.WatchEvent {
		ev, reason := classifyEventsRecord(rec, b.volume, root, func(paths []string) map[string]bool {
			vis, err := s.pathsVisibleByAuthz(ctx, userID, paths)
			if err != nil {
				return nil
			}
			return vis
		})
		if ev == nil {
			b.metrics.filtered.WithLabelValues(reason).Inc()
			return nil
		}
		return ev
	}
}

// classifyCursor classifies the resume cursor against the ring only — no
// XRANGE round trip (D-05): empty — from the tail; "0-0" — from the start of
// the retained window; a record still held by the ring — resume after it;
// older than the oldest record, or an empty ring — expired; unparseable,
// absent from the stream's id range, or ahead of the tail — invalid.
func (b *EventsBridge) classifyCursor(c []byte) (cursorVerdict, *eventsRecord) {
	ring := b.currentRing()
	switch {
	case len(c) == 0:
		return cursorOK, ring.Newest()
	case string(c) == eventsCursorWindowStart:
		return cursorOK, nil // from the start of the window
	}
	ms, sid, ok := parseStreamID(string(c))
	if !ok {
		return cursorInvalid, nil
	}
	newest := ring.Newest()
	if newest == nil {
		return cursorExpired, nil // the stream holds nothing to replay
	}
	if ms > newest.ms || (ms == newest.ms && sid > newest.sid) {
		return cursorInvalid, nil // ahead of the tail
	}
	if rec, ok := ring.Find(ms, sid); ok {
		return cursorOK, rec
	}
	if lessThanOldest(ring, ms, sid) {
		return cursorExpired, nil
	}
	return cursorInvalid, nil // inside the id range, but such a record never existed
}

// checkLag drops the subscription when it cannot realistically catch up
// (D-06): its next record is already overwritten in the ring, or the live
// backlog grew beyond maxLag records. The client reconnects with its cursor
// while the data is still retained.
func (b *EventsBridge) checkLag(s *eventsSubscriber, head uint64) error {
	if s.next+uint64(b.ringCap()) < head { // the needed record is already overwritten
		return ErrEventsSlowConsumer
	}
	if head-max(s.next, s.target) > uint64(b.maxLag) { // live lag
		return ErrEventsSlowConsumer
	}
	return nil
}

// pump considers up to BatchSize ring records for the subscription, filters
// them and sends one WatchEventBatch. It returns the number of considered
// records (0 — the head is reached), whether a frame was sent (any sent frame
// restarts the heartbeat countdown, design B), and an error (slow consumer,
// or the send failed). The batch cursor is the id of the last considered
// record, filtered ones included (D-08); an empty batch is not sent — the
// heartbeat carries the advanced cursor instead.
func (b *EventsBridge) pump(s *eventsSubscriber, send func(*pb.WatchEventsResponse) error) (int, bool, error) {
	ring := b.currentRing()
	head := ring.head.Load()
	if err := b.checkLag(s, head); err != nil {
		return 0, false, err
	}
	batch := &pb.WatchEventBatch{}
	n := 0
	for n < b.batchSize && s.next < head {
		rec, ok := ring.Get(s.next)
		if !ok {
			// The record was overwritten before this subscriber read it.
			return 0, false, ErrEventsSlowConsumer
		}
		if ev := s.filter(rec); ev != nil {
			batch.Events = append(batch.Events, ev)
			b.metrics.delivered.Inc()
		}
		s.next++
		s.lastID = rec.id
		n++
	}
	if len(batch.Events) == 0 {
		return n, false, nil
	}
	batch.Cursor = []byte(s.lastID)
	if err := send(&pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Events{Events: batch}}); err != nil {
		return n, false, err
	}
	return n, true, nil
}

// WatchEvents streams outbox events of the volume to the session (execution
// flow A). The check order is deliberate (D-13): the flag, the session, the
// protocol version, authorization, then the subscription limit — a cheap
// check never spends an authz call, and an unauthorized caller never occupies
// a subscription slot.
func (s *MetaProxyServer) WatchEvents(req *pb.WatchEventsRequest, stream pb.MetaService_WatchEventsServer) error {
	// A.1) Flag off: exactly the embedded stub's answer (I6) — no frames, no
	// goroutines, no connections (flow E).
	if s.events == nil {
		return s.UnimplementedMetaServiceServer.WatchEvents(req, stream)
	}
	b := s.events
	ctx := stream.Context()

	// A.2) Session: fail closed exactly like the other session RPCs; no frame.
	sess := sessionFromContext(ctx)
	if sess == nil {
		return status.Error(codes.Internal, "meta-proxy: no session for rpc")
	}

	// A.3) Protocol version: a pure check, cheaper than any authz (D-13).
	if req.ProtocolVersion != WatchEventsProtocolVersion {
		b.metrics.subscriptionsTotal.WithLabelValues(subResultProtocolUnsupported).Inc()
		return status.Error(codes.FailedPrecondition, ErrEventsProtocolVersion.Error())
	}

	// A.4) Identity and authorization — the same conditions as the Readdir
	// post-filter (service identity and a disabled interceptor skip authz).
	authzApply := !oidc.IsServiceIdentity(ctx) && s.authzInterceptor != nil && s.authzInterceptor.enabled
	var userID string
	if authzApply {
		id, err := s.authzInterceptor.extractUserID(ctx)
		if err != nil || id == "" {
			// Fail closed, like Readdir's deny on a missing user.
			b.metrics.subscriptionsTotal.WithLabelValues(subResultPermissionDenied).Inc()
			return status.Error(codes.PermissionDenied, ErrEventsPermissionDenied.Error())
		}
		userID = id
	}

	// Base permission generation, read like FlushSession does: keyManager nil —
	// no recheck at all; an RPC error documents the base as 0 (a later
	// recheck then closes the stream once the KeyManager answers — the client
	// reconnect re-reads the base, so the failure self-heals).
	var baseGen uint64
	if authzApply && s.keyManager != nil {
		if resp, err := s.keyManager.GetPermissionGeneration(ctx, &kmpb.GetPermissionGenerationRequest{UserId: userID}); err == nil {
			baseGen = resp.GetGeneration()
		} else {
			// No user id, no endpoint, no error detail (I8).
			loggerEvents.Warn("events bridge: base permission generation unavailable")
		}
	}

	// Root check: View on the session's volume-absolute root, the same path
	// form the Chroot grant was checked on. The volume root "/" is always
	// viewable for View (the isAlwaysAllowed convention shared with the
	// interceptor and the Readdir parent check) — sessions at the volume root
	// must not fail because the authz service has no rule for "/".
	authzRoot := sess.rootPath()
	root := eventsSubtreeRoot(authzRoot)
	if authzApply && authzRoot != "/" {
		vis, err := s.pathsVisibleByAuthz(ctx, userID, []string{authzRoot})
		if err != nil || !vis[authzRoot] {
			b.metrics.subscriptionsTotal.WithLabelValues(subResultPermissionDenied).Inc()
			return status.Error(codes.PermissionDenied, ErrEventsPermissionDenied.Error())
		}
	}

	// A.5) Subscription limit; the session's own live stream does not count.
	count := b.subscriptionCount()
	if cur := s.eventStreams.get(sess.id); cur != nil {
		count--
	}
	if count >= b.maxSubscriptions {
		b.metrics.subscriptionsTotal.WithLabelValues(subResultLimit).Inc()
		return status.Error(codes.ResourceExhausted, ErrEventsLimitReached.Error())
	}

	// A.7) Registration: the reader is running and its preload succeeded; the
	// subscriber joins the copy-on-write slice with its catch-up target fixed
	// at the ring head. A preload failure answers Unavailable and leaves the
	// registry untouched: the session's previous stream keeps serving.
	sub := newEventsSubscriber()
	sub.checkPerm = authzApply && s.keyManager != nil
	sub.filter = s.eventsFilterFunc(b, ctx, userID, root)
	if err := b.registerSubscription(sub); err != nil {
		return status.Error(codes.Unavailable, ErrEventsUnavailable.Error())
	}
	prev := s.eventStreams.take(sess.id, sub)
	if prev != nil && prev != sub {
		// D-16: the newer stream of the session replaces the older one; its
		// loop returns Aborted.
		close(prev.superseded)
	}
	closeReason := ""
	defer func() {
		// Unsubscribe on ANY exit (execution flow C/D) and free the session's
		// slot; the last departure stops the reader (0 subscriptions → no
		// Redis commands, I5).
		b.unsubscribe(sub)
		s.eventStreams.remove(sess.id, sub)
		if closeReason != "" {
			b.metrics.subscriptionsClosed.WithLabelValues(closeReason).Inc()
		}
	}()

	// A.8/A.9) Cursor classification and the resume position.
	verdict, rec := b.classifyCursor(req.Cursor)
	if verdict != cursorOK {
		// I9: WatchCursorRejected is the only frame of a rejected stream.
		b.metrics.subscriptionsTotal.WithLabelValues(eventsCursorResult(verdict)).Inc()
		if err := stream.Send(eventsCursorRejectedFrame(verdict)); err != nil {
			return err
		}
		return eventsCursorStatus(verdict)
	}
	if rec != nil {
		sub.next = rec.seq + 1
		sub.lastID = rec.id
	} else {
		sub.next = b.currentRing().head.Load()
		sub.lastID = eventsCursorWindowStart
		if len(req.Cursor) > 0 {
			// "0-0": replay from the oldest live record; nothing considered
			// yet, so the resume cursor stays the window start (D-08).
			sub.next = b.currentRing().oldestSeq()
		}
	}

	// A.10) WatchStarted — the first frame of every accepted stream (I9).
	if err := stream.Send(eventsStartedFrame(sub.lastID, b.heartbeat)); err != nil {
		return err
	}

	// A.11) The subscription loop; the outcome maps onto the closure table.
	err := s.serveEventsStream(ctx, b, sub, userID, baseGen, stream.Send)
	closeReason, err = eventsCloseOutcome(err)
	return err
}

// serveEventsStream is the subscription loop (design B): heartbeat frames
// after heartbeat of silence, permission recheck every permRecheck, and
// delivery driven by the reader's wake tokens. Every sent frame restarts the
// heartbeat countdown. The loop opens with a drain right after WatchStarted,
// so a subscriber resuming with a cursor receives its backlog immediately —
// a quiet stream must not wait for the first heartbeat tick. Catch-up batches
// are paced (D-07); the pacing lifts while the live lag exceeds half of
// maxLag — the subscriber then catches up instead of being dropped.
func (s *MetaProxyServer) serveEventsStream(ctx context.Context, b *EventsBridge, sub *eventsSubscriber, userID string, baseGen uint64, send func(*pb.WatchEventsResponse) error) error {
	hb := time.NewTimer(b.heartbeat)
	defer hb.Stop()
	pr := time.NewTimer(b.permRecheck)
	defer pr.Stop()
	// A.11) The initial pump: same cursor semantics as the loop's drain —
	// batches of at most batchSize considered records, paced catch-up, the
	// cursor at the last considered record.
	if err := s.drainEvents(ctx, b, sub, send, hb); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err() // the client closed the stream
		case <-sub.superseded:
			return ErrEventsSuperseded
		case <-hb.C:
			if err := send(eventsHeartbeatFrame(sub.lastID)); err != nil {
				return err
			}
			resetEventsTimer(hb, b.heartbeat)
		case <-pr.C:
			if sub.checkPerm && s.eventsPermRevoked(ctx, userID, baseGen) {
				return ErrEventsPermissionRevoked
			}
			resetEventsTimer(pr, b.permRecheck)
		case <-sub.wake:
			// The reader appended records (or a token was still buffered).
		}
		// Drain: pump until the head is reached, pacing the catch-up.
		if err := s.drainEvents(ctx, b, sub, send, hb); err != nil {
			return err
		}
	}
}

// drainEvents pumps until the subscriber is caught up with the ring head:
// at most batchSize considered records per WatchEventBatch, a 50 ms pause
// between the catch-up batches while the live lag is at most maxLag/2 (D-07).
// Every sent batch restarts the heartbeat countdown (design B).
func (s *MetaProxyServer) drainEvents(ctx context.Context, b *EventsBridge, sub *eventsSubscriber, send func(*pb.WatchEventsResponse) error, hb *time.Timer) error {
	for {
		n, sent, err := b.pump(sub, send)
		if err != nil {
			return err
		}
		if sent {
			resetEventsTimer(hb, b.heartbeat)
		}
		if n == 0 {
			return nil // caught up with the ring head
		}
		head := b.currentRing().head.Load()
		liveLag := head - max(sub.next, sub.target)
		if sub.next < sub.target && liveLag <= uint64(b.maxLag)/2 {
			if !sleepCtx(ctx, eventsCatchupPause) {
				return ctx.Err()
			}
		}
	}
}

// eventsPermRevoked re-reads the permission generation (design B): an RPC
// error keeps the stream alive — logged and counted, repeated on the next
// tick; a value different from the subscription's base revokes the stream.
func (s *MetaProxyServer) eventsPermRevoked(ctx context.Context, userID string, base uint64) bool {
	if s.keyManager == nil {
		return false
	}
	resp, err := s.keyManager.GetPermissionGeneration(ctx, &kmpb.GetPermissionGenerationRequest{UserId: userID})
	if err != nil {
		// No user id, no endpoint, no error detail (I8).
		loggerEvents.Warn("events bridge: permission recheck failed")
		s.events.metrics.permRecheckErrors.Inc()
		return false
	}
	return resp.GetGeneration() != base
}

// eventsCloseOutcome maps a serve-loop outcome onto the closure table: the
// close-reason metric label and the gRPC status of the stream. Everything
// that is not a bridge sentinel is the client side going away — a canceled
// context or a broken transport.
func eventsCloseOutcome(err error) (string, error) {
	switch {
	case errors.Is(err, ErrEventsSlowConsumer):
		return subCloseReasonSlowConsumer, eventsStatusOf(err)
	case errors.Is(err, ErrEventsSuperseded):
		return subCloseReasonSuperseded, eventsStatusOf(err)
	case errors.Is(err, ErrEventsPermissionRevoked):
		return subCloseReasonRevoked, eventsStatusOf(err)
	case errors.Is(err, ErrEventsUnavailable):
		return subCloseReasonUnavailable, eventsStatusOf(err)
	default:
		return subCloseReasonClientClosed, err
	}
}

// eventsCursorResult maps a cursor verdict onto the subscription result
// metric.
func eventsCursorResult(verdict cursorVerdict) string {
	if verdict == cursorExpired {
		return subResultCursorExpired
	}
	return subResultCursorInvalid
}

// eventsStartedFrame builds the WatchStarted frame (I9): the resume cursor
// and the heartbeat period the client expects frames within.
func eventsStartedFrame(cursor string, heartbeat time.Duration) *pb.WatchEventsResponse {
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Started{Started: &pb.WatchStarted{
		Cursor:              []byte(cursor),
		HeartbeatIntervalMs: uint32(heartbeat / time.Millisecond),
	}}}
}

// eventsHeartbeatFrame builds the heartbeat frame: the id of the last
// considered record, so the client advances its resume point across silence.
func eventsHeartbeatFrame(cursor string) *pb.WatchEventsResponse {
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Heartbeat{Heartbeat: &pb.WatchHeartbeat{
		Cursor: []byte(cursor),
	}}}
}

// eventsCursorRejectedFrame builds the rejection frame of a resume cursor
// (I9: the only frame of a rejected stream).
func eventsCursorRejectedFrame(verdict cursorVerdict) *pb.WatchEventsResponse {
	reason := pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_INVALID
	if verdict == cursorExpired {
		reason = pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED
	}
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_CursorRejected{CursorRejected: &pb.WatchCursorRejected{
		Reason: reason,
	}}}
}

// resetEventsTimer restarts t, dropping a tick that already fired but was not
// received: every sent frame restarts the heartbeat countdown (design B), and
// a stale tick would close a live stream.
func resetEventsTimer(t *time.Timer, d time.Duration) {
	if t.Stop() {
		t.Reset(d)
		return
	}
	select {
	case <-t.C:
	default:
	}
	t.Reset(d)
}

// cursorVerdict is the outcome of classifyCursor.
type cursorVerdict int

const (
	cursorOK cursorVerdict = iota
	cursorExpired
	cursorInvalid
)
