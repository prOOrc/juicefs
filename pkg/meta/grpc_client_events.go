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

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// watchEventsStream wraps the raw WatchEvents server stream with the cancel of
// the derived context used to open it (design D1): Cancel releases the stream
// even when the caller's context outlives the subscription. Embedding the raw
// stream keeps *watchEventsStream a pb.MetaService_WatchEventsClient (Recv and
// the ClientStream methods are promoted).
type watchEventsStream struct {
	pb.MetaService_WatchEventsClient
	cancel context.CancelFunc
}

// Cancel terminates the stream by cancelling its derived context. Idempotent:
// context cancellation and a nil cancel (never expected) are both no-ops.
func (s *watchEventsStream) Cancel() {
	if s.cancel != nil {
		s.cancel()
	}
}

// OpenWatchEvents opens the WatchEvents server stream (design D1): session
// headers ride the same withAuth metadata as every other meta RPC
// (x-session-id + authorization), the request carries
// protocol_version = WatchProtocolVersion and the caller's cursor (nil/empty =
// tail). The stream is bound to a derived context with cancel — Cancel on the
// returned wrapper releases it; cancelling the caller's context terminates the
// stream the same way. Reconnects stay outside meta, mirroring ScanChangelog:
// the consumer sees the stream error and retries on its own backoff.
func (m *grpcMeta) OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error) {
	ctx, cancel := context.WithCancel(m.withAuth(ctx))
	stream, err := m.client.WatchEvents(ctx, &pb.WatchEventsRequest{
		ProtocolVersion: WatchProtocolVersion,
		Cursor:          cursor,
	})
	if err != nil {
		// Do not leak the derived context when the RPC fails to open.
		cancel()
		return nil, err
	}
	return &watchEventsStream{MetaService_WatchEventsClient: stream, cancel: cancel}, nil
}
