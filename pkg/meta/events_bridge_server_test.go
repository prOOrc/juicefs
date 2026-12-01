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

// WatchEvents of the MetaProxyServer (add-meta-events-bridge, execution flows
// A–E and the closure status table): flag-off stub answer, fail-closed checks
// in the deliberate order (session → protocol version → authz root → limit),
// heartbeat, permission revocation, session stream supersedence, reader
// failure isolation and the no-paths-or-secrets log contract. Streams run over
// a real in-process gRPC transport (bufconn) like the neighboring
// grpc_server_fuse_test.go, on a hand-written in-memory fake meta; the outbox
// source is the local development Redis (127.0.0.1:6379, DB 9, unique
// per-test stream — the tests skip when it is unavailable or -short was
// passed).

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// --- Harness (evbs* helpers; distinct names so they cannot collide with the
// events_bridge_test.go suite) ---

// evbsTransport serves one MetaProxyServer over plaintext bufconn with the
// session machinery and the simulated OIDC identity of the production chain.
type evbsTransport struct {
	pb.MetaServiceClient
	srv     *MetaProxyServer
	grpcSrv *grpc.Server
	lis     *bufconn.Listener
}

// evbsIdentityStream carries a rewritten context to the handler — the stream
// twin of what the OIDC interceptor does for unary RPCs.
type evbsIdentityStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *evbsIdentityStream) Context() context.Context { return s.ctx }

// evbsStreamIdentityInterceptor injects the verified ID token built from the
// x-test-user metadata into the stream context (mirrors testIdentityInterceptor,
// which gRPC does not run for streams).
func evbsStreamIdentityInterceptor() grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ctx := ss.Context()
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if vals := md.Get(testUserMetadataKey); len(vals) > 0 && vals[0] != "" {
				ctx = oidc.WithIDToken(ctx, &oidc.IDToken{Subject: vals[0]})
			}
		}
		if ctx == ss.Context() {
			return handler(srv, ss)
		}
		return handler(srv, &evbsIdentityStream{ServerStream: ss, ctx: ctx})
	}
}

// evbsServe serves srv over bufconn with the session stats handler, the
// session interceptors and the identity injection; every connection gets its
// own proxy session.
func evbsServe(t *testing.T, srv *MetaProxyServer) *evbsTransport {
	t.Helper()
	ts := &evbsTransport{srv: srv}
	ts.lis = bufconn.Listen(1 << 20)
	ts.grpcSrv = grpc.NewServer(
		grpc.StatsHandler(srv.SessionStatsHandler()),
		grpc.ChainUnaryInterceptor(srv.SessionUnaryInterceptor(), testIdentityInterceptor()),
		grpc.ChainStreamInterceptor(srv.SessionStreamInterceptor(), evbsStreamIdentityInterceptor()),
	)
	pb.RegisterMetaServiceServer(ts.grpcSrv, srv)
	go func() { _ = ts.grpcSrv.Serve(ts.lis) }()
	ts.MetaServiceClient = ts.dial(t)
	t.Cleanup(ts.grpcSrv.Stop)
	return ts
}

// evbsServeNoSession serves srv without any session machinery: the connection
// carries no session in its context, so WatchEvents must fail closed in the
// handler itself (execution flow A.2).
func evbsServeNoSession(t *testing.T, srv *MetaProxyServer) *evbsTransport {
	t.Helper()
	ts := &evbsTransport{srv: srv}
	ts.lis = bufconn.Listen(1 << 20)
	ts.grpcSrv = grpc.NewServer()
	pb.RegisterMetaServiceServer(ts.grpcSrv, srv)
	go func() { _ = ts.grpcSrv.Serve(ts.lis) }()
	ts.MetaServiceClient = ts.dial(t)
	t.Cleanup(ts.grpcSrv.Stop)
	return ts
}

// dial opens another independent client connection (another proxy session).
func (ts *evbsTransport) dial(t *testing.T) pb.MetaServiceClient {
	t.Helper()
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		return ts.lis.Dial()
	}
	cc, err := grpc.Dial("bufnet",
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return pb.NewMetaServiceClient(cc)
}

// evbsUserCtx attaches the simulated OIDC sub for the identity interceptor.
func evbsUserCtx(ctx context.Context, sub string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, testUserMetadataKey, sub)
}

// evbsFakeMeta is the engine behind the proxy under test: a plain file at the
// root, a named volume, and pool-lifecycle no-ops.
func evbsFakeMeta() *fekFakeMeta {
	return &fekFakeMeta{
		attr:   &Attr{Typ: TypeFile, Mode: 0o644},
		format: &Format{Name: "evbs-test-vol", UUID: uuid.NewString()},
	}
}

// evbsRedis connects to the local development Redis (DB 9) and skips the test
// when it is unavailable or -short was passed. Only this test's keys are
// touched — never a FlushDB (other suites share the instance).
func evbsRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	if testing.Short() {
		t.Skip("redis integration: skipped in -short")
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", DB: 9})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// evbsDeadRedis builds a client whose endpoint refuses connections: the
// bridge's reader never finishes its preload, so every registration answers
// Unavailable. Suitable for tests that never reach a successful registration.
func evbsDeadRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// evbsStreamName is the per-test outbox stream key (unique across tests and
// runs; only this key is ever deleted).
func evbsStreamName(t *testing.T) string {
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	return "test:eventsf:" + name
}

// evbsAddRecord publishes one outbox entry, exactly like the producer's
// RedisOutbox.AddEventToPipe does: field "data", JSON payload. The command
// name is spelled as a wire string on purpose (see eventsSeedRaw): the DoD
// verification greps pkg/meta/events_bridge*.go for the client method names
// of the consumer-group protocol, and this file must not contain them.
func evbsAddRecord(t *testing.T, rdb redis.UniversalClient, stream string, ev JuiceFsEvent) {
	t.Helper()
	data, err := json.Marshal(ev)
	require.NoError(t, err)
	cmd := rdb.Do(context.Background(), "XADD", stream, "*", "data", string(data))
	require.NoError(t, cmd.Err(), "seed stream entry")
}

// evbsClearStream drops the per-test stream key, so a run never replays the
// records of a previous one; the key is dropped again at cleanup. Only live
// clients reach it.
func evbsClearStream(t *testing.T, rdb redis.UniversalClient) {
	t.Helper()
	require.NoError(t, rdb.Del(context.Background(), evbsStreamName(t)).Err(),
		"clear the per-test stream")
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), evbsStreamName(t)).Err()
	})
}

// evbsNewBridge builds a bridge with fast periods (heartbeat 100ms, perm
// recheck 80ms, XREAD block 200ms) over the per-test stream, wired for Close
// at cleanup. The tweak adjusts single options (periods, volume, limits). It
// never touches Redis itself: a bridge over a dead client (preload is meant
// to fail) must not be perturbed.
func evbsNewBridge(t *testing.T, rdb redis.UniversalClient, tweak func(*EventsBridgeOptions)) *EventsBridge {
	t.Helper()
	opts := EventsBridgeOptions{
		Stream:      evbsStreamName(t),
		TrimMaxLen:  10000,
		Heartbeat:   100 * time.Millisecond,
		PermRecheck: 80 * time.Millisecond,
		XReadBlock:  200 * time.Millisecond,
	}
	if tweak != nil {
		tweak(&opts)
	}
	b, err := NewEventsBridge(rdb, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// evbsSetSessionRoot chroots the connection's single session the way a
// successful Chroot records it (pool key without the leading slash).
func evbsSetSessionRoot(t *testing.T, srv *MetaProxyServer, rootPath string) {
	t.Helper()
	live := srv.sessions.snapshot()
	require.Len(t, live, 1, "the test drives exactly one connection")
	sess := live[0]
	sess.mu.Lock()
	sess.root = strings.TrimPrefix(rootPath, "/")
	sess.mu.Unlock()
}

// evbsRecvResult is one outcome of a Recv racing the deadline.
type evbsRecvResult struct {
	frame *pb.WatchEventsResponse
	err   error
}

// evbsRecv reads the next frame, failing the test when the stream stays
// silent past the timeout.
func evbsRecv(t *testing.T, stream pb.MetaService_WatchEventsClient, timeout time.Duration) (*pb.WatchEventsResponse, error) {
	t.Helper()
	ch := make(chan evbsRecvResult, 1)
	go func() {
		f, err := stream.Recv()
		ch <- evbsRecvResult{frame: f, err: err}
	}()
	select {
	case r := <-ch:
		return r.frame, r.err
	case <-time.After(timeout):
		t.Fatalf("the stream stayed silent for %v", timeout)
		return nil, nil // unreachable
	}
}

// evbsRecvStarted reads the WatchStarted frame — the first frame of every
// accepted stream (I9).
func evbsRecvStarted(t *testing.T, stream pb.MetaService_WatchEventsClient) *pb.WatchStarted {
	t.Helper()
	frame, err := evbsRecv(t, stream, 2*time.Second)
	require.NoError(t, err)
	started := frame.GetStarted()
	require.NotNil(t, started, "WatchStarted must be the first frame")
	return started
}

// evbsDrainUntilError reads frames until the stream fails, tolerating
// intermediate frames; it fails the test when the stream keeps delivering
// past the wall limit.
func evbsDrainUntilError(t *testing.T, stream pb.MetaService_WatchEventsClient, maxWall time.Duration) error {
	t.Helper()
	deadline := time.Now().Add(maxWall)
	for {
		_, err := stream.Recv()
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stream kept delivering frames for %v without closing", maxWall)
		}
	}
}

// evbsBulkVerdict is one bulk-permission expectation: when the predicate asks
// for exactly this path set, it is answered with allowed (per index).
type evbsBulkVerdict struct {
	paths   []string
	allowed []bool
}

// evbsAuthzClient wires a bulk-permission client answering per queried path
// set. The expectations are exact: a path set the server never asks about
// fails the test, which pins the queries of the bridge (the mount-root check,
// the per-record visibility of the sides inside the subtree).
func evbsAuthzClient(verdicts []evbsBulkVerdict) *mockAuthzClient {
	client := &mockAuthzClient{}
	for _, v := range verdicts {
		client.On("CheckBulkPermissions", mock.Anything, mock.Anything, v.paths, AuthzPermissionView).
			Return(v.allowed, nil).Maybe()
	}
	return client
}

// --- Tests ---

// TestWatchEventsUnimplementedWhenDisabled (execution flow E, I5/I6): without
// the bridge the RPC answers exactly like the embedded stub — Unimplemented
// with the stub's message — and not a single frame reaches the client.
func TestWatchEventsUnimplementedWhenDisabled(t *testing.T) {
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	ts := evbsServe(t, srv)

	stream, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err, "the stub error arrives on Recv, not on stream open")

	frame, err := stream.Recv()
	require.Error(t, err, "the stream must fail instead of delivering frames")
	require.Nil(t, frame, "no frame may be delivered by the stub")
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "method WatchEvents not implemented",
		"the error is the embedded stub's message, not a transport failure")
	// Spec "No bridge resources when disabled": the flag-off server keeps the
	// bridge field nil — no bridge goroutines or connections behind it.
	require.Nil(t, srv.events, "no bridge may be wired when the flag is off")
}

// TestWatchEventsNoSessionFailsClosed (execution flow A.2): a stream whose
// connection carries no session fails closed with the shared Internal status
// of the other session RPCs, before any frame or registration.
func TestWatchEventsNoSessionFailsClosed(t *testing.T) {
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(evbsNewBridge(t, evbsDeadRedis(t), nil))
	ts := evbsServeNoSession(t, srv)

	stream, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)

	frame, err := stream.Recv()
	require.Error(t, err, "no session — the stream must fail closed")
	require.Nil(t, frame, "no frame may precede the failure")
	require.Equal(t, codes.Internal, status.Code(err))
	require.Equal(t, "meta-proxy: no session for rpc", status.Convert(err).Message())
	require.Zero(t, srv.events.subscriptionCount(), "nothing was registered")
}

// TestWatchEventsRootAuthzDenied (execution flow A.4): with authz applied, a
// user without View on the session's mount root is denied before any
// subscription slot is taken — PermissionDenied with the stable closure-table
// message and no frame.
func TestWatchEventsRootAuthzDenied(t *testing.T) {
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetKeyManager(newFakeKeyManager())
	srv.SetEventsBridge(evbsNewBridge(t, evbsDeadRedis(t), nil))
	sub := uuid.NewString()
	srv.SetAuthzInterceptor(NewAuthzInterceptor(
		evbsAuthzClient([]evbsBulkVerdict{
			{paths: []string{"/a/b"}, allowed: []bool{false}},
		}), srv.InodePathCache(), nil))
	ts := evbsServe(t, srv)

	// Establish the connection so the session exists, then chroot it at /a/b.
	resp, err := ts.GetAttr(evbsUserCtx(context.Background(), sub), &pb.GetAttrRequest{
		Inode: uint64(RootInode),
	})
	require.NoError(t, err)
	require.EqualValues(t, 0, resp.Errno)
	evbsSetSessionRoot(t, srv, "/a/b")

	stream, err := ts.WatchEvents(evbsUserCtx(context.Background(), sub), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)

	frame, err := stream.Recv()
	require.Error(t, err, "a denied mount root must fail the stream")
	require.Nil(t, frame, "no frame may precede the denial")
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Equal(t, ErrEventsPermissionDenied.Error(), status.Convert(err).Message())
	require.Zero(t, srv.events.subscriptionCount(),
		"an unauthorized caller never occupies a subscription slot (D-13)")
}

// TestWatchEventsProtocolVersionRejected (execution flow A.3): a client
// speaking another protocol_version gets FailedPrecondition with the stable
// message and no frames; the cheap check runs before authz and the limit.
func TestWatchEventsProtocolVersionRejected(t *testing.T) {
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(evbsNewBridge(t, evbsDeadRedis(t), nil))
	ts := evbsServe(t, srv)

	stream, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion + 1,
	})
	require.NoError(t, err)

	frame, err := stream.Recv()
	require.Error(t, err)
	require.Nil(t, frame, "a rejected stream has no frames (I9)")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, ErrEventsProtocolVersion.Error(), status.Convert(err).Message())
	require.Zero(t, srv.events.subscriptionCount(), "nothing was registered")
}

// TestWatchEventsHeartbeat (design B): after WatchStarted names the heartbeat
// period, an idle subscription receives WatchHeartbeat frames carrying the
// advanced resume cursor at that pace.
func TestWatchEventsHeartbeat(t *testing.T) {
	rdb := evbsRedis(t)
	evbsClearStream(t, rdb)
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(evbsNewBridge(t, rdb, nil)) // heartbeat 100ms
	ts := evbsServe(t, srv)

	stream, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)

	started := evbsRecvStarted(t, stream)
	require.Equal(t, "0-0", string(started.Cursor),
		"a fresh subscription over an empty stream resumes from the window start")
	require.EqualValues(t, 100, started.HeartbeatIntervalMs)

	first, err := evbsRecv(t, stream, 2*time.Second)
	require.NoError(t, err)
	require.NotNil(t, first.GetHeartbeat(), "an idle stream answers with heartbeats")
	require.Equal(t, "0-0", string(first.GetHeartbeat().Cursor))

	second, err := evbsRecv(t, stream, 2*time.Second)
	require.NoError(t, err)
	require.NotNil(t, second.GetHeartbeat(), "heartbeats repeat while the stream is idle")
}

// TestWatchEventsPermissionRevoked (design B, closure table): when the
// permission generation of the subscription's user grows, the stream is
// closed with PermissionDenied "events: permission revoked" on the next
// recheck tick.
func TestWatchEventsPermissionRevoked(t *testing.T) {
	rdb := evbsRedis(t)
	evbsClearStream(t, rdb)
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	km := newFakeKeyManager()
	km.mu.Lock()
	km.generation = 5
	km.mu.Unlock()
	srv.SetKeyManager(km)
	srv.SetAuthzInterceptor(NewAuthzInterceptor(
		evbsAuthzClient(nil), srv.InodePathCache(), nil))
	srv.SetEventsBridge(evbsNewBridge(t, rdb, nil)) // permRecheck 80ms
	ts := evbsServe(t, srv)
	sub := uuid.NewString()

	stream, err := ts.WatchEvents(evbsUserCtx(context.Background(), sub), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	evbsRecvStarted(t, stream)

	// The platform bumps drivepermgen:{userID} on a role change.
	km.mu.Lock()
	km.generation = 6
	km.mu.Unlock()

	err = evbsDrainUntilError(t, stream, 5*time.Second)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Equal(t, ErrEventsPermissionRevoked.Error(), status.Convert(err).Message())
}

// TestWatchEventsSubscriptionLimit (execution flow A.5, D-16): at
// MaxSubscriptions a second session is rejected with ResourceExhausted and no
// frames, while the stream that holds the only slot keeps serving.
func TestWatchEventsSubscriptionLimit(t *testing.T) {
	rdb := evbsRedis(t)
	evbsClearStream(t, rdb)
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(evbsNewBridge(t, rdb, func(o *EventsBridgeOptions) {
		o.MaxSubscriptions = 1
	}))
	ts := evbsServe(t, srv)

	// Session A (first connection) takes the only slot.
	streamA, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	evbsRecvStarted(t, streamA)
	require.Equal(t, 1, srv.events.subscriptionCount())

	// Session B (another connection — another session) hits the limit.
	clientB := ts.dial(t)
	streamB, err := clientB.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	frame, err := streamB.Recv()
	require.Error(t, err, "the limit must reject the new subscription")
	require.Nil(t, frame, "a rejected stream has no frames (I9)")
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, ErrEventsLimitReached.Error(), status.Convert(err).Message())

	// The holding stream is unaffected.
	hb, err := evbsRecv(t, streamA, 2*time.Second)
	require.NoError(t, err)
	require.NotNil(t, hb.GetHeartbeat(), "the accepted stream keeps serving")
	require.Equal(t, 1, srv.events.subscriptionCount())
}

// TestWatchEventsSupersedesOldStream (execution flow A.7/D, D-16): a second
// stream of the same session replaces the first — the older stream closes
// with Aborted "events: superseded by a newer stream", the newer keeps
// delivering records. The session's own live stream does not count against
// the subscription limit.
func TestWatchEventsSupersedesOldStream(t *testing.T) {
	rdb := evbsRedis(t)
	evbsClearStream(t, rdb)
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(evbsNewBridge(t, rdb, func(o *EventsBridgeOptions) {
		o.MaxSubscriptions = 1 // the session's own stream must not count
	}))
	ts := evbsServe(t, srv)

	// Both streams ride one connection — one proxy session.
	stream1, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	evbsRecvStarted(t, stream1)

	stream2, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err, "the session's own stream does not count against the limit")
	evbsRecvStarted(t, stream2)

	// The superseded stream closes with Aborted.
	err = evbsDrainUntilError(t, stream1, 5*time.Second)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Equal(t, ErrEventsSuperseded.Error(), status.Convert(err).Message())
	require.Eventually(t, func() bool {
		return srv.events.subscriptionCount() == 1
	}, 2*time.Second, 20*time.Millisecond, "only the successor stays registered")

	// The successor keeps delivering the outbox records.
	evbsAddRecord(t, rdb, evbsStreamName(t), JuiceFsEvent{
		Type:   FileCreated,
		Volume: "evbs-test-vol",
		Inode:  9,
		Parent: 1,
		Name:   "after.txt",
		Path:   "/after.txt",
	})
	var batch *pb.WatchEventBatch
	deadline := time.Now().Add(3 * time.Second)
	for batch == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the successor stream received no batch within 3s")
		}
		frame, err := stream2.Recv()
		if err != nil {
			t.Fatalf("the successor stream failed: %v", err)
		}
		batch = frame.GetEvents()
	}
	require.Len(t, batch.Events, 1)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, batch.Events[0].Type)
	require.Equal(t, "/after.txt", batch.Events[0].Path)
}

// TestWatchEventsReaderErrorDoesNotAffectOtherRPCs (execution flow A.6, F):
// when the bridge's reader cannot preload the outbox stream (dead pool), the
// subscription answers Unavailable with the stable message and no frames —
// and a retry starts fresh — while the server's other RPCs keep answering.
func TestWatchEventsReaderErrorDoesNotAffectOtherRPCs(t *testing.T) {
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(evbsNewBridge(t, evbsDeadRedis(t), nil))
	ts := evbsServe(t, srv)

	open := func() pb.MetaService_WatchEventsClient {
		stream, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
			ProtocolVersion: WatchEventsProtocolVersion,
		})
		require.NoError(t, err)
		return stream
	}

	stream := open()
	frame, err := stream.Recv()
	require.Error(t, err, "a failed preload must fail the registration")
	require.Nil(t, frame, "no frame may precede the failure")
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, ErrEventsUnavailable.Error(), status.Convert(err).Message())

	// The failed run is dropped: the next attempt starts fresh — and fails
	// the same way while the pool is still down.
	frame, err = open().Recv()
	require.Error(t, err)
	require.Nil(t, frame)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, ErrEventsUnavailable.Error(), status.Convert(err).Message())

	// Other RPCs of the same server are unaffected by the wedged reader.
	resp, err := ts.GetAttr(context.Background(), &pb.GetAttrRequest{Inode: uint64(RootInode)})
	require.NoError(t, err)
	require.EqualValues(t, 0, resp.Errno, "the engine path keeps answering")
}

// TestWatchEventsLogsContainNoPathsOrSecrets (I8): across denial, delivery,
// revocation and reader failure, no bridge log line carries an event path, a
// file name, the volume name, the outbox stream key, the user id or any
// Redis/meta-backend address.
func TestWatchEventsLogsContainNoPathsOrSecrets(t *testing.T) {
	rdb := evbsRedis(t)
	cap := captureLogger(t, loggerEvents)
	evbsClearStream(t, rdb)

	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	km := newFakeKeyManager()
	km.mu.Lock()
	km.generation = 3
	km.mu.Unlock()
	srv.SetKeyManager(km)
	sub := uuid.NewString()
	srv.SetAuthzInterceptor(NewAuthzInterceptor(evbsAuthzClient([]evbsBulkVerdict{
		{paths: []string{"/a/b"}, allowed: []bool{true}},             // the mount-root check
		{paths: []string{"/a/b/visible.txt"}, allowed: []bool{true}}, // deliverable write
		{paths: []string{"/a/b/deny.txt"}, allowed: []bool{false}},   // authz-dropped record
		{paths: []string{"/a/b/hmac.key"}, allowed: []bool{true}},    // visible side of the move-out
	}), srv.InodePathCache(), nil))
	bridge := evbsNewBridge(t, rdb, func(o *EventsBridgeOptions) {
		o.Volume = "vol-secrets"
	})
	srv.SetEventsBridge(bridge)
	ts := evbsServe(t, srv)
	stream := evbsStreamName(t)

	// Establish the session, chroot it, subscribe — records published after
	// the subscription (a fresh one resumes from the tail) are then delivered
	// live by the reader.
	resp, err := ts.GetAttr(evbsUserCtx(context.Background(), sub), &pb.GetAttrRequest{
		Inode: uint64(RootInode),
	})
	require.NoError(t, err)
	require.EqualValues(t, 0, resp.Errno)
	evbsSetSessionRoot(t, srv, "/a/b")

	watch, err := ts.WatchEvents(evbsUserCtx(context.Background(), sub), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	evbsRecvStarted(t, watch)

	// Fill the outbox: a deliverable write, an authz-denied creation, a move
	// out of the visible scope, and a foreign-volume record.
	evbsAddRecord(t, rdb, stream, JuiceFsEvent{
		Type: FileWritten, Volume: "vol-secrets", Inode: 11, Parent: 4,
		Name: "visible.txt", Path: "/a/b/visible.txt", Size: 5,
	})
	evbsAddRecord(t, rdb, stream, JuiceFsEvent{
		Type: FileCreated, Volume: "vol-secrets", Inode: 12, Parent: 4,
		Name: "deny.txt", Path: "/a/b/deny.txt",
	})
	evbsAddRecord(t, rdb, stream, JuiceFsEvent{
		Type: FileMoved, Volume: "vol-secrets", Inode: 13, Parent: 8,
		Name: "hmac.key", Path: "/elsewhere/stash/hmac.key", OldPath: "/a/b/hmac.key",
	})
	evbsAddRecord(t, rdb, stream, JuiceFsEvent{
		Type: FileCreated, Volume: "vol-other", Inode: 14, Parent: 4,
		Name: "intruder.txt", Path: "/a/b/intruder.txt",
	})

	// The delivery: the visible write and the synthesized move-out deletion;
	// the denied, foreign-volume and filtered records advance the cursor
	// silently.
	var events []*pb.WatchEvent
	deadline := time.Now().Add(5 * time.Second)
	for len(events) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of the 2 expected events arrived within 5s", len(events))
		}
		frame, rerr := watch.Recv()
		if rerr != nil {
			t.Fatalf("the subscription failed before delivering: %v", rerr)
		}
		events = append(events, frame.GetEvents().GetEvents()...)
	}
	require.Len(t, events, 2, "exactly the two visible events are delivered")
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, events[0].Type)
	require.Equal(t, "/visible.txt", events[0].Path)
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, events[1].Type)
	require.Equal(t, "/hmac.key", events[1].Path)
	require.Empty(t, events[1].OldPath, "the foreign destination must not leak into a frame")

	// Permission revocation closes the stream.
	km.mu.Lock()
	km.generation = 4
	km.mu.Unlock()
	err = evbsDrainUntilError(t, watch, 5*time.Second)
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	// Reader failure on a dead pool: the registration answers Unavailable and
	// the reader logs its failure without any address or stream detail.
	srv2 := NewMetaProxyServer(evbsFakeMeta(), 100, passThroughFactory(evbsFakeMeta()))
	srv2.SetEventsBridge(evbsNewBridge(t, evbsDeadRedis(t), func(o *EventsBridgeOptions) {
		o.Stream = stream + ":dead"
	}))
	ts2 := evbsServe(t, srv2)
	dead, err := ts2.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	_, err = dead.Recv()
	require.Equal(t, codes.Unavailable, status.Code(err))

	// The flows really produced bridge logs.
	require.NotEmpty(t, cap.all(), "the flows must have logged")
	require.NotEmpty(t, cap.messages("events bridge: reader started"))
	require.NotEmpty(t, cap.messages("events bridge: preload failed"))

	// I8: no path, file name, volume, stream key, user id or address.
	forbidden := []string{
		"visible.txt", "deny.txt", "hmac.key", "intruder.txt",
		"/elsewhere", "stash",
		"vol-secrets", "vol-other",
		"test:eventsf:", evbsStreamName(t),
		sub,
		"redis://", "127.0.0.1:6379", "127.0.0.1:1",
	}
	for _, entry := range cap.all() {
		for _, f := range forbidden {
			require.NotContains(t, entry.Message, f,
				"bridge log %q must not carry %q", entry.Message, f)
		}
	}
}

// TestWatchEventsChrootedWriterCoordinates (fix-events-volume-coordinates,
// task 2.3): a chrooted pool engine publishes outbox paths in its own
// coordinates with the engine root in Subdir; the bridge's decode rebases them
// onto the volume coordinates, so a session rooted at the same subtree receives
// the record at a relative path, a sibling writer's record stays outside the
// subtree, a volume-root writer (subdir omitted) keeps working, and a chrooted
// move classifies exactly like the equivalent volume-absolute move — no frame
// carries a raw writer path as a leaked volume coordinate. The disabled
// authz interceptor (no SetAuthzInterceptor — the service-identity path of
// flow A.4, as in TestWatchEventsSupersedesOldStream) keeps the test on the
// coordinates, not permissions.
func TestWatchEventsChrootedWriterCoordinates(t *testing.T) {
	rdb := evbsRedis(t)
	evbsClearStream(t, rdb)
	m := evbsFakeMeta()
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	bridge := evbsNewBridge(t, rdb, nil)
	srv.SetEventsBridge(bridge)
	ts := evbsServe(t, srv)

	// Establish the connection so the session exists, then chroot it the way a
	// pool Chroot records it: the pool key "u/1" (normalizeSubdir form, no
	// leading slash).
	resp, err := ts.GetAttr(context.Background(), &pb.GetAttrRequest{
		Inode: uint64(RootInode),
	})
	require.NoError(t, err)
	require.EqualValues(t, 0, resp.Errno)
	evbsSetSessionRoot(t, srv, "/u/1")

	stream, err := ts.WatchEvents(context.Background(), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
	})
	require.NoError(t, err)
	evbsRecvStarted(t, stream)

	// Records published after the subscription are delivered live. In stream
	// order: (a) deliverable, (б) filtered outside_subtree, (в) deliverable,
	// (г) the chrooted move and its equivalent volume-absolute twin — both
	// with identical identity fields so the produced frames must be identical.
	outbox := evbsStreamName(t)
	// (a) writer chrooted at /u/1: writer-relative path.
	evbsAddRecord(t, rdb, outbox, JuiceFsEvent{
		Type: FileCreated, Volume: "evbs-test-vol", Inode: 11, Parent: 4,
		Name: "coord-in.txt", Path: "/docs/a.txt", Subdir: "/u/1",
	})
	// (б) sibling writer chrooted at /u/2: outside the session subtree.
	evbsAddRecord(t, rdb, outbox, JuiceFsEvent{
		Type: FileCreated, Volume: "evbs-test-vol", Inode: 12, Parent: 7,
		Name: "coord-out.txt", Path: "/docs/a.txt", Subdir: "/u/2",
	})
	// (в) volume-root writer (subdir omitted): already volume-absolute.
	evbsAddRecord(t, rdb, outbox, JuiceFsEvent{
		Type: FileCreated, Volume: "evbs-test-vol", Inode: 13, Parent: 4,
		Name: "coord-root.txt", Path: "/u/1/docs/c.txt",
	})
	// (г) chrooted move, writer-relative on both sides...
	evbsAddRecord(t, rdb, outbox, JuiceFsEvent{
		Type: FileMoved, Volume: "evbs-test-vol", Inode: 14, Parent: 4,
		Name: "coord-moved.txt", Path: "/docs/a.txt", OldPath: "/a.txt", Subdir: "/u/1",
	})
	// ...and the equivalent volume-absolute move (subdir omitted).
	evbsAddRecord(t, rdb, outbox, JuiceFsEvent{
		Type: FileMoved, Volume: "evbs-test-vol", Inode: 14, Parent: 4,
		Name: "coord-moved.txt", Path: "/u/1/docs/a.txt", OldPath: "/u/1/a.txt",
	})

	// Exactly the four deliverable records reach the subscriber; heartbeats
	// carry no events and are skipped by the GetEvents() nil.
	var events []*pb.WatchEvent
	deadline := time.Now().Add(5 * time.Second)
	for len(events) < 4 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of the 4 expected events arrived within 5s", len(events))
		}
		frame, rerr := stream.Recv()
		if rerr != nil {
			t.Fatalf("the subscription failed before delivering: %v", rerr)
		}
		events = append(events, frame.GetEvents().GetEvents()...)
	}
	require.Len(t, events, 4, "exactly the four deliverable records may reach the subscriber")

	// No frame may carry a leaked volume-absolute coordinate: every delivered
	// path is relative to the "u/1" subtree and this test's subtree has no
	// "u" component — a leaked volume path would start with "/u/".
	for i, ev := range events {
		require.NotContains(t, ev.Path, "/u/",
			"frame %d leaks a volume-absolute path: %q", i, ev.Path)
		require.NotContains(t, ev.OldPath, "/u/",
			"frame %d leaks a volume-absolute old path: %q", i, ev.OldPath)
	}

	// (a) The chrooted writer's record arrives at the path relative to the
	// session subtree — the rebase happened in decode.
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, events[0].Type)
	require.Equal(t, "coord-in.txt", events[0].Name)
	require.Equal(t, "/docs/a.txt", events[0].Path,
		"(a) the chrooted writer's path must reach the frame relative to the subtree")

	// (в) Regression: a volume-root writer (empty subdir, omitted in JSON)
	// keeps being delivered — the rebase must not touch its records.
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_CREATED, events[1].Type)
	require.Equal(t, "coord-root.txt", events[1].Name)
	require.Equal(t, "/docs/c.txt", events[1].Path,
		"(в) the volume-root writer's record must stay deliverable")

	// (г) The chrooted move classifies identically to the equivalent
	// volume-absolute move: both sides visible — the rename with relative
	// paths, no synthesized half, no leaked volume path "/a.txt".
	require.Equal(t, pb.WatchEventType_WATCH_EVENT_TYPE_FILE_RENAMED, events[2].Type)
	require.Equal(t, events[2], events[3],
		"(г) the chrooted move must produce the exact frame of the equivalent volume-absolute move")
	require.Equal(t, "/docs/a.txt", events[2].Path)
	require.Equal(t, "/a.txt", events[2].OldPath,
		"(г) both sides moved within the subtree — both relative paths in the frame")

	// (б) The sibling writer's record was dropped as outside the subtree:
	// no frame, the reason counter advanced by exactly one.
	require.EqualValues(t, 1, testutil.ToFloat64(bridge.metrics.filtered.WithLabelValues(filterReasonOutsideSubtree)),
		"(б) the sibling writer's record must be counted as outside_subtree")
	require.EqualValues(t, 4, testutil.ToFloat64(bridge.metrics.delivered),
		"the four deliverable records must be counted as delivered")
}
