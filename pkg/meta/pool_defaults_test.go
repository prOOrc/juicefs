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
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// The dedicated test database: base_test occupies /10, the outbox event
	// tests /14; the pool tests of fix-redis-pool-clinch own /15.
	poolTestRedisAddr = "127.0.0.1:6379"
	poolTestRedisDB   = 15
)

// newPoolDefaultsRedisMeta creates a redisMeta on the dedicated test db and
// registers its shutdown; it skips when the test redis is unavailable.
func newPoolDefaultsRedisMeta(t *testing.T, query string, conf *Config) *redisMeta {
	t.Helper()
	metaClient, err := newRedisMeta("redis", fmt.Sprintf("%s/%d%s", poolTestRedisAddr, poolTestRedisDB, query), conf)
	if err != nil {
		t.Skipf("create meta: %v (is Redis running?)", err)
	}
	m, ok := metaClient.(*redisMeta)
	if !ok {
		t.Fatalf("expected *redisMeta, got %T", metaClient)
	}
	t.Cleanup(func() {
		if err := m.Shutdown(); err != nil {
			t.Logf("shutdown meta: %v", err)
		}
	})
	return m
}

// cmdCounter is a go-redis hook counting redis commands by name. Every
// command the client sends passes through one of the two process hooks:
// immediately sent commands (WATCH, the transactional tx.Get inside the
// watch, pre-transaction reads of the shared client) go through ProcessHook,
// while batched ones (the MULTI..EXEC block of a TxPipelined, pipeline reads)
// go through ProcessPipelineHook where each Cmder is counted individually —
// so the counts below cover transactional and regular commands alike.
type cmdCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func newCmdCounter() *cmdCounter {
	return &cmdCounter{counts: make(map[string]int)}
}

func (c *cmdCounter) add(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[strings.ToUpper(name)]++
}

// snapshot returns a copy of the counters; deltas between two snapshots
// measure exactly the commands issued in between.
func (c *cmdCounter) snapshot() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

func (c *cmdCounter) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (c *cmdCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		c.add(cmd.Name())
		return next(ctx, cmd)
	}
}

func (c *cmdCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			c.add(cmd.Name())
		}
		return next(ctx, cmds)
	}
}

// TestPoolDefaults verifies the explicit pool defaults of fix-redis-pool-clinch
// (design D4): without URL parameters the client must run with
// PoolSize = max(10*GOMAXPROCS, 64), PoolTimeout = 5s and ReadTimeout = 10s;
// values given in the URL always win; and with only read-timeout set the
// pool timeout keeps go-redis' relative default (ReadTimeout + 1s), preserving
// the previous behavior for such URLs.
func TestPoolDefaults(t *testing.T) {
	skipWithoutTestRedis(t, poolTestRedisAddr)

	conf := testConfig()

	// 1. No pool parameters: the new defaults apply.
	m := newPoolDefaultsRedisMeta(t, "", conf)
	c, ok := m.rdb.(*redis.Client)
	if !ok {
		t.Fatalf("expected *redis.Client for a single-host meta, got %T", m.rdb)
	}
	opt := c.Options()
	expectedPoolSize := 10 * runtime.GOMAXPROCS(0)
	if expectedPoolSize < 64 {
		expectedPoolSize = 64
	}
	if opt.PoolSize != expectedPoolSize {
		t.Errorf("default PoolSize = %d, want %d (10*GOMAXPROCS floored at 64)", opt.PoolSize, expectedPoolSize)
	}
	if opt.PoolTimeout != 5*time.Second {
		t.Errorf("default PoolTimeout = %s, want 5s", opt.PoolTimeout)
	}
	if opt.ReadTimeout != 10*time.Second {
		t.Errorf("default ReadTimeout = %s, want 10s", opt.ReadTimeout)
	}

	// 2. Explicit pool_size/pool_timeout/read-timeout: they take priority.
	m2 := newPoolDefaultsRedisMeta(t, "?pool_size=3&pool_timeout=900ms&read-timeout=7s", conf)
	c2, ok := m2.rdb.(*redis.Client)
	if !ok {
		t.Fatalf("expected *redis.Client for a single-host meta, got %T", m2.rdb)
	}
	opt2 := c2.Options()
	if opt2.PoolSize != 3 {
		t.Errorf("explicit PoolSize = %d, want 3", opt2.PoolSize)
	}
	if opt2.PoolTimeout != 900*time.Millisecond {
		t.Errorf("explicit PoolTimeout = %s, want 900ms", opt2.PoolTimeout)
	}
	if opt2.ReadTimeout != 7*time.Second {
		t.Errorf("explicit ReadTimeout = %s, want 7s", opt2.ReadTimeout)
	}

	// 3. Only read-timeout given: PoolTimeout stays unset here, so go-redis'
	// init() applies its relative default ReadTimeout + 1s — the same relative
	// behavior such URLs had before the explicit defaults were introduced.
	m3 := newPoolDefaultsRedisMeta(t, "?read-timeout=7s", conf)
	c3, ok := m3.rdb.(*redis.Client)
	if !ok {
		t.Fatalf("expected *redis.Client for a single-host meta, got %T", m3.rdb)
	}
	opt3 := c3.Options()
	if opt3.ReadTimeout != 7*time.Second {
		t.Errorf("explicit ReadTimeout = %s, want 7s", opt3.ReadTimeout)
	}
	if opt3.PoolTimeout != 8*time.Second {
		t.Errorf("relative PoolTimeout = %s, want 8s (ReadTimeout + 1s)", opt3.PoolTimeout)
	}
}

// TestOutboxDisabledZeroCost verifies invariant 4 of fix-redis-pool-clinch:
// with the outbox disabled, a Write must not issue any of the emission reads
// (path reconstruction: GET of inode attributes and HSCAN of parent entries)
// on the shared client — only the transaction itself talks to redis. A
// control run with the outbox enabled shows the same reads present, proving
// the hook actually counts emission traffic. Enabling the outbox for the
// control only flips OutboxConfig.Enabled (publishing is an XADD into a redis
// stream, no Kafka involved in this path).
func TestOutboxDisabledZeroCost(t *testing.T) {
	skipWithoutTestRedis(t, poolTestRedisAddr)

	// client-cache=false keeps the counts deterministic: with client side
	// caching on, inode GETs can be served from the local LRU without reaching
	// redis and the cache installs its own hooks around every command.
	const noCSC = "?client-cache=false"

	// --- outbox disabled: zero emission reads on a write ---
	conf := testConfig()
	conf.NoBGJob = true
	if conf.Outbox.Enabled {
		t.Fatalf("test config must keep the outbox disabled")
	}
	m := newPoolDefaultsRedisMeta(t, noCSC, conf)
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %v", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %v", err)
	}
	t.Cleanup(func() {
		if err := m.rdb.FlushDB(context.Background()).Err(); err != nil {
			t.Logf("flush db: %v", err)
		}
	})

	disabledCounts := countWriteCommands(t, m, "zerocost", "sub", "f")
	t.Logf("commands of a write with the outbox disabled: %v", disabledCounts)
	if hscans := disabledCounts["HSCAN"]; hscans != 0 {
		t.Errorf("write issued %d HSCAN command(s) with the outbox disabled, want 0: parent levels must not be enumerated", hscans)
	}
	if gets := disabledCounts["GET"]; gets > 1 {
		t.Errorf("write issued %d GET command(s) with the outbox disabled, want <= 1 (only the transactional tx.Get of the inode)", gets)
	}

	// --- control: outbox enabled shows the emission reads ---
	econf := testConfig()
	econf.NoBGJob = true
	econf.Outbox.Enabled = true
	econf.Outbox.StreamName = "test:outbox:zerocost"
	econf.Outbox.ConsumerGroup = "zerocost"
	em := newPoolDefaultsRedisMeta(t, noCSC, econf)
	if err := em.Reset(); err != nil {
		t.Fatalf("reset control meta: %v", err)
	}
	if err := em.Init(testFormat(), true); err != nil {
		t.Fatalf("init control meta: %v", err)
	}

	enabledCounts := countWriteCommands(t, em, "zerocost-on", "sub", "f")
	t.Logf("commands of a write with the outbox enabled: %v", enabledCounts)
	if hscans := enabledCounts["HSCAN"]; hscans < 1 {
		t.Errorf("control write with the outbox enabled issued %d HSCAN command(s), want >= 1: the counter must see the path reconstruction reads", hscans)
	}
	if gets := enabledCounts["GET"]; gets < 2 {
		t.Errorf("control write with the outbox enabled issued %d GET command(s), want >= 2: the counter must see the path reconstruction reads", gets)
	}
}

// countWriteCommands creates the given directory chain, writes one chunk into
// a fresh file and returns the command counters measured for the Write call
// alone (setup happens before the hook is installed). The file lives two
// levels below the root, so a hypothetical path reconstruction would have to
// read the inode attribute and every parent entry level.
func countWriteCommands(t *testing.T, m *redisMeta, top, sub, file string) map[string]int {
	t.Helper()
	ctx := Background()
	var topIno, dirIno, inode Ino
	if st := m.Mkdir(ctx, RootInode, top, 0777, 022, 0, &topIno, nil); st != 0 {
		t.Fatalf("mkdir %s: %s", top, st)
	}
	if st := m.Mkdir(ctx, topIno, sub, 0777, 022, 0, &dirIno, nil); st != 0 {
		t.Fatalf("mkdir %s/%s: %s", top, sub, st)
	}
	if st := m.Mknod(ctx, dirIno, file, TypeFile, 0644, 022, 0, "", &inode, nil); st != 0 {
		t.Fatalf("mknod %s: %s", file, st)
	}
	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("new slice: %s", st)
	}

	counter := newCmdCounter()
	m.rdb.AddHook(counter)
	before := counter.snapshot()

	if st := m.Write(ctx, inode, 0, 0, Slice{Id: sliceId, Size: 64, Len: 64}, time.Now()); st != 0 {
		t.Fatalf("write: %s", st)
	}
	after := counter.snapshot()

	delta := make(map[string]int, len(after))
	for k, v := range after {
		delta[k] = v - before[k]
	}
	return delta
}
