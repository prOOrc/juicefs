//go:build noredis
// +build noredis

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

// The noredis build of pkg/meta is red pre-existing (redis_fek.go and
// grpc_server_session.go reference the gated redisMeta); these declarations
// close only the surface add-meta-events-bridge added to the ungated
// grpc_server.go — the bridge field type, the registry type and its
// constructor. The bridge itself is never built without Redis.

// EventsBridge is the noredis stand-in for the WatchEvents bridge type
// (events_bridge.go): grpc_server.go names it in the `events` field and the
// SetEventsBridge parameter, and without Redis nothing ever constructs it.
type EventsBridge struct{}

// eventsStreamRegistry is the noredis stand-in for the WatchEvents
// subscription registry of events_bridge_server.go.
type eventsStreamRegistry struct{}

// newEventsStreamRegistry mirrors the gated constructor used by
// NewMetaProxyServer; with no subscriptions possible, the registry stays
// empty.
func newEventsStreamRegistry() *eventsStreamRegistry {
	return &eventsStreamRegistry{}
}
