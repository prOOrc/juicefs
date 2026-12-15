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

// Тесты агрегации мелких FETCH_DATA-джоб (change add-fetch-aggregator):
// 11 сценариев спеки domain-cfapi-provider как TestFetchAgg* плюс
// TestFetchAggDisabledUnchanged (T2 — прежний монолит при OFF) и
// TestFetchAggResetOnSessionRemove (T3 — сброс на удаление сессии).
// cldapi.dll не вызывается — fetchBackend и placeholderStore подменные
// (инвариант «Движок проверяется без CfAPI»); фон-заполнение управляется
// программными гейтами чтения, ожидание — waitFor.
package cfprovider

import (
	"bytes"
	"context"
	"io"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// aggTestFile — открытый файл для тестов агрегатора: данные в памяти,
// счётчики Pread/байтов/Close, программный гейт чтения (Pread с off ≥ gateOff
// блокируется до закрытия gate — задержка фон-заполнения) и настраиваемая
// ошибка. Возвращает короткие чтения/EOF по объёму данных, как fetch_test.go.
type aggTestFile struct {
	data    []byte
	mu      sync.Mutex
	preads  int
	totalBy int64
	closes  int
	gate    chan struct{}
	gateOff int64 // гейт активен для off >= gateOff (при gate != nil)
	readErr error
}

func (f *aggTestFile) Pread(ctx meta.Context, b []byte, off int64) (int, error) {
	f.mu.Lock()
	f.preads++
	f.mu.Unlock()
	if f.gate != nil && off >= f.gateOff {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if f.readErr != nil {
		return 0, f.readErr
	}
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(b, f.data[off:])
	f.mu.Lock()
	f.totalBy += int64(n)
	f.mu.Unlock()
	return n, nil
}

func (f *aggTestFile) Close(ctx meta.Context) syscall.Errno {
	f.mu.Lock()
	f.closes++
	f.mu.Unlock()
	return 0
}

func (f *aggTestFile) preadCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.preads
}

func (f *aggTestFile) bytesRead() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.totalBy
}

func (f *aggTestFile) closeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes
}

// setGate — гейт чтения с off (закрытие канала снимает блокировку; ctx
// фон-горутины прерывает ожидание при сбросе).
func (f *aggTestFile) setGate(off int64) chan struct{} {
	g := make(chan struct{})
	f.mu.Lock()
	f.gate = g
	f.gateOff = off
	f.mu.Unlock()
	return g
}

// aggTestBackend — подменный fetchBackend для агрегаторных тестов: файлы в
// памяти, счётчики open и журнал открытых файлов (по порядку) для гейтов и
// подсчёта закрытий.
type aggTestBackend struct {
	mu          sync.Mutex
	files       map[string][]byte
	opens       int
	opened      []*aggTestFile
	openedPaths []string
}

func (b *aggTestBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.opens++
	f := &aggTestFile{data: b.files[path]}
	b.opened = append(b.opened, f)
	b.openedPaths = append(b.openedPaths, path)
	return f, 0
}

func (b *aggTestBackend) openCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.opens
}

func (b *aggTestBackend) fileAt(i int) *aggTestFile {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.opened[i]
}

func (b *aggTestBackend) openedOf(path string) *aggTestFile {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range b.openedPaths {
		if p == path {
			return b.opened[i]
		}
	}
	return nil
}

// newAggTestProvider — провайдер агрегаторных тестов: подменные store и
// aggTestBackend, индекс; on — агрегатор включён (WithFetchAggregate(true),
// дефолтный лимит окон). Start не вызывается — джобы обслуживаются тестом.
func newAggTestProvider(t *testing.T, on bool) (*Provider, *aggTestBackend, *fakeStore, *Index) {
	t.Helper()
	p, _, store, idx, _ := newFetchTestProvider(t)
	backend := &aggTestBackend{files: map[string][]byte{}}
	p.fbackend = backend
	if on {
		p.WithFetchAggregate(true)
	}
	return p, backend, store, idx
}

// aggServe — прямое обслуживание джобы агрегатором: open — открытие через
// aggTestBackend (та же последовательность, что в fetchAggAnswer провайдера).
// fileSize = 0 — размер неизвестен (решение кодера: окна размером B, clamp
// по EOF).
func aggServe(a *fetchAggregator, b *aggTestBackend, path string, key int64, ino uint64, off, length int64) ([]byte, aggOutcome) {
	dst := make([]byte, length)
	open := func(ctx context.Context) (fetchFile, error) {
		f, errno := b.Open(meta.Background(), path)
		if errno != 0 {
			return nil, errno
		}
		return f, nil
	}
	outcome := a.serve(context.Background(), key, ino, 0, off, length, dst, open)
	return dst, outcome
}

// aggWinSnap — снимок окна для проверок (читается под a.mu агрегатора).
type aggWinSnap struct {
	off    int64
	size   int64
	filled int64
	eof    bool
	dead   bool
	refs   int
}

// aggFileSnap — снимок пер-файлового состояния (под a.mu).
type aggFileSnap struct {
	exists  bool
	filling bool
	windows []aggWinSnap
}

// aggState — снимок состояния файла агрегатора (белый ящик, in-package).
func aggState(a *fetchAggregator, key int64) aggFileSnap {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.files[key]
	if !ok {
		return aggFileSnap{}
	}
	s := aggFileSnap{exists: true, filling: f.filling}
	for _, w := range f.windows {
		s.windows = append(s.windows, aggWinSnap{off: w.off, size: w.size, filled: w.filled, eof: w.eof, dead: w.dead, refs: w.refs})
	}
	return s
}

// aggHandleOf — хэндл файла (белый ящик, под a.mu; nil — нет).
func aggHandleOf(a *fetchAggregator, key int64) *aggHandle {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.files[key]
	if !ok {
		return nil
	}
	return f.h
}

// aggBuffers — снимок буферного бюджета (под a.mu).
func aggBuffers(a *fetchAggregator) (bufCount, free int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bufCount, len(a.free)
}

// aggJob — FETCH_DATA-джоба с раскрытым FileKey (агрегатор требует
// ненулевой ключ — гвард fetchOrRead).
func aggJob(fileID uint64, fileKey int64, off, length int64) *cfapi.FetchDataJob {
	job := fetchJob(fileID, off, length)
	job.FileKey = fileKey
	return job
}

// TestFetchAggFirstJobOpensWindow — спека «Первая мелкая джоба открывает
// окно»: self-FETCH off=1048576 len=4096 для файла без окон — синхронно
// прочитан ровно диапазон джобы, джоба отвечена из окна, фон-заполнение
// остатка не стартует до intent-порога.
func TestFetchAggFirstJobOpensWindow(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(8 << 20)
	backend.files["/agg.bin"] = data
	if err := idx.Put(61, "/agg.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	handleFetchData(context.Background(), p, aggJob(61, 6100, 1<<20, 4096))

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if c := calls[0]; c.status != cfapi.StatusSuccess || c.offset != 1<<20 || c.length != 4096 {
		t.Fatalf("ответ: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	} else if !bytes.Equal(c.data, data[1<<20:1<<20+4096]) {
		t.Error("данные ответа не совпали с backend")
	}
	// Окно: якорь на off джобы, префикс ровно её диапазон.
	st := aggState(p.fetchAgg, 6100)
	if !st.exists || len(st.windows) != 1 {
		t.Fatalf("окно не открылось: exists=%v windows=%d", st.exists, len(st.windows))
	}
	w := st.windows[0]
	if w.off != 1<<20 || w.filled != 4096 {
		t.Errorf("окно: off=%d filled=%d, ожидается off=%d filled=4096", w.off, w.filled, 1<<20)
	}
	// Фон-заполнение остатка не стартует до intent-порога: backend прочитал
	// ровно диапазон джобы, фон-горутины нет.
	if f := backend.openedOf("/agg.bin"); f.bytesRead() != 4096 || f.preadCalls() != 1 {
		t.Errorf("backend: bytes=%d preads=%d, ожидается ровно диапазон джобы (4096/1)", f.bytesRead(), f.preadCalls())
	}
	if st.filling {
		t.Error("фон-заполнение стартовало без intent-порога")
	}
	if backend.openCount() != 1 {
		t.Errorf("открытий backend = %d, ожидается 1 (хэндл агрегатора)", backend.openCount())
	}
	if s := p.fetchAgg.snapshot(); s.Opens != 1 || s.Hits != 0 || s.Misses != 0 {
		t.Errorf("счётчики: %+v, ожидается opens=1 hits=0 misses=0", s)
	}
}

// TestFetchAggBufferHits — спека «Последующие джобы отвечаются из буфера»:
// следующие self-FETCH в пределах опубликованного префикса отвечаются из
// буфера без backend-хода — ни open, ни Pread.
func TestFetchAggBufferHits(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(4 << 20)
	backend.files["/hits.bin"] = data
	if err := idx.Put(62, "/hits.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	// Якорь: окно [0, 4 МиБ) с префиксом 32 КиБ.
	handleFetchData(context.Background(), p, aggJob(62, 6200, 0, 32<<10))
	// Пять попаданий в префикс.
	for i := 1; i <= 5; i++ {
		handleFetchData(context.Background(), p, aggJob(62, 6200, int64(i*4096), 4096))
	}

	calls := store.transferCalls()
	if len(calls) != 6 {
		t.Fatalf("ответов = %d, ожидается 6", len(calls))
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Fatalf("ответ %d: status=%#x", i, uint32(c.status))
		}
		if !bytes.Equal(c.data, data[c.offset:c.offset+c.length]) {
			t.Errorf("ответ %d: данные не совпали с backend", i)
		}
	}
	// Ни open, ни Pread сверх якоря: все попадания — из буфера.
	if backend.openCount() != 1 {
		t.Errorf("открытий backend = %d, ожидается 1", backend.openCount())
	}
	if f := backend.openedOf("/hits.bin"); f.preadCalls() != 1 {
		t.Errorf("вызовов Pread = %d, ожидается 1 (только якорь)", f.preadCalls())
	}
	s := p.fetchAgg.snapshot()
	if s.Hits != 5 || s.HitBytes != 5*4096 {
		t.Errorf("счётчики попаданий: hits=%d hitBytes=%d, ожидается 5/%d", s.Hits, s.HitBytes, 5*4096)
	}
	if st := aggState(p.fetchAgg, 6200); st.filling {
		t.Error("фон-заполнение стартовало: 32 КиБ < intent-порога")
	}
}

// TestFetchAggNoWaitOnReadAhead — спека «Ответ не ждёт чужой read-ahead»
// (в ред. живого трафика, итерация 3): джоба вне префикса ЧУЖОГО окна
// (фон таргетит другое) — монолит НЕМЕДЛЕННО; джоба вне префикса СВОЕГО
// окна-цели ждёт фронт ограниченно (бюджет fillWait) и при застрявшем
// фронте всё же уходит монолитом — завершения фона ожидание не превышает.
func TestFetchAggNoWaitOnReadAhead(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(8 << 20)
	backend.files["/nora.bin"] = data
	if err := idx.Put(63, "/nora.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	a := p.fetchAgg
	a.opt.fillWait = 300 * time.Millisecond // бюджет ожидания фронта — тестовый
	t.Cleanup(a.resetAll)

	// Якорь [0, 4 МиБ), префикс 32 КиБ.
	handleFetchData(context.Background(), p, aggJob(63, 6300, 0, 32<<10))
	// Гейт фон-заполнения: Pread хэндла агрегатора с off ≥ 3 МиБ блокируется.
	gate := backend.openedOf("/nora.bin").setGate(3 << 20)
	// Вторая джоба подтверждает intent: продление + синхронный чанк 1 МиБ +
	// старт фона. Фон читает до 3 МиБ и встаёт на гейт.
	handleFetchData(context.Background(), p, aggJob(63, 6300, 32<<10, 32<<10))
	waitFor(t, func() bool {
		st := aggState(a, 6300)
		return len(st.windows) == 1 && st.windows[0].filled >= 3<<20
	})
	if st := aggState(a, 6300); !st.filling {
		t.Fatal("фон-заполнение не активно — сценарий не воспроизведён")
	}

	// Попадание в пределах фронта: окно 1, RA-окно 2 [4, 8 МиБ) создаётся
	// (вторая половина); фронт в момент джобы не нужен — диапазон покрыт.
	handleFetchData(context.Background(), p, aggJob(63, 6300, 5<<20/2, 32<<10)) // 2.5 МиБ
	if st := aggState(a, 6300); len(st.windows) != 2 {
		t.Fatalf("RA-окно не создано: windows=%d", len(st.windows))
	}

	// ЧУЖОЕ окно: джоба в спане окна 2 (фон таргетит окно 1) — монолит
	// НЕМЕДЛЕННО, без какого-либо ожидания.
	jobForeign := aggJob(63, 6300, 5<<20, 4096)
	start := time.Now()
	handleFetchData(context.Background(), p, jobForeign)
	if el := time.Since(start); el > time.Second {
		t.Errorf("джоба чужого окна ждала %s — ожидается немедленный монолит", el.Truncate(time.Millisecond))
	}
	calls := store.transferCalls()
	// Ответов 4: якорь, intent-джоба, попадание 2.5 МиБ, монолит чужого окна.
	if len(calls) != 4 || calls[3].status != cfapi.StatusSuccess || !cOffsetIs(calls[3], jobForeign.RequiredOffset) || !bytes.Equal(calls[3].data, data[calls[3].offset:calls[3].offset+calls[3].length]) {
		t.Fatalf("монолитный ответ чужого окна: %d ответов", len(calls))
	}
	if backend.openCount() != 2 {
		t.Errorf("открытий backend = %d, ожидается 2 (хэндл агрегатора + монолит чужого окна)", backend.openCount())
	}
	if s := a.snapshot(); s.Misses == 0 {
		t.Error("джоба чужого окна не учтена промахом агрегатора")
	}

	// СВОЁ окно-цель застрявшего фронта: джоба вне префикса ждёт БЮДЖЕТ
	// (300 мс) и, не дождавшись (фон стоит на гейте), уходит монолитом.
	jobSelf := aggJob(63, 6300, 3500<<10, 4096)
	start = time.Now()
	handleFetchData(context.Background(), p, jobSelf)
	el := time.Since(start)
	if el < 200*time.Millisecond {
		t.Errorf("джоба своего окна не ждала фронт: %s — ожидается ожидание в рамках бюджета", el.Truncate(time.Millisecond))
	}
	if el > 5*time.Second {
		t.Errorf("джоба своего окна ждала %s — завершения фона ждать нельзя (I4)", el.Truncate(time.Millisecond))
	}
	calls = store.transferCalls()
	if len(calls) != 5 || calls[4].status != cfapi.StatusSuccess || !bytes.Equal(calls[4].data, data[calls[4].offset:calls[4].offset+calls[4].length]) {
		t.Fatalf("монолитный ответ своего окна после бюджета: %d ответов", len(calls))
	}
	if backend.openCount() != 3 {
		t.Errorf("открытий backend = %d, ожидается 3 (+ монолит своего окна)", backend.openCount())
	}
	// Фон всё ещё заблокирован: окно не дочитано.
	if f := backend.openedOf("/nora.bin"); f.bytesRead() >= 4<<20 {
		t.Errorf("фон дочитал окно при держащемся гейте: bytes=%d", f.bytesRead())
	}
	// Снятие гейта: фон дочитывает окна поезда.
	close(gate)
	waitFor(t, func() bool {
		st := aggState(a, 6300)
		return !st.filling
	})
}

// cOffsetIs — offset ответа равен ожидаемому (читаемость проверок выше).
func cOffsetIs(c transferCall, want int64) bool {
	return c.offset == want
}

// TestFetchAggBulkUnchanged — спека «Bulk-джоба не агрегируется»: джоба
// len ≥ B обслуживается прежним монолитным порядком, окно не участвует и
// остаётся пригодным для следующих мелких джоб.
func TestFetchAggBulkUnchanged(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(8 << 20)
	backend.files["/bulk.bin"] = data
	if err := idx.Put(64, "/bulk.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	handleFetchData(context.Background(), p, aggJob(64, 6400, 0, 4096)) // якорь окна
	// Bulk-джоба ровно B: монолит (len < B гварда не проходит).
	handleFetchData(context.Background(), p, aggJob(64, 6400, 1<<20, fetchAggWindowBytes))

	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2", len(calls))
	}
	if c := calls[1]; c.status != cfapi.StatusSuccess || c.offset != 1<<20 || c.length != fetchAggWindowBytes || !bytes.Equal(c.data, data[1<<20:1<<20+fetchAggWindowBytes]) {
		t.Errorf("bulk-ответ: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}
	// Окно не участвует: префикс и чтения хэндла агрегатора не изменились;
	// bulk-джоба агрегатором не учитывалась вовсе.
	if st := aggState(p.fetchAgg, 6400); len(st.windows) != 1 || st.windows[0].filled != 4096 {
		t.Errorf("окно изменено bulk-джобой: %+v", st.windows)
	}
	if f := backend.openedOf("/bulk.bin"); f.preadCalls() != 1 {
		t.Errorf("вызовов Pread хэндла агрегатора = %d, ожидается 1", f.preadCalls())
	}
	if backend.openCount() != 2 {
		t.Errorf("открытий backend = %d, ожидается 2 (агрегатор + монолит bulk)", backend.openCount())
	}
	if s := p.fetchAgg.snapshot(); s.Misses != 0 || s.Opens != 1 {
		t.Errorf("bulk дошёл до агрегатора: misses=%d opens=%d, ожидается 0/1", s.Misses, s.Opens)
	}
	// Следующая мелкая джоба — по-прежнему из буфера.
	handleFetchData(context.Background(), p, aggJob(64, 6400, 0, 4096))
	calls = store.transferCalls()
	if len(calls) != 3 || calls[2].status != cfapi.StatusSuccess || !bytes.Equal(calls[2].data, data[:4096]) {
		t.Fatalf("после bulk попадание в буфер нарушено: %d ответов", len(calls))
	}
	if backend.openCount() != 2 {
		t.Errorf("попадание в буфер открыло backend: %d", backend.openCount())
	}
}

// TestFetchAggSingleHandle — спека «Один хэндл на файл»: несколько окон файла
// (ведущее + read-ahead вперёд) читаются через один backend-хэндл; хэндл
// закрывается при сбросе файла, чтение по закрытому хэндлу исключено (I7).
func TestFetchAggSingleHandle(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(20 << 20)
	backend.files["/one.bin"] = data
	if err := idx.Put(65, "/one.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	handleFetchData(context.Background(), p, aggJob(65, 6500, 0, 32<<10))     // окно 1
	handleFetchData(context.Background(), p, aggJob(65, 6500, 3<<20, 32<<10)) // вторая половина → RA-окно 2 + intent
	waitFor(t, func() bool {
		st := aggState(a, 6500)
		return len(st.windows) == 2 && !st.filling
	})
	handleFetchData(context.Background(), p, aggJob(65, 6500, 7<<20|(1<<20)/2, 32<<10)) // 7.5 МиБ → RA-окно 3
	waitFor(t, func() bool { return len(aggState(a, 6500).windows) == 3 })

	calls := store.transferCalls()
	if len(calls) != 3 || calls[2].status != cfapi.StatusSuccess {
		t.Fatalf("джобы файла не обслужены: %d ответов", len(calls))
	}
	// Бэкенд-хэндл у файла ОДИН: все окна обслужены без повторных open.
	if backend.openCount() != 1 {
		t.Errorf("открытий backend = %d, ожидается 1 (инвариант I5)", backend.openCount())
	}
	// Окна файла живы — буферы приписаны, free-list пуст.
	if bufCount, free := aggBuffers(a); bufCount != 3 || free != 0 {
		t.Errorf("буферы: live=%d free=%d, ожидается 3/0", bufCount, free)
	}
	// Сброс файла: хэндл закрыт, состояние удалено, чтение по закрытому
	// хэндлу исключено.
	h := aggHandleOf(a, 6500)
	if h == nil {
		t.Fatal("хэндл файла не найден")
	}
	a.resetFile(6500, aggResetCancel)
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("закрытий хэндла = %d, ожидается 1", backend.fileAt(0).closeCalls())
	}
	if st := aggState(a, 6500); st.exists {
		t.Error("состояние файла осталось после сброса")
	}
	if _, err := h.pread(meta.Background(), make([]byte, 16), 0); err != errAggHandleClosed {
		t.Errorf("чтение по закрытому хэндлу: err=%v, ожидается %v", err, errAggHandleClosed)
	}
	// Буферы освобождены в free-list (D5: переиспользование в рамках лимита).
	if bufCount, free := aggBuffers(a); bufCount != 3 || free != 3 {
		t.Errorf("буферы после сброса: live=%d free=%d, ожидается 3/3", bufCount, free)
	}
}

// TestFetchAggIntentThreshold — спека «Intent-порог против разовых чтений»:
// менее 64 КиБ последовательного чтения из окна — фон не стартует и backend
// не читает остаток окна; подтверждение intent — синхронный чанк ≥ 1 МиБ и
// запуск фона.
func TestFetchAggIntentThreshold(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(16 << 20)
	backend.files["/intent.bin"] = data
	if err := idx.Put(66, "/intent.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	handleFetchData(context.Background(), p, aggJob(66, 6600, 0, 16<<10))
	handleFetchData(context.Background(), p, aggJob(66, 6600, 16<<10, 16<<10))
	// 32 КиБ < 64 КиБ: фон не стартует, backend не читает остаток окна.
	if st := aggState(a, 6600); st.filling {
		t.Fatal("фон стартовал до intent-порога")
	}
	if f := backend.openedOf("/intent.bin"); f.bytesRead() != 32<<10 {
		t.Errorf("backend прочитал %d байт, ожидается 32 КиБ (только джобы)", f.bytesRead())
	}
	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2", len(calls))
	}

	// Подтверждение intent (суммарно 64 КиБ последовательного чтения):
	// синхронный чанк ≥ 1 МиБ дочитан при джобе, фон запущен.
	handleFetchData(context.Background(), p, aggJob(66, 6600, 32<<10, 32<<10))
	calls = store.transferCalls()
	if len(calls) != 3 || calls[2].status != cfapi.StatusSuccess || !bytes.Equal(calls[2].data, data[32<<10:64<<10]) {
		t.Fatalf("подтверждающая джоба не отвечена: %d ответов", len(calls))
	}
	if s := a.snapshot(); s.SyncReadBytes < fetchAggFillPortion {
		t.Errorf("синхронный intent-чанк = %d байт, ожидается ≥ 1 МиБ", s.SyncReadBytes)
	}
	if st := aggState(a, 6600); !st.filling && !(len(st.windows) == 1 && (st.windows[0].eof || st.windows[0].filled >= st.windows[0].size)) {
		t.Error("фон не запущен после подтверждения intent")
	}
	// Фон дочитывает остаток окна (порциями ≤ 1 МиБ, конвенции коротких чтений).
	waitFor(t, func() bool {
		st := aggState(a, 6600)
		return len(st.windows) == 1 && (st.windows[0].eof || st.windows[0].filled >= st.windows[0].size)
	})
	if f := backend.openedOf("/intent.bin"); f.bytesRead() < 4<<20 {
		t.Errorf("фон не дочитал окно: bytes=%d", f.bytesRead())
	}
	if f := backend.openedOf("/intent.bin"); f.preadCalls() < 5 {
		t.Errorf("чтений = %d, ожидается порциями ≤ 1 МиБ (не монолит)", f.preadCalls())
	}
}

// TestFetchAggReadAhead — спека «Read-ahead вперёд»: джобы, попадающие во
// вторую половину ведущего окна, создают следующее окно вперёд; суммарно на
// файл не более 4 окон (≤ 16 МиБ), далее — монолит.
func TestFetchAggReadAhead(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(32 << 20)
	backend.files["/ra.bin"] = data
	if err := idx.Put(67, "/ra.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	handleFetchData(context.Background(), p, aggJob(67, 6700, 0, 32<<10))     // окно 1 [0, 4 МиБ)
	handleFetchData(context.Background(), p, aggJob(67, 6700, 3<<20, 32<<10)) // вторая половина → окно 2 + intent
	waitFor(t, func() bool { st := aggState(a, 6700); return len(st.windows) == 2 && !st.filling })
	handleFetchData(context.Background(), p, aggJob(67, 6700, 7<<20+(1<<20)/2, 32<<10))  // 7.5 МиБ → окно 3
	handleFetchData(context.Background(), p, aggJob(67, 6700, 11<<20+(1<<20)/2, 32<<10)) // 11.5 МиБ → окно 4 + intent
	waitFor(t, func() bool { st := aggState(a, 6700); return len(st.windows) == 4 && !st.filling })
	// 15.5 МиБ — в спане окна 4: RA-попытка на капе ПЕРЕСТРАИВАЕТ поезд
	// (итерация 3) — окно 1 [0, 4 МиБ) целиком позади курсора уступает место
	// окну 5 [16, 20 МиБ); I2 (≤ 4 окон) соблюдён.
	handleFetchData(context.Background(), p, aggJob(67, 6700, 15<<20+(1<<20)/2, 32<<10))

	assertTrainOffs(t, a, 6700, []int64{4, 8, 12, 16})
	calls := store.transferCalls()
	if len(calls) != 5 {
		t.Fatalf("ответов = %d, ожидается 5", len(calls))
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || !bytes.Equal(c.data, data[c.offset:c.offset+c.length]) {
			t.Errorf("ответ %d: status=%#x", i, uint32(c.status))
		}
	}
	// Все джобы — через один хэндл (кэш, design.md D3).
	if backend.openCount() != 1 {
		t.Errorf("открытий backend = %d, ожидается 1", backend.openCount())
	}

	// Джоба в спане нового окна 5 — обслужена кэш-хэндлом (не монолит);
	// её intent-чанк и RA-попытка перестраивают поезд ещё на шаг
	// (окно 2 [4, 8 МиБ) уступает место окну 6 [20, 24 МиБ)).
	handleFetchData(context.Background(), p, aggJob(67, 6700, 19<<20, 32<<10))
	calls = store.transferCalls()
	if len(calls) != 6 || calls[5].status != cfapi.StatusSuccess || !bytes.Equal(calls[5].data, data[19<<20:19<<20+32<<10]) {
		t.Fatalf("джоба за спаном старых окон не обслужена окном: %d ответов", len(calls))
	}
	if backend.openCount() != 1 {
		t.Errorf("поезд обслуживает новый спан открытием backend: opens=%d", backend.openCount())
	}
	waitFor(t, func() bool { st := aggState(a, 6700); return len(st.windows) == 4 && !st.filling })
	assertTrainOffs(t, a, 6700, []int64{8, 12, 16, 20})

	// Ещё шаг: якорь за спаном поезда — окно 3 [8, 12 МиБ) уступает место
	// окну [24, 28 МиБ); moov-паттерн (seek за спан) сразу якорится.
	handleFetchData(context.Background(), p, aggJob(67, 6700, 25<<20, 32<<10))
	calls = store.transferCalls()
	if len(calls) != 7 || calls[6].status != cfapi.StatusSuccess || !bytes.Equal(calls[6].data, data[25<<20:25<<20+32<<10]) {
		t.Fatalf("якорь за спаном поезда не обслужен: %d ответов", len(calls))
	}
	waitFor(t, func() bool { st := aggState(a, 6700); return len(st.windows) == 4 && !st.filling })
	// Якорь — на off джобы (25 МиБ), не на сетке: {12, 16, 20, 25} МиБ.
	assertTrainOffs(t, a, 6700, []int64{12, 16, 20, 25})
	if backend.openCount() != 1 {
		t.Errorf("перестройка поезда открыла backend: opens=%d", backend.openCount())
	}
}

// assertTrainOffs — окна файла ровно на ожидаемых смещениях (I2: ≤ 4, поезд).
func assertTrainOffs(t *testing.T, a *fetchAggregator, key int64, wantOffsMiB []int64) {
	t.Helper()
	st := aggState(a, key)
	if len(st.windows) != len(wantOffsMiB) {
		t.Fatalf("окон = %d, ожидается %d (%v MiB)", len(st.windows), len(wantOffsMiB), wantOffsMiB)
	}
	got := make([]int64, 0, len(st.windows))
	for _, w := range st.windows {
		got = append(got, w.off)
	}
	for _, want := range wantOffsMiB {
		wantAbs := want * (1 << 20)
		found := false
		for _, g := range got {
			if g == wantAbs {
				found = true
			}
		}
		if !found {
			t.Errorf("окна поезда = %v, ожидается наличие off=%d МиБ", got, want)
		}
	}
}

// TestFetchAggMemoryLimit — спека «Лимит памяти и вытеснение»: при
// достижении глобального лимита окон мелкая джоба нового файла вытесняет
// LRU-файл (буфер в free-list, хэндл закрыт); суммарно окон ≤ лимита.
func TestFetchAggMemoryLimit(t *testing.T) {
	opt := defaultAggOptions()
	opt.maxWindows = 2
	a := newFetchAggregator(opt)
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{}}
	for _, name := range []string{"/f1.bin", "/f2.bin", "/f3.bin"} {
		backend.files[name] = patternBytes(1 << 20)
	}

	if _, oc := aggServe(a, backend, "/f1.bin", 71, 71, 0, 4096); oc != aggOpened {
		t.Fatalf("окно файла 1: outcome=%d", oc)
	}
	// Пауза: метки времени LRU на Windows имеют ограниченную гранулярность —
	// подряд обслуженные файлы должны иметь строго возрастающий lastUsed.
	time.Sleep(2 * time.Millisecond)
	if _, oc := aggServe(a, backend, "/f2.bin", 72, 72, 0, 4096); oc != aggOpened {
		t.Fatalf("окно файла 2: outcome=%d", oc)
	}
	time.Sleep(2 * time.Millisecond)
	// Третий файл при исчерпанном лимите: вытесняется LRU-файл (71 старше 72).
	dst, oc := aggServe(a, backend, "/f3.bin", 73, 73, 0, 4096)
	if oc != aggOpened {
		t.Fatalf("окно файла 3 не открылось: outcome=%d", oc)
	}
	if !bytes.Equal(dst, backend.files["/f3.bin"][:4096]) {
		t.Error("данные ответа не совпали с backend")
	}
	a.mu.Lock()
	files := len(a.files)
	a.mu.Unlock()
	if files != 2 {
		t.Errorf("файлов = %d, ожидается 2 (LRU вытеснен)", files)
	}
	if st := aggState(a, 71); st.exists {
		t.Error("вытеснён не LRU-файл 71")
	}
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("хэндл вытесненного файла не закрыт: closes=%d", backend.fileAt(0).closeCalls())
	}
	if s := a.snapshot(); s.Evictions != 1 {
		t.Errorf("evictions = %d, ожидается 1", s.Evictions)
	}
	// Бюджет памяти: живых + свободных ≤ лимита; буфер вытесненного
	// переиспользован (новой аллокации не было).
	if bufCount, free := aggBuffers(a); bufCount != 2 || free != 0 {
		t.Errorf("буферы: live=%d free=%d, ожидается 2/0 (переиспользование)", bufCount, free)
	}
	// Вытесненный файл снова отвечает — новым окном (re-open).
	if _, oc := aggServe(a, backend, "/f1.bin", 71, 71, 4096, 4096); oc != aggOpened {
		t.Fatalf("повторное окно файла 1: outcome=%d", oc)
	}
	if backend.openCount() != 4 {
		t.Errorf("открытий backend = %d, ожидается 4 (по одному re-open на вытесненный)", backend.openCount())
	}
}

// TestFetchAggTTL — спека «TTL неактивности»: 60 с (в тесте — сокращённый)
// без обслуженных джоб — окна и хэндл файла освобождены свипом; следующая
// джоба открывает окно заново.
func TestFetchAggTTL(t *testing.T) {
	opt := defaultAggOptions()
	opt.ttl = 50 * time.Millisecond
	a := newFetchAggregator(opt)
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{"/ttl.bin": patternBytes(1 << 20)}}

	if _, oc := aggServe(a, backend, "/ttl.bin", 81, 81, 0, 4096); oc != aggOpened {
		t.Fatalf("окно не открылось: outcome=%d", oc)
	}
	if backend.fileAt(0).closeCalls() != 0 {
		t.Fatal("хэндл закрыт до TTL")
	}
	time.Sleep(80 * time.Millisecond)
	a.lastSweep = time.Time{} // форс свипа (гейт 5 c — тестовый)
	a.sweep()
	if st := aggState(a, 81); st.exists {
		t.Error("состояние файла осталось после TTL")
	}
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("хэндл не закрыт по TTL: closes=%d", backend.fileAt(0).closeCalls())
	}
	// Следующая джоба открывает окно заново (новый backend-хэндл).
	dst, oc := aggServe(a, backend, "/ttl.bin", 81, 81, 4096, 4096)
	if oc != aggOpened {
		t.Fatalf("окно после TTL: outcome=%d", oc)
	}
	if !bytes.Equal(dst, backend.files["/ttl.bin"][4096:8192]) {
		t.Error("данные после re-open не совпали с backend")
	}
	if backend.openCount() != 2 {
		t.Errorf("открытий backend = %d, ожидается 2", backend.openCount())
	}
}

// TestFetchAggResetOnCancel — спека «Сброс при отмене, unpin и изменении
// файла»: CANCEL_FETCH_DATA, дошедший до джобы, сбрасывает буферы и хэндл
// файла при активных окнах; чтение по закрытому хэндлу исключено (I7).
func TestFetchAggResetOnCancel(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(8 << 20)
	backend.files["/cancel.bin"] = data
	if err := idx.Put(68, "/cancel.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	handleFetchData(context.Background(), p, aggJob(68, 6800, 0, 32<<10))
	if st := aggState(a, 6800); !st.exists || len(st.windows) != 1 {
		t.Fatal("окно не открылось")
	}
	h := aggHandleOf(a, 6800)
	if h == nil {
		t.Fatal("хэндл не найден")
	}

	// CANCEL_FETCH_DATA: джоба с выставленным флагом отмены — монолит
	// отвечает отменой, агрегатор сбрасывает состояние файла.
	job := aggJob(68, 6800, 1<<20, 4096)
	job.Cancel.Store(true)
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответ отмены: %d ответов, статус %#x", len(calls), uint32(calls[len(calls)-1].status))
	}
	if st := aggState(a, 6800); st.exists {
		t.Error("состояние файла осталось после отмены")
	}
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("хэндл не закрыт при отмене: closes=%d", backend.fileAt(0).closeCalls())
	}
	if _, err := h.pread(meta.Background(), make([]byte, 16), 0); err != errAggHandleClosed {
		t.Errorf("чтение по закрытому хэндлу: err=%v, ожидается %v", err, errAggHandleClosed)
	}
	// Буферы освобождены в free-list (D5) — доступны переиспользованию.
	if bufCount, free := aggBuffers(a); bufCount != 1 || free != 1 {
		t.Errorf("буферы после отмены: live=%d free=%d, ожидается 1/1", bufCount, free)
	}
	// Отмена задания, не дошедшая до агрегатора (ключ не раскрыт), — no-op.
	a.mu.Lock()
	a.files[6800] = &aggFile{key: 6800, lastUsed: time.Now()}
	a.mu.Unlock()
	job2 := aggJob(68, 0, 1<<20, 4096)
	job2.Cancel.Store(true)
	handleFetchData(context.Background(), p, job2)
	if st := aggState(a, 6800); !st.exists {
		t.Error("состояние сброшено отменой задания с нулевым ключом (no-op нарушен)")
	}
	a.mu.Lock()
	delete(a.files, 6800)
	a.mu.Unlock()
}

// TestFetchAggResetOnSessionRemove — T3 (спека «Границы и сброс»): удаление/
// сброс сессии файла из реестра по любой причине (Hydrate-поток, on-the-fly
// unpin — обе проходят hydrationRegistry.remove) сбрасывает окна и хэндл.
func TestFetchAggResetOnSessionRemove(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, true)
	data := patternBytes(4 << 20)
	backend.files["/sess.bin"] = data
	if err := idx.Put(69, "/sess.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	handleFetchData(context.Background(), p, aggJob(69, 6900, 0, 32<<10))
	if st := aggState(a, 6900); !st.exists || len(st.windows) != 1 {
		t.Fatal("окно не открылось")
	}

	// Удаление сессии (любая причина — Hydrate-поток закончен): хук реестра
	// сбрасывает состояние агрегатора этого файла.
	sess := p.hydration.add(6900, 0, 1<<20, hydrationBlock)
	p.hydration.remove(6900, sess)
	if st := aggState(a, 6900); st.exists {
		t.Error("окна не сброшены удалением сессии")
	}
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("хэндл не закрыт при удалении сессии: closes=%d", backend.fileAt(0).closeCalls())
	}
	// На fetch-джобы сессии ответ не менялся: джоба была отвечена до сброса.
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
		t.Fatalf("ответ джобы: %d ответов", len(calls))
	}
	// Повторное удаление несуществующей сессии — no-op без паники.
	p.hydration.remove(6900, sess)
}

// TestFetchAggDisabledUnchanged — T2: при --fetch-aggregate OFF (дефолт) путь
// readFetch побайтно прежний; с включённым агрегатором задания без FileKey
// тоже идут монолитом (гвард I6).
func TestFetchAggDisabledUnchanged(t *testing.T) {
	p, backend, store, idx := newAggTestProvider(t, false)
	if p.fetchAgg != nil {
		t.Fatal("агрегатор создан без WithFetchAggregate (дефолт OFF нарушен)")
	}
	data := patternBytes(10 << 20)
	backend.files["/off.bin"] = data
	if err := idx.Put(70, "/off.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	// Первый цикл: 10 МиБ > P — порционная доставка (итерация 3б, fetch.go
	// монолитная ветка при выключенном агрегаторе): 8+2 МиБ порциями.
	handleFetchData(context.Background(), p, fetchJob(70, 0, int64(len(data))))
	// Второй: середина файла (3 МиБ ≤ P) — монолит.
	handleFetchData(context.Background(), p, fetchJob(70, 5<<20, 3<<20))

	calls := store.transferCalls()
	if len(calls) != 3 {
		t.Fatalf("ответов = %d, ожидается 3 (2 порции + монолит середины)", len(calls))
	}
	if c := calls[0]; c.status != cfapi.StatusSuccess || c.offset != 0 || c.length != hydrationPortion || !bytes.Equal(c.data, data[:hydrationPortion]) {
		t.Errorf("порция 1: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}
	if c := calls[1]; c.status != cfapi.StatusSuccess || c.offset != hydrationPortion || c.length != int64(len(data))-hydrationPortion || !bytes.Equal(c.data, data[hydrationPortion:]) {
		t.Errorf("порция 2: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}
	if c := calls[2]; c.status != cfapi.StatusSuccess || c.offset != 5<<20 || c.length != 3<<20 || !bytes.Equal(c.data, data[5<<20:8<<20]) {
		t.Errorf("монолит середины: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}
	if f := backend.openedOf("/off.bin"); f == nil || f.preadCalls() != 2 {
		t.Errorf("вызовов Pread = %d, ожидается 2 (по порции ≤ P)", backend.fileAt(0).preadCalls())
	}
	if backend.openCount() != 2 {
		t.Errorf("открытий = %d, ожидается 2 (по одному на задание)", backend.openCount())
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}

	// Фаза 2: агрегатор включён, но FileKey не раскрыт (0) — монолит (I6).
	p2, backend2, _, idx2 := newAggTestProvider(t, true)
	backend2.files["/nokey.bin"] = patternBytes(1 << 20)
	if err := idx2.Put(75, "/nokey.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	handleFetchData(context.Background(), p2, fetchJob(75, 0, 1<<20)) // FileKey == 0
	if s := p2.fetchAgg.snapshot(); s.Opens != 0 || s.Hits != 0 || s.Misses != 0 {
		t.Errorf("задание без FileKey дошло до агрегатора: %+v", s)
	}
	if st := aggState(p2.fetchAgg, 0); st.exists {
		t.Error("состояние файла с нулевым ключом создано")
	}
	if backend2.openCount() != 1 {
		t.Errorf("открытий = %d, ожидается 1 (монолит)", backend2.openCount())
	}
}

// TestFetchAggDiagnostics — спека «Диагностика без шторма»: поток джоб из
// окна (сотни buffer-hit) не выпускает полных записей FETCH_AGG (только
// редкие события), попадания учитываются счётчиками; сводка
// FETCH_AGG_SUMMARY — не чаще раза в 5 с.
func TestFetchAggDiagnostics(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{"/diag.bin": patternBytes(1 << 20)}}

	hook := &logCapture{}
	logger.AddHook(hook)

	// Якорь: одно редкое событие window-open (базовая линия логов — после
	// якоря: первый serve выполняет свип со сводкой — это тоже редкое событие).
	if _, oc := aggServe(a, backend, "/diag.bin", 91, 91, 0, 32<<10); oc != aggOpened {
		t.Fatalf("окно не открылось: outcome=%d", oc)
	}
	baselineAgg := hook.count("FETCH_AGG ")
	baselineSummary := hook.count("FETCH_AGG_SUMMARY")
	// Сотни попаданий в префикс окна: полных записей нет, счётчики растут.
	for i := 1; i <= 100; i++ {
		dst, oc := aggServe(a, backend, "/diag.bin", 91, 91, int64(i*256), 256)
		if oc != aggHit {
			t.Fatalf("джоба %d: outcome=%d, ожидается aggHit", i, oc)
		}
		if !bytes.Equal(dst, backend.files["/diag.bin"][int64(i*256):int64(i*256)+256]) {
			t.Fatalf("джоба %d: данные не совпали с backend", i)
		}
	}
	// На сотню попаданий — ни одной полной записи: полные записи FETCH_AGG
	// только на редкие события (window-open якоря — до базовой линии).
	if n := hook.count("FETCH_AGG ") - baselineAgg; n != 0 {
		t.Errorf("полных записей FETCH_AGG на 100 попаданий = %d, ожидается 0 (попадания — счётчики)", n)
	}
	if n := hook.count("event=window-open"); n != 1 {
		t.Errorf("записей window-open = %d, ожидается 1", n)
	}
	s := a.snapshot()
	if s.Hits != 100 || s.HitBytes != 100*256 {
		t.Errorf("счётчики попаданий: hits=%d hitBytes=%d, ожидается 100/%d", s.Hits, s.HitBytes, 100*256)
	}

	// Сводка — из sweep: первая — выпущена, повторная в течение 5 c — гейт.
	a.lastSweep = time.Time{}
	a.sweep()
	if n := hook.count("FETCH_AGG_SUMMARY") - baselineSummary; n != 1 {
		t.Errorf("сводок = %d, ожидается 1", n)
	}
	a.sweep()
	if n := hook.count("FETCH_AGG_SUMMARY") - baselineSummary; n != 1 {
		t.Errorf("сводка чаще раза в 5 с: %d", n)
	}
	// По истечении интервала — следующая сводка.
	a.lastSweep = time.Time{}
	a.sweep()
	if n := hook.count("FETCH_AGG_SUMMARY") - baselineSummary; n != 2 {
		t.Errorf("сводок после интервала = %d, ожидается 2", n)
	}
}

// TestFetchAggResetWhileFilling — регресс гонки владения буфером окна
// (ревью, blocker): сброс файла при активном фон-заполнении и при продлении
// запиненной джобой. retire оставляет буфер за живым владельцем (refs>0),
// владелец освобождает его в точке отпускания busy/пина — free-list не
// выдаёт буфер, пока в него пишут; данные нового окна не искажены, panic нет.
func TestFetchAggResetWhileFilling(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{"/race.bin": patternBytes(8 << 20)}}
	const key = int64(92)

	// Фаза 1 — фон-заполнение стоит на гейте чтения, сброс файла: буфер
	// остаётся за фоном (пин), освобождается при его отпускании (fillCancel
	// снимает гейт по ctx), уходит в free-list.
	if _, oc := aggServe(a, backend, "/race.bin", key, 92, 0, 32<<10); oc != aggOpened {
		t.Fatalf("якорь: outcome=%d", oc)
	}
	gate := backend.fileAt(0).setGate(3 << 20)
	if _, oc := aggServe(a, backend, "/race.bin", key, 92, 32<<10, 32<<10); oc != aggExtended {
		t.Fatalf("intent-джоба: outcome=%d", oc)
	}
	waitFor(t, func() bool {
		st := aggState(a, key)
		return len(st.windows) == 1 && st.windows[0].filled >= 3<<20
	})
	a.resetFile(key, aggResetCancel) // ждёт fillDone: fillCancel снимает гейт по ctx, буфер освобождает владелец
	close(gate)                      // снятие гейта после сброса (фидбэк-гигиена последовательности ревью)
	if st := aggState(a, key); st.exists {
		t.Fatal("состояние файла осталось после сброса при активном фоне")
	}
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("хэндл не закрыт при сбросе: closes=%d", backend.fileAt(0).closeCalls())
	}
	if bufCount, free := aggBuffers(a); bufCount != 1 || free != 1 {
		t.Fatalf("буферы после сброса: live=%d free=%d, ожидается 1/1 (освобождены фоном, не потеряны)", bufCount, free)
	}

	// Фаза 2 — новый serve переиспользует освобождённый буфер; данные верны.
	dst, oc := aggServe(a, backend, "/race.bin", key, 92, 0, 32<<10)
	if oc != aggOpened {
		t.Fatalf("новое окно: outcome=%d", oc)
	}
	if !bytes.Equal(dst, backend.files["/race.bin"][:32<<10]) {
		t.Error("данные нового окна искажены (переиспользованный буфер)")
	}
	if bufCount, free := aggBuffers(a); bufCount != 1 || free != 0 {
		t.Errorf("буферы после re-anchor: live=%d free=%d, ожидается 1/0 (переиспользование, новой аллокации нет)", bufCount, free)
	}

	// Фаза 3 — продление запиненной джобой стоит на гейте, сброс: буфер
	// остаётся за джобой (retire пиновские не трогает), освобождается в её
	// releaseWindow; джоба уходит монолитом (aggMiss), panic нет.
	gate2 := backend.fileAt(1).setGate(32 << 10) // pread продления с off 32 КиБ
	var oc4 aggOutcome
	done4 := make(chan struct{})
	go func() {
		defer close(done4)
		_, oc4 = aggServe(a, backend, "/race.bin", key, 92, 32<<10, 64<<10)
	}()
	waitFor(t, func() bool { return backend.fileAt(1).preadCalls() == 2 }) // якорь + продление вошли в pread
	resetDone := make(chan struct{})
	go func() {
		defer close(resetDone)
		a.resetFile(key, aggResetCancel)
	}()
	// Ждём фактического retire: файл удалён из карты, окна помечены dead;
	// джоба всё ещё заблокирована в pread (gate2) — её пин при retire удержал
	// буфер за ней (retire пиновские не трогает).
	waitFor(t, func() bool { return !aggState(a, key).exists })
	close(gate2) // продление завершает pread: dead-публикация → miss → releaseWindow
	<-done4
	<-resetDone
	if oc4 != aggMiss {
		t.Errorf("продление при сбросе: outcome=%d, ожидается aggMiss (монолит)", oc4)
	}
	if st := aggState(a, key); st.exists {
		t.Error("состояние файла осталось после сброса (фаза 3)")
	}
	// Буфер освобождён ровно один раз: в free-list, без утечки и дабл-фри.
	if bufCount, free := aggBuffers(a); bufCount != 1 || free != 1 {
		t.Errorf("буферы после сброса фазы 3: live=%d free=%d, ожидается 1/1", bufCount, free)
	}
	// Следующий serve переиспользует буфер: данные не искажены, panic нет.
	dst5, oc5 := aggServe(a, backend, "/race.bin", key, 92, 4096, 4096)
	if oc5 != aggOpened {
		t.Fatalf("окно после сброса фазы 3: outcome=%d", oc5)
	}
	if !bytes.Equal(dst5, backend.files["/race.bin"][4096:8192]) {
		t.Error("данные окна после переиспользования буфера искажены")
	}
}

// TestFetchAggEventsResetByIno — T3 (design.md D11, minor-3 ревью): события
// изменения (FILE_WRITTEN) и удаления (FILE_DELETED) файла сбрасывают окна
// агрегации по inode; чужой inode — no-op (состояние и хэндл целы).
// Own-события первыми: foreign-ветки применителя мутируют фикстуру
// (conflict-copy/пересоздание записи), что мешало бы последующим own-проверкам.
func TestFetchAggEventsResetByIno(t *testing.T) {
	p, e, _, fstore, idx, _ := newApplyEvents(t, nil)
	backend := &aggTestBackend{files: map[string][]byte{"/ev.bin": patternBytes(1 << 20)}}
	p.fbackend = backend
	p.WithFetchAggregate(true)
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	const (
		ino = uint64(880)
		key = int64(8800)
	)
	seedPlaceholder(t, p, fstore, "/ev.bin", ino, 3, baseTime(), true, false)
	buildState := func() {
		if _, oc := aggServe(a, backend, "/ev.bin", key, ino, 0, 32<<10); oc != aggOpened {
			t.Fatalf("окно не открылось: outcome=%d", oc)
		}
		if st := aggState(a, key); !st.exists || len(st.windows) != 1 {
			t.Fatal("состояние не построено")
		}
	}

	// Состояние #1 + прямой unit-вызов: чужой inode — no-op (состояние цело).
	buildState()
	a.resetByIno(999999)
	if st := aggState(a, key); !st.exists {
		t.Fatal("resetByIno(чужой) сбросил состояние")
	}

	// FILE_WRITTEN своего inode (размер события отличен от локального — мимо
	// noop-проверки): сброс состояния + закрытие хэндла.
	evOwn := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/ev.bin", ino, 9, baseTime().Add(time.Hour).UnixNano())
	_ = applyOne(e, evOwn)
	if st := aggState(a, key); st.exists {
		t.Error("FILE_WRITTEN не сбросил окна агрегации")
	}
	if backend.fileAt(0).closeCalls() != 1 {
		t.Errorf("хэндл не закрыт при FILE_WRITTEN: closes=%d", backend.fileAt(0).closeCalls())
	}

	// FILE_DELETED своего inode: сброс + закрытие хэндла (второй open).
	buildState()
	if backend.fileAt(1).closeCalls() != 0 {
		t.Fatal("хэндл закрыт до события удаления")
	}
	if _, ok := idx.Path(ino); !ok {
		t.Fatal("запись индекса потеряна перед FILE_DELETED")
	}
	evDel := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/ev.bin", ino, 0, 0)
	if v := applyOne(e, evDel); v != verdictApplied {
		t.Fatalf("verdict FILE_DELETED = %v, ожидается applied", v)
	}
	if st := aggState(a, key); st.exists {
		t.Error("FILE_DELETED не сбросил окна агрегации")
	}
	if backend.fileAt(1).closeCalls() != 1 {
		t.Errorf("хэндл не закрыт при FILE_DELETED: closes=%d, ожидается 1", backend.fileAt(1).closeCalls())
	}

	// Состояние #3 — foreign-ветки последними (мутируют фикстуру): own-DELETED
	// выше снял запись индекса и локальный файл — пересев для identity-гвarda.
	seedPlaceholder(t, p, fstore, "/ev.bin", ino, 3, baseTime(), true, false)
	buildState()
	// FILE_DELETED чужого inode — conflict-skip до хука, состояние цело.
	evDelForeign := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_DELETED, "/ev.bin", 555, 0, 0)
	if v := applyOne(e, evDelForeign); v != verdictSkipped {
		t.Fatalf("verdict FILE_DELETED чужого inode = %v, ожидается skipped", v)
	}
	if st := aggState(a, key); !st.exists {
		t.Fatal("чужой inode FILE_DELETED сбросил состояние агрегатора")
	}
	if backend.fileAt(2).closeCalls() != 0 {
		t.Errorf("хэндл закрыт при чужом inode: closes=%d", backend.fileAt(2).closeCalls())
	}

	// FILE_WRITTEN чужого inode — identity-гвард применителя уводит в ветку
	// FILE_CREATED (мимо хука сброса): состояние агрегатора цело.
	evForeign := evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/ev.bin", 555, 9, baseTime().Add(time.Hour).UnixNano())
	_ = applyOne(e, evForeign)
	if st := aggState(a, key); !st.exists {
		t.Fatal("чужой inode FILE_WRITTEN сбросил состояние агрегатора")
	}
	if backend.fileAt(2).closeCalls() != 0 {
		t.Errorf("хэндл закрыт при чужом inode FILE_WRITTEN: closes=%d", backend.fileAt(2).closeCalls())
	}
}

// TestFetchAggWaitFillFrontHit — спека «Джоба ждёт фронт заполнения своего
// окна ограниченно» (итерация 3): джоба вне префикса СВОЕГО окна-цели ждёт
// публикации порций (fillProgress) и отвечается из буфера без backend-хода,
// как только фронт докрывает диапазон.
func TestFetchAggWaitFillFrontHit(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{"/front.bin": patternBytes(8 << 20)}}
	const key = int64(93)

	if _, oc := aggServe(a, backend, "/front.bin", key, 93, 0, 32<<10); oc != aggOpened {
		t.Fatalf("якорь: outcome=%d", oc)
	}
	// Гейт ДО intent-джобы: первая же порция фона (off ≈ 1.06 МиБ ≥ 1.05 МиБ)
	// встаёт детерминированно — инстантный фейковый backend не перегонит фронт.
	gate := backend.fileAt(0).setGate((105 << 20) / 100)
	// Intent: продление + синхронный чанк 1 МиБ (off 64 КиБ < гейта — читается)
	// + старт фона; фронт замерает на 1.0625 МиБ.
	if _, oc := aggServe(a, backend, "/front.bin", key, 93, 32<<10, 32<<10); oc != aggExtended {
		t.Fatalf("intent-джоба: outcome=%d", oc)
	}
	waitFor(t, func() bool {
		st := aggState(a, key)
		return len(st.windows) == 1 && st.windows[0].filled >= 1<<20 && st.filling
	})

	// Джоба за фронтом (1.05 МиБ > 1.0625 МиБ — локальный конец 1.08 МиБ):
	// ждёт публикации порции СВОЕГО окна; через 150 мс гейт снимается — фронт
	// докрывает диапазон — HIT из буфера, backend не открывался.
	time.AfterFunc(150*time.Millisecond, func() { close(gate) })
	start := time.Now()
	dst, oc := aggServe(a, backend, "/front.bin", key, 93, (105<<20)/100, 32<<10)
	el := time.Since(start)
	if oc != aggHit {
		t.Fatalf("outcome = %d, ожидается aggHit (езда на фронте своего окна)", oc)
	}
	if !bytes.Equal(dst, backend.files["/front.bin"][(105<<20)/100:(105<<20)/100+32<<10]) {
		t.Error("данные фронта не совпали с backend")
	}
	if el < 100*time.Millisecond {
		t.Errorf("джоба не ждала фронт: %s — ожидается ожидание до публикации порции", el.Truncate(time.Millisecond))
	}
	if backend.openCount() != 1 {
		t.Errorf("открытий backend = %d, ожидается 1 (hit без монолита)", backend.openCount())
	}
	if s := a.snapshot(); s.Hits == 0 || s.Misses != 0 {
		t.Errorf("счётчики: hits=%d misses=%d, ожидается попадание без промаха", s.Hits, s.Misses)
	}
}

// TestFetchAggWindowTrainAdvance — регресс прод-дефекта застывшего поезда
// (итерация 3): последовательное чтение 40 МиБ через 64К-джобы — поезд окон
// переезжает за курсором (старые позади курсора уступают место новым якорям),
// hits доминируют, miss-шторма нет, I2 (≤ 4 окон) соблюдён на каждом шаге.
func TestFetchAggWindowTrainAdvance(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	const total = 40 << 20
	const jobLen = 64 << 10
	backend := &aggTestBackend{files: map[string][]byte{"/train.bin": patternBytes(48 << 20)}}
	const key = int64(95)

	var hits, opened, extended, misses int
	const jobs = int(total / jobLen)
	for i := 0; i < jobs; i++ {
		off := int64(i) * jobLen
		dst, oc := aggServe(a, backend, "/train.bin", key, 95, off, jobLen)
		switch oc {
		case aggHit:
			hits++
		case aggOpened:
			opened++
		case aggExtended:
			extended++
		case aggMiss:
			misses++
		default:
			t.Fatalf("джоба %d: неожиданный outcome=%d", i, oc)
		}
		// Байт-в-байт на выборке и на каждом 32-м шаге: поезд не портит данные.
		if i%32 == 0 || i == jobs-1 {
			if !bytes.Equal(dst, backend.files["/train.bin"][off:off+jobLen]) {
				t.Fatalf("джоба %d (off=%d): данные не совпали с backend", i, off)
			}
		}
		// I2 на каждом шаге: на файле не более 4 окон.
		if st := aggState(a, key); len(st.windows) > 4 {
			t.Fatalf("джоба %d: окон %d > 4 (I2 нарушен)", i, len(st.windows))
		}
	}

	st := a.snapshot()
	if st.Hits != int64(hits) || st.Misses != int64(misses) {
		t.Fatalf("счётчики расходятся с исходами: hits=%d/%d misses=%d/%d", st.Hits, hits, st.Misses, misses)
	}
	if hits < 580 {
		t.Errorf("hits = %d из %d — hits должны доминировать в последовательном чтении", hits, jobs)
	}
	if misses > 30 {
		t.Errorf("misses = %d — miss-шторма быть не должно (порог 30)", misses)
	}
	if opened+extended == 0 {
		t.Fatal("якорей/продлений нет — поезд не строился")
	}
	// Поезд переезжал: окон создано заметно больше начальных 4+RA.
	if st.Opens < 10 {
		t.Errorf("opens = %d — ожидается ≥ 10 (переезд поезда за курсором 40 МиБ)", st.Opens)
	}
	// Фон ехал вместе с поездом (read-ahead живых окон).
	if st.FillBytes == 0 {
		t.Error("fillBytes = 0 — фон не заполнял окна поезда")
	}
	// Глобальный LRU не должен был вмешаться (4 окна файла < лимита 8).
	if st.Evictions != 0 {
		t.Errorf("evictions = %d — глобальное вытеснение не ожидалось", st.Evictions)
	}
	if bufCount, _ := aggBuffers(a); bufCount > 8 {
		t.Errorf("буферов %d > лимита 8 (I1 нарушен)", bufCount)
	}
	// Инвариант финала: ≤ 4 окон, файл жив; следующий шаг чтения — снова hit.
	if stt := aggState(a, key); len(stt.windows) > 4 || !stt.exists {
		t.Fatalf("финал: windows=%d exists=%v", len(stt.windows), stt.exists)
	}
	dst, oc := aggServe(a, backend, "/train.bin", key, 95, total, jobLen)
	if oc != aggHit && oc != aggExtended && oc != aggOpened {
		t.Fatalf("джоба за 40 МиБ: outcome=%d — чтение любого объёма не должно навсегда уходить в монолит", oc)
	}
	if !bytes.Equal(dst, backend.files["/train.bin"][total:total+jobLen]) {
		t.Error("данные за 40 МиБ не совпали с backend")
	}
}
