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
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
)

// Label values of the events bridge metrics (add-meta-events-bridge, D-21):
// low cardinality, no user or session identifiers (FR-AUTH-006).
const (
	// results of WatchEvents subscription attempts
	subResultStarted             = "started"
	subResultPermissionDenied    = "permission_denied"
	subResultLimit               = "limit"
	subResultCursorExpired       = "cursor_expired"
	subResultCursorInvalid       = "cursor_invalid"
	subResultProtocolUnsupported = "protocol_unsupported"

	// reasons a subscription stream was closed
	subCloseReasonClientClosed = "client_closed"
	subCloseReasonRevoked      = "revoked"
	subCloseReasonSlowConsumer = "slow_consumer"
	subCloseReasonSuperseded   = "superseded"
	subCloseReasonUnavailable  = "unavailable"

	// reasons a stream record was filtered out for a subscription
	filterReasonOtherVolume    = "other_volume"
	filterReasonOutsideSubtree = "outside_subtree"
	filterReasonAuthz          = "authz"
	filterReasonAuthzError     = "authz_error"
	filterReasonEmptyPath      = "empty_path"
	filterReasonUnknownType    = "unknown_type"
	filterReasonMalformed      = "malformed"
)

// eventsMetrics holds the juicefs_events_* families of the WatchEvents
// bridge. The names carry the juicefs_events_ prefix on purpose: the existing
// meta-layer metric names have no prefix and the prefix rules out collisions
// (D-21).
type eventsMetrics struct {
	subscriptions       prometheus.Gauge
	subscriptionsTotal  *prometheus.CounterVec
	subscriptionsClosed *prometheus.CounterVec
	streamEntries       prometheus.Counter
	delivered           prometheus.Counter
	filtered            *prometheus.CounterVec
	readerErrors        prometheus.Counter
	readerIdleWindows   prometheus.Counter
	permRecheckErrors   prometheus.Counter
}

func newEventsMetrics(reg prometheus.Registerer) *eventsMetrics {
	m := &eventsMetrics{
		subscriptions: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "juicefs_events_subscriptions",
			Help: "Current number of active WatchEvents subscriptions.",
		}),
		subscriptionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "juicefs_events_subscriptions_total",
			Help: "WatchEvents subscription attempts by result.",
		}, []string{"result"}),
		subscriptionsClosed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "juicefs_events_subscriptions_closed_total",
			Help: "WatchEvents subscriptions closed by reason.",
		}, []string{"reason"}),
		streamEntries: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "juicefs_events_stream_entries_total",
			Help: "Outbox stream entries read by the events bridge reader.",
		}),
		delivered: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "juicefs_events_delivered_total",
			Help: "Watch events delivered to subscriptions.",
		}),
		filtered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "juicefs_events_filtered_total",
			Help: "Stream records filtered out for a subscription by reason.",
		}, []string{"reason"}),
		readerErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "juicefs_events_reader_errors_total",
			Help: "Redis errors of the events bridge reader loop.",
		}),
		// Liveness signal (fix-events-bridge-reader-live-tail, D3): a quiet
		// block window of XREAD is not logged (I8) but counted, so a healthy
		// reader ticks the counter at least once per block window (≤5s with
		// the default block) on an idle stream while a stalled reader shows
		// up as a frozen counter.
		readerIdleWindows: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "juicefs_events_reader_idle_windows_total",
			Help: "Quiet block windows of the events bridge reader loop (liveness: a healthy reader ticks at least once per block window on an idle stream, a stalled one shows as a frozen counter).",
		}),
		// Design B: a failed permission-generation recheck keeps the stream
		// alive and repeats on the next tick — the failure is counted here.
		permRecheckErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "juicefs_events_perm_recheck_errors_total",
			Help: "KeyManager errors while re-checking a subscription's permission generation.",
		}),
	}
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	m.register(reg)
	return m
}

// register adds every collector to reg. A repeated registration of the same
// collectors (a second bridge in one process, e.g. in tests) is tolerated:
// the registry keeps the first instance and the new bridge still works with
// its own collectors via the struct fields.
func (m *eventsMetrics) register(reg prometheus.Registerer) {
	if reg == nil {
		return
	}
	for _, c := range []prometheus.Collector{
		m.subscriptions,
		m.subscriptionsTotal,
		m.subscriptionsClosed,
		m.streamEntries,
		m.delivered,
		m.filtered,
		m.readerErrors,
		m.readerIdleWindows,
		m.permRecheckErrors,
	} {
		if err := reg.Register(c); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				loggerEvents.Errorf("events bridge: register metric: %v", err)
			}
		}
	}
}
