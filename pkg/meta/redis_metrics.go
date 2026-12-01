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

// Redis connection pool metrics (add-redis-pool-metrics): export the fields of
// go-redis PoolStats as the go_redis_pool_* family, one series per live engine
// (label engine). Metric names carry no juicefs_ prefix here — the registerer
// wrapper in cmd.wrapRegister adds it, and the guard TestMetricsNotDoublePrefixed
// keeps it that way.

package meta

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

// EngineBase is the value of the engine label for the base metadata engine of
// the process: the only engine of a mount/gateway, or the non-chrooted engine
// of a meta-proxy. Pooled chroot engines report their pool key instead.
const EngineBase = "base"

// redisPoolStatsProvider is implemented by metadata engines backed by a
// go-redis client (only *redisMeta today). Engines are checked via type
// assertion so the Meta interface stays unchanged for other backends, which
// are silently skipped by the collector.
type redisPoolStatsProvider interface {
	RedisPoolStats() *redis.PoolStats
}

// RedisPoolSample is one engine's client-side connection pool snapshot. A nil
// Stats marks an engine without a go-redis pool and is skipped.
type RedisPoolSample struct {
	Engine string
	Stats  *redis.PoolStats
}

// redisPoolCollectTimeout bounds one Collect: a sources callback may reach
// go-redis internals (cluster state reload) that block on the network.
const redisPoolCollectTimeout = 5 * time.Second

// redisPoolCollector reads pool statistics through sources on every scrape and
// owns no background goroutines (design D2).
type redisPoolCollector struct {
	sources func(ctx context.Context) []RedisPoolSample

	hits            *prometheus.Desc
	misses          *prometheus.Desc
	timeouts        *prometheus.Desc
	waitCount       *prometheus.Desc
	waitDuration    *prometheus.Desc
	staleConns      *prometheus.Desc
	totalConns      *prometheus.Desc
	idleConns       *prometheus.Desc
	pendingRequests *prometheus.Desc
}

// NewRedisPoolCollector returns a prometheus.Collector that snapshots the
// go-redis pool statistics of every engine produced by sources at scrape time.
// The descriptors are static (single engine label), so Describe and Collect
// cannot disagree and re-registering another collector of this kind fails with
// AlreadyRegisteredError instead of corrupting the registry.
func NewRedisPoolCollector(sources func(ctx context.Context) []RedisPoolSample) prometheus.Collector {
	label := []string{"engine"}
	return &redisPoolCollector{
		sources: sources,
		hits: prometheus.NewDesc("go_redis_pool_hits_total",
			"Total number of times a free connection was found in the pool", label, nil),
		misses: prometheus.NewDesc("go_redis_pool_misses_total",
			"Total number of times a free connection was NOT found in the pool", label, nil),
		timeouts: prometheus.NewDesc("go_redis_pool_timeouts_total",
			"Total number of times a wait for a connection timed out", label, nil),
		waitCount: prometheus.NewDesc("go_redis_pool_wait_count_total",
			"Total number of times a connection was waited for", label, nil),
		waitDuration: prometheus.NewDesc("go_redis_pool_wait_duration_seconds_total",
			"Total time spent waiting for a connection, in seconds", label, nil),
		staleConns: prometheus.NewDesc("go_redis_pool_stale_conns_total",
			"Total number of connections removed from the pool (JuiceFS go-redis fork)", label, nil),
		totalConns: prometheus.NewDesc("go_redis_pool_total_conns",
			"Number of total connections in the pool", label, nil),
		idleConns: prometheus.NewDesc("go_redis_pool_idle_conns",
			"Number of idle connections in the pool", label, nil),
		pendingRequests: prometheus.NewDesc("go_redis_pool_pending_requests",
			"Number of pending requests waiting for a connection", label, nil),
	}
}

// descs returns every descriptor in a stable order.
func (c *redisPoolCollector) descs() []*prometheus.Desc {
	return []*prometheus.Desc{
		c.hits, c.misses, c.timeouts, c.waitCount, c.waitDuration,
		c.staleConns, c.totalConns, c.idleConns, c.pendingRequests,
	}
}

func (c *redisPoolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.descs() {
		ch <- d
	}
}

func (c *redisPoolCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), redisPoolCollectTimeout)
	defer cancel()
	for _, s := range c.sources(ctx) {
		if s.Stats == nil {
			continue
		}
		ch <- prometheus.MustNewConstMetric(c.hits, prometheus.CounterValue, float64(s.Stats.Hits), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.misses, prometheus.CounterValue, float64(s.Stats.Misses), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.timeouts, prometheus.CounterValue, float64(s.Stats.Timeouts), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.waitCount, prometheus.CounterValue, float64(s.Stats.WaitCount), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.waitDuration, prometheus.CounterValue, float64(s.Stats.WaitDurationNs)/1e9, s.Engine)
		ch <- prometheus.MustNewConstMetric(c.staleConns, prometheus.CounterValue, float64(s.Stats.StaleConns), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.totalConns, prometheus.GaugeValue, float64(s.Stats.TotalConns), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.idleConns, prometheus.GaugeValue, float64(s.Stats.IdleConns), s.Engine)
		ch <- prometheus.MustNewConstMetric(c.pendingRequests, prometheus.GaugeValue, float64(s.Stats.PendingRequests), s.Engine)
	}
}
