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
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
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

// TestBrokenRegistrySyncErrStickyBetweenDue — липкая ошибка чтения журнала:
// SyncIfDue возвращает её на каждом вызове между due (fail-closed держится
// без повторных чтений — частота serve не меняется), успешное чтение
// прироста сбрасывает. Ошибка чтения — диапазонная блокировка файла
// (LockFileEx): Stat проходит, чтение падает.
func TestBrokenRegistrySyncErrStickyBetweenDue(t *testing.T) {
	dir := t.TempDir()
	jPath := BrokenJournalPath(dir)
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := w.Mark(brokenTestMark(41, "/sticky/a.bin")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reg, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	defer reg.Close()
	reg.syncEvery = time.Hour // между due — час: липкость проверяется без ожиданий

	// другой процесс дописывает метку; чтение прироста блокируется
	next := brokenTestMark(42, "/sticky/b.bin")
	line, err := json.Marshal(brokenRecord{BrokenMark: next})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	aw, err := os.OpenFile(jPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := aw.Write(append(line, '\n')); err != nil {
		t.Fatalf("append mark: %v", err)
	}
	if err := aw.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(jPath),
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("create lock handle: %v", err)
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 0, 1, &ol); err != nil {
		t.Fatalf("lock journal: %v", err)
	}

	// первый вызов — due: свежая ошибка чтения
	if err := reg.SyncIfDue(); err == nil {
		t.Fatal("ошибка чтения заблокированного журнала не возвращена на due-вызове")
	}
	// между due: каждый вызов возвращает липкую ошибку, чтение не повторяется
	for i := 0; i < 3; i++ {
		if err := reg.SyncIfDue(); err == nil {
			t.Fatalf("вызов %d: липкая ошибка потеряна — fail-closed не держится между due", i)
		}
	}
	if _, ok := reg.LookupIno(42); ok {
		t.Fatal("метка применена, хотя чтение журнала падало")
	}

	// снятие блокировки: успешное чтение прироста сбрасывает липкую ошибку
	if err := windows.UnlockFileEx(h, 0, 0, 1, &ol); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("close lock handle: %v", err)
	}
	if err := reg.Sync(); err != nil {
		t.Fatalf("Sync после снятия блокировки: %v", err)
	}
	// !due (syncEvery = 1h): липкая ошибка обязана быть сброшенной
	if err := reg.SyncIfDue(); err != nil {
		t.Fatalf("липкая ошибка не сброшена успешным чтением: %v", err)
	}
	if _, ok := reg.LookupIno(42); !ok {
		t.Fatal("метка не подхвачена успешным Sync")
	}
	if _, ok := reg.LookupIno(41); !ok {
		t.Fatal("исходная метка потеряна")
	}
}

// TestBrokenRegistryReadOnlySyncKeepsJournalAndPicksUp — read-only реестр
// (LoadBrokenRegistry) не меняет файл журнала ни одним чтением (Sync/SyncIfDue,
// включая оборванный хвост), но подхватывает записи другого процесса:
// дописанная метка начинает блокировать (Blocked), надгробие снимает блок.
// Точка вызова — Blocked CLI-дегидратации (cmd/clouddrive.go, design.md D8).
func TestBrokenRegistryReadOnlySyncKeepsJournalAndPicksUp(t *testing.T) {
	dir := t.TempDir()
	jPath := BrokenJournalPath(dir)
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := w.Mark(brokenTestMark(21, "/live/a.bin")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reg, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	reg.syncEvery = 0 // SyncIfDue без ограничений частоты (brokenSyncInterval не ждать)

	read := func() []byte {
		t.Helper()
		data, err := os.ReadFile(jPath)
		if err != nil {
			t.Fatalf("read journal: %v", err)
		}
		return data
	}
	before := read()
	if err := reg.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := reg.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue: %v", err)
	}
	if after := read(); !bytes.Equal(before, after) {
		t.Fatalf("read-only Sync изменил журнал:\n%q\n%q", before, after)
	}

	// оборванный хвост от другого процесса: read-only Sync не закрывает его
	tail, err := os.OpenFile(jPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := tail.WriteString(`{"ino":98,"pat`); err != nil {
		t.Fatalf("append tail: %v", err)
	}
	tail.Close()
	mid := read()
	if err := reg.Sync(); err != nil {
		t.Fatalf("Sync(tail): %v", err)
	}
	if after := read(); !bytes.Equal(mid, after) {
		t.Fatalf("read-only Sync закрыл/изменил оборванный хвост:\n%q\n%q", mid, after)
	}

	// другой процесс открывает реестр записи (закрывает огрызок) и дописывает
	// метку; read-only реестр видит её после SyncIfDue — Blocked блокирует
	w2, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(2): %v", err)
	}
	if _, err := w2.Mark(brokenTestMark(22, "/live/b.bin")); err != nil {
		t.Fatalf("Mark(2): %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}
	if err := reg.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue(2): %v", err)
	}
	if _, blocked := reg.Blocked("/live/b.bin"); !blocked {
		t.Fatal("метка, дописанная другим процессом, не видна read-only реестру")
	}
	if _, blocked := reg.Blocked("/LIVE/A.BIN"); !blocked {
		t.Fatal("исходная метка потеряна при подхвате")
	}

	// надгробие другого процесса снимает блок
	w3, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(3): %v", err)
	}
	if cleared, err := w3.ClearPath("/live/b.bin"); err != nil || !cleared {
		t.Fatalf("ClearPath = %v, %v", cleared, err)
	}
	if err := w3.Close(); err != nil {
		t.Fatalf("Close(3): %v", err)
	}
	if err := reg.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue(3): %v", err)
	}
	if _, blocked := reg.Blocked("/live/b.bin"); blocked {
		t.Fatal("надгробие другого процесса не сняло блок")
	}
}

// TestBrokenRegistryTruncatedTailThenMark — обрыв хвоста при крахе: огрызок
// закрывается при открытии на append, первая запись не склеивается с ним,
// Sync не перечитывает и не логирует хвост повторно; независимо загруженный
// реестр видит метку, дописанную после закрытия хвоста (точка вызова закрытия
// в NewBrokenRegistry). Отдельный случай — валидная запись без '\n': не
// применяется при открытии, хвост закрывается, при независимой загрузке
// становится полной строкой.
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

	// НЕЗАВИСИМАЯ загрузка того же каталога: метка, дописанная после закрытия
	// хвоста, видна — хвост закрыт в точке вызова NewBrokenRegistry, запись
	// не склеилась с огрызком
	rLoad, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("independent load: %v", err)
	}
	if _, ok := rLoad.LookupIno(1); !ok {
		t.Fatal("метка до краха не видна независимой загрузке")
	}
	gotLoad, ok := rLoad.LookupIno(2)
	if !ok {
		t.Fatal("метка после обрыва не видна независимой загрузке (хвост не закрыт в NewBrokenRegistry — запись склеилась с огрызком)")
	}
	if gotLoad.Path != "/after-crash.mov" {
		t.Fatalf("Path = %q, want %q", gotLoad.Path, "/after-crash.mov")
	}
	if err := rLoad.Close(); err != nil {
		t.Fatalf("close read-only: %v", err)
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

	// валидная запись без '\n' (другой процесс дописал JSON, но не перевод
	// строки): при открытии не применяется, хвост закрывается, независимая
	// загрузка после закрытия видит и её, и метку, дописанную следом
	dir2 := t.TempDir()
	first := brokenTestMark(10, "/nn/first.mov")
	lineFirst, err := json.Marshal(brokenRecord{BrokenMark: first})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	tail := brokenTestMark(99, "/nn/no-newline.mov")
	lineTail, err := json.Marshal(brokenRecord{BrokenMark: tail})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	content := append(append(lineFirst, '\n'), lineTail...) // без '\n' в конце
	if err := os.WriteFile(BrokenJournalPath(dir2), content, 0o644); err != nil {
		t.Fatalf("write journal(2): %v", err)
	}
	hook2 := &logCapture{}
	logger.AddHook(hook2)
	ra, err := NewBrokenRegistry(dir2)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(2): %v", err)
	}
	if _, ok := ra.LookupIno(99); ok {
		t.Fatal("валидная запись без '\\n' применена при открытии — обрыв должен пропускаться")
	}
	if n := hook2.count("has no newline"); n != 1 {
		t.Fatalf("Warn «has no newline» = %d, ожидается 1", n)
	}
	if _, err := ra.Mark(brokenTestMark(11, "/nn/second.mov")); err != nil {
		t.Fatalf("Mark(2): %v", err)
	}
	if err := ra.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}
	rb, err := LoadBrokenRegistry(dir2)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry(2): %v", err)
	}
	defer rb.Close()
	if _, ok := rb.LookupIno(10); !ok {
		t.Fatal("метка до огрызка не видна независимой загрузке(2)")
	}
	got99, ok := rb.LookupIno(99)
	if !ok {
		t.Fatal("хвост не закрыт '\\n': валидная запись без перевода строки не стала полной строкой")
	}
	if got99.Path != "/nn/no-newline.mov" {
		t.Fatalf("Path(99) = %q, want %q", got99.Path, "/nn/no-newline.mov")
	}
	got11, ok := rb.LookupIno(11)
	if !ok {
		t.Fatal("метка после закрытия хвоста склеилась с огрызком")
	}
	if got11.Path != "/nn/second.mov" {
		t.Fatalf("Path(11) = %q, want %q", got11.Path, "/nn/second.mov")
	}
}

// TestBrokenRegistryReadyRecordAppendedInLoadWindow — окно «готовая запись
// дописана другим процессом между applyJournal и закрытием хвоста»: решение
// по флагу truncated (не по размеру) не добавляет пустую строку и не
// перескакивает чужую запись — Sync применяет её.
func TestBrokenRegistryReadyRecordAppendedInLoadWindow(t *testing.T) {
	dir := t.TempDir()
	jPath := BrokenJournalPath(dir)
	first := brokenTestMark(1, "/first.mov")
	line, err := json.Marshal(brokenRecord{BrokenMark: first})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(jPath, append(line, '\n'), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	// эмуляция окна открытия: журнал прочитан, запись другого процесса
	// дописана после чтения (она полная — с '\n')
	r := newBrokenRegistryMemory()
	r.jPath = jPath
	applied, truncated, err := r.applyJournal(0)
	if err != nil {
		t.Fatalf("applyJournal: %v", err)
	}
	if truncated {
		t.Fatal("журнал без обрыва: флаг truncated должен быть false")
	}
	foreign := `{"ino":2,"path":"/second.mov","reason":"chunks-missing","since":"2026-01-01T00:00:00Z"}` + "\n"
	f, err := os.OpenFile(jPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := f.WriteString(foreign); err != nil {
		t.Fatalf("append foreign record: %v", err)
	}
	f.Close()

	// закрытие хвоста на реальном O_APPEND-хендле: nil-хендл глотал бы мутации
	// (решение по размеру внутри closeTruncatedTail уходило бы в ветку ошибки
	// Stat). Флаг false — решение по размеру дописало бы '\n' (пустая строка)
	// и перескочило чужую запись
	tail, err := os.OpenFile(jPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal for tail check: %v", err)
	}
	got := r.closeTruncatedTail(tail, truncated, applied)
	if err := tail.Close(); err != nil {
		t.Fatalf("close tail handle: %v", err)
	}
	if got != applied {
		t.Fatalf("closeTruncatedTail = %d, want applied=%d (no skip of the foreign record)", got, applied)
	}
	r.readOff = got

	// чужая запись применяется Sync'ом
	if err := r.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, ok := r.LookupIno(2); !ok {
		t.Fatal("чужая запись перескочена закрытием хвоста (потеряна до Sync)")
	}
	data, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatalf("reread journal: %v", err)
	}
	if !bytes.HasSuffix(data, []byte(foreign)) || bytes.Contains(data, []byte("\n\n")) {
		t.Fatalf("журнал повреждён закрытием хвоста (пустая строка): %q", data)
	}
}

// TestBrokenRegistryMarkValidation — метка без inode или пути отвергается
// валидацией Mark: ничего не пишется в журнал и не попадает в память
// (загрузка отбрасывает такие строки — писать их нельзя).
func TestBrokenRegistryMarkValidation(t *testing.T) {
	dir := t.TempDir()
	r, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	defer r.Close()

	cases := []BrokenMark{
		{Ino: 0, Path: "/no-inode.mov", Reason: BrokenReasonObjectMissing, Since: time.Now()},
		{Ino: 5, Path: "", Reason: BrokenReasonObjectMissing, Since: time.Now()},
	}
	for i, m := range cases {
		added, err := r.Mark(m)
		if err == nil {
			t.Fatalf("Mark(case %d) = nil error, want validation error", i)
		}
		if added {
			t.Fatalf("Mark(case %d) reports added", i)
		}
	}
	if r.Len() != 0 {
		t.Fatalf("Len = %d, want 0 (invalid marks must not be stored)", r.Len())
	}
	if data, err := os.ReadFile(BrokenJournalPath(dir)); err != nil || len(data) != 0 {
		t.Fatalf("invalid marks written to the journal: data=%q err=%v", data, err)
	}
}
