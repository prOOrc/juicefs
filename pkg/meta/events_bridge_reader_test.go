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

// Coordinate rebase of the events bridge reader (fix-events-volume-coordinates,
// task 2.3): the outbox of a chrooted pool engine publishes paths in the
// writer's coordinates with the engine root in Subdir; decode must rebase them
// onto the volume coordinates before the ring and the per-session predicates —
// and build the frame template from the rebased coordinates, so no
// subscriber-visible frame ever carries a raw writer path.

import (
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/stretchr/testify/require"
)

// TestVolumeEventPath: the rebase of a writer-relative outbox path onto the
// volume coordinates is pure path arithmetic (package path — the tests also
// run on Windows, where filepath.Clean would inject backslashes). Every legacy
// form of subdir is tolerated; an empty path stays empty — the "Unresolvable
// path yields empty path" contract of domain-outbox survives the rebase.
func TestVolumeEventPath(t *testing.T) {
	cases := []struct {
		name   string
		subdir string
		p      string
		want   string
	}{
		{"no subdir keeps the volume path", "", "/a/b", "/a/b"},
		{"canonical subdir is prepended", "/s", "/a", "/s/a"},
		{"legacy subdir without the leading slash still rebases", "s", "/a", "/s/a"},
		{"volume-root subdir form degenerates to the same path", "/", "/a", "/a"},
		{"empty path stays empty", "/s", "", ""},
		{"empty path with the root-form subdir stays empty", "/", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, volumeEventPath(tc.subdir, tc.p))
		})
	}
}

// TestDecodeRebasesWriterSubdir: decode of real outbox entries (the producer's
// payload shape, field "data") rebase paths/old paths over the event's subdir
// before the record reaches the ring, and the frame template carries the
// rebased coordinates — not the raw writer paths. The harness is the shared
// one of events_bridge_test.go: live Redis, per-test stream, SKIP without it.
func TestDecodeRebasesWriterSubdir(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	// A chrooted writer: path relative to its engine root "/u/1".
	eventsSeed(t, rdb, stream, &JuiceFsEvent{
		Type: FileCreated, Volume: testEventsVolume, Inode: 42, Parent: 9,
		Name: "rebase-chrooted", Path: "/docs/a.txt", Subdir: "/u/1",
	})
	// A volume-root writer: no subdir (omitted in JSON), already volume-absolute.
	eventsSeed(t, rdb, stream, &JuiceFsEvent{
		Type: FileCreated, Volume: testEventsVolume, Inode: 43, Parent: 1,
		Name: "rebase-root", Path: "/x/b.txt",
	})
	// An unresolvable path: the empty path must survive the rebase.
	eventsSeed(t, rdb, stream, &JuiceFsEvent{
		Type: FileDeleted, Volume: testEventsVolume, Inode: 44, Parent: 1,
		Name: "rebase-empty", Subdir: "/u/2",
	})
	// A chrooted move: both sides carry writer-relative coordinates.
	eventsSeed(t, rdb, stream, &JuiceFsEvent{
		Type: FileMoved, Volume: testEventsVolume, Inode: 45, Parent: 9,
		Name: "rebase-moved", Path: "/docs/a.txt", OldPath: "/a.txt", Subdir: "/u/1",
	})

	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})
	sub := newEventsSubscriber()
	sub.filter = func(rec *eventsRecord) *pb.WatchEvent {
		if rec.ev == nil {
			return nil
		}
		return cloneWatchEvent(rec.ev)
	}
	require.NoError(t, b.registerSubscription(sub))
	t.Cleanup(func() {
		b.unsubscribe(sub)
	})

	require.Eventually(t, func() bool {
		return b.currentRing().head.Load() == 4
	}, 10*time.Second, 10*time.Millisecond, "the reader must decode all four records into the ring")

	ring := b.currentRing()
	byName := make(map[string]*eventsRecord, 4)
	for seq := uint64(0); seq < 4; seq++ {
		rec, ok := ring.Get(seq)
		require.True(t, ok, "ring slot %d must be filled", seq)
		require.NotNil(t, rec.ev, "a decodable payload must produce a template")
		byName[rec.ev.Name] = rec
	}
	require.Len(t, byName, 4)

	chrooted := byName["rebase-chrooted"]
	require.Equal(t, "/u/1/docs/a.txt", chrooted.path,
		"decode must rebase the writer-relative path onto the volume coordinates")
	require.Equal(t, chrooted.path, chrooted.ev.Path,
		"the frame template carries the rebased coordinates, not the raw writer path")

	rootWriter := byName["rebase-root"]
	require.Equal(t, "/x/b.txt", rootWriter.path,
		"a writer without a subdir keeps its volume-absolute path")
	require.Equal(t, rootWriter.path, rootWriter.ev.Path)

	empty := byName["rebase-empty"]
	require.Empty(t, empty.path, "an unresolvable path stays empty in the record")
	require.Empty(t, empty.ev.Path, "an unresolvable path stays empty in the template")

	moved := byName["rebase-moved"]
	require.Equal(t, "/u/1/docs/a.txt", moved.path, "the move's new side must be rebased")
	require.Equal(t, "/u/1/a.txt", moved.oldPath, "the move's previous side must be rebased too")
	require.Equal(t, moved.path, moved.ev.Path, "the template's path follows the record")
	require.Equal(t, moved.oldPath, moved.ev.OldPath, "the template's old path follows the record")
}
