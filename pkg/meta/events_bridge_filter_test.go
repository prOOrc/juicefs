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

// Per-record classification of the WatchEvents bridge (add-meta-events-bridge,
// design block «Алгоритм на запись»), exercised as pure units over the ring
// record and the injectable eventsVisibility predicate — no Redis, no server.
// Every test pins one invariant: the sides of a move are delivered only when
// both visible (relative paths), a one-sided move is synthesized as a
// deletion/creation without the foreign path, and nothing outside the
// session's subtree or the user's authz scope ever leaks into a frame.

import (
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/stretchr/testify/require"
)

// evbfRecord builds a ring record like the bridge's decode does: the template
// ev carries the metadata of the newest location (path/oldPath volume-absolute,
// parent/name of the move destination), typ mirrors the mapped event kind.
func evbfRecord(typ pb.WatchEventType, volume, path, oldPath string) *eventsRecord {
	return &eventsRecord{
		id:      "100-1",
		ms:      100,
		sid:     1,
		volume:  volume,
		typ:     typ,
		path:    path,
		oldPath: oldPath,
		ev: &pb.WatchEvent{
			Type:    typ,
			Inode:   7,
			Parent:  4,
			Name:    "template.txt",
			Path:    path,
			OldPath: oldPath,
			Size:    11,
			MtimeNs: 1700000000000000000,
			Mode:    0o644,
			Uuid:    "vol-uuid",
		},
	}
}

// evbfVisibility binds an allow-list into an eventsVisibility and records the
// queried path sets, so tests can assert which paths reached the predicate.
func evbfVisibility(allowed map[string]bool) (eventsVisibility, *[][]string) {
	var calls [][]string
	return func(paths []string) map[string]bool {
		calls = append(calls, append([]string(nil), paths...))
		out := make(map[string]bool, len(paths))
		for _, p := range paths {
			out[p] = allowed[p]
		}
		return out
	}, &calls
}

// evbfFailingVisibility always errors (the nil map the server builds on a
// predicate error) and records the queried path sets.
func evbfFailingVisibility() (eventsVisibility, *[][]string) {
	var calls [][]string
	return func(paths []string) map[string]bool {
		calls = append(calls, append([]string(nil), paths...))
		return nil
	}, &calls
}

// TestEventsBridgeFilterInsideSubtree: an event inside the session subtree is
// delivered with the path made relative to the mount root; a non-move event
// never carries old_path; the volume-root session (root "") forwards the
// volume-absolute path unchanged; the subtree root itself maps to "/".
func TestEventsBridgeFilterInsideSubtree(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{
		"/a/b/c/d.txt": true,
		"/x.txt":       true,
		"/a/b":         true,
	})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "vol", "/a/b/c/d.txt", ""),
		"vol", "/a/b", visible)
	require.Empty(t, reason, "a delivered event carries no filter reason")
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, got.Type)
	require.Equal(t, "/c/d.txt", got.Path, "the path is relative to the mount root")
	require.Empty(t, got.OldPath, "old_path is set only for a rename/move")
	require.EqualValues(t, 7, got.Inode, "the rest of the template is forwarded")
	require.Equal(t, "template.txt", got.Name)
	require.EqualValues(t, 11, got.Size)
	require.EqualValues(t, 0o644, got.Mode)
	require.Equal(t, "vol-uuid", got.Uuid)
	require.Equal(t, [][]string{{"/a/b/c/d.txt"}}, *calls,
		"the predicate sees the volume-absolute path")

	// Session at the volume root: paths stay volume-absolute (root "").
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "vol", "/x.txt", ""),
		"vol", "", visible)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, "/x.txt", got.Path)

	// The subtree root itself: the relative path is "/".
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, "vol", "/a/b", ""),
		"vol", "/a/b", visible)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, "/", got.Path)
}

// TestEventsBridgeFilterOutsideSubtree: events outside the session subtree are
// dropped with the outside_subtree reason, and a sibling directory sharing the
// root's prefix ("/a/bc" vs root "/a/b") is still outside — no bare-prefix
// match. The visibility predicate is never consulted for foreign paths.
func TestEventsBridgeFilterOutsideSubtree(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "vol", "/x/y", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got, "an outside event is never delivered")
	require.Equal(t, filterReasonOutsideSubtree, reason)

	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "vol", "/a/bc/file", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a sibling with the same prefix is outside")
	require.Equal(t, filterReasonOutsideSubtree, reason)

	require.Empty(t, *calls, "outside paths never reach the authz predicate")
}

// TestEventsBridgeFilterMoveOutSynthesizesDelete: a move whose previous side is
// visible and whose new side left the subtree surfaces as a synthesized
// deletion of the previous (relative) path — the foreign location appears
// nowhere, and the deletion zeroes parent and name.
func TestEventsBridgeFilterMoveOutSynthesizesDelete(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{"/a/b/sub": true})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol",
			"/elsewhere/renamed", "/a/b/sub"),
		"vol", "/a/b", visible)
	require.Empty(t, reason, "a synthesized half is a delivered event")
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, got.Type,
		"a DIR_MOVED source synthesizes a directory deletion")
	require.Equal(t, "/sub", got.Path)
	require.Empty(t, got.OldPath, "the foreign new location must not leak")
	require.Zero(t, got.Parent, "a synthesized deletion has no visible location")
	require.Empty(t, got.Name)
	require.Equal(t, [][]string{{"/a/b/sub"}}, *calls,
		"only the inside side is checked against authz")

	// The file twin: FILE_RENAMED synthesizes a file deletion.
	visibleF, _ := evbfVisibility(map[string]bool{"/a/b/keep.txt": true})
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
			"/elsewhere/renamed.txt", "/a/b/keep.txt"),
		"vol", "/a/b", visibleF)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, got.Type)
	require.Equal(t, "/keep.txt", got.Path)
	require.Empty(t, got.OldPath)
	require.Zero(t, got.Parent)
	require.Empty(t, got.Name)
}

// TestEventsBridgeFilterMoveInSynthesizesCreate: a move whose new side entered
// the visible subtree surfaces as a synthesized creation at the new location;
// the foreign previous path is dropped, the destination parent/name are kept.
func TestEventsBridgeFilterMoveInSynthesizesCreate(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{"/a/b/new.txt": true})

	rec := evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
		"/a/b/new.txt", "/elsewhere/old.txt")
	rec.ev.Name = "new.txt" // destination name of the move
	rec.ev.Parent = 4
	got, reason := classifyEventsRecord(rec, "vol", "/a/b", visible)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, got.Type)
	require.Equal(t, "/new.txt", got.Path)
	require.Empty(t, got.OldPath, "the foreign previous path must not leak")
	require.Equal(t, "new.txt", got.Name, "a synthesized creation keeps the destination name")
	require.EqualValues(t, 4, got.Parent)
	require.Equal(t, [][]string{{"/a/b/new.txt"}}, *calls)

	// The directory twin: DIR_MOVED synthesizes a directory creation.
	visibleD, _ := evbfVisibility(map[string]bool{"/a/b/newdir": true})
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol",
			"/a/b/newdir", "/elsewhere/olddir"),
		"vol", "/a/b", visibleD)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED, got.Type)
	require.Equal(t, "/newdir", got.Path)
	require.Empty(t, got.OldPath)
}

// TestEventsBridgeFilterMoveBothOutsideDropped: a move with both sides outside
// the session subtree is skipped outright (outside_subtree), with no authz
// call — the session must not learn anything about foreign moves.
func TestEventsBridgeFilterMoveBothOutsideDropped(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol",
			"/r/s", "/p/q"),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a move invisible on both sides is dropped")
	require.Equal(t, filterReasonOutsideSubtree, reason)
	require.Empty(t, *calls, "no side is inside the subtree — no predicate call")
}

// TestEventsBridgeFilterMountRootMovedAway: moving the mount root itself — or
// one of its ancestors — away makes the whole subtree disappear for the
// subscriber: a synthesized deletion of the mount root ("/").
func TestEventsBridgeFilterMountRootMovedAway(t *testing.T) {
	visible, _ := evbfVisibility(map[string]bool{"/a/b": true})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol",
			"/elsewhere/newhome", "/a/b"),
		"vol", "/a/b", visible)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, got.Type)
	require.Equal(t, "/", got.Path, "the mount root's own deletion surfaces at \"/\"")
	require.Empty(t, got.OldPath, "the new location must not leak")
	require.Zero(t, got.Parent)
	require.Empty(t, got.Name)

	// An ancestor of the root: "/a" moving away also removes "/a/b" entirely.
	visibleA, _ := evbfVisibility(map[string]bool{})
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
			"/x/y", "/a"),
		"vol", "/a/b", visibleA)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, got.Type)
	require.Equal(t, "/", got.Path)
	require.Empty(t, got.OldPath)
}

// TestEventsBridgeFilterEmptyPathDropped: without a path neither the subtree
// nor the permissions can be decided (D-11) — a non-move event without a path
// and a move missing either of its sides are all dropped as empty_path.
func TestEventsBridgeFilterEmptyPathDropped(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{"/a/b/real": true})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "vol", "", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got)
	require.Equal(t, filterReasonEmptyPath, reason)

	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol", "", "/a/b/real"),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a move without the new path cannot be classified")
	require.Equal(t, filterReasonEmptyPath, reason)

	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol", "/a/b/real", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a move without the previous path cannot be classified")
	require.Equal(t, filterReasonEmptyPath, reason)

	require.Empty(t, *calls, "no path ever reaches the predicate")
}

// TestEventsBridgeFilterAuthzInvisibleDropped: inside the subtree the user's
// authz verdict decides (D-10) — a denied single event is dropped with the
// authz reason, and a move with both sides inside but denied is dropped too;
// a move whose only inside side is denied (the other side left the subtree)
// is dropped as authz as well, never forwarded with a hidden location.
func TestEventsBridgeFilterAuthzInvisibleDropped(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{}) // nothing allowed

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "vol", "/a/b/secret.txt", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a denied event is not delivered")
	require.Equal(t, filterReasonAuthz, reason)

	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
			"/a/b/gone.txt", "/a/b/was.txt"),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a move denied on both sides is not delivered")
	require.Equal(t, filterReasonAuthz, reason)

	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
			"/elsewhere/hidden.txt", "/a/b/was.txt"),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a denied previous side with a foreign new side is dropped")
	require.Equal(t, filterReasonAuthz, reason,
		"one side inside (even if denied) is not outside_subtree")

	require.Equal(t, 3, len(*calls), "each record consulted the predicate once")
}

// TestEventsBridgeFilterAuthzRenameSynthesizesDelete: a rename whose previous
// path is visible but whose destination is denied to the user surfaces as a
// synthesized deletion of the previous path — the hidden destination's path,
// name and parent must not leak into the frame.
func TestEventsBridgeFilterAuthzRenameSynthesizesDelete(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{"/a/b/keep.txt": true})

	rec := evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
		"/a/b/gone/hidden.txt", "/a/b/keep.txt")
	rec.ev.Name = "hidden.txt"
	rec.ev.Parent = 9
	got, reason := classifyEventsRecord(rec, "vol", "/a/b", visible)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, got.Type)
	require.Equal(t, "/keep.txt", got.Path)
	require.Empty(t, got.OldPath, "the denied destination path must not leak")
	require.Empty(t, got.Name, "the denied destination name must not leak")
	require.Zero(t, got.Parent, "the denied destination parent must not leak")

	// The directory twin: a denied DIR_MOVED destination synthesizes a
	// directory deletion.
	visibleD, _ := evbfVisibility(map[string]bool{"/a/b/olddir": true})
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol",
			"/a/b/gone/newdir", "/a/b/olddir"),
		"vol", "/a/b", visibleD)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED, got.Type)
	require.Equal(t, "/olddir", got.Path)
	require.Empty(t, got.OldPath)
	require.Zero(t, got.Parent)
	require.Empty(t, got.Name)

	require.Equal(t, 1, len(*calls), "the move is decided with one bulk predicate call")
}

// TestEventsBridgeFilterAuthzErrorFailClosed: a predicate error is the
// fail-closed nil map (D-15) — the record is skipped with the authz_error
// counter and never delivered. Only the sides inside the subtree are queried;
// paths outside never reach the predicate at all.
func TestEventsBridgeFilterAuthzErrorFailClosed(t *testing.T) {
	visible, calls := evbfFailingVisibility()

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "vol", "/a/b/x.txt", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a predicate error must not deliver the event")
	require.Equal(t, filterReasonAuthzError, reason)

	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol",
			"/elsewhere/new.txt", "/a/b/old.txt"),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a predicate error must not synthesize a half")
	require.Equal(t, filterReasonAuthzError, reason)

	// The move queried only its inside side before failing.
	require.Equal(t, 2, len(*calls))
	require.Equal(t, []string{"/a/b/x.txt"}, (*calls)[0])
	require.Equal(t, []string{"/a/b/old.txt"}, (*calls)[1],
		"the foreign new side is not queried")

	// An outside path never consults the predicate.
	_, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "vol", "/x/y", ""),
		"vol", "/a/b", visible)
	require.Equal(t, filterReasonOutsideSubtree, reason)
	require.Equal(t, 2, len(*calls), "outside paths bypass the predicate")
}

// TestEventsBridgeFilterOtherVolumeDropped: with a volume filter configured
// (D-23), a record of a foreign volume is dropped as other_volume before any
// path logic — its path may accidentally fall under the subtree prefix, and
// must never reach the predicate or a frame. An unfiltered bridge ("") accepts
// the record regardless of the volume field.
func TestEventsBridgeFilterOtherVolumeDropped(t *testing.T) {
	visible, calls := evbfVisibility(map[string]bool{"/a/b/inside.txt": true})

	got, reason := classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "other", "/a/b/inside.txt", ""),
		"vol", "/a/b", visible)
	require.Nil(t, got, "a foreign-volume record is never delivered")
	require.Equal(t, filterReasonOtherVolume, reason)
	require.Empty(t, *calls, "a foreign-volume path never reaches the predicate")

	// Without a volume filter the record passes the volume gate.
	got, reason = classifyEventsRecord(
		evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, "whatever", "/a/b/inside.txt", ""),
		"", "/a/b", visible)
	require.Empty(t, reason)
	require.NotNil(t, got)
	require.Equal(t, "/inside.txt", got.Path)
}

// TestEventsBridgeFilterNoOutsidePathLeak: the blanket invariant of the
// algorithm — across every classification outcome that produces a frame, no
// foreign (outside the session subtree or denied by authz) path ever appears
// in any field of the delivered event, and synthesized deletions carry no
// location at all.
func TestEventsBridgeFilterNoOutsidePathLeak(t *testing.T) {
	const foreign = "/elsewhere"

	type leakCase struct {
		name   string
		record *eventsRecord
		allow  map[string]bool
	}
	cases := []leakCase{
		{
			name:   "move-out: new side foreign",
			record: evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol", "/elsewhere/renamed", "/a/b/sub"),
			allow:  map[string]bool{"/a/b/sub": true},
		},
		{
			name:   "move-in: old side foreign",
			record: evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol", "/a/b/new.txt", "/elsewhere/old.txt"),
			allow:  map[string]bool{"/a/b/new.txt": true},
		},
		{
			name:   "authz rename: destination denied",
			record: evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, "vol", "/a/b/gone/hidden.txt", "/a/b/keep.txt"),
			allow:  map[string]bool{"/a/b/keep.txt": true},
		},
		{
			name:   "mount root moved away",
			record: evbfRecord(pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED, "vol", "/elsewhere/newhome", "/a/b"),
			allow:  map[string]bool{"/a/b": true},
		},
	}

	for _, tc := range cases {
		visible, _ := evbfVisibility(tc.allow)
		got, reason := classifyEventsRecord(tc.record, "vol", "/a/b", visible)
		require.NotNil(t, got, "%s: the case must produce a frame", tc.name)
		require.Empty(t, reason, "%s: the case must be delivered", tc.name)

		require.NotContains(t, got.Path, foreign, "%s: the path must stay inside the subtree", tc.name)
		require.NotContains(t, got.OldPath, foreign, "%s: the foreign path must not leak into old_path", tc.name)
		require.NotContains(t, got.Name, foreign, "%s: the foreign name must not leak", tc.name)
		require.False(t, strings.HasPrefix(got.Path, foreign), "%s: the path must not carry the foreign prefix", tc.name)
		if isEventsDeletedType(got.Type) {
			require.Empty(t, got.OldPath, "%s: a synthesized deletion has no old location", tc.name)
			require.Zero(t, got.Parent, "%s: a synthesized deletion has no parent", tc.name)
			require.Empty(t, got.Name, "%s: a synthesized deletion has no name", tc.name)
		}
	}
}
