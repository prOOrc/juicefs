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

// Spec scenario of add-watch-events-rpc ("UNIMPLEMENTED by default"): the
// WatchEvents stream of a MetaProxyServer without the events bridge
// (add-meta-events-bridge) answers codes.Unimplemented with the embedded
// stub's message, and the client receives no frames.

import (
	"context"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestWatchEventsUnimplementedByDefault: MetaProxyServer only embeds
// pb.UnimplementedMetaServiceServer (grpc_server.go, I2 — no fields, goroutines
// or dependencies) until the bridge is wired in, so WatchEvents must fail with
// codes.Unimplemented and the stub's message, and not a single frame may reach
// the client. Exercised over a real gRPC transport (bufconn) like the
// neighboring grpc_server_fuse_test.go, on the in-memory memkv meta.
func TestWatchEventsUnimplementedByDefault(t *testing.T) {
	m := NewClient("memkv://", nil)
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	ts := serveFekTransport(t, srv, false, nil)

	stream, err := ts.WatchEvents(ts.userSubCtx(context.Background()), &pb.WatchEventsRequest{
		ProtocolVersion: 1,
	})
	require.NoError(t, err, "opening the stream must succeed; the stub error arrives on Recv")

	frame, err := stream.Recv()
	require.Error(t, err, "the stream must fail instead of delivering frames")
	require.Nil(t, frame, "no frame may be delivered by the stub")
	require.Equal(t, codes.Unimplemented, status.Code(err),
		"WatchEvents without the bridge must answer UNIMPLEMENTED")
	require.Contains(t, status.Convert(err).Message(), "method WatchEvents not implemented",
		"the error is the embedded stub's message, not a transport failure")
}
