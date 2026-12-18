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

// Тесты RunDehydrate на фейковых DehydrateOps (change
// add-cfapi-dehydrate-primitive, задачи 4.2-4.5; контракты спеки
// clouddrive-dehydrate): границы корня и каталог без --recursive,
// классификация до мутаций (skip already_dehydrated / not_placeholder /
// not_uploaded), жёсткая ошибка классификации не маскируется, грамматика
// маркеров, код выхода по неудачам, отмена контекста, предел отсутствия
// прогресса, кэш листинга backend на каталог, каталог состояния без
// изменений. Фейковые ops — fakeDehydrateOps из dehydrate_test.go; реальное
// поддерево в t.TempDir для WalkDir — паттерн setupTree
// (hydrate_cli_test.go).
//
// mutate_test_job_number: 14
package cfprovider

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// dehydrateMarker — префикс маркеров (грамматика спеки).
const dehydrateMarker = "[progress] dehydrate-tree: "

// setupDehydrateTree — реальное поддерево на диске (WalkDir ходит по
// файловой системе) + записи в fakeDehydrateOps. Возвращает путь поддерева
// и корень (граница RunDehydrate).
func setupDehydrateTree(t *testing.T, ops *fakeDehydrateOps, files map[string]fakeDehydrateFile) (string, string) {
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
	ops.addFile(tree, fakeDehydrateFile{isDir: true}) // корень обхода в ops
	return tree, root
}

// TestRunDehydrateRejectsOutsideRootAndDirWithoutRecursive — спека
// «dehydrate принимает META-URL и ровно один путь и ограничен корнем»:
// путь вне корня — outside_root, каталог без --recursive —
// is_directory_without_recursive, несуществующий — not_found; ни один
// гейт не открывается (ничего не мутируется), код выхода ненулевой.
func TestRunDehydrateRejectsOutsideRootAndDirWithoutRecursive(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir() // другой корень
	ops := newFakeDehydrateOps()
	outside := filepath.Join(other, "a.bin")
	ops.addFile(outside, fakeDehydrateFile{attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)})

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: outside, Root: root, Out: &buf})
	if code == 0 {
		t.Fatal("путь вне корня: код выхода 0, ожидается ненулевой")
	}
	if !strings.Contains(buf.String(), dehydrateMarker+"error code=outside_root") {
		t.Errorf("маркер outside_root отсутствует: %q", buf.String())
	}

	// Каталог без --recursive.
	subRoot := t.TempDir()
	sub := filepath.Join(subRoot, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	ops.addFile(sub, fakeDehydrateFile{isDir: true})
	buf.Reset()
	code = RunDehydrate(context.Background(), ops, DehydrateOptions{Path: sub, Root: subRoot, Out: &buf})
	if code == 0 {
		t.Fatal("каталог без --recursive: код выхода 0, ожидается ненулевой")
	}
	if !strings.Contains(buf.String(), dehydrateMarker+"error code=is_directory_without_recursive") {
		t.Errorf("маркер is_directory_without_recursive отсутствует: %q", buf.String())
	}

	// Несуществующий PATH.
	buf.Reset()
	code = RunDehydrate(context.Background(), ops, DehydrateOptions{Path: filepath.Join(root, "nope.bin"), Root: root, Out: &buf})
	if code == 0 {
		t.Fatal("несуществующий PATH: код выхода 0, ожидается ненулевой")
	}
	if !strings.Contains(buf.String(), dehydrateMarker+"error code=not_found") {
		t.Errorf("маркер not_found отсутствует: %q", buf.String())
	}

	if n := ops.countVerbs("open_gate"); n != 0 {
		t.Errorf("гейт открывался %d раз (отклонённые цели не мутируются)", n)
	}
}

// TestRunDehydrateSkipsDehydratedAndPlain — спека «dehydrate классифицирует
// записи до изменения»: уже дегидратированные (нулевой размер и
// OnDiskDataSize == 0) — already_dehydrated; обычный файл и reparse-запись —
// not_placeholder (reparse — БЕЗ STANDARD-запроса); запись с ожидающей
// выгрузкой — not_uploaded; ни один гейт не открывался.
func TestRunDehydrateSkipsDehydratedAndPlain(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"empty.bin":     {attrs: fakeAttrHydrated, size: 0, mtime: testMtime, ph: dehydrateStdInfo(fakeInoIdentity(1), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 0, 0)},
		"dehydr.bin":    {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: dehydrateStdInfo(fakeInoIdentity(2), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 0, 0)},
		"plain.bin":     {attrs: fakeAttrPlain, size: 50, mtime: testMtime},
		"link.reparse":  {attrs: fakeAttrReparse | 0x20, size: 10, mtime: testMtime},
		"uploading.bin": {attrs: fakeAttrPlain, size: 30, mtime: testMtime},
	})
	uploading := filepath.Join(tree, "uploading.bin")
	ops.index[uploading] = 9
	ops.indexPaths[9] = "/tree/uploading.bin"
	ops.pending["/tree/uploading.bin"] = true

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0 (все записи пропущены)", code)
	}
	out := buf.String()
	if !strings.Contains(out, dehydrateMarker+"begin files=0 bytes=0") {
		t.Errorf("begin files=0 отсутствует: %q", out)
	}
	if !strings.Contains(out, "skip index=0 reason=already_dehydrated") {
		t.Errorf("skip already_dehydrated для пустого отсутствует: %q", out)
	}
	if !strings.Contains(out, "skip index=1 reason=already_dehydrated") {
		t.Errorf("skip already_dehydrated для дегидратированного отсутствует: %q", out)
	}
	if !strings.Contains(out, "skip index=2 reason=not_placeholder") {
		t.Errorf("skip not_placeholder для обычного файла отсутствует: %q", out)
	}
	if !strings.Contains(out, "skip index=3 reason=not_placeholder") {
		t.Errorf("skip not_placeholder для reparse-записи отсутствует: %q", out)
	}
	if !strings.Contains(out, "skip index=4 reason=not_uploaded") {
		t.Errorf("skip not_uploaded для выгружающейся записи отсутствует: %q", out)
	}
	if !strings.Contains(out, dehydrateMarker+"done files=0 ok=0 skipped=5 failed=0 bytes=0") {
		t.Errorf("итоговая строка неверна: %q", out)
	}
	// Ни гейтов, ни STANDARD-запроса для reparse-записи.
	if n := ops.countVerbs("open_gate"); n != 0 {
		t.Errorf("гейт открывался %d раз (skip без мутаций)", n)
	}
	reparse := filepath.Join(tree, "link.reparse")
	for _, c := range ops.calls() {
		if strings.HasPrefix(c, "standard_info "+reparse) {
			t.Errorf("STANDARD-запрос по reparse-записи %s выполнен (журнал: %v)", reparse, ops.calls())
		}
	}
}

// TestRunDehydrateClassifyHardErrorFailsFile — спека «жёсткая ошибка
// классификации не маскируется»: ошибка STANDARD-запроса (не «не
// плейсхолдер») и нарушение контракта StandardInfo ((nil, true, nil) —
// nil-гвард классификатора) — file state=failed code=unknown, код выхода 1,
// сосед обработан, done files=1 … failed=2.
func TestRunDehydrateClassifyHardErrorFailsFile(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"broken.bin":  {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, phErr: errFake("fake: access denied")},
		"good.bin":    {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(7, cfapi.PinStateUnpinned)},
		"nilinfo.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, forceNilInfo: true},
	})
	ops.index[filepath.Join(tree, "good.bin")] = 7
	ops.indexPaths[7] = "/tree/good.bin"

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (ошибки классификации)", code)
	}
	out := buf.String()
	if !strings.Contains(out, "file index=0 state=failed code=unknown size=100") {
		t.Errorf("маркер state=failed code=unknown отсутствует: %q", out)
	}
	if strings.Contains(out, "skip index=0") || strings.Contains(out, "skip index=2") {
		t.Errorf("жёсткая ошибка классификации замаскирована skip'ом: %q", out)
	}
	if !strings.Contains(out, "file index=2 state=failed code=unknown size=100") {
		t.Errorf("маркер отказа для nil-info записи отсутствует: %q", out)
	}
	if !strings.Contains(out, "file index=1 state=ok size=100") {
		t.Errorf("соседний файл не обработан: %q", out)
	}
	if !strings.Contains(out, dehydrateMarker+"done files=1 ok=1 skipped=0 failed=2 bytes=100") {
		t.Errorf("итоговая строка неверна (classify-failed не входит в files): %q", out)
	}
}

// TestRunDehydrateMarkerGrammar — спека «dehydrate выводит маркеры
// прогресса»: строки begin/skip/progress/file/done дословно (path —
// последний ключ), префикс не пересекается с [progress] hydrate: и
// [progress] hydrate-tree:.
func TestRunDehydrateMarkerGrammar(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(1, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 50, mtime: testMtime, ph: dehydrateStdInfo(fakeInoIdentity(2), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 0, 0)},
		"c.bin": {attrs: fakeAttrPlain, size: 10, mtime: testMtime},
	})
	ops.index[filepath.Join(tree, "a.bin")] = 1
	ops.indexPaths[1] = "/tree/a.bin"
	a := filepath.Join(tree, "a.bin")
	b := filepath.Join(tree, "b.bin")
	c := filepath.Join(tree, "c.bin")

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0", code)
	}
	out := buf.String()
	for _, want := range []string{
		dehydrateMarker + "begin files=1 bytes=100 path=" + tree,
		dehydrateMarker + "skip index=1 reason=already_dehydrated path=" + b,
		dehydrateMarker + "skip index=2 reason=not_placeholder path=" + c,
		dehydrateMarker + "progress index=0 done=100 size=100 path=" + a,
		dehydrateMarker + "file index=0 state=ok size=100 path=" + a,
		dehydrateMarker + "done files=1 ok=1 skipped=2 failed=0 bytes=100 path=" + tree,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("маркер %q отсутствует в выводе:\n%s", want, out)
		}
	}
	// path= — последний ключ строки: после него нет других key=value.
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, dehydrateMarker) {
			continue
		}
		idx := strings.LastIndex(line, "path=")
		if idx < 0 {
			t.Errorf("строка без path=: %q", line)
			continue
		}
		if tail := line[idx+len("path="):]; strings.Contains(tail, " files=") || strings.Contains(tail, " size=") || strings.Contains(tail, " code=") || strings.Contains(tail, " state=") || strings.Contains(tail, " reason=") {
			t.Errorf("после path= есть ключи: %q", line)
		}
	}
	// Префикс отличен от маркеров гидрации serve.
	if strings.Contains(out, "[progress] hydrate-tree: ") || strings.Contains(out, "[progress] hydrate: ") {
		t.Errorf("маркеры пересеклись с семейством hydrate: %q", out)
	}
}

// TestRunDehydrateExitCodeFollowsFailures — спека «dehydrate завершается с
// кодом по числу неудач»: отказ одной цели — сосед обработан, done files=2
// ok=1 skipped=0 failed=1, код 1; все ok — код 0.
func TestRunDehydrateExitCodeFollowsFailures(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"bad.bin":  {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(1, cfapi.PinStateUnpinned)},
		"good.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(2, cfapi.PinStateUnpinned)},
	})
	ops.index[filepath.Join(tree, "bad.bin")] = 1
	ops.indexPaths[1] = "/tree/bad.bin"
	ops.index[filepath.Join(tree, "good.bin")] = 2
	ops.indexPaths[2] = "/tree/good.bin"
	ops.files[filepath.Join(tree, "bad.bin")].updateErr = errFake("fake: update refused")

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (есть state=failed)", code)
	}
	out := buf.String()
	if !strings.Contains(out, "file index=0 state=failed code=update_failed size=100") {
		t.Errorf("маркер state=failed code=update_failed отсутствует: %q", out)
	}
	if !strings.Contains(out, "file index=1 state=ok size=40") {
		t.Errorf("соседняя цель не обработана (отказ не останавливает пул): %q", out)
	}
	if !strings.Contains(out, dehydrateMarker+"done files=2 ok=1 skipped=0 failed=1 bytes=140") {
		t.Errorf("итоговая строка неверна: %q", out)
	}

	// Все цели ok — код 0.
	ops2 := newFakeDehydrateOps()
	tree2, treeRoot2 := setupDehydrateTree(t, ops2, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(1, cfapi.PinStateUnpinned)},
	})
	ops2.index[filepath.Join(tree2, "a.bin")] = 1
	ops2.indexPaths[1] = "/tree/a.bin"
	buf.Reset()
	code = RunDehydrate(context.Background(), ops2, DehydrateOptions{Path: tree2, Root: treeRoot2, Recursive: true, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0 (все цели ok)", code)
	}
	if !strings.Contains(buf.String(), dehydrateMarker+"done files=1 ok=1 skipped=0 failed=0 bytes=100") {
		t.Errorf("итоговая строка неверна: %q", buf.String())
	}
}

// TestRunDehydrateContextCancelled — спека «dehydrate обрабатывает цели
// параллельно и независимо»: отменённый контекст — новые цели не
// начинаются, без done/error, код выхода ненулевой.
func TestRunDehydrateContextCancelled(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(1, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(2, cfapi.PinStateUnpinned)},
	})
	ops.index[filepath.Join(tree, "a.bin")] = 1
	ops.indexPaths[1] = "/tree/a.bin"
	ops.index[filepath.Join(tree, "b.bin")] = 2
	ops.indexPaths[2] = "/tree/b.bin"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ops.onSnapshot = func(path string) {
		cancel() // отмена во время обработки первой цели
	}

	var buf bytes.Buffer
	// Один исполнитель — детерминированный порядок: вторая цель не
	// начинается.
	code := RunDehydrate(ctx, ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Parallel: 1, Out: &buf})
	if code == 0 {
		t.Fatal("код выхода = 0, ожидается ненулевой (контекст отменён)")
	}
	out := buf.String()
	if strings.Contains(out, dehydrateMarker+"done") {
		t.Errorf("строка-итог напечатана при отменённом контексте: %q", out)
	}
	if strings.Contains(out, dehydrateMarker+"error") {
		t.Errorf("строка error напечатана при отменённом контексте: %q", out)
	}
	if n := ops.countVerbs("open_gate"); n != 1 {
		t.Errorf("открытий гейта = %d, ожидается 1 (новые цели не начинаются)", n)
	}
}

// TestRunDehydrateStall — спека «dehydrate ограничен по отсутствию
// прогресса»: зависший снимок гейта — error code=stall, код 1 (короткий
// Stall в опциях).
func TestRunDehydrateStall(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"hung.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(1, cfapi.PinStateUnpinned)},
	})
	ops.index[filepath.Join(tree, "hung.bin")] = 1
	ops.indexPaths[1] = "/tree/hung.bin"
	hung := filepath.Join(tree, "hung.bin")
	ops.hangPath = hung

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: hung, Root: treeRoot, Stall: 150 * time.Millisecond, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (stall)", code)
	}
	if !strings.Contains(buf.String(), dehydrateMarker+"error code=stall path="+hung) {
		t.Errorf("маркер error code=stall отсутствует: %q", buf.String())
	}
	// Отпускание застрявшего вызова — горутина исполнителя завершается
	// (выход процесса прервал бы syscall в проде).
	close(ops.hangCh)
}

// TestRunDehydrateBackendListedOncePerDir — спека «Состояние движка читается
// из CLI-процесса только через чтение» (листинг): N целей класса G в одном
// каталоге — один BackendList; только плейсхолдеры — ноль вызовов.
func TestRunDehydrateBackendListedOncePerDir(t *testing.T) {
	t.Run("one_listing_per_dir", func(t *testing.T) {
		ops := newFakeDehydrateOps()
		tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
			"a.bin": {attrs: fakeAttrDegraded, size: 100, mtime: testMtime},
			"b.bin": {attrs: fakeAttrDegraded, size: 40, mtime: testMtime},
			"c.bin": {attrs: fakeAttrDegraded, size: 5, mtime: testMtime},
		})
		ops.index[filepath.Join(tree, "a.bin")] = 1
		ops.indexPaths[1] = "/tree/a.bin"
		ops.index[filepath.Join(tree, "b.bin")] = 2
		ops.indexPaths[2] = "/tree/b.bin"
		ops.index[filepath.Join(tree, "c.bin")] = 3
		ops.indexPaths[3] = "/tree/c.bin"
		ops.backend["/tree"] = []BackendEntry{
			{Name: "a.bin", Inode: 1, Size: 100, MtimeSec: testMtime.Unix(), MtimeNsec: uint32(testMtime.Nanosecond())},
			{Name: "b.bin", Inode: 2, Size: 40, MtimeSec: testMtime.Unix(), MtimeNsec: uint32(testMtime.Nanosecond())},
			{Name: "c.bin", Inode: 3, Size: 5, MtimeSec: testMtime.Unix(), MtimeNsec: uint32(testMtime.Nanosecond())},
		}

		var buf bytes.Buffer
		code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
		if code != 0 {
			t.Fatalf("код выхода = %d, ожидается 0: %q", code, buf.String())
		}
		if n := ops.countVerbs("backend_list"); n != 1 {
			t.Errorf("листингов backend = %d, ожидается 1 на каталог за прогон (журнал: %v)", n, ops.calls())
		}
	})
	t.Run("placeholders_require_no_listing", func(t *testing.T) {
		ops := newFakeDehydrateOps()
		tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
			"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(1, cfapi.PinStateUnpinned)},
			"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(2, cfapi.PinStateUnpinned)},
		})
		ops.index[filepath.Join(tree, "a.bin")] = 1
		ops.indexPaths[1] = "/tree/a.bin"
		ops.index[filepath.Join(tree, "b.bin")] = 2
		ops.indexPaths[2] = "/tree/b.bin"

		var buf bytes.Buffer
		code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
		if code != 0 {
			t.Fatalf("код выхода = %d, ожидается 0", code)
		}
		if n := ops.countVerbs("backend_list"); n != 0 {
			t.Errorf("листингов backend = %d, ожидается 0 (плейсхолдеры листинга не требуют, I7)", n)
		}
	})
}

// TestRunDehydrateStateDirUntouched — спека «Состояние движка читается из
// CLI-процесса только через чтение»: placeholders.journal и ops.journal
// побайтно равны исходному после прогона (индекс открыт read-only, журнал
// операций — через os.Open).
func TestRunDehydrateStateDirUntouched(t *testing.T) {
	stateDir := t.TempDir()
	indexContent := "{\"ino\":42,\"path\":\"/tree/a.bin\"}\n{\"ino\":7,\"path\":\"/tree/b.bin\"}\n"
	if err := os.WriteFile(filepath.Join(stateDir, indexJournalName), []byte(indexContent), 0o644); err != nil {
		t.Fatalf("write index journal: %v", err)
	}
	opsContent := "{\"type\":\"upload\",\"path\":\"/tree/other.bin\",\"ts\":1}\n"
	if err := os.WriteFile(filepath.Join(stateDir, opsJournalName), []byte(opsContent), 0o644); err != nil {
		t.Fatalf("write ops journal: %v", err)
	}
	beforeIndex, err := os.ReadFile(filepath.Join(stateDir, indexJournalName))
	if err != nil {
		t.Fatalf("read index journal: %v", err)
	}
	beforeOps, err := os.ReadFile(filepath.Join(stateDir, opsJournalName))
	if err != nil {
		t.Fatalf("read ops journal: %v", err)
	}

	// Фейковые ops с РЕАЛЬНЫМ read-only индексом и журналом операций.
	idx, err := OpenIndexReadOnly(stateDir)
	if err != nil {
		t.Fatalf("OpenIndexReadOnly: %v", err)
	}
	defer func() {
		_ = idx.Close()
	}()
	pending, err := LoadPendingOpPaths(stateDir)
	if err != nil {
		t.Fatalf("LoadPendingOpPaths: %v", err)
	}
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(7, cfapi.PinStateUnpinned)},
	})
	ops.realIndex = idx
	ops.fsRoot = treeRoot
	ops.pending = pending

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0: %q", code, buf.String())
	}
	if n := ops.countVerbs("open_gate"); n != 2 {
		t.Errorf("гейтов открыто = %d, ожидается 2 (обе цели обработаны)", n)
	}
	afterIndex, err := os.ReadFile(filepath.Join(stateDir, indexJournalName))
	if err != nil {
		t.Fatalf("read index journal после: %v", err)
	}
	if !bytes.Equal(beforeIndex, afterIndex) {
		t.Errorf("placeholders.journal изменён:\n%q\n%q", beforeIndex, afterIndex)
	}
	afterOps, err := os.ReadFile(filepath.Join(stateDir, opsJournalName))
	if err != nil {
		t.Fatalf("read ops journal после: %v", err)
	}
	if !bytes.Equal(beforeOps, afterOps) {
		t.Errorf("ops.journal изменён:\n%q\n%q", beforeOps, afterOps)
	}
}

// blockedDehydrateOps — fakeDehydrateOps с реализацией стыка
// dehydrateBlocker (модель маркера «битого» плейсхолдера, design.md
// D11/D13; реализация стыка — реестр битых плейсхолдеров, change
// fix-cfapi-fetch-fail-fast): Blocked отвечает причиной для
// одного пути в стиле fs.
type blockedDehydrateOps struct {
	*fakeDehydrateOps
	blockedFsPath string
	blockedReason string
}

func (b *blockedDehydrateOps) Blocked(fsPath string) (string, bool) {
	if strings.EqualFold(fsPath, b.blockedFsPath) {
		return b.blockedReason, true
	}
	return "", false
}

// TestRunDehydrateBlockerRefusedThroughWrapper — стык D11 design.md
// (маркер «битого» плейсхолдера): блокер ops обязан работать и через обёртку
// RunDehydrate (backendListCache) — цель с блокированным путём получает
// отказ с причиной блокера ДО любых операций цели (гейт/снимок/обновление
// не вызывались), сосед обрабатывается, код выхода 1. Падает, если обёртка
// скрывает стык (type assertion в Dehydrate видит только backendListCache).
func TestRunDehydrateBlockerRefusedThroughWrapper(t *testing.T) {
	ops := &blockedDehydrateOps{
		fakeDehydrateOps: newFakeDehydrateOps(),
		blockedFsPath:    "/tree/a.bin",
		blockedReason:    "placeholder_broken",
	}
	tree, treeRoot := setupDehydrateTree(t, ops.fakeDehydrateOps, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(7, cfapi.PinStateUnpinned)},
	})
	ops.index[filepath.Join(tree, "a.bin")] = 42
	ops.indexPaths[42] = "/tree/a.bin"
	ops.index[filepath.Join(tree, "b.bin")] = 7
	ops.indexPaths[7] = "/tree/b.bin"
	blocked := filepath.Join(tree, "a.bin")

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Parallel: 1, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (есть state=failed)", code)
	}
	out := buf.String()
	if !strings.Contains(out, "file index=0 state=failed code=placeholder_broken size=100 path="+blocked) {
		t.Errorf("маркер отказа с причиной блокера отсутствует: %q", out)
	}
	if n := ops.countVerbs("open_gate"); n != 1 {
		t.Errorf("открытий гейта = %d, ожидается 1 (только сосед; блокированная цель не мутируется)", n)
	}
	for _, c := range ops.calls() {
		if strings.HasPrefix(c, "snapshot "+blocked) || strings.HasPrefix(c, "update "+blocked) || strings.HasPrefix(c, "unpin "+blocked) {
			t.Errorf("мутация/снимок блокированной цели: %q (журнал: %v)", c, ops.calls())
		}
	}
	if !strings.Contains(out, "file index=1 state=ok size=40") {
		t.Errorf("соседняя цель не обработана: %q", out)
	}
	if !strings.Contains(out, dehydrateMarker+"done files=2 ok=1 skipped=0 failed=1 bytes=140") {
		t.Errorf("итоговая строка неверна: %q", out)
	}
}

// TestRunDehydrateLateSkipPrintedAsSkip — спека «строка done подводит итог»:
// поздний skip примитива (цель дегидратирована после классификации — модель:
// снимок первой цели «отбирает» данные второй) печатается строкой skip с
// реальной причиной, входит в skipped итога и не портит код выхода.
func TestRunDehydrateLateSkipPrintedAsSkip(t *testing.T) {
	ops := newFakeDehydrateOps()
	tree, treeRoot := setupDehydrateTree(t, ops, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(7, cfapi.PinStateUnpinned)},
	})
	ops.index[filepath.Join(tree, "a.bin")] = 42
	ops.indexPaths[42] = "/tree/a.bin"
	ops.index[filepath.Join(tree, "b.bin")] = 7
	ops.indexPaths[7] = "/tree/b.bin"
	b := filepath.Join(tree, "b.bin")

	// Дрейф: во время обработки первой цели вторая дегидратирована.
	ops.onSnapshot = func(path string) {
		ops.mu.Lock()
		ops.files[b].ph = dehydrateStdInfo(fakeInoIdentity(7), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 0, 0)
		ops.mu.Unlock()
	}

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Parallel: 1, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0 (ok + поздний skip): %q", code, buf.String())
	}
	out := buf.String()
	if !strings.Contains(out, dehydrateMarker+"skip index=1 reason=already_dehydrated path="+b) {
		t.Errorf("поздний skip не напечатан строкой skip с причиной: %q", out)
	}
	if strings.Contains(out, "file index=1 ") {
		t.Errorf("для позднего skip напечатана строка file: %q", out)
	}
	if !strings.Contains(out, dehydrateMarker+"done files=2 ok=1 skipped=1 failed=0 bytes=140") {
		t.Errorf("итоговая строка неверна (поздний skip учитывается в skipped): %q", out)
	}
}
