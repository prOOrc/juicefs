//go:build !noredis
// +build !noredis

/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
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
	"crypto/tls"
	"crypto/x509"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
)

// WatchEventsProtocolVersion is the only wire version spoken by this proxy's
// WatchEvents implementation (add-meta-events-bridge).
const WatchEventsProtocolVersion uint32 = 1

const (
	eventsDefaultRingSize         = 10000
	eventsDefaultMaxSubscriptions = 600
	eventsDefaultMaxLag           = 1024
	eventsDefaultBatchSize        = 64
	eventsHeartbeatInterval       = 30 * time.Second
	eventsPermRecheckInterval     = 60 * time.Second
	eventsXReadBlock              = 5 * time.Second
	eventsCatchupPause            = 50 * time.Millisecond
	eventsReaderMinBackoff        = time.Second
	eventsReaderMaxBackoff        = 30 * time.Second
	eventsCursorWindowStart       = "0-0"
)

var (
	// errEventsBridgeClosed is returned to a registering subscriber when the
	// bridge has been closed (or is closing) and cannot serve new streams.
	errEventsBridgeClosed = errors.New("events bridge: closed")
)

// eventsReaderRun is one lifecycle of the reader goroutine. A registering
// subscriber starts the run and waits for started (closed once the preload
// outcome is recorded); it then either appends (err == nil) or reports the
// failure. The run object is replaced on every (re)start; the bridge keeps
// only the live one in run.
type eventsReaderRun struct {
	cancel   context.CancelFunc
	done     chan struct{} // closed when the goroutine has exited
	started  chan struct{} // closed after the preload outcome is recorded
	err      error         // preload outcome, written before started closes
	resolved bool          // err is final; written under b.mu before started closes
}

var loggerEvents = utils.GetLogger("juicefs-events")

// EventsBridgeOptions configures the WatchEvents bridge. It carries only the
// option fields; zero values are resolved to defaults in NewEventsBridge.
// The stream and its retention (TrimMaxLen) come from the outbox
// configuration of the producer (OutboxConfig) — the bridge has no stream
// setting of its own.
type EventsBridgeOptions struct {
	Stream           string        // OutboxConfig.Stream
	TrimMaxLen       int64         // OutboxConfig.TrimMaxLen; >0 defines the ring capacity
	Volume           string        // format.Name; "" — do not filter by volume
	MaxSubscriptions int           // 0 → 600; <0 — error
	MaxLag           int           // 0 → 1024
	BatchSize        int           // 0 → 64
	Heartbeat        time.Duration // 0 → 30s
	PermRecheck      time.Duration // 0 → 60s
	XReadBlock       time.Duration // 0 → 5s
	// Registerer is where the juicefs_events_* families are registered
	// (fix-events-bridge-reader-live-tail, D1): nil means
	// prometheus.DefaultRegisterer, so existing tests keep their behavior;
	// the production path passes the command's registry-wrapped registerer
	// (cmd/meta_proxy.go) so the families show up in the served /metrics
	// endpoint next to go_redis_pool_* instead of staying invisible in the
	// default registry.
	Registerer prometheus.Registerer
}

// eventsSubscriber is one WatchEvents stream served from the ring. The reader
// never blocks on a subscriber: it only drops a token into wake (capacity 1).
type eventsSubscriber struct {
	wake       chan struct{} // capacity 1: the reader signals new ring entries
	superseded chan struct{} // closed when a newer stream replaces this one

	next   uint64 // next ring seq to consider
	lastID string // stream id of the last considered record (cursor)
	target uint64 // ring head captured at registration; catch-up goal

	checkPerm bool // re-check the permission generation on permRecheck ticks
	filter    func(*eventsRecord) *pb.WatchEvent
}

// newEventsSubscriber creates the subscriber shell. The wake channel MUST
// have capacity 1: fan-out never blocks on it (I1).
func newEventsSubscriber() *eventsSubscriber {
	return &eventsSubscriber{
		wake:       make(chan struct{}, 1),
		superseded: make(chan struct{}),
	}
}

// EventsBridge streams outbox records to WatchEvents subscriptions. It is the
// proxy-side core (add-meta-events-bridge): a single lazy reader appends
// decoded outbox entries into an in-memory ring, and subscriber goroutines
// filter and deliver from that ring. The bridge owns no engines and issues
// only XREVRANGE (once, at reader start) and XREAD (reader loop) commands.
type EventsBridge struct {
	stream           string
	volume           string
	maxSubscriptions int
	maxLag           int
	batchSize        int
	heartbeat        time.Duration
	permRecheck      time.Duration
	xReadBlock       time.Duration
	ringSize         int

	rdb redis.UniversalClient

	// ring is swapped only when the reader (re)starts, which happens while no
	// subscriber exists; readers load the pointer without the lock.
	ring atomic.Pointer[eventsRing]

	// subs is a copy-on-write slice: mutations build a new slice under mu and
	// publish it via the atomic pointer, so fanout reads lock-free.
	subs atomic.Pointer[[]*eventsSubscriber]

	mu      sync.Mutex // guards subs mutations, reader lifecycle, closed
	run     *eventsReaderRun
	closed  bool
	metrics *eventsMetrics
}

// NewEventsBridge creates the bridge. It opens no connections and starts no
// goroutines: the reader is lazy and runs only while at least one
// subscription is registered.
func NewEventsBridge(rdb redis.UniversalClient, opts EventsBridgeOptions) (*EventsBridge, error) {
	if rdb == nil {
		return nil, errors.New("events bridge: redis client is nil")
	}
	if opts.Stream == "" {
		return nil, errors.New("events bridge: stream name is empty")
	}
	if opts.MaxSubscriptions < 0 {
		return nil, errors.New("events bridge: max subscriptions must not be negative")
	}
	if opts.TrimMaxLen < 0 {
		return nil, errors.New("events bridge: trim max len must not be negative")
	}

	ringSize := eventsDefaultRingSize
	if opts.TrimMaxLen > 0 {
		ringSize = int(opts.TrimMaxLen)
	}
	maxSubscriptions := opts.MaxSubscriptions
	if maxSubscriptions == 0 {
		maxSubscriptions = eventsDefaultMaxSubscriptions
	}
	maxLag := opts.MaxLag
	if maxLag == 0 {
		maxLag = eventsDefaultMaxLag
	}
	batchSize := opts.BatchSize
	if batchSize == 0 {
		batchSize = eventsDefaultBatchSize
	}
	heartbeat := opts.Heartbeat
	if heartbeat == 0 {
		heartbeat = eventsHeartbeatInterval
	}
	permRecheck := opts.PermRecheck
	if permRecheck == 0 {
		permRecheck = eventsPermRecheckInterval
	}
	xReadBlock := opts.XReadBlock
	if xReadBlock == 0 {
		xReadBlock = eventsXReadBlock
	}

	b := &EventsBridge{
		stream:           opts.Stream,
		volume:           opts.Volume,
		maxSubscriptions: maxSubscriptions,
		maxLag:           maxLag,
		batchSize:        batchSize,
		heartbeat:        heartbeat,
		permRecheck:      permRecheck,
		xReadBlock:       xReadBlock,
		ringSize:         ringSize,
		rdb:              rdb,
		metrics:          newEventsMetrics(opts.Registerer),
	}
	empty := make([]*eventsSubscriber, 0)
	b.subs.Store(&empty)
	b.ring.Store(newEventsRing(ringSize))
	return b, nil
}

// NewEventsRedisClient builds the dedicated Redis pool of the bridge from the
// meta-backend URL — the same URL passed to meta.NewClient. The pool is
// separate from the engine client: a blocked XREAD pins its connection, and
// cancelling a blocked read closes it, which would break TxPipelined on a
// shared client (D-02). The bridge only ever issues XREVRANGE and XREAD on
// this pool, so retries are disabled: a failed XREAD is retried by the reader
// loop itself with its own backoff.
func NewEventsRedisClient(rawURL string) (redis.UniversalClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.Wrap(err, "events bridge: parse redis url")
	}
	values := u.Query()
	query := queryMap{&values}
	readTimeout := query.duration("read-timeout", "read_timeout", time.Second*30)
	writeTimeout := query.duration("write-timeout", "write_timeout", time.Second*5)
	skipVerify := query.pop("insecure-skip-verify")
	certFile := query.pop("tls-cert-file")
	keyFile := query.pop("tls-key-file")
	caCertFile := query.pop("tls-ca-cert-file")
	tlsServerName := query.pop("tls-server-name")
	u.RawQuery = values.Encode()

	opt, err := redis.ParseURL(u.String())
	if err != nil {
		return nil, errors.Wrap(err, "events bridge: parse redis url")
	}
	// TLS options follow pkg/meta/redis.go (same query parameters).
	if opt.TLSConfig != nil {
		opt.TLSConfig.ServerName = tlsServerName // use the host of each connection as ServerName
		opt.TLSConfig.InsecureSkipVerify = skipVerify != ""
		if certFile != "" {
			cert, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return nil, errors.Wrap(err, "events bridge: load certificate pair")
			}
			opt.TLSConfig.Certificates = []tls.Certificate{cert}
		}
		if caCertFile != "" {
			caCert, err := os.ReadFile(caCertFile)
			if err != nil {
				return nil, errors.Wrap(err, "events bridge: read ca cert file")
			}
			caCertPool := x509.NewCertPool()
			caCertPool.AppendCertsFromPEM(caCert)
			opt.TLSConfig.RootCAs = caCertPool
		}
	}
	if opt.Password == "" {
		opt.Password = os.Getenv("REDIS_PASSWORD")
	}
	if opt.Password == "" {
		opt.Password = os.Getenv("META_PASSWORD")
	}
	if opt.Password == "" {
		if passwordFile := os.Getenv("META_PASSWORD_FILE"); passwordFile != "" {
			password, err := readPasswordFromFile(passwordFile)
			if err != nil {
				return nil, err
			}
			opt.Password = password
		}
	}
	opt.MaxRetries = -1 // the reader loop owns retries (1s→30s backoff)
	opt.ReadTimeout = readTimeout
	opt.WriteTimeout = writeTimeout
	opt.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	return redis.NewClient(opt), nil
}

// currentRing returns the ring the reader currently fills.
func (b *EventsBridge) currentRing() *eventsRing {
	return b.ring.Load()
}

// ringCap returns the ring capacity: TrimMaxLen when positive, otherwise the
// default window size (D-04).
func (b *EventsBridge) ringCap() int {
	return b.ringSize
}

// registerSubscription ensures the reader is running and its preload has
// succeeded, then appends the subscriber to the copy-on-write slice and fixes
// its catch-up target at the ring head (execution flow A.6/A.7). The waits
// happen outside mu; no network send happens under it. A preload failure is
// returned to the caller, which maps it to the "events: stream unavailable"
// status, and the failed run is dropped so the next attempt starts fresh.
func (b *EventsBridge) registerSubscription(s *eventsSubscriber) error {
	if s == nil {
		return errors.New("events bridge: nil subscriber")
	}
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return errEventsBridgeClosed
		}
		run := b.run
		if run == nil {
			// Lazy start (D-01): no subscriber existed, so no reader ran. The
			// ring is recreated for the preload — the window starts afresh and
			// no subscriber can hold the old ring at this point.
			b.ring.Store(newEventsRing(b.ringSize))
			ctx, cancel := context.WithCancel(context.Background())
			run = &eventsReaderRun{
				cancel:  cancel,
				done:    make(chan struct{}),
				started: make(chan struct{}),
			}
			b.run = run
			b.mu.Unlock()
			go b.runReader(ctx, run)
			<-run.started
			continue
		}
		if !run.resolved {
			// Preload in flight: wait for its outcome with the other
			// registrants before touching the subscriber list.
			b.mu.Unlock()
			<-run.started
			continue
		}
		if run.err != nil {
			// Preload failed: drop the run so the next attempt starts fresh
			// and report the failure (execution flow A.6 → Unavailable).
			b.run = nil
			b.mu.Unlock()
			run.cancel() // the goroutine exits on its own; cancel just releases the ctx
			return run.err
		}
		old := *b.subs.Load()
		appended := make([]*eventsSubscriber, len(old)+1)
		copy(appended, old)
		appended[len(old)] = s
		b.subs.Store(&appended)
		s.target = b.currentRing().head.Load()
		b.metrics.subscriptions.Set(float64(len(appended)))
		b.metrics.subscriptionsTotal.WithLabelValues(subResultStarted).Inc()
		b.mu.Unlock()
		return nil
	}
}

// unsubscribe removes the subscriber from the slice; when the last one is
// gone the reader is cancelled and its exit awaited (execution flow C). The
// whole teardown happens under mu and the run is published as nil only after
// the goroutine has exited: a registration racing the teardown must not see a
// reader-less bridge while the old goroutine is still alive, or it would
// create a fresh ring for a new reader while the dying XREAD result is about
// to be appended through currentRing — two slots per stream id, an inflated
// head, duplicates delivered. The exiting goroutine needs no bridge lock (the
// cancel aborts its blocking XREAD or its backoff sleep; the exit path only
// closes run.done), so holding mu across the wait cannot deadlock.
func (b *EventsBridge) unsubscribe(s *eventsSubscriber) {
	if s == nil {
		return
	}
	b.mu.Lock()
	old := *b.subs.Load()
	idx := -1
	for i, cur := range old {
		if cur == s {
			idx = i
			break
		}
	}
	if idx < 0 {
		b.mu.Unlock()
		return
	}
	rest := make([]*eventsSubscriber, 0, len(old)-1)
	rest = append(rest, old[:idx]...)
	rest = append(rest, old[idx+1:]...)
	b.subs.Store(&rest)
	b.metrics.subscriptions.Set(float64(len(rest)))
	stop := len(rest) == 0 && b.run != nil
	if stop {
		run := b.run
		run.cancel()
		<-run.done
		b.run = nil
	}
	b.mu.Unlock()
}

// Close stops the reader goroutine if it is running and waits for its exit.
// It does not close the Redis client: the pool passed to NewEventsBridge (or
// created by NewEventsRedisClient) is owned by the caller. Close is
// idempotent.
func (b *EventsBridge) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	run := b.run
	b.run = nil
	b.mu.Unlock()
	if run != nil {
		run.cancel()
		<-run.done
	}
	return nil
}
