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

// Юнит-тесты регистра needsResize (change cfapi-fetch-hydration-commitment,
// задача 2.2): Record/Pending, Commit удаляет, TTL удаляет лениво,
// перезапись обновляет. Часы — подменные (поле now). Постоянство в файле
// needsresize.journal и гвард по восстановленной записи — change
// fix-cfapi-replay-idempotency (задачи 5.1/5.3).
package cfprovider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mutate_test_job_number: 23

// TestNeedsResizeRegistryRecordPending — запись появляется у того же ключа
// и несёт оба размера.
func TestNeedsResizeRegistryRecordPending(t *testing.T) {
	r := newNeedsResizeRegistry(needsResizeTTL)
	r.Record("/a.txt", 4, 18)
	e, ok := r.Pending("/a.txt")
	if !ok {
		t.Fatal("запись не найдена по ключу /a.txt")
	}
	if e.Declared != 4 || e.Backend != 18 {
		t.Errorf("запись = (%d, %d), ожидается (4, 18)", e.Declared, e.Backend)
	}
	if _, ok := r.Pending("/b.txt"); ok {
		t.Error("чужой ключ вернул запись")
	}
}

// TestNeedsResizeRegistryCommitRemoves — Commit удаляет запись: гвард после
// коммита регистрацию не видит.
func TestNeedsResizeRegistryCommitRemoves(t *testing.T) {
	r := newNeedsResizeRegistry(needsResizeTTL)
	r.Record("/a.txt", 4, 18)
	r.Commit("/a.txt")
	if _, ok := r.Pending("/a.txt"); ok {
		t.Error("запись осталась после Commit")
	}
	// Commit неизвестного ключа — no-op без паники.
	r.Commit("/missing.txt")
}

// TestNeedsResizeRegistryTTLExpires — запись старше TTL считается
// отсутствующей и удаляется лениво (спека «Устаревшая запись регистра»).
func TestNeedsResizeRegistryTTLExpires(t *testing.T) {
	r := newNeedsResizeRegistry(time.Hour)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	r.Record("/a.txt", 4, 18)

	now = now.Add(time.Hour) // ровно TTL — ещё жива
	if _, ok := r.Pending("/a.txt"); !ok {
		t.Error("запись удалена раньше TTL")
	}
	now = now.Add(time.Second) // TTL + 1 c — истекла
	if _, ok := r.Pending("/a.txt"); ok {
		t.Error("устаревшая запись не удалена")
	}
	if _, ok := r.Pending("/a.txt"); ok {
		t.Error("устаревшая запись не удалена из карты")
	}
}

// TestNeedsResizeRegistryOverwrite — повторный Record того же ключа
// обновляет размеры и время записи (повторный FETCH до коммита).
func TestNeedsResizeRegistryOverwrite(t *testing.T) {
	r := newNeedsResizeRegistry(time.Hour)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	r.Record("/a.txt", 4, 18)

	first := now
	now = now.Add(5 * time.Minute)
	r.Record("/a.txt", 4, 20)
	e, ok := r.Pending("/a.txt")
	if !ok {
		t.Fatal("запись потеряна после перезаписи")
	}
	if e.Backend != 20 {
		t.Errorf("Backend = %d, ожидается 20 (перезапись обновила размер)", e.Backend)
	}
	if !e.RecordedAt.After(first) {
		t.Errorf("RecordedAt = %v, ожидается обновлённый (%v)", e.RecordedAt, first)
	}
}

// --- change fix-cfapi-replay-idempotency: постоянство регистра (задача 5.1),
// --- гвард размера по восстановленной записи (задача 5.3) ---

// TestNeedsResizePersistedAcrossRestart — задача 5.1 (сценарии «Рестарт в
// окне гидрации», «Коммит и срок»): запись переживает закрытие и новый
// attachFile; просроченная запись при загрузке отбрасывается; коммит
// переписывает файл без записи.
func TestNeedsResizePersistedAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, needsResizeJournalName)

	r1 := newNeedsResizeRegistry(needsResizeTTL)
	if err := r1.attachFile(file); err != nil {
		t.Fatalf("attachFile: %v", err)
	}
	r1.Record("/a.txt", 4, 18)
	r1.Record("/b.txt", 2, 9)
	r1.Close()

	// Новый реестр с тем же файлом — записи восстановлены.
	r2 := newNeedsResizeRegistry(needsResizeTTL)
	if err := r2.attachFile(file); err != nil {
		t.Fatalf("attachFile (restart): %v", err)
	}
	defer r2.Close()
	e, ok := r2.Pending("/a.txt")
	if !ok {
		t.Fatal("запись /a.txt не пережила закрытие и новый attachFile")
	}
	if e.Declared != 4 || e.Backend != 18 {
		t.Errorf("запись = (%d, %d), ожидается (4, 18)", e.Declared, e.Backend)
	}
	if _, ok := r2.Pending("/b.txt"); !ok {
		t.Error("запись /b.txt потеряна при загрузке")
	}

	// Коммит переписывает файл без записи (tmp+rename): строка удалена.
	r2.Commit("/a.txt")
	if _, ok := r2.Pending("/a.txt"); ok {
		t.Error("запись осталась после Commit")
	}
	if b, err := os.ReadFile(file); err != nil {
		t.Fatalf("read file: %v", err)
	} else if strings.Contains(string(b), `"key":"/a.txt"`) {
		t.Errorf("строка коммитированной записи осталась в файле: %q", string(b))
	}

	// Просроченная запись при загрузке отбрасывается (спека «Коммит и срок»).
	r3 := newNeedsResizeRegistry(needsResizeTTL)
	now := time.Unix(1700000000, 0)
	r3.now = func() time.Time { return now }
	if err := r3.attachFile(file); err != nil {
		t.Fatalf("attachFile (expired): %v", err)
	}
	defer r3.Close()
	r3.Record("/c.txt", 1, 5)
	r3.Close()
	r4 := newNeedsResizeRegistry(needsResizeTTL)
	now = now.Add(needsResizeTTL + time.Second)
	r4.now = func() time.Time { return now }
	if err := r4.attachFile(file); err != nil {
		t.Fatalf("attachFile (after TTL): %v", err)
	}
	defer r4.Close()
	if _, ok := r4.Pending("/c.txt"); ok {
		t.Error("просроченная запись загружена в регистр")
	}
	if _, ok := r4.Pending("/b.txt"); !ok {
		t.Error("свежая запись /b.txt потеряна при загрузке с истёкшей")
	}
}

// TestNeedsResizeFileRecordIdempotent — задача 5.1 (сценарий «Повторная
// регистрация»): N регистраций одного пути с теми же размерами дают в файле
// одну строку; смена сигнатуры строку дописывает.
func TestNeedsResizeFileRecordIdempotent(t *testing.T) {
	file := filepath.Join(t.TempDir(), needsResizeJournalName)
	r := newNeedsResizeRegistry(needsResizeTTL)
	if err := r.attachFile(file); err != nil {
		t.Fatalf("attachFile: %v", err)
	}
	defer r.Close()
	for i := 0; i < 5; i++ {
		r.Record("/dup.txt", 4, 18)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"key":"/dup.txt"`) || !strings.Contains(lines[0], `"declared":4`) || !strings.Contains(lines[0], `"backend":18`) {
		t.Fatalf("файл = %q, ожидается одна строка {key:/dup.txt, declared:4, backend:18}", string(b))
	}
	// Иная сигнатура — строка дописывается (повтор FETCH с новым S_b).
	r.Record("/dup.txt", 4, 20)
	b, err = os.ReadFile(file)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if n := strings.Count(string(b), "\n"); n != 2 {
		t.Errorf("строк в файле = %d, ожидается 2 (новая сигнатура)", n)
	}
	if _, ok := r.Pending("/dup.txt"); !ok {
		t.Error("запись потеряна")
	}
}

// TestUploadSizeGuardAfterRestart — задача 5.3 (сценарий «Рестарт в окне
// гидрации»): гвард «Гвард размера перед выгрузкой» действует по
// восстановленной из файла записи — тело не читается и не выгружается,
// запись backend не меняется, маркер upload-guard-refused
// reason=hydration-echo.
func TestUploadSizeGuardAfterRestart(t *testing.T) {
	regFile := filepath.Join(t.TempDir(), needsResizeJournalName)

	// Этап 1: FETCH-гидрация зарегистрирована, реестр закрыт (рестарт).
	p1, _, _, _, _, _, _, _ := newJournalTestProvider(t)
	if err := p1.needsResize.attachFile(regFile); err != nil {
		t.Fatalf("attachFile: %v", err)
	}
	p1.needsResize.Record("/g.bin", 4, 18)
	p1.needsResize.Close()

	// Этап 2: новый провайдер с тем же файлом — гвард по восстановленной
	// записи отказывает эхо-выгрузке.
	hook := &logCapture{}
	logger.AddHook(hook)
	p, backend, _, fstore, _, j, log, _ := newJournalTestProvider(t)
	if err := p.needsResize.attachFile(regFile); err != nil {
		t.Fatalf("attachFile (restart): %v", err)
	}
	defer p.needsResize.Close() // дескриптор файла до очистки TempDir
	if _, ok := p.needsResize.Pending("/g.bin"); !ok {
		t.Fatal("запись регистра не восстановлена из файла")
	}
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "g.bin", Inode: 7, Size: 18, MtimeSec: 1700000100, MtimeNsec: 0}},
	}}
	backend.mu.Lock()
	backend.files["/g.bin"] = patternBytes(18)
	backend.inodes["/g.bin"] = 7
	backend.mu.Unlock()
	local := filepath.Join(p.root, "g.bin")
	if err := os.WriteFile(local, patternBytes(4), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/g.bin", local: local, key: "/g.bin"}); err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (гвард снимает задачу)", err)
	}
	if len(log.snapshot()) != 0 {
		t.Errorf("тело читалось/выгружалось: %v", log.snapshot())
	}
	if n := backend.creates + backend.opens; n != 0 {
		t.Errorf("Create/OpenWrite вызваны: %d, ожидается 0 (запись backend не меняется)", n)
	}
	if got := len(backend.content("/g.bin")); got != 18 {
		t.Errorf("размер записи backend = %d, ожидается 18 (не тронута)", got)
	}
	if c := hook.count("upload-guard-refused reason=hydration-echo"); c != 1 {
		t.Errorf("маркеров upload-guard-refused reason=hydration-echo = %d, ожидается 1", c)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван при отказе фактов: %d, ожидается 0", n)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0 (намерение снято)", got)
	}
}
