//go:build windows
// +build windows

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

// Тесты метрик и завершения подписки (add-cfapi-events-consumer, задача
// 9.1, design.md D19, спеки «Метрики и гигиена журналов», «Завершение
// работы»): толерантная регистрация (nil-реестр — no-op, все имена в
// реестре), сброс применённого курсора при Shutdown (events.cursor содержит
// курсор применённого батча, временного файла нет, строка
// state=stopped reason=shutdown ровно одна — повторный Shutdown no-op).
package cfprovider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// eventsMetricNames — имена семейств design.md D19 (спека «Метрики и
// гигиена журналов»).
var eventsMetricNames = []string{
	"cfapi_events_state",
	"cfapi_events_frames_total",
	"cfapi_events_reconnects_total",
	"cfapi_events_applied_total",
	"cfapi_events_deferred",
	"cfapi_events_buffered_events",
	"cfapi_events_buffer_bytes",
	"cfapi_events_cursor_saves_total",
	"cfapi_events_walks_total",
	"cfapi_events_walk_skipped_touched_total",
	"cfapi_events_stale_listing_skipped_total",
	"cfapi_events_apply_seconds",
	"cfapi_events_delivery_latency_seconds",
}

// TestEventsMetricsTolerantRegistration — спека «Толерантная регистрация»:
// InitEventsMetrics(nil) — no-op без паники; с реестром — все имена
// зарегистрированы; повторная регистрация того же реестра толерантна;
// gauge состояния — вид над машиной состояний.
func TestEventsMetricsTolerantRegistration(t *testing.T) {
	InitEventsMetrics(nil) // no-op без паники

	reg := prometheus.NewRegistry()
	InitEventsMetrics(reg)
	InitEventsMetrics(reg) // повторная регистрация — толерантна

	// Vec-коллекторы без детей Gather не отдаёт: материализуем по ребёнку
	// (как при работающем канале), затем проверяем все имена.
	eventsStateGauge.WithLabelValues("live")
	eventsFramesTotal.WithLabelValues("started")
	eventsReconnectsTotal.WithLabelValues("watchdog")
	eventsAppliedTotal.WithLabelValues("FILE_CREATED", "applied")
	eventsWalksTotal.WithLabelValues("startup")
	eventsDeliveryLatency.WithLabelValues("mtime")

	gathered, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	have := map[string]bool{}
	for _, mf := range gathered {
		have[mf.GetName()] = true
	}
	for _, name := range eventsMetricNames {
		if !have[name] {
			t.Errorf("метрика %s не зарегистрирована", name)
		}
	}

	// Gauge cfapi_events_state — вид над машиной состояний: live = 1,
	// прочие = 0 (setState вызывает markStateMetrics).
	e := &Events{}
	e.setState(EventsLive, reasonCursorAccepted)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather (state): %v", err)
	}
	var seen int
	for _, mf := range mfs {
		if mf.GetName() != "cfapi_events_state" {
			continue
		}
		for _, m := range mf.GetMetric() {
			st := ""
			v := 0.0
			for _, l := range m.GetLabel() {
				if l.GetName() == "state" {
					st = l.GetValue()
				}
			}
			v = m.GetGauge().GetValue()
			want := 0.0
			if st == "live" {
				want = 1
			}
			if v != want {
				t.Errorf("cfapi_events_state{state=%s} = %v, ожидается %v", st, v, want)
			}
			if st == "live" {
				seen++
			}
		}
	}
	if seen != 1 {
		t.Errorf("меток state=live %d, ожидается 1", seen)
	}
}

// TestEventsShutdownFlushesCursor — спека «Курсор сохранён при завершении»:
// применён батч, ctx serve отменён, Shutdown → events.cursor содержит курсор
// этого батча, временного файла нет, строка
// `[events] state=stopped reason=shutdown` записана ровно один раз
// (повторный Shutdown — no-op), Run возвращает nil.
func TestEventsShutdownFlushesCursor(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			// Батч применён (неизвестный тип — позиция двигается без мутаций).
			batchFrame([]*pb.WatchEvent{
				{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-1"},
			}, "batch-9"),
		}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())
	hook := &logCapture{}
	logger.AddHook(hook)

	ctx, cancel := context.WithCancel(context.Background())
	done := runEvents(e, ctx)
	waitForWithin(t, 3*time.Second, func() bool { return string(e.cursor.Applied()) == "batch-9" },
		"позиция батча не стала применённой до завершения")

	cancel()
	e.Shutdown(5 * time.Second)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}

	// events.cursor содержит курсор применённого батча.
	b, err := os.ReadFile(e.cursor.path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%q)", err, b)
	}
	if want := base64.StdEncoding.EncodeToString([]byte("batch-9")); rec.Cursor != want {
		t.Fatalf("cursor = %q, ожидается курсор применённого батча %q", rec.Cursor, want)
	}
	// Временного файла нет (атомарная запись — Rename поверх).
	tmps, err := filepath.Glob(filepath.Join(filepath.Dir(e.cursor.path), "*.tmp"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(tmps) != 0 {
		t.Fatalf("в state-dir остался временный файл: %v", tmps)
	}
	// Строка stopped ровно один раз; повторный Shutdown — no-op.
	if n := hook.count("state=stopped reason=shutdown"); n != 1 {
		t.Fatalf("строк state=stopped reason=shutdown: %d, ожидается 1", n)
	}
	e.Shutdown(5 * time.Second)
	if n := hook.count("state=stopped reason=shutdown"); n != 1 {
		t.Errorf("повторный Shutdown не no-op: строк stopped %d, ожидается 1", n)
	}
}
