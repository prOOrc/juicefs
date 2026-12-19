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

// Тесты часов прогресса и abandon (change add-fetch-worker-release-
// antihang, задачи 1.4, 2.3, 4.3): слот воркера освобождается по истечении
// предела без прогресса (first-byte/stall), ответ оставленной джобы — ровно
// один cancel на недоставленный остаток из обработчика, терминал
// cause=watchdog, прогресс перезаряжает часы, дедупликация снимается после
// abandon, совместимый вход handleFetchData возвращает errFetchAbandoned,
// дефолт и сеттер дедлайна первого байта, значение флага доходит до
// провайдера, FETCH-проба пропускается при живой гидратации файла.
// Фейковый контекст — fetch_test.go (newFetchTestProvider/waitFor/
// stalledFetchBackend/logCapture); тесты последовательные.
package cfprovider

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
)

// offsetStalledFile — обёртка fetchFile: Pread на диапазоне stallOff
// блокируется до закрытия release (или отмены ctx) — симуляция «вторая
// джоба файла стоит в блокирующем чтении backend» (для сцены живой
// гидратации файла: первая джоба отвечает, вторая ещё выполняется).
type offsetStalledFile struct {
	fetchFile
	stallOff int64
	release  chan struct{}
}

func (f *offsetStalledFile) Pread(ctx meta.Context, b []byte, off int64) (int, error) {
	if off == f.stallOff {
		select {
		case <-f.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return f.fetchFile.Pread(ctx, b, off)
}

// offsetStalledBackend — обёртка fetchBackend: каждый открытый файл
// заворачивается в offsetStalledFile (общий канал релиза).
type offsetStalledBackend struct {
	inner    fetchBackend
	stallOff int64
	release  chan struct{}
}

func (b *offsetStalledBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	f, errno := b.inner.Open(ctx, path)
	if errno != 0 {
		return nil, errno
	}
	return &offsetStalledFile{fetchFile: f, stallOff: b.stallOff, release: b.release}, 0
}

// pathStalledBackend — обёртка fetchBackend: чтение ТОЛЬКО пути stall
// замирает до закрытия release (или отмены ctx), остальные файлы читаются
// штатно — симуляция «одна джоба файла стоит в backend, другие отвечают».
type pathStalledBackend struct {
	inner   fetchBackend
	stall   string
	release chan struct{}
}

func (b *pathStalledBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	f, errno := b.inner.Open(ctx, path)
	if errno != 0 {
		return nil, errno
	}
	if path == b.stall {
		return &stalledFetchFile{fetchFile: f, release: b.release}, 0
	}
	return f, 0
}

// ctxIgnoringStalledFile — обёртка fetchFile: Pread НЕ слушает контекст —
// блокируется только на release (design.md Risks: «возврат вызова, не
// слушающего контекст, не гарантируется»). Слот воркера освобождается по
// abandon ДО возврата такого вызова; оставленный обработчик отвечает после.
type ctxIgnoringStalledFile struct {
	fetchFile
	release chan struct{}
}

func (f *ctxIgnoringStalledFile) Pread(ctx meta.Context, b []byte, off int64) (int, error) {
	<-f.release
	return f.fetchFile.Pread(ctx, b, off)
}

// ctxIgnoringStalledBackend — обёртка fetchBackend: чтение ТОЛЬКО пути stall
// замирает без учета контекста.
type ctxIgnoringStalledBackend struct {
	inner   fetchBackend
	stall   string
	release chan struct{}
}

func (b *ctxIgnoringStalledBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	f, errno := b.inner.Open(ctx, path)
	if errno != 0 {
		return nil, errno
	}
	if path == b.stall {
		return &ctxIgnoringStalledFile{fetchFile: f, release: b.release}, 0
	}
	return f, 0
}

// runLanesWorker — воркер полос для тестов: p.wg.Add, как в startFetchPool
// (runFetchJob добавляет обработчик в ту же группу).
func runLanesWorker(p *Provider, lanes *fetchLanes, stop chan struct{}) *sync.WaitGroup {
	var wg sync.WaitGroup
	p.wg.Add(1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer p.wg.Done()
		p.fetchLanesWorker(context.Background(), lanes, stop)
	}()
	return &wg
}

// TestFetchRunAbandonReleasesWorkerSlot — спека «воркер свободен»: единственный
// воркер занят джобой, заблокированной в чтении backend, истёк дедлайн
// первого байта — слот свободен ДО возврата блокирующего вызова (другая
// джоба берётся тем же пулом и отвечает SUCCESS), после отпускания фейка
// оставленная джоба отвечает ровно один cancel-ответ; без паники, буфер в
// пуле, датчик активности снят.
func TestFetchRunAbandonReleasesWorkerSlot(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	stuck := patternBytes(1 << 20)
	fast := patternBytes(64 << 10)
	backend.files["/stuck.bin"] = stuck
	backend.files["/fast.bin"] = fast
	if err := idx.Put(101, "/stuck.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if err := idx.Put(102, "/fast.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	release := make(chan struct{})
	p.fbackend = &ctxIgnoringStalledBackend{inner: backend, stall: "/stuck.bin", release: release}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	p.WithFetchFirstByteTimeout(150 * time.Millisecond)
	p.WithFetchLanes(true, "")
	lanes := p.newFetchLanesIfEnabled()
	if lanes == nil {
		t.Fatal("планировщик полос не создан")
	}

	stop := make(chan struct{})
	wg := runLanesWorker(p, lanes, stop)
	t.Cleanup(func() {
		close(stop)
		lanes.stop()
		wg.Wait()
	})

	// Стальная джоба занимает единственный слот (Pread стоит на release).
	stuckJob := fetchJob(101, 0, int64(len(stuck)))
	lanes.admit(stuckJob, int64(len(stuck)), false, false)
	waitFor(t, func() bool { return lanes.snapshot().active == 1 })

	// Abandon по дедлайну первого байта: слот освобождён немедленно.
	waitFor(t, func() bool { return lanes.snapshot().active == 0 })

	// Другая джоба берётся тем же пулом и отвечает до возврата
	// заблокированного вызова.
	fastJob := fetchJob(102, 0, int64(len(fast)))
	lanes.admit(fastJob, int64(len(fast)), false, false)
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	c := store.transferCalls()[0]
	if c.transferKey != fastJob.TransferKey || c.status != cfapi.StatusSuccess || !bytes.Equal(c.data, fast) {
		t.Fatalf("вырученная джоба: status=%#x, ожидается SUCCESS с данными backend", uint32(c.status))
	}

	// Отпускание фейка: оставленный обработчик отвечает ровно один
	// cancel-ответ на недоставленный остаток [0, len).
	close(release)
	waitFor(t, func() bool { return len(store.transferCalls()) == 2 })
	last := store.transferCalls()[1]
	if last.transferKey != stuckJob.TransferKey || last.status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответ оставленной джобы: status=%#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(last.status))
	}
	if last.offset != 0 || last.length != int64(len(stuck)) || len(last.data) != 0 {
		t.Errorf("ответ отмены: offset=%d length=%d data=%d, ожидается запрошенный диапазон без данных", last.offset, last.length, len(last.data))
	}
	waitFor(t, func() bool { return lanes.snapshot().active == 0 })
	if n := len(store.transferCalls()); n != 2 {
		t.Errorf("ответов = %d, ожидается ровно 2 (по одному на джобу)", n)
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", busy)
	}
	if active := p.progress.hydrateActive.Load(); active != 0 {
		t.Errorf("датчик активности не снят: %d", active)
	}
}

// TestFetchRunAbandonSingleAnswerAndTerminal — спека «ответ ровно один»:
// терминал phase=canceled cause=watchdog, ровно одно предупреждение
// worker released, Complete снял джобу с учёта диспетчера, счётчик active
// снапшота полос упал на 1 и не меняется после позднего возврата.
func TestFetchRunAbandonSingleAnswerAndTerminal(t *testing.T) {
	p, backend, store, idx, d := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/single.bin"] = data
	if err := idx.Put(103, "/single.bin"); err != nil {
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
	p.WithFetchFirstByteTimeout(100 * time.Millisecond)
	p.WithFetchLanes(true, "")
	lanes := p.newFetchLanesIfEnabled()

	hook := &logCapture{}
	logger.AddHook(hook)

	job := fetchJob(103, 0, int64(len(data)))
	if err := d.OnFetchData(job); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	if base := d.ActiveFetch(); base != 1 {
		t.Fatalf("ActiveFetch до abandon = %d, ожидается 1", base)
	}

	stop := make(chan struct{})
	wg := runLanesWorker(p, lanes, stop)
	t.Cleanup(func() {
		close(stop)
		lanes.stop()
		wg.Wait()
	})
	lanes.admit(job, int64(len(data)), false, false)
	waitFor(t, func() bool { return lanes.snapshot().active == 1 })

	// Abandon: слот освобождён (active упал на 1), одно предупреждение.
	waitFor(t, func() bool { return lanes.snapshot().active == 0 })
	waitFor(t, func() bool { return hook.count("worker released") == 1 })

	// Поздний возврат обработчика: ровно один cancel-ответ, терминальная
	// запись phase=canceled cause=watchdog, Complete снял с учёта,
	// счётчик active полос не меняется.
	close(release)
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	if calls := store.transferCalls(); calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("статус ответа = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[0].status))
	}
	waitFor(t, func() bool {
		return hook.count("phase=canceled") >= 1 && hook.count("cause=watchdog") >= 1
	})
	if n := hook.count("worker released"); n != 1 {
		t.Errorf("предупреждений worker released = %d, ожидается ровно 1 (поздний возврат не даёт второго)", n)
	}
	if got := d.ActiveFetch(); got != 0 {
		t.Errorf("ActiveFetch = %d, ожидается 0 (Complete ровно один раз)", got)
	}
	if s := lanes.snapshot(); s.active != 0 {
		t.Errorf("active снапшота полос после позднего возврата = %d, ожидается 0", s.active)
	}
}

// TestFetchFirstByteAbandonsStalledRead — спека «первый байт не пришёл»:
// дедлайн 50 мс на стоящем fetch — слот свободен (следующая джоба очереди
// отвечает), ровно один cancel-ответ оставленной, предупреждение с токеном
// fetch-first-byte и подстрокой worker released.
func TestFetchFirstByteAbandonsStalledRead(t *testing.T) {
	p, backend, store, idx, d := newFetchTestProvider(t)
	stuck := patternBytes(1 << 20)
	fast := patternBytes(64 << 10)
	backend.files["/stuck.bin"] = stuck
	backend.files["/fast.bin"] = fast
	if err := idx.Put(104, "/stuck.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if err := idx.Put(105, "/fast.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	release := make(chan struct{})
	// Чтение стальной джобы не слушает контекст — слот освобождается по
	// abandon ДО возврата блокирующего вызова, следующая джоба очереди
	// отвечает раньше cancel-ответа оставленной.
	p.fbackend = &ctxIgnoringStalledBackend{inner: backend, stall: "/stuck.bin", release: release}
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

	stop := make(chan struct{})
	var wg sync.WaitGroup
	p.wg.Add(1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer p.wg.Done()
		p.fetchWorker(context.Background(), d, stop)
	}()
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})

	stuckJob := fetchJob(104, 0, int64(len(stuck)))
	fastJob := fetchJob(105, 0, int64(len(fast)))
	fastJob.RequestKey = cfapi.RequestKey(5001)
	if err := d.OnFetchData(stuckJob); err != nil {
		t.Fatalf("OnFetchData stuck: %v", err)
	}
	if err := d.OnFetchData(fastJob); err != nil {
		t.Fatalf("OnFetchData fast: %v", err)
	}

	// Слот свободен: следующая джоба очереди отвечает SUCCESS, пока
	// заблокированный вызов стальной джобы ещё стоит.
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	if c := store.transferCalls()[0]; c.transferKey != fastJob.TransferKey || c.status != cfapi.StatusSuccess {
		t.Fatalf("ответ очереди = %#x, ожидается SUCCESS для fast-джобы", uint32(c.status))
	}

	// Отпускание фейка: ровно один cancel-ответ оставленной джобы.
	close(release)
	waitFor(t, func() bool { return len(store.transferCalls()) == 2 })
	if c := store.transferCalls()[1]; c.transferKey != stuckJob.TransferKey || c.status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответ оставленной = %#x, ожидается CANCEL", uint32(c.status))
	}
	if n := hook.count("fetch-first-byte"); n != 1 {
		t.Errorf("предупреждений fetch-first-byte = %d, ожидается 1", n)
	}
	if n := hook.count("worker released"); n != 1 {
		t.Errorf("подстрока worker released встречается %d раз, ожидается 1", n)
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", busy)
	}
}

// TestFetchFirstByteProgressRearms — спека «прогресс чтения перезаряжает
// дедлайн»: каждый Pread возвращает данные быстрее предела (100 мс), но вся
// джоба читается дольше — джоба не оставляется и отвечает успешно.
func TestFetchFirstByteProgressRearms(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20) // порционная джоба: 2 Pread по порции
	backend.files["/rearm.bin"] = data
	if err := idx.Put(106, "/rearm.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.WithFetchFirstByteTimeout(100 * time.Millisecond)
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			time.Sleep(60 * time.Millisecond) // Pread быстрее предела
		}
	}
	backend.mu.Unlock()

	hook := &logCapture{}
	logger.AddHook(hook)

	if err := handleFetchData(context.Background(), p, fetchJob(106, 0, int64(len(data)))); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (порции)", len(calls))
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("порция %d: status=%#x, ожидается SUCCESS", i, uint32(c.status))
		}
	}
	if n := hook.count("fetch-first-byte") + hook.count("fetch-watchdog"); n != 0 {
		t.Errorf("предупреждений abandon на прогрессирующей джобе: %d, ожидается 0", n)
	}
}

// TestFetchStallProgressRearms — спека «Прогресс исключает оставление»:
// порции доставляются чаще предела простоя (100 мс), вся джоба дольше
// предела — не оставлена, предупреждений fetch-watchdog нет.
func TestFetchStallProgressRearms(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20)
	backend.files["/stallrearm.bin"] = data
	if err := idx.Put(107, "/stallrearm.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.WithFetchWatchdogTimeout(100 * time.Millisecond)
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			time.Sleep(60 * time.Millisecond)
		}
	}
	backend.mu.Unlock()

	hook := &logCapture{}
	logger.AddHook(hook)

	if err := handleFetchData(context.Background(), p, fetchJob(107, 0, int64(len(data)))); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (порции 8+2 МиБ)", len(calls))
	}
	if n := hook.count("fetch-watchdog"); n != 0 {
		t.Errorf("предупреждений fetch-watchdog = %d, ожидается 0", n)
	}
}

// TestFetchStallWatchdogAbandonsAfterFirstPortion — спека «Настроенное
// значение исполняется»: порционный гигант 20 МиБ, первая порция доставлена,
// второй Pread замирает — abandon по пределу простоя; cancel-ответ на
// остаток [8 МиБ, 20 МиБ), одно предупреждение fetch-watchdog.
func TestFetchStallWatchdogAbandonsAfterFirstPortion(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const giant = 20 << 20
	data := patternBytes(giant)
	backend.files["/giantstall.bin"] = data
	if err := idx.Put(108, "/giantstall.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.WithFetchWatchdogTimeout(80 * time.Millisecond)
	// Второй Pread (offset второй порции) замирает до отмены ctx или гейта.
	gate := make(chan struct{})
	p.fbackend = &gatedFetchBackend{inner: backend, gate: gate, gateOff: hydrationPortion}
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})

	job := fetchJob(108, 0, giant)
	done := make(chan error, 1)
	go func() {
		done <- handleFetchData(context.Background(), p, job)
	}()

	// Первая порция доставлена, пока второй Pread стоит.
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	if c := store.transferCalls()[0]; c.status != cfapi.StatusSuccess || c.offset != 0 || c.length != hydrationPortion {
		t.Fatalf("первая порция: status=%#x offset=%d length=%d", uint32(c.status), c.offset, c.length)
	}

	// Abandon по пределу простоя: cancel-ответ на остаток, возврат
	// errFetchAbandoned совместимому входу.
	waitFor(t, func() bool { return len(store.transferCalls()) == 2 })
	last := store.transferCalls()[1]
	if last.status != cfapi.StatusCloudFileRequestCanceled || last.offset != hydrationPortion || last.length != giant-hydrationPortion || len(last.data) != 0 {
		t.Fatalf("ответ отмены: status=%#x offset=%d length=%d data=%d, ожидается остаток [8 МиБ, 20 МиБ) без данных",
			uint32(last.status), last.offset, last.length, len(last.data))
	}
	select {
	case err := <-done:
		if err != errFetchAbandoned {
			t.Fatalf("handleFetchData err = %v, ожидается errFetchAbandoned", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("выполнение не завершилось после abandon")
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", busy)
	}
}

// TestFetchAbandonCompatHandleFetchData — совместимый вход: прямые вызовы
// handleFetchData (как существующие тесты) под abandon дают ровно один
// cancel-ответ и возврат errFetchAbandoned.
func TestFetchAbandonCompatHandleFetchData(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/compat.bin"] = data
	if err := idx.Put(109, "/compat.bin"); err != nil {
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
	p.WithFetchFirstByteTimeout(80 * time.Millisecond)

	err := handleFetchData(context.Background(), p, fetchJob(109, 0, int64(len(data))))
	if err != errFetchAbandoned {
		t.Fatalf("handleFetchData err = %v, ожидается errFetchAbandoned", err)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответов = %d (%+v), ожидается ровно один CANCEL", len(calls), calls)
	}
	if calls[0].length != int64(len(data)) || len(calls[0].data) != 0 {
		t.Errorf("ответ отмены: length=%d data=%d, ожидается запрошенный диапазон без данных", calls[0].length, len(calls[0].data))
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", busy)
	}
}

// TestFetchFirstByteDefaultAndSetter — спека «дефолт и неположительные
// значения»: New без опции несёт DefaultFetchFirstByteTimeout; 0 и
// отрицательные значения выбирают дефолт; положительные принимаются.
func TestFetchFirstByteDefaultAndSetter(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	if p.fetchFirstByteTimeout != DefaultFetchFirstByteTimeout {
		t.Errorf("fetchFirstByteTimeout = %s, ожидается дефолт %s", p.fetchFirstByteTimeout, DefaultFetchFirstByteTimeout)
	}
	cases := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{"zero falls back to default", 0, DefaultFetchFirstByteTimeout},
		{"negative falls back to default", -time.Second, DefaultFetchFirstByteTimeout},
		{"45s accepted", 45 * time.Second, 45 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p2, _, _, _, _ := newFetchTestProvider(t)
			p2.WithFetchFirstByteTimeout(tc.in)
			if p2.fetchFirstByteTimeout != tc.want {
				t.Errorf("WithFetchFirstByteTimeout(%s): fetchFirstByteTimeout = %s, ожидается %s", tc.in, p2.fetchFirstByteTimeout, tc.want)
			}
		})
	}
}

// TestFetchFirstByteTimeoutValueReachesProvider — настроенное значение
// доходит до поля провайдера (доступ in-package; флаг serve читается тем же
// сеттером — задача 2.3).
func TestFetchFirstByteTimeoutValueReachesProvider(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	p.WithFetchFirstByteTimeout(45 * time.Second)
	if p.fetchFirstByteTimeout != 45*time.Second {
		t.Errorf("fetchFirstByteTimeout = %s, ожидается 45s (значение опции не дошло до провайдера)", p.fetchFirstByteTimeout)
	}
}

// TestFetchProbeSkippedWhileFileHydrating — спека «проба пропускается при
// живой гидратации»: у FileID жива вторая джоба (застрявший Pread) — проба
// ответившей джобы не открывает файл (вызовов PlaceholderFacts нет) и
// fetch-probe-failed не пишется; последняя джоба серии пробует.
func TestFetchProbeSkippedWhileFileHydrating(t *testing.T) {
	data := patternBytes(2 << 20)
	p, fbackend, _, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "file.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	local := filepath.Join(p.root, "file.bin")
	facts.setFacts(local, placeholderFacts{Declared: int64(len(data)), InSync: true})
	// Вторая джоба файла (off=0) замирает в Pread; первая отвечает с off=1MiB.
	release := make(chan struct{})
	p.fbackend = &offsetStalledBackend{inner: fbackend, stallOff: 0, release: release}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	// Маркер probe-skip — Debug: на время теста уровень логгера поднят
	// (logCapture ловит только уровни, пропускаемые логгером).
	utils.SetLogLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		utils.SetLogLevel(logrus.InfoLevel)
	})

	hook := &logCapture{}
	logger.AddHook(hook)

	// Вторая джоба файла — живая (выполнение началось, finish ещё не был).
	liveJob := fetchJob(7, 0, 1<<20)
	liveJob.Path = local // путь для пробы последней джобы серии
	liveDone := make(chan error, 1)
	go func() {
		liveDone <- handleFetchData(context.Background(), p, liveJob)
	}()
	waitFor(t, func() bool { return fbackend.opens() >= 1 }) // выполнение началось

	// Первая джоба отвечает; её проба пропускается (другая джоба файла
	// между стартом выполнения и finish()).
	doneJob := fetchJob(7, 1<<20, 1<<20)
	doneJob.Path = local
	doneJob.RequestKey = cfapi.RequestKey(6001)
	if err := handleFetchData(context.Background(), p, doneJob); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	waitFor(t, func() bool { return hook.count("fetch-phase=probe-skip") == 1 })
	if n := facts.factsCalls; n != 0 {
		t.Errorf("вызовов PlaceholderFacts при живой гидратации = %d, ожидается 0 (проба не открывает файл)", n)
	}
	if n := hook.count("fetch-probe-failed"); n != 0 {
		t.Errorf("fetch-probe-failed при скипе пробы: %d, ожидается 0", n)
	}

	// Последняя джоба серии пробует: после отпускания застрявшей джобы её
	// проба выполняется (вызов PlaceholderFacts состоялся).
	close(release)
	waitFor(t, func() bool { return facts.factsCalls >= 1 })
	select {
	case <-liveDone:
	case <-time.After(5 * time.Second):
		t.Fatal("живая джоба не завершилась после отпускания")
	}
}

// gatedStalledFile — обёртка fetchFile: Pread на диапазоне gateOff замирает
// до гейта или отмены ctx (для «первая порция доставлена, второй Pread
// замирает»).
type gatedStalledFile struct {
	fetchFile
	gate    chan struct{}
	gateOff int64
}

func (f *gatedStalledFile) Pread(ctx meta.Context, b []byte, off int64) (int, error) {
	if off == f.gateOff {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return f.fetchFile.Pread(ctx, b, off)
}

// gatedFetchBackend — обёртка fetchBackend поверх *fakeFetchBackend с хуком
// замирания диапазона gateOff.
type gatedFetchBackend struct {
	inner   *fakeFetchBackend
	gate    chan struct{}
	gateOff int64
}

func (b *gatedFetchBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	f, errno := b.inner.Open(ctx, path)
	if errno != 0 {
		return nil, errno
	}
	return &gatedStalledFile{fetchFile: f, gate: b.gate, gateOff: b.gateOff}, 0
}

// slowTransferStore — fakeStore с хуком перед записью ответа (имитация
// CfExecute, блокирующегося дольше предела; база зондов ревью итерации 1).
type slowTransferStore struct {
	*fakeStore
	hook func(offset, length int64)
}

func (s *slowTransferStore) TransferData(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, status cfapi.NTStatus, offset, length int64, buf []byte) error {
	if s.hook != nil {
		s.hook(offset, length)
	}
	return s.fakeStore.TransferData(conn, transferKey, requestKey, status, offset, length, buf)
}

// TestFetchAbandonAfterLastPortionAnswersSuccess — спека I4/D4 (ревью MAJOR
// 1, зонд 1): последняя порция доставлена SUCCESS, часы сработали во время
// её CfExecute — ответ НЕ cancel с Length=0 (фильтр отвергает 0x8007017c),
// а штатный успех порционного пути: терминал completed, hydrateDone=1,
// hydrateFailed=0, ровно две порции без пустых ответов.
func TestFetchAbandonAfterLastPortionAnswersSuccess(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20)
	backend.files["/rev.bin"] = data
	if err := idx.Put(201, "/rev.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.WithFetchFirstByteTimeout(time.Second)
	p.WithFetchWatchdogTimeout(80 * time.Millisecond)
	p.store = &slowTransferStore{fakeStore: store, hook: func(off, length int64) {
		if off == hydrationPortion { // CfExecute последней порции дольше предела простоя
			time.Sleep(250 * time.Millisecond)
		}
	}}

	err := handleFetchData(context.Background(), p, fetchJob(201, 0, int64(len(data))))
	if err != errFetchAbandoned {
		t.Fatalf("handleFetchData err = %v, ожидается errFetchAbandoned (слот освобождён)", err)
	}
	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d (%+v), ожидается 2 порции без финального Length=0", len(calls), calls)
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("порция %d: status=%#x, ожидается SUCCESS (cancel-ответа на доставленную джобу нет)", i, uint32(c.status))
		}
	}
	if c := calls[1]; c.offset != hydrationPortion || c.length != int64(len(data))-hydrationPortion {
		t.Errorf("последняя порция: offset=%d length=%d, ожидается [%d,%d)", c.offset, c.length, hydrationPortion, len(data))
	}
	if n := p.progress.hydrateDone.Load(); n != 1 {
		t.Errorf("hydrateDone = %d, ожидается 1 (терминал completed)", n)
	}
	if n := p.progress.hydrateFailed.Load(); n != 0 {
		t.Errorf("hydrateFailed = %d, ожидается 0", n)
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", busy)
	}
	if active := p.progress.hydrateActive.Load(); active != 0 {
		t.Errorf("датчик активности не снят: %d", active)
	}
}

// TestFetchSuccessTerminalNoBackoffAfterSlowFinalTransfer — спека «Терминал
// completed SHALL снимать удержание» (ревью MAJOR 2, зонд 2): финальный
// CfExecute УСПЕШНОГО монолита дольше дедлайна первого байта — часы
// остановлены до фазы ответа, терминал completed, пауза файла НЕ начинается.
func TestFetchSuccessTerminalNoBackoffAfterSlowFinalTransfer(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/rev2.bin"] = data
	if err := idx.Put(202, "/rev2.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.WithFetchFirstByteTimeout(80 * time.Millisecond)
	p.WithFetchLanes(true, "")
	lanes := p.newFetchLanesIfEnabled()
	p.fetchLanesPtr.Store(lanes)
	p.store = &slowTransferStore{fakeStore: store, hook: func(off, length int64) {
		time.Sleep(250 * time.Millisecond) // финальный CfExecute дольше дедлайна
	}}

	err := handleFetchData(context.Background(), p, fetchJob(202, 0, int64(len(data))))
	if err != nil {
		t.Fatalf("handleFetchData err = %v, ожидается nil (успех без abandon)", err)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
		t.Fatalf("ответов = %d (%+v), ожидается один SUCCESS", len(calls), calls)
	}
	lanes.mu.Lock()
	_, held := lanes.backoff[202]
	lanes.mu.Unlock()
	if held {
		t.Error("пауза файла начата после УСПЕШНОГО терминала (completed обязан снимать удержание)")
	}
	if n := p.progress.hydrateDone.Load(); n != 1 {
		t.Errorf("hydrateDone = %d, ожидается 1", n)
	}
	if n := p.progress.hydrateFailed.Load(); n != 0 {
		t.Errorf("hydrateFailed = %d, ожидается 0", n)
	}
}

// TestFetchOutcomeOf — таблица классификации исхода терминала (ревью MINOR
// 9b): EIO-отказ чтения — OK (пауза не начинается); abandon с cancel-ответом
// — Abandoned; abandon на полностью доставленной джобе (SUCCESS) — OK;
// отвергнутый ответ-отмена (hrFail) — Rejected; RESTART-ответ — OK.
func TestFetchOutcomeOf(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	abandonedRun := func() *fetchRun {
		run := newFetchRun(p, fetchJob(210, 0, 1<<20))
		run.mu.Lock()
		run.abandoned = true
		run.mu.Unlock()
		return run
	}
	liveRun := func() *fetchRun {
		return newFetchRun(p, fetchJob(211, 0, 1<<20))
	}
	cases := []struct {
		name string
		run  *fetchRun
		term *fetchTerm
		want fetchOutcome
	}{
		{"EIO-терминал чтения — OK (пауза не начинается)", liveRun(), &fetchTerm{status: cfapi.StatusIODeviceError, errText: "input/output error"}, fetchOutcomeOK},
		{"abandon с cancel-ответом на остаток — Abandoned", abandonedRun(), &fetchTerm{status: cfapi.StatusCloudFileRequestCanceled, respLen: 1 << 20}, fetchOutcomeAbandoned},
		{"abandon на полностью доставленной джобе (SUCCESS) — OK", abandonedRun(), &fetchTerm{status: cfapi.StatusSuccess, respLen: 1 << 20}, fetchOutcomeOK},
		{"отвергнутый ответ-отмена (hrFail) — Rejected", liveRun(), &fetchTerm{status: cfapi.StatusCloudFileRequestCanceled, hresult: hresultCancelResponseRejected, hrFail: true}, fetchOutcomeRejected},
		{"RESTART-ответ — OK (снятие паузы, не начало)", liveRun(), &fetchTerm{status: cfapi.StatusSuccess, respLen: 0}, fetchOutcomeOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fetchOutcomeOf(tc.run, tc.term); got != tc.want {
				t.Fatalf("fetchOutcomeOf = %v, ожидается %v", got, tc.want)
			}
		})
	}
}

// slowRestartStore — fakeStore с медленным RestartHydration (CfExecute
// рестарта дольше дедлайна первого байта).
type slowRestartStore struct {
	*fakeStore
	delay time.Duration
}

func (s *slowRestartStore) RestartHydration(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, fileIdentity []byte, flags uint32) error {
	time.Sleep(s.delay)
	return s.fakeStore.RestartHydration(conn, transferKey, requestKey, fileIdentity, flags)
}

// TestFetchRestartStopsProgressClock — спека «RESTART-ответ … под дедлайн
// не попадает» (ревью MINOR 6/9в): CfExecute рестарта дольше дедлайна —
// часы остановлены на входе в рестарт-ветку, abandon не срабатывает,
// RESTART доставлен, предупреждения worker released нет. Сессия сценария —
// на-лету (change fix-cfapi-hydration-restart-rejected: widening — только
// сессии-на-лету).
func TestFetchRestartStopsProgressClock(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/restart.bin"] = patternBytes(4 << 20)
	if err := idx.Put(212, "/restart.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.WithFetchFirstByteTimeout(50 * time.Millisecond)
	p.store = &slowRestartStore{fakeStore: store, delay: 150 * time.Millisecond}

	hook := captureOnTheFlyLog(t)

	const fileKey = int64(7002)
	sess := p.hydration.addOnTheFly(fileKey, 0, 216<<20, hydrationBlock)
	defer p.hydration.remove(fileKey, sess)

	err := handleFetchData(context.Background(), p, widenJob(212, fileKey, 0, 4096))
	if err != nil {
		t.Fatalf("handleFetchData err = %v, ожидается nil (RESTART без abandon)", err)
	}
	if n := len(store.restartCalls()); n != 1 {
		t.Fatalf("ответов RESTART = %d, ожидается 1", n)
	}
	if n := len(store.transferCalls()); n != 0 {
		t.Errorf("TRANSFER_DATA при рестарте = %d, ожидается 0", n)
	}
	if n := hook.count("worker released"); n != 0 {
		t.Errorf("предупреждений worker released = %d, ожидается 0 (RESTART под дедлайн не попадает)", n)
	}
	if n := hook.count("fetch-first-byte"); n != 0 {
		t.Errorf("предупреждений fetch-first-byte = %d, ожидается 0", n)
	}
	// Сессионный терминал (рестарт) — один pin-наблюдатель.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}
