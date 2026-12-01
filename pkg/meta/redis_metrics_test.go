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
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

// poolMetricNames maps every exported go_redis_pool_* metric to its type and
// the value it must report for the fixed PoolStats of TestRedisPoolCollector.
var poolMetricNames = map[string]struct {
	typ   dto.MetricType
	value float64
}{
	"go_redis_pool_hits_total":                  {dto.MetricType_COUNTER, 11},
	"go_redis_pool_misses_total":                {dto.MetricType_COUNTER, 7},
	"go_redis_pool_timeouts_total":              {dto.MetricType_COUNTER, 3},
	"go_redis_pool_wait_count_total":            {dto.MetricType_COUNTER, 5},
	"go_redis_pool_wait_duration_seconds_total": {dto.MetricType_COUNTER, 2},
	"go_redis_pool_stale_conns_total":           {dto.MetricType_COUNTER, 9},
	"go_redis_pool_total_conns":                 {dto.MetricType_GAUGE, 4},
	"go_redis_pool_idle_conns":                  {dto.MetricType_GAUGE, 2},
	"go_redis_pool_pending_requests":            {dto.MetricType_GAUGE, 1},
}

func fixedPoolStats() *redis.PoolStats {
	return &redis.PoolStats{
		Hits:            11,
		Misses:          7,
		Timeouts:        3,
		WaitCount:       5,
		WaitDurationNs:  2_000_000_000, // 2s — the unit conversion under test
		StaleConns:      9,
		TotalConns:      4,
		IdleConns:       2,
		PendingRequests: 1,
	}
}

// metricValue reads the sample value honoring the family type.
func metricValue(t *testing.T, typ dto.MetricType, m *dto.Metric) float64 {
	t.Helper()
	if typ == dto.MetricType_COUNTER {
		return m.GetCounter().GetValue()
	}
	return m.GetGauge().GetValue()
}

// TestRedisPoolCollector checks the collector against fixed PoolStats: values,
// Counter/Gauge types, the single engine label, nil-Stats skipping, empty
// sources, and the absence of a baked-in juicefs_ prefix (it belongs to the
// registerer wrapper).
func TestRedisPoolCollector(t *testing.T) {
	newCollector := func() prometheus.Collector {
		return NewRedisPoolCollector(func(_ context.Context) []RedisPoolSample {
			return []RedisPoolSample{
				{Engine: EngineBase, Stats: fixedPoolStats()},
				{Engine: "/team-a", Stats: fixedPoolStats()},
				{Engine: "no-redis", Stats: nil}, // skipped
			}
		})
	}

	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(newCollector()); err != nil {
		t.Fatalf("register collector: %v", err)
	}
	mfs, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	if len(mfs) != len(poolMetricNames) {
		t.Fatalf("gathered %d metric families, want %d", len(mfs), len(poolMetricNames))
	}
	seen := make(map[string]bool, len(mfs))
	for _, mf := range mfs {
		name := mf.GetName()
		seen[name] = true
		if strings.Contains(name, "juicefs_") {
			t.Errorf("metric %s embeds the juicefs_ prefix; it must be added by the registerer only", name)
		}
		w, ok := poolMetricNames[name]
		if !ok {
			t.Errorf("unexpected metric family %s", name)
			continue
		}
		if got := mf.GetType(); got != w.typ {
			t.Errorf("%s: type %v, want %v", name, got, w.typ)
		}
		// nil Stats is skipped: exactly the two real engines report.
		if got := len(mf.GetMetric()); got != 2 {
			t.Errorf("%s: %d series, want 2 (nil Stats skipped)", name, got)
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := m.GetLabel()
			if len(labels) != 1 || labels[0].GetName() != "engine" {
				t.Errorf("%s: labels %v, want exactly one engine label", name, labels)
				continue
			}
			engine := labels[0].GetValue()
			if engine != EngineBase && engine != "/team-a" {
				t.Errorf("%s: unexpected engine value %q", name, engine)
			}
			if got := metricValue(t, w.typ, m); got != w.value {
				t.Errorf("%s{engine=%q}: %v, want %v", name, engine, got, w.value)
			}
		}
	}
	for name := range poolMetricNames {
		if !seen[name] {
			t.Errorf("metric family %s is missing", name)
		}
	}

	// Empty sources produce zero metric families.
	empty := prometheus.NewPedanticRegistry()
	empty.MustRegister(NewRedisPoolCollector(func(context.Context) []RedisPoolSample { return nil }))
	if mfs, err = empty.Gather(); err != nil {
		t.Fatalf("gather empty: %v", err)
	}
	if len(mfs) != 0 {
		t.Errorf("empty sources produced %d families, want 0", len(mfs))
	}

	// The mount registerer adds a juicefs_ prefix; no name may come out
	// double-prefixed.
	prefixed := prometheus.NewPedanticRegistry()
	if err := prometheus.WrapRegistererWithPrefix("juicefs_", prefixed).Register(newCollector()); err != nil {
		t.Fatalf("register wrapped collector: %v", err)
	}
	if mfs, err = prefixed.Gather(); err != nil {
		t.Fatalf("gather prefixed: %v", err)
	}
	if len(mfs) != len(poolMetricNames) {
		t.Fatalf("prefixed registry gathered %d families, want %d", len(mfs), len(poolMetricNames))
	}
	for _, mf := range mfs {
		name := mf.GetName()
		if strings.Contains(name, "juicefs_juicefs_") {
			t.Errorf("metric %s is double-prefixed", name)
		}
		// exactly one registerer prefix + the plain family name
		if !strings.HasPrefix(name, "juicefs_") || !strings.HasPrefix(strings.TrimPrefix(name, "juicefs_"), "go_redis_pool_") {
			t.Errorf("metric %s does not carry the registerer prefix", name)
		}
	}
}

// TestRedisPoolCollectorAfterClose: Collect after the client was closed must
// return without panicking (pool.Stats is read from a closed pool).
func TestRedisPoolCollectorAfterClose(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(NewRedisPoolCollector(func(_ context.Context) []RedisPoolSample {
		return []RedisPoolSample{{Engine: EngineBase, Stats: rdb.PoolStats()}}
	}))
	if err := rdb.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	mfs, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather after close: %v", err)
	}
	if len(mfs) != len(poolMetricNames) {
		t.Fatalf("gathered %d families after close, want %d", len(mfs), len(poolMetricNames))
	}
}

// dedupeMustRegister makes only MustRegister idempotent (swallowing
// AlreadyRegisteredError). baseMeta.InitMetrics — shared with dbMeta and out of
// this change's scope — registers the base collectors via MustRegister, which
// panics on a repeated call before the pool part is even reached; this wrapper
// lets a second InitMetrics reach the pool part, whose soft Register must
// degrade to a warning (design D3).
type dedupeMustRegister struct {
	prometheus.Registerer
}

func (d dedupeMustRegister) MustRegister(cs ...prometheus.Collector) {
	for _, c := range cs {
		if err := d.Registerer.Register(c); err != nil {
			var are prometheus.AlreadyRegisteredError
			if !errors.As(err, &are) {
				panic(err)
			}
		}
	}
}

// TestRedisMetaInitMetrics covers redisMeta.InitMetrics: nil registerer and nil
// client are no-ops, the base metrics are not shadowed by the override
// (invariant 3), and a duplicate pool registration logs a warning without
// panicking while keeping the first collector.
func TestRedisMetaInitMetrics(t *testing.T) {
	const poolAddr = "127.0.0.1:6379"
	skipWithoutTestRedis(t, poolAddr)

	conf := testConfig()
	conf.NoBGJob = true // keep background cleanup goroutines away from the engine
	mm, err := newRedisMeta("redis", poolAddr+"/15", conf)
	if err != nil {
		t.Fatalf("create redis meta: %v", err)
	}
	t.Cleanup(func() {
		if err := mm.Shutdown(); err != nil {
			t.Logf("shutdown meta: %v", err)
		}
	})
	m := mm.(*redisMeta)
	// The InitSharedMetrics background loop reads StatFS, which needs the
	// loaded format — initialize the engine like TestMetricsNotDoublePrefixed
	// does for memkv.
	if err := mm.Reset(); err != nil {
		t.Fatalf("reset meta: %v", err)
	}
	if err := mm.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %v", err)
	}
	b := m.getBase()

	t.Run("NilRegisterer", func(t *testing.T) {
		m.InitMetrics(nil) // must not panic
	})

	t.Run("NilClient", func(t *testing.T) {
		rdb := m.rdb
		m.rdb = nil
		t.Cleanup(func() { m.rdb = rdb })
		registry := prometheus.NewPedanticRegistry()
		m.InitMetrics(registry)
		mfs, err := registry.Gather()
		if err != nil {
			t.Fatalf("gather: %v", err)
		}
		for _, mf := range mfs {
			if strings.HasPrefix(mf.GetName(), "go_redis_pool_") {
				t.Errorf("nil client registered pool metric %s", mf.GetName())
			}
		}
	})

	t.Run("BaseMetricsNotShadowed", func(t *testing.T) {
		registry := prometheus.NewPedanticRegistry()
		m.InitMetrics(registry)
		m.InitSharedMetrics(registry)
		b.opCount.WithLabelValues("getattr").Inc() // force a child so meta_ops_total is exported
		mfs, err := registry.Gather()
		if err != nil {
			t.Fatalf("gather: %v", err)
		}
		names := make(map[string]bool, len(mfs))
		for _, mf := range mfs {
			names[mf.GetName()] = true
		}
		for _, want := range []string{"used_space", "meta_ops_total", "go_redis_pool_timeouts_total"} {
			if !names[want] {
				t.Errorf("registry misses %s (have %v)", want, names)
			}
		}
	})

	t.Run("DuplicateRegistration", func(t *testing.T) {
		registry := prometheus.NewPedanticRegistry()
		m.InitMetrics(registry)
		m.InitMetrics(dedupeMustRegister{registry}) // second pool collector: warning, no panic
		mfs, err := registry.Gather()
		if err != nil {
			t.Fatalf("gather: %v", err)
		}
		for _, mf := range mfs {
			if mf.GetName() == "go_redis_pool_hits_total" && len(mf.GetMetric()) != 1 {
				t.Errorf("go_redis_pool_hits_total has %d series, want 1 (the first collector)", len(mf.GetMetric()))
			}
		}
	})
}

// TestMetaProxyServerRedisPoolSamples: the proxy snapshot reports engine="base"
// for the base engine and every live chroot pool key; non-go-redis engines are
// skipped; no engine value repeats; a removed entry stops being reported.
func TestMetaProxyServerRedisPoolSamples(t *testing.T) {
	const poolAddr = "127.0.0.1:6379"
	skipWithoutTestRedis(t, poolAddr)

	newRedisEngine := func(name string) *redisMeta {
		conf := testConfig()
		conf.NoBGJob = true
		mm, err := newRedisMeta("redis", poolAddr+"/15", conf)
		if err != nil {
			t.Fatalf("create %s engine: %v", name, err)
		}
		t.Cleanup(func() {
			if err := mm.Shutdown(); err != nil {
				t.Logf("shutdown %s engine: %v", name, err)
			}
		})
		return mm.(*redisMeta)
	}

	base := newRedisEngine("base")
	chrootA := newRedisEngine("chroot-a")
	chrootB := newRedisEngine("chroot-b")
	memkv, err := newKVMeta("memkv", "jfs-redis-pool-samples", testConfig())
	if err != nil {
		t.Fatalf("create memkv engine: %v", err)
	}
	t.Cleanup(func() {
		if err := memkv.Shutdown(); err != nil {
			t.Logf("shutdown memkv engine: %v", err)
		}
	})

	// The factory is unused here: entries are filled directly, like a finished
	// pool creation (tests in this package own the pool internals).
	server := NewMetaProxyServer(base, 0, nil)
	addPoolEntry := func(key string, eng Engine) {
		server.pool.mu.Lock()
		defer server.pool.mu.Unlock()
		e := &poolEntry{key: key, ready: make(chan struct{}), refs: 1}
		e.engine = eng
		close(e.ready) // creation finished
		server.pool.entries[key] = e
	}
	addPoolEntry("/team-a", chrootA)
	addPoolEntry("/team-b", chrootB)
	addPoolEntry("/memkv", memkv)

	engineSet := func(samples []RedisPoolSample) map[string]bool {
		t.Helper()
		set := make(map[string]bool, len(samples))
		for _, s := range samples {
			if set[s.Engine] {
				t.Errorf("duplicate engine value %q", s.Engine)
			}
			set[s.Engine] = true
			if s.Stats == nil {
				t.Errorf("engine %q reports nil stats", s.Engine)
			}
		}
		return set
	}

	set := engineSet(server.RedisPoolSamples(context.Background()))
	// The memkv engine must be skipped, so exactly three engines report.
	if len(set) != 3 {
		t.Fatalf("got engines %v, want {base /team-a /team-b}", set)
	}
	for _, want := range []string{EngineBase, "/team-a", "/team-b"} {
		if !set[want] {
			t.Errorf("samples miss engine %q (have %v)", want, set)
		}
	}

	// The volume-root entry (key "") IS the base engine: no duplicate "base".
	addPoolEntry("", base)
	set = engineSet(server.RedisPoolSamples(context.Background()))
	if len(set) != 3 || !set[EngineBase] {
		t.Errorf("root entry produced duplicate engines %v, want still {base /team-a /team-b}", set)
	}

	// Two consecutive scrapes agree.
	again := engineSet(server.RedisPoolSamples(context.Background()))
	if len(again) != len(set) {
		t.Errorf("consecutive scrapes differ: %v vs %v", set, again)
	}
	for engine := range set {
		if !again[engine] {
			t.Errorf("consecutive scrape misses engine %q", engine)
		}
	}

	// A removed entry (release deleted it under mu) stops being reported.
	server.pool.mu.Lock()
	delete(server.pool.entries, "/team-b")
	server.pool.mu.Unlock()
	set = engineSet(server.RedisPoolSamples(context.Background()))
	if set["/team-b"] {
		t.Errorf("removed engine /team-b is still reported")
	}
	if len(set) != 2 {
		t.Errorf("got engines %v after removal, want {base /team-a}", set)
	}
}

// TestEnginePoolForEachEngine: fn runs for every live entry with its key, and
// for nothing on an empty pool.
func TestEnginePoolForEachEngine(t *testing.T) {
	p := newEnginePool(nil)

	var keys []string
	p.forEachEngine(func(key string, e Engine) {
		if e == nil {
			t.Errorf("entry %q carries a nil engine", key)
		}
		keys = append(keys, key)
	})
	if len(keys) != 0 {
		t.Errorf("empty pool produced keys %v", keys)
	}

	engines := make([]Meta, 0, 2)
	for _, name := range []string{"jfs-for-each-a", "jfs-for-each-b"} {
		m, err := newKVMeta("memkv", name, testConfig())
		if err != nil {
			t.Fatalf("create memkv engine: %v", err)
		}
		engines = append(engines, m)
		t.Cleanup(func() {
			if err := m.Shutdown(); err != nil {
				t.Logf("shutdown memkv engine: %v", err)
			}
		})
	}
	p.mu.Lock()
	for key, e := range map[string]Engine{"a": engines[0], "b": engines[1]} {
		entry := &poolEntry{key: key, ready: make(chan struct{}), refs: 1}
		entry.engine = e
		close(entry.ready)
		p.entries[key] = entry
	}
	p.mu.Unlock()

	keys = nil
	p.forEachEngine(func(key string, e Engine) {
		if e == nil {
			t.Errorf("entry %q carries a nil engine", key)
		}
		keys = append(keys, key)
	})
	if len(keys) != 2 {
		t.Fatalf("got %d keys (%v), want 2", len(keys), keys)
	}
	got := map[string]bool{}
	for _, key := range keys {
		got[key] = true
	}
	for _, want := range []string{"a", "b"} {
		if !got[want] {
			t.Errorf("forEachEngine missed key %q (got %v)", want, keys)
		}
	}
}
