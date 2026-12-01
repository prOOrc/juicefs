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

// Метрики подписчика на события и завершение работы
// (add-cfapi-events-consumer, design.md D19/D13, задача 9.1). Имена
// семейств — точно по спеке «Метрики и гигиена журналов»; метки — только
// состояние, тип кадра, причина, тип события и вердикт (без путей, курсоров
// и секретов; корреляция по типу и inode). Регистрация — InitEventsMetrics
// по прецеденту InitMetrics (pkg/meta/base.go:639, pkg/fs/fs.go:238):
// nil-реестр — no-op. Коллекторы создаются на пакете один раз, поэтому
// обновления (.Inc/.Set/.Observe) в точках учёта безопасны и до регистрации
// (значения копятся, реестр отдаёт их при первом InitEventsMetrics) — точки
// обновления не зависят от того, вызывал ли движок регистрацию.
//
// Связь со счётчиками канала (evCounter в events_apply.go): метрика — вид
// над существующим учётом, обновляется В ТЕХ ЖЕ ТОЧКАХ, где инкрементируется
// счётчик (одна строка рядом), а не периодическим сборщиком — это проще и
// надёжнее: значения точны на любой срез скрейпа, нет второго источника
// правды. Скалярные gauges буфера и очереди отложенных (у структур уже есть
// потокобезопасные Len/Bytes/len) синхронизируются периодически — из тика
// опроса отложенных применителя (syncEventGauges, раз в DeferredPoll).
package cfprovider

import (
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Метрики подписчика (design.md D19). Имена и метки — по спеке.
var (
	// cfapi_events_state{state} — текущее состояние канала (1 у активного,
	// 0 у прочих); обновляется в setState.
	eventsStateGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "cfapi_events_state",
		Help: "Current state of the WatchEvents channel (1 for the active state).",
	}, []string{"state"})

	// cfapi_events_frames_total{frame} — кадры стрима по типам; обновляется
	// в pumpStream (читатель стрима).
	eventsFramesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfapi_events_frames_total",
		Help: "WatchEvents stream frames received by frame type.",
	}, []string{"frame"})

	// cfapi_events_reconnects_total{reason} — реконнекты по причине
	// (watchdog, вердикт окончания стрима); обновляется там же, где
	// инкрементируется счётчик реконнектов (events_stream.go).
	eventsReconnectsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfapi_events_reconnects_total",
		Help: "WatchEvents stream reconnects by reason.",
	}, []string{"reason"})

	// cfapi_events_applied_total{type,verdict} — события по типу и исходу
	// применения; обновляется в applyWatchEvent рядом с учётом вердиктов.
	eventsAppliedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfapi_events_applied_total",
		Help: "Watch events processed by event type and apply verdict.",
	}, []string{"type", "verdict"})

	// cfapi_events_deferred — текущая длина очереди отложенных (gauge).
	eventsDeferredGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "cfapi_events_deferred",
		Help: "Current number of deferred watch events.",
	})

	// cfapi_events_buffered_events — текущая длина буфера событий (gauge).
	eventsBufferedEvents = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "cfapi_events_buffered_events",
		Help: "Current number of events buffered between the reader and the applier.",
	})

	// cfapi_events_buffer_bytes — полезная нагрузка буфера в байтах (gauge).
	eventsBufferBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "cfapi_events_buffer_bytes",
		Help: "Current payload size of the event buffer in bytes.",
	})

	// cfapi_events_cursor_saves_total — записи events.cursor на диск
	// (включая принудительную при завершении); обновляется в saveLocked
	// (events_cursor.go) — единственной точке фактической записи.
	eventsCursorSaves = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cfapi_events_cursor_saves_total",
		Help: "Number of times the events.cursor file was written to disk.",
	})

	// cfapi_events_walks_total{reason} — начатые полные обходы по причине
	// планировщика; обновляется в executeWalk (events_walk.go).
	eventsWalksTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "cfapi_events_walks_total",
		Help: "Full hub walks started by scheduler reason.",
	}, []string{"reason"})

	// cfapi_events_walk_skipped_touched_total — мутации обхода, пропущенные
	// по журналу касаний (design.md D15); рядом с cntWalkSkippedTouched.
	eventsWalkSkipped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cfapi_events_walk_skipped_touched_total",
		Help: "Walk mutations skipped because the path was touched by the applier.",
	})

	// cfapi_events_stale_listing_skipped_total — постановки выгрузки,
	// отменённые предохранителем устаревшего листинга (design.md D15);
	// рядом с cntStaleListing (freshness.go).
	eventsStaleListing = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "cfapi_events_stale_listing_skipped_total",
		Help: "Uploads skipped because the hub listing was stale for an in-sync placeholder.",
	})

	// cfapi_events_apply_seconds — длительность применения события.
	eventsApplySeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "cfapi_events_apply_seconds",
		Help:    "Time spent applying a single watch event.",
		Buckets: prometheus.DefBuckets,
	})

	// cfapi_events_delivery_latency_seconds{source="mtime"} — латентность
	// доставки FILE_WRITTEN: приближение now−mtime_ns (времени коммита
	// сервера в кадре нет — design.md D19); обновляется в applyFileWritten.
	eventsDeliveryLatency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "cfapi_events_delivery_latency_seconds",
		Help:    "Approximate delivery latency of FILE_WRITTEN events (now - mtime).",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 3, 5, 10, 30, 60},
	}, []string{"source"})
)

// InitEventsMetrics — зарегистрировать метрики подписчика в реестре движка
// (design.md D19, прецедент InitMetrics). reg == nil — no-op без паники;
// повторная регистрация того же реестра толерантна (остаётся первый
// экземпляр — прецедент events_bridge_metrics.go pkg/meta).
func InitEventsMetrics(reg prometheus.Registerer) {
	if reg == nil {
		return
	}
	for _, c := range []prometheus.Collector{
		eventsStateGauge,
		eventsFramesTotal,
		eventsReconnectsTotal,
		eventsAppliedTotal,
		eventsDeferredGauge,
		eventsBufferedEvents,
		eventsBufferBytes,
		eventsCursorSaves,
		eventsWalksTotal,
		eventsWalkSkipped,
		eventsStaleListing,
		eventsApplySeconds,
		eventsDeliveryLatency,
	} {
		if err := reg.Register(c); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				logger.Warnf("[events] metrics register: %v", err)
			}
		}
	}
}

// markStateMetrics — gauge cfapi_events_state: 1 у текущего состояния, 0 у
// прочих (вид над машиной состояний design.md D7). Вызывается из setState.
func (e *Events) markStateMetrics(st EventsState) {
	for _, s := range []EventsState{EventsStopped, EventsSyncing, EventsLive, EventsDegraded} {
		v := 0.0
		if s == st {
			v = 1
		}
		eventsStateGauge.WithLabelValues(string(s)).Set(v)
	}
}

// syncEventGauges — скалярные gauges буфера и очереди отложенных (вид над
// готовыми потокобезопасными Len/Bytes/len); вызывается из тика опроса
// отложенных применителя (events_apply.go, раз в DeferredPoll).
func (e *Events) syncEventGauges() {
	eventsDeferredGauge.Set(float64(e.defq.len()))
	eventsBufferedEvents.Set(float64(e.buf.Len()))
	eventsBufferBytes.Set(float64(e.buf.Bytes()))
}

// verdictToken — значение метки verdict метрики cfapi_events_applied_total.
func verdictToken(v applyVerdict) string {
	switch v {
	case verdictApplied:
		return "applied"
	case verdictNoop:
		return "noop"
	case verdictSkipped:
		return "skipped"
	case verdictDeferred:
		return "deferred"
	}
	return "ignored"
}

// reconnectReasonToken — значение метки reason метрики
// cfapi_events_reconnects_total по вердикту окончания стрима (словарь D-18);
// endNormal (EOF/Unavailable/Internal «no session» и прочие) — unavailable.
func reconnectReasonToken(v streamEndVerdict) string {
	switch v {
	case endSlowConsumer:
		return "slow-consumer"
	case endLimit:
		return "limit"
	case endCursorInvalid:
		return "cursor-invalid"
	case endCursorExpired:
		return "cursor-expired"
	case endUnimplemented:
		return "unimplemented"
	case endProtocol:
		return "protocol"
	case endPermission:
		return "permission"
	}
	return "unavailable"
}

// Shutdown — завершение подписки (спека «Завершение работы», design.md D13,
// задача 9.1): вызывается ПОСЛЕ отмены ctx serve и ДО provider.Stop().
// Останавливает таймер планировщика, ждёт завершения читателя (Run) и
// текущей мутации применителя не дольше timeout (неположительный —
// ShutdownTimeout конфига, 5с), БЕЗУСЛОВНО сбрасывает применённую позицию
// курсора на диск (design.md D8 «при завершении»: потерянные между сбросами
// события гарантированно повторятся) и пишет строку
// `[events] state=stopped reason=shutdown`. Идемпотентен: повторный вызов —
// no-op. ctx serve Shutdown не отменяет (он принадлежит serve — design.md
// D13); если читатель не уложился в таймаут, курсор всё равно сбрасывается.
func (e *Events) Shutdown(timeout time.Duration) {
	if e == nil || e.meta == nil {
		return
	}
	e.shutdownOnce.Do(func() {
		if timeout <= 0 {
			timeout = e.cfg.ShutdownTimeout
			if timeout <= 0 {
				timeout = DefaultEventsConfig().ShutdownTimeout
			}
		}
		e.wsStop() // таймер отложенного обхода (задача 8.1)
		if e.State() != EventsStopped {
			// Читатель завершается по отмене ctx serve; ждём его и текущую
			// мутацию применителя (Run в своём defer ждёт применителя — к
			// моменту его возврата applyStop закрыт).
			waitChannel(e.runDone, timeout)
			waitChannel(e.applyStop, timeout)
		}
		if err := e.cursor.SaveForced(); err != nil {
			logger.Warnf("events cursor: %v", err)
		}
		e.setState(EventsStopped, "shutdown")
	})
}

// waitChannel — дождаться закрытия канала не дольше d (nil — no-op).
func waitChannel(ch <-chan struct{}, d time.Duration) {
	if ch == nil {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	}
}
