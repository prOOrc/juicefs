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
	"sync/atomic"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// eventsRecord is one outbox entry decoded for the ring (add-meta-events-bridge,
// F0 mapping). A record with ev == nil is malformed (undecodable payload) — it
// still occupies a ring slot so cursors advance over it.
type eventsRecord struct {
	seq     uint64            // bridge-wide number, position in the ring
	id      string            // canonical "<ms>-<seq>" — the cursor
	ms, sid uint64            // parsed stream id
	volume  string            // source volume; the bridge filters by it (D-23)
	typ     pb.WatchEventType // WATCH_EVENT_TYPE_UNKNOWN — type not recognized
	path    string            // volume-absolute path, may be empty; decode guarantees the coordinates (writer-relative paths are rebased by the record's subdir)
	oldPath string            // volume-absolute previous path (moves); same decode guarantee as path
	ev      *pb.WatchEvent    // template of the remaining fields; nil — malformed
}

// eventsRing is the single buffer between the reader and the subscriptions
// (D-03): one writer (the reader) appends records, many subscriber goroutines
// read them. Slots are atomic pointers, so a reader either sees a whole
// record or none; Get validates the sequence to detect an overwritten slot.
type eventsRing struct {
	slots []atomic.Pointer[eventsRecord]
	head  atomic.Uint64 // total number of appended records
}

func newEventsRing(capacity int) *eventsRing {
	if capacity <= 0 {
		capacity = eventsDefaultRingSize
	}
	return &eventsRing{slots: make([]atomic.Pointer[eventsRecord], capacity)}
}

// nextSeq reserves the sequence number for the next Append; only the single
// writer calls it.
func (r *eventsRing) nextSeq() uint64 {
	return r.head.Load()
}

// Append stores the record at its slot; single writer only.
func (r *eventsRing) Append(rec *eventsRecord) {
	r.slots[rec.seq%uint64(len(r.slots))].Store(rec)
	r.head.Add(1)
}

// Get returns the record with the given sequence; ok is false when the
// sequence was never appended or its slot has already been overwritten.
func (r *eventsRing) Get(seq uint64) (*eventsRecord, bool) {
	if seq >= r.head.Load() {
		return nil, false
	}
	rec := r.slots[seq%uint64(len(r.slots))].Load()
	if rec == nil || rec.seq != seq {
		return nil, false // slot already overwritten
	}
	return rec, true
}

// Newest returns the last appended record, or nil when the ring is empty.
func (r *eventsRing) Newest() *eventsRecord {
	head := r.head.Load()
	if head == 0 {
		return nil
	}
	rec, ok := r.Get(head - 1)
	if !ok {
		return nil
	}
	return rec
}

// oldestSeq returns the sequence of the oldest live record (0 when the ring
// holds fewer entries than its capacity).
func (r *eventsRing) oldestSeq() uint64 {
	head := r.head.Load()
	return head - min(head, uint64(len(r.slots)))
}

// Find scans the live window for the record with the given stream id
// (append order equals stream id order). Racing overwrites simply end the
// scan without a match.
func (r *eventsRing) Find(ms, sid uint64) (*eventsRecord, bool) {
	head := r.head.Load()
	if head == 0 {
		return nil, false
	}
	for seq := r.oldestSeq(); seq < head; seq++ {
		rec, ok := r.Get(seq)
		if !ok {
			continue
		}
		if rec.ms == ms && rec.sid == sid {
			return rec, true
		}
	}
	return nil, false
}

// lessThanOldest reports whether the stream id (ms, sid) precedes the oldest
// record still held by the ring, i.e. its replay data is gone (D-05). An
// empty ring or an unresolvable window counts as expired.
func lessThanOldest(r *eventsRing, ms, sid uint64) bool {
	if r.head.Load() == 0 {
		return true
	}
	rec, ok := r.Get(r.oldestSeq())
	if !ok {
		return true
	}
	return ms < rec.ms || (ms == rec.ms && sid < rec.sid)
}
