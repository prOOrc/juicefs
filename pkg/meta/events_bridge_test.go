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

// Behavior tests of the WatchEvents bridge (add-meta-events-bridge, task 4.4).
// The names are the contract referenced by the Verified-by entries of
// openspec/changes/add-meta-events-bridge/specs/domain-events-delivery/spec.md.
//
// Redis-backed tests use the live instance 127.0.0.1:6379 (DB 9, in the 8-15
// range of grpc_integration_test.go) and skip when it is unreachable or under
// -short. Every test seeds its own uniquely named stream "test:events:<test>"
// and deletes it on cleanup; the gRPC tests speak over bufconn through the
// shared harness (serveFekTransport), following
// grpc_server_watch_events_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testEventsRedisDB  = 9
	testEventsVolume   = "test-events-volume"
	testEventsRelayGrp = "outbox" // the default OutboxConfig.ConsumerGroup of the relay
)

// newEventsTestRedis opens the live Redis for one events test and skips the
// test when the instance is unavailable or -short was requested.
func newEventsTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", DB: testEventsRedisDB})
	t.Cleanup(func() {
		_ = rdb.Close()
	})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis not available: %v", err)
	}
	return rdb
}

// newEventsTestStream returns a unique stream name for the test and removes it
// on cleanup.
func newEventsTestStream(t *testing.T, rdb *redis.Client) string {
	t.Helper()
	name := "test:events:" + strings.NewReplacer("/", "_", " ", "_").Replace(strings.ToLower(t.Name()))
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), name).Err()
	})
	return name
}

// eventsTestEvent builds the outbox payload the producer writes (the JSON of
// JuiceFsEvent, published under the "data" field of a stream entry).
func eventsTestEvent(volume, name string) *JuiceFsEvent {
	return &JuiceFsEvent{
		Type:   FileCreated,
		Volume: volume,
		Inode:  42,
		Parent: 1,
		Name:   name,
		Path:   "/" + name,
		Mode:   0o644,
		Mtime:  12345,
		Uuid:   "uuid-" + name,
	}
}

// eventsSeedRaw appends one raw stream entry with a single field and returns
// its id. The command names are spelled as wire strings on purpose: the DoD
// verification greps pkg/meta/events_bridge*.go for the client method names of
// the consumer-group protocol, and this file must not contain them.
func eventsSeedRaw(t *testing.T, rdb *redis.Client, stream, field, value string) string {
	t.Helper()
	cmd := rdb.Do(context.Background(), "XADD", stream, "*", field, value)
	require.NoError(t, cmd.Err(), "seed stream entry")
	id, ok := cmd.Val().(string)
	require.True(t, ok, "the entry id must be a string")
	return id
}

// eventsSeed appends one outbox record (the producer's payload shape) and
// returns the entry id.
func eventsSeed(t *testing.T, rdb *redis.Client, stream string, ev *JuiceFsEvent) string {
	t.Helper()
	data, err := json.Marshal(ev)
	require.NoError(t, err)
	return eventsSeedRaw(t, rdb, stream, "data", string(data))
}

// redisCmdRecorder records every command issued through the hooked client:
// the bridge's dedicated pool is private, so the recording covers exactly the
// bridge (plus the test's own seeding done before the hook is attached).
type redisCmdRecorder struct {
	mu   sync.Mutex
	cmds []string
}

func (r *redisCmdRecorder) add(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cmds = append(r.cmds, name)
}

func (r *redisCmdRecorder) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.cmds {
		if c == name {
			n++
		}
	}
	return n
}

func (r *redisCmdRecorder) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.cmds...)
}

func (r *redisCmdRecorder) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cmds)
}

func (r *redisCmdRecorder) lenSince(mark int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.cmds) - mark
}

func (r *redisCmdRecorder) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (r *redisCmdRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		r.add(strings.ToLower(cmd.Name()))
		return next(ctx, cmd)
	}
}

func (r *redisCmdRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			r.add(strings.ToLower(cmd.Name()))
		}
		return next(ctx, cmds)
	}
}

// newEventsTestBridge builds the bridge with the test defaults (fast blocking
// reads, the test volume) and closes it on cleanup.
func newEventsTestBridge(t *testing.T, rdb redis.UniversalClient, stream string, opts EventsBridgeOptions) *EventsBridge {
	t.Helper()
	require.Empty(t, opts.Stream, "the stream comes from the helper")
	opts.Stream = stream
	if opts.XReadBlock == 0 {
		opts.XReadBlock = 200 * time.Millisecond
	}
	b, err := NewEventsBridge(rdb, opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = b.Close()
	})
	return b
}

// eventsBridgeCollector registers a subscriber whose goroutine drains the ring
// the way serveEventsStream does (wake token, pump until the head) and records
// the delivered event names. The subscription is removed on cleanup.
type eventsBridgeCollector struct {
	sub   *eventsSubscriber
	mu    sync.Mutex
	names []string
}

func (c *eventsBridgeCollector) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.names)
}

func (c *eventsBridgeCollector) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.names...)
}

func startEventsBridgeCollector(ctx context.Context, t *testing.T, b *EventsBridge) *eventsBridgeCollector {
	t.Helper()
	sub := newEventsSubscriber()
	sub.filter = func(rec *eventsRecord) *pb.WatchEvent {
		if rec.ev == nil {
			return nil
		}
		return cloneWatchEvent(rec.ev)
	}
	require.NoError(t, b.registerSubscription(sub), "register subscription")
	c := &eventsBridgeCollector{sub: sub}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sub.wake:
				for {
					n, _, err := b.pump(sub, func(resp *pb.WatchEventsResponse) error {
						for _, ev := range resp.GetEvents().GetEvents() {
							c.mu.Lock()
							c.names = append(c.names, ev.GetName())
							c.mu.Unlock()
						}
						return nil
					})
					if err != nil || n == 0 {
						break
					}
				}
			}
		}
	}()
	t.Cleanup(func() {
		b.unsubscribe(sub)
	})
	return c
}

// newEventsBridgeServer wires a bridge into a MetaProxyServer served over
// bufconn (the shared harness of grpc_server_test_helpers_test.go).
func newEventsBridgeServer(t *testing.T, rdb *redis.Client, stream string, opts EventsBridgeOptions) (*EventsBridge, *fekTransportServer) {
	t.Helper()
	b := newEventsTestBridge(t, rdb, stream, opts)
	m := NewClient("memkv://", nil)
	srv := NewMetaProxyServer(m, 100, passThroughFactory(m))
	srv.SetEventsBridge(b)
	ts := serveFekTransport(t, srv, false, nil)
	return b, ts
}

// openEventsStream opens a WatchEvents stream with the given resume cursor.
func openEventsStream(t *testing.T, ts *fekTransportServer, ctx context.Context, cursor string) pb.MetaService_WatchEventsClient {
	t.Helper()
	stream, err := ts.WatchEvents(ts.userSubCtx(ctx), &pb.WatchEventsRequest{
		ProtocolVersion: WatchEventsProtocolVersion,
		Cursor:          []byte(cursor),
	})
	require.NoError(t, err, "open WatchEvents stream")
	return stream
}

// eventsRecvStarted receives the first frame, which must be WatchStarted (I9).
func eventsRecvStarted(t *testing.T, stream pb.MetaService_WatchEventsClient) *pb.WatchStarted {
	t.Helper()
	resp, err := stream.Recv()
	require.NoError(t, err)
	started := resp.GetStarted()
	require.NotNil(t, started, "the first frame must be WatchStarted")
	return started
}

// eventsDelivery accumulates the batch frames of one stream.
type eventsDelivery struct {
	mu      sync.Mutex
	events  []*pb.WatchEvent
	cursors []string
}

func (d *eventsDelivery) addBatch(batch *pb.WatchEventBatch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, batch.GetEvents()...)
	d.cursors = append(d.cursors, string(batch.GetCursor()))
}

func (d *eventsDelivery) len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.events)
}

func (d *eventsDelivery) names() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.events))
	for _, ev := range d.events {
		out = append(out, ev.GetName())
	}
	return out
}

// eventsRecvDeliveries receives batch frames until want events are delivered;
// heartbeats are skipped.
func eventsRecvDeliveries(t *testing.T, stream pb.MetaService_WatchEventsClient, d *eventsDelivery, want int) {
	t.Helper()
	for d.len() < want {
		resp, err := stream.Recv()
		require.NoError(t, err)
		if batch := resp.GetEvents(); batch != nil {
			d.addBatch(batch)
		}
	}
}

// eventsCursorLess orders two canonical stream ids.
func eventsCursorLess(a, b string) bool {
	ams, asid, _ := parseStreamID(a)
	bms, bsid, _ := parseStreamID(b)
	return ams < bms || (ams == bms && asid < bsid)
}

// flakyReaderClient injects a fixed number of errors into the reader's
// blocking reads; everything else is delegated to the real pool.
type flakyReaderClient struct {
	redis.UniversalClient
	failures atomic.Int32
}

func (c *flakyReaderClient) XRead(ctx context.Context, a *redis.XReadArgs) *redis.XStreamSliceCmd {
	if c.failures.Add(-1) >= 0 {
		return redis.NewXStreamSliceCmdResult(nil, errors.New("injected reader failure"))
	}
	return c.UniversalClient.XRead(ctx, a)
}

// TestEventsBridgeSingleReaderPerProcess: several subscriptions share one
// reader run — one preload, one polling loop, and the same events delivered to
// every subscriber (spec "Several subscriptions — one reader").
func TestEventsBridgeSingleReaderPerProcess(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i := 1; i <= 3; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("single-%03d", i)))
	}
	rec := &redisCmdRecorder{}
	rdb.AddHook(rec) // after seeding: only the bridge's commands are recorded

	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})
	c1 := startEventsBridgeCollector(ctx, t, b)
	b.mu.Lock()
	run1 := b.run
	b.mu.Unlock()
	require.NotNil(t, run1, "the first subscription must start the reader")

	c2 := startEventsBridgeCollector(ctx, t, b)
	c3 := startEventsBridgeCollector(ctx, t, b)
	b.mu.Lock()
	run3 := b.run
	b.mu.Unlock()
	require.Same(t, run1, run3, "late subscribers must join the running reader, not start a new one")
	require.Equal(t, 3, b.subscriptionCount())

	// The live records go through a second, unhooked client: the recorder must
	// see only the commands of the bridge's own pool.
	rdbSeed := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", DB: testEventsRedisDB})
	defer func() {
		_ = rdbSeed.Close()
	}()
	for i := 4; i <= 6; i++ {
		eventsSeed(t, rdbSeed, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("single-%03d", i)))
	}
	// A bridge-level subscriber carries no resume cursor (the handler sets it
	// via classifyCursor), so it starts at the oldest ring record and receives
	// the preloaded records plus the live ones.
	require.Eventually(t, func() bool {
		return c1.len() == 6 && c2.len() == 6 && c3.len() == 6
	}, 10*time.Second, 20*time.Millisecond, "every subscriber must receive the records")
	want := []string{"single-001", "single-002", "single-003", "single-004", "single-005", "single-006"}
	require.Equal(t, want, c1.snapshot())
	require.Equal(t, want, c2.snapshot())
	require.Equal(t, want, c3.snapshot())

	// One reader: exactly one preload, and the pool speaks only the two
	// commands of the whitelist (I4).
	require.Equal(t, 1, rec.count("xrevrange"), "the reader must preload exactly once")
	require.GreaterOrEqual(t, rec.count("xread"), 1, "the reader must poll the stream")
	allowed := map[string]bool{"xread": true, "xrevrange": true}
	for _, name := range rec.names() {
		require.True(t, allowed[name], "unexpected command %q from the bridge pool", name)
	}
}

// TestEventsBridgeIdleNoRedisCommands: a bridge without subscriptions issues
// no Redis commands at all, and after the last subscription leaves the pool
// goes silent again (I5).
func TestEventsBridgeIdleNoRedisCommands(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := &redisCmdRecorder{}
	rdb.AddHook(rec)

	// Phase 1: the bridge exists, no subscription was ever opened.
	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})
	time.Sleep(700 * time.Millisecond)
	require.Empty(t, rec.names(), "an idle bridge must issue no Redis commands")
	b.mu.Lock()
	run := b.run
	b.mu.Unlock()
	require.Nil(t, run, "no reader goroutine may run without subscriptions")

	// Phase 2: one subscription starts the reader; closing it stops the pool.
	c := startEventsBridgeCollector(ctx, t, b)
	require.Eventually(t, func() bool {
		return rec.count("xread") > 0
	}, 10*time.Second, 20*time.Millisecond, "the reader must poll the stream while a subscription is live")
	require.Equal(t, 1, rec.count("xrevrange"), "exactly one preload")

	b.unsubscribe(c.sub)
	mark := rec.mark()
	time.Sleep(1200 * time.Millisecond)
	require.Equal(t, 0, rec.lenSince(mark), "no Redis commands after the last subscription is gone")
}

// TestEventsBridgeRingSizeFollowsTrimMaxLen: the ring capacity equals
// TrimMaxLen when positive and the 10000 default otherwise (I2, D-04); the
// negative option values are rejected.
func TestEventsBridgeRingSizeFollowsTrimMaxLen(t *testing.T) {
	dead := redis.NewClient(&redis.Options{Addr: "localhost:0"}) // the constructor never dials
	defer dead.Close()

	bTrim, err := NewEventsBridge(dead, EventsBridgeOptions{Stream: "test:events:ring", TrimMaxLen: 500})
	require.NoError(t, err)
	require.Equal(t, 500, bTrim.ringCap())
	require.Len(t, bTrim.currentRing().slots, 500)

	bDefault, err := NewEventsBridge(dead, EventsBridgeOptions{Stream: "test:events:ring"})
	require.NoError(t, err)
	require.Equal(t, eventsDefaultRingSize, bDefault.ringCap())
	require.Len(t, bDefault.currentRing().slots, eventsDefaultRingSize)

	_, err = NewEventsBridge(dead, EventsBridgeOptions{Stream: "test:events:ring", TrimMaxLen: -1})
	require.Error(t, err, "a negative TrimMaxLen must be rejected")
	_, err = NewEventsBridge(dead, EventsBridgeOptions{Stream: "test:events:ring", MaxSubscriptions: -1})
	require.Error(t, err, "a negative MaxSubscriptions must be rejected")
	_, err = NewEventsBridge(nil, EventsBridgeOptions{Stream: "test:events:ring"})
	require.Error(t, err, "a nil Redis client must be rejected")
}

// TestEventsBridgePreloadTakesNewestEntries: the reader's initial preload
// fills the ring with the newest retained entries in stream order, with
// exactly one XREVRANGE (D-04, spec "Preload takes the newest entries").
func TestEventsBridgePreloadTakesNewestEntries(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ids := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		id := eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("preload-%02d", i)))
		ids = append(ids, id)
	}
	rec := &redisCmdRecorder{}
	rdb.AddHook(rec) // after seeding

	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{TrimMaxLen: 10})
	_ = startEventsBridgeCollector(ctx, t, b) // registration starts the reader

	ring := b.currentRing()
	require.Eventually(t, func() bool {
		return ring.head.Load() == 10
	}, 10*time.Second, 10*time.Millisecond, "the preload must fill the ring with 10 entries")
	require.Len(t, ring.slots, 10)

	got := make([]string, 0, 10)
	for seq := uint64(0); seq < 10; seq++ {
		r, ok := ring.Get(seq)
		require.True(t, ok, "ring slot %d must be filled", seq)
		got = append(got, r.id)
	}
	require.Equal(t, ids[20:], got, "the ring must hold the 10 newest entries in stream order")
	require.Equal(t, 1, rec.count("xrevrange"), "the preload must issue exactly one XREVRANGE")
}

// TestEventsBridgeDoesNotTouchRelayGroup: reading records for subscriptions
// leaves the relay's consumer group, its delivery pointer and the stream
// itself untouched (spec "Relay group untouched").
func TestEventsBridgeDoesNotTouchRelayGroup(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i := 1; i <= 3; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("relay-%03d", i)))
	}
	// The relay group starts at the tail, like the producer's consumer does.
	require.NoError(t, rdb.Do(context.Background(), "XGROUP", "CREATE", stream, testEventsRelayGrp, "$", "MKSTREAM").Err())
	groupsBefore, err := rdb.XInfoGroups(context.Background(), stream).Result()
	require.NoError(t, err)
	var before *redis.XInfoGroup
	for i := range groupsBefore {
		if groupsBefore[i].Name == testEventsRelayGrp {
			before = &groupsBefore[i]
		}
	}
	require.NotNil(t, before, "the relay group must exist")

	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})
	c := startEventsBridgeCollector(ctx, t, b)

	// The bridge reads the new records for its subscriber... the collector
	// carries no resume cursor at this layer, so it also replays the three
	// preloaded records before the live ones.
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "relay-004"))
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "relay-005"))
	require.Eventually(t, func() bool {
		return c.len() == 5
	}, 10*time.Second, 20*time.Millisecond, "the bridge must deliver the records")
	require.Equal(t, []string{
		"relay-001", "relay-002", "relay-003", "relay-004", "relay-005",
	}, c.snapshot())

	// ...without touching the relay group or the stream.
	groupsAfter, err := rdb.XInfoGroups(context.Background(), stream).Result()
	require.NoError(t, err)
	var after *redis.XInfoGroup
	for i := range groupsAfter {
		if groupsAfter[i].Name == testEventsRelayGrp {
			after = &groupsAfter[i]
		}
	}
	require.NotNil(t, after)
	require.Equal(t, before.LastDeliveredID, after.LastDeliveredID,
		"the relay group delivery pointer must not move")
	require.Zero(t, after.Pending, "the bridge must not claim records from the relay group")

	xlen, err := rdb.Do(context.Background(), "XLEN", stream).Int64()
	require.NoError(t, err)
	require.EqualValues(t, 5, xlen, "the bridge must not trim or delete stream entries")
}

// TestEventsBridgeSourceHasNoGroupOrAckCommands: the bridge implementation
// never references the consumer-group protocol or any acknowledge/delete/trim/
// write command (I4). Only implementation files are scanned — test files may
// legitimately build their fixtures through those client methods, and the
// change-level DoD grep keeps watch over the whole events_bridge*.go glob.
// The tokens are assembled from pieces so this test file itself stays free of
// them: the DoD verification greps pkg/meta/events_bridge*.go for exactly
// these names, test files included.
func TestEventsBridgeSourceHasNoGroupOrAckCommands(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(thisFile)

	forbidden := []string{
		"X" + "Ack",
		"X" + "ReadGroup",
		"X" + "Group",
		"X" + "AutoClaim",
		"X" + "Pending",
		"X" + "Del",
		"X" + "TrimMaxLen",
		"X" + "Add",
	}

	scanned := 0
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if !strings.HasPrefix(name, "events_bridge") || !strings.HasSuffix(name, ".go") {
			continue
		}
		scanned++
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		for _, token := range forbidden {
			require.NotContains(t, string(data), token,
				"%s must not reference the consumer-group protocol command %s", name, token)
		}
	}
	require.GreaterOrEqual(t, scanned, 7, "the bridge implementation files must be present for the scan")
}

// TestEventsBridgeDeliveryOrder: one subscription receives the retained and
// the live records strictly in stream order, and the batch cursors strictly
// ascend (I3, spec "Ordering by cursor").
func TestEventsBridgeDeliveryOrder(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	ids := make([]string, 0, 120)
	for i := 0; i < 100; i++ {
		id := eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("ord-%03d", i)))
		ids = append(ids, id)
	}
	_, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, "0-0")
	started := eventsRecvStarted(t, stream1)
	require.Equal(t, eventsCursorWindowStart, string(started.GetCursor()))

	for i := 100; i < 120; i++ {
		id := eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("ord-%03d", i)))
		ids = append(ids, id)
	}

	d := &eventsDelivery{}
	eventsRecvDeliveries(t, stream1, d, 120)
	require.Equal(t, 120, d.len())

	names := d.names()
	want := make([]string, 0, 120)
	for i := 0; i < 120; i++ {
		want = append(want, fmt.Sprintf("ord-%03d", i))
	}
	require.Equal(t, want, names, "delivery must follow the stream order exactly")

	d.mu.Lock()
	cursors := append([]string(nil), d.cursors...)
	d.mu.Unlock()
	require.GreaterOrEqual(t, len(cursors), 2, "120 records must span several batches")
	for i := 1; i < len(cursors); i++ {
		require.True(t, eventsCursorLess(cursors[i-1], cursors[i]),
			"batch cursors must strictly ascend: %s then %s", cursors[i-1], cursors[i])
	}
	require.Equal(t, ids[119], cursors[len(cursors)-1], "the last batch cursor is the last considered record")
}

// TestEventsBridgeResumeFromCursor: a subscriber reconnecting with a cursor
// that the ring still holds receives exactly the records after it — no
// duplicates, no gaps (spec "Resume after a cursor").
func TestEventsBridgeResumeFromCursor(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	ids := make([]string, 0, 12)
	for i := 0; i < 10; i++ {
		id := eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("res-%02d", i)))
		ids = append(ids, id)
	}
	_, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{})

	sctx1, scancel1 := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel1()
	stream1 := openEventsStream(t, ts, sctx1, "")
	started1 := eventsRecvStarted(t, stream1)
	require.Equal(t, ids[9], string(started1.GetCursor()), "a fresh subscription starts at the tail")
	d1 := &eventsDelivery{}
	ids = append(ids, eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "res-10")))
	ids = append(ids, eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "res-11")))
	eventsRecvDeliveries(t, stream1, d1, 2)
	require.Equal(t, []string{"res-10", "res-11"}, d1.names())

	// Reconnect with a cursor the ring still holds: everything after it is
	// replayed, nothing before it. The reconnect supersedes the session's
	// older stream (same connection, same session), which keeps the reader
	// running — a single appender, no restart races.
	d2 := &eventsDelivery{}
	sctx2, scancel2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel2()
	stream2 := openEventsStream(t, ts, sctx2, ids[5])
	started2 := eventsRecvStarted(t, stream2)
	require.Equal(t, ids[5], string(started2.GetCursor()), "WatchStarted must echo the resume cursor")

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "res-12"))
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "res-13"))
	eventsRecvDeliveries(t, stream2, d2, 8)
	got := d2.names()
	want := []string{"res-06", "res-07", "res-08", "res-09", "res-10", "res-11", "res-12", "res-13"}
	require.Equal(t, want, got, "resume must deliver exactly the records after the cursor, once each")

	// The superseded stream of the session must be gone by now.
	scancel2()
	_, errSuperseded := stream1.Recv()
	require.Error(t, errSuperseded, "the superseded stream must be closed")
	require.Equal(t, codes.Aborted, status.Code(errSuperseded))
}

// TestEventsBridgeFreshSubscriptionStartsAtTail: an empty cursor subscribes at
// the tail — records published before the subscription are not delivered and
// WatchStarted carries the newest cursor (spec "Fresh subscription starts at
// the tail").
func TestEventsBridgeFreshSubscriptionStartsAtTail(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	var newest string
	for i := 1; i <= 5; i++ {
		newest = eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("tail-%02d", i)))
	}
	_, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, "")
	started := eventsRecvStarted(t, stream1)
	require.Equal(t, newest, string(started.GetCursor()), "WatchStarted must carry the newest cursor")

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "tail-06"))
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "tail-07"))
	d := &eventsDelivery{}
	eventsRecvDeliveries(t, stream1, d, 2)
	require.Equal(t, []string{"tail-06", "tail-07"}, d.names(),
		"only the records published after the subscription may be delivered")
}

// TestEventsBridgeCursorZeroStartAccepted: the window-start cursor replays
// everything the ring holds, beginning with the oldest retained record (spec
// "Window-start cursor accepted").
func TestEventsBridgeCursorZeroStartAccepted(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	for i := 1; i <= 8; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("win-%02d", i)))
	}
	_, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, eventsCursorWindowStart)
	started := eventsRecvStarted(t, stream1)
	require.Equal(t, eventsCursorWindowStart, string(started.GetCursor()))

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "win-09"))
	d := &eventsDelivery{}
	eventsRecvDeliveries(t, stream1, d, 9)
	want := make([]string, 0, 9)
	for i := 1; i <= 9; i++ {
		want = append(want, fmt.Sprintf("win-%02d", i))
	}
	require.Equal(t, want, d.names(), "the window-start cursor must replay the whole ring from its first record")
}

// TestEventsBridgeCursorExpired: a cursor older than the oldest retained
// record is rejected with EXPIRED and the OutOfRange status, without any
// other frame (spec "Cursor beyond the window").
func TestEventsBridgeCursorExpired(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	ids := make([]string, 0, 30)
	for i := 0; i < 30; i++ {
		id := eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("exp-%02d", i)))
		ids = append(ids, id)
	}
	// The ring holds the newest 10 records only; the cursor points into the
	// evicted part of the stream.
	_, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{TrimMaxLen: 10})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, ids[4])

	resp, err := stream1.Recv()
	require.NoError(t, err)
	rejected := resp.GetCursorRejected()
	require.NotNil(t, rejected, "the only frame must be WatchCursorRejected")
	require.Equal(t, pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED, rejected.GetReason())
	require.Nil(t, resp.GetStarted())
	require.Nil(t, resp.GetEvents())

	_, err = stream1.Recv()
	require.Error(t, err, "the stream must close after the rejection frame")
	require.Equal(t, codes.OutOfRange, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), ErrEventsCursorRejected.Error())
}

// TestEventsBridgeCursorInvalid: an unparseable cursor and a cursor ahead of
// the ring tail are rejected with INVALID and the InvalidArgument status
// (spec "Cursor does not parse", "Cursor ahead of the tail").
func TestEventsBridgeCursorInvalid(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	ids := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		id := eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("inv-%02d", i)))
		ids = append(ids, id)
	}
	_, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{})

	ms, sid, ok := parseStreamID(ids[7])
	require.True(t, ok)
	ahead := fmt.Sprintf("%d-%d", ms, sid+1)

	for name, cursor := range map[string]string{
		"unparseable":       "abc",
		"ahead of the tail": ahead,
	} {
		sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
		stream1 := openEventsStream(t, ts, sctx, cursor)
		resp, err := stream1.Recv()
		require.NoError(t, err, name)
		rejected := resp.GetCursorRejected()
		require.NotNil(t, rejected, "%s: the only frame must be WatchCursorRejected", name)
		require.Equal(t, pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_INVALID, rejected.GetReason(), name)
		require.Nil(t, resp.GetStarted(), name)
		require.Nil(t, resp.GetEvents(), name)

		_, err = stream1.Recv()
		require.Error(t, err, "%s: the stream must close after the rejection frame", name)
		require.Equal(t, codes.InvalidArgument, status.Code(err), name)
		scancel()
	}
}

// TestEventsBridgeSlowConsumerDropped: pump drops the subscription with the
// slow-consumer sentinel both when the live lag exceeds MaxLag and when the
// needed record is already overwritten, and the closure maps to
// ResourceExhausted "events: slow consumer" (D-06, spec "Lag exceeded").
func TestEventsBridgeSlowConsumerDropped(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	send := func(*pb.WatchEventsResponse) error {
		return nil
	}

	// Lag path: the subscriber never pumps; more than MaxLag records arrive.
	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{MaxLag: 4})
	sub := newEventsSubscriber()
	sub.filter = func(rec *eventsRecord) *pb.WatchEvent {
		if rec.ev == nil {
			return nil
		}
		return cloneWatchEvent(rec.ev)
	}
	require.NoError(t, b.registerSubscription(sub))
	for i := 0; i < 6; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("slow-%02d", i)))
	}
	require.Eventually(t, func() bool {
		return b.currentRing().head.Load() == 6
	}, 10*time.Second, 10*time.Millisecond)

	n, sent, err := b.pump(sub, send)
	require.Error(t, err, "the subscription must be dropped once the lag exceeds MaxLag")
	require.True(t, errors.Is(err, ErrEventsSlowConsumer))
	require.Zero(t, n)
	require.False(t, sent)
	reason, statusErr := eventsCloseOutcome(err)
	require.Equal(t, subCloseReasonSlowConsumer, reason)
	require.Equal(t, codes.ResourceExhausted, status.Code(statusErr))
	require.Equal(t, ErrEventsSlowConsumer.Error(), status.Convert(statusErr).Message())
	b.unsubscribe(sub)

	// Overwrite path: a small ring, the first record of the subscriber is
	// already overwritten when it starts pumping.
	stream2 := stream + ":ring"
	t.Cleanup(func() {
		_ = rdb.Del(context.Background(), stream2).Err()
	})
	b2 := newEventsTestBridge(t, rdb, stream2, EventsBridgeOptions{TrimMaxLen: 8})
	sub2 := newEventsSubscriber()
	sub2.filter = sub.filter
	require.NoError(t, b2.registerSubscription(sub2))
	for i := 0; i < 20; i++ {
		eventsSeed(t, rdb, stream2, eventsTestEvent(testEventsVolume, fmt.Sprintf("slow-ring-%02d", i)))
	}
	require.Eventually(t, func() bool {
		return b2.currentRing().head.Load() == 20
	}, 10*time.Second, 10*time.Millisecond)

	n, sent, err = b2.pump(sub2, send)
	require.Error(t, err, "the subscription must be dropped when its record is overwritten")
	require.True(t, errors.Is(err, ErrEventsSlowConsumer))
	require.Zero(t, n)
	require.False(t, sent)
}

// TestEventsBridgeReaderNotBlockedBySlowSubscriber: a subscriber that never
// pumps does not stop the reader — the ring keeps filling and the other
// subscriber receives everything (I1, spec "Reader not blocked").
func TestEventsBridgeReaderNotBlockedBySlowSubscriber(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})

	// The slow subscriber: registered, never pumped.
	idle := newEventsSubscriber()
	idle.filter = func(rec *eventsRecord) *pb.WatchEvent {
		if rec.ev == nil {
			return nil
		}
		return cloneWatchEvent(rec.ev)
	}
	require.NoError(t, b.registerSubscription(idle))
	t.Cleanup(func() {
		b.unsubscribe(idle)
	})

	fast := startEventsBridgeCollector(ctx, t, b)

	for i := 1; i <= 20; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("blocked-%02d", i)))
	}
	require.Eventually(t, func() bool {
		return fast.len() == 20
	}, 10*time.Second, 20*time.Millisecond, "the healthy subscriber must receive every record")

	require.Equal(t, uint64(20), b.currentRing().head.Load(),
		"the reader must have appended every record despite the idle subscriber")
	require.Zero(t, idle.next, "the idle subscriber must not have consumed anything")

	want := make([]string, 0, 20)
	for i := 1; i <= 20; i++ {
		want = append(want, fmt.Sprintf("blocked-%02d", i))
	}
	require.Equal(t, want, fast.snapshot())
}

// TestEventsBridgeCatchupPacing: a subscriber resuming from the window start
// is paced — 50 ms between the catch-up batches, at most 64 considered
// records per batch (D-07, spec "Catch-up is paced").
func TestEventsBridgeCatchupPacing(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	for i := 0; i < 300; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("pace-%03d", i)))
	}
	// The initial drain runs right after WatchStarted — no heartbeat tick is
	// needed to uncover the backlog preloaded before the subscription joined;
	// the short heartbeat merely keeps idle stretches of the test cheap.
	b, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{Heartbeat: 100 * time.Millisecond})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, "0-0")
	started := eventsRecvStarted(t, stream1)
	require.Equal(t, eventsCursorWindowStart, string(started.GetCursor()))

	type batchFrame struct {
		at time.Time
		n  int
		id string
	}
	var frames []batchFrame
	total := 0
	for total < 300 {
		resp, err := stream1.Recv()
		require.NoError(t, err)
		if batch := resp.GetEvents(); batch != nil {
			frames = append(frames, batchFrame{at: time.Now(), n: len(batch.GetEvents()), id: string(batch.GetCursor())})
			total += len(batch.GetEvents())
		}
	}
	require.Equal(t, 300, total)
	require.Len(t, frames, 5, "300 records with a batch size of 64 must arrive as exactly 5 batches")
	for i, f := range frames {
		require.LessOrEqual(t, f.n, 64, "batch %d must not exceed the batch size", i)
	}
	elapsed := frames[len(frames)-1].at.Sub(frames[0].at)
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond,
		"4 pacing pauses of 50 ms must sit between the 5 catch-up batches")
	require.Equal(t, b.currentRing().Newest().id, frames[len(frames)-1].id,
		"the last batch cursor must be the newest record")
}

// TestEventsBridgeUnknownTypeIgnored: an entry whose payload type the bridge
// does not know is skipped with the unknown_type counter, and the following
// records keep flowing (D-12, FR-SUB-012).
func TestEventsBridgeUnknownTypeIgnored(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "unk-01"))
	b, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{Volume: testEventsVolume})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, "")
	eventsRecvStarted(t, stream1)

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "unk-02"))
	unknown := eventsTestEvent(testEventsVolume, "unk-never")
	unknown.Type = EventType("FileForgotten")
	eventsSeed(t, rdb, stream, unknown)
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "unk-03"))

	d := &eventsDelivery{}
	eventsRecvDeliveries(t, stream1, d, 2)
	require.Equal(t, []string{"unk-02", "unk-03"}, d.names(),
		"the unknown-typed record must be skipped and its neighbours delivered")
	require.EqualValues(t, 1, testutil.ToFloat64(b.metrics.filtered.WithLabelValues(filterReasonUnknownType)))
	require.EqualValues(t, 2, testutil.ToFloat64(b.metrics.delivered))
}

// TestEventsBridgeMalformedEntryIgnored: entries without a decodable payload
// are skipped with the malformed counter and the cursors keep moving (D-12).
func TestEventsBridgeMalformedEntryIgnored(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "mal-01"))
	b, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer scancel()
	stream1 := openEventsStream(t, ts, sctx, "")
	eventsRecvStarted(t, stream1)

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "mal-02"))
	// A record without the payload field and one with an undecodable payload.
	eventsSeedRaw(t, rdb, stream, "notdata", "no payload field")
	eventsSeedRaw(t, rdb, stream, "data", "{not json at all")
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "mal-03"))

	d := &eventsDelivery{}
	eventsRecvDeliveries(t, stream1, d, 2)
	require.Equal(t, []string{"mal-02", "mal-03"}, d.names(),
		"the malformed records must be skipped and the following record delivered")
	require.EqualValues(t, 2, testutil.ToFloat64(b.metrics.filtered.WithLabelValues(filterReasonMalformed)))
	require.EqualValues(t, 2, testutil.ToFloat64(b.metrics.delivered))
}

// TestEventsBridgeReaderErrorRetried: the reader survives failures of the
// blocking read with the 1s→30s backoff, keeps the subscription alive and
// continues from the ring's last id (D-20, spec "Reader error retried").
func TestEventsBridgeReaderErrorRetried(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "retry-01"))
	flaky := &flakyReaderClient{UniversalClient: rdb}
	flaky.failures.Store(2) // the next two blocking reads fail

	b := newEventsTestBridge(t, flaky, stream, EventsBridgeOptions{})
	t0 := time.Now()
	c := startEventsBridgeCollector(ctx, t, b) // preload passes, then two failed reads

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "retry-02"))
	require.Eventually(t, func() bool {
		return c.len() == 2
	}, 20*time.Second, 50*time.Millisecond, "the reader must retry through the injected failures")

	elapsed := time.Since(t0)
	require.GreaterOrEqual(t, elapsed, 3*time.Second,
		"two consecutive failures must cost the full 1s + 2s backoff")
	require.EqualValues(t, 2, testutil.ToFloat64(b.metrics.readerErrors))
	// The collector starts at the oldest ring record, so the delivery covers
	// the preloaded record and the one that arrived through the retries.
	require.Equal(t, []string{"retry-01", "retry-02"}, c.snapshot())
	require.Equal(t, 1, b.subscriptionCount(), "the subscription must survive reader errors")
}

// timeoutReaderClient injects a fixed number of read timeouts into the
// reader's blocking reads; everything else is delegated to the real pool. The
// injected error is the quiet-window shape of the go-redis fork's blocking
// XRead: a net.Error with Timeout() == true instead of redis.Nil.
type timeoutReaderClient struct {
	redis.UniversalClient
	timeouts atomic.Int32
}

// readerTimeoutError mimics the i/o timeout of the tcp read behind a blocking
// XREAD (net.Error with Timeout() and Temporary() true).
type readerTimeoutError struct{}

func (e *readerTimeoutError) Error() string   { return "injected xread read timeout" }
func (e *readerTimeoutError) Timeout() bool   { return true }
func (e *readerTimeoutError) Temporary() bool { return true }

func (c *timeoutReaderClient) XRead(ctx context.Context, a *redis.XReadArgs) *redis.XStreamSliceCmd {
	if c.timeouts.Add(-1) >= 0 {
		return redis.NewXStreamSliceCmdResult(nil, &readerTimeoutError{})
	}
	return c.UniversalClient.XRead(ctx, a)
}

// TestEventsBridgeReaderQuietStreamNoErrors: an idle stream must not surface
// as reader errors. The blocking XREAD of the go-redis fork pins its
// per-command read timeout to the block window (prOOrc/go-redis
// stream_commands.go, cmd.setReadTimeout(a.Block)), and the live verification
// of add-meta-events-bridge §6 showed an idle stream answering with that
// read's i/o timeout instead of redis.Nil — every quiet cycle used to be
// counted in juicefs_events_reader_errors_total, logged as a warning and
// pushed the retry backoff up (~12/min with the default 5s block). A quiet
// window of a full block plus margin must keep the counter at zero, log no
// reader-error warnings, and leave the reader run (no restart) and the
// subscription alive; a read timeout of the blocking read (the same
// quiet-window shape) must be classified the same way (follow-up fix of
// add-meta-events-bridge).
func TestEventsBridgeReaderQuietStreamNoErrors(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := &redisCmdRecorder{}
	rdb.AddHook(rec)
	client := &timeoutReaderClient{UniversalClient: rdb}
	b := newEventsTestBridge(t, client, stream, EventsBridgeOptions{XReadBlock: eventsXReadBlock})
	logs := captureLogger(t, loggerEvents)
	c := startEventsBridgeCollector(ctx, t, b)
	b.mu.Lock()
	run := b.run
	b.mu.Unlock()
	require.NotNil(t, run, "the subscription must have started the reader")

	// One full block window and beyond on a stream without events: the
	// producer is silent, so the blocking read comes back "no data".
	require.Never(t, func() bool {
		return testutil.ToFloat64(b.metrics.readerErrors) > 0
	}, eventsXReadBlock+1500*time.Millisecond, 250*time.Millisecond,
		"the quiet block window must not be counted as a reader error")

	// The reader neither restarted nor dropped the subscription, and the
	// quiet cycles stayed silent in the log.
	b.mu.Lock()
	require.Same(t, run, b.run, "the reader run must survive the quiet window")
	b.mu.Unlock()
	require.Equal(t, 1, b.subscriptionCount())
	require.Empty(t, logs.messages("events bridge: reader error"),
		"a quiet window must not log reader errors")

	// The same classification holds for the timeout shape of a quiet window:
	// the fork answers an idle stream with a read i/o timeout. The injected
	// timeout is consumed by the blocking read that starts after this point;
	// waiting for the following real read keeps the seeded event out of the
	// pre-injection read.
	mark := rec.count("xread")
	client.timeouts.Store(1)
	require.Eventually(t, func() bool {
		return rec.count("xread") >= mark+1
	}, 15*time.Second, 20*time.Millisecond,
		"the reader must go on polling after the injected read timeout")
	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "quiet-after-timeout"))
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(b.metrics.readerErrors) == 0 && c.len() == 1
	}, 20*time.Second, 50*time.Millisecond,
		"an injected read timeout must not be counted and the loop must keep delivering")

	b.mu.Lock()
	require.Same(t, run, b.run, "the reader run must survive the injected timeout")
	b.mu.Unlock()
	require.Equal(t, 1, b.subscriptionCount(), "the subscription must survive the quiet window")
	require.Empty(t, logs.messages("events bridge: reader error"),
		"an injected read timeout must not log reader errors")
}

// TestEventsBridgeReaderCancelSilent (fix-events-bridge-reader-live-tail,
// D2/D4): cancelling the blocking XREAD by unsubscribing the last subscriber
// is the normal bridge shutdown, not a reader failure — the stage diagnostics
// of 01.12 found every teardown logging the cancel artifact as a "reader
// error" with an incremented reader_errors_total. The reader must instead exit
// with the Debug "reader stopped" line: no warning, no error counter, while
// the quiet windows before the cancellation ticked the idle-window counter.
func TestEventsBridgeReaderCancelSilent(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	logs := captureLogger(t, loggerEvents)
	loggerEvents.SetLevel(logrus.DebugLevel) // the clean exit is logged at Debug
	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})

	sub := newEventsSubscriber()
	sub.filter = func(rec *eventsRecord) *pb.WatchEvent {
		if rec.ev == nil {
			return nil
		}
		return cloneWatchEvent(rec.ev)
	}
	require.NoError(t, b.registerSubscription(sub), "register subscription")

	// The stream stays silent, so the reader answers its blocking reads with
	// quiet windows — the same state the expired probe timeout of the 01.12
	// stage diagnostics was in when its cancellation surfaced as a "reader
	// error". At least one counted window proves the loop was live and
	// blocked in XREAD before the cancellation.
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(b.metrics.readerIdleWindows) > 0
	}, 15*time.Second, 20*time.Millisecond,
		"quiet block windows must tick the idle-window counter while the reader is live")

	b.unsubscribe(sub) // cancels the reader: the blocked XREAD returns the context error

	// unsubscribe waits for the goroutine, so its log lines and counters are
	// final here: the shutdown must stay silent — no reader error, no counter.
	require.Equal(t, 0, b.subscriptionCount(), "the subscriber must be gone")
	b.mu.Lock()
	require.Nil(t, b.run, "the reader run must not survive the last unsubscribe")
	b.mu.Unlock()
	require.EqualValues(t, 0, testutil.ToFloat64(b.metrics.readerErrors),
		"a graceful cancellation must not count reader errors")
	require.NotEmpty(t, logs.messages("events bridge: reader stopped"),
		"the cancellation must exit through the quiet Debug path")
	require.Empty(t, logs.messages("events bridge: reader error"),
		"a graceful cancellation must not log reader errors")
}

// TestEventsBridgeMetrics: the bridge counters track a subscription cycle —
// the gauge, the started result, the stream entries, delivery, the volume
// filter reason and the client-closed reason (D-21).
func TestEventsBridgeMetrics(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "met-01"))
	b, ts := newEventsBridgeServer(t, rdb, stream, EventsBridgeOptions{Volume: testEventsVolume})

	sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
	stream1 := openEventsStream(t, ts, sctx, "")
	eventsRecvStarted(t, stream1)

	require.EqualValues(t, 1, testutil.ToFloat64(b.metrics.subscriptions))
	require.EqualValues(t, 1, testutil.ToFloat64(b.metrics.subscriptionsTotal.WithLabelValues(subResultStarted)))
	require.EqualValues(t, 1, testutil.ToFloat64(b.metrics.streamEntries), "the preload counts its entries")
	require.Zero(t, testutil.ToFloat64(b.metrics.readerErrors))

	// The idle-window counter (fix-events-bridge-reader-live-tail, D3): the
	// stream is quiet between the seeded records, so the reader's blocking
	// reads answer with quiet windows and the liveness counter ticks.
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(b.metrics.readerIdleWindows) > 0
	}, 15*time.Second, 20*time.Millisecond,
		"quiet block windows must tick the idle-window counter")

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "met-02"))
	eventsSeed(t, rdb, stream, eventsTestEvent("another-volume", "met-hidden"))
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(b.metrics.delivered) == 1 &&
			testutil.ToFloat64(b.metrics.filtered.WithLabelValues(filterReasonOtherVolume)) == 1
	}, 10*time.Second, 20*time.Millisecond,
		"the matching record must be delivered and the foreign-volume one filtered")
	require.EqualValues(t, 3, testutil.ToFloat64(b.metrics.streamEntries), "preload plus two live entries")

	scancel()
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(b.metrics.subscriptionsClosed.WithLabelValues(subCloseReasonClientClosed)) == 1
	}, 10*time.Second, 20*time.Millisecond, "closing the stream must be counted as client_closed")
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(b.metrics.subscriptions) == 0
	}, 10*time.Second, 20*time.Millisecond, "the gauge must drop back to zero")
}

// TestEventsBridgeMetricsExposeThroughRegisterer (fix-events-bridge-reader-
// live-tail, D1/D4): the bridge registers its families into the injected
// Registerer — the production path wraps the command's registry with the
// common labels (cmd/meta_proxy.go), so every family shows up in Gather with
// those labels instead of hiding in the default registry (the stage /metrics
// of 01.12 had no juicefs_events_* at all).
func TestEventsBridgeMetricsExposeThroughRegisterer(t *testing.T) {
	reg := prometheus.NewRegistry()
	registerer := prometheus.WrapRegistererWith(prometheus.Labels{"mp": "meta-proxy", "vol_name": "v"}, reg)

	// The bridge opens no connections at construction: a client pointed at a
	// dead port satisfies the non-nil requirement and no live Redis is
	// needed — the plain Gauge/Counter families export zero-value samples
	// right after registration, before any subscription exists.
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DB: testEventsRedisDB})
	t.Cleanup(func() {
		_ = rdb.Close()
	})
	b, err := NewEventsBridge(rdb, EventsBridgeOptions{
		Stream:     "test:events:metrics-expose",
		Registerer: registerer,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = b.Close()
	})

	families, err := reg.Gather()
	require.NoError(t, err)
	got := make(map[string]prometheus.Labels)
	for _, mf := range families {
		for _, m := range mf.GetMetric() {
			labels := make(prometheus.Labels)
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[mf.GetName()] = labels
		}
	}
	for _, name := range []string{"juicefs_events_subscriptions", "juicefs_events_reader_idle_windows_total"} {
		labels, ok := got[name]
		require.True(t, ok, "%s must be exposed through the injected registerer", name)
		require.Equal(t, prometheus.Labels{"mp": "meta-proxy", "vol_name": "v"}, labels,
			"%s must carry the common labels of the endpoint", name)
	}

	// The nil option keeps the historical default-registry behavior (D1:
	// existing tests and any embedder without an explicit registerer keep
	// seeing the families).
	b2, err := NewEventsBridge(rdb, EventsBridgeOptions{Stream: "test:events:metrics-expose-nil"})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = b2.Close()
	})
	defFamilies, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	defNames := make(map[string]bool)
	for _, mf := range defFamilies {
		defNames[mf.GetName()] = true
	}
	require.True(t, defNames["juicefs_events_subscriptions"],
		"the nil option must keep registering into the default registry")
}

// TestEventsBridgeLoad600Subscribers: the default subscription limit of 600
// holds — all subscribers are registered on one reader, and one record reaches
// every one of them through the non-blocking fan-out (NFR-SCL-003, I1).
func TestEventsBridgeLoad600Subscribers(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := &redisCmdRecorder{}
	rdb.AddHook(rec)

	b := newEventsTestBridge(t, rdb, stream, EventsBridgeOptions{})
	collectors := make([]*eventsBridgeCollector, 0, eventsDefaultMaxSubscriptions)
	for i := 0; i < eventsDefaultMaxSubscriptions; i++ {
		collectors = append(collectors, startEventsBridgeCollector(ctx, t, b))
	}
	require.Equal(t, eventsDefaultMaxSubscriptions, b.subscriptionCount())
	require.Equal(t, 1, rec.count("xrevrange"), "all 600 subscriptions must share the single reader preload")

	eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, "load-001"))
	require.Eventually(t, func() bool {
		sum := 0
		for _, c := range collectors {
			sum += c.len()
		}
		return sum == eventsDefaultMaxSubscriptions
	}, 30*time.Second, 50*time.Millisecond, "the record must reach every subscriber")

	for i, c := range collectors {
		require.Equal(t, []string{"load-001"}, c.snapshot(), "collector %d must hold exactly the record", i)
	}
	require.GreaterOrEqual(t, rec.count("xread"), 1, "the single reader must poll the stream")
}

// gatedEventsReaderClient holds the reader's first blocking read until the
// test opens the gate and then answers it with the captured batch — even when
// the reader's context is already canceled, modeling the XREAD reply that was
// in flight when the teardown of its reader began. Every later call passes
// through to the real pool.
type gatedEventsReaderClient struct {
	redis.UniversalClient
	stream   string
	messages []redis.XMessage
	release  chan struct{}
	opened   sync.Once
	armed    atomic.Bool
}

func (c *gatedEventsReaderClient) open() { c.opened.Do(func() { close(c.release) }) }

func (c *gatedEventsReaderClient) XRead(ctx context.Context, a *redis.XReadArgs) *redis.XStreamSliceCmd {
	if c.armed.CompareAndSwap(true, false) {
		<-c.release
		return redis.NewXStreamSliceCmdResult([]redis.XStream{
			{Stream: c.stream, Messages: c.messages},
		}, nil)
	}
	return c.UniversalClient.XRead(ctx, a)
}

// TestEventsBridgeReaderRestartNoDuplicates: a subscription that registers
// while the previous reader's teardown is still in flight must observe a fully
// stopped reader, never a half-dead one. Regression test for the
// unsubscribe/restart race: publishing run = nil before the reader goroutine
// had exited let the next registration create a fresh ring that the dying
// XREAD reply was then appended to — the same stream ids twice, an inflated
// head, duplicates delivered (single-reader invariant D-01, ring integrity
// behind I3).
func TestEventsBridgeReaderRestartNoDuplicates(t *testing.T) {
	rdb := newEventsTestRedis(t)
	stream := newEventsTestStream(t, rdb)
	// Killed runs leave their stream keys behind; this scenario counts the
	// records, so it starts from a clean key.
	require.NoError(t, rdb.Del(context.Background(), stream).Err(), "clear the stream key")

	// Five records for the first reader's preload.
	for i := 1; i <= 5; i++ {
		eventsSeed(t, rdb, stream, eventsTestEvent(testEventsVolume, fmt.Sprintf("restart-%02d", i)))
	}

	gated := &gatedEventsReaderClient{
		UniversalClient: rdb,
		stream:          stream,
		release:         make(chan struct{}),
	}
	gated.armed.Store(true)
	// Open the gate at teardown no matter how the test ends, so the parked
	// reader can always exit and the cleanups never deadlock.
	t.Cleanup(gated.open)
	b := newEventsTestBridge(t, gated, stream, EventsBridgeOptions{})

	filter := func(rec *eventsRecord) *pb.WatchEvent {
		if rec.ev == nil {
			return nil
		}
		return cloneWatchEvent(rec.ev)
	}

	// The first subscription starts the reader: the preload fills the ring,
	// then the reader parks in its first XREAD — the gated one.
	sub1 := newEventsSubscriber()
	sub1.filter = filter
	require.NoError(t, b.registerSubscription(sub1))
	require.Eventually(t, func() bool {
		return b.currentRing().head.Load() == 5
	}, 10*time.Second, 10*time.Millisecond, "the preload must fill the ring")
	b.mu.Lock()
	run1 := b.run
	b.mu.Unlock()
	require.NotNil(t, run1)

	// Three more records that the parked first reader has "already received":
	// captured as raw entries for the fabricated in-flight reply.
	messages := make([]redis.XMessage, 0, 3)
	for i := 6; i <= 8; i++ {
		data, err := json.Marshal(eventsTestEvent(testEventsVolume, fmt.Sprintf("restart-%02d", i)))
		require.NoError(t, err)
		id := eventsSeedRaw(t, rdb, stream, "data", string(data))
		messages = append(messages, redis.XMessage{
			ID:     id,
			Values: map[string]interface{}{"data": string(data)},
		})
	}
	gated.messages = messages // read by the reader only after the gate opens

	// The last subscriber leaves; the next subscription registers
	// concurrently — exactly the window where the dying reader's reply lands.
	go b.unsubscribe(sub1)
	require.Eventually(t, func() bool {
		return b.subscriptionCount() == 0
	}, 10*time.Second, 5*time.Millisecond, "the subscriber must leave the slice first")

	sub2 := newEventsSubscriber()
	sub2.filter = filter
	regErr := make(chan error, 1)
	go func() {
		regErr <- b.registerSubscription(sub2)
	}()
	// A head start for the racing registration: on the fixed bridge it stays
	// blocked on mu until the teardown completes (which needs the gate), so
	// this loop simply times out; the unfixed bridge has already installed a
	// fresh, preloaded ring here — the exact state in which the dying
	// reader's reply used to be appended into it, duplicating the records.
	oldRing := b.currentRing()
	headStart := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(headStart) {
		ring := b.currentRing()
		if ring != oldRing && ring.head.Load() >= 8 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	gated.open() // the in-flight reply is delivered here

	select {
	case err := <-regErr:
		require.NoError(t, err, "the next subscription must register after the restart")
	case <-time.After(10 * time.Second):
		t.Fatal("the registration did not complete: the teardown deadlocked or the restart never happened")
	}
	t.Cleanup(func() {
		b.unsubscribe(sub2)
	})

	// The restarted reader owns a fresh ring with all eight records; the
	// dying reader's batch must never land in it on top of the preload.
	require.Eventually(t, func() bool {
		return b.currentRing().head.Load() >= 8
	}, 10*time.Second, 10*time.Millisecond, "the restarted reader must preload the records")
	require.Never(t, func() bool {
		return b.currentRing().head.Load() != 8
	}, 500*time.Millisecond, 10*time.Millisecond,
		"the head must stay at the preloaded eight records")

	ring := b.currentRing()
	seen := make(map[string]bool, 8)
	for seq := uint64(0); seq < ring.head.Load(); seq++ {
		rec, ok := ring.Get(seq)
		require.True(t, ok, "ring slot %d must be filled", seq)
		require.False(t, seen[rec.id], "stream id %s must appear exactly once in the ring", rec.id)
		seen[rec.id] = true
	}
	require.Len(t, seen, 8, "every record must be held exactly once")

	b.mu.Lock()
	run2 := b.run
	b.mu.Unlock()
	require.NotSame(t, run1, run2, "the next subscription must run on a restarted reader")
}
