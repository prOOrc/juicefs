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

// Тесты каркаса подписчика событий (add-cfapi-events-consumer, задача 2.1):
// файл курсора (атомарность, троттлинг, применённая позиция, битый файл —
// спека «Курсор на диске»), кольцо дедупликации (спека «Дедупликация,
// порядок и неизвестные типы»), буфер и бюджет памяти (спека «Буфер и
// память»), значения DefaultEventsConfig. cldapi.dll и tagged-часть пакета
// не затрагиваются — чистые структуры и файлы каталога состояния.
package cfprovider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// newTestEventsCursor — курсор во временном каталоге состояния с
// конфигурацией по умолчанию.
func newTestEventsCursor(t *testing.T) (*eventsCursor, string) {
	t.Helper()
	dir := t.TempDir()
	return openEventsCursor(dir, DefaultEventsConfig()), dir
}

// TestEventsCursorFileAtomic — спека «Атомарная запись»: после сохранения в
// каталоге состояния нет временного файла, а events.cursor разбирается и
// содержит сохранённый курсор (protocol_version=1, base64 std, RFC3339 UTC).
func TestEventsCursorFileAtomic(t *testing.T) {
	c, dir := newTestEventsCursor(t)
	pos := []byte{0x00, 0x01, 0xFE, 0xFF, 'a', 'b'}

	if err := c.Reset(pos); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// Временных файлов нет (Rename поверх events.cursor).
	tmps, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(tmps) != 0 {
		t.Fatalf("в state-dir остался временный файл: %v", tmps)
	}
	b, err := os.ReadFile(filepath.Join(dir, eventsCursorName))
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	if len(b) > DefaultEventsConfig().CursorMaxBytes {
		t.Fatalf("файл %d байт, лимит %d", len(b), DefaultEventsConfig().CursorMaxBytes)
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%q)", err, b)
	}
	if rec.ProtocolVersion != 1 {
		t.Errorf("protocol_version = %d, ожидается 1", rec.ProtocolVersion)
	}
	if rec.Cursor != base64.StdEncoding.EncodeToString(pos) {
		t.Errorf("cursor = %q, ожидается base64 сохранённой позиции", rec.Cursor)
	}
	if _, err := time.Parse(time.RFC3339, rec.SavedAt); err != nil {
		t.Errorf("saved_at = %q не разбирается как RFC3339: %v", rec.SavedAt, err)
	}
	// Load возвращает ту же позицию.
	if got := c.Load(); !bytes.Equal(got, pos) {
		t.Errorf("Load() = %v, ожидается %v", got, pos)
	}
}

// TestEventsCursorFileThrottle — спека «Троттлинг»: 499 применённых событий
// при изменившейся позиции — записи нет; 500-е событие — запись выполнена.
// Отдельно — ветка интервала: позиция изменилась после паузы дольше 5с —
// запись выполнена без счётчика.
func TestEventsCursorFileThrottle(t *testing.T) {
	c, dir := newTestEventsCursor(t)
	path := filepath.Join(dir, eventsCursorName)

	for i := 1; i <= 499; i++ {
		if err := c.MarkApplied([]byte(fmt.Sprintf("pos-%d", i))); err != nil {
			t.Fatalf("MarkApplied %d: %v", i, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("запись выполнена до 500-го события: stat: %v", err)
	}
	if err := c.MarkApplied([]byte("pos-500")); err != nil {
		t.Fatalf("MarkApplied 500: %v", err)
	}
	got := openEventsCursor(dir, DefaultEventsConfig()).Load()
	if !bytes.Equal(got, []byte("pos-500")) {
		t.Fatalf("после 500-го события Load() = %q, ожидается %q", got, "pos-500")
	}

	// Ветка интервала (injectable-часы): та же семантика «только при
	// изменении позиции», запись после паузы дольше 5с.
	c2, dir2 := newTestEventsCursor(t)
	base := time.Now()
	c2.now = func() time.Time { return base }
	if err := c2.MarkApplied([]byte("early")); err != nil {
		t.Fatalf("MarkApplied early: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir2, eventsCursorName)); !os.IsNotExist(err) {
		t.Fatalf("запись выполнена внутри интервала троттлинга: %v", err)
	}
	c2.now = func() time.Time { return base.Add(6 * time.Second) }
	if err := c2.MarkApplied([]byte("later")); err != nil {
		t.Fatalf("MarkApplied later: %v", err)
	}
	if got := openEventsCursor(dir2, DefaultEventsConfig()).Load(); !bytes.Equal(got, []byte("later")) {
		t.Fatalf("после интервала Load() = %q, ожидается %q", got, "later")
	}
	// Повтор той же позиции — запись не порождает (позиция не изменилась).
	before, err := os.ReadFile(filepath.Join(dir2, eventsCursorName))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	c2.now = func() time.Time { return base.Add(12 * time.Second) }
	if err := c2.MarkApplied([]byte("later")); err != nil {
		t.Fatalf("MarkApplied same: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(dir2, eventsCursorName))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Error("повтор той же позиции перезаписал events.cursor")
	}
}

// TestEventsCursorAppliedPosition — спека «Повтор после рестарта»: применены
// события двух батчей, курсор первого сохранён, процесс завершён до
// сохранения второго — при следующем старте запрошен курсор первого батча.
func TestEventsCursorAppliedPosition(t *testing.T) {
	c, dir := newTestEventsCursor(t)
	first := []byte("batch-1")
	if err := c.Reset(first); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// Второй батч применён, запись оттроттлирована (счётчик и интервал не
	// исчерпаны) — на диске остаётся позиция первого.
	if err := c.MarkApplied([]byte("batch-2")); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}

	reopened := openEventsCursor(dir, DefaultEventsConfig())
	if got := reopened.Load(); !bytes.Equal(got, first) {
		t.Fatalf("Load() после рестарта = %q, ожидается курсор первого батча %q", got, first)
	}
}

// TestEventsCursorFileCorruptTreatedAsAbsent — спека «Битый файл»: не-JSON,
// файл длиннее лимита, protocol_version ≠ 1, пустой курсор и не-base64 —
// всё считается отсутствующим: Load возвращает nil без ошибки.
func TestEventsCursorFileCorruptTreatedAsAbsent(t *testing.T) {
	c, dir := newTestEventsCursor(t)
	path := filepath.Join(dir, eventsCursorName)
	wrongProto, _ := json.Marshal(eventsCursorRecord{ProtocolVersion: 2, Cursor: "AA==", SavedAt: "2026-01-01T00:00:00Z"})
	emptyCursor, _ := json.Marshal(eventsCursorRecord{ProtocolVersion: 1, SavedAt: "2026-01-01T00:00:00Z"})
	notBase64, _ := json.Marshal(eventsCursorRecord{ProtocolVersion: 1, Cursor: "!!! не base64 !!!", SavedAt: "2026-01-01T00:00:00Z"})
	cases := []struct {
		name string
		data []byte
	}{
		{"not json", []byte("{{{garbage")},
		{"over limit", bytes.Repeat([]byte("x"), DefaultEventsConfig().CursorMaxBytes+1)},
		{"wrong protocol", wrongProto},
		{"empty cursor", emptyCursor},
		{"not base64", notBase64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.data, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if got := c.Load(); got != nil {
				t.Fatalf("Load() = %v, ожидается nil (файл считается отсутствующим)", got)
			}
		})
	}
	// Отсутствующий файл — тоже «отсутствует», без ошибки.
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := c.Load(); got != nil {
		t.Fatalf("Load() при отсутствии файла = %v, ожидается nil", got)
	}
}

// TestEventsDedupWindowDropsDuplicateUUID — спека «Повтор пакета»: uuid в
// окне обнаруживается как дубликат, при промахе добавляется; вытеснение —
// FIFO: после окна из 10000 свежих uuid старейший забыт.
func TestEventsDedupWindowDropsDuplicateUUID(t *testing.T) {
	d := newEventsDedup(DefaultEventsConfig().DedupWindow)
	if d.Seen("uuid-1") {
		t.Fatal("первый uuid не может быть дубликатом")
	}
	if !d.Seen("uuid-1") {
		t.Fatal("повтор uuid не обнаружен в окне")
	}
	if d.Seen("uuid-2") {
		t.Fatal("новый uuid признан дубликатом")
	}
	// Заполнение окна: после 10000 свежих uuid «uuid-1» вытеснен, последний —
	// в окне.
	max := DefaultEventsConfig().DedupWindow
	for i := 0; i < max-1; i++ {
		d.Seen(fmt.Sprintf("bulk-%d", i))
	}
	if got := d.Len(); got != max {
		t.Fatalf("Len = %d, ожидается %d", got, max)
	}
	if d.Seen("uuid-1") {
		t.Error("вытесненный из окна uuid признан дубликатом")
	}
	if !d.Seen("bulk-9998") {
		t.Error("свежий uuid окна не признан дубликатом")
	}
}

// TestEventsBufferMemoryBudget — спека «Нагрузка в пределах бюджета»: 8192
// события по 2 КиБ полезной нагрузки; учтённый размер буфера не превышает
// суммарного бюджета памяти (32 МиБ) и ни одно событие не отброшено (при
// исчерпании 16 МиБ push блокируется — backpressure, читатель ждёт).
func TestEventsBufferMemoryBudget(t *testing.T) {
	cfg := DefaultEventsConfig()
	buf := newEventsBuffer(cfg.BufferMaxEvents, cfg.BufferMaxBytes)
	defer buf.close()

	payload := strings.Repeat("x", 2048) // полезная нагрузка события ~2 КиБ
	const total = 8192
	var peak int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < total; i++ {
			ev := &pb.WatchEvent{Uuid: fmt.Sprintf("uuid-%06d", i), Path: payload}
			if !buf.push(ev, []byte("batch-cursor")) {
				t.Errorf("push отклонил событие %d — отбрасывание запрещено", i)
				return
			}
			if b := buf.Bytes(); b > peak {
				peak = b
			}
		}
	}()

	received := 0
	for received < total {
		it, ok := buf.pop()
		if !ok {
			t.Fatalf("очередь закрыта после %d из %d событий", received, total)
		}
		if it.ev == nil || it.ev.Uuid == "" {
			t.Fatalf("событие %d повреждено при переносе", received)
		}
		received++
	}
	<-done
	if received != total {
		t.Fatalf("принято %d событий, ожидается %d (ничего не отброшено)", received, total)
	}
	if peak <= 0 || peak > cfg.MemoryBudget {
		t.Fatalf("учтённый размер буфера в пике = %d, ожидается (0; %d]", peak, cfg.MemoryBudget)
	}
	if buf.Len() != 0 || buf.Bytes() != 0 {
		t.Fatalf("буфер не опустошён: len=%d bytes=%d", buf.Len(), buf.Bytes())
	}
	if buf.pushed != total {
		t.Fatalf("pushed = %d, ожидается %d", buf.pushed, total)
	}
}

// TestEventsDefaultConfigValues — значения P1–P14 (proposal «Значения»,
// design.md D20): единая точка правды для всех подсистем подписчика.
func TestEventsDefaultConfigValues(t *testing.T) {
	cfg := DefaultEventsConfig()
	checks := []struct {
		name string
		got  float64
		want float64
	}{
		{"DedupWindow", float64(cfg.DedupWindow), 10000},
		{"BufferMaxEvents", float64(cfg.BufferMaxEvents), 8192},
		{"BufferMaxBytes", float64(cfg.BufferMaxBytes), float64(16 << 20)},
		{"MemoryBudget", float64(cfg.MemoryBudget), float64(32 << 20)},
		{"TouchJournalMax", float64(cfg.TouchJournalMax), 32768},
		{"DeferredMax", float64(cfg.DeferredMax), 4096},
		{"DeferredPoll", float64(cfg.DeferredPoll), float64(2 * time.Second)},
		{"BusyDeferTTL", float64(cfg.BusyDeferTTL), float64(60 * time.Second)},
		{"JournalDeferTTL", float64(cfg.JournalDeferTTL), float64(600 * time.Second)},
		{"CursorMaxBytes", float64(cfg.CursorMaxBytes), 4096},
		{"CursorSaveEvents", float64(cfg.CursorSaveEvents), 500},
		{"CursorSaveInterval", float64(cfg.CursorSaveInterval), float64(5 * time.Second)},
		{"HeartbeatDefault", float64(cfg.HeartbeatDefault), float64(30000 * time.Millisecond)},
		{"WatchdogFactor", float64(cfg.WatchdogFactor), 3},
		{"BackoffBase", float64(cfg.BackoffBase), float64(time.Second)},
		{"BackoffMax", float64(cfg.BackoffMax), float64(60 * time.Second)},
		{"BackoffJitter", cfg.BackoffJitter, 0.2},
		{"DegradedRetry", float64(cfg.DegradedRetry), float64(60 * time.Second)},
		{"StreamTimeout", float64(cfg.StreamTimeout), float64(120 * time.Second)},
		{"WalkMinInterval", float64(cfg.WalkMinInterval), float64(10 * time.Minute)},
		{"ReconcileInterval", float64(cfg.ReconcileInterval), float64(24 * time.Hour)},
		{"ReconcileJitter", float64(cfg.ReconcileJitter), float64(30 * time.Minute)},
		{"PeakStartUTC", float64(cfg.PeakStartUTC), 6 * 3600},
		{"PeakEndUTC", float64(cfg.PeakEndUTC), 10 * 3600},
		{"MtimeSlack", float64(cfg.MtimeSlack), float64(2 * time.Second)},
		{"StatsInterval", float64(cfg.StatsInterval), float64(10 * time.Minute)},
		{"ShutdownTimeout", float64(cfg.ShutdownTimeout), float64(5 * time.Second)},
	}
	for _, tc := range checks {
		if tc.got != tc.want {
			t.Errorf("%s = %v, ожидается %v", tc.name, tc.got, tc.want)
		}
	}
	// Инвариант бюджета: буфер — часть суммарного потолка.
	if cfg.BufferMaxBytes > cfg.MemoryBudget {
		t.Errorf("BufferMaxBytes %d превышает MemoryBudget %d", cfg.BufferMaxBytes, cfg.MemoryBudget)
	}
	// Токены состояний (design.md D7) и причин обхода (design.md D16).
	if EventsStopped != "stopped" || EventsSyncing != "syncing" || EventsLive != "live" || EventsDegraded != "degraded" {
		t.Error("строковые значения EventsState не совпадают с контрактом журнала")
	}
	reasons := map[WalkReason]string{
		WalkReasonStartup:          "startup",
		WalkReasonNoCursor:         "no-cursor",
		WalkReasonCursorExpired:    "cursor-expired",
		WalkReasonCursorInvalid:    "cursor-invalid",
		WalkReasonDegradedRecovery: "degraded-recovery",
		WalkReasonScheduled24h:     "scheduled-24h",
		WalkReasonAuthz:            "authz",
	}
	for reason, want := range reasons {
		if string(reason) != want {
			t.Errorf("WalkReason %q, ожидается %q", string(reason), want)
		}
	}
	if NeedFullWalk == NeedLocalScan {
		t.Error("NeedFullWalk совпал с NeedLocalScan")
	}
}
