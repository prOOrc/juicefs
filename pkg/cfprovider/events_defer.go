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
// задача 5.1): событие, мутацию которого сейчас нельзя исполнить (причина
// busy — занятый локальный дескриптор, или journal — на пути есть
// ожидающая операция журнала выгрузки), снимается в очередь с ключом
// lower(path); новое событие на тот же путь ЗАМЕНЯЕТ отложенное. Опрос —
// раз в DeferredPoll (2с); срок: busy 60с, journal 600с; истечение — skip,
// Warn, счётчик. При освобождении запись перечитывается из меты (Lookup по
// родителю/имени) и применяется её текущее состояние; для удаления —
// только если записи в мете нет. Отложенные НЕ блокируют применителя и НЕ
// удерживают продвижение курсора (позиция батча сообщается MarkApplied в
// обычном порядке — design.md D8).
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
// дедлайн по причине и само событие для повторного применения. Повтор
// события удаления применяется по исходному пути, создания/записи —
// по атрибутам, перечитанным из меты (сборка нового pb.WatchEvent —
// events_apply.go); курсор батча здесь не хранится: позиция уже сообщена
// MarkApplied в обычном порядке — отложенные курсор не удерживают.
type deferredEvent struct {
	typ    string         // токен типа события ("FILE_DELETED", …)
	path   string         // путь fs-стиля ("/a/b") в исходном регистре
	low    string         // lower(path) — ключ очереди (Windows-семантика имён)
	ino    uint64         // inode события (корреляция в журнале без путей)
	reason string         // deferReasonBusy | deferReasonJournal
	until  time.Time      // дедлайн: busy 60с / journal 600с от постановки
	ev     *pb.WatchEvent // событие для повторного применения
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

// put — поставить событие в очередь (новое заменяет старое с тем же
// ключом); дедлайн при замене С ТЕМ ЖЕ reason сохраняется (повторяющиеся
// попытки busy не перезапускают TTL — иначе вечная занятость никогда бы
// не истекла), с другим — отсчитывается заново. false — лимит очереди
// исчерпан: вызывающий снимает событие с Warn и счётчиком (skip).
func (q *eventsDeferred) put(ev deferredEvent) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.items[ev.low]; !ok && q.max > 0 && len(q.items) >= q.max {
		return false // новая запись сверх лимита — места нет
	}
	if prev, ok := q.items[ev.low]; ok && prev.reason == ev.reason {
		ev.until = prev.until // причина не изменилась — TTL не перезапускается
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
