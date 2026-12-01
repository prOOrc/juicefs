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

// WatchProtocolVersion is the only wire protocol version of the WatchEvents
// stream (add-watch-events-rpc): the server answers codes.FailedPrecondition
// ("events: unsupported protocol_version") for any other value.
const WatchProtocolVersion uint32 = 1

// WatchEventsStreamer is an optional capability of a meta client: the
// server-streaming WatchEvents subscription (add-cfapi-events-consumer, design
// D1). Kept out of the big Client interface so its mocks stay untouched;
// *grpcMeta implements it (grpc_client_events.go) and the events consumer in
// pkg/cfprovider depends only on this slice.
type WatchEventsStreamer interface {
	// OpenWatchEvents opens the WatchEvents server stream with
	// protocol_version = WatchProtocolVersion and the given cursor (nil/empty
	// = tail). The name avoids colliding with the generated client's
	// WatchEvents method under any embedding form (design D1).
	OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error)

	// SetOnAuthzGenerationChange installs the callback fired when the session
	// heartbeat observes an increased permission generation (design D17): the
	// subscriber cancels its stream, reopens it with the applied cursor and
	// schedules an authz walk. Separate slot from SetOnReconnect, which VFS
	// owns for the write journal replay.
	SetOnAuthzGenerationChange(fn func())
}
