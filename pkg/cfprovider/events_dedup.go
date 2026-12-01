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

// Кольцо дедупликации событий (add-cfapi-events-consumer, design.md D10,
// задача 2.1): 10000 последних uuid на процесс, map + FIFO-срез, только в
// памяти. Повтор пакета = 0 мутаций гарантируется прежде всего
// идемпотентностью маппинга (нет записи → создать; совпадает → без
// действий); кольцо — оптимизация повторов после реконнекта внутри процесса.
// После рестарта повтор начинается с применённого курсора, поэтому пустое
// окно не вредит.
package cfprovider

import "sync"

// eventsDedup — окно последних обработанных uuid. Seen при промахе добавляет
// uuid и возвращает false; при повторе — true (событие отбрасывается
// читателем, позиция курсора при этом двигается). Вытеснение — FIFO: окно
// всегда содержит max последних uuid.
type eventsDedup struct {
	mu   sync.Mutex
	max  int
	seen map[string]struct{}
	fifo []string // uuid в порядке поступления; голова — старейший
}

// newEventsDedup — кольцо на max uuid; max <= 0 — детектор выключен
// (Seen всегда false).
func newEventsDedup(max int) *eventsDedup {
	return &eventsDedup{
		max:  max,
		seen: make(map[string]struct{}, max),
	}
}

// Seen — видели ли этот uuid раньше. При промахе uuid заносится в окно
// (вытесняя старейший при заполнении) и возвращается false.
func (d *eventsDedup) Seen(uuid string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.seen[uuid]; ok {
		return true
	}
	if d.max <= 0 {
		return false
	}
	if len(d.fifo) >= d.max {
		old := d.fifo[0]
		d.fifo = d.fifo[1:]
		delete(d.seen, old)
	}
	d.seen[uuid] = struct{}{}
	d.fifo = append(d.fifo, uuid)
	return false
}

// Len — число uuid в окне (диагностика/синхронизация тестов).
func (d *eventsDedup) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.fifo)
}
