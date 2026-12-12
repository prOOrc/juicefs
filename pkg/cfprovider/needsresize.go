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

// Регистр незакоммиченных FETCH-гидраций с расхождением размеров (change
// cfapi-fetch-hydration-commitment, design.md): FETCH-проба фиксирует
// гидрацию, начавшуюся на in-sync плейсхолдере с объявленным размером,
// отличным от размера бэкенд-записи, — коммит на close-completion
// (commitHydrationAfterClose) и гвард выгрузки (uploadSizeGuard) опираются
// на запись. Ключ — та же нормализация, что у задач ingest (lower fsPath):
// разные формы пути в FETCH и в задаче сделали бы регистр пустым для гварда.
package cfprovider

import (
	"sync"
	"time"
)

// needsResizeTTL — срок записи регистра (design.md D8): правка пользователя
// поверх гидрации, случившаяся позже часа после FETCH, сигнатурой отката
// больше не считается (Q10 — остаточный риск R4 принят: правка размером
// ровно S_p в окне FETCH..TTL распознаётся как откат).
const needsResizeTTL = time.Hour

// needsResizeEntry — незакоммиченная FETCH-гидрация с расхождением размеров.
type needsResizeEntry struct {
	Declared   int64 // S_p: размер плейсхолдера по данным платформы на момент FETCH
	Backend    int64 // S_b: размер бэкенд-записи на момент FETCH
	RecordedAt time.Time
}

// needsResizeRegistry — in-memory регистр; пустой после рестарта провайдера
// (D8: следующий FETCH переводит состояние заново). Ключ — lower fsPath
// (нормализация задач ingest), TTL — ленивый: устаревшая запись удаляется
// при обращении.
type needsResizeRegistry struct {
	mu      sync.Mutex
	entries map[string]needsResizeEntry
	ttl     time.Duration
	now     func() time.Time
}

func newNeedsResizeRegistry(ttl time.Duration) *needsResizeRegistry {
	return &needsResizeRegistry{entries: map[string]needsResizeEntry{}, ttl: ttl, now: time.Now}
}

func (r *needsResizeRegistry) Record(key string, declared, backend int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[key] = needsResizeEntry{Declared: declared, Backend: backend, RecordedAt: r.now()}
}

// Pending возвращает незакоммиченную запись; устаревшая запись удаляется.
func (r *needsResizeRegistry) Pending(key string) (needsResizeEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok {
		return needsResizeEntry{}, false
	}
	if r.now().Sub(e.RecordedAt) > r.ttl {
		delete(r.entries, key)
		return needsResizeEntry{}, false
	}
	return e, true
}

func (r *needsResizeRegistry) Commit(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, key)
}
