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

// Тесты пула гидратации (задачи 3.1–3.4): ровно один CfExecute(TRANSFER_DATA)
// на задание, чтение порциями не больше fetchBlock, отмена между порциями,
// ошибки backend, разрешение inode → путь (карта + ResolveIno, U12),
// переполнение очереди (U13), отсутствие утечек горутин. cldapi.dll не
// вызывается — fetchBackend и placeholderStore подменные (инвариант
// «Движок проверяется без CfAPI»).
package cfprovider

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta"
)

// patternBytes — детерминированные данные для проверки байт-в-байт.
func patternBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + 7)
	}
	return b
}

// fakeFetchFile — подменный открытый файл: данные в памяти, хук после
// чтения (установка job.Cancel между порциями), настраиваемая ошибка.
// cause — типизированная причина отказного чтения (change
// fix-cfapi-fetch-fail-fast, задача 5.2): ReadCause повторяет способность
// *fs.File — доказанное отсутствие объекта доходит до fetchMissingCause.
type fakeFetchFile struct {
	data    []byte
	onRead  func(call int, off int64)
	readErr error
	cause   error
	calls   int
}

func (f *fakeFetchFile) ReadCause() error { return f.cause }

func (f *fakeFetchFile) Pread(ctx meta.Context, b []byte, off int64) (int, error) {
	f.calls++
	if f.onRead != nil {
		f.onRead(f.calls, off)
	}
	if f.readErr != nil {
		return 0, f.readErr
	}
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	return copy(b, f.data[off:]), nil
}

func (f *fakeFetchFile) Close(ctx meta.Context) syscall.Errno { return 0 }

// fakeFetchBackend — подменный fetchBackend: файлы в памяти, настраиваемая
// ошибка Open.
type fakeFetchBackend struct {
	mu       sync.Mutex
	files    map[string][]byte
	openErr  syscall.Errno
	openCnt  int
	lastFile *fakeFetchFile
	fileHook func(f *fakeFetchFile)
}

func (b *fakeFetchBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.openCnt++
	if b.openErr != 0 {
		return nil, b.openErr
	}
	f := &fakeFetchFile{data: b.files[path]}
	if b.fileHook != nil {
		b.fileHook(f)
	}
	b.lastFile = f
	return f, 0
}

func (b *fakeFetchBackend) opens() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openCnt
}

func (b *fakeFetchBackend) file() *fakeFetchFile {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastFile
}

// fetchJob — задание FETCH_DATA с ключами по fileID (удобно для проверок
// «ровно один ответ на задание»).
func fetchJob(fileID uint64, off, length int64) *cfapi.FetchDataJob {
	return &cfapi.FetchDataJob{
		ConnectionKey:  cfapi.ConnectionKey{Internal: 1},
		TransferKey:    cfapi.TransferKey(100 + fileID),
		RequestKey:     cfapi.RequestKey(200 + fileID),
		FileID:         fileID,
		RequiredOffset: off,
		RequiredLength: length,
	}
}

// newFetchTestProvider — провайдер с подменными backend/store и реальным
// диспетчером; Start не вызывается (воркеры запускаются тестом явно).
func newFetchTestProvider(t *testing.T) (*Provider, *fakeFetchBackend, *fakeStore, *Index, *cfapi.Dispatcher) {
	t.Helper()
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	backend := &fakeFetchBackend{files: map[string][]byte{}}
	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())
	p := New(t.TempDir(), "fetch-vol", &fakeSyncRootAPI{registered: true}, d)
	p.idx = idx
	p.store = store
	p.fbackend = backend
	// Порядок линии: тесты постановки после ответа проверяют откат (change
	// fix-cfapi-whole-file-single-read).
	p.wholeFileIssueWait = 0
	return p, backend, store, idx, d
}

// waitFor крутит условие до дедлайна (воркеры асинхронны).
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !cond() {
		t.Fatal("условие не выполнено за 3 c")
	}
}

// TestFetchHydrationHappyPath — спека «Содержимое совпадает с backend»:
// чтение 10 MiB (> P) идёт ПОРЦИОННО (итерация 3б: 2 порции 8+2 МиБ,
// немедленный TransferData каждой), данные байт-в-байт совпадают с backend,
// буфер возвращён в пул, задание снято с учёта. Второе задание с ненулевым
// offset (3 MiB ≤ P) читает середину файла монолитом — ровно один ответ.
func TestFetchHydrationHappyPath(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	job := fetchJob(7, 0, int64(len(data)))
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	// 10 MiB > P — порционная доставка: 8 + 2 МиБ, финального CfExecute нет.
	if len(calls) != 2 {
		t.Fatalf("ответов TRANSFER_DATA = %d, ожидается 2 (порции 8+2 МиБ)", len(calls))
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("порция %d: status = %#x, ожидается SUCCESS", i, uint32(c.status))
		}
		if c.transferKey != job.TransferKey || c.requestKey != job.RequestKey {
			t.Errorf("порция %d: ключи ответа не совпали с заданием", i)
		}
		if c.length > hydrationPortion {
			t.Errorf("порция %d: length=%d > P=%d", i, c.length, hydrationPortion)
		}
	}
	if calls[0].offset != 0 || calls[0].length != hydrationPortion || !bytes.Equal(calls[0].data, data[:hydrationPortion]) {
		t.Error("порция 1 не совпала с backend (offset/данные)")
	}
	if calls[1].offset != hydrationPortion || calls[1].length != int64(len(data))-hydrationPortion || !bytes.Equal(calls[1].data, data[hydrationPortion:]) {
		t.Error("порция 2 не совпала с backend (offset/данные)")
	}
	if f := backend.file(); f == nil || f.calls != 2 {
		t.Errorf("вызовов Pread = %d, ожидается 2 (по порции ≤ P)", backend.file().calls)
	}
	if backend.opens() != 1 {
		t.Errorf("открытий файла = %d, ожидается 1", backend.opens())
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
	if d := p.dispatch.(*cfapi.Dispatcher); d.ActiveFetch() != 0 {
		t.Errorf("задание не снято с учёта: ActiveFetch = %d", d.ActiveFetch())
	}

	// Частичная гидрация: чтение середины файла (спека «Частичная
	// гидрация» — читается диапазон, не весь файл).
	jobMid := fetchJob(7, 5<<20, 3<<20)
	handleFetchData(context.Background(), p, jobMid)
	calls = store.transferCalls()
	if len(calls) != 3 {
		t.Fatalf("после второго задания ответов = %d, ожидается 3 (2 порции + монолит середины)", len(calls))
	}
	c := calls[2]
	if c.status != cfapi.StatusSuccess || c.offset != 5<<20 || c.length != 3<<20 {
		t.Errorf("второй ответ: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}
	if !bytes.Equal(c.data, data[5<<20:8<<20]) {
		t.Error("данные середины файла не совпали с backend")
	}
}

// TestFetchCancelBeforeStart — задание, отменённое в очереди, отвечает
// статусом отмены без открытия файла.
func TestFetchCancelBeforeStart(t *testing.T) {
	p, backend, store, _, _ := newFetchTestProvider(t)
	job := fetchJob(9, 0, 1<<20)
	job.Cancel.Store(true)

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1 (ровно один CfExecute и при отмене)", len(calls))
	}
	if calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Errorf("status = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[0].status))
	}
	// Отказ/отмена несёт ЗАПРОШЕННЫЙ диапазон без данных (Length=0 фильтр
	// отвергает ERROR_CLOUD_FILE_INVALID_REQUEST — живой кейс 27.11; сэмпл
	// CloudMirror передаёт RequiredLength).
	if calls[0].length != int64(1<<20) || len(calls[0].data) != 0 {
		t.Errorf("ответ отмены: length=%d data=%d, want RequiredLength=1MiB без данных", calls[0].length, len(calls[0].data))
	}
	if backend.opens() != 0 {
		t.Errorf("файл открыт при отменённом задании: %d", backend.opens())
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён: Busy = %d", p.bufs.Busy())
	}
}

// TestFetchCancelMidRead — спека «Прерванное чтение» (задача 3.3): отмена
// во время чтения останавливает цикл между порциями; порционная доставка
// (итерация 3б: 10 MiB > P) сохраняет УЖЕ доставленные порции, ответ отмены
// покрывает только остаток; буфер возвращён в пул.
func TestFetchCancelMidRead(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20) // 3 порции: 4 + 4 + 2 MiB
	backend.files["/big.bin"] = data
	if err := idx.Put(8, "/big.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	job := fetchJob(8, 0, int64(len(data)))
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				// Отмена приходит во время первой порции: воркер увидит флаг
				// перед второй (проверка между порциями); порция 1 уже
				// доставлена — ответ отмены покроет только остаток.
				job.Cancel.Store(true)
			}
		}
	}
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (порция 1 доставлена + ответ отмены на остаток)", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion {
		t.Errorf("порция 1: status=%#x offset=%d length=%d, ожидается SUCCESS [0, 8 МиБ)", uint32(calls[0].status), calls[0].offset, calls[0].length)
	}
	if calls[1].status != cfapi.StatusCloudFileRequestCanceled {
		t.Errorf("status = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[1].status))
	}
	// Отмена покрывает ТОЛЬКО остаток (доставленные порции не перекрываются,
	// I4): offset=8 МиБ, length=2 МиБ, без данных.
	if calls[1].offset != hydrationPortion || calls[1].length != int64(10<<20)-hydrationPortion {
		t.Errorf("ответ отмены: offset=%d length=%d, ожидается остаток [8 МиБ, 10 МиБ)", calls[1].offset, calls[1].length)
	}
	if len(calls[1].data) != 0 {
		t.Errorf("ответ отмены несёт данные: %d байт", len(calls[1].data))
	}
	if f := backend.file(); f.calls != 1 {
		t.Errorf("вызовов Pread = %d, ожидается 1 (отмена между порциями, остаток не читался)", f.calls)
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
}

// TestFetchResolveInoFallback — U12 (задача 3.2): промах карты индекса —
// подъём по родителям через ResolveIno; найденный путь обслуживает задание.
func TestFetchResolveInoFallback(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/resolved.bin"] = data
	resolved := false
	idx.SetResolver(func(ctx context.Context, ino uint64) (string, bool) {
		resolved = true
		return "/resolved.bin", true
	})

	job := fetchJob(11, 0, int64(len(data)))
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess {
		t.Fatalf("status = %#x, ожидается SUCCESS", uint32(calls[0].status))
	}
	if !bytes.Equal(calls[0].data, data) {
		t.Error("данные после ResolveIno не совпали с backend")
	}
	if !resolved {
		t.Error("резолвер подъёма по родителям не вызван (промах карты не обработан)")
	}
}

// TestFetchPathNotFound — ни карта, ни подъём не знают inode: ответ
// STATUS_OBJECT_NAME_NOT_FOUND (класс отказа), ровно один, без открытия.
func TestFetchPathNotFound(t *testing.T) {
	p, backend, store, _, _ := newFetchTestProvider(t)
	job := fetchJob(404, 0, 1<<20)

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusObjectNameNotFound {
		t.Errorf("status = %#x, ожидается OBJECT_NAME_NOT_FOUND", uint32(calls[0].status))
	}
	if backend.opens() != 0 {
		t.Errorf("файл открыт при неразрешённом пути: %d", backend.opens())
	}
}

// TestFetchOpenError — задача 3.4: ошибка Open отвечает кодом ошибки
// (ENOENT → OBJECT_NAME_NOT_FOUND через StatusFromErrno), процесс жив.
func TestFetchOpenError(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	if err := idx.Put(12, "/gone.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.openErr = syscall.ENOENT
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, fetchJob(12, 0, 1<<20))

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusObjectNameNotFound {
		t.Errorf("status = %#x, ожидается OBJECT_NAME_NOT_FOUND (ENOENT)", uint32(calls[0].status))
	}
}

// TestFetchReadError — задача 3.4: ошибка чтения (EIO в порции) — один
// ответ STATUS_IO_DEVICE_ERROR, буфер возвращён.
func TestFetchReadError(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/ioerr.bin"] = patternBytes(1 << 20)
	if err := idx.Put(13, "/ioerr.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = syscall.EIO
	}
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, fetchJob(13, 0, 1<<20))

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusIODeviceError {
		t.Errorf("status = %#x, ожидается IO_DEVICE_ERROR (EIO)", uint32(calls[0].status))
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён: Busy = %d", p.bufs.Busy())
	}
}

// TestFetchEOFShorterBackend — backend короче плейсхолдера (гонка усечения):
// Pread за концом возвращает io.EOF → ответ STATUS_END_OF_FILE, один.
func TestFetchEOFShorterBackend(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/short.bin"] = patternBytes(16) // гораздо меньше запрошенного
	if err := idx.Put(14, "/short.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	handleFetchData(context.Background(), p, fetchJob(14, 0, 4<<20))

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusEndOfFile {
		t.Errorf("status = %#x, ожидается END_OF_FILE", uint32(calls[0].status))
	}
}

// TestFetchNegativeOffsetRejected — границы диапазона проверяются ДО длины:
// отрицательный offset при RequiredLength == 0 отвечает отказом
// INVALID_REQUEST, а не успехом без данных.
func TestFetchNegativeOffsetRejected(t *testing.T) {
	p, backend, store, _, _ := newFetchTestProvider(t)
	job := fetchJob(15, -1, 0)

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusCloudFileInvalidRequest {
		t.Errorf("status = %#x, ожидается CLOUD_FILE_INVALID_REQUEST", uint32(calls[0].status))
	}
	if backend.opens() != 0 {
		t.Errorf("файл открыт при некорректном диапазоне: %d", backend.opens())
	}
}

// TestFetchContextCanceled — остановка движка (ctx serve отменён, mctx с
// ним): ошибка context.Canceled от чтения отвечает отменным статусом,
// а не STATUS_INTERNAL_ERROR.
func TestFetchContextCanceled(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/ctx.bin"] = patternBytes(1 << 20)
	if err := idx.Put(16, "/ctx.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = context.Canceled
	}
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, fetchJob(16, 0, 1<<20))

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Errorf("status = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[0].status))
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён: Busy = %d", p.bufs.Busy())
	}
}

// TestFetchOverflowAnswer — U13: задание, отброшенное при переполнении
// очереди, получает ровно один ответ STATUS_CLOUD_FILE_REQUEST_CANCELED из
// горутины переполнения (не из thunk'а), постановленное задание — обычный
// ответ успеха.
func TestFetchOverflowAnswer(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/a.bin"] = data
	backend.files["/b.bin"] = data
	if err := idx.Put(21, "/a.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if err := idx.Put(22, "/b.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	small := cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 1, FetchDataOverflow: 4})
	p.dispatch = small

	queued := fetchJob(21, 0, int64(len(data)))
	if err := small.OnFetchData(queued); err != nil {
		t.Fatalf("первое задание не встало в очередь: %v", err)
	}
	dropped := fetchJob(22, 0, int64(len(data)))
	if err := small.OnFetchData(dropped); err == nil {
		t.Fatal("переполнение не вернуло ошибку")
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.fetchOverflowDrain(context.Background(), small, stop)
	}()
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	close(stop)
	wg.Wait()

	handleFetchData(context.Background(), p, queued) // постановленное — обычный путь

	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("всего ответов = %d, ожидается 2 (по одному на задание)", len(calls))
	}
	var canceled, success int
	for _, c := range calls {
		switch c.status {
		case cfapi.StatusCloudFileRequestCanceled:
			canceled++
			if c.transferKey != dropped.TransferKey || c.length != int64(len(data)) {
				t.Errorf("ответ отмены: keys=%d/%d length=%d, want RequiredLength=%d", c.transferKey, c.requestKey, c.length, len(data))
			}
		case cfapi.StatusSuccess:
			success++
			if c.transferKey != queued.TransferKey || c.length != int64(len(data)) {
				t.Errorf("ответ успеха: keys=%d/%d length=%d", c.transferKey, c.requestKey, c.length)
			}
		default:
			t.Errorf("неожиданный статус ответа: %#x", uint32(c.status))
		}
	}
	if canceled != 1 || success != 1 {
		t.Errorf("ответов cancel/success = %d/%d, ожидается 1/1", canceled, success)
	}
	if small.ActiveFetch() != 0 {
		t.Errorf("ActiveFetch = %d, ожидается 0 (оба задания сняты с учёта)", small.ActiveFetch())
	}
	if small.Dropped() != 1 {
		t.Errorf("Dropped = %d, ожидается 1", small.Dropped())
	}
}

// TestFetchWorkersConcurrent — пул воркеров разбирает очередь FETCH_DATA
// (интеграция с диспетчером, как runPopulation): все задания получают ровно
// один ответ; остановка (закрытие stop) завершает воркеров без утечек
// горутин (задача 3.3).
func TestFetchWorkersConcurrent(t *testing.T) {
	p, backend, store, idx, d := newFetchTestProvider(t)
	files := []string{"/c.bin", "/d.bin", "/e.bin", "/f.bin"}
	data := patternBytes(256 << 10)
	for i, name := range files {
		backend.files[name] = data
		if err := idx.Put(uint64(30+i), name); err != nil {
			t.Fatalf("index put: %v", err)
		}
	}

	baseline := runtime.NumGoroutine()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	workers := 4
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			p.fetchWorker(context.Background(), d, stop)
		}()
	}
	const jobs = 12
	for i := 0; i < jobs; i++ {
		job := fetchJob(uint64(30+i%len(files)), 0, int64(len(data)))
		job.RequestKey = cfapi.RequestKey(1000 + i) // уникальные пары ключей
		if err := d.OnFetchData(job); err != nil {
			t.Fatalf("OnFetchData(%d): %v", i, err)
		}
	}
	waitFor(t, func() bool { return len(store.transferCalls()) == jobs })

	calls := store.transferCalls()
	for _, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("статус ответа %#x, ожидается SUCCESS", uint32(c.status))
		}
		if !bytes.Equal(c.data, data) {
			t.Error("данные конкурентного ответа не совпали с backend")
		}
	}
	close(stop)
	wg.Wait()
	if p.bufs.Busy() != 0 {
		t.Errorf("буферы не возвращены: Busy = %d", p.bufs.Busy())
	}
	// Воркеры завершились (wg.Wait) — горутины не текут.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline {
		t.Errorf("утечка горутин: было %d, стало %d", baseline, n)
	}
}

// TestFetchPoolViaStartStop — проводка этапа 3: Start запускает пул
// гидратации (воркеры очереди + переполнение), Stop дожидается его через
// wg и закрывает пул буферов; повторный Start работает (пул пересоздан).
func TestFetchPoolViaStartStop(t *testing.T) {
	api := &fakeSyncRootAPI{registered: true}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": nil}}
	store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	dataBackend := &fakeFetchBackend{files: map[string][]byte{"/g.bin": patternBytes(64 << 10)}}
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(40, "/g.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	p := New(t.TempDir(), "pool-vol", api, cfapi.NewDispatcher(cfapi.QueueOptions{FetchData: 4}))
	p.backend = backend
	p.store = store
	p.idx = idx
	p.fbackend = dataBackend
	p.retryDelay = time.Millisecond
	p.fetchWorkers = 2

	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	d := p.dispatch.(*cfapi.Dispatcher)
	if d.QueueCapacity().FetchData != 4 {
		t.Errorf("ёмкость очереди = %d, ожидается 4", d.QueueCapacity().FetchData)
	}
	job := fetchJob(40, 0, 64<<10)
	if err := d.OnFetchData(job); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	if c := store.transferCalls()[0]; c.status != cfapi.StatusSuccess || c.length != 64<<10 {
		t.Errorf("ответ через пул: status=%#x length=%d", uint32(c.status), c.length)
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if p.bufs.Busy() != 0 || p.bufs.Idle() != 0 {
		t.Errorf("пул буферов после Stop: Busy=%d Idle=%d, ожидается 0/0 (закрыт)", p.bufs.Busy(), p.bufs.Idle())
	}
	// Повторный Start: пул пересоздан, очередь обслуживается снова.
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("повторный Start: %v", err)
	}
	job2 := fetchJob(40, 0, 64<<10)
	job2.RequestKey = 999
	if err := d.OnFetchData(job2); err != nil {
		t.Fatalf("OnFetchData после рестарта: %v", err)
	}
	waitFor(t, func() bool { return len(store.transferCalls()) == 2 })
	if err := p.Stop(); err != nil {
		t.Fatalf("повторный Stop: %v", err)
	}
}

// --- FETCH-проба и регистр needsResize (change
// --- cfapi-fetch-hydration-commitment, задачи 3.3).

// newFetchProbeProvider — провайдер FETCH-пробы: istore (fakeIngestStore),
// листер backend (fakeBackend) и fetchBackend с данными файла; PROBE_PATH —
// локальный путь плейсхолдера для job.Path.
func newFetchProbeProvider(t *testing.T, rootEntries []BackendEntry) (*Provider, *fakeFetchBackend, *fakeStore, *fakeIngestStore, *Index) {
	t.Helper()
	p, fbackend, store, idx, _ := newFetchTestProvider(t)
	p.istore = newFakeIngestStore(&opLog{})
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": rootEntries}}
	return p, fbackend, store, p.istore.(*fakeIngestStore), idx
}

// TestFetchProbeEqualSizesNoRegistry — горячий путь (D7): размеры равны —
// регистр пуст, маркеров нет, передача данных как раньше. Проба асинхронна
// (change cfapi-delete-fetch-terminal, задача 2.1) — тест дожидается её
// финального маркера, прежде чем судить об отсутствии записи.
func TestFetchProbeEqualSizesNoRegistry(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: int64(len(data)), InSync: true})

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача нарушена пробой: %+v", calls)
	}
	// Проба асинхронна — дожидаемся её листинга backend (после него вердикт
	// «равные размеры» вынесен, состояние регистра финально); Debug-маркеры
	// фаз на уровне Info-логгера не выдаются.
	lister := p.backend.(*fakeBackend)
	waitFor(t, func() bool { return lister.listCalls() >= 1 })
	if _, ok := p.needsResize.Pending("/file.bin"); ok {
		t.Error("регистр записан при равных размерах")
	}
	if n := hook.count("fetch-mismatch"); n != 0 {
		t.Errorf("маркер fetch-mismatch на горячем пути: %d", n)
	}
	if n := hook.count("fetch-probe-failed"); n != 0 {
		t.Errorf("маркер fetch-probe-failed на горячем пути: %d", n)
	}
}

// TestFetchProbeMismatchInSyncRecords — спека «In-sync плейсхолдер, размеры
// расходятся»: запись (S_p, S_b) в регистре появляется асинхронно после
// передачи данных (change cfapi-delete-fetch-terminal, задача 2.1), маркер
// fetch-mismatch, данные переданы.
func TestFetchProbeMismatchInSyncRecords(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: 4, InSync: true})

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача нарушена пробой: %+v", calls)
	}
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending("/file.bin")
		return ok
	})
	e, _ := p.needsResize.Pending("/file.bin")
	if e.Declared != 4 || e.Backend != int64(len(data)) {
		t.Errorf("запись = (%d, %d), ожидается (4, %d)", e.Declared, e.Backend, len(data))
	}
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 1 })
}

// TestFetchProbeMismatchModifiedNoRecord — спека «Плейсхолдер с правкой
// пользователя»: не in-sync — регистр не изменяется, данные идут как раньше.
func TestFetchProbeMismatchModifiedNoRecord(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: 4, InSync: false})

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	if len(store.transferCalls()) != 1 {
		t.Fatalf("передача не состоялась: %d ответов", len(store.transferCalls()))
	}
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 1 }) // проба добежала
	if _, ok := p.needsResize.Pending("/file.bin"); ok {
		t.Error("регистр записан на не in-sync плейсхолдере (D2)")
	}
}

// TestFetchProbeErrorStillTransfers — спека «Ошибка чтения состояния на
// FETCH» и F2 (задача 3.3): асинхронная проба при ошибке не кладёт запись
// в регистр; fetch-probe-failed, передача идёт.
func TestFetchProbeErrorStillTransfers(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.mu.Lock()
	facts.factsErr = errFake("fake: state query failed")
	facts.mu.Unlock()

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача нарушена отказом пробы: %+v", calls)
	}
	waitFor(t, func() bool { return hook.count("fetch-probe-failed") == 1 }) // проба добежала до отказа
	if _, ok := p.needsResize.Pending("/file.bin"); ok {
		t.Error("регистр записан при отказавшей пробе (F2)")
	}
}

// TestFetchProbeKeyMatchesIngestTask — R8: ключ записи регистра совпадает
// с ключом задачи ingest (та же нормализация lower fsPath) — иначе регистр
// пуст для гвара/коммита. Запись появляется асинхронно — тест дожидается.
func TestFetchProbeKeyMatchesIngestTask(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, _, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: 4, InSync: true})

	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	// Задача ingest строится от fsPath (стиль индекса) с key = lower fsPath —
	// ровно то, чем проба адресует регистр.
	fsPath := p.fsPathOf(job.Path)
	task := ingestTask{fsPath: fsPath, key: strings.ToLower(fsPath)}
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending(task.key)
		return ok
	})
}

// --- T-серия (change cfapi-delete-fetch-terminal, задачи 3.1–3.2): ---
// --- инвариант порядка «TransferData раньше пробы».                ---

// callOrder — упорядоченный журнал вызовов store/istore/lister для
// инварианта порядка T-серии: ответ фильтру (TransferData) обязан
// состояться раньше первого обращения пробы к фактам плейсхолдера
// (PlaceholderFacts/StandardInfo) и к листеру backend (спека «Проба на
// гидрируемом пути»: запрос состояния не выполняется синхронно в
// callback-горутине до передачи ответа фильтру).
type callOrder struct {
	mu    sync.Mutex
	items []string
}

func (o *callOrder) add(item string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.items = append(o.items, item)
}

// firstIndex — индекс первого вызова метки (-1 — не было).
func (o *callOrder) firstIndex(item string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, v := range o.items {
		if v == item {
			return i
		}
	}
	return -1
}

// count — число вызовов метки.
func (o *callOrder) count(item string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, v := range o.items {
		if v == item {
			n++
		}
	}
	return n
}

// snapshot — копия журнала (диагностика отказов).
func (o *callOrder) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.items...)
}

// orderStore — обёртка fakeStore: TransferData журналируется в callOrder
// (точка отсчёта инварианта — терминальный ответ фильтру).
type orderStore struct {
	*fakeStore
	order *callOrder
}

func (s *orderStore) TransferData(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, status cfapi.NTStatus, offset, length int64, buf []byte) error {
	s.order.add("transfer")
	return s.fakeStore.TransferData(conn, transferKey, requestKey, status, offset, length, buf)
}

// orderIngestStore — обёртка fakeIngestStore: запросы фактов/STANDARD
// журналируются в callOrder; gate (если задан) блокирует PlaceholderFacts —
// симуляция блокирующего I/O по гидрируемому пути (F1: ответ фильтру
// не ждёт пробу).
type orderIngestStore struct {
	*fakeIngestStore
	order *callOrder
	gate  chan struct{}
}

func (s *orderIngestStore) PlaceholderFacts(path string) (placeholderFacts, error) {
	s.order.add("facts")
	if s.gate != nil {
		<-s.gate // проба «зависла» на I/O гидрируемого пути
	}
	return s.fakeIngestStore.PlaceholderFacts(path)
}

func (s *orderIngestStore) StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, error) {
	s.order.add("standard-info")
	return s.fakeIngestStore.StandardInfo(path)
}

// orderBackend — обёртка fakeBackend: List журналируется (вторая половина
// пробы — свежий листинг каталога backend).
type orderBackend struct {
	*fakeBackend
	order *callOrder
}

func (b *orderBackend) List(ctx context.Context, dir string) ([]BackendEntry, error) {
	b.order.add("backend-list")
	return b.fakeBackend.List(ctx, dir)
}

// newFetchOrderProvider — провайдер T-серии: как newFetchProbeProvider, но
// store/istore/lister обёрнуты журналом порядка callOrder (обёртки
// прозрачны — setFacts/transferCalls работают как у оригиналов).
func newFetchOrderProvider(t *testing.T, rootEntries []BackendEntry) (*Provider, *fakeFetchBackend, *orderStore, *orderIngestStore, *callOrder, *Index) {
	t.Helper()
	p, fbackend, store, idx, _ := newFetchTestProvider(t)
	order := &callOrder{}
	fstore := newFakeIngestStore(&opLog{})
	ostore := &orderStore{fakeStore: store, order: order}
	istore := &orderIngestStore{fakeIngestStore: fstore, order: order}
	lister := &orderBackend{fakeBackend: &fakeBackend{dirs: map[string][]BackendEntry{"/": rootEntries}}, order: order}
	p.store = ostore
	p.istore = istore
	p.backend = lister
	return p, fbackend, ostore, istore, order, idx
}

// fetchOrderMismatchScenario — общий сценарий T-серии: in-sync плейсхолдер
// с объявленным размером 4 против backend-записи 18 байт, данные в
// fetchBackend, путь в индексе.
func fetchOrderMismatchScenario(t *testing.T) (*Provider, *fakeFetchBackend, *orderStore, *orderIngestStore, *callOrder, string) {
	t.Helper()
	data := patternBytes(18)
	p, fbackend, store, facts, order, idx := newFetchOrderProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: 4, InSync: true})
	return p, fbackend, store, facts, order, filepath.Join(p.root, "file.bin")
}

// assertTransferBeforeProbe — инвариант порядка: в журнале TransferData
// стоит раньше первого обращения пробы к фактам и к листеру backend.
// Дожидается, пока проба добежит до фактов и листинга (иначе сравнение
// позиций бессмысленно).
func assertTransferBeforeProbe(t *testing.T, order *callOrder) {
	t.Helper()
	waitFor(t, func() bool { return order.firstIndex("facts") >= 0 })
	waitFor(t, func() bool { return order.firstIndex("backend-list") >= 0 })
	if ti, fi := order.firstIndex("transfer"), order.firstIndex("facts"); ti >= fi {
		t.Errorf("проба в пути ответа: facts@%d не позже transfer@%d (журнал: %v)", fi, ti, order.snapshot())
	}
	if ti, bi := order.firstIndex("transfer"), order.firstIndex("backend-list"); ti >= bi {
		t.Errorf("листинг в пути ответа: backend-list@%d не позже transfer@%d", bi, ti)
	}
}

// TestFetchOrderTransferBeforeProbeMismatch — T-A (инвариант порядка,
// задача 3.2; in-sync с расхождением): ответ фильтру (TransferData)
// фиксируется раньше первого обращения пробы к фактам плейсхолдера и
// листеру backend; Complete снял задание с учёта к моменту возврата
// обработчика (не ждёт пробу); запись регистра (4, 18) появляется
// асинхронно, маркер fetch-mismatch — один.
func TestFetchOrderTransferBeforeProbeMismatch(t *testing.T) {
	data := patternBytes(18)
	p, _, store, _, order, local := fetchOrderMismatchScenario(t)

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = local
	handleFetchData(context.Background(), p, job)

	// Ответ фильтру терминален: ровно один TransferData с данными байт-в-байт,
	// задание снято с учёта (Complete до пробы).
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача нарушена пробой: %+v", calls)
	}
	if d := p.dispatch.(*cfapi.Dispatcher); d.ActiveFetch() != 0 {
		t.Errorf("задание не снято с учёта к моменту возврата обработчика: ActiveFetch = %d", d.ActiveFetch())
	}
	if order.firstIndex("transfer") != 0 {
		t.Fatalf("первым вызовом обязан быть TransferData, журнал: %v", order.snapshot())
	}
	assertTransferBeforeProbe(t, order)

	// Регистр: запись появляется асинхронно после передачи (спека
	// «In-sync плейсхолдер, размеры расходятся», поверх ремонта 2.1).
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending("/file.bin")
		return ok
	})
	if e, _ := p.needsResize.Pending("/file.bin"); e.Declared != 4 || e.Backend != int64(len(data)) {
		t.Errorf("запись = (%d, %d), ожидается (4, %d)", e.Declared, e.Backend, len(data))
	}
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 1 })
}

// TestFetchOrderEqualSizesNoRegistry — T-B (спека «Размеры совпадают —
// горячий путь без изменений»): ответ как раньше; проба добегает и не
// трогает регистр.
func TestFetchOrderEqualSizesNoRegistry(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, order, idx := newFetchOrderProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: int64(len(data)), InSync: true})

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача нарушена пробой: %+v", calls)
	}
	assertTransferBeforeProbe(t, order) // дожидается и листинга пробы
	if _, ok := p.needsResize.Pending("/file.bin"); ok {
		t.Error("регистр записан при равных размерах")
	}
	if n := hook.count("fetch-mismatch"); n != 0 {
		t.Errorf("маркер fetch-mismatch на горячем пути: %d", n)
	}
}

// TestFetchOrderNotInSyncNoRegistry — T-C (спека «Плейсхолдер с правкой
// пользователя»): не in-sync — ответ как раньше, регистр не изменяется.
func TestFetchOrderNotInSyncNoRegistry(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, order, idx := newFetchOrderProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "file.bin"), placeholderFacts{Declared: 4, InSync: false})

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = filepath.Join(p.root, "file.bin")
	handleFetchData(context.Background(), p, job)

	if len(store.transferCalls()) != 1 {
		t.Fatalf("передача не состоялась: %d ответов", len(store.transferCalls()))
	}
	assertTransferBeforeProbe(t, order)
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 1 }) // проба добежала до вердикта
	if _, ok := p.needsResize.Pending("/file.bin"); ok {
		t.Error("регистр записан на не in-sync плейсхолдере (D2)")
	}
}

// TestFetchProbeAsyncTerminalWithoutClose — F1 (задача 3.3; delete-переход
// без close): проба блокирована на I/O гидрируемого пути (gate в фактах),
// но обработчик терминален без неё — ответ фильтру передан, задание снято
// с учёта; после выпуска gate проба добегает и пишет регистр.
func TestFetchProbeAsyncTerminalWithoutClose(t *testing.T) {
	data := patternBytes(18)
	p, _, store, facts, order, local := fetchOrderMismatchScenario(t)
	gate := make(chan struct{})
	facts.gate = gate

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = local
	handleFetchData(context.Background(), p, job)

	// Терминал при заблокированной пробе: ответ передан, Complete снял.
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача не состоялась при блокированной пробе: %+v", calls)
	}
	if d := p.dispatch.(*cfapi.Dispatcher); d.ActiveFetch() != 0 {
		t.Errorf("Complete ждёт пробу: ActiveFetch = %d при блокированном facts", d.ActiveFetch())
	}
	// Проба вошла в блокирующий I/O — записи в регистре ещё нет и быть
	// не может (gate держит её до выпуска).
	waitFor(t, func() bool { return order.firstIndex("facts") >= 0 })
	if _, ok := p.needsResize.Pending("/file.bin"); ok {
		t.Fatal("регистр записан до завершения блокированной пробы (ответ ждал пробу)")
	}
	// Выпуск gate: проба добегает — регистр и маркер появляются.
	close(gate)
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending("/file.bin")
		return ok
	})
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 1 })
}

// TestFetchPoolTearDownNoActiveSessions — F3 (инвариант TearDown, задача
// 3.3): очередь FETCH, разобранная пулом при включённой асинхронной пробе,
// после остановки не оставляет открытых FETCH-сессий (ActiveFetch == 0) и
// утечек горутин (тест дожидается завершения пробных горутин по числу
// обращений к фактам).
func TestFetchPoolTearDownNoActiveSessions(t *testing.T) {
	p, fbackend, store, facts, order, idx := newFetchOrderProvider(t, []BackendEntry{{Name: "t.bin", Inode: 7, Size: 18}})
	data := patternBytes(18)
	fbackend.files["/t.bin"] = data
	if err := idx.Put(7, "/t.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	facts.setFacts(filepath.Join(p.root, "t.bin"), placeholderFacts{Declared: 4, InSync: true})
	d := p.dispatch.(*cfapi.Dispatcher)

	baseline := runtime.NumGoroutine()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	const workers = 2
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			p.fetchWorker(context.Background(), d, stop)
		}()
	}
	const jobs = 4
	for i := 0; i < jobs; i++ {
		job := fetchJob(7, 0, int64(len(data)))
		job.Path = filepath.Join(p.root, "t.bin")
		job.RequestKey = cfapi.RequestKey(2000 + i) // уникальные пары ключей
		if err := d.OnFetchData(job); err != nil {
			t.Fatalf("OnFetchData(%d): %v", i, err)
		}
	}
	waitFor(t, func() bool { return len(store.transferCalls()) == jobs })
	close(stop)
	wg.Wait()

	// Инвариант TearDown: нет открытых FETCH-сессий.
	if d.ActiveFetch() != 0 {
		t.Errorf("ActiveFetch = %d, ожидается 0 (нет открытых сессий)", d.ActiveFetch())
	}
	// Пробные горутины добегают (по одной на задание) — утечки нет.
	waitFor(t, func() bool { return order.count("facts") == jobs })
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline {
		t.Errorf("утечка горутин: было %d, стало %d", baseline, n)
	}
}

// --- Fetch-watchdog (change add-fetch-watchdog-timeout, задачи 2.1–2.4): ---
// --- дефолт, нормализация сеттера, срабатывание на настроенном значении. ---

// stalledFetchFile — обёртка fetchFile: Pread блокируется до закрытия
// release (или отмены ctx) — симуляция «backend не отдаёт данные» (fake
// fetch_test.go этого не умеет: reader оборачивается, design.md Testing).
type stalledFetchFile struct {
	fetchFile
	release chan struct{}
}

func (f *stalledFetchFile) Pread(ctx meta.Context, b []byte, off int64) (int, error) {
	select {
	case <-f.release:
		return f.fetchFile.Pread(ctx, b, off)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// stalledFetchBackend — обёртка fetchBackend: каждый открытый файл
// заворачивается в stalledFetchFile с общим каналом релиза.
type stalledFetchBackend struct {
	inner   fetchBackend
	release chan struct{}
}

func (b *stalledFetchBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	f, errno := b.inner.Open(ctx, path)
	if errno != 0 {
		return nil, errno
	}
	return &stalledFetchFile{fetchFile: f, release: b.release}, 0
}

// TestNewUsesDefaultFetchWatchdogTimeout — провайдер из New без опции несёт
// дефолт (спека «Дефолт без использования опции», инвариант I1): поле
// читается напрямую (тесты in-package).
func TestNewUsesDefaultFetchWatchdogTimeout(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	if p.fetchWatchdogTimeout != DefaultFetchWatchdogTimeout {
		t.Errorf("fetchWatchdogTimeout = %s, ожидается дефолт %s", p.fetchWatchdogTimeout, DefaultFetchWatchdogTimeout)
	}
}

// TestWithFetchWatchdogTimeout — таблица сеттера (спека «Неположительные
// значения выбирают дефолт», design.md D1): 0 и отрицательные — дефолт
// (режима «выключено» нет, ошибки нет), положительные принимаются как есть.
func TestWithFetchWatchdogTimeout(t *testing.T) {
	cases := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{"zero falls back to default", 0, DefaultFetchWatchdogTimeout},
		{"negative falls back to default", -time.Second, DefaultFetchWatchdogTimeout},
		{"90s accepted", 90 * time.Second, 90 * time.Second},
		{"15m accepted", 15 * time.Minute, 15 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _, _, _ := newFetchTestProvider(t)
			p.WithFetchWatchdogTimeout(tc.in)
			if p.fetchWatchdogTimeout != tc.want {
				t.Errorf("WithFetchWatchdogTimeout(%s): fetchWatchdogTimeout = %s, ожидается %s", tc.in, p.fetchWatchdogTimeout, tc.want)
			}
		})
	}
}

// TestFetchWatchdogTimeoutValueReachesProvider — настроенное значение доходит
// до поля провайдера (доступ in-package; исполнение настроенного значения на
// живом fetch — TestFetchWatchdogKillsStalledFetch).
func TestFetchWatchdogTimeoutValueReachesProvider(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	p.WithFetchWatchdogTimeout(90 * time.Millisecond)
	if p.fetchWatchdogTimeout != 90*time.Millisecond {
		t.Errorf("fetchWatchdogTimeout = %s, ожидается 90ms (значение опции не дошло до провайдера)", p.fetchWatchdogTimeout)
	}
}

// TestFetchWatchdogKillsStalledFetch — спека «Настроенное значение
// исполняется» (переписан change'ом add-fetch-worker-release-antihang,
// задача 1.5: warn-only → abandon): дедлайн первого байта 50 мс на стоящем
// fetch (блокирующий reader) — слот воркера свободен не позднее предела
// + 1 с (совместимый вход возвращает errFetchAbandoned), фильтру передан
// РОВНО один ответ со статусом отмены на недоставленный остаток, РОВНО одно
// предупреждение с токеном fetch-first-byte (предел короче сторожевого —
// причина first-byte) и подстрокой worker released. Отпускание фейка
// второго ответа не даёт, буфер возвращён в пул. Релиз — в теле теста,
// страховка — в cleanup (канал не закрывается дважды).
func TestFetchWatchdogKillsStalledFetch(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/stalled.bin"] = data
	if err := idx.Put(23, "/stalled.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	release := make(chan struct{})
	p.fbackend = &stalledFetchBackend{inner: backend, release: release}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	p.WithFetchFirstByteTimeout(50 * time.Millisecond)

	hook := &logCapture{}
	logger.AddHook(hook)

	done := make(chan error, 1)
	go func() {
		done <- handleFetchData(context.Background(), p, fetchJob(23, 0, int64(len(data))))
	}()

	// Слот свободен не позднее предела + 1 с: часы истекли, обработчик
	// ответил отменой и совместимый вход вернулся, пока reader стоит.
	var err error
	select {
	case err = <-done:
	case <-time.After(1150 * time.Millisecond):
		t.Fatal("выполнение не освободилось за предел + 1 c")
	}
	if err != errFetchAbandoned {
		t.Fatalf("handleFetchData err = %v, ожидается errFetchAbandoned", err)
	}

	// Ровно один ответ со статусом отмены на недоставленный остаток.
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответов = %d (%+v), ожидается один CANCEL", len(calls), calls)
	}
	if calls[0].length != int64(len(data)) || len(calls[0].data) != 0 {
		t.Errorf("ответ отмены: length=%d data=%d, ожидается запрошенный диапазон без данных", calls[0].length, len(calls[0].data))
	}
	// Ровно одно предупреждение: токен fetch-first-byte (предел короче
	// сторожевого) с подстрокой worker released; токен fetch-watchdog не
	// пишется — переданный фильтру байт так и не появился.
	if n := hook.count("fetch-first-byte"); n != 1 {
		t.Errorf("предупреждений fetch-first-byte = %d, ожидается ровно 1", n)
	}
	if n := hook.count("worker released"); n != 1 {
		t.Errorf("подстрока worker released встречается %d раз, ожидается 1", n)
	}
	if n := hook.count("fetch-watchdog"); n != 0 {
		t.Errorf("предупреждений fetch-watchdog = %d, ожидается 0 (причина first-byte)", n)
	}

	// Отпускание фейка второго ответа не даёт.
	close(release)
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if len(store.transferCalls()) != 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if n := len(store.transferCalls()); n != 1 {
		t.Errorf("после отпускания фейка ответов = %d, ожидается по-прежнему 1 (второго ответа нет)", n)
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
}

// --- Гигантские несессионные джобы порциями (итерация 3б, change ---
// --- add-fetch-aggregator: батчи mount-progress pass len=61-78 МиБ)  ---

// TestFetchGiantJobPortioned — спека «Гигантская джоба доставляется
// порциями»: несессионная джоба 20 МиБ (> P) доставляется порциями ≤ P
// немедленным TransferData (финального CfExecute при полном успехе нет),
// склейка порций байт-в-байт равна диапазону джобы; отмена посреди чтения —
// доставленные порции целы, ответ отмены покрывает только остаток.
func TestFetchGiantJobPortioned(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const giant = 20 << 20
	data := patternBytes(giant)
	backend.files["/giant.bin"] = data
	if err := idx.Put(30, "/giant.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	// Полный успех: 3 порции 8+8+4 МиБ.
	handleFetchData(context.Background(), p, fetchJob(30, 0, giant))
	calls := store.transferCalls()
	if len(calls) < 2 {
		t.Fatalf("ответов = %d, ожидается ≥ 2 (порционная доставка гиганта)", len(calls))
	}
	if len(calls) != 3 {
		t.Fatalf("ответов = %d, ожидается 3 (20 МиБ / порция 8 МиБ)", len(calls))
	}
	off := int64(0)
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("порция %d: status = %#x, ожидается SUCCESS", i, uint32(c.status))
		}
		if c.offset != off {
			t.Errorf("порция %d: offset=%d, ожидается %d (непрерывность без пропусков/перекрытий)", i, c.offset, off)
		}
		if c.length > hydrationPortion {
			t.Errorf("порция %d: length=%d > P=%d", i, c.length, hydrationPortion)
		}
		if !bytes.Equal(c.data, data[off:off+c.length]) {
			t.Errorf("порция %d: данные не совпали с backend", i)
		}
		off += c.length
	}
	if off != giant {
		t.Errorf("сумма порций = %d, ожидается %d", off, giant)
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
	if d := p.dispatch.(*cfapi.Dispatcher); d.ActiveFetch() != 0 {
		t.Errorf("задание не снято с учёта: ActiveFetch = %d", d.ActiveFetch())
	}

	// Отмена посреди чтения (во время первой порции): порция 1 доставлена,
	// ответ отмены покрывает только остаток [P, 20 МиБ).
	p2, backend2, store2, idx2, _ := newFetchTestProvider(t)
	backend2.files["/giant2.bin"] = data
	if err := idx2.Put(31, "/giant2.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	job := fetchJob(31, 0, giant)
	backend2.mu.Lock()
	backend2.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				// Отмена во время первой порции: воркер увидит флаг перед
				// второй (проверка между порциями); порция 1 уже доставлена.
				job.Cancel.Store(true)
			}
		}
	}
	backend2.mu.Unlock()

	handleFetchData(context.Background(), p2, job)

	calls = store2.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (порция 1 + ответ отмены на остаток)", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion || !bytes.Equal(calls[0].data, data[:hydrationPortion]) {
		t.Errorf("порция 1: status=%#x offset=%d length=%d", uint32(calls[0].status), calls[0].offset, calls[0].length)
	}
	if calls[1].status != cfapi.StatusCloudFileRequestCanceled {
		t.Errorf("статус ответа = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[1].status))
	}
	if calls[1].offset != hydrationPortion || calls[1].length != giant-hydrationPortion || len(calls[1].data) != 0 {
		t.Errorf("ответ отмены: offset=%d length=%d data=%d, ожидается остаток [P, 20 МиБ) без данных",
			calls[1].offset, calls[1].length, len(calls[1].data))
	}
	if p2.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p2.bufs.Busy())
	}
}

// TestFetchGiantJobSlowBackend — спека «Медленный бэкенд — порции выходят
// до завершения чтения»: чтение второй порции гигантской джобы стоит на
// гейте («медленный бэкенд»), а первая порция УЖЕ доставлена TransferData —
// практический таймаут фильтра сбрасывается каждой порцией (монолит
// read-all-then-answer на просадке клинился с потерей всех байтов).
func TestFetchGiantJobSlowBackend(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const giant = 20 << 20
	data := patternBytes(giant)
	backend.files["/slow.bin"] = data
	if err := idx.Put(32, "/slow.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	gate := make(chan struct{})
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if off >= hydrationPortion {
				<-gate // вторая порция стоит на «медленном бэкенде»
			}
		}
	}
	backend.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handleFetchData(context.Background(), p, fetchJob(32, 0, giant))
	}()

	// Первая порция доставлена, ПОКА вторая ещё читается (гейт держится —
	// полное чтение не завершено).
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	c := store.transferCalls()[0]
	if c.status != cfapi.StatusSuccess || c.offset != 0 || c.length != hydrationPortion {
		t.Fatalf("первая порция: status=%#x offset=%d length=%d, ожидается SUCCESS [0, 8 МиБ)", uint32(c.status), c.offset, c.length)
	}
	if !bytes.Equal(c.data, data[:hydrationPortion]) {
		t.Error("первая порция: данные не совпали с backend")
	}

	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("джоба не завершилась за 5 c после отпускания гейта")
	}
	calls := store.transferCalls()
	if len(calls) != 3 {
		t.Fatalf("ответов = %d, ожидается 3 (8+8+4 МиБ порциями)", len(calls))
	}
	off := int64(0)
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || c.offset != off || !bytes.Equal(c.data, data[off:off+c.length]) {
			t.Errorf("порция %d: status=%#x offset=%d (ожидается %d)", i, uint32(c.status), c.offset, off)
		}
		off += c.length
	}
	if off != giant {
		t.Errorf("сумма порций = %d, ожидается %d", off, giant)
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
}
