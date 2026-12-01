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

// Client-side WatchEvents subscription (add-cfapi-events-consumer, tasks 1.2 /
// 1.3): OpenWatchEvents must speak protocol_version 1 with the caller's cursor
// and the same session headers as every other meta RPC, and the heartbeat's
// permission generation change must fire the authz hook of the events
// subscriber exactly once per change (design D17).

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// fakeWatchEventsClient is a pb.MetaServiceClient stub recording every
// WatchEvents request; Recv serves the frames seeded per call and io.EOF
// afterwards. Every other method comes from the embedded nil interface and
// panics if a test accidentally exercises one.
type fakeWatchEventsClient struct {
	pb.MetaServiceClient
	mu   sync.Mutex
	reqs []*pb.WatchEventsRequest
	ctxs []context.Context
}

func (c *fakeWatchEventsClient) WatchEvents(ctx context.Context, req *pb.WatchEventsRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[pb.WatchEventsResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reqs = append(c.reqs, req)
	c.ctxs = append(c.ctxs, ctx)
	return &fakeWatchEventsStream{
		frames: []*pb.WatchEventsResponse{
			{Frame: &pb.WatchEventsResponse_Started{Started: &pb.WatchStarted{
				Cursor:              []byte("srv-cursor"),
				HeartbeatIntervalMs: 30000,
			}}},
		},
	}, nil
}

// fakeWatchEventsStream is a grpc.ServerStreamingClient[WatchEventsResponse]
// over a pre-seeded frame list; Context returns the ctx the fake recorded so
// tests can watch the derived cancellation.
type fakeWatchEventsStream struct {
	grpc.ClientStream // nil: Header/Trailer/SendMsg/RecvMsg must not be called
	ctx               context.Context
	frames            []*pb.WatchEventsResponse
	i                 int
}

func (s *fakeWatchEventsStream) Recv() (*pb.WatchEventsResponse, error) {
	if s.i < len(s.frames) {
		f := s.frames[s.i]
		s.i++
		return f, nil
	}
	return nil, io.EOF
}

func (s *fakeWatchEventsStream) Context() context.Context {
	return s.ctx
}

// TestOpenWatchEventsSendsProtocolVersionAndCursor: the spec scenario
// "Сохранённый курсор подтверждён" at the client boundary — the request must
// carry protocol_version = WatchProtocolVersion (1) and the caller's cursor
// (nil cursor = tail), the session headers ride the same withAuth metadata as
// other RPCs, and the returned wrapper must be a working stream (Recv serves
// the first frame) whose Cancel releases the derived context.
func TestOpenWatchEventsSendsProtocolVersionAndCursor(t *testing.T) {
	fc := &fakeWatchEventsClient{}
	m := &grpcMeta{client: fc, sid: 7}

	stream, err := m.OpenWatchEvents(context.Background(), []byte("cursor-1"))
	require.NoError(t, err)
	require.NotNil(t, stream)

	require.Len(t, fc.reqs, 1)
	require.Equal(t, WatchProtocolVersion, fc.reqs[0].GetProtocolVersion(),
		"the request must speak protocol_version 1")
	require.Equal(t, []byte("cursor-1"), fc.reqs[0].GetCursor(),
		"the caller's cursor must be passed through unchanged")

	md, ok := metadata.FromOutgoingContext(fc.ctxs[0])
	require.True(t, ok, "session headers must ride gRPC metadata")
	require.Equal(t, []string{"7"}, md.Get("x-session-id"),
		"x-session-id must be sent like on every other meta RPC")

	// The wrapper is a working stream: the first frame arrives through Recv.
	frame, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, []byte("srv-cursor"), frame.GetStarted().GetCursor())

	// Cancel releases the derived context used to open the stream.
	canceller, ok := stream.(interface{ Cancel() })
	require.True(t, ok, "the returned wrapper must expose Cancel")
	canceller.Cancel()
	select {
	case <-fc.ctxs[0].Done():
	case <-time.After(time.Second):
		t.Fatal("Cancel must release the stream's derived context")
	}

	// Empty cursor = tail: no cursor bytes in the request.
	_, err = m.OpenWatchEvents(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, fc.reqs, 2)
	require.Nil(t, fc.reqs[1].GetCursor(), "a nil cursor must stay empty (tail)")
}

// TestAuthzGenerationChangeInvokesHook: the spec scenario "Переустановка
// подписки" at the client boundary — the heartbeat's permission generation
// increase fires SetOnAuthzGenerationChange exactly once per change (design
// D17). The baseline beat initializes silently, equal or 0 generations are
// no-ops, and a nil callback must not panic.
func TestAuthzGenerationChangeInvokesHook(t *testing.T) {
	fc := &fakeHeartbeatClient{}
	m := &grpcMeta{
		client:      fc,
		lastPermGen: -1, // as set by newGRPCMeta before the first heartbeat
	}
	var changes int32
	m.SetOnAuthzGenerationChange(func() { atomic.AddInt32(&changes, 1) })

	// First beat: baseline initialization, not a change.
	fc.set(nil, &pb.FlushSessionResponse{PermissionGeneration: 5})
	m.doHeartbeat()
	require.EqualValues(t, 5, m.lastPermGen)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(0), atomic.LoadInt32(&changes))

	// Unchanged generation: no callback.
	m.doHeartbeat()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(0), atomic.LoadInt32(&changes))

	// 0 is the KeyManager-unavailable sentinel, not a change.
	fc.set(nil, &pb.FlushSessionResponse{PermissionGeneration: 0})
	m.doHeartbeat()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(0), atomic.LoadInt32(&changes))

	// Generation increase: exactly one callback, without blocking the beat.
	fc.set(nil, &pb.FlushSessionResponse{PermissionGeneration: 6})
	m.doHeartbeat()
	require.EqualValues(t, 6, m.lastPermGen)
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&changes) == 1
	}, time.Second, time.Millisecond)

	// Repeated beat with the same generation: no second callback.
	m.doHeartbeat()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(1), atomic.LoadInt32(&changes))

	// A nil callback must not panic on the next change.
	m.SetOnAuthzGenerationChange(nil)
	fc.set(nil, &pb.FlushSessionResponse{PermissionGeneration: 7})
	m.doHeartbeat()
	require.EqualValues(t, 7, m.lastPermGen)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(1), atomic.LoadInt32(&changes))
}
