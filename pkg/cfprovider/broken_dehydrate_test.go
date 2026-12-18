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

// Стык дегидрат-примитива и реестра битых плейсхолдеров (change
// fix-cfapi-fetch-fail-fast, группа 9, design.md D13): помеченная цель не
// дегидрируется — облачные слайсы отсутствуют, локальная копия может быть
// единственной; снятие метки возвращает цель общим гейтам примитива.
package cfprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// mutate_test_job_number: 16
func TestBrokenRegistryDehydrateBlocker(t *testing.T) {
	stateDir := t.TempDir()

	// serve-реестр ставит метку /tree/a.bin, журнал закрыт
	w, err := NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	mark := BrokenMark{Ino: 42, Path: "/tree/a.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := w.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	journalPath := BrokenJournalPath(stateDir)
	before, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("read broken journal: %v", err)
	}

	// read-only реестр CLI-процесса + фейковые ops
	reg, err := LoadBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	defer reg.Close()
	ops := struct {
		*fakeDehydrateOps
		*BrokenRegistry
	}{newFakeDehydrateOps(), reg}
	tree, treeRoot := setupDehydrateTree(t, ops.fakeDehydrateOps, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(7, cfapi.PinStateUnpinned)},
	})
	ops.index[filepath.Join(tree, "a.bin")] = 42
	ops.indexPaths[42] = "/tree/a.bin"
	ops.index[filepath.Join(tree, "b.bin")] = 7
	ops.indexPaths[7] = "/tree/b.bin"

	// путь метки в ином регистре блокируется (сравнение регистронезависимое)
	if reason, blocked := ops.Blocked("/TREE/A.BIN"); !blocked || reason != DehydrateCodePlaceholderBroken {
		t.Fatalf("Blocked(/TREE/A.BIN) = (%q, %v), want (placeholder_broken, true)", reason, blocked)
	}

	var buf bytes.Buffer
	code := RunDehydrate(context.Background(), ops, DehydrateOptions{Path: tree, Root: treeRoot, Recursive: true, Parallel: 1, Out: &buf})
	if code != 1 {
		t.Fatalf("код выхода = %d, ожидается 1 (есть state=failed): %q", code, buf.String())
	}
	out := buf.String()
	blocked := filepath.Join(tree, "a.bin")
	if !strings.Contains(out, "file index=0 state=failed code=placeholder_broken size=100 path="+blocked) {
		t.Fatalf("строка отказа с code=placeholder_broken отсутствует: %q", out)
	}
	if !strings.Contains(out, "file index=1 state=ok size=40") {
		t.Fatalf("соседняя цель не обработана: %q", out)
	}
	if n := ops.countVerbs("open_gate"); n != 1 {
		t.Errorf("открытий гейта = %d, ожидается 1 (только сосед; блокированная цель не мутируется)", n)
	}
	for _, c := range ops.calls() {
		if strings.HasPrefix(c, "snapshot "+blocked) || strings.HasPrefix(c, "update "+blocked) ||
			strings.HasPrefix(c, "unpin "+blocked) || strings.HasPrefix(c, "convert "+blocked) {
			t.Errorf("мутация/снимок блокированной цели: %q (журнал: %v)", c, ops.calls())
		}
	}
	// broken.journal побайтно не изменён прогоном дегидратации (I5)
	after, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("reread broken journal: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("broken.journal изменён:\n%q\n%q", before, after)
	}

	// снятие метки реестром записи (надгробие): read-only реестр, открытый
	// после снятия, метки не видит — цель уходит общим гейтам
	w2, err := NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(2): %v", err)
	}
	if cleared, err := w2.ClearPath("/tree/a.bin"); err != nil || !cleared {
		t.Fatalf("ClearPath = %v, %v", cleared, err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}
	reg2, err := LoadBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry(2): %v", err)
	}
	defer reg2.Close()
	if _, blocked := reg2.Blocked("/tree/a.bin"); blocked {
		t.Fatal("метка не снята надгробием")
	}
	ops2 := struct {
		*fakeDehydrateOps
		*BrokenRegistry
	}{newFakeDehydrateOps(), reg2}
	tree2, treeRoot2 := setupDehydrateTree(t, ops2.fakeDehydrateOps, map[string]fakeDehydrateFile{
		"a.bin": {attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)},
		"b.bin": {attrs: fakeAttrHydrated, size: 40, mtime: testMtime, ph: hydratedPh(7, cfapi.PinStateUnpinned)},
	})
	ops2.index[filepath.Join(tree2, "a.bin")] = 42
	ops2.indexPaths[42] = "/tree/a.bin"
	ops2.index[filepath.Join(tree2, "b.bin")] = 7
	ops2.indexPaths[7] = "/tree/b.bin"
	var buf2 bytes.Buffer
	code2 := RunDehydrate(context.Background(), ops2, DehydrateOptions{Path: tree2, Root: treeRoot2, Recursive: true, Parallel: 1, Out: &buf2})
	if code2 != 0 {
		t.Fatalf("код выхода после снятия метки = %d, ожидается 0: %q", code2, buf2.String())
	}
	if n := ops2.countVerbs("open_gate"); n != 2 {
		t.Errorf("гейтов открыто = %d, ожидается 2 (обе цели ушли общим гейтам)", n)
	}

	// nil-реестр — не blocked (ops без реестра не блокируют цели)
	var nilReg *BrokenRegistry
	if _, blocked := nilReg.Blocked("/tree/a.bin"); blocked {
		t.Fatal("(*BrokenRegistry)(nil).Blocked вернул blocked")
	}
}

// TestBrokenRegistryBlockedConcurrentWithAppend — гонка: 4 горутины зовут
// SyncIfDue + Blocked read-only реестра (syncEvery = 0 — каждый вызов due,
// чтение прироста на каждой итерации), параллельно другой процесс дописывает
// в журнал ФИКСИРОВАННОЕ число полных записей меток. Оба пути реестра —
// чтение прироста (applyJournal) и lookup по картам (LookupPath) — обязаны
// быть согласованы мьютексом: мутант «снят mutex в Sync» даёт DATA RACE.
func TestBrokenRegistryBlockedConcurrentWithAppend(t *testing.T) {
	dir := t.TempDir()
	jPath := BrokenJournalPath(dir)
	w, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	seed := BrokenMark{Ino: 31, Path: "/race/seed.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := w.Mark(seed); err != nil {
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
	reg.syncEvery = 0 // каждый SyncIfDue — due: максимальная конкуренция чтений

	const writerRecords = 200
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() { // другой процесс: фиксированное число полных записей меток
		defer writerWG.Done()
		for i := 0; i < writerRecords; i++ {
			rec, err := json.Marshal(brokenRecord{BrokenMark: BrokenMark{
				Ino:    uint64(1000 + i),
				Path:   fmt.Sprintf("/race/n%d.bin", i),
				Reason: BrokenReasonObjectMissing,
				Since:  time.Now(),
			}})
			if err != nil {
				t.Errorf("marshal mark %d: %v", i, err)
				return
			}
			f, err := os.OpenFile(jPath, os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				t.Errorf("writer open: %v", err)
				return
			}
			if _, err := f.Write(append(rec, '\n')); err != nil {
				t.Errorf("writer append: %v", err)
			}
			if err := f.Close(); err != nil {
				t.Errorf("writer close: %v", err)
			}
		}
	}()

	const readers = 4
	const rounds = 300
	var readersWG sync.WaitGroup
	for g := 0; g < readers; g++ {
		readersWG.Add(1)
		go func(g int) {
			defer readersWG.Done()
			for i := 0; i < rounds; i++ {
				// SyncIfDue (чтение прироста) + Blocked (lookup по картам)
				if err := reg.SyncIfDue(); err != nil {
					t.Errorf("SyncIfDue: %v", err)
				}
				// поиск регистронезависимый: после синхронизации путь может совпасть с записью писателя — исход Blocked здесь не проверяется (тест смотрит только гонки)
				_, _ = reg.Blocked(fmt.Sprintf("/race/N%d.bin", i))
			}
		}(g)
	}
	readersWG.Wait()
	writerWG.Wait()

	// писатель дописал всё: подхват доводит реестр до конца файла
	if err := reg.SyncIfDue(); err != nil {
		t.Fatalf("SyncIfDue: %v", err)
	}
	if _, blocked := reg.Blocked("/race/n0.bin"); !blocked {
		t.Fatal("метка n0, дописанная параллельным процессом, не видна после подхвата")
	}
	if _, blocked := reg.Blocked("/race/seed.bin"); !blocked {
		t.Fatal("исходная метка потеряна при конкурентных вызовах")
	}
}
