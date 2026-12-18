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
	"os"
	"strings"
	"testing"
	"time"
)

// mutate_test_job_number: 11
func brokenCliMark(ino uint64, path string) BrokenMark {
	return BrokenMark{
		Ino:    ino,
		Path:   path,
		Reason: BrokenReasonObjectMissing,
		Since:  time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC),
		Detail: `object "chunks/0/0/1_0_4096" not found (status 404)`,
	}
}

// TestBrokenReportListsMarks — отчёт всех меток: заголовок и строки в порядке
// путей; без журнала — ноль меток, файл не создан.
func TestBrokenReportListsMarks(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := reg.Mark(brokenCliMark(2, "/b/Second.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if _, err := reg.Mark(brokenCliMark(1, "/a/First.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	reg.Close()

	r, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	var out bytes.Buffer
	code, err := RunBrokenReport(r, "", &out)
	if err != nil || code != 0 {
		t.Fatalf("RunBrokenReport = %d, %v; want 0, nil", code, err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("строк = %d (%v), ожидается 3", len(lines), lines)
	}
	if lines[0] != "broken placeholders: 2" {
		t.Fatalf("заголовок = %q, want %q", lines[0], "broken placeholders: 2")
	}
	if !strings.HasPrefix(lines[1], "inode 1 since 2026-12-18T10:00:00Z reason=chunks-missing path=/a/First.mov") {
		t.Fatalf("строка 1 = %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "inode 2 since 2026-12-18T10:00:00Z reason=chunks-missing path=/b/Second.mov") {
		t.Fatalf("строка 2 = %q", lines[2])
	}

	// без журнала: ноль меток, файл не создаётся
	empty := t.TempDir()
	re, err := LoadBrokenRegistry(empty)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry(empty): %v", err)
	}
	var out2 bytes.Buffer
	if code, err := RunBrokenReport(re, "", &out2); err != nil || code != 0 {
		t.Fatalf("RunBrokenReport(empty) = %d, %v", code, err)
	}
	if strings.TrimSpace(out2.String()) != "broken placeholders: 0" {
		t.Fatalf("вывод = %q, want %q", out2.String(), "broken placeholders: 0")
	}
	if _, err := os.Stat(BrokenJournalPath(empty)); !os.IsNotExist(err) {
		t.Fatalf("отчёт создал файл журнала: err = %v", err)
	}
}

// TestBrokenReportSinglePath — состояние одного пути: сопоставление без
// учёта регистра; без метки — broken=no.
func TestBrokenReportSinglePath(t *testing.T) {
	dir := t.TempDir()
	reg, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := reg.Mark(brokenCliMark(7, "/dir/Take_005.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	reg.Close()

	r, err := LoadBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	var out bytes.Buffer
	if code, err := RunBrokenReport(r, "/DIR/take_005.MOV", &out); err != nil || code != 0 {
		t.Fatalf("RunBrokenReport = %d, %v", code, err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "path=/DIR/take_005.MOV broken=yes inode=7 since=2026-12-18T10:00:00Z reason=chunks-missing") {
		t.Fatalf("вывод = %q", got)
	}

	var out2 bytes.Buffer
	if code, err := RunBrokenReport(r, "/dir/other.mov", &out2); err != nil || code != 0 {
		t.Fatalf("RunBrokenReport(2) = %d, %v", code, err)
	}
	if strings.TrimSpace(out2.String()) != "path=/dir/other.mov broken=no" {
		t.Fatalf("вывод = %q, want broken=no", out2.String())
	}
}

// TestBrokenClearPathAndAll — снятие метки пути и всех меток: числа снятых,
// повторные запуски — ноль, реестр serve после Sync метку не видит.
func TestBrokenClearPathAndAll(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	defer w.Close()
	if _, err := w.Mark(brokenCliMark(1, "/one.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if _, err := w.Mark(brokenCliMark(2, "/two.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}

	// serve-реестр держит журнал открытым: CLI пишет надгробие своим реестром
	serve, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(serve): %v", err)
	}
	defer serve.Close()

	var out bytes.Buffer
	if code, err := RunBrokenClear(w, "/ONE.mov", &out); err != nil || code != 0 {
		t.Fatalf("RunBrokenClear(path) = %d, %v", code, err)
	}
	if strings.TrimSpace(out.String()) != "cleared path=/ONE.mov marks=1" {
		t.Fatalf("вывод = %q, want cleared path=/ONE.mov marks=1", out.String())
	}
	out.Reset()
	if code, err := RunBrokenClear(w, "/one.mov", &out); err != nil || code != 0 {
		t.Fatalf("RunBrokenClear(again) = %d, %v", code, err)
	}
	if strings.TrimSpace(out.String()) != "cleared path=/one.mov marks=0" {
		t.Fatalf("вывод = %q, want marks=0", out.String())
	}

	out.Reset()
	if code, err := RunBrokenClear(w, "", &out); err != nil || code != 0 {
		t.Fatalf("RunBrokenClear(all) = %d, %v", code, err)
	}
	if strings.TrimSpace(out.String()) != "cleared all marks=1" {
		t.Fatalf("вывод = %q, want cleared all marks=1", out.String())
	}
	out.Reset()
	if code, err := RunBrokenClear(w, "", &out); err != nil || code != 0 {
		t.Fatalf("RunBrokenClear(all, again) = %d, %v", code, err)
	}
	if strings.TrimSpace(out.String()) != "cleared all marks=0" {
		t.Fatalf("вывод = %q, want marks=0", out.String())
	}

	// реестр serve после Sync метки не видит
	serve.syncEvery = 0
	if err := serve.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue: %v", err)
	}
	if serve.Len() != 0 {
		t.Fatalf("реестр serve видит %d меток после снятия", serve.Len())
	}
}

// TestBrokenStatusLine — значение строки Broken команды status: метка, нет
// метки, незаданный каталог состояния.
func TestBrokenStatusLine(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := w.Mark(brokenCliMark(9, "/status.mov")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	w.Close()

	if got := BrokenStatusLine(dir, "/STATUS.MOV"); got != "chunks missing (since 2026-12-18T10:00:00Z)" {
		t.Fatalf("BrokenStatusLine(метка) = %q", got)
	}
	if got := BrokenStatusLine(dir, "/other.mov"); got != "no" {
		t.Fatalf("BrokenStatusLine(без метки) = %q", got)
	}
	if got := BrokenStatusLine("", "/status.mov"); got != "n/a (pass --state-dir or --volume-name to look up)" {
		t.Fatalf("BrokenStatusLine(пустой state-dir) = %q", got)
	}
	// ошибка чтения журнала меток: broken.journal — каталог (Open падает)
	brokenDir := t.TempDir()
	if err := os.MkdirAll(BrokenJournalPath(brokenDir), 0o755); err != nil {
		t.Fatalf("mkdir broken.journal: %v", err)
	}
	if got := BrokenStatusLine(brokenDir, "/status.mov"); got != "n/a (broken registry unavailable)" {
		t.Fatalf("BrokenStatusLine(ошибка чтения журнала) = %q", got)
	}
}

// TestBrokenStatusLineStaleInode — сверка по inode в строке Broken (время
// жизни метки, финальное интеграционное ревью D13): метка пути с ИНЫМ
// inode, чем у записи индекса (файл удалён и создан заново), не показывается
// («no») до снятия метки prune'ом; совпадающий inode — прежний ответ;
// без журнала индекса — прежний ответ (устаревание не доказано).
func TestBrokenStatusLineStaleInode(t *testing.T) {
	dir := t.TempDir()
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	if _, err := w.Mark(brokenCliMark(7, "/f.bin")); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	w.Close()

	// индекс знает путь с другим inode — метка устарела
	ix, err := NewIndex(dir)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	if err := ix.Put(8, "/f.bin"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	ix.Close()
	if got := BrokenStatusLine(dir, "/f.bin"); got != "no" {
		t.Fatalf("BrokenStatusLine(чужой inode) = %q, want \"no\"", got)
	}

	// совпадающий inode — метка пути видна
	ix2, err := NewIndex(dir)
	if err != nil {
		t.Fatalf("NewIndex(2): %v", err)
	}
	if err := ix2.Put(7, "/f.bin"); err != nil {
		t.Fatalf("Put(2): %v", err)
	}
	ix2.Close()
	if got := BrokenStatusLine(dir, "/f.bin"); got != "chunks missing (since 2026-12-18T10:00:00Z)" {
		t.Fatalf("BrokenStatusLine(тот же inode) = %q", got)
	}
}
