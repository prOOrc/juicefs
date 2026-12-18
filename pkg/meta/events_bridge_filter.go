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
	"strings"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// subtreeRel maps a volume-absolute path into the session's coordinate system
// (add-meta-events-bridge, «Алгоритм на запись»). It reports whether p lives
// inside the subtree rooted at root and the path relative to that root ("/"
// for the subtree root itself). root is the proxy session root in the
// volume-absolute form: "" is the volume root, otherwise "/a/b" — NOT the
// chroot pool key, which carries no leading slash. The record's input paths
// are already volume coordinates: the subdir→volume rebase of writer-relative
// outbox paths is done in the bridge decode (fix-events-volume-coordinates).
func subtreeRel(root, p string) (bool, string) {
	if p == "" {
		return false, ""
	}
	if root == "" {
		return true, p
	}
	if p == root {
		return true, "/"
	}
	if strings.HasPrefix(p, root+"/") {
		return true, p[len(root):]
	}
	return false, ""
}

// isAncestorOrEqual reports whether p is the subtree root itself or one of its
// ancestors. When such a path is moved away, the whole subtree is gone for the
// subscriber: the move surfaces as a deletion of the mount root ("/").
func isAncestorOrEqual(root, p string) bool {
	return root == p || strings.HasPrefix(root, p+"/")
}

// isEventsMoveType reports whether the record is a rename/move — the only
// event kinds carrying old_path.
func isEventsMoveType(t pb.WatchEventType) bool {
	return t == pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED ||
		t == pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED
}

// isEventsDeletedType reports whether the event kind is a deletion (the
// synthesized half of a move that left the visible scope zeroes parent/name).
func isEventsDeletedType(t pb.WatchEventType) bool {
	return t == pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED ||
		t == pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED
}

// eventsSynthType returns the synthesized type of a move's visible half: a
// directory type when the source event was DIR_MOVED, a file type otherwise
// (design: «Тип синтезированного события: каталог при исходном DIR_MOVED,
// иначе файл»); deleted selects the *_DELETED or the *_CREATED pair.
func eventsSynthType(src pb.WatchEventType, deleted bool) pb.WatchEventType {
	dir := src == pb.WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED
	switch {
	case deleted && dir:
		return pb.WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED
	case deleted:
		return pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED
	case dir:
		return pb.WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED
	default:
		return pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED
	}
}

// eventsVisibility resolves the visible subset of the given volume-absolute
// paths for the subscription's user (pathsVisibleByAuthz bound to the stream
// context and user). A nil map is the fail-closed verdict on a predicate
// error (D-15): no path may be treated as visible and the record is skipped
// with the authz_error counter, like Readdir drops the whole listing.
type eventsVisibility func(paths []string) map[string]bool

// classifyEventsRecord applies the per-record algorithm of the bridge design
// to one ring record for one subscription. It returns the event to deliver
// (nil — filtered out) and the filter reason (a label value of
// juicefs_events_filtered_total; "" for a delivered event). volume is the
// bridge's volume filter ("" — do not filter, D-23); root is the session
// subtree in the subtreeRel form; visible is the authz visibility of the
// subscription's user.
func classifyEventsRecord(rec *eventsRecord, volume, root string, visible eventsVisibility) (*pb.WatchEvent, string) {
	// 1) A foreign volume never matches the session's paths (D-23): paths of
	// another volume may accidentally fall under the subtree prefix.
	if volume != "" && rec.volume != volume {
		return nil, filterReasonOtherVolume
	}
	// 2) Malformed and unknown-typed entries are skipped (D-12): an unknown
	// type has unknown path semantics, so it can never be forwarded safely.
	if rec.ev == nil {
		return nil, filterReasonMalformed
	}
	if rec.typ == pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN {
		return nil, filterReasonUnknownType
	}
	if isEventsMoveType(rec.typ) {
		return classifyEventsMove(rec, root, visible)
	}
	// 3) Creation, deletion, write: a single path decides. A move is the only
	// kind carrying old_path, so clearing it here cannot lose information and
	// keeps the proto contract ("set only for a rename/move").
	if rec.path == "" {
		return nil, filterReasonEmptyPath
	}
	inside, rel := subtreeRel(root, rec.path)
	if !inside {
		return nil, filterReasonOutsideSubtree
	}
	vis := visible([]string{rec.path})
	if vis == nil {
		return nil, filterReasonAuthzError
	}
	if !vis[rec.path] {
		return nil, filterReasonAuthz
	}
	ev := cloneWatchEvent(rec.ev)
	ev.Path = rel
	ev.OldPath = ""
	return ev, ""
}

// classifyEventsMove classifies a rename/move record against the session
// subtree and the user's authz visibility. A side is visible when it is inside
// the subtree AND permitted by the predicate (D-10): both sides visible — the
// move with relative paths; only the previous side — a synthesized deletion;
// only the new side — a synthesized creation; neither — skipped. A move of the
// mount root itself or of one of its ancestors (the new side is never visible
// then) surfaces as a deletion of the mount root ("/").
func classifyEventsMove(rec *eventsRecord, root string, visible eventsVisibility) (*pb.WatchEvent, string) {
	// 4) A move needs both paths (D-11): without either, neither the subtree
	// nor the permissions can be decided, and resolving paths through the
	// meta-backend is a non-goal.
	if rec.path == "" || rec.oldPath == "" {
		return nil, filterReasonEmptyPath
	}
	newInside, newRel := subtreeRel(root, rec.path)
	oldInside, oldRel := subtreeRel(root, rec.oldPath)

	// One bulk predicate call for the sides inside the subtree: they share the
	// subscription's user, and the shared authz client caches bulk results.
	var need []string
	if newInside {
		need = append(need, rec.path)
	}
	if oldInside {
		need = append(need, rec.oldPath)
	}
	var vis map[string]bool
	if len(need) > 0 {
		if vis = visible(need); vis == nil {
			return nil, filterReasonAuthzError
		}
	}
	newVisible := newInside && vis[rec.path]
	oldVisible := oldInside && vis[rec.oldPath]

	switch {
	case oldVisible && newVisible:
		ev := cloneWatchEvent(rec.ev)
		ev.Path = newRel
		ev.OldPath = oldRel
		return ev, ""
	case oldVisible:
		// The object left everything the user can see: a deletion at the
		// previous (relative) path, without the foreign new location.
		typ := eventsSynthType(rec.typ, true)
		return synthesizeEventsHalf(rec, typ, oldRel), ""
	case newVisible:
		// The object entered the visible scope: a creation at the new
		// location, without the foreign previous path.
		typ := eventsSynthType(rec.typ, false)
		return synthesizeEventsHalf(rec, typ, newRel), ""
	}
	// Neither side is visible.
	if isAncestorOrEqual(root, rec.oldPath) {
		// The moved path is the mount root itself or its ancestor: the whole
		// subtree is gone for this subscriber (deletion of "/").
		typ := eventsSynthType(rec.typ, true)
		return synthesizeEventsHalf(rec, typ, "/"), ""
	}
	if !oldInside && !newInside {
		return nil, filterReasonOutsideSubtree
	}
	return nil, filterReasonAuthz
}

// synthesizeEventsHalf builds the synthesized event of a move seen from one
// side only, with the given type and relative path p (p == "/" is the deletion
// of the mount root itself). A deletion zeroes parent and name — there is no
// visible location to name; a creation keeps the record's parent and name,
// which describe the new location (redis_event.go publishes them as the
// destination parent/name of the move).
func synthesizeEventsHalf(rec *eventsRecord, typ pb.WatchEventType, p string) *pb.WatchEvent {
	ev := cloneWatchEvent(rec.ev)
	ev.Type = typ
	ev.Path = p
	ev.OldPath = ""
	if isEventsDeletedType(typ) {
		ev.Parent = 0
		ev.Name = ""
	}
	return ev
}

// cloneWatchEvent copies the record's template so per-subscription adjustments
// never touch the shared record (many subscriptions read one ring slot).
func cloneWatchEvent(ev *pb.WatchEvent) *pb.WatchEvent {
	out := &pb.WatchEvent{
		Type:    ev.Type,
		Inode:   ev.Inode,
		Parent:  ev.Parent,
		Name:    ev.Name,
		Path:    ev.Path,
		OldPath: ev.OldPath,
		Size:    ev.Size,
		MtimeNs: ev.MtimeNs,
		Mode:    ev.Mode,
		Uuid:    ev.Uuid,
	}
	if len(ev.Xattrs) > 0 {
		out.Xattrs = make(map[string][]byte, len(ev.Xattrs))
		for k, v := range ev.Xattrs {
			out.Xattrs[k] = v
		}
	}
	return out
}
