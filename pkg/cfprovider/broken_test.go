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

package cfprovider

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// mutate_test_job_number: 10
func brokenTestMark(ino uint64, path string) BrokenMark {
	return BrokenMark{
		Ino:    ino,
		Path:   path,
		Reason: BrokenReasonObjectMissing,
		Since:  time.Now(),
		Detail: `object "chunks/0/0/1_0_4096" not found (status 404)`,
	}
}

// Метка переживает переоткрытие реестра; снятие любым способом — тоже.
func TestBrokenRegistryPersistence(t *testing.T) {
	dir := t.TempDir()
	a, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	mark := brokenTestMark(7, "/a/Take_001.mov")
	added, err := a.Mark(mark)
	if err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if !added {
		t.Fatal("first Mark must report added=true")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	b, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer b.Close()
	got, ok := b.LookupIno(7)
	if !ok {
		t.Fatal("mark lost after reopen")
	}
	if got.Ino != mark.Ino || got.Path != mark.Path || got.Reason != mark.Reason || !got.Since.Equal(mark.Since) {
		t.Fatalf("mark fields changed: %+v vs %+v", got, mark)
	}
	got, ok = b.LookupPath("/A/TAKE_001.mov")
	if !ok {
		t.Fatal("LookupPath is case-insensitive required")
	}
	if got.Ino != mark.Ino {
		t.Fatalf("LookupPath ino = %d, want %d", got.Ino, mark.Ino)
	}

	// ClearIno → после переоткрытия метки нет
	if cleared, err := b.ClearIno(7); err != nil || !cleared {
		t.Fatalf("ClearIno = %v, %v", cleared, err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer c.Close()
	if _, ok := c.LookupIno(7); ok {
		t.Fatal("ClearIno must survive reopen")
	}
}

// Снятие по пути без учёта регистра и ClearAll; no-op не пишет в журнал.
func TestBrokenRegistryClearPathClearAll(t *testing.T) {
	dir := t.TempDir()
	r, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	defer r.Close()

	// no-op при пустом реестре: строк в журнал не пишется (файл создан
	// самим открытием реестра на append)
	if cleared, err := r.ClearPath("/none.mov"); err != nil || cleared {
		t.Fatalf("ClearPath on empty = %v, %v; want false, nil", cleared, err)
	}
	if data, err := os.ReadFile(BrokenJournalPath(dir)); err != nil || len(data) != 0 {
		t.Fatalf("no-op clear must not write to the journal, data=%q err=%v", data, err)
	}

	if _, err := r.Mark(brokenTestMark(1, "/dir/One.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if _, err := r.Mark(brokenTestMark(2, "/dir/Two.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	cleared, err := r.ClearPath("/DIR/one.MOV")
	if err != nil || !cleared {
		t.Fatalf("ClearPath (case-insensitive) = %v, %v", cleared, err)
	}
	if _, ok := r.LookupIno(1); ok {
		t.Fatal("ClearPath must remove the mark")
	}
	if _, ok := r.LookupIno(2); !ok {
		t.Fatal("ClearPath must keep the other mark")
	}
	if cleared, err := r.ClearPath("/dir/one.mov"); err != nil || cleared {
		t.Fatalf("repeated ClearPath = %v, %v; want false, nil", cleared, err)
	}

	n, err := r.ClearAll()
	if err != nil {
		t.Fatalf("ClearAll: %v", err)
	}
	if n != 1 {
		t.Fatalf("ClearAll removed %d, want 1", n)
	}
	if r.Len() != 0 {
		t.Fatal("ClearAll must empty the registry")
	}
	n, err = r.ClearAll()
	if err != nil || n != 0 {
		t.Fatalf("repeated ClearAll = %d, %v; want 0, nil", n, err)
	}
}

// Обрезанная последняя строка пропускается с Warn, прочие метки загружены.
func TestBrokenRegistrySkipsTruncatedLine(t *testing.T) {
	dir := t.TempDir()
	full := brokenTestMark(11, "/a/Full.mov")
	line, err := json.Marshal(brokenRecord{BrokenMark: full})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	content := string(line) + "\n" + `{"ino":99,"pat`
	if err := os.WriteFile(BrokenJournalPath(dir), []byte(content), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	hook := &logCapture{}
	logger.AddHook(hook)
	r, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	if got := hook.count("incomplete"); got == 0 {
		t.Fatal("truncated tail must be logged as a warning")
	}
	if r.Len() != 1 {
		t.Fatalf("Len = %d, want 1 (only the valid mark)", r.Len())
	}
	if _, ok := r.LookupIno(11); !ok {
		t.Fatal("valid mark must be loaded")
	}
	if _, ok := r.LookupIno(99); ok {
		t.Fatal("truncated record must not load")
	}
}

// Сироты (inode нет среди живых) сняты надгробиями, живые остались.
func TestBrokenRegistryPrunesOrphans(t *testing.T) {
	dir := t.TempDir()
	r, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := r.Mark(brokenTestMark(1, "/alive.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if _, err := r.Mark(brokenTestMark(2, "/dead.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	n, err := r.Prune(func(ino uint64) bool { return ino == 1 })
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n != 1 {
		t.Fatalf("Prune removed %d, want 1", n)
	}
	if _, ok := r.LookupIno(1); !ok {
		t.Fatal("alive mark must survive Prune")
	}
	if _, ok := r.LookupIno(2); ok {
		t.Fatal("orphan mark must be pruned")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// надгробие переживает переоткрытие
	r2, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer r2.Close()
	if _, ok := r2.LookupIno(2); ok {
		t.Fatal("pruned mark must stay pruned after reopen")
	}
	if _, ok := r2.LookupIno(1); !ok {
		t.Fatal("alive mark must survive reopen")
	}
}

// Снятие метки другим процессом подхватывается Sync'ом живого реестра.
func TestBrokenRegistrySyncPicksUpExternalClear(t *testing.T) {
	dir := t.TempDir()
	a, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry A: %v", err)
	}
	defer a.Close()
	if _, err := a.Mark(brokenTestMark(5, "/shared.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}

	b, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry B: %v", err)
	}
	defer b.Close()
	if cleared, err := b.ClearPath("/shared.mov"); err != nil || !cleared {
		t.Fatalf("B ClearPath = %v, %v", cleared, err)
	}

	if _, ok := a.LookupIno(5); !ok {
		t.Fatal("A must still hold the mark before Sync")
	}
	a.syncEvery = 0 // SyncIfDue без ограничений частоты
	if err := a.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue: %v", err)
	}
	if _, ok := a.LookupIno(5); ok {
		t.Fatal("A must pick up the external clear via Sync")
	}
}

// LoadBrokenRegistry видит метку (чтение из другого процесса).
func TestBrokenRegistryReadOnlyLoad(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	mark := brokenTestMark(9, "/report.mov")
	if _, err := w.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	w.Close()

	r, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	got, ok := r.LookupIno(9)
	if !ok {
		t.Fatal("read-only registry must see the mark")
	}
	if got.Path != mark.Path || !got.Since.Equal(mark.Since) {
		t.Fatalf("mark fields changed: %+v vs %+v", got, mark)
	}
	if got2, ok := r.LookupPath("/Report.MOV"); !ok || got2.Ino != 9 {
		t.Fatal("read-only LookupPath must match case-insensitively")
	}
}

// Реестр только для чтения отвергает любые записи и не меняет файл.
func TestBrokenRegistryReadOnlyRejectsWrites(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := w.Mark(brokenTestMark(3, "/locked.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	jPath := BrokenJournalPath(dir)
	before, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}

	r, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	if _, err := r.Mark(brokenTestMark(4, "/new.mov")); err != ErrBrokenReadOnly {
		t.Fatalf("Mark err = %v, want ErrBrokenReadOnly", err)
	}
	if _, err := r.ClearIno(3); err != ErrBrokenReadOnly {
		t.Fatalf("ClearIno err = %v, want ErrBrokenReadOnly", err)
	}
	if _, err := r.ClearPath("/locked.mov"); err != ErrBrokenReadOnly {
		t.Fatalf("ClearPath err = %v, want ErrBrokenReadOnly", err)
	}
	if _, err := r.ClearAll(); err != ErrBrokenReadOnly {
		t.Fatalf("ClearAll err = %v, want ErrBrokenReadOnly", err)
	}
	if _, err := r.Prune(func(uint64) bool { return false }); err != ErrBrokenReadOnly {
		t.Fatalf("Prune err = %v, want ErrBrokenReadOnly", err)
	}

	after, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatalf("reread journal: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("read-only registry must not touch the journal:\nbefore=%q\nafter=%q", strings.TrimSpace(string(before)), strings.TrimSpace(string(after)))
	}
	if r.Len() != 1 {
		t.Fatalf("Len = %d, want 1", r.Len())
	}
}

// TestBrokenRegistryTruncatedTailThenMark — обрыв хвоста при крахе: огрызок
// закрывается при открытии на append, первая запись не склеивается с ним,
// Sync не перечитывает и не логирует хвост повторно.
func TestBrokenRegistryTruncatedTailThenMark(t *testing.T) {
	dir := t.TempDir()
	full := brokenTestMark(1, "/before-crash.mov")
	line, err := json.Marshal(brokenRecord{BrokenMark: full})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(BrokenJournalPath(dir), append(line, '\n'), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	// крах на середине следующей записи: огрызок без '\n'
	f, err := os.OpenFile(BrokenJournalPath(dir), os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := f.WriteString(`{"ino":99,"pat`); err != nil {
		t.Fatalf("write tail: %v", err)
	}
	f.Close()

	hook := &logCapture{}
	logger.AddHook(hook)
	r, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if n := hook.count("broken journal"); n != 1 {
		t.Fatalf("Warn об обрыве хвоста = %d, ожидается 1 (только при загрузке)", n)
	}
	if _, err := r.Mark(brokenTestMark(2, "/after-crash.mov")); err != nil {
		t.Fatalf("Mark after tail: %v", err)
	}
	// Sync по уже применённому хвосту — без повторных Warn (SyncIfDue
	// вызывается на каждом FETCH_DATA)
	r.syncEvery = 0
	if err := r.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue: %v", err)
	}
	if n := hook.count("broken journal"); n != 1 {
		t.Fatalf("Sync перечитал оборванный хвост: Warn = %d, ожидается 1", n)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// reopen: обе метки на месте, огрызок не склеился со следующей строкой
	r2, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer r2.Close()
	if _, ok := r2.LookupIno(1); !ok {
		t.Fatal("метка до краха потеряна")
	}
	got, ok := r2.LookupIno(2)
	if !ok {
		t.Fatal("метка, дописанная после обрыва, потеряна (склеилась с огрызком)")
	}
	if got.Path != "/after-crash.mov" {
		t.Fatalf("Path = %q, want %q", got.Path, "/after-crash.mov")
	}
}
