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

// Курсор подписчика на события (add-cfapi-events-consumer, design.md D8,
// задача 2.1): файл events.cursor в каталоге состояния (рядом с
// ops.journal/placeholders.journal — index.go DefaultStateDir, --state-dir
// serve). Формат JSON ≤ 4096 байт:
//
//	{"protocol_version":1,"cursor":"<base64 std>","saved_at":"<RFC3339 UTC>",
//	 "last_full_walk_at":"<RFC3339 UTC>","walk_pending":<bool>}
//
// Два последних поля необязательные (fix-cfapi-events-reconcile-schedule
// D1): отметка окончания последнего успешного полного обхода и признак
// «обход начат и не завершён»; обе маршалятся в каждой записи. Запись
// атомарна: временный файл в том же каталоге → Sync → Rename поверх
// events.cursor (обрыв на любом шаге оставляет прежнее либо новое содержимое
// целиком). Сохраняется позиция последнего ПРИМЕНЁННОГО батча (не
// последнего полученного): потерянные между сбросами события гарантированно
// повторятся. Троттлинг: запись не чаще чем после 500 применённых событий
// или раз в 5с и только при изменении позиции; безусловно — после
// WatchStarted (Reset), при завершении (SaveForced), на старте и по
// завершении полного обхода (MarkFullWalkStarted/MarkFullWalkDone). Файл
// отсутствующий, не разбираемый, длиннее лимита или с protocol_version ≠ 1
// считается отсутствующим. Неразбираемая last_full_walk_at — отсутствующее
// поле, не вся запись. Старт окна удержания сервера «0-0» на диске не
// живёт: записывается и читается как пустой курсор (в памяти процесса —
// легитимная позиция повтора; fix-cfapi-events-cursor-precision D4).
package cfprovider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// eventsCursorName — имя файла курсора в каталоге состояния.
const eventsCursorName = "events.cursor"

// eventsCursorWindowStart — старт окна удержания сервера (pkg/meta/
// events_bridge.go eventsCursorWindowStart): в памяти — легитимная позиция
// повтора, на диске — нет. Сервер принимает 0-0 вечно («с начала окна»),
// поэтому переживший рестарт 0-0 означал бы хвост окна, давно обрезанный
// мимо применённой позиции клиента, без полного обхода
// (fix-cfapi-events-cursor-precision D4).
const eventsCursorWindowStart = "0-0"

// onDiskCursor — позиция в виде, который хранится в файле: 0-0 → пустой
// курсор (Load вернёт «отсутствует»: следующий старт — хвост и полный
// обход).
func onDiskCursor(cursor []byte) []byte {
	if string(cursor) == eventsCursorWindowStart {
		return nil
	}
	return cursor
}

// eventsCursorProtocolVersion — версия протокола событий, записываемая в
// файл (константа spec-формата design.md D8; численно совпадает с
// meta.WatchProtocolVersion задачи 1.1 — зависимость от pkg/meta не
// заводится, чтобы файлы оставались без build-тегов и без перекрёстных
// обязательств между агентами change'а).
const eventsCursorProtocolVersion = 1

// Дефолты параметров файла курсора (P-значения; EventsConfig может их
// перекрыть — openEventsCursor лечит неположительные значения этими
// константами, чтобы конфигурация не «зачитала» канал).
const (
	eventsCursorMaxBytes     = 4096
	eventsCursorSaveEvery    = 500
	eventsCursorSaveInterval = 5 * time.Second
)

// eventsCursorRecord — JSON-содержимое events.cursor (design.md D8;
// fix-cfapi-events-reconcile-schedule D1 — два необязательных поля полного
// обхода).
type eventsCursorRecord struct {
	ProtocolVersion int    `json:"protocol_version"`
	Cursor          string `json:"cursor"`
	SavedAt         string `json:"saved_at"`
	// Отметка полного обхода (change fix-cfapi-events-reconcile-schedule).
	// Оба поля необязательные: старая запись читается как «обход не
	// завершался / не начинался», старый бинар — игнорирует неизвестные поля
	// encoding/json.
	LastFullWalkAt string `json:"last_full_walk_at,omitempty"` // RFC3339 UTC
	WalkPending    bool   `json:"walk_pending,omitempty"`      // обход начат и не завершён
}

// eventsCursor — курсор на диске: позиция последнего применённого батча и
// состояние троттлинга записи. Все методы потокобезопасны (MarkApplied — из
// применителя, SaveForced — при завершении, Load/Reset — из читателя
// стрима).
type eventsCursor struct {
	mu               sync.Mutex
	path             string
	maxBytes         int64
	saveEvery        int
	saveInterval     time.Duration
	now              func() time.Time // injectable — тесты двигают часы
	lastSaved        []byte           // позиция, гарантированно на диске (или загруженная оттуда)
	lastApplied      []byte           // последняя сообщённая применённая позиция
	appliedSinceSave int              // применённых позиций с последней записи
	lastSave         time.Time        // момент последней записи (троттлинг «раз в 5с»)
	fullWalkAt       time.Time        // last_full_walk_at; нулевое — полный обход не завершался (fix-cfapi-events-reconcile-schedule D1)
	walkPending      bool             // walk_pending: полный обход начат и не завершён
}

// openEventsCursor — курсор для каталога состояния stateDir. Файл не
// открывается заранее: Load читает, запись создаёт. Неположительные
// параметры конфига лечатся константами по умолчанию.
func openEventsCursor(stateDir string, cfg EventsConfig) *eventsCursor {
	c := &eventsCursor{
		path:         filepath.Join(stateDir, eventsCursorName),
		maxBytes:     int64(cfg.CursorMaxBytes),
		saveEvery:    cfg.CursorSaveEvents,
		saveInterval: cfg.CursorSaveInterval,
		now:          time.Now,
		lastSave:     time.Now(),
	}
	if c.maxBytes <= 0 {
		c.maxBytes = eventsCursorMaxBytes
	}
	if c.saveEvery <= 0 {
		c.saveEvery = eventsCursorSaveEvery
	}
	if c.saveInterval <= 0 {
		c.saveInterval = eventsCursorSaveInterval
	}
	return c
}

// Load — сохранённая позиция курсора; «отсутствующая» (nil): файла нет,
// содержимое не разбирается как JSON, длиннее лимита, protocol_version ≠ 1,
// курсор пуст или не декодируется из base64 (design.md D8). Найденная
// позиция запоминается как «на диске»: повтор MarkApplied той же позиции
// записи не порождает.
func (c *eventsCursor) Load() []byte {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return nil
	}
	if int64(len(b)) > c.maxBytes {
		return nil
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil
	}
	if rec.ProtocolVersion != eventsCursorProtocolVersion {
		return nil
	}
	// Отметка и признак полного обхода (fix-cfapi-events-reconcile-schedule
	// D1): читаются, пока запись разбирается и версия протокола совпадает;
	// неразбираемая отметка — только это поле считается отсутствующим, курсор
	// записи действует (курсор важнее отметки: потеря отметки стоит одного
	// лишнего обхода). Последующие отказы — пустой или не декодируемый курсор,
	// 0-0 на диске — отменяют курсор, но не теряют уже разобранные поля:
	// saveLocked маршалит их обратно в каждой записи.
	fullWalkAt := time.Time{}
	if rec.LastFullWalkAt != "" {
		if at, err := time.Parse(time.RFC3339, rec.LastFullWalkAt); err == nil {
			fullWalkAt = at.UTC()
		}
	}
	c.mu.Lock()
	c.fullWalkAt = fullWalkAt
	c.walkPending = rec.WalkPending
	c.mu.Unlock()
	if rec.Cursor == "" {
		return nil
	}
	cur, err := base64.StdEncoding.DecodeString(rec.Cursor)
	if err != nil {
		return nil
	}
	if cur = onDiskCursor(cur); len(cur) == 0 {
		// 0-0 на диске не живёт: файл с ним (записан прежней версией)
		// считается отсутствующим сразу, без ожидания первой перезаписи.
		return nil
	}
	c.mu.Lock()
	c.lastSaved = append([]byte(nil), cur...)
	c.lastSave = c.now()
	c.mu.Unlock()
	return cur
}

// MarkApplied — сообщить применённую позицию (после применения батча;
// маркеры сердцебиений — по тем же правилам, design.md D8: позиция остаётся
// у хвоста, иначе нерелевантные записи кольца вытеснят её). Троттлинг
// внутри: запись выполняется, когда с последней записи применено не менее
// saveEvery позиций ИЛИ прошёл saveInterval, и только при изменении позиции;
// иначе позиция только запоминается (SaveForced при завершении её не
// потеряет). Сравнение с сохранённой — по нормализованной позиции
// (onDiskCursor), чтобы сердцебиения пустого кольца (0-0) не перезаписывали
// файл и не накручивали счётчик записей.
func (c *eventsCursor) MarkApplied(cursor []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastApplied = append([]byte(nil), cursor...)
	if len(cursor) == 0 || bytes.Equal(onDiskCursor(cursor), c.lastSaved) {
		return nil // позиция на диске не изменилась — писать нечего
	}
	c.appliedSinceSave++
	if c.appliedSinceSave < c.saveEvery && c.now().Sub(c.lastSave) < c.saveInterval {
		return nil // троттлинг: не исчерпан ни счётчик, ни интервал
	}
	return c.saveLocked(cursor)
}

// SaveForced — безусловная запись последней применённой позиции (design.md
// D8 «при завершении»); позиция, уже совпадающая с сохранённой, повторной
// записи не порождает.
func (c *eventsCursor) SaveForced() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.lastApplied) == 0 || bytes.Equal(c.lastApplied, c.lastSaved) {
		return nil
	}
	return c.saveLocked(c.lastApplied)
}

// MarkFullWalkStarted — полный обход начат: признак на диск принудительно
// (fix-cfapi-events-reconcile-schedule D2: обход, не завершённый до
// остановки процесса, повторяется на старте). Позиция — применённая, иначе
// сохранённая (positionOnDiskLocked); нормализация 0-0 — внутри saveLocked.
func (c *eventsCursor) MarkFullWalkStarted() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.walkPending = true
	return c.saveLocked(c.positionOnDiskLocked())
}

// MarkFullWalkDone — полный обход завершился успешно: отметка времени
// окончания и снятый признак одной записью. Отказ/отмена обхода до этого
// вызова признак не снимает — его снимает только успешное завершение.
func (c *eventsCursor) MarkFullWalkDone(at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fullWalkAt, c.walkPending = at.UTC(), false
	return c.saveLocked(c.positionOnDiskLocked())
}

// positionOnDiskLocked — позиция для принудительной записи отметки/признака:
// применённая, иначе сохранённая (в памяти процесса 0-0 легитимен —
// saveLocked нормализует его для диска, дублировать нормализацию здесь не
// нужно).
func (c *eventsCursor) positionOnDiskLocked() []byte {
	if len(c.lastApplied) > 0 {
		return c.lastApplied
	}
	return c.lastSaved
}

// FullWalkAt — отметка окончания последнего успешного полного обхода;
// нулевое — обход не завершался (включая неразбираемую отметку в файле).
func (c *eventsCursor) FullWalkAt() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fullWalkAt
}

// WalkPending — признак «полный обход начат и не завершён» (на диске или
// загруженный оттуда).
func (c *eventsCursor) WalkPending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.walkPending
}

// Applied — последняя сообщённая применённая позиция в памяти (без чтения
// диска): реконнекты, watchdog и переподписка поколения используют её,
// чтобы не повторять применённые события между сбросами троттлинга
// (design.md D8/D9). Пустой результат — применённых позиций ещё не было:
// вызывающий откатывается к Load (задача 3.1).
func (c *eventsCursor) Applied() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.lastApplied...)
}

// Reset — безусловная запись новой базовой позиции (design.md D8 «после
// WatchStarted»): прежняя история применённого курсора забывается, включая
// применённую позицию в памяти (fix-cfapi-events-cursor-precision D3:
// позиция предыдущего поколения недействительна — иначе реконнект до
// первого применённого события нового поколения повторит запрос
// отклонённого курсора), сохранённая позиция становится стартовой для
// повторов после рестарта. Пустая позиция (хвост) записывается как есть —
// Load вернёт «отсутствует».
func (c *eventsCursor) Reset(cursor []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastApplied = append([]byte(nil), cursor...)
	return c.saveLocked(cursor)
}

// saveLocked — атомарная запись (mu держится вызывающим): tmp в том же
// каталоге → Write → Sync → Close → Rename поверх events.cursor. Пишет и
// запоминает в lastSaved нормализованную позицию (onDiskCursor).
func (c *eventsCursor) saveLocked(cursor []byte) error {
	cursor = onDiskCursor(cursor) // 0-0 на диске не живёт (D4)
	rec := eventsCursorRecord{
		ProtocolVersion: eventsCursorProtocolVersion,
		Cursor:          base64.StdEncoding.EncodeToString(cursor),
		SavedAt:         c.now().UTC().Format(time.RFC3339),
		WalkPending:     c.walkPending, // оба поля полного обхода — в каждой записи (D1): троттлинг и Reset их не теряют
	}
	if !c.fullWalkAt.IsZero() {
		rec.LastFullWalkAt = c.fullWalkAt.UTC().Format(time.RFC3339)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("cfprovider: marshal %s: %w", c.path, err)
	}
	if int64(len(b)) > c.maxBytes {
		return fmt.Errorf("cfprovider: %s record is %d bytes, over the %d byte limit; not saved", c.path, len(b), c.maxBytes)
	}
	tmp := c.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("cfprovider: open %s: %w", tmp, err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("cfprovider: write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("cfprovider: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cfprovider: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, c.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cfprovider: rename %s: %w", c.path, err)
	}
	c.lastSaved = append([]byte(nil), cursor...)
	c.appliedSinceSave = 0
	c.lastSave = c.now()
	eventsCursorSaves.Inc() // cfapi_events_cursor_saves_total (задача 9.1)
	return nil
}
