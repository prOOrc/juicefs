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

// Тесты RunHydrate на фейковых HydrateOps (change add-fetch-worker-release-
// antihang, задача 6.3; контракты спеки clouddrive-hydrate): границы корня
// и каталог без --recursive, классификация (skip already_hydrated /
// not_placeholder), последовательные диапазоны 8 МиБ без параллельных
// диапазонов одного файла, грамматика маркеров, код выхода по неудачам,
// предел отсутствия прогресса (stall), отмена контекста между диапазонами.
package cfprovider

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHydrateFile — модель записи для fakeHydrateOps: логический размер,
// OnDiskDataSize (onDisk < 0 — не плейсхолдер, OnDisk отвечает ошибкой).
type fakeHydrateFile struct {
	size      int64
	onDisk    int64
	isDir     bool
	onDiskErr error // неот nil — OnDisk отвечает этой ошибкой (классификация)
	failOff   int64 // диапазон с этим offset отвечает ошибкой (отрицательное — нет)
}

// fakeHydrateOps — подменный HydrateOps: записи в карте, журнал диапазонов,
// детектор параллельных диапазонов одного файла, зависающий вызов Range;
// открытия — счётчик opens (в журнал не пишется), отказ открытия —
// openErr[path] (change fix-cfapi-cancel-key-aliasing).
type fakeHydrateOps struct {
	mu       sync.Mutex
	files    map[string]*fakeHydrateFile
	ranges   []string // журнал "path [off,+len)" в порядке вызовов
	active   map[string]int
	overlap  bool   // фиксация параллельных диапазонов одного файла
	hangPath string // путь, чей Range не возвращается
	hangCh   chan struct{}
	onRange  func(path string, off, length int64) // хук вызова (отмена ctx)

	opens   int                    // вызовы Open (счётчик отдельно от журнала)
	openErr map[string]error       // отказ открытия по пути
	seq     int64                  // монотонный счётчик событий (порядок open/range/close)
	opened  []*fakeHydrateOpenFile // открытые файлы в порядке вызовов Open
}

func newFakeHydrateOps() *fakeHydrateOps {
	return &fakeHydrateOps{
		files:   map[string]*fakeHydrateFile{},
		active:  map[string]int{},
		hangCh:  make(chan struct{}),
		openErr: map[string]error{},
	}
}

func (f *fakeHydrateOps) Lstat(path string) (uint32, int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.files[path]
	if !ok {
		return 0, 0, false, os.ErrNotExist
	}
	return 0, e.size, e.isDir, nil
}

func (f *fakeHydrateOps) OnDisk(path string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.files[path]
	if !ok {
		return 0, ErrNotAPlaceholder
	}
	if e.onDiskErr != nil {
		return 0, e.onDiskErr // прочая ошибка чтения состояния (не сентинел)
	}
	if e.onDisk < 0 {
		return 0, ErrNotAPlaceholder
	}
	return e.onDisk, nil
}

// fakeHydrateOpenFile — открытый для гидратации файл (HydrateFile): тело
// прежнего ops.Range без изменений (журнал ranges, хуки hang/onRange);
// счётчик закрытий — отдельным полем, в журнал ranges не пишется.
type fakeHydrateOpenFile struct {
	ops          *fakeHydrateOps
	path         string
	closes       int   // вызовы Close (счётчик отдельно от журнала)
	lastRangeSeq int64 // seq последнего вызова Range
	closedSeq    int64 // seq вызова Close (0 — не закрывался)
}

func (f *fakeHydrateOpenFile) Range(off, length int64) error {
	ops, path := f.ops, f.path
	ops.mu.Lock()
	ops.ranges = append(ops.ranges, sprintfRange(path, off, length))
	ops.active[path]++
	if ops.active[path] > 1 {
		ops.overlap = true // диапазоны одного файла выполняются параллельно
	}
	ops.seq++
	f.lastRangeSeq = ops.seq
	hang := ops.hangPath == path
	hook := ops.onRange
	ops.mu.Unlock()
	defer func() {
		ops.mu.Lock()
		ops.active[path]--
		ops.mu.Unlock()
	}()
	if hook != nil {
		hook(path, off, length)
	}
	if hang {
		<-ops.hangCh // вызов не возвращается (застрявший CfHydratePlaceholder)
	}
	ops.mu.Lock()
	e := ops.files[path]
	ops.mu.Unlock()
	if e != nil && e.failOff >= 0 && e.failOff == off {
		return errFake("fake: hydrate range failed")
	}
	return nil
}

func (f *fakeHydrateOpenFile) Close() error {
	f.ops.mu.Lock()
	defer f.ops.mu.Unlock()
	f.closes++
	f.ops.seq++
	f.closedSeq = f.ops.seq
	return nil
}

// Open — выдача файлового объекта (change fix-cfapi-cancel-key-aliasing):
// opens инкрементируется и при отказе (счётчик вызовов, не успехов).
func (f *fakeHydrateOps) Open(path string) (HydrateFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	f.seq++
	file := &fakeHydrateOpenFile{ops: f, path: path}
	if err := f.openErr[path]; err != nil {
		return nil, err
	}
	f.opened = append(f.opened, file)
	return file, nil
}

// calls — снимок журнала диапазонов.
func (f *fakeHydrateOps) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ranges...)
}

func (f *fakeHydrateOps) overlaps() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.overlap
}

// openCount — число вызовов Open (включая отказавшие).
func (f *fakeHydrateOps) openCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens
}

// openedFiles — снимок успешно открытых файлов (для проверок closes и
// порядка close после последнего Range).
func (f *fakeHydrateOps) openedFiles() []*fakeHydrateOpenFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeHydrateOpenFile(nil), f.opened...)
}

// waitHandleClosed — детерминированное ожидание завершения воркером файла:
// RunHydrate возвращается по ctx.Done() НЕ дожидаясь исполнителей, а Close —
// последнее действие runHydrateFile (все маркеры напечатаны до него),
// поэтому буфер вывода можно читать только после закрытия хендла (без гонки
// с маркером последнего диапазона; требуется для -race).
func waitHandleClosed(t *testing.T, f *fakeHydrateOpenFile) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.ops.mu.Lock()
		closed := f.closedSeq != 0
		f.ops.mu.Unlock()
		if closed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("исполнитель не закрыл хендл за 2 с")
		}
		time.Sleep(time.Millisecond)
	}
}

func sprintfRange(path string, off, length int64) string {
	var b strings.Builder
	b.WriteString(path)
	b.WriteString(" [")
	b.WriteString(strconv.FormatInt(off, 10))
	b.WriteString(",")
	b.WriteString(strconv.FormatInt(off+length, 10))
	b.WriteString(")")
	return b.String()
}

func itoa(v int64) string {
	return strconv.FormatInt(v, 10)
}

// addFile — регистрация файла/каталога в fakeHydrateOps.
func (f *fakeHydrateOps) addFile(path string, e fakeHydrateFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = &e
}

// setupTree — реальное поддерево на диске (WalkDir ходит по файловой
// системе) + записи в fakeHydrateOps. Возвращает путь поддерева.
func setupTree(t *testing.T, ops *fakeHydrateOps, files map[string]fakeHydrateFile) (string, string) {
	t.Helper()
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatalf("mkdir tree: %v", err)
	}
	for name, e := range files {
		p := filepath.Join(tree, name)
		if e.isDir {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", p, err)
			}
		} else {
			if err := os.WriteFile(p, make([]byte, 1), 0o644); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
		}
		ops.addFile(p, e)
	}
	ops.addFile(tree, fakeHydrateFile{isDir: true}) // корень обхода в ops
	return tree, root
}

// hydrateTreeMarker — префикс маркеров (грамматика спеки).
const hydrateTreeMarker = "[progress] hydrate-tree: "

// TestRunHydrateRejectsOutsideRootAndDirWithoutRecursive — спека «hydrate
// принимает ровно один путь и ограничен корнем»: путь вне корня —
// error code=outside_root; каталог без --recursive —
// error code=is_directory_without_recursive; несуществующий — not_found;
// ни один файл не гидрируется, код выхода ненулевой.
func TestRunHydrateRejectsOutsideRootAndDirWithoutRecursive(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir() // другой корень
	ops := newFakeHydrateOps()
	outside := filepath.Join(other, "a.bin")
	ops.addFile(outside, fakeHydrateFile{size: 100, onDisk: 0, failOff: -1})

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: outside, Root: root, Out: &buf})
	if code == 0 {
		t.Fatal("путь вне корня: код выхода 0, ожидается ненулевой")
	}
	if !strings.Contains(buf.String(), hydrateTreeMarker+"error code=outside_root") {
		t.Errorf("маркер outside_root отсутствует: %q", buf.String())
	}
	if n := len(ops.calls()); n != 0 {
		t.Errorf("вызовов Range = %d, ожидается 0 (ни один файл не изменён)", n)
	}

	// Каталог без --recursive (реальный каталог на диске и запись в ops);
	// корень для этого случая — каталог, содержащий sub.
	subRoot := t.TempDir()
	sub := filepath.Join(subRoot, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	ops.addFile(sub, fakeHydrateFile{isDir: true})
	buf.Reset()
	code = RunHydrate(context.Background(), ops, HydrateOptions{Path: sub, Root: subRoot, Out: &buf})
	if code == 0 {
		t.Fatal("каталог без --recursive: код выхода 0, ожидается ненулевой")
	}
	if !strings.Contains(buf.String(), hydrateTreeMarker+"error code=is_directory_without_recursive") {
		t.Errorf("маркер is_directory_without_recursive отсутствует: %q", buf.String())
	}

	// Несуществующий PATH.
	buf.Reset()
	code = RunHydrate(context.Background(), ops, HydrateOptions{Path: filepath.Join(root, "nope.bin"), Root: root, Out: &buf})
	if code == 0 {
		t.Fatal("несуществующий PATH: код выхода 0, ожидается ненулевой")
	}
	if !strings.Contains(buf.String(), hydrateTreeMarker+"error code=not_found") {
		t.Errorf("маркер not_found отсутствует: %q", buf.String())
	}
}

// TestRunHydrateSkipsHydratedAndNonPlaceholders — спека «hydrate
// классифицирует записи до гидрации»: гидратированный плейсхолдер и обычный
// файл — skip (already_hydrated / not_placeholder), гидрация только
// дегидратированного; пустые файлы считаются гидратированными.
func TestRunHydrateSkipsHydratedAndNonPlaceholders(t *testing.T) {
	ops := newFakeHydrateOps()
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"a.bin": {size: 100, onDisk: 100, failOff: -1},
		"b.bin": {size: 50, onDisk: -1, failOff: -1},
		"c.bin": {size: 200, onDisk: 0, failOff: -1},
		"d.bin": {size: 0, onDisk: 0, failOff: -1},
	})
	hydrated := filepath.Join(tree, "a.bin")
	plain := filepath.Join(tree, "b.bin")
	partial := filepath.Join(tree, "c.bin")
	empty := filepath.Join(tree, "d.bin")

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0", code)
	}
	out := buf.String()
	if !strings.Contains(out, "skip index=0 reason=already_hydrated path="+hydrated) {
		t.Errorf("skip already_hydrated для %s отсутствует: %q", hydrated, out)
	}
	if !strings.Contains(out, "skip index=1 reason=not_placeholder path="+plain) {
		t.Errorf("skip not_placeholder для %s отсутствует: %q", plain, out)
	}
	if !strings.Contains(out, "skip index=3 reason=already_hydrated path="+empty) {
		t.Errorf("пустой файл не признан гидратированным: %q", out)
	}
	calls := ops.calls()
	if len(calls) != 1 || !strings.Contains(calls[0], partial+" [0,200)") {
		t.Errorf("гидратация вызвана не только для %s: %v", partial, calls)
	}

}

// TestRunHydrateRangesAreSequential8MiB — спека «hydrate гидрирует файл
// диапазонами по 8 МиБ»: файл 20 МиБ — ровно [0,8), [8,16), [16,20) в этом
// порядке; параллельные файлы не пересекают диапазоны одного файла
// (детектор overlap в fakeHydrateOps).
func TestRunHydrateRangesAreSequential8MiB(t *testing.T) {
	ops := newFakeHydrateOps()
	const size = 20 << 20
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"a.bin": {size: size, onDisk: 0, failOff: -1},
		"b.bin": {size: size, onDisk: 0, failOff: -1},
	})
	a := filepath.Join(tree, "a.bin")
	b := filepath.Join(tree, "b.bin")

	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Parallel: 2, Out: &bytes.Buffer{}})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0", code)
	}
	if ops.overlaps() {
		t.Error("диапазоны одного файла выполнялись параллельно")
	}
	for _, path := range []string{a, b} {
		want := []string{sprintfRange(path, 0, HydrateChunk), sprintfRange(path, HydrateChunk, HydrateChunk), sprintfRange(path, 2*HydrateChunk, size-2*HydrateChunk)}
		got := []string{}
		for _, c := range ops.calls() {
			if strings.HasPrefix(c, path+" ") {
				got = append(got, c)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%s: диапазонов = %d (%v), ожидается 3", path, len(got), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: диапазон %d = %q, ожидается %q (строго по порядку смещений)", path, i, got[i], want[i])
			}
		}
	}
}

// TestRunHydrateMarkerGrammar — спека «hydrate выводит маркеры прогресса»:
// строки begin/skip/file/progress/done дословно (path — последний ключ,
// значение — остаток строки).
func TestRunHydrateMarkerGrammar(t *testing.T) {
	ops := newFakeHydrateOps()
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"a.bin": {size: 100, onDisk: 0, failOff: -1},
		"b.bin": {size: 100, onDisk: 100, failOff: -1},
	})
	first := filepath.Join(tree, "a.bin")
	second := filepath.Join(tree, "b.bin")

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0", code)
	}
	out := buf.String()
	for _, want := range []string{
		hydrateTreeMarker + "begin files=1 bytes=100 path=" + tree,
		hydrateTreeMarker + "skip index=1 reason=already_hydrated path=" + second,
		hydrateTreeMarker + "progress index=0 done=100 size=100 path=" + first,
		hydrateTreeMarker + "file index=0 state=ok size=100 path=" + first,
		hydrateTreeMarker + "done files=1 ok=1 skipped=1 failed=0 bytes=100 path=" + tree,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("маркер %q отсутствует в выводе:\n%s", want, out)
		}
	}
	// path= — последний ключ строки: после него нет других key=value.
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, hydrateTreeMarker) && !strings.HasSuffix(strings.TrimRight(line, "\r"), ">") {
			idx := strings.LastIndex(line, "path=")
			if idx >= 0 && strings.Contains(line[idx:], "=") && !strings.HasSuffix(line, "\n") {
				// значение path занимает остаток строки — проверка лишь на
				// отсутствие последующих ключей после path=.
				tail := line[idx+len("path="):]
				if strings.Contains(tail, " files=") || strings.Contains(tail, " size=") {
					t.Errorf("после path= есть ключи: %q", line)
				}
			}
		}
	}
	// Префикс отличен от маркеров активности serve.
	if strings.Contains(out, "[progress] hydrate: ") {
		t.Error("маркеры пересеклись с семейством [progress] hydrate: serve")
	}
}

// TestRunHydrateExitCodeFollowsFailures — спека «hydrate завершается с
// кодом по числу неудач»: отказ второго диапазона файла — state=failed
// code=hydrate_failed, следующие диапазоны файла не выполнялись, прочие
// файлы обработаны, код выхода 1.
func TestRunHydrateExitCodeFollowsFailures(t *testing.T) {
	ops := newFakeHydrateOps()
	const size = 20 << 20
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"bad.bin":  {size: size, onDisk: 0, failOff: HydrateChunk},
		"good.bin": {size: 1 << 20, onDisk: 0, failOff: -1},
	})
	bad := filepath.Join(tree, "bad.bin")
	good := filepath.Join(tree, "good.bin")

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (есть state=failed)", code)
	}
	out := buf.String()
	if !strings.Contains(out, "file index=0 state=failed code=hydrate_failed size="+itoa(size)+" path="+bad) {
		t.Errorf("маркер state=failed отсутствует: %q", out)
	}
	if !strings.Contains(out, "done files=2 ok=1 skipped=0 failed=1") {
		t.Errorf("итоговая строка неверна: %q", out)
	}
	// Отказной файл: [0,8) выполнена, [8,16) отказала, [16,20) не выполнялась.
	badCalls := []string{}
	for _, c := range ops.calls() {
		if strings.HasPrefix(c, bad+" ") {
			badCalls = append(badCalls, c)
		}
	}
	if len(badCalls) != 2 {
		t.Fatalf("диапазонов отказного файла = %d (%v), ожидается 2 (третий не начинался)", len(badCalls), badCalls)
	}
	if !strings.Contains(badCalls[1], itoa(HydrateChunk)) {
		t.Errorf("второй диапазон не совпал с отказным offset: %v", badCalls)
	}
	// Прочие файлы обработаны.
	goodCalls := 0
	for _, c := range ops.calls() {
		if strings.HasPrefix(c, good+" ") {
			goodCalls++
		}
	}
	if goodCalls != 1 {
		t.Errorf("диапазонов файла good = %d, ожидается 1 (обработан несмотря на отказ соседа)", goodCalls)
	}
}

// TestRunHydrateStall — спека «hydrate ограничен по отсутствию прогресса»:
// вызов гидратации диапазона не возвращается — error code=stall, код 1.
func TestRunHydrateStall(t *testing.T) {
	ops := newFakeHydrateOps()
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"hung.bin": {size: 1 << 20, onDisk: 0, failOff: -1},
	})
	hung := filepath.Join(tree, "hung.bin")
	ops.hangPath = hung

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: hung, Root: treeRoot, Stall: 150 * time.Millisecond, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (stall)", code)
	}
	if !strings.Contains(buf.String(), hydrateTreeMarker+"error code=stall path="+hung) {
		t.Errorf("маркер error code=stall отсутствует: %q", buf.String())
	}
	// Отпускание застрявшего вызова — горутина исполнителя завершается
	// (выход процесса прервал бы syscall в проде).
	close(ops.hangCh)
}

// TestRunHydrateContextCancelled — спека «отменённый контекст»: новые
// диапазоны и файлы не начинаются, строка-итог не печатается, код выхода
// ненулевой.
func TestRunHydrateContextCancelled(t *testing.T) {
	ops := newFakeHydrateOps()
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"a.bin": {size: 2 * HydrateChunk, onDisk: 0, failOff: -1},
		"b.bin": {size: 1 << 20, onDisk: 0, failOff: -1},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ops.mu.Lock()
	ops.onRange = func(path string, off, length int64) {
		cancel() // отмена между диапазонами
	}
	ops.mu.Unlock()

	var buf bytes.Buffer
	// Один исполнитель — детерминированный порядок: отмена между диапазонами
	// первого файла, второй файл не начинается.
	code := RunHydrate(ctx, ops, HydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Parallel: 1, Out: &buf})
	if code == 0 {
		t.Fatal("код выхода = 0, ожидается ненулевой (контекст отменён)")
	}
	// RunHydrate вернулся по ctx.Done() — исполнитель мог ещё печатать маркер
	// последнего диапазона; буфер читается после его завершения (-race).
	waitHandleClosed(t, soleHydrateFile(t, ops))
	out := buf.String()
	if strings.Contains(out, hydrateTreeMarker+"done") {
		t.Errorf("строка-итог напечатана при отменённом контексте: %q", out)
	}
	if strings.Contains(out, hydrateTreeMarker+"error") {
		t.Errorf("строка error напечатана при отменённом контексте: %q", out)
	}
	if n := len(ops.calls()); n != 1 {
		t.Errorf("вызовов Range = %d, ожидается 1 (новые диапазоны и файлы не начались)", n)
	}
	if ops.overlaps() {
		t.Error("диапазоны одного файла выполнялись параллельно")
	}
}

// TestRunHydrateClassifyHardErrorFailsFile — ревью MINOR 8: прочая ошибка
// чтения состояния записи (не сентинел ErrNotAPlaceholder) не маскируется
// skip not_placeholder — файл получает state=failed code=hydrate_failed,
// код выхода 1, соседние файлы гидрируются.
func TestRunHydrateClassifyHardErrorFailsFile(t *testing.T) {
	ops := newFakeHydrateOps()
	tree, treeRoot := setupTree(t, ops, map[string]fakeHydrateFile{
		"broken.bin": {size: 100, onDisk: 0, onDiskErr: errFake("fake: access denied")},
		"good.bin":   {size: 100, onDisk: 0, failOff: -1},
	})
	broken := filepath.Join(tree, "broken.bin")
	good := filepath.Join(tree, "good.bin")

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (ошибка классификации)", code)
	}
	out := buf.String()
	if !strings.Contains(out, "file index=0 state=failed code=hydrate_failed size=100 path="+broken) {
		t.Errorf("маркер state=failed для записи с жёсткой ошибкой отсутствует: %q", out)
	}
	if strings.Contains(out, "skip index=0") {
		t.Errorf("жёсткая ошибка классификации замаскирована skip'ом: %q", out)
	}
	calls := ops.calls()
	if len(calls) != 1 || !strings.Contains(calls[0], good+" [0,100)") {
		t.Errorf("соседний файл не гидрирован: %v", calls)
	}
	if !strings.Contains(out, "done files=1 ok=1 skipped=0 failed=1") {
		t.Errorf("итоговая строка неверна: %q", out)
	}
}
