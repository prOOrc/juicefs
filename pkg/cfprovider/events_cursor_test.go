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
