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
//
// Постоянство (change fix-cfapi-replay-idempotency, задача 5.1/D6): записи
// регистра хранятся в файле needsresize.journal каталога состояния (JSONL:
// key, declared, backend, recorded_at_ns) — гвард «эхо откатанной
// гидрации» действует и после жёсткого рестарта. Формат идемпотентный
// (повторная запись того же пути с теми же размерами строку не добавляет),
// компакция — tmp+rename под мьютексом реестра (как rewriteLocked у
// ops.journal). Без файла — поведение в памяти без изменений.
package cfprovider

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// needsResizeTTL — срок записи регистра (design.md D8): правка пользователя
// поверх гидрации, случившаяся позже часа после FETCH, сигнатурой отката
// больше не считается (Q10 — остаточный риск R4 принят: правка размером
// ровно S_p в окне FETCH..TTL распознаётся как откат).
const needsResizeTTL = time.Hour

// needsResizeJournalName — файл регистра в каталоге состояния (change
// fix-cfapi-replay-idempotency, задача 5.1/D6).
const needsResizeJournalName = "needsresize.journal"

// NeedsResizeJournalPath — путь файла регистра в каталоге состояния
// (проводка serve: provider.WithNeedsResizeFile).
func NeedsResizeJournalPath(stateDir string) string {
	return filepath.Join(stateDir, needsResizeJournalName)
}

// needsResizeEntry — незакоммиченная FETCH-гидрация с расхождением размеров.
type needsResizeEntry struct {
	Declared   int64 // S_p: размер плейсхолдера по данным платформы на момент FETCH
	Backend    int64 // S_b: размер бэкенд-записи на момент FETCH
	RecordedAt time.Time
}

// needsResizeLine — строка файла регистра (change
// fix-cfapi-replay-idempotency, задача 5.1/D6): ключ, сигнатура размеров и
// момент записи.
type needsResizeLine struct {
	Key          string `json:"key"`
	Declared     int64  `json:"declared"`
	Backend      int64  `json:"backend"`
	RecordedAtNs int64  `json:"recorded_at_ns"`
}

// needsResizeRegistry — in-memory регистр с необязательным файлом:
// без attachFile — память процесса (рестарт сбрасывает, D8: следующий FETCH
// переводит состояние заново); с файлом — записи переживают рестарт, гвард
// выгрузки действует по восстановленной записи (задача 5.1/D6). Ключ —
// lower fsPath (нормализация задач ingest), TTL — ленивый: устаревшая
// запись удаляется при обращении; disk — последняя строка ключа на диске
// (идемпотентный Record, как diskOps у ops.journal).
type needsResizeRegistry struct {
	mu      sync.Mutex
	entries map[string]needsResizeEntry
	ttl     time.Duration
	now     func() time.Time
	path    string
	file    *os.File
	disk    map[string]needsResizeLine
}

func newNeedsResizeRegistry(ttl time.Duration) *needsResizeRegistry {
	return &needsResizeRegistry{entries: map[string]needsResizeEntry{}, ttl: ttl, now: time.Now}
}

// attachFile подключает файл регистра: загрузка с отбрасыванием просроченных
// записей и открытием append (change fix-cfapi-replay-idempotency, задача
// 5.1/D6). Дубли одного ключа (ручные правки/legacy) схлопываются rewrite'ом;
// отказ — возврат ошибки вызывающему (WithNeedsResizeFile Warn, регистр
// продолжает работать в памяти).
func (r *needsResizeRegistry) attachFile(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cfprovider: read needsresize journal %s: %w", path, err)
	}
	r.path = path
	r.disk = map[string]needsResizeLine{}
	dups := false
	now := r.now()
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec needsResizeLine
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			logger.Warnf("needsresize journal %s: invalid line skipped: %v", path, err)
			continue
		}
		if rec.Key == "" {
			continue
		}
		if prev, ok := r.disk[rec.Key]; ok && prev.Declared == rec.Declared && prev.Backend == rec.Backend {
			dups = true
		}
		r.disk[rec.Key] = rec
	}
	r.entries = map[string]needsResizeEntry{}
	for key, rec := range r.disk {
		at := time.Unix(0, rec.RecordedAtNs)
		if now.Sub(at) > r.ttl {
			delete(r.disk, key) // просроченные отбрасываются при загрузке (спека «Коммит и срок»)
			continue
		}
		r.entries[key] = needsResizeEntry{Declared: rec.Declared, Backend: rec.Backend, RecordedAt: at}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("cfprovider: open needsresize journal %s: %w", path, err)
	}
	r.file = f
	if dups {
		if err := r.rewriteLocked(); err != nil {
			logger.Warnf("needsresize journal %s: compaction of duplicates failed: %v", path, err)
		}
	}
	return nil
}

func (r *needsResizeRegistry) Record(key string, declared, backend int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[key]; ok && e.Declared == declared && e.Backend == backend {
		// Та же сигнатура — строка на диске уже есть (идемпотентный Record,
		// задача 5.1: повтор FETCH того же пути не дублирует строку);
		// в памяти освежается только срок записи.
		e.RecordedAt = r.now()
		r.entries[key] = e
		return
	}
	e := needsResizeEntry{Declared: declared, Backend: backend, RecordedAt: r.now()}
	r.entries[key] = e
	if err := r.appendLocked(needsResizeLine{Key: key, Declared: declared, Backend: backend, RecordedAtNs: e.RecordedAt.UnixNano()}); err != nil {
		logger.Warnf("needsresize %s: append: %v", key, err)
	}
}

// Pending возвращает незакоммиченную запись; устаревшая запись удаляется
// (ленивое истечение — с переписыванием файла, задача 5.1).
func (r *needsResizeRegistry) Pending(key string) (needsResizeEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok {
		return needsResizeEntry{}, false
	}
	if r.now().Sub(e.RecordedAt) > r.ttl {
		delete(r.entries, key)
		delete(r.disk, key)
		if err := r.rewriteLocked(); err != nil {
			logger.Warnf("needsresize %s: rewrite after expiry: %v", key, err)
		}
		return needsResizeEntry{}, false
	}
	return e, true
}

// Commit снимает запись с учёта (файл переписывается без записи —
// tmp+rename под мьютексом реестра, задача 5.1/D6).
func (r *needsResizeRegistry) Commit(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.entries[key]; !ok && r.file == nil {
		return
	}
	delete(r.entries, key)
	delete(r.disk, key)
	if err := r.rewriteLocked(); err != nil {
		logger.Warnf("needsresize %s: rewrite after commit: %v", key, err)
	}
}

// Close закрывает дескриптор файла регистра (записи на диске сохраняются —
// тест «запись переживает закрытие и новый attachFile»).
func (r *needsResizeRegistry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return
	}
	if err := r.file.Close(); err != nil {
		logger.Warnf("needsresize journal %s: close: %v", r.path, err)
	}
	r.file = nil
}

// appendLocked дописывает строку записи (mu держится вызывающим). Файл не
// подключён — поведение в памяти (no-op). Повтор с той же сигнатурой
// (declared/backend) строку не добавляет — то же правило, что у ops.journal
// (change fix-cfapi-replay-idempotency, задачи 1.1 и 5.1).
func (r *needsResizeRegistry) appendLocked(rec needsResizeLine) error {
	if r.file == nil {
		return nil
	}
	if prev, ok := r.disk[rec.Key]; ok && prev.Declared == rec.Declared && prev.Backend == rec.Backend {
		return nil
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("cfprovider: marshal needsresize record: %w", err)
	}
	if _, err := r.file.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("cfprovider: append needsresize journal %s: %w", r.path, err)
	}
	r.disk[rec.Key] = rec
	return nil
}

// rewriteLocked переписывает файл регистра по состоянию памяти (tmp+rename;
// mu держится вызывающим): коммит, ленивое истечение, схлопывание дублей.
// Хендл закрывается до rename и открывается заново после (Windows: открытый
// хендл блокирует rename) — как rewriteLocked у ops.journal.
func (r *needsResizeRegistry) rewriteLocked() error {
	if r.file == nil || r.path == "" {
		return nil
	}
	var buf strings.Builder
	for key, e := range r.entries {
		b, err := json.Marshal(needsResizeLine{Key: key, Declared: e.Declared, Backend: e.Backend, RecordedAtNs: e.RecordedAt.UnixNano()})
		if err != nil {
			return fmt.Errorf("cfprovider: marshal needsresize record: %w", err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := r.file.Close(); err != nil {
		logger.Warnf("needsresize journal %s: close for rewrite: %v", r.path, err)
	}
	r.file = nil
	reopen := func() {
		f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			logger.Warnf("needsresize journal %s: reopen after failed rewrite: %v (appendLocked will retry)", r.path, err)
			return
		}
		r.file = f
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(buf.String()), 0o644); err != nil {
		reopen()
		return fmt.Errorf("cfprovider: rewrite needsresize journal %s: %w", r.path, err)
	}
	if err := os.Rename(tmp, r.path); err != nil {
		_ = os.Remove(tmp)
		reopen()
		return fmt.Errorf("cfprovider: rename needsresize journal %s: %w", r.path, err)
	}
	disk := make(map[string]needsResizeLine, len(r.entries))
	for key, e := range r.entries {
		disk[key] = needsResizeLine{Key: key, Declared: e.Declared, Backend: e.Backend, RecordedAtNs: e.RecordedAt.UnixNano()}
	}
	r.disk = disk
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("cfprovider: reopen needsresize journal %s: %w", r.path, err)
	}
	r.file = f
	return nil
}
