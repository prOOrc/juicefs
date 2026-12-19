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

// Тесты «один защищённый хендл на файл» (change fix-cfapi-cancel-key-aliasing,
// группы 3–4; требование «CLI-гидрация держит один защищённый хендл на
// файл»): RunHydrate и RepairInconsistent --apply открывают файл одним
// CfOpenFileWithOplock, выполняют все диапазоны строго последовательно на
// этом хендле и закрывают его одним CfCloseHandle после последнего диапазона
// либо при выходе до него (отказ диапазона, отмена контекста); отказ
// открытия не выполняет ни одного вызова гидратации диапазона и ни одного
// закрытия.
//
// mutate_test_job_number: 61
package cfprovider

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// handleFile20MiB — файл 20 МиБ (три диапазона: [0,8), [8,16), [16,20) МиБ)
// в поддереве фейка HydrateOps.
func handleFile20MiB(t *testing.T, ops *fakeHydrateOps) (path, treeRoot string) {
	t.Helper()
	const size = 20 << 20
	tree, root := setupTree(t, ops, map[string]fakeHydrateFile{
		"a.bin": {size: size, onDisk: 0, failOff: -1},
	})
	return filepath.Join(tree, "a.bin"), root
}

// soleHydrateFile — единственный успешно открытый файл фейка.
func soleHydrateFile(t *testing.T, ops *fakeHydrateOps) *fakeHydrateOpenFile {
	t.Helper()
	files := ops.openedFiles()
	if len(files) != 1 {
		t.Fatalf("успешных открытий файла = %d, ожидается 1", len(files))
	}
	return files[0]
}

// hydrateJournal — записи гидратации журнала (порядок диапазонов).
func hydrateJournal(ops *fakeInconsistentOps) []string {
	var out []string
	for _, s := range ops.journalSnapshot() {
		if strings.HasPrefix(s, "hydrate:") {
			out = append(out, s)
		}
	}
	return out
}

// TestRunHydrateSingleHandlePerFile — сценарий «Файл 20 МиБ»: файл открыт
// один раз, диапазоны [0,8 МиБ), [8 МиБ,16 МиБ), [16 МиБ,20 МиБ) в этом
// порядке, хендл закрыт один раз после последнего диапазона.
func TestRunHydrateSingleHandlePerFile(t *testing.T) {
	ops := newFakeHydrateOps()
	const size = 20 << 20
	a, treeRoot := handleFile20MiB(t, ops)

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: a, Root: treeRoot, Out: &buf})
	if code != 0 {
		t.Fatalf("код выхода = %d, ожидается 0", code)
	}
	if ops.openCount() != 1 {
		t.Fatalf("вызовов Open = %d, ожидается 1 (один защищённый хендл на файл)", ops.openCount())
	}
	f := soleHydrateFile(t, ops)
	if f.closes != 1 {
		t.Fatalf("вызовов Close = %d, ожидается 1", f.closes)
	}
	want := []string{
		sprintfRange(a, 0, HydrateChunk),
		sprintfRange(a, HydrateChunk, HydrateChunk),
		sprintfRange(a, 2*HydrateChunk, size-2*HydrateChunk),
	}
	got := ops.calls()
	if len(got) != len(want) {
		t.Fatalf("диапазонов = %d (%v), ожидается 3", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("диапазон %d = %q, ожидается %q (строго по порядку смещений)", i, got[i], want[i])
		}
	}
	if f.closedSeq <= f.lastRangeSeq {
		t.Error("хендл закрыт не после последнего диапазона")
	}
	if !strings.Contains(buf.String(), hydrateTreeMarker+"file index=0 state=ok size="+itoa(size)+" path="+a) {
		t.Errorf("маркер state=ok отсутствует: %q", buf.String())
	}
}

// TestRunHydrateHandleClosedOnRangeFailure — сценарий «Отказ диапазона»:
// отказ второго диапазона — третий не выполнялся, файл отмечен
// state=failed code=hydrate_failed, хендл закрыт ровно один раз.
func TestRunHydrateHandleClosedOnRangeFailure(t *testing.T) {
	ops := newFakeHydrateOps()
	const size = 20 << 20
	a, treeRoot := handleFile20MiB(t, ops)
	ops.mu.Lock()
	ops.files[a].failOff = HydrateChunk // отказ второго диапазона
	ops.mu.Unlock()

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: a, Root: treeRoot, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (state=failed)", code)
	}
	if !strings.Contains(buf.String(), "file index=0 state=failed code=hydrate_failed size="+itoa(size)+" path="+a) {
		t.Errorf("маркер state=failed отсутствует: %q", buf.String())
	}
	calls := ops.calls()
	if len(calls) != 2 {
		t.Fatalf("диапазонов = %d (%v), ожидается 2 (третий не начинался)", len(calls), calls)
	}
	f := soleHydrateFile(t, ops)
	if f.closes != 1 {
		t.Fatalf("вызовов Close = %d, ожидается 1 (закрытие при выходе до последнего диапазона)", f.closes)
	}
}

// TestRunHydrateHandleClosedOnContextCancel — сценарий «Отменённый
// контекст»: отмена между диапазонами — новые диапазоны не начинаются,
// строка-итог не печатается, код выхода ненулевой, хендл закрыт ровно один
// раз.
func TestRunHydrateHandleClosedOnContextCancel(t *testing.T) {
	ops := newFakeHydrateOps()
	a, treeRoot := handleFile20MiB(t, ops)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ops.mu.Lock()
	ops.onRange = func(path string, off, length int64) {
		cancel() // отмена между диапазонами
	}
	ops.mu.Unlock()

	var buf bytes.Buffer
	code := RunHydrate(ctx, ops, HydrateOptions{Path: a, Root: treeRoot, Out: &buf})
	if code == 0 {
		t.Fatal("код выхода = 0, ожидается ненулевой (контекст отменён)")
	}
	// RunHydrate вернулся по ctx.Done() — исполнитель мог ещё печатать маркер
	// последнего диапазона; буфер читается после его завершения (-race).
	f := soleHydrateFile(t, ops)
	waitHandleClosed(t, f)
	out := buf.String()
	if strings.Contains(out, hydrateTreeMarker+"done") {
		t.Errorf("строка-итог напечатана при отменённом контексте: %q", out)
	}
	if n := len(ops.calls()); n != 1 {
		t.Fatalf("вызовов Range = %d, ожидается 1 (новые диапазоны не начинались)", n)
	}
	if f.closes != 1 {
		t.Fatalf("вызовов Close = %d, ожидается 1 (закрытие при отмене контекста)", f.closes)
	}
}

// TestRunHydrateOpenFailureFailsFile — сценарий «Отказ открытия»: ни одного
// вызова гидратации диапазона и ни одного вызова закрытия (файловый объект
// не выдавался — закрывать нечего), файл отмечен state=failed
// code=hydrate_failed, код выхода 1.
func TestRunHydrateOpenFailureFailsFile(t *testing.T) {
	ops := newFakeHydrateOps()
	const size = 20 << 20
	a, treeRoot := handleFile20MiB(t, ops)
	ops.mu.Lock()
	ops.openErr[a] = errFake("fake: open failed")
	ops.mu.Unlock()

	var buf bytes.Buffer
	code := RunHydrate(context.Background(), ops, HydrateOptions{Path: a, Root: treeRoot, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (отказ открытия)", code)
	}
	if !strings.Contains(buf.String(), "file index=0 state=failed code=hydrate_failed size="+itoa(size)+" path="+a) {
		t.Errorf("маркер state=failed отсутствует: %q", buf.String())
	}
	if n := len(ops.calls()); n != 0 {
		t.Errorf("вызовов Range = %d, ожидается 0 (открытие не удалось)", n)
	}
	if files := ops.openedFiles(); len(files) != 0 {
		t.Errorf("успешных открытий = %d, ожидается 0 (closes = 0 — закрывать нечего)", len(files))
	}
	if ops.openCount() != 1 {
		t.Errorf("вызовов Open = %d, ожидается 1 (попытка была)", ops.openCount())
	}
}

// TestRepairInconsistentSingleHandlePerFile — сценарий «repair-inconsistent
// с --apply»: файл 20 МиБ открыт один раз, диапазоны [0,8 МиБ),
// [8 МиБ,16 МиБ), [16 МиБ,20 МиБ) в этом порядке, хендл закрыт один раз;
// отказ диапазона — одно закрытие и error code=hydrate_failed; без --apply
// файл для гидратации не открывался.
func TestRepairInconsistentSingleHandlePerFile(t *testing.T) {
	const size = 20 << 20
	want := []string{
		fmt.Sprintf("hydrate:%s:[0,%d)", fakeZombiePath, HydrateChunk),
		fmt.Sprintf("hydrate:%s:[%d,%d)", fakeZombiePath, HydrateChunk, 2*HydrateChunk),
		fmt.Sprintf("hydrate:%s:[%d,%d)", fakeZombiePath, 2*HydrateChunk, size),
	}

	// --apply: одно открытие, три диапазона по порядку, одно закрытие.
	ops := newFakeInconsistentOps(`C:\z`)
	ops.seedZombie(t, size, 42)
	res := RepairInconsistent(context.Background(), ops, InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true})
	if res.Verb != "ok" {
		t.Fatalf("итог = %+v, ожидается ok", res)
	}
	if ops.hydrateOpens != 1 {
		t.Fatalf("вызовов HydrateOpen = %d, ожидается 1 (один защищённый хендл на файл)", ops.hydrateOpens)
	}
	if ops.hydrateCloses != 1 {
		t.Fatalf("вызовов Close = %d, ожидается 1", ops.hydrateCloses)
	}
	got := hydrateJournal(ops)
	if len(got) != len(want) {
		t.Fatalf("диапазонов = %d (%v), ожидается 3", len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("диапазон %d = %q, ожидается %q", i, got[i], want[i])
		}
	}
	if len(ops.hydratedFiles) != 1 || ops.hydratedFiles[0].closes != 1 {
		t.Fatalf("файловый объект: открыто %d, закрытий %d, ожидается 1/1", len(ops.hydratedFiles), func() int {
			if len(ops.hydratedFiles) == 1 {
				return ops.hydratedFiles[0].closes
			}
			return 0
		}())
	}

	// Отказ диапазона: хендл закрыт ровно один раз, итог —
	// error code=hydrate_failed; дегидратация не начиналась (Close — до неё).
	failOps := newFakeInconsistentOps(`C:\z`)
	failOps.seedZombie(t, size, 42)
	failOps.hydrateFailOff = HydrateChunk
	resFail := RepairInconsistent(context.Background(), failOps, InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true})
	if resFail.Verb != "error" || resFail.Code != "hydrate_failed" {
		t.Fatalf("итог отказа диапазона = %+v, ожидается error code=hydrate_failed", resFail)
	}
	if failOps.hydrateOpens != 1 || failOps.hydrateCloses != 1 {
		t.Fatalf("открытий/закрытий = %d/%d, ожидается 1/1 (закрытие при выходе до последнего диапазона)", failOps.hydrateOpens, failOps.hydrateCloses)
	}
	if failOps.lastCloseSeq == 0 {
		t.Error("событие Close не зафиксировано")
	}
	if failOps.lastDehydrateSeq != 0 {
		t.Error("дегидратация выполнялась после отказа диапазона")
	}

	// Без --apply: отчёт без мутаций — файл для гидратации не открывался.
	reportOps := newFakeInconsistentOps(`C:\z`)
	reportOps.seedZombie(t, size, 42)
	resReport := RepairInconsistent(context.Background(), reportOps, InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`})
	if resReport.Verb != "report" {
		t.Fatalf("итог без --apply = %+v, ожидается report", resReport)
	}
	if reportOps.hydrateOpens != 0 {
		t.Errorf("вызовов HydrateOpen без --apply = %d, ожидается 0", reportOps.hydrateOpens)
	}
}

// TestRepairInconsistentCloseBeforeDehydrate — Close хендла гидратации
// предшествует шагам после гидратации (дегидратации): NONE-oplock-хендл,
// живущий до шага 10, ломает эксклюзивное CfOpenFileWithOplock гейта
// дегидратации в том же процессе (0x80070020 → busy → dehydrate_failed
// вместо ok; add-cfapi-dehydrate-primitive design.md D2).
func TestRepairInconsistentCloseBeforeDehydrate(t *testing.T) {
	const size = 20 << 20
	ops := newFakeInconsistentOps(`C:\z`)
	ops.seedZombie(t, size, 42)
	res := RepairInconsistent(context.Background(), ops, InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true})
	if res.Verb != "ok" {
		t.Fatalf("итог = %+v, ожидается ok (полный ремонт с дегидратацией)", res)
	}
	if ops.hydrateOpens != 1 || ops.hydrateCloses != 1 {
		t.Fatalf("открытий/закрытий = %d/%d, ожидается 1/1", ops.hydrateOpens, ops.hydrateCloses)
	}
	if ops.lastCloseSeq == 0 || ops.lastDehydrateSeq == 0 {
		t.Fatalf("события не зафиксированы: closeSeq=%d dehydrateSeq=%d", ops.lastCloseSeq, ops.lastDehydrateSeq)
	}
	if ops.lastCloseSeq > ops.lastDehydrateSeq {
		t.Errorf("хендл гидратации закрыт ПОСЛЕ дегидратации (closeSeq=%d > dehydrateSeq=%d)", ops.lastCloseSeq, ops.lastDehydrateSeq)
	}
}

// TestRepairInconsistentOpenFailure — отказ открытия: error
// code=hydrate_failed, открытий 1 (попытка), закрытий 0 (файловый объект не
// выдавался — закрывать нечего), ни одного диапазона.
func TestRepairInconsistentOpenFailure(t *testing.T) {
	const size = 20 << 20
	ops := newFakeInconsistentOps(`C:\z`)
	ops.seedZombie(t, size, 42)
	ops.hydrateOpenErr = errFake("fake: hydrate open failed")
	res := RepairInconsistent(context.Background(), ops, InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true})
	if res.Verb != "error" || res.Code != "hydrate_failed" {
		t.Fatalf("итог = %+v, ожидается error code=hydrate_failed", res)
	}
	if res.HashVerified {
		t.Error("отказ открытия: hydrated=true неверно (данных на диске нет)")
	}
	if ops.hydrateOpens != 1 {
		t.Errorf("вызовов HydrateOpen = %d, ожидается 1", ops.hydrateOpens)
	}
	if ops.hydrateCloses != 0 {
		t.Errorf("вызовов Close = %d, ожидается 0 (файловый объект не выдавался)", ops.hydrateCloses)
	}
	if n := len(hydrateJournal(ops)); n != 0 {
		t.Errorf("записей hydrate: = %d, ожидается 0 (ни одного диапазона)", n)
	}
}
