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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// skipWithoutTestRedis skips the test when the local test redis is not
// reachable, like the other redis meta tests do.
func skipWithoutTestRedis(t *testing.T, addr string) {
	t.Helper()
	c := redis.NewClient(&redis.Options{
		Addr:         addr,
		DialTimeout:  2 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		t.Skipf("test redis %s is not available: %v", addr, err)
	}
}

// TestRedisPoolClinch is the incident repro of fix-redis-pool-clinch run as a
// regression guard (design D6): a narrow pool (2 connections, 300ms borrow
// timeout) under concurrent mutations of a deep, wide tree. On the pre-fix
// tree — where event emission reconstructed paths via the shared client from
// INSIDE the watch transaction closures (reconstructPath -> doGetAttr/doReaddir,
// redis_event.go before the Wave 1 refactor) — this stand fails within
// seconds with "redis: connection pool timeout": the watch connection of a
// transaction is held while a second connection is borrowed for event reads,
// and with 8 writers the pool of 2 clinches, every mutation times out and
// turns into EIO. After the fix (paths precomputed outside the txn, wide
// default pool available for explicit URLs) the same stand must pass: every
// mutation succeeds, no pool timeout surfaces and PoolStats reports zero
// timeouts. Outbox emission is explicitly enabled here because the emission
// reads are exactly what made the pre-fix tree clinch; with a disabled outbox
// the old code issued no secondary reads and the stand would not reproduce
// the incident.
func TestRedisPoolClinch(t *testing.T) {
	const (
		poolAddr        = "127.0.0.1:6379"
		clinchDB        = 15
		treeDepth       = 12
		entriesPerLevel = 20
		workers         = 8
		cyclesPerWorker = 5
		clinchBudget    = 60 * time.Second
	)
	skipWithoutTestRedis(t, poolAddr)

	conf := testConfig()
	conf.NoBGJob = true // keep background cleanup goroutines out of the pool measurements
	conf.Outbox.Enabled = true
	conf.Outbox.StreamName = "test:outbox:poolclinch"
	conf.Outbox.ConsumerGroup = "poolclinch"
	metaClient, err := newRedisMeta("redis", fmt.Sprintf("%s/%d?pool_size=2&pool_timeout=300ms", poolAddr, clinchDB), conf)
	if err != nil {
		t.Skipf("create meta: %v (is Redis running?)", err)
	}
	m, ok := metaClient.(*redisMeta)
	if !ok {
		t.Fatalf("expected *redisMeta, got %T", metaClient)
	}
	t.Cleanup(func() {
		// The stream key has no prefix; flushing the dedicated db clears it too.
		if err := m.rdb.FlushDB(context.Background()).Err(); err != nil {
			t.Logf("flush db: %v", err)
		}
		if err := m.Shutdown(); err != nil {
			t.Logf("shutdown meta: %v", err)
		}
	})
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %v", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %v", err)
	}

	start := time.Now()
	ctx := Background()

	// Deep chain of directories; every level holds >=20 sibling entries (the
	// 20 dummy files plus the next directory), so reconstructing a path at the
	// bottom costs real reads on every level.
	workDir := make([]Ino, workers)
	var cur Ino
	if st := m.Mkdir(ctx, RootInode, "clinch", 0777, 022, 0, &cur, nil); st != 0 {
		t.Fatalf("mkdir clinch root: %s", st)
	}
	for lvl := 0; lvl < treeDepth; lvl++ {
		var next Ino
		if st := m.Mkdir(ctx, cur, fmt.Sprintf("lvl%02d", lvl), 0777, 022, 0, &next, nil); st != 0 {
			t.Fatalf("mkdir lvl%d: %s", lvl, st)
		}
		for i := 0; i < entriesPerLevel; i++ {
			var f Ino
			if st := m.Mknod(ctx, cur, fmt.Sprintf("f%02d", i), TypeFile, 0644, 022, 0, "", &f, nil); st != 0 {
				t.Fatalf("mknod lvl%d/f%02d: %s", lvl, i, st)
			}
		}
		cur = next
	}
	for w := 0; w < workers; w++ {
		if st := m.Mkdir(ctx, cur, fmt.Sprintf("w%02d", w), 0777, 022, 0, &workDir[w], nil); st != 0 {
			t.Fatalf("mkdir w%02d: %s", w, st)
		}
	}

	// Concurrent mutation loops on disjoint paths.
	errCh := make(chan string, workers*cyclesPerWorker*8)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int, dir Ino) {
			defer wg.Done()
			for c := 0; c < cyclesPerWorker; c++ {
				name := fmt.Sprintf("wf%d_%d", w, c)
				var inode Ino
				if st := m.Mknod(ctx, dir, name, TypeFile, 0644, 022, 0, "", &inode, nil); st != 0 {
					errCh <- fmt.Sprintf("worker %d cycle %d mknod %s: %s", w, c, name, st)
					continue
				}
				var sliceId uint64
				if st := m.NewSlice(ctx, &sliceId); st != 0 {
					errCh <- fmt.Sprintf("worker %d cycle %d newslice: %s", w, c, st)
					continue
				}
				if st := m.Write(ctx, inode, 0, 0, Slice{Id: sliceId, Size: 100, Len: 100}, time.Now()); st != 0 {
					errCh <- fmt.Sprintf("worker %d cycle %d write %s: %s", w, c, name, st)
					continue
				}
				if st := m.Rename(ctx, dir, name, dir, name+"_r", 0, &inode, nil); st != 0 {
					errCh <- fmt.Sprintf("worker %d cycle %d rename %s: %s", w, c, name, st)
					continue
				}
				if st := m.Unlink(ctx, dir, name+"_r"); st != 0 {
					errCh <- fmt.Sprintf("worker %d cycle %d unlink %s_r: %s", w, c, name, st)
					continue
				}
			}
		}(w, workDir[w])
	}
	wg.Wait()
	close(errCh)

	var failures []string
	for e := range errCh {
		failures = append(failures, e)
	}
	for _, e := range failures {
		t.Errorf("mutation failed: %s", e)
		if strings.Contains(e, "connection pool timeout") {
			t.Errorf("pool timeout surfaced under load (pool clinch regression): %s", e)
		}
	}

	// Control write after the storm: the pool must still serve fresh mutations.
	var ctrlIno Ino
	if st := m.Mknod(ctx, workDir[0], "control", TypeFile, 0644, 022, 0, "", &ctrlIno, nil); st != 0 {
		t.Fatalf("control mknod: %s", st)
	}
	var ctrlSlice uint64
	if st := m.NewSlice(ctx, &ctrlSlice); st != 0 {
		t.Fatalf("control newslice: %s", st)
	}
	if st := m.Write(ctx, ctrlIno, 0, 0, Slice{Id: ctrlSlice, Size: 64, Len: 64}, time.Now()); st != 0 {
		t.Fatalf("control write: %s", st)
	}

	if ps := m.rdb.PoolStats(); ps != nil && ps.Timeouts != 0 {
		t.Errorf("pool stats report %d timeouts, want 0 (pool clinch regression)", ps.Timeouts)
	}

	if elapsed := time.Since(start); elapsed > clinchBudget {
		t.Errorf("test took %s, budget is %s", elapsed, clinchBudget)
	} else {
		t.Logf("pool clinch stand finished in %s (budget %s)", elapsed, clinchBudget)
	}
}
