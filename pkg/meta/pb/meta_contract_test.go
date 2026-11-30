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

package pb

// Contract pins of add-watch-events-rpc (invariant I1): the pre-existing
// MetaServiceClient methods keep their names and wire paths, and the new
// Watch* frames have exactly the shape fixed by the design (field names,
// numbers, kinds, enum values, the `frame` oneof). Changing any of these is a
// breaking contract change and must fail this test first.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// legacyClientMethods is the MetaServiceClient surface as it existed before
// add-watch-events-rpc (everything below except WatchEvents). It is the
// "existing methods preserved" baseline: each name must stay present on the
// client interface.
var legacyClientMethods = []string{
	// --- Lifecycle ---
	"Init", "Load", "NewSession", "CloseSession", "FlushSession", "GetSession", "ListSessions", "CleanStaleSessions",
	// --- Core operations ---
	"StatFS", "Lookup", "Resolve", "Access", "GetAttr", "SetAttr", "CheckSetAttr", "Mknod", "Mkdir", "Create",
	"Open", "Close", "Unlink", "Rmdir", "Rename", "Link", "Symlink", "ReadLink", "Truncate", "Fallocate", "Readdir",
	// --- Data path ---
	"Read", "Write", "NewSlice", "InvalidateChunkCache", "CopyFileRange", "ResolveFileKey", "RotateFileKey",
	"RotateFileKeysByPaths",
	// --- Locks ---
	"Flock", "Getlk", "Setlk", "ListLocks",
	// --- Xattrs ---
	"GetXattr", "SetXattr", "RemoveXattr", "ListXattr",
	// --- Directory ---
	"GetParents", "GetDirStat",
	// --- ACL ---
	"SetFacl", "GetFacl",
	// --- Tokens ---
	"StoreToken", "UpdateToken", "LoadToken", "DeleteTokens", "ListTokens",
	// --- Admin operations ---
	"GetFormat", "Remove", "BatchUnlink", "GetSummary", "GetTreeSummary", "Clone", "GetPaths", "Check",
	"CompactAll", "Compact", "ListSlices", "CleanupSlices", "ScanSlices", "HandleQuota", "ScanUserGroupUsage",
	"Chroot", "CleanupTrashBefore", "CleanupDetachedNodesBefore", "ScanDeletedObject", "ScanChangelog",
	// --- DirHandler (stateful) ---
	"NewDirHandler", "DirHandlerList", "DirHandlerInsert", "DirHandlerDelete", "DirHandlerClose",
	// --- Streaming Dump/Load ---
	"DumpMeta", "LoadMeta", "DumpMetaV2", "LoadMetaV2",
}

// TestMetaServiceExistingMethodsPreserved (add-watch-events-rpc I1): the
// WatchEvents addition is purely additive — every pre-existing client method
// is still on MetaServiceClient, and the wire paths of the service keep their
// names (renames/renumberings would break existing clients).
func TestMetaServiceExistingMethodsPreserved(t *testing.T) {
	iface := reflect.TypeOf((*MetaServiceClient)(nil)).Elem()
	present := make(map[string]struct{}, iface.NumMethod())
	for i := 0; i < iface.NumMethod(); i++ {
		present[iface.Method(i).Name] = struct{}{}
	}

	for _, name := range legacyClientMethods {
		require.Contains(t, present, name, "legacy MetaServiceClient method %q must stay on the interface", name)
	}
	require.Contains(t, present, "WatchEvents", "the new streaming method must be on the interface")

	// The full method names are the wire paths of the service descriptor
	// (unary + streams); the legacy ones must be unchanged.
	require.Equal(t, "/pb.MetaService/WatchEvents", MetaService_WatchEvents_FullMethodName)
	for _, full := range []string{
		MetaService_GetAttr_FullMethodName,
		MetaService_SetAttr_FullMethodName,
		MetaService_Mkdir_FullMethodName,
		MetaService_Rename_FullMethodName,
		MetaService_ScanSlices_FullMethodName,
		MetaService_ScanDeletedObject_FullMethodName,
		MetaService_ScanChangelog_FullMethodName,
		MetaService_DumpMeta_FullMethodName,
		MetaService_LoadMetaV2_FullMethodName,
	} {
		parts := strings.SplitN(strings.TrimPrefix(full, "/"), "/", 2)
		require.Len(t, parts, 2, "full method name %q must be /pkg.Service/Method", full)
		require.Equal(t, "pb.MetaService", parts[0], "legacy rpc %q must stay in the MetaService service", full)
		require.Contains(t, present, parts[1], "wire path %q must match an interface method", full)
	}

	// The service descriptor must cover exactly the interface's streaming
	// surface for WatchEvents: a server-streaming rpc with the same payload.
	for _, stream := range MetaService_ServiceDesc.Streams {
		if stream.StreamName == "WatchEvents" {
			require.True(t, stream.ServerStreams, "WatchEvents must stay server-streaming")
			require.False(t, stream.ClientStreams, "WatchEvents must not become bidirectional")
			return
		}
	}
	t.Fatal("MetaService_ServiceDesc must register the WatchEvents stream")
}

// requireProtoField pins one proto field of a message: name → number and kind
// (the wire contract the bridge, the meta-proxy and the client all rely on).
func requireProtoField(t *testing.T, msg protoreflect.ProtoMessage, name string, num protoreflect.FieldNumber, kind protoreflect.Kind) {
	t.Helper()
	md := msg.ProtoReflect().Descriptor()
	fd := md.Fields().ByName(protoreflect.Name(name))
	require.NotNil(t, fd, "field %q is missing on %s", name, md.FullName())
	require.Equal(t, num, fd.Number(), "field %q of %s changed its number", name, md.FullName())
	require.Equal(t, kind, fd.Kind(), "field %q of %s changed its kind", name, md.FullName())
}

// TestWatchEventsContractShape: the Watch* frames carry exactly the shape of
// the design's proto fragment — field names, numbers and kinds, the enum
// values (WatchEventType 0 reserved, payload values 1-7; reject reasons
// EXPIRED=1, INVALID=2), the `frame` oneof on the response, and every frame
// variant survives a marshal/unmarshal round-trip into the same oneof arm.
func TestWatchEventsContractShape(t *testing.T) {
	// WatchEventsRequest{protocol_version = 1, cursor = 2}: the client speaks
	// a protocol version and resumes from an opaque cursor (empty = tail).
	req := &WatchEventsRequest{ProtocolVersion: 1, Cursor: []byte("1-1")}
	require.EqualValues(t, 1, req.GetProtocolVersion())
	require.Equal(t, []byte("1-1"), req.GetCursor())
	requireProtoField(t, req, "protocol_version", 1, protoreflect.Uint32Kind)
	requireProtoField(t, req, "cursor", 2, protoreflect.BytesKind)

	// WatchStarted{cursor = 1, heartbeat_interval_ms = 2}: resume point and
	// the server's heartbeat period (client times out after three misses).
	started := &WatchStarted{Cursor: []byte("0-0"), HeartbeatIntervalMs: 30000}
	require.Equal(t, []byte("0-0"), started.GetCursor())
	require.EqualValues(t, 30000, started.GetHeartbeatIntervalMs())
	requireProtoField(t, started, "cursor", 1, protoreflect.BytesKind)
	requireProtoField(t, started, "heartbeat_interval_ms", 2, protoreflect.Uint32Kind)

	// WatchEventBatch{events = 1, cursor = 2}: a filtered batch plus the id of
	// the last considered stream record.
	batch := &WatchEventBatch{
		Events: []*WatchEvent{{
			Type:    WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED,
			Inode:   7,
			Parent:  1,
			Name:    "b.exr",
			Path:    "/b.exr",
			OldPath: "/a.exr",
			Size:    42,
			MtimeNs: 1_000_000_000,
			Mode:    0o644,
			Uuid:    "u-1",
			Xattrs:  map[string][]byte{"acl": {1}},
		}},
		Cursor: []byte("1-2"),
	}
	require.Len(t, batch.GetEvents(), 1)
	require.Equal(t, WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, batch.GetEvents()[0].GetType())
	require.Equal(t, "/a.exr", batch.GetEvents()[0].GetOldPath())
	requireProtoField(t, batch, "events", 1, protoreflect.MessageKind)
	requireProtoField(t, batch, "cursor", 2, protoreflect.BytesKind)

	// WatchEvent (the payload the bridge fills, design D-06): fields 1-11 in
	// the design order; xattrs stay a map<string, bytes>.
	ev := batch.GetEvents()[0]
	requireProtoField(t, ev, "type", 1, protoreflect.EnumKind)
	requireProtoField(t, ev, "inode", 2, protoreflect.Uint64Kind)
	requireProtoField(t, ev, "parent", 3, protoreflect.Uint64Kind)
	requireProtoField(t, ev, "name", 4, protoreflect.StringKind)
	requireProtoField(t, ev, "path", 5, protoreflect.StringKind)
	requireProtoField(t, ev, "old_path", 6, protoreflect.StringKind)
	requireProtoField(t, ev, "size", 7, protoreflect.Uint64Kind)
	requireProtoField(t, ev, "mtime_ns", 8, protoreflect.Int64Kind)
	requireProtoField(t, ev, "mode", 9, protoreflect.Uint32Kind)
	requireProtoField(t, ev, "uuid", 10, protoreflect.StringKind)
	xattrs := ev.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name("xattrs"))
	require.NotNil(t, xattrs, "WatchEvent.xattrs is missing")
	require.Equal(t, protoreflect.FieldNumber(11), xattrs.Number())
	require.True(t, xattrs.IsMap(), "WatchEvent.xattrs must stay a map<string, bytes>")

	// WatchCursorRejected{reason = 1}: enum only, no free text (D-08).
	rejected := &WatchCursorRejected{Reason: WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED}
	require.Equal(t, WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED, rejected.GetReason())
	requireProtoField(t, rejected, "reason", 1, protoreflect.EnumKind)
	require.EqualValues(t, 0, WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_UNSPECIFIED)
	require.EqualValues(t, 1, WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED)
	require.EqualValues(t, 2, WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_INVALID)

	// WatchHeartbeat{cursor = 1}: the last considered record at frame time.
	hb := &WatchHeartbeat{Cursor: []byte("1-3")}
	require.Equal(t, []byte("1-3"), hb.GetCursor())
	requireProtoField(t, hb, "cursor", 1, protoreflect.BytesKind)

	// enum WatchEventType (D-05): 0 is reserved and never sent, the payload
	// values are fixed 1-7 (the outbox EventType mapping of the design).
	require.EqualValues(t, 0, WatchEventType_WATCH_EVENT_TYPE_UNKNOWN)
	require.EqualValues(t, 1, WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED)
	require.EqualValues(t, 2, WatchEventType_WATCH_EVENT_TYPE_DIR_CREATED)
	require.EqualValues(t, 3, WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED)
	require.EqualValues(t, 4, WatchEventType_WATCH_EVENT_TYPE_DIR_DELETED)
	require.EqualValues(t, 5, WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED)
	require.EqualValues(t, 6, WatchEventType_WATCH_EVENT_TYPE_DIR_MOVED)
	require.EqualValues(t, 7, WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN)

	// oneof `frame` (D-04): started=1, events=2, cursor_rejected=3,
	// heartbeat=4 — every frame field lives in that oneof.
	respDesc := (&WatchEventsResponse{}).ProtoReflect().Descriptor()
	for name, num := range map[string]protoreflect.FieldNumber{
		"started":         1,
		"events":          2,
		"cursor_rejected": 3,
		"heartbeat":       4,
	} {
		fd := respDesc.Fields().ByName(protoreflect.Name(name))
		require.NotNil(t, fd, "WatchEventsResponse field %q is missing", name)
		require.Equal(t, num, fd.Number(), "WatchEventsResponse field %q changed its number", name)
		require.NotNil(t, fd.ContainingOneof(), "WatchEventsResponse field %q must live in the oneof", name)
		require.Equal(t, protoreflect.Name("frame"), fd.ContainingOneof().Name())
	}

	// Round-trip: each frame variant marshals, unmarshals into the same oneof
	// arm and keeps exactly one arm set.
	variants := []struct {
		name  string
		frame *WatchEventsResponse
		arm   interface{}
	}{
		{"started", &WatchEventsResponse{Frame: &WatchEventsResponse_Started{Started: started}}, &WatchEventsResponse_Started{}},
		{"events", &WatchEventsResponse{Frame: &WatchEventsResponse_Events{Events: batch}}, &WatchEventsResponse_Events{}},
		{"cursor_rejected", &WatchEventsResponse{Frame: &WatchEventsResponse_CursorRejected{CursorRejected: rejected}}, &WatchEventsResponse_CursorRejected{}},
		{"heartbeat", &WatchEventsResponse{Frame: &WatchEventsResponse_Heartbeat{Heartbeat: hb}}, &WatchEventsResponse_Heartbeat{}},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			raw, err := proto.Marshal(v.frame)
			require.NoError(t, err)
			var got WatchEventsResponse
			require.NoError(t, proto.Unmarshal(raw, &got))
			require.True(t, proto.Equal(v.frame, &got), "frame must survive the wire round-trip unchanged")
			require.IsType(t, v.arm, got.GetFrame(), "exactly the sent oneof arm must be set")
		})
	}
}
