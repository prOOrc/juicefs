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

// Тесты точек входа обхода и согласования с применителем
// (add-cfapi-events-consumer, задачи 6.1/7.1, design.md D13–D15): RunWalk
// (реентерабельность/эксклюзивность), RunLocalScan (локальная часть сверки
// без листинга hub), StartWalk без подписки (одноразовый, как прежде),
// журнал касаний (пропуск затронутых путей, предки, переполнение с
// перезапуском), предохранитель устаревшего листинга, призраки. Логика —
// на подменных lister/store без cldapi.dll (инвариант «Движок проверяется
// без CfAPI»).
package cfprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// ---------------------------------------------------------------------------
// Фикстуры.
// ---------------------------------------------------------------------------

// gatedBackend — backendLister с «шлюзом»: листинг dir блокируется до
// сигнала в gate (синхронизация теста с серединой BFS — снимок журнала
// касаний уже снят) или отмены ctx. Число входов — детермизм перезапусков
// при переполнении журнала касаний.
type gatedBackend struct {
	backend backendLister
	dir     string
	gate    chan struct{}

	mu      sync.Mutex
	entered int
}

func (b *gatedBackend) List(ctx context.Context, dir string) ([]BackendEntry, error) {
	if dir == b.dir {
		b.mu.Lock()
		b.entered++
		b.mu.Unlock()
		select {
		case <-b.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.backend.List(ctx, dir)
}

func (b *gatedBackend) enteredCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.entered
}

// waitGatedEntry — воркер вошёл в блокированный листинг dir в n-й раз
// (точка синхронизации: обход начался, листинг ещё не получен).
func waitGatedEntry(t *testing.T, b *gatedBackend, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for b.enteredCount() < n && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if b.enteredCount() < n {
		t.Fatalf("воркер не вошёл в блокированный листинг %s (вход %d из %d)", b.dir, b.enteredCount(), n)
	}
}

// newFakeStore — подменный store с инициализированными картами:
// seedPlaceholder пишет в local/standard/stats напрямую (ленивая
// инициализация есть только у stats).
func newFakeStore() *fakeStore {
	return &fakeStore{
		local:     map[string]bool{},
		localReal: map[string]bool{},
		standard:  map[string]*cfapi.CFPlaceholderStandardInfo{},
		stats:     map[string]fakeStat{},
	}
}

// withJournal подключает журнал операций во временном каталоге состояния
// (события подписчика пишут events.cursor рядом — вне пользовательских
// каталогов).
func withJournal(t *testing.T, p *Provider) *Journal {
	t.Helper()
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.journal = j
	return j
}

// withEvents подключает подписчика с конфигом по умолчанию (журнал — рядом,
// см. withJournal) и возвращает его.
func withEvents(t *testing.T, p *Provider) *Events {
	t.Helper()
	if p.journal == nil {
		withJournal(t, p)
	}
	p.WithEvents(&fakeEventsMeta{}, DefaultEventsConfig(), EventsHooks{})
	return p.Events()
}

// ---------------------------------------------------------------------------
// Задача 6.1: точки входа обхода (design.md D14).
// ---------------------------------------------------------------------------

// TestRunWalkReentrantAndExclusive — спека «Точки входа обхода»: RunWalk
// дважды подряд — оба обхода выполнены и вернули nil («Повторный обход без
// Stop»); во время идущего обхода второй вызов вернул ErrWalkRunning без
// запуска BFS («Обходы не пересекаются»).
func TestRunWalkReentrantAndExclusive(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(walkTree())
	store := &simStore{fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}}
	p, idx := newWalkTestProvider(t, root, backend, store, mapLocal{store})

	// Дважды подряд: оба nil, BFS реально обходил (записи в индексе).
	if err := p.RunWalk(context.Background()); err != nil {
		t.Fatalf("первый RunWalk: %v", err)
	}
	if err := p.RunWalk(context.Background()); err != nil {
		t.Fatalf("второй RunWalk (после завершения первого): %v", err)
	}
	for ino, want := range map[uint64]string{1: "/a", 3: "/f.txt", 5: "/a/c/g.bin"} {
		if got, ok := idx.Path(ino); !ok || got != want {
			t.Errorf("idx.Path(%d) = (%q, %v), ожидается %s", ino, got, ok, want)
		}
	}

	// Параллельно: /a блокируется — обход «в работе»; второй вызов —
	// ErrWalkRunning (sentinel), BFS не запускается.
	release := make(chan struct{})
	blocking := &blockingDirBackend{backend: backend, dir: "/a", release: release}
	p.backend = blocking
	done := make(chan error, 1)
	go func() {
		done <- p.RunWalk(context.Background())
	}()
	deadline := time.Now().Add(5 * time.Second)
	for blocking.enteredCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if blocking.enteredCount() == 0 {
		t.Fatal("первый обход не начал обработку /a")
	}
	before := backend.callCount("/b")
	if err := p.RunWalk(context.Background()); !errors.Is(err, ErrWalkRunning) {
		t.Fatalf("параллельный RunWalk = %v, ожидается ErrWalkRunning", err)
	}
	if after := backend.callCount("/b"); after != before {
		t.Errorf("второй вызов запустил BFS: /b листился %d → %d раз", before, after)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("первый RunWalk завершился с ошибкой: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("первый RunWalk не завершился после release")
	}
}

// TestProviderWithoutEventsStartsWalk — поведение при выключенной подписке
// не изменилось (design.md D13, критерий 12.3): StartWalk одноразовый
// (спека «StartWalk одноразовый»), RunWalk и RunLocalScan доступны и при
// events == nil.
func TestProviderWithoutEventsStartsWalk(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(walkTree())
	store := &simStore{fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}}
	p, _ := newWalkTestProvider(t, root, backend, store, mapLocal{store})

	if p.Events() != nil {
		t.Fatal("без WithEvents Events() должен быть nil")
	}
	// Провайдер «запущен» (guard walkStarted смотрит running).
	p.mu.Lock()
	p.running = true
	p.mu.Unlock()

	hook := &logCapture{}
	logger.AddHook(hook)
	// Такт 1 формирует стартовую очередь (design.md D6, шаги 4–5).
	if err := populateTopLevel(context.Background(), p); err != nil {
		t.Fatalf("populateTopLevel: %v", err)
	}
	if !p.StartWalk(context.Background()) {
		t.Fatal("первый StartWalk = false, ожидается true")
	}
	if p.StartWalk(context.Background()) {
		t.Fatal("второй StartWalk = true, ожидается false (walkStarted одноразовый)")
	}
	// Фоновый BFS завершился (финальная строка пишется до возврата
	// координатора).
	waitFor(t, func() bool {
		return hook.count("walk complete:") >= 1
	})
	// RunWalk доступен после StartWalk без Stop (walkStarted его не гейтит).
	if err := p.RunWalk(context.Background()); err != nil {
		t.Fatalf("RunWalk без подписки: %v", err)
	}
	// RunLocalScan доступна и не запрашивает листинг hub (без изменений
	// при events == nil).
	callsBefore := backend.listCalls()
	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan без подписки: %v", err)
	}
	if callsAfter := backend.listCalls(); callsAfter != callsBefore {
		t.Errorf("RunLocalScan листил hub: %d → %d вызовов, ожидается 0", callsBefore, callsAfter)
	}
}

// TestRunLocalScanQueuesPlainAndOutOfSync — локальная часть сверки
// (design.md D13; спека «Локальная правка при выключенном serve
// выгружается», «Старт с подтверждённым курсором без листинга hub»):
// plain-файл и плейсхолдер вне in-sync — в очередь выгрузки; in-sync —
// нет; запись индекса без файла — в очередь удаления; запросов листинга
// hub нет; идемпотентна (повтор без изменений не добавляет операций).
func TestRunLocalScanQueuesPlainAndOutOfSync(t *testing.T) {
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{}}
	store := newFakeStore()
	p, idx := newTestProvider(t, root, backend, store)
	j := withJournal(t, p)

	// plain-файл без плейсхолдера (реальный диск + модель фильтра).
	plain := filepath.Join(root, "plain.txt")
	if err := os.WriteFile(plain, []byte("user data"), 0o644); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	store.localReal[plain] = true
	// own-плейсхолдер вне in-sync — в очередь выгрузки.
	seedPlaceholder(t, p, store, "/edited.bin", 201, 5, baseTime(), false, false)
	// own-плейсхолдер in-sync — без постановок.
	seedPlaceholder(t, p, store, "/ok.bin", 202, 6, baseTime(), true, false)
	// запись индекса без файла на диске — в очередь удаления.
	if err := idx.Put(777, "/gone.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	if n := backend.listCalls(); n != 0 {
		t.Errorf("RunLocalScan запросил листинг hub %d раз, ожидается 0", n)
	}
	for _, path := range []string{"/plain.txt", "/edited.bin"} {
		if !j.HasPending(OpUpload, path) {
			t.Errorf("очередь выгрузки не содержит %s", path)
		}
	}
	if j.HasPending(OpUpload, "/ok.bin") {
		t.Error("in-sync плейсхолдер поставлен в очередь выгрузки")
	}
	if !j.HasPending(OpDelete, "/gone.bin") {
		t.Error("запись индекса без файла не поставлена в очередь удаления")
	}
	// Идемпотентность: повторный скан без изменений не добавляет операций.
	before := j.Len()
	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("повторный RunLocalScan: %v", err)
	}
	if after := j.Len(); after != before {
		t.Errorf("повторный RunLocalScan изменил очередь: %d → %d", before, after)
	}
}

// TestLocalScanQueuesUploadKeyedByPath — спека «Ключ задания выгрузки»,
// сценарий «Одноимённые записи в локальной сверке»: plain-файл a/doc.txt и
// плейсхолдер вне in-sync b/doc.txt — два задания с ключами полного
// относительного пути (не именем записи): одноимённые записи разных
// каталогов коалесером не схлопываются.
func TestLocalScanQueuesUploadKeyedByPath(t *testing.T) {
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{}}
	store := newFakeStore()
	p, _ := newTestProvider(t, root, backend, store)
	// Каталоги a и b — own с записями индекса: BFS локальной сверки
	// спускается в них.
	seedDir(t, p, store, "/a", 101)
	seedDir(t, p, store, "/b", 102)
	// plain-файл без плейсхолдера и записи индекса (реальный диск + модель).
	plain := filepath.Join(root, "a", "doc.txt")
	if err := os.WriteFile(plain, []byte("user data"), 0o644); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	store.localReal[plain] = true
	// own-плейсхолдер вне in-sync.
	seedPlaceholder(t, p, store, "/b/doc.txt", 201, 5, baseTime(), false, false)
	// Перехват заданий: коалисер без воркера (queueUpload кладёт в reqs).
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	var keys []string
	for i := 0; i < 2; i++ {
		select {
		case got := <-db.reqs:
			keys = append(keys, got.key)
		default:
			t.Fatalf("перехвачено %d заданий выгрузки, ожидается 2", len(keys))
		}
	}
	sort.Strings(keys)
	if keys[0] != "/a/doc.txt" || keys[1] != "/b/doc.txt" {
		t.Errorf("ключи заданий = %v, ожидается [/a/doc.txt /b/doc.txt]", keys)
	}
	select {
	case got := <-db.reqs:
		t.Errorf("лишнее задание в очереди: %+v", got)
	default:
	}
}

// hookLocalLister — localLister с вызовом хука перед перечислением каталога
// (синхронизация: применитель мутирует путь, пока скан идёт — тест
// TestLocalScanSkipsTouchedEntries).
type hookLocalLister struct {
	inner localLister
	hook  func(localDir string)
}

func (h hookLocalLister) ListNames(localDir string) ([]string, error) {
	if h.hook != nil {
		h.hook(localDir)
	}
	return h.inner.ListNames(localDir)
}

// TestLocalScanSkipsTouchedEntries — спека «Локальная часть сверки» /
// «Мутация в работе» (fix-cfapi-events-echo-identity D4, задача 3.2): во
// время RunLocalScan применитель прошёл мутацию удаления (касание до
// мутации) по записи, чей файл уже снят, а индекс ещё нет — очередь
// удаления пуста, счётчик пропусков увеличен, как в полном обходе.
func TestLocalScanSkipsTouchedEntries(t *testing.T) {
	root := t.TempDir()
	backend := &fakeBackend{dirs: map[string][]BackendEntry{}}
	store := newFakeStore()
	p, idx := newTestProvider(t, root, backend, store)
	j := withJournal(t, p)
	e := withEvents(t, p)

	// Запись индекса без файла на диске: без журнала касаний очередь
	// удаления сверки взяла бы её. STANDARD-состояние — own вне in-sync:
	// FILE_DELETED применителя завершится skip (индекс останется), но путь
	// будет записан в журнал касаний ДО мутации (touch до dispatch, D3).
	if err := idx.Put(310, "/gone-during-scan.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	local := localJoin(root, "gone-during-scan.bin")
	info := fakeStdInfoWithIdentity(310)
	info.InSyncState = cfapi.InSyncStateNotInSync
	store.mu.Lock()
	store.local[local] = true
	store.standard[local] = info
	store.mu.Unlock()

	// Применитель применяет FILE_DELETED во время скана (инъекция перед
	// перечислением корня — до обхода очереди удаления).
	p.local = hookLocalLister{inner: p.local, hook: func(localDir string) {
		if localDir == root {
			ev := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/gone-during-scan.bin", 310, 0, 0)
			if v := applyOne(e, ev); v != verdictSkipped {
				t.Errorf("FILE_DELETED во время скана = %v, ожидается skipped (own вне in-sync)", v)
			}
		}
	}}

	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan: %v", err)
	}
	if j.HasPending(OpDelete, "/gone-during-scan.bin") {
		t.Error("очередь удаления поставила запись, мутированную применителем во время скана")
	}
	if _, ok := idx.Path(310); !ok {
		t.Error("запись индекса снята (ожидался skip применителя)")
	}
	if c := e.counter(cntWalkSkippedTouched); c == 0 {
		t.Error("счётчик пропусков walk_skipped_touched не увеличен")
	}
}

// ---------------------------------------------------------------------------
// Задача 7.1: журнал касаний (design.md D15).
// ---------------------------------------------------------------------------

// TestWalkTouchLogSkipsTouchedPaths — спека «Путь, изменённый применителем,
// обход не мутирует»: применитель удалил файл P после начала обхода
// (FILE_DELETED — applied), обход получает листинг, содержащий P —
// плейсхолдер по P не создан, счётчик пропусков увеличен; вне обхода журнал
// касаний очищен.
func TestWalkTouchLogSkipsTouchedPaths(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(map[string][]BackendEntry{
		"/d": {{Name: "x.bin", Inode: 301, Size: 3, MtimeSec: 1}},
	})
	store := newFakeStore()
	p, idx := newWalkTestProvider(t, root, backend, store, fakeLocal{store})
	e := withEvents(t, p)
	mkdirPlaceholder(t, root, "/d")
	local := seedPlaceholder(t, p, store, "/d/x.bin", 301, 3, time.Unix(1, 0), true, false)

	// Листинг /d блокируется до сигнала: воркер в листинге — снимок seq
	// журнала касаний уже снят (begin выполняется до запуска воркеров).
	gate := make(chan struct{})
	gated := &gatedBackend{backend: backend, dir: "/d", gate: gate}
	p.backend = gated
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.walkCore(context.Background(), WalkReasonStartup, []string{"/d"})
	}()
	waitGatedEntry(t, gated, 1)

	// Применитель удаляет файл P: FILE_DELETED — applied (файл → индекс).
	verdict := applyOne(e, evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/d/x.bin", 301, 3, 0))
	if verdict != verdictApplied {
		t.Fatalf("FILE_DELETED = %v, ожидается applied", verdict)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("применитель не удалил файл: %v", err)
	}
	if _, ok := idx.Path(301); ok {
		t.Error("применитель не снял запись индекса")
	}
	if !e.touchedSince("/d/x.bin", 0) {
		t.Fatal("журнал касаний не содержит /d/x.bin после мутации")
	}
	// Листинг получен: обход видит P в листинге, но мутации пропускает.
	gate <- struct{}{}
	<-done

	if n := len(store.convertCalls()); n != 0 {
		t.Errorf("walk создал плейсхолдер по затронутому пути: %d конверсий, ожидается 0", n)
	}
	if _, ok := idx.Path(301); ok {
		t.Error("walk восстановил запись удалённого применителем пути")
	}
	if c := e.counter(cntWalkSkippedTouched); c == 0 {
		t.Error("счётчик walk_skipped_touched не увеличен")
	}
	// Вне выполнения обхода журнал касаний пуст.
	if e.touchedSince("/d/x.bin", 0) {
		t.Error("журнал касаний не очищен после завершения обхода")
	}
}

// TestWalkTouchLogPrefixSkip — спека «Каталог, перенесённый применителем»:
// родительский каталог D записан в журнал касаний после старта обхода —
// мутация walk по записи D/x пропущена (предки проверяются TouchedSince).
func TestWalkTouchLogPrefixSkip(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(map[string][]BackendEntry{
		"/":  {{Name: "d", Inode: 401, IsDir: true, MtimeSec: 1}},
		"/d": {{Name: "x.bin", Inode: 402, Size: 2, MtimeSec: 2}},
	})
	store := &simStore{fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}}
	p, idx := newWalkTestProvider(t, root, backend, store, mapLocal{store})
	e := withEvents(t, p)
	// Каталог D существует локально как свой плейсхолдер — existing-ветка
	// ставит его в очередь BFS, воркер спускается в /d.
	mkdirPlaceholder(t, root, "/d")
	store.mu.Lock()
	store.local[filepath.Join(root, "d")] = true
	store.mu.Unlock()
	if err := idx.Put(401, "/d"); err != nil {
		t.Fatalf("idx.Put /d: %v", err)
	}

	gate := make(chan struct{})
	gated := &gatedBackend{backend: backend, dir: "/d", gate: gate}
	p.backend = gated
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.walkCore(context.Background(), WalkReasonStartup, []string{"/"})
	}()
	// Воркер в листинге /d: снимок снят, D/x ещё не обрабатывался.
	waitGatedEntry(t, gated, 1)
	e.touch.add("/d") // «применитель перенёс каталог D»
	gate <- struct{}{}
	<-done

	for _, c := range store.convertCalls() {
		if c.ino == 402 {
			t.Errorf("walk создал запись D/x поверх перенесённого применителем каталога: %+v", c)
		}
	}
	if _, ok := idx.Path(402); ok {
		t.Error("запись D/x попала в индекс (пропуск предка не сработал)")
	}
	if c := e.counter(cntWalkSkippedTouched); c == 0 {
		t.Error("счётчик walk_skipped_touched не увеличен")
	}
}

// TestWalkTouchLogOverflowRestartsWalk — спека «Переполнение»: применитель
// мутировал TouchJournalMax+1 путей во время обхода — попытка отменена и
// перезапущена; после исчерпания двух перезапусков третий переполненный
// обход продолжен БЕЗ журнала касаний (Warn) и завершён.
func TestWalkTouchLogOverflowRestartsWalk(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(map[string][]BackendEntry{
		"/d": {{Name: "x.bin", Inode: 451, Size: 1, MtimeSec: 1}},
	})
	store := newFakeStore()
	p, idx := newWalkTestProvider(t, root, backend, store, fakeLocal{store})
	e := withEvents(t, p)
	mkdirPlaceholder(t, root, "/d")

	hook := &logCapture{}
	logger.AddHook(hook)
	max := DefaultEventsConfig().TouchJournalMax

	// Листинг /d блокируется на каждую попытку: тест заполняет журнал
	// касаний сверх лимита, координатор (тик прогресса) отменяет попытку.
	gate := make(chan struct{})
	gated := &gatedBackend{backend: backend, dir: "/d", gate: gate}
	p.backend = gated
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.walkCore(context.Background(), WalkReasonStartup, []string{"/d"})
	}()
	// Три переполненных попытки: перезапуск, перезапуск, далее — без журнала.
	for i := 1; i <= 3; i++ {
		waitGatedEntry(t, gated, i)
		for k := 0; k <= max; k++ { // max+1 касаний — флаг переполнения
			e.touch.add(fmt.Sprintf("/d/fill-%d-%d", i, k))
		}
		if !e.touchOverflowed() {
			t.Fatalf("попытка %d: переполнение не зафиксировано после %d касаний", i, max+1)
		}
		if i < 3 {
			// Ждём следующую попытку: воркер снова в блокированном листинге.
			waitGatedEntry(t, gated, i+1)
		}
	}
	// Четвёртая попытка началась (walkCore отклонил третий перезапуск).
	waitGatedEntry(t, gated, 4)
	if e.touchJournalActive() {
		t.Fatal("после исчерпания перезапусков журнал касаний должен быть выключен")
	}
	// Она идёт без журнала касаний: шлюз открывается — BFS завершается
	// штатно (walk complete).
	gate <- struct{}{}
	<-done

	if n := hook.count("continuing without touch journal"); n != 1 {
		t.Errorf("строк Warn «continuing without touch journal»: %d, ожидается 1", n)
	}
	if n := hook.count("restarting walk"); n != 2 {
		t.Errorf("строк Warn «restarting walk»: %d, ожидается 2", n)
	}
	if c := e.counter(cntWalkTouchOverflow); c != 3 {
		t.Errorf("счётчик переполнений = %d, ожидается 3", c)
	}
	if n := e.touchRestarts.Load(); n != 2 {
		t.Errorf("использовано перезапусков = %d, ожидается 2", n)
	}
	if n := hook.count("walk complete:"); n != 1 {
		t.Errorf("строк `walk complete:` %d, ожидается 1 (последняя попытка доведена)", n)
	}
	if got, ok := idx.Path(451); !ok || got != "/d/x.bin" {
		t.Errorf("idx.Path(451) = (%q, %v), ожидается /d/x.bin (запись создана без журнала)", got, ok)
	}
	if n := len(store.convertCalls()); n != 1 {
		t.Errorf("конверсий %d, ожидается 1 (создание в последней попытке)", n)
	}
	// Журнал касаний пуст (вне обхода).
	if e.touchedSince("/d/fill-3-0", 0) {
		t.Error("журнал касаний не очищен после завершения обхода")
	}
}

// ---------------------------------------------------------------------------
// Задача 7.1: предохранитель устаревшего листинга и призраки (design.md D15).
// ---------------------------------------------------------------------------

// TestWalkLocalNewerInSyncNoJournalSkipsUpload — спека «Устаревший листинг
// не вызывает выгрузку»: при включённой подписке walk видит own-плейсхолдер
// in-sync без операций журнала с mtime новее записи листинга — очередь
// выгрузки не изменилась, счётчик stale_listing увеличен; с операцией
// журнала на пути предохранитель неактивен — выгрузка ставится.
func TestWalkLocalNewerInSyncNoJournalSkipsUpload(t *testing.T) {
	newCase := func(t *testing.T) (*Provider, *fakeStore, *walkRecordingBackend, *Journal, *Events) {
		t.Helper()
		root := t.TempDir()
		backend := newRecordingBackend(map[string][]BackendEntry{
			"/": {{Name: "a.bin", Inode: 501, Size: 5, MtimeSec: 100}},
		})
		store := newFakeStore()
		p, _ := newWalkTestProvider(t, root, backend, store, fakeLocal{store})
		j := withJournal(t, p)
		e := withEvents(t, p)
		return p, store, backend, j, e
	}
	// (а) без операций журнала: выгрузка не ставится, stale_listing++.
	p, store, _, j, e := newCase(t)
	seedPlaceholder(t, p, store, "/a.bin", 501, 5, baseTime(), true, false)
	if err := p.RunWalk(context.Background()); err != nil {
		t.Fatalf("RunWalk: %v", err)
	}
	if j.HasPending(OpUpload, "/a.bin") {
		t.Error("устаревший листинг вызвал выгрузку in-sync плейсхолдера без операций журнала")
	}
	if c := e.counter(cntStaleListing); c != 1 {
		t.Errorf("счётчик stale_listing = %d, ожидается 1", c)
	}

	// (б) операция журнала на пути: предохранитель неактивен — очередь
	// выгрузки получила задание (прежнее поведение localNewer).
	p2, store2, _, j2, e2 := newCase(t)
	seedPlaceholder(t, p2, store2, "/a.bin", 501, 5, baseTime(), true, false)
	if err := j2.Add(JournalOp{Type: OpUpload, Path: "/a.bin", Ino: 501}); err != nil {
		t.Fatalf("journal add: %v", err)
	}
	if err := p2.RunWalk(context.Background()); err != nil {
		t.Fatalf("RunWalk (с операцией журнала): %v", err)
	}
	if !j2.HasPending(OpUpload, "/a.bin") {
		t.Error("выгрузка при операции журнала на пути не поставлена (предохранитель должен быть неактивен)")
	}
	if c := e2.counter(cntStaleListing); c != 0 {
		t.Errorf("счётчик stale_listing = %d, ожидается 0 (операция журнала активна)", c)
	}
}

// TestWalkRemovesGhostPlaceholders — спека «Призрак удаляется полным
// обходом»: при включённой подписке локальный own-плейсхолдер in-sync, не
// pinned, без операций журнала, отсутствующий в успешном листинге своего
// каталога, удаляется вместе с записью индекса; вне in-sync, pinned и с
// операцией журнала — не трогаются; при выключенной подписке прежнее
// поведение (stale — не трогаем); каталог с неполученным листингом
// обходится без удалений.
func TestWalkRemovesGhostPlaceholders(t *testing.T) {
	root := t.TempDir()
	backend := newRecordingBackend(map[string][]BackendEntry{
		"/g":    {}, // призраки отсутствуют в листингах своих каталогов
		"/goo":  {},
		"/gpin": {},
		"/gjrn": {},
	})
	store := newFakeStore()
	p, idx := newWalkTestProvider(t, root, backend, store, fakeLocal{store})
	j := withJournal(t, p)
	withEvents(t, p)

	// Призрак: in-sync, не pinned, без журнала — удаляется.
	mkdirPlaceholder(t, root, "/g")
	ghost := seedPlaceholder(t, p, store, "/g/ghost.bin", 601, 4, baseTime(), true, false)
	// Вне in-sync — не трогается.
	mkdirPlaceholder(t, root, "/goo")
	stale := seedPlaceholder(t, p, store, "/goo/stale.bin", 602, 4, baseTime(), false, false)
	// Pinned — не трогается.
	mkdirPlaceholder(t, root, "/gpin")
	pinned := seedPlaceholder(t, p, store, "/gpin/pinned.bin", 603, 4, baseTime(), true, true)
	// С операцией журнала на пути — не трогается (исполняется replayer'ом).
	mkdirPlaceholder(t, root, "/gjrn")
	jrned := seedPlaceholder(t, p, store, "/gjrn/jrn.bin", 604, 4, baseTime(), true, false)
	if err := j.Add(JournalOp{Type: OpDelete, Path: "/gjrn/jrn.bin", Ino: 604}); err != nil {
		t.Fatalf("journal add: %v", err)
	}

	// Полный обход этих каталогов (успешные листинги — спека «Призрак
	// удаляется полным обходом»).
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.walkCore(context.Background(), WalkReasonScheduled24h, []string{"/g", "/goo", "/gpin", "/gjrn"})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("walkCore не завершился")
	}
	if _, err := os.Stat(ghost); !os.IsNotExist(err) {
		t.Errorf("призрак не удалён с диска: %v", err)
	}
	if _, ok := idx.Path(601); ok {
		t.Error("запись индекса призрака не удалена")
	}
	for _, tc := range []struct {
		name string
		path string
		ino  uint64
	}{{"out-of-sync", stale, 602}, {"pinned", pinned, 603}, {"journaled", jrned, 604}} {
		if _, err := os.Stat(tc.path); err != nil {
			t.Errorf("%s плейсхолдер удалён: %v", tc.name, err)
		}
		if _, ok := idx.Path(tc.ino); !ok {
			t.Errorf("запись индекса %s плейсхолдера удалена", tc.name)
		}
	}

	// Выключенная подписка: прежнее поведение — stale (U16) не трогается.
	root2 := t.TempDir()
	backend2 := newRecordingBackend(map[string][]BackendEntry{
		"/g2": {},
		"/g3": {},
	})
	store2 := newFakeStore()
	p2, idx2 := newWalkTestProvider(t, root2, backend2, store2, fakeLocal{store2})
	keep := seedPlaceholder(t, p2, store2, "/g2/ghost.bin", 611, 4, baseTime(), true, false)
	runWalkOnce(t, p2, []string{"/g2"})
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("без подписки призрак удалён (прежнее поведение изменено): %v", err)
	}
	if _, ok := idx2.Path(611); !ok {
		t.Error("без подписки запись индекса призрака удалена (прежнее поведение изменено)")
	}

	// Неполученный листинг каталога: удаления нет (спека «Призрак удаляется
	// полным обходом»: каталог, чей листинг не получен, обходится без
	// удалений).
	backend2.failDirs = map[string]error{"/g3": &permanentListError{errFake("fake: 404 gone")}}
	missed := seedPlaceholder(t, p2, store2, "/g3/ghost.bin", 612, 4, baseTime(), true, false)
	runWalkOnce(t, p2, []string{"/g3"})
	if backend2.callCount("/g3") == 0 {
		t.Fatal("каталог /g3 не листился (фикстура сломана)")
	}
	if _, err := os.Stat(missed); err != nil {
		t.Errorf("призрак удалён по каталогу с неполученным листингом: %v", err)
	}
	if _, ok := idx2.Path(612); !ok {
		t.Error("запись индекса удалена по каталогу с неполученным листингом")
	}
}

// ---------------------------------------------------------------------------
// Задача 8.1: планировщик обходов (design.md D16/D17, спеки «Окно пик-часов»,
// «Повторная синхронизация», «Периодический reconciliation-walk», «Смена
// поколения полномочий», «Режим без записи»). Часы подписчика инъектируются
// полем Events.now — реальные часы (10 мин лимита, 24ч периода, пик-окно) в
// тестах не спятся: расписание проверяется по pendingWalk, исполнение
// таймеров — укороченными интервалами конфига.
// ---------------------------------------------------------------------------

// schedWeek — фиксированные моменты тестов расписания (декабрь 2026:
// 1-е — вторник, 2-е — среда, 3-е — четверг, 4-е — пятница, 5-е — суббота,
// 6-е — воскресенье, 7-е — понедельник).
func schedWeek(day int, hh, mm, ss int) time.Time {
	return time.Date(2026, 12, day, hh, mm, ss, 0, time.UTC)
}

// newSchedStream — подписчик для тестов планировщика: как newStreamEvents
// (фейковая мета, журнал во временном каталоге состояния), но возвращает
// провайдера и store — батчи тестов применяются на подменных фиксах.
func newSchedStream(t *testing.T, meta EventsMeta, hooks EventsHooks, cfg EventsConfig) (*Events, *Provider, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	p, _ := newTestProvider(t, t.TempDir(), &fakeBackend{}, store)
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.WithJournal(j).WithEvents(meta, cfg, hooks)
	return p.Events(), p, store
}

// TestEventsPeakWindowUTC — спека «Окно пик-часов»: UTC независимо от
// локальной зоны, пн–пт, 06:00:00 ≤ s < 10:00:00; границы (06:00:00
// включена, 10:00:00 — нет) и выходные. Моменты строятся в зоне UTC+3 —
// решение не зависит от локальных полей времени.
func TestEventsPeakWindowUTC(t *testing.T) {
	e := &Events{cfg: DefaultEventsConfig()}
	zone := time.FixedZone("test", 3*3600)
	at := func(day, hh, mm, ss int) time.Time {
		return schedWeek(day, hh, mm, ss).In(zone)
	}
	cases := []struct {
		name string
		t    time.Time
		want bool
	}{
		{"внутри окна, вторник 08:30", at(1, 8, 30, 0), true},
		{"граница начала включена, вторник 06:00:00", at(1, 6, 0, 0), true},
		{"секунда до окна, 05:59:59", at(1, 5, 59, 59), false},
		{"последняя секунда окна, 09:59:59", at(1, 9, 59, 59), true},
		{"граница конца не включена, 10:00:00", at(1, 10, 0, 0), false},
		{"утро до окна", at(1, 4, 0, 0), false},
		{"вечер после окна", at(1, 20, 0, 0), false},
		{"суббота в часы окна", at(5, 8, 30, 0), false},
		{"воскресенье в часы окна", at(6, 6, 30, 0), false},
		{"понедельник внутри", at(7, 6, 0, 1), true},
		{"пятница внутри", at(4, 9, 0, 0), true},
	}
	for _, tc := range cases {
		if got := e.inPeakWindow(tc.t); got != tc.want {
			t.Errorf("%s (%s UTC): inPeakWindow = %v, ожидается %v", tc.name, tc.t.UTC(), got, tc.want)
		}
	}
}

// TestEventsResyncRateLimited — спека «Лимит частоты»: полный обход
// завершился 9 минут назад → обход запланирован ровно через 1 минуту (без
// джиттера, peak_deferred=false), хук не вызван; лимит истёк (11 минут) —
// обход исполнен немедленно и синхронно.
func TestEventsResyncRateLimited(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна
	walks := &walkRecorder{}
	e := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	t.Cleanup(e.wsStop)
	e.now = func() time.Time { return now }
	e.wsCountStart() // полный обход этого процесса уже начат — исключение старта истекло

	e.mu.Lock()
	e.lastFullWalkEnd = now.Add(-9 * time.Minute)
	e.mu.Unlock()
	if err := e.requestWalk(context.Background(), NeedFullWalk, WalkReasonCursorExpired); !errors.Is(err, errWalkDeferred) {
		t.Fatalf("requestWalk = %v, ожидается errWalkDeferred", err)
	}
	reason, at, peak, ok := e.pendingWalk()
	if !ok || reason != WalkReasonCursorExpired || peak {
		t.Fatalf("pendingWalk = (%s, %s, peak=%v, %v), ожидается cursor-expired вне окна", reason, at, peak, ok)
	}
	if want := now.Add(time.Minute); !at.Equal(want) {
		t.Fatalf("scheduled_at = %s, ожидается ровно %s (конец лимита, без джиттера)", at, want)
	}
	if n := len(walks.all()); n != 0 {
		t.Fatalf("отложенный обход исполнен немедленно: %d вызовов хука", n)
	}

	// Лимит истёк — обход исполняется немедленно, слот планировщика свободен.
	e.wsStop()
	e.mu.Lock()
	e.lastFullWalkEnd = now.Add(-11 * time.Minute)
	e.mu.Unlock()
	if err := e.requestWalk(context.Background(), NeedFullWalk, WalkReasonCursorExpired); err != nil {
		t.Fatalf("requestWalk без лимита: %v", err)
	}
	calls := walks.all()
	if len(calls) != 1 || calls[0].need != NeedFullWalk || calls[0].reason != WalkReasonCursorExpired {
		t.Fatalf("хук Walk = %+v, ожидается один NeedFullWalk/cursor-expired", calls)
	}
	// Слот после исполнения держит перезаведённый reconcile (executeWalk).
	if reason2, _, _, ok := e.pendingWalk(); !ok || reason2 != WalkReasonScheduled24h {
		t.Errorf("после немедленного исполнения слот = (%s, %v), ожидается scheduled-24h", reason2, ok)
	}
}

// TestEventsReconcileScheduledEvery24h — спека «Планирование»: полный обход
// завершился в понедельник 20:00:00 UTC → следующий назначен на вторник
// 20:00:00–20:30:00 UTC (24ч + джиттер [0;30мин]), строка
// `[events] reconcile scheduled_at=…` записана.
func TestEventsReconcileScheduledEvery24h(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC
	walks := &walkRecorder{}
	e := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	t.Cleanup(e.wsStop)
	e.now = func() time.Time { return now }

	hook := &logCapture{}
	logger.AddHook(hook)
	if err := e.executeWalk(context.Background(), NeedFullWalk, WalkReasonStartup); err != nil {
		t.Fatalf("executeWalk: %v", err)
	}
	reason, at, peak, ok := e.pendingWalk()
	if !ok || reason != WalkReasonScheduled24h || peak {
		t.Fatalf("pendingWalk = (%s, %s, peak=%v, %v), ожидается scheduled-24h", reason, at, peak, ok)
	}
	lo := now.Add(24 * time.Hour)
	if at.Before(lo) || at.After(lo.Add(30*time.Minute)) {
		t.Fatalf("scheduled_at = %s, ожидается [%s; %s]", at, lo, lo.Add(30*time.Minute))
	}
	if at.UTC().Weekday() != time.Tuesday {
		t.Fatalf("день scheduled_at = %s, ожидается вторник", at.UTC().Weekday())
	}
	if n := hook.count("[events] reconcile scheduled_at="); n != 1 {
		t.Errorf("строк reconcile scheduled_at: %d, ожидается 1", n)
	}
	calls := walks.all()
	if len(calls) != 1 || calls[0].need != NeedFullWalk {
		t.Fatalf("хук Walk = %+v, ожидается один полный обход", calls)
	}
}

// TestEventsReconcileDeferredByPeakHours — спека «Попадание в окно» и
// «Обход уже идёт»: обход, завершившийся в четверг 09:30:00 UTC, планирует
// следующий на пятницу 10:00:00–10:30:00 UTC (24ч+джиттер попало в окно —
// перенос на конец окна того же дня); сработавший таймер при ErrWalkRunning
// переносит проверку ровно на час позже, второй обход не запускается.
func TestEventsReconcileDeferredByPeakHours(t *testing.T) {
	now := schedWeek(3, 9, 30, 0) // четверг 09:30 UTC
	// (а) планирование с переносом из окна.
	walks := &walkRecorder{}
	e := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	t.Cleanup(e.wsStop)
	e.now = func() time.Time { return now }
	if err := e.executeWalk(context.Background(), NeedFullWalk, WalkReasonStartup); err != nil {
		t.Fatalf("executeWalk: %v", err)
	}
	_, at, _, ok := e.pendingWalk()
	if !ok {
		t.Fatal("reconciliation не запланирован")
	}
	lo := schedWeek(4, 10, 0, 0) // пятница 10:00:00 UTC
	hi := lo.Add(30 * time.Minute)
	if at.Before(lo) || at.After(hi) {
		t.Fatalf("scheduled_at = %s, ожидается [%s; %s] (конец окна того же дня + джиттер)", at, lo, hi)
	}
	if at.UTC().Weekday() != time.Friday {
		t.Fatalf("день scheduled_at = %s, ожидается пятница", at.UTC().Weekday())
	}

	// (б) таймер сработал, обход уже идёт (RunWalk → ErrWalkRunning):
	// повторная проверка через 1 час, второй обход не запущен. Часы — вне
	// окна (понедельник 20:00 UTC), чтобы reconcile-таймер не уехал на
	// конец пик-окна и сработал в тесте (укороченный интервал конфига).
	cfg := shortStreamCfg()
	cfg.ReconcileInterval = 60 * time.Millisecond // таймер срабатывает в тесте
	cfg.ReconcileJitter = 5 * time.Millisecond
	var runMu sync.Mutex
	var runCalls int
	runningHook := func(ctx context.Context, need WalkNeed, reason WalkReason) error {
		runMu.Lock()
		runCalls++
		n := runCalls
		runMu.Unlock()
		if n == 1 {
			return nil // стартовый обход исполнен — планирует reconcile
		}
		return ErrWalkRunning // «обход уже идёт» (эксклюзивность RunWalk)
	}
	e2 := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{Walk: runningHook}, cfg)
	t.Cleanup(e2.wsStop)
	now2 := schedWeek(7, 20, 0, 0)
	e2.now = func() time.Time { return now2 }
	if err := e2.executeWalk(context.Background(), NeedFullWalk, WalkReasonStartup); err != nil {
		t.Fatalf("executeWalk (первый): %v", err)
	}
	waitForWithin(t, 3*time.Second, func() bool {
		_, at, _, ok := e2.pendingWalk()
		return ok && at.Equal(now2.Add(walkRetryRunning))
	}, "повторная проверка после ErrWalkRunning не назначена на +1ч")
	runMu.Lock()
	n := runCalls
	runMu.Unlock()
	if n != 2 {
		t.Fatalf("хук вызван %d раз, ожидается 2 (исполнение + ErrWalkRunning, второй обход не запущен)", n)
	}
}

// TestEventsFullWalkMarksPendingAndDone — признак и отметка полного обхода
// (fix-cfapi-events-reconcile-schedule, задачи 3.1/3.2; спека «Незавершённый
// обход»): начало обхода ставит walk_pending принудительно, отказ хука и
// отмена ctx признак не снимают (обход, не завершённый до остановки
// процесса, повторяется на старте); успешное завершение снимает признак и
// пишет last_full_walk_at по часам подписчика.
func TestEventsFullWalkMarksPendingAndDone(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC
	calls := 0
	hook := func(_ context.Context, _ WalkNeed, _ WalkReason) error {
		calls++
		switch calls {
		case 1:
			return fmt.Errorf("walk hook failure") // отказ хука
		case 2:
			return context.Canceled // отмена serve
		default:
			return nil
		}
	}
	e := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{Walk: hook}, shortStreamCfg())
	t.Cleanup(e.wsStop)
	e.now = func() time.Time { return now }
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	readRecord := func() eventsCursorRecord {
		t.Helper()
		b, err := os.ReadFile(e.cursor.path)
		if err != nil {
			t.Fatalf("read events.cursor: %v", err)
		}
		var rec eventsCursorRecord
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatalf("events.cursor не разбирается: %v (%s)", err, b)
		}
		return rec
	}

	// Отказ хука: признак установлен и на диске.
	if err := e.executeWalk(context.Background(), NeedFullWalk, WalkReasonReconcileStale); err == nil {
		t.Fatal("executeWalk с отказавшим хуком = nil, ожидается ошибка")
	}
	if !e.cursor.WalkPending() {
		t.Fatal("отказ хука снял признак walk_pending")
	}
	if rec := readRecord(); !rec.WalkPending {
		t.Fatalf("на диске walk_pending не установлен после отказа хука: %+v", rec)
	}

	// Отмена ctx: признак не снимается.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.executeWalk(cancelled, NeedFullWalk, WalkReasonReconcileStale); err == nil {
		t.Fatal("executeWalk с отменённым ctx = nil, ожидается ошибка отмены")
	}
	if !e.cursor.WalkPending() {
		t.Fatal("отмена обхода сняла признак walk_pending")
	}

	// Успешное завершение: признак снят, отметка — момент часов подписчика.
	if err := e.executeWalk(context.Background(), NeedFullWalk, WalkReasonReconcileStale); err != nil {
		t.Fatalf("executeWalk: %v", err)
	}
	if e.cursor.WalkPending() {
		t.Fatal("успешный обход не снял признак walk_pending")
	}
	if got := e.cursor.FullWalkAt(); !got.Equal(now) {
		t.Fatalf("FullWalkAt() = %v, ожидается момент часов подписчика %v", got, now)
	}
	rec := readRecord()
	if rec.WalkPending {
		t.Fatalf("на диске walk_pending не снят после успешного обхода: %+v", rec)
	}
	if at, err := time.Parse(time.RFC3339, rec.LastFullWalkAt); err != nil || !at.Equal(now) {
		t.Fatalf("last_full_walk_at на диске = %q, ожидается %s", rec.LastFullWalkAt, now.Format(time.RFC3339))
	}
}

// TestEventsResyncDeferredByPeakHours — спека «Внутри окна»: вторник
// 08:30:00 UTC, курсор отклонён → обход запланирован на 10:00:00–10:30:00
// UTC того же дня, состояние syncing, события применяются, полного обхода
// ещё не было.
func TestEventsResyncDeferredByPeakHours(t *testing.T) {
	now := schedWeek(1, 8, 30, 0) // вторник 08:30 UTC — внутри окна
	meta := &fakeStreamMeta{steps: []streamStep{
		// старт с сохранённым курсором: live(cursor-accepted) + локальная часть
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-0", 60000),
			rejectedFrame(pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED),
		}, endErr: io.EOF}},
		// хвост: resync отложен окном; события применяются, пока обход ждёт
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			batchFrame([]*pb.WatchEvent{
				evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/doc.txt", 700, 9, baseTime().Add(time.Hour).UnixNano()),
			}, "batch-1"),
		}}},
	}}
	walks := &walkRecorder{}
	e, p, store := newSchedStream(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	seedPlaceholder(t, p, store, "/doc.txt", 700, 5, baseTime(), true, false)
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// Свежая отметка полного обхода (fix-cfapi-events-reconcile-schedule,
	// изменение ожидания — фиксация в tasks.md 5.6-бис): без неё старт с
	// принятым курсором проходит полный обход долга reconcile-stale — и сам
	// появляется лишний NeedFullWalk, и лимит 10 минут откладывает хвостовой
	// resync. Смысл теста (reject → resync, отложенный окном) сохраняется.
	if err := e.cursor.MarkFullWalkDone(now.Add(-time.Hour)); err != nil {
		t.Fatalf("MarkFullWalkDone: %v", err)
	}
	e.now = func() time.Time { return now }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool {
		_, _, peak, ok := e.pendingWalk()
		return ok && peak
	}, "повторная синхронизация не отложена окном пик-часов")
	reason, at, _, _ := e.pendingWalk()
	if reason != WalkReasonCursorExpired {
		t.Fatalf("причина отложенного обхода = %s, ожидается cursor-expired", reason)
	}
	lo := schedWeek(1, 10, 0, 0) // вторник 10:00:00 UTC того же дня
	if at.Before(lo) || at.After(lo.Add(30*time.Minute)) {
		t.Fatalf("scheduled_at = %s, ожидается [%s; %s]", at, lo, lo.Add(30*time.Minute))
	}
	if st := e.State(); st != EventsSyncing {
		t.Fatalf("состояние при отложенном обходе = %s, ожидается syncing", st)
	}
	// Доставка не приостановлена: батч применён, позиция двигается.
	waitForWithin(t, 3*time.Second, func() bool { return e.counter(cntApplied) > 0 },
		"событие не применено при отложенном обходе")
	if got := string(e.cursor.Applied()); got != "batch-1" {
		t.Errorf("применённая позиция = %q, ожидается %q", got, "batch-1")
	}
	for _, c := range walks.all() {
		if c.need == NeedFullWalk {
			t.Fatalf("полный обход запущен внутри окна: %+v", walks.all())
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsSyncingAppliesWhileWalkPending — спека «Отложенный обход не
// останавливает доставку»: предыдущий полный обход завершился 9 минут назад,
// курсор отклонён вне окна → resync отложен лимитом на +1 минута, состояние
// syncing, события применяются, полный обход не запускался.
func TestEventsSyncingAppliesWhileWalkPending(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-0", 60000),
			rejectedFrame(pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED),
		}, endErr: io.EOF}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			batchFrame([]*pb.WatchEvent{
				evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/doc.txt", 701, 9, baseTime().Add(time.Hour).UnixNano()),
			}, "batch-1"),
		}}},
	}}
	walks := &walkRecorder{}
	e, p, store := newSchedStream(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	seedPlaceholder(t, p, store, "/doc.txt", 701, 5, baseTime(), true, false)
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// Свежая отметка полного обхода (fix-cfapi-events-reconcile-schedule,
	// изменение ожидания — фиксация в tasks.md 5.6-бис): без неё старт
	// проходит полный обход долга и обновляет lastFullWalkEnd — ручной
	// «9 минут назад» лимит теряется и откладывает resync на 10 минут.
	// Смысл теста (resync отложен лимитом от предыдущего обхода) сохраняется.
	if err := e.cursor.MarkFullWalkDone(now.Add(-time.Hour)); err != nil {
		t.Fatalf("MarkFullWalkDone: %v", err)
	}
	e.now = func() time.Time { return now }
	// Полный обход предыдущего запуска завершился 9 минут назад (лимит).
	e.mu.Lock()
	e.lastFullWalkEnd = now.Add(-9 * time.Minute)
	e.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool {
		reason, at, peak, ok := e.pendingWalk()
		return ok && reason == WalkReasonCursorExpired && !peak && at.Equal(now.Add(time.Minute))
	}, "resync не отложен лимитом на конец 10-минутного интервала")
	if st := e.State(); st != EventsSyncing {
		t.Fatalf("состояние при отложенном обходе = %s, ожидается syncing", st)
	}
	waitForWithin(t, 3*time.Second, func() bool {
		return e.counter(cntApplied) > 0 && string(e.cursor.Applied()) == "batch-1"
	}, "события не применяются при отложенном обходе")
	for _, c := range walks.all() {
		if c.need == NeedFullWalk {
			t.Fatalf("полный обход запущен внутри лимита: %+v", walks.all())
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsStartupWalkAllowedInPeak — спека «Старт в окне»: serve запущен
// в среду 07:00:00 UTC без курсора → полный обход запущен сразу (исключение
// стартового обхода действует и внутри окна), затем live(walk-done).
func TestEventsStartupWalkAllowedInPeak(t *testing.T) {
	now := schedWeek(2, 7, 0, 0) // среда 07:00 UTC — внутри окна
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e, _, _ := newSchedStream(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	e.now = func() time.Time { return now }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive },
		"нет live после стартового обхода")
	calls := walks.all()
	if len(calls) != 1 || calls[0].need != NeedFullWalk || calls[0].reason != WalkReasonNoCursor {
		t.Fatalf("хук Walk = %+v, ожидается один немедленный NeedFullWalk/no-cursor", calls)
	}
	if _, _, peak, ok := e.pendingWalk(); ok && peak {
		t.Error("стартовый обход отложен окном пик-часов")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsAuthzGenerationChangeResubscribes — спека «Переустановка
// подписки» и «Смена поколения полномочий» (design.md D17): колбэк при
// открытом стриме → старый стрим отменён, новый открыт с применённым курсором
// без задержки backoff; полный обход reason=authz запланирован с учётом
// лимита 10 минут (стартовый обход завершился только что) и вне окна
// исполняется в его конце — строка resync reason=authz.
func TestEventsAuthzGenerationChangeResubscribes(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e, _, _ := newSchedStream(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	e.now = func() time.Time { return now }

	hook := &logCapture{}
	logger.AddHook(hook)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	// Стартовый обход (исключение) исполнен немедленно: канал live.
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive },
		"нет live после стартового обхода")
	if n := len(walks.all()); n != 1 {
		t.Fatalf("хуков до authz %d, ожидается 1 (стартовый обход)", n)
	}

	// Колбэк смены поколения: переподписка немедленно, с применённым курсором.
	meta.fireAuthz()
	waitForWithin(t, 3*time.Second, func() bool { return len(meta.openCursors()) == 2 },
		"переподписка после authz не открыла второй стрим")
	cs := meta.openCursors()
	if string(cs[1]) != "srv-1" {
		t.Fatalf("переподписка курсор = %q, ожидается применённый %q", cs[1], "srv-1")
	}
	// Обход authz: лимит 10 мин от только что завершённого стартового —
	// отложен ровно на его конец (вне окна — без пик-джиттера).
	waitForWithin(t, 3*time.Second, func() bool {
		reason, _, _, ok := e.pendingWalk()
		return ok && reason == WalkReasonAuthz
	}, "обход reason=authz не запланирован")
	_, at, peak, _ := e.pendingWalk()
	if want := now.Add(10 * time.Minute); !at.Equal(want) {
		t.Fatalf("scheduled_at authz = %s, ожидается конец лимита %s", at, want)
	}
	if peak {
		t.Error("peak_deferred у обхода вне окна")
	}
	if n := hook.count("[events] resync reason=authz scheduled_at="); n != 1 {
		t.Errorf("строк resync reason=authz: %d, ожидается 1", n)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsReadOnlyAppliesRemoteChanges — спека «Удалённое изменение в
// read-only» (design.md D18): serve в режиме без записи, доставлен
// FILE_DELETED чистого плейсхолдера → плейсхолдер удалён, очередь выгрузки
// не изменилась; RunLocalScan в read-only ничего не ставит.
func TestEventsReadOnlyAppliesRemoteChanges(t *testing.T) {
	p, e, _, fstore, _, j := newApplyEvents(t, nil)
	p.WithReadOnly(true) // --read-only serve
	base := baseTime()
	local := seedPlaceholder(t, p, fstore, "/ro.txt", 800, 4, base, true, false)

	before := j.Len()
	if v := applyOne(e, evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/ro.txt", 800, 0, 0)); v != verdictApplied {
		t.Fatalf("FILE_DELETED в read-only = %v, ожидается applied", v)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("плейсхолдер не удалён: %v", err)
	}
	if _, ok := p.idx.LookupPath("/ro.txt"); ok {
		t.Error("запись индекса плейсхолдера не удалена")
	}
	if after := j.Len(); after != before {
		t.Fatalf("очередь выгрузки изменилась: %d → %d операций", before, after)
	}
	for _, op := range j.Ops() {
		if op.Type == OpUpload {
			t.Errorf("в read-only поставлена выгрузка %s", op.Path)
		}
	}

	// RunLocalScan в read-only не ставит ничего (те же очереди).
	plain := filepath.Join(p.root, "plain.txt")
	if err := os.WriteFile(plain, []byte("user data"), 0o644); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	if err := p.RunLocalScan(context.Background()); err != nil {
		t.Fatalf("RunLocalScan в read-only: %v", err)
	}
	if after := j.Len(); after != before {
		t.Errorf("RunLocalScan в read-only изменил очереди: %d → %d", before, after)
	}
}
