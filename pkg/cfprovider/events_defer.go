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

// Отложенные события применителя (add-cfapi-events-consumer, design.md D12,
// задача 5.1; fix-cfapi-events-v02-semantics 7.1 — решение владельца № 4):
// событие, мутацию которого сейчас нельзя исполнить (причина busy — занятый
// локальный дескриптор, или journal — на пути есть ожидающая операция журнала
// выгрузки), снимается в очередь с ключом lower(path); новое событие на тот
// же путь ЗАМЕНЯЕТ отложенное и сбрасывает паузу повтора. Опрос — с базовым
// тиком DeferTick (1с); повтор — с нарастающей паузой 1с, 2с, 4с … 32с;
// срок: 60с для busy и для journal; истечение — skip, Warn, счётчик. При
// освобождении запись перечитывается из меты (Lookup по родителю/имени) и
// применяется её текущее состояние; для удаления — только если записи в мете
// нет. Отложенные НЕ блокируют применителя и НЕ удерживают продвижение
// курсора (позиция батча сообщается MarkApplied в обычном порядке —
// design.md D8).
package cfprovider

import (
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// Причины отложения (строки журнала и счётчиков; design.md D12).
const (
	deferReasonBusy    = "busy"
	deferReasonJournal = "journal"
)

// deferredEvent — отложенное событие: токен типа и путь для строк журнала,
// дедлайн по причине, пауза и момент следующей попытки, само событие для
// повторного применения. Повтор события удаления применяется по исходному
// пути, создания/записи — по атрибутам, перечитанным из меты (сборка нового
// pb.WatchEvent — events_apply.go); курсор батча здесь не хранится: позиция
// уже сообщена MarkApplied в обычном порядке — отложенные курсор не
// удерживают.
type deferredEvent struct {
	typ       string         // токен типа события ("FILE_DELETED", …)
	path      string         // путь fs-стиля ("/a/b") в исходном регистре
	low       string         // lower(path) — ключ очереди (Windows-семантика имён)
	ino       uint64         // inode события (корреляция в журнале без путей)
	reason    string         // deferReasonBusy | deferReasonJournal
	nextRetry time.Duration  // пауза до следующей попытки: 1с, 2с, 4с … 32с
	retryAt   time.Time      // момент следующей попытки (now + nextRetry)
	until     time.Time      // дедлайн: 60с от постановки (busy и journal)
	ev        *pb.WatchEvent // событие для повторного применения
}

// eventsDeferred — очередь отложенных событий: map по lower(path) + лимит
// конфигурации (DeferredMax, 4096). Пишут применитель и опрос отложенных —
// один goroutine применителя; Len читает строка stats из Run — под замком.
type eventsDeferred struct {
	mu    sync.Mutex
	max   int
	items map[string]deferredEvent
}

// newEventsDeferred — очередь на max записей; max <= 0 — без лимита.
func newEventsDeferred(max int) *eventsDeferred {
	return &eventsDeferred{max: max, items: make(map[string]deferredEvent)}
}

// put — поставить событие в очередь (ключ — lower(path)). Повтор ТОЙ ЖЕ
// записи (в очереди стоит тот же uuid с той же причиной — повторная
// постановка из опроса отложенных) срок и паузу не сбрасывает: пауза
// удваивается до maxPause, дедлайн (until) сохраняется — иначе вечная
// занятость никогда бы не истекла. Новое событие с тем же ключом (другой
// uuid или причина) заменяет отложенное: пауза — базовая (base), дедлайн
// отсчитывается заново (ttl). false — лимит очереди исчерпан: вызывающий
// снимает событие с Warn и счётчиком (skip).
func (q *eventsDeferred) put(ev deferredEvent, now time.Time, ttl, base, maxPause time.Duration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.items[ev.low]; !ok && q.max > 0 && len(q.items) >= q.max {
		return false // новая запись сверх лимита — места нет
	}
	ev.nextRetry = base
	ev.retryAt = now.Add(base)
	ev.until = now.Add(ttl)
	if prev, ok := q.items[ev.low]; ok &&
		prev.reason == ev.reason && prev.ev.GetUuid() == ev.ev.GetUuid() {
		ev.until = prev.until             // повтор не перезапускает дедлайн
		ev.nextRetry = prev.nextRetry * 2 // пауза удваивается, потолок maxPause
		if ev.nextRetry > maxPause || ev.nextRetry <= 0 {
			ev.nextRetry = maxPause
		}
		ev.retryAt = now.Add(ev.nextRetry)
	}
	q.items[ev.low] = ev
	return true
}

// pop — снять запись с ключом low (есть ли — второе возвращаемое).
func (q *eventsDeferred) pop(low string) (deferredEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ev, ok := q.items[low]
	if ok {
		delete(q.items, low)
	}
	return ev, ok
}

// hasBusyDeleteFor — стоит ли в очереди busy-удаление (FILE_DELETED/
// DIR_DELETED) пути low: гейт DIR_DELETED «все дети — own-плейсхолдеры с
// отложенным удалением» (design.md D4).
func (q *eventsDeferred) hasBusyDeleteFor(low string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	ev, ok := q.items[low]
	return ok && ev.reason == deferReasonBusy && isDeleteEventType(ev.ev.GetType())
}

// len — число отложенных (строка stats: deferred=…; gauge).
func (q *eventsDeferred) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// snapshot — копия очереди для опроса (итерация вне замка).
func (q *eventsDeferred) snapshot() []deferredEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]deferredEvent, 0, len(q.items))
	for _, ev := range q.items {
		out = append(out, ev)
	}
	return out
}
