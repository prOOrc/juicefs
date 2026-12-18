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

// Буфер событий (add-cfapi-events-consumer, задача 2.1; спека «Буфер и
// память»): очередь от читателя стрима к применителю до 8192 событий и
// 16 МиБ полезной нагрузки (подсчёт по сумме размеров protobuf-сообщений
// событий). При заполнении push БЛОКИРУЕТСЯ (обратное давление: читатель не
// вызывает Recv, ничего не отбрасывается — design.md D9). Отдельный файл:
// в списке design.md D2 буфер не отнесён ни к events.go (API/конфиг), ни к
// events_stream.go (читатель, задача 3.1) — заводится здесь, чтобы задачи
// 3.x/5.x получили готовый примитив.
package cfprovider

import (
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// eventsBufferItem — событие с позицией, применённой к моменту его
// постановки в буфер: событие батча несёт позицию, предшествующую батчу
// (курсор батча ещё не применён), а элемент с ev == nil — маркер (конец
// батча — его курсор; сердцебиение — его позиция): применитель сообщает
// курсор маркера, когда всё перед ним применено
// (fix-cfapi-events-cursor-precision D1/D2).
type eventsBufferItem struct {
	ev     *pb.WatchEvent
	cursor []byte
}

// eventsBuffer — очередь событий: срез элементов + учёт байтов полезной
// нагрузки (proto.Size каждого события). push блокируется при заполнении
// любого из двух лимитов до освобождения места (pop), ничего не
// отбрасывается; close будит ожидающих.
type eventsBuffer struct {
	mu        sync.Mutex
	space     *sync.Cond // освободилось место (pop) / закрытие
	ready     *sync.Cond // появилось событие (push) / закрытие
	items     []eventsBufferItem
	bytes     int64
	maxEvents int
	maxBytes  int64
	closed    bool
	pushed    int64 // всего принято событий (диагностика/тесты)
}

// newEventsBuffer — буфер на maxEvents событий / maxBytes байтов
// полезной нагрузки.
func newEventsBuffer(maxEvents int, maxBytes int64) *eventsBuffer {
	b := &eventsBuffer{
		maxEvents: maxEvents,
		maxBytes:  maxBytes,
	}
	b.space = sync.NewCond(&b.mu)
	b.ready = sync.NewCond(&b.mu)
	return b
}

// eventPayloadBytes — полезная нагрузка события в учёте буфера: размер
// protobuf-сообщения (спека «Буфер и память»: подсчёт по сумме размеров
// protobuf-сообщений событий).
func eventPayloadBytes(ev *pb.WatchEvent) int64 {
	if ev == nil {
		return 0
	}
	return int64(proto.Size(ev))
}

// push ставит событие в очередь, БЛОКИРУЯСЬ при заполнении (обратное
// давление — design.md D9). false — буфер закрыт (событие не принято;
// после закрытия новые события не встают в очередь).
func (b *eventsBuffer) push(ev *pb.WatchEvent, cursor []byte) bool {
	size := eventPayloadBytes(ev)
	b.mu.Lock()
	defer b.mu.Unlock()
	for !b.closed && (len(b.items) >= b.maxEvents || b.bytes+size > b.maxBytes) {
		b.space.Wait()
	}
	if b.closed {
		return false
	}
	b.items = append(b.items, eventsBufferItem{ev: ev, cursor: cursor})
	b.bytes += size
	b.pushed++
	b.ready.Signal()
	return true
}

// pop забирает следующее событие в порядке получения; false — буфер пуст и
// закрыт.
func (b *eventsBuffer) pop() (eventsBufferItem, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.items) == 0 && !b.closed {
		b.ready.Wait()
	}
	if len(b.items) == 0 {
		return eventsBufferItem{}, false
	}
	it := b.items[0]
	b.items = b.items[1:]
	b.bytes -= eventPayloadBytes(it.ev)
	b.space.Signal()
	return it, true
}

// close закрывает буфер: ожидающие push/pop пробуждаются (pop — с false,
// когда очередь опустошена; push — с false).
func (b *eventsBuffer) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.ready.Broadcast()
	b.space.Broadcast()
}

// Len — событий в очереди (метрика cfapi_events_buffered_events, тесты).
func (b *eventsBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.items)
}

// Bytes — учтённые байты полезной нагрузки в очереди (метрика
// cfapi_events_buffer_bytes, тесты).
func (b *eventsBuffer) Bytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bytes
}
