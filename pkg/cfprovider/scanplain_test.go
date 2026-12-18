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

// Тесты классификатора plain-файла и локальных каталогов вне индекса
// (change fix-cfapi-write-meta-create, группы 1–2, дефекты D1/D2):
// правило «имени нет в hub → выгрузка; имя есть — задача НИКОГДА»
// (инвариант стенда), один листинг на каталог, стартовый скан локальных
// каталогов (усыновление/создание), терминальная строка `Hub:` диагностики.
// cldapi.dll не вызывается (инвариант «Движок проверяется без CfAPI»).
//
// mutate_test_job_number: 24
package cfprovider

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// seedPlainFile — реальный plain-файл на диске + модель фильтра (localReal,
// stats): StandardInfoOf отвечает «не плейсхолдер», StatOf — размер/mtime.
func seedPlainFile(t *testing.T, p *Provider, fstore *fakeStore, rel string, size int64, mtime time.Time) string {
	t.Helper()
	local := localJoin(p.root, rel)
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatalf("mkdir parent %s: %v", rel, err)
	}
	if err := os.WriteFile(local, patternBytes(int(size)), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(local, mtime, mtime); err != nil {
			t.Fatalf("chtimes %s: %v", rel, err)
		}
	}
	fstore.mu.Lock()
	fstore.localReal[local] = true
	if fstore.stats == nil {
		fstore.stats = map[string]fakeStat{}
	}
	fstore.stats[local] = fakeStat{size: size, mtime: mtime}
	fstore.mu.Unlock()
	return local
}

// seedPlainDir — реальный локальный каталог без плейсхолдера и записи
// индекса + модель фильтра (localReal + stats{isDir}): identityPlain-каталог
// для спуска скана.
func seedPlainDir(t *testing.T, p *Provider, fstore *fakeStore, rel string) string {
	t.Helper()
	local := localJoin(p.root, rel)
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	fstore.mu.Lock()
	fstore.localReal[local] = true
	if fstore.stats == nil {
		fstore.stats = map[string]fakeStat{}
	}
	fstore.stats[local] = fakeStat{isDir: true, mtime: time.Unix(1, 0)}
	fstore.mu.Unlock()
	return local
}

// directHubChild — прямое имя пути p под каталогом base (стиль fs): false —
// сам base либо вложенный путь.
func directHubChild(p, base string) (string, bool) {
	rel := strings.Trim(p, "/")
	if base != "" {
		if !strings.HasPrefix(rel, base+"/") {
			return "", false
		}
		rel = rel[len(base)+1:]
	}
	if rel == "" || strings.Contains(rel, "/") {
		return "", false
	}
	return rel, true
}

// scanHub — составной подменный hub для тестов scanLocalOnlyDir и сквозных
// сканов (одна модель каталогов за backendLister и ingestBackend): List
// выводит прямых детей из карт fakeIngestBackend — листинг и write-API
// (Mkdir/Stat/Create/Delete) согласованы.
type scanHub struct {
	*fakeIngestBackend
	listErr error
	listMu  sync.Mutex
	listNum int
	perDir  map[string]int
}

func newScanHub(ib *fakeIngestBackend) *scanHub {
	return &scanHub{fakeIngestBackend: ib, perDir: map[string]int{}}
}

func (h *scanHub) List(ctx context.Context, dir string) ([]BackendEntry, error) {
	h.listMu.Lock()
	h.listNum++
	h.perDir[dir]++
	lerr := h.listErr
	h.listMu.Unlock()
	if lerr != nil {
		return nil, lerr
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	base := strings.Trim(dir, "/")
	seen := map[string]bool{}
	var out []BackendEntry
	collect := func(keys []string, isDir bool) {
		for _, pth := range keys {
			name, ok := directHubChild(pth, base)
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, BackendEntry{Name: name, Inode: h.inodes[pth], IsDir: isDir})
		}
	}
	dirs := make([]string, 0, len(h.dirs))
	for pth := range h.dirs {
		dirs = append(dirs, pth)
	}
	files := make([]string, 0, len(h.files))
	for pth := range h.files {
		files = append(files, pth)
	}
	collect(dirs, true)
	collect(files, false)
	return out, nil
}

func (h *scanHub) listCalls() int {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	return h.listNum
}

// setListErr — синхронизированная инъекция отказа листинга (читается
// List'ом в горутинах цикла — ревью финал M2, -race).
func (h *scanHub) setListErr(err error) {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	h.listErr = err
}

func (h *scanHub) listCallsOf(dir string) int {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	return h.perDir[dir]
}

// ---------------------------------------------------------------------------
// Группа 1: классификатор (D1).
// ---------------------------------------------------------------------------

// TestClassifyScanPlain — таблица решений классификатора (спека «Скан не
// выгружает plain-файл с именем в hub»): размер и mtime в решении не
// участвуют — любой вариант версии при имени в hub даёт Keep; Held берёт
// журнал/идущая выгрузка ДО проверки hub; Unproven — ошибка листинга;
// ReadOnly — режим без записи.
func TestClassifyScanPlain(t *testing.T) {
	base := baseTime()
	const rel = "/witness.bin"

	newCase := func(t *testing.T) (*Provider, *fakeStore) {
		t.Helper()
		p, _, _, fstore, _, _ := newIngestTestProvider(t)
		p.backend = &fakeBackend{dirs: map[string][]BackendEntry{}}
		return p, fstore
	}
	hubEntry := func(size int64, mtime time.Time) BackendEntry {
		return BackendEntry{Name: "witness.bin", Inode: 41, Size: size, MtimeSec: int64(mtime.Unix()), MtimeNsec: uint32(mtime.Nanosecond())}
	}

	t.Run("name not in hub -> upload", func(t *testing.T) {
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		if d := p.classifyScanPlain(rel, false, nil); d != scanPlainUpload {
			t.Fatalf("decision = %v, ожидается Upload", d)
		}
	})
	for _, tc := range []struct {
		name      string
		localSize int64
		localMt   time.Time
		hubSize   int64
		hubMt     time.Time
	}{
		{"versions equal", 5, base, 5, base},
		{"local newer 10s, equal size", 5, base.Add(10 * time.Second), 5, base},
		{"local newer 10s, other size", 6, base.Add(10 * time.Second), 5, base},
		{"local newer 4 days (stend case)", 5, base.Add(96 * time.Hour), 5, base},
		{"local older 10s", 5, base.Add(-10 * time.Second), 5, base},
		{"size diverged within slack", 6, base.Add(time.Second), 5, base},
	} {
		t.Run("in hub, "+tc.name+" -> keep", func(t *testing.T) {
			p, fstore := newCase(t)
			p.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": {hubEntry(tc.hubSize, tc.hubMt)}}}
			seedPlainFile(t, p, fstore, rel, tc.localSize, tc.localMt)
			if d := p.classifyScanPlain(rel, true, nil); d != scanPlainKeep {
				t.Fatalf("decision = %v, ожидается Keep (%s)", d, tc.name)
			}
		})
	}
	t.Run("hub listing error -> unproven", func(t *testing.T) {
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		if d := p.classifyScanPlain(rel, false, errFake("fake: hub unavailable")); d != scanPlainUnproven {
			t.Fatalf("decision = %v, ожидается Unproven", d)
		}
	})
	t.Run("journal pending upload -> held", func(t *testing.T) {
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		j := withJournal(t, p)
		if err := j.Add(JournalOp{Type: OpUpload, Path: rel}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		if d := p.classifyScanPlain(rel, false, nil); d != scanPlainHeld {
			t.Fatalf("decision = %v, ожидается Held (журнал ведёт путь)", d)
		}
	})
	t.Run("active upload, no journal -> held", func(t *testing.T) {
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		h := &uploadHandle{}
		p.trackUpload(strings.ToLower(rel), h)
		defer p.untrackUpload(strings.ToLower(rel), h) // реальный хендл (ревью NIT 13)
		if d := p.classifyScanPlain(rel, false, nil); d != scanPlainHeld {
			t.Fatalf("decision = %v, ожидается Held (идущая выгрузка)", d)
		}
	})
	t.Run("journal delete -> held", func(t *testing.T) {
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		j := withJournal(t, p)
		if err := j.Add(JournalOp{Type: OpDelete, Path: rel}); err != nil {
			t.Fatalf("journal add: %v", err)
		}
		if d := p.classifyScanPlain(rel, false, nil); d != scanPlainHeld {
			t.Fatalf("decision = %v, ожидается Held (журнал OpDelete)", d)
		}
	})
	t.Run("name in hub occupied by dir -> keep", func(t *testing.T) {
		// Спека «Имя в hub занято каталогом»: запись hub с именем
		// plain-файла — каталог; задача не ставится, записи не изменяются.
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
			"/": {{Name: "witness.bin", Inode: 77, IsDir: true, MtimeSec: 1}},
		}}
		if d := p.classifyScanPlain(rel, true, nil); d != scanPlainKeep {
			t.Fatalf("decision = %v, ожидается Keep (имя занято каталогом)", d)
		}
	})
	t.Run("read-only -> readonly", func(t *testing.T) {
		p, fstore := newCase(t)
		seedPlainFile(t, p, fstore, rel, 5, base)
		p.readOnly = true
		if d := p.classifyScanPlain(rel, false, nil); d != scanPlainReadOnly {
			t.Fatalf("decision = %v, ожидается ReadOnly", d)
		}
	})
}

// TestRunLocalScanPlainHubNameKept — спека «Повторный проход без изменений»
// и инвариант D1: plain-файл вне индекса с именем в hub (size+mtime равны) —
// задач нет, журнал пуст, записи индекса нет, конверсий 0, локальный файл не
// изменён; листинг каталога — один на проход (переоценка design.md Risks:
// повторный проход не ставит задач и не мутирует).
func TestRunLocalScanPlainHubNameKept(t *testing.T) {
	root := t.TempDir()
	base := baseTime()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "kept.bin", Inode: 41, Size: 5, MtimeSec: int64(base.Unix()), MtimeNsec: uint32(base.Nanosecond())}},
	}}
	store := newFakeStore()
	p, idx := newTestProvider(t, root, backend, store)
	j := withJournal(t, p)
	ib := newFakeIngestBackend(&opLog{})
	p.ibackend = ib
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	local := seedPlainFile(t, p, store, "/kept.bin", 5, base)
	before, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	assertNoTask(t, db.reqs)
	if j.Len() != 0 {
		t.Errorf("журнал не пуст: %+v", j.Ops())
	}
	if _, known := idx.LookupPath("/kept.bin"); known {
		t.Error("kept.bin попал в индекс")
	}
	if n := len(store.convertCalls()); n != 0 {
		t.Errorf("конверсий = %d, ожидается 0", n)
	}
	if n := ib.creates; n != 0 {
		t.Errorf("creates = %d, ожидается 0", n)
	}
	if n := backend.listCalls(); n != 1 {
		t.Errorf("listCalls = %d, ожидается 1 (один листинг каталога за проход)", n)
	}
	after, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Errorf("локальный файл изменён: size %d → %d, mtime %v → %v", before.Size(), after.Size(), before.ModTime(), after.ModTime())
	}

	// Повторный проход: без изменений (новых задач и мутаций нет); листинг
	// каталога — снова один на проход (спека MODIFIED «Сверка при старте»:
	// «не более одного на каталог за проход скана»).
	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("повторный RunLocalScan: %v", err)
	}
	assertNoTask(t, db.reqs)
	if j.Len() != 0 {
		t.Errorf("повторный проход изменил журнал: %+v", j.Ops())
	}
	if n := backend.listCalls(); n != 2 {
		t.Errorf("listCalls после повторного прохода = %d, ожидается 2 (по одному на проход)", n)
	}
}

// TestRunLocalScanPlainHubNameNeverQueued — инвариант стенда (спека «Имя в
// hub, локаль новее/равны/старше, размер в допуске»): задача выгрузки для
// plain-файла с именем в hub не ставится НИ при каком размере и mtime;
// по одной строке [scan_plain_kept] reason=name_in_hub на файл за проход.
func TestRunLocalScanPlainHubNameNeverQueued(t *testing.T) {
	base := baseTime()
	for _, tc := range []struct {
		name      string
		localSize int64
		localMt   time.Time
		hubSize   int64
		hubMt     time.Time
	}{
		{"local newer 10s, equal size", 5, base.Add(10 * time.Second), 5, base},
		{"local newer 10s, other size", 7, base.Add(10 * time.Second), 5, base},
		{"local newer 4 days (stend case)", 5, base.Add(96 * time.Hour), 5, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			backend := &fakeBackend{dirs: map[string][]BackendEntry{
				"/": {{Name: "stale.bin", Inode: 41, Size: tc.hubSize, MtimeSec: int64(tc.hubMt.Unix()), MtimeNsec: uint32(tc.hubMt.Nanosecond())}},
			}}
			store := newFakeStore()
			p, _ := newTestProvider(t, root, backend, store)
			j := withJournal(t, p)
			ib := newFakeIngestBackend(&opLog{})
			p.ibackend = ib
			db := newIngestDebouncer(time.Millisecond, wallClock{})
			p.ingestDb = db

			seedPlainFile(t, p, store, "/stale.bin", tc.localSize, tc.localMt)

			prev := logger.Level
			logger.SetLevel(logrus.DebugLevel)
			defer logger.SetLevel(prev)
			hook := &logCapture{}
			logger.AddHook(hook)

			if err := p.RunLocalScan(context.Background()); err != nil {
				t.Fatalf("RunLocalScan: %v", err)
			}
			assertNoTask(t, db.reqs)
			if j.Len() != 0 {
				t.Errorf("журнал не пуст: %+v", j.Ops())
			}
			if n := ib.creates; n != 0 {
				t.Errorf("creates = %d, ожидается 0", n)
			}
			if n := hook.count("[scan_plain_kept] reason=name_in_hub"); n != 1 {
				t.Errorf("строк [scan_plain_kept] reason=name_in_hub = %d, ожидается 1", n)
			}
		})
	}
}

// TestRunLocalScanListingOncePerDirectory — спека MODIFIED «Сверка при
// старте»: листинг hub — только для каталогов с plain-файлами вне индекса,
// по одному на каталог за проход; каталог только с known-плейсхолдерами
// листингов не даёт.
func TestRunLocalScanListingOncePerDirectory(t *testing.T) {
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/a": {},
		"/b": {},
		// "/c" в листинге нет: листинг каталога с known-плейсхолдерами —
		// ошибка фикстуры, тест поймал бы его третьим вызовом.
	}}
	store := newFakeStore()
	p, _ := newTestProvider(t, root, backend, store)
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	// Каталоги a и b — known: BFS спускается; plain-файлы внутри требуют
	// листинга ровно по одному на каталог.
	seedDir(t, p, store, "/a", 101)
	seedDir(t, p, store, "/b", 102)
	seedDir(t, p, store, "/c", 103)
	seedPlaceholder(t, p, store, "/c/known.bin", 104, 3, baseTime(), true, false)
	seedPlainFile(t, p, store, "/a/one.txt", 3, baseTime())
	seedPlainFile(t, p, store, "/a/two.txt", 4, baseTime())
	seedPlainFile(t, p, store, "/b/three.txt", 5, baseTime())

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	if n := backend.listCalls(); n != 2 {
		t.Errorf("listCalls = %d, ожидается 2 (по одному на /a и /b, /c без plain-файлов не листится)", n)
	}
}

// ---------------------------------------------------------------------------
// Группа 2: локальные каталоги вне индекса (D2).
// ---------------------------------------------------------------------------

// TestScanLocalOnlyDirOutcomes — таблица исходов scanLocalOnlyDir (спека
// «Стартовый скан локальных каталогов вне индекса»): создания/усыновления/
// конфликты/отказы, правило журнала notifyDirCreate (EIO — OpMkdir, EACCES —
// без журнала), гард журнала и ibackend.
func TestScanLocalOnlyDirOutcomes(t *testing.T) {
	newCase := func(t *testing.T) (*Provider, *scanHub, *fakeIngestBackend, *fakeStore, *Index, *Journal, *opLog) {
		t.Helper()
		p, ib, _, fstore, idx, j, log := newReconcileProvider(t)
		hub := newScanHub(ib)
		p.backend = hub
		return p, hub, ib, fstore, idx, j, log
	}
	seedLoc := func(t *testing.T, p *Provider, fstore *fakeStore) string {
		t.Helper()
		return seedPlainDir(t, p, fstore, "/loc")
	}

	t.Run("absent in hub -> created", func(t *testing.T) {
		p, hub, ib, fstore, idx, _, _ := newCase(t)
		seedLoc(t, p, fstore)
		hub.dirs["/"] = false // корень известен листеру (пустой)

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); !ok {
			t.Fatal("scanLocalOnlyDir = false, ожидается true (создан)")
		}
		if n := ib.mkdirs; n != 1 {
			t.Errorf("mkdirs = %d, ожидается 1", n)
		}
		conv := fstore.convertCalls()
		if len(conv) != 1 {
			t.Fatalf("конверсий = %d, ожидается 1", len(conv))
		}
		if conv[0].flags != cfapi.ConvertFlagMarkInSync {
			t.Errorf("флаги конверсии = 0x%x, ожидается MARK_IN_SYNC", conv[0].flags)
		}
		ino := ib.inodeOf("/loc")
		if got, ok := idx.Path(ino); !ok || got != "/loc" {
			t.Errorf("idx.Path(%d) = (%q, %v), ожидается /loc", ino, got, ok)
		}
		// Повторный проход: каталог уже в индексе — скан его не трогает
		// (LookupPath известен — ветка known до scanLocalOnlyDir), здесь
		// проверяется сам примитив: повторный вызов больше не создаёт.
	})
	t.Run("dir in hub -> adopted", func(t *testing.T) {
		p, _, ib, fstore, idx, _, _ := newCase(t)
		seedLoc(t, p, fstore)
		ib.mu.Lock()
		ib.dirs["/loc"] = true
		ib.inodes["/loc"] = 55
		ib.mu.Unlock()

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); !ok {
			t.Fatal("scanLocalOnlyDir = false, ожидается true (усыновлён)")
		}
		if n := ib.mkdirs; n != 0 {
			t.Errorf("mkdirs = %d, ожидается 0 (усыновление без мутаций)", n)
		}
		if got, ok := idx.Path(55); !ok || got != "/loc" {
			t.Errorf("idx.Path(55) = (%q, %v), ожидается /loc", got, ok)
		}
	})
	t.Run("name occupied by file -> conflict", func(t *testing.T) {
		p, _, ib, fstore, idx, j, _ := newCase(t)
		seedLoc(t, p, fstore)
		ib.mu.Lock()
		ib.files["/loc"] = []byte("hub file")
		ib.inodes["/loc"] = 66
		ib.mu.Unlock()

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); ok {
			t.Fatal("scanLocalOnlyDir = true, ожидается false (имя занято файлом hub)")
		}
		if n := ib.mkdirs; n != 0 {
			t.Errorf("mkdirs = %d, ожидается 0", n)
		}
		if n := len(fstore.convertCalls()); n != 0 {
			t.Errorf("конверсий = %d, ожидается 0", n)
		}
		if j.Len() != 0 {
			t.Errorf("журнал не пуст: %+v", j.Ops())
		}
		if _, ok := idx.LookupPath("/loc"); ok {
			t.Error("конфликт попал в индекс")
		}
	})
	t.Run("mkdir EIO -> journal mkdir", func(t *testing.T) {
		p, _, ib, fstore, _, j, _ := newCase(t)
		seedLoc(t, p, fstore)
		ib.mkdirErr = syscall.EIO

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); ok {
			t.Fatal("scanLocalOnlyDir = true, ожидается false (отказ Mkdir)")
		}
		if !j.HasPending(OpMkdir, "/loc") {
			t.Error("OpMkdir не поставлен в журнал (транзиентная ошибка)")
		}
	})
	t.Run("mkdir EACCES -> no journal", func(t *testing.T) {
		p, _, ib, fstore, _, j, _ := newCase(t)
		seedLoc(t, p, fstore)
		ib.mkdirErr = syscall.EACCES

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); ok {
			t.Fatal("scanLocalOnlyDir = true, ожидается false (перманентный отказ)")
		}
		if j.Len() != 0 {
			t.Errorf("журнал не пуст при перманентной ошибке: %+v", j.Ops())
		}
	})
	t.Run("journal holds mkdir -> no call", func(t *testing.T) {
		p, _, ib, fstore, _, j, _ := newCase(t)
		seedLoc(t, p, fstore)
		if err := j.Add(JournalOp{Type: OpMkdir, Path: "/loc"}); err != nil {
			t.Fatalf("journal add: %v", err)
		}

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); ok {
			t.Fatal("scanLocalOnlyDir = true, ожидается false (журнал ведёт каталог)")
		}
		if n := ib.mkdirs; n != 0 {
			t.Errorf("mkdirs = %d, ожидается 0 (повтор ведёт replayer)", n)
		}
	})
	t.Run("convert failed -> false, mkdir journaled", func(t *testing.T) {
		// Спека «…или его конверсия вернули ошибку» (ревью M8): отказ
		// конверсии — Warn [scan_local_dir], каталог не в индексе, правило
		// журнала notifyDirCreate (транзиентная — OpMkdir).
		p, _, ib, fstore, idx, j, _ := newCase(t)
		seedLoc(t, p, fstore)
		cfs := &convertFailStore{
			fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}, stats: fstore.stats},
			failPaths: map[string]error{localJoin(p.root, "/loc"): errFake("fake: convert failed")},
		}
		p.store = cfs

		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); ok {
			t.Fatal("scanLocalOnlyDir = true, ожидается false (отказ конверсии)")
		}
		if n := ib.mkdirs; n != 1 {
			t.Errorf("mkdirs = %d, ожидается 1 (создание прошло, конверсия отказала)", n)
		}
		if _, ok := idx.LookupPath("/loc"); ok {
			t.Error("каталог с отказавшей конверсией попал в индекс")
		}
		if !j.HasPending(OpMkdir, "/loc") {
			t.Error("OpMkdir не поставлен в журнал (транзиентный отказ конверсии)")
		}
	})
	t.Run("no ibackend -> false", func(t *testing.T) {
		p, _, _, fstore, _, _, _ := newCase(t)
		seedLoc(t, p, fstore)
		p.ibackend = nil
		if ok := p.scanLocalOnlyDir(context.Background(), "/loc", nil); ok {
			t.Fatal("scanLocalOnlyDir = true, ожидается false (нет write-API)")
		}
	})
}

// TestPlainHubStatus — строка диагностики `Hub:` (спека «Диагностика
// plain-файла в статусе записи», change fix-cfapi-write-meta-create,
// задача 7.2): решение скана — только по факту имени; соотношение версий
// (compareVersion) — только описание; строки байт-в-байт по формату.
func TestPlainHubStatus(t *testing.T) {
	base := baseTime()
	entry := func(size int64, mt time.Time) BackendEntry {
		return BackendEntry{Name: "plain.bin", Inode: 41, Size: size, MtimeSec: int64(mt.Unix()), MtimeNsec: uint32(mt.Nanosecond())}
	}
	const suffix = "not uploaded by the scan (only a change made while serve is running is uploaded)"
	for _, tc := range []struct {
		name       string
		size       int64
		mtime      time.Time
		localIsDir bool
		inHub      bool
		e          BackendEntry
		err        error
		want       string
		wantSub    []string
	}{
		{"local newer", 5, base.Add(10 * time.Second), false, true, entry(5, base), nil,
			"name in hub; local newer; " + suffix, nil},
		{"versions equal", 5, base, false, true, entry(5, base), nil,
			"name in hub; local equal; " + suffix, nil},
		{"local older", 5, base.Add(-10 * time.Second), false, true, entry(5, base), nil,
			"name in hub; local older; " + suffix, nil},
		{"size diverged within slack", 6, base.Add(time.Second), false, true, entry(5, base), nil,
			"name in hub; local same time, different size; " + suffix, nil},
		{"name not in hub", 5, base, false, false, BackendEntry{}, nil,
			"name not in hub; the scan uploads it as a new file", nil},
		{"plain catalog not in hub", 0, base, true, false, BackendEntry{}, nil,
			"name not in hub; the scan creates the directory in the backend", nil},
		{"hub entry is a directory", 5, base, false, true, BackendEntry{Name: "plain.bin", IsDir: true}, nil,
			"name in hub is a directory; not uploaded by the scan", nil},
		{"hub listing failed", 5, base, false, false, BackendEntry{}, errFake("fake: hub unavailable"),
			"", []string{"not checked (hub listing failed: fake: hub unavailable)", "the scan uploads nothing until the listing succeeds"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PlainHubStatus(tc.size, tc.mtime, tc.localIsDir, tc.inHub, tc.e, tc.err)
			if tc.want != "" {
				if got != tc.want {
					t.Fatalf("PlainHubStatus = %q, ожидается %q", got, tc.want)
				}
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("PlainHubStatus = %q, ожидается подстрока %q", got, sub)
				}
			}
		})
	}
}

// TestRunLocalScanDescendsLocalOnlyDir — спека «Вложенные новые каталоги и
// имя вне ASCII»: два уровня новых каталогов, в глубине файл с именем вне
// ASCII размером больше порции выгрузки; после RunLocalScan — задание с
// ключом полного пути, оба каталога созданы в backend и внесены в индекс;
// листинг каждого каталога не более одного раза.
func TestRunLocalScanDescendsLocalOnlyDir(t *testing.T) {
	root := t.TempDir()
	ib := newFakeIngestBackend(&opLog{})
	hub := newScanHub(ib)
	store := newFakeStore()
	p, idx := newTestProvider(t, root, hub, store)
	p.ibackend = ib // write-API создания каталогов (scanLocalOnlyDir)
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	seedPlainDir(t, p, store, "/offline")
	seedPlainDir(t, p, store, "/offline/sub")
	seedPlainFile(t, p, store, "/offline/sub/данные.bin", int64(p.ingestBlockSize())+1, baseTime())

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	var got ingestTask
	select {
	case got = <-db.reqs:
	default:
		t.Fatal("задание выгрузки не поставлено")
	}
	if got.key != "/offline/sub/данные.bin" {
		t.Errorf("ключ задания = %q, ожидается /offline/sub/данные.bin", got.key)
	}
	for _, d := range []string{"/offline", "/offline/sub"} {
		if !ib.hasDir(d) {
			t.Errorf("каталог %s не создан в backend", d)
		}
		ino := ib.inodeOf(d)
		if gotPath, ok := idx.Path(ino); !ok || gotPath != d {
			t.Errorf("idx.Path(%d) = (%q, %v), ожидается %s", ino, gotPath, ok, d)
		}
	}
	if n := hub.listCallsOf("/"); n != 1 {
		t.Errorf("листинг / вызван %d раз, ожидается 1", n)
	}
	if n := hub.listCallsOf("/offline"); n != 1 {
		t.Errorf("листинг /offline вызван %d раз, ожидается 1", n)
	}
	if n := hub.listCallsOf("/offline/sub"); n != 1 {
		t.Errorf("листинг /offline/sub вызван %d раз, ожидается 1", n)
	}

	// Повторный проход (спека «Повторный проход», ревью M8): каталоги уже
	// в индексе — повторного создания в backend и конверсии каталогов нет.
	mkdirs0 := ib.mkdirs
	dirConv0 := 0
	for _, c := range store.convertCalls() {
		if c.isDir {
			dirConv0++
		}
	}
	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("повторный RunLocalScan: %v", err)
	}
	if n := ib.mkdirs; n != mkdirs0 {
		t.Errorf("повторный проход создал каталоги: mkdirs %d → %d", mkdirs0, n)
	}
	dirConv := 0
	for _, c := range store.convertCalls() {
		if c.isDir {
			dirConv++
		}
	}
	if dirConv != dirConv0 {
		t.Errorf("повторный проход конвертировал каталоги: %d → %d", dirConv0, dirConv)
	}
}

// TestScanQueuedUploadHonorsSourceGuard — инвариант 4 (спека «Файл открыт на
// запись»): задача скана идёт через queueUpload в общий runIngest; файл,
// открытый на запись (проба ingestWriterProbe подменена), откладывается БЕЗ
// записи в backend: намерение OpUpload остаётся в журнале, маркер
// ingest_source_unstable; повторный скан путь не дублирует (строка итога
// journal-held=1); после снятия пробы replayer выгружает файл байт-в-байт.
// Тест-хуков в обход гварда в код нет — подмена только уровня пакета.
func TestScanQueuedUploadHonorsSourceGuard(t *testing.T) {
	p, backend, _, fstore, _, _ := newIngestTestProvider(t)
	j := withJournal(t, p)
	p.journalRetryBase = 10 * time.Millisecond
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister // hasDataPath + листинг корня (имени нет в hub)
	local := seedPlainFile(t, p, fstore, "/witness.bin", 9, baseTime())
	data, err := os.ReadFile(local)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	orig := ingestWriterProbe
	ingestWriterProbe = func(path string) error {
		if strings.EqualFold(path, local) {
			return errFake("fake: writer present")
		}
		return orig(path)
	}
	defer func() { ingestWriterProbe = orig }()

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())
	p.dispatch = d
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.startIngestPool(ctx, d)

	if err := p.RunLocalScan(ctx); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	waitFor(t, func() bool {
		return hook.count("ingest_source_unstable") >= 1 && j.HasPending(OpUpload, "/witness.bin")
	})
	if n := backend.creates; n != 0 {
		t.Errorf("creates = %d, ожидается 0 (гвард полноты источника)", n)
	}

	// Повторный скан: путь удержан журналом — новых задач нет.
	if err := p.RunLocalScan(ctx); err != nil {
		t.Fatalf("повторный RunLocalScan: %v", err)
	}
	waitFor(t, func() bool { return hook.count("journal-held=1") >= 1 })

	// Проба снята: replayer (журнал, base 10 мс) доводит выгрузку до
	// backend; кулдаун пути снимается напрямую (строк исхода unstable
	// больше не ждём).
	ingestWriterProbe = orig
	p.blockedMu.Lock()
	delete(p.blockedUntil, strings.ToLower("/witness.bin"))
	p.blockedMu.Unlock()
	waitFor(t, func() bool { return bytes.Equal(backend.content("/witness.bin"), data) })
	waitFor(t, func() bool { return j.Len() == 0 })

	stopProvider(t, p)
	p.wg.Wait()
}

// TestRunLocalScanOfflineCreatedFileUploadedAfterStart — регрессионный
// сквозной тест спеки «Файл создан при остановленном serve» (дефект D2):
// witness.bin в корне и offline/a.bin, offline/sub/данные.bin в новых
// каталогах, составной hub с пустым корнем; после старта пула и
// RunLocalScan всё выгружено байт-в-байт, каталоги и файлы в индексе, пути
// отмечены плейсхолдерами в модели store.
func TestRunLocalScanOfflineCreatedFileUploadedAfterStart(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	j := withJournal(t, p)
	ib := backend
	hub := newScanHub(ib)
	p.backend = hub
	p.ibackend = hub

	// Каталоги offline — новые локальные каталоги вне индекса (модель
	// фильтра: identityPlain-каталоги для спуска скана).
	seedPlainDir(t, p, fstore, "/offline")
	seedPlainDir(t, p, fstore, "/offline/sub")
	contents := map[string][]byte{}
	for rel, size := range map[string]int{
		"/witness.bin":            1234,
		"/offline/a.bin":          2000,
		"/offline/sub/данные.bin": 4001,
	} {
		local := seedPlainFile(t, p, fstore, rel, int64(size), baseTime())
		data, err := os.ReadFile(local)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		contents[rel] = data
	}

	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())
	p.dispatch = d
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.startIngestPool(ctx, d)

	if err := p.RunLocalScan(ctx); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	for rel, data := range contents {
		waitFor(t, func() bool { return bytes.Equal(hub.content(rel), data) })
	}
	for _, rel := range []string{"/witness.bin", "/offline", "/offline/sub", "/offline/a.bin", "/offline/sub/данные.bin"} {
		waitFor(t, func() bool {
			_, ok := idx.LookupPath(rel)
			return ok
		})
	}
	// Путь отмечен плейсхолдером в модели store (карта local заполняется
	// convert-примитивом replace-after-upload; StateOf здесь не годится —
	// localReal регистрации plain-источника имеет приоритет в модели).
	for _, rel := range []string{"/witness.bin", "/offline/a.bin", "/offline/sub/данные.bin"} {
		waitFor(t, func() bool {
			fstore.mu.Lock()
			defer fstore.mu.Unlock()
			_, isPh := fstore.local[localJoin(p.root, rel)]
			return isPh
		})
	}
	// Повторные выгрузки воссозданных плейсхолдеров (watcher классифицирует
	// их как plain) дописывают намерение на время задачи — ждём опустошения.
	waitFor(t, func() bool { return j.Len() == 0 })

	stopProvider(t, p)
	p.wg.Wait()
}

// TestRunLocalScanPlainHubDirNameKept — спека «Имя в hub занято каталогом»
// на уровне скана (ревью M8): plain-файл, чьё имя в листинге hub занято
// каталогом, не ставится в выгрузку — задача НИКОГДА при имени в hub;
// записи не изменяются, маркер [scan_plain_kept] записан.
func TestRunLocalScanPlainHubDirNameKept(t *testing.T) {
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "held.bin", Inode: 77, IsDir: true, MtimeSec: 1}},
	}}
	store := newFakeStore()
	p, _ := newTestProvider(t, root, backend, store)
	j := withJournal(t, p)
	ib := newFakeIngestBackend(&opLog{})
	p.ibackend = ib
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	seedPlainFile(t, p, store, "/held.bin", 5, baseTime())

	prev := logger.Level
	logger.SetLevel(logrus.DebugLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	assertNoTask(t, db.reqs)
	if j.Len() != 0 {
		t.Errorf("журнал не пуст: %+v", j.Ops())
	}
	if n := ib.creates; n != 0 {
		t.Errorf("creates = %d, ожидается 0", n)
	}
	if n := hook.count("[scan_plain_kept] reason=name_in_hub"); n != 1 {
		t.Errorf("строк [scan_plain_kept] reason=name_in_hub = %d, ожидается 1", n)
	}
}
