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

// Тесты нормализации курсора «0-0» на диске (fix-cfapi-events-cursor-precision,
// задача 3.4; спека «Позиция 0-0 на диске»): старт окна удержания сервера —
// легитимная позиция в памяти процесса, в events.cursor не попадает (запись и
// чтение — как пустой курсор), сердцебиения пустого кольца не порождают
// записей, файл с 0-0 от прежней версии читается как отсутствующий.
// cldapi.dll и tagged-часть пакета не затрагиваются — только events_cursor.go
// и файл каталога состояния.
package cfprovider

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestEventsCursorFileNeverStoresWindowStart — спека «Позиция 0-0 на диске»
// (fix-cfapi-events-cursor-precision D4): Reset("0-0") (WatchStarted пустого
// кольца) и сердцебиения с 0-0 пишут в events.cursor пустой курсор
// («"cursor":""»); Load() читает файл как отсутствующий, Applied() держит
// 0-0 в памяти (легитимная позиция повтора); повторное сердцебиение 0-0 не
// увеличивает счётчик записей (сравнение с сохранённой позицией — по
// нормализованной); файл с 0-0, записанный прежней версией, Load() считает
// отсутствующим сразу.
func TestEventsCursorFileNeverStoresWindowStart(t *testing.T) {
	c, dir := newTestEventsCursor(t)
	path := filepath.Join(dir, eventsCursorName)

	// WatchStarted пустого кольца: 0-0 на диске превращается в пустой курсор.
	if err := c.Reset([]byte(eventsCursorWindowStart)); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	assertCursorFileEmpty(t, path)
	if got := c.Load(); got != nil {
		t.Fatalf("Load() = %q, ожидается nil (файл с пустым курсором — отсутствующий)", got)
	}
	if got := string(c.Applied()); got != eventsCursorWindowStart {
		t.Fatalf("Applied() = %q, ожидается %q (в памяти процесса легитимна)", got, eventsCursorWindowStart)
	}

	// Сердцебиения пустого кольца: та же нормализация, записей нет.
	before := testutil.ToFloat64(eventsCursorSaves)
	if err := c.MarkApplied([]byte(eventsCursorWindowStart)); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}
	if err := c.MarkApplied([]byte(eventsCursorWindowStart)); err != nil {
		t.Fatalf("повторный MarkApplied: %v", err)
	}
	assertCursorFileEmpty(t, path)
	if after := testutil.ToFloat64(eventsCursorSaves); after != before {
		t.Errorf("сердцебиения 0-0 перезаписали events.cursor: cfapi_events_cursor_saves_total %v → %v", before, after)
	}

	// Файл с 0-0, записанный прежней версией, — отсутствующий сразу
	// (без ожидания первой перезаписи).
	legacy, err := json.Marshal(eventsCursorRecord{
		ProtocolVersion: eventsCursorProtocolVersion,
		Cursor:          base64.StdEncoding.EncodeToString([]byte(eventsCursorWindowStart)),
		SavedAt:         time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		t.Fatalf("marshal legacy record: %v", err)
	}
	if err := os.WriteFile(path, legacy, 0o644); err != nil {
		t.Fatalf("WriteFile legacy: %v", err)
	}
	if got := c.Load(); got != nil {
		t.Fatalf("Load() файла с 0-0 = %q, ожидается nil (читается как отсутствующий)", got)
	}
}

// assertCursorFileEmpty — events.cursor существует, разбирается и содержит
// пустой курсор («"cursor":""»).
func assertCursorFileEmpty(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%q)", err, b)
	}
	if rec.Cursor != "" {
		t.Fatalf("cursor = %q, ожидается пустой (0-0 не попадает на диск)", rec.Cursor)
	}
}

// TestEventsCursorRecordFields — поля записи полного обхода
// (fix-cfapi-events-reconcile-schedule, задачи 1.1/1.3; спека «Обратная
// совместимость полей»): запись без новых полей читается как «обход не
// завершался, не начинался»; запись с неразбираемой отметкой — курсор
// читается, отметка отсутствует (курсор записи действует); после
// MarkFullWalkStarted файл содержит «"walk_pending":true»; после
// MarkFullWalkDone признак снят (поле omitempty отсутствует) и записана
// last_full_walk_at; троттлинг-запись позиции после отметки её сохраняет.
func TestEventsCursorRecordFields(t *testing.T) {
	c, dir := newTestEventsCursor(t)
	path := filepath.Join(dir, eventsCursorName)
	writeRecord := func(rec eventsCursorRecord) {
		t.Helper()
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal record: %v", err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	// Запись без новых полей (старый бинар): курсор действует, отметка
	// отсутствует, признак снят.
	writeRecord(eventsCursorRecord{
		ProtocolVersion: eventsCursorProtocolVersion,
		Cursor:          base64.StdEncoding.EncodeToString([]byte("cur-1")),
		SavedAt:         time.Now().UTC().Format(time.RFC3339),
	})
	if got := string(c.Load()); got != "cur-1" {
		t.Fatalf("Load() = %q, ожидается %q (запись без полей — курсор действует)", got, "cur-1")
	}
	if !c.FullWalkAt().IsZero() {
		t.Errorf("FullWalkAt() = %v, ожидается нулевая (обход не завершался)", c.FullWalkAt())
	}
	if c.WalkPending() {
		t.Error("WalkPending() = true, ожидается false (обход не начинался)")
	}

	// Неразбираемая отметка: только поле отсутствует, курсор записи действует.
	writeRecord(eventsCursorRecord{
		ProtocolVersion: eventsCursorProtocolVersion,
		Cursor:          base64.StdEncoding.EncodeToString([]byte("cur-1")),
		SavedAt:         time.Now().UTC().Format(time.RFC3339),
		LastFullWalkAt:  "не-момент-времени",
	})
	if got := string(c.Load()); got != "cur-1" {
		t.Fatalf("Load() с неразбираемой отметкой = %q, ожидается %q", got, "cur-1")
	}
	if !c.FullWalkAt().IsZero() {
		t.Errorf("FullWalkAt() = %v, ожидается нулевая (неразбираемая отметка — отсутствующая)", c.FullWalkAt())
	}

	// Позиция на диске (Reset) и старт полного обхода: признак принудительно
	// в файл при неизменной позиции.
	if err := c.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := c.MarkFullWalkStarted(); err != nil {
		t.Fatalf("MarkFullWalkStarted: %v", err)
	}
	if !c.WalkPending() {
		t.Error("WalkPending() = false после MarkFullWalkStarted")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	if !strings.Contains(string(b), `"walk_pending":true`) {
		t.Fatalf("events.cursor не содержит «\"walk_pending\":true»: %s", b)
	}

	// Успешное завершение: отметка записана, признак снят (omitempty — поле
	// отсутствует в файле).
	mark := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if err := c.MarkFullWalkDone(mark); err != nil {
		t.Fatalf("MarkFullWalkDone: %v", err)
	}
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	if strings.Contains(string(b), `"walk_pending"`) {
		t.Fatalf("events.cursor содержит walk_pending после завершения обхода: %s", b)
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%s)", err, b)
	}
	if got, err := time.Parse(time.RFC3339, rec.LastFullWalkAt); err != nil || !got.Equal(mark) {
		t.Fatalf("last_full_walk_at = %q, ожидается %s", rec.LastFullWalkAt, mark.Format(time.RFC3339))
	}
	if got := c.FullWalkAt(); !got.Equal(mark) {
		t.Errorf("FullWalkAt() = %v, ожидается %v", got, mark)
	}

	// Троттлинг-запись позиции после отметки сохраняет отметку и снятый
	// признак: часы сдвинуты за интервал троттлинга — запись выполняется.
	base := time.Now()
	c.now = func() time.Time { return base.Add(6 * time.Second) }
	if err := c.MarkApplied([]byte("cur-3")); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%s)", err, b)
	}
	if got := diskCursorString(t, rec.Cursor); got != "cur-3" {
		t.Fatalf("cursor = %q, ожидается новая позиция %q", got, "cur-3")
	}
	if got, err := time.Parse(time.RFC3339, rec.LastFullWalkAt); err != nil || !got.Equal(mark) {
		t.Errorf("после троттлинг-записи last_full_walk_at = %q, ожидается сохранённая %s", rec.LastFullWalkAt, mark.Format(time.RFC3339))
	}
	if rec.WalkPending {
		t.Error("после троттлинг-записи walk_pending = true, ожидается false")
	}
}

// diskCursorString — декодированный курсор из поля записи.
func diskCursorString(t *testing.T, encoded string) string {
	t.Helper()
	cur, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("cursor не декодируется из base64: %v (%q)", err, encoded)
	}
	return string(cur)
}
