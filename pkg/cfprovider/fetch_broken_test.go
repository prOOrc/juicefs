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

// Терминал FETCH по достоверному отсутствию объекта, метка «битый» и
// мгновенный отказ (change fix-cfapi-fetch-fail-fast, задачи 5.3/5.4).
// Харнесс — newFetchTestProvider/fetchJob/fakeFetchBackend.fileHook/logCapture
// (fetch_test.go); abandon — runFetchJob с коротким WithFetchFirstByteTimeout.
package cfprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

// mutate_test_job_number: 12

// missingCause — типизированная причина фейкового файла: доказанный ответ
// хранилища «объект отсутствует» для чанка inode.
func missingCause(ino uint64) error {
	return &object.NotFoundError{
		Key:    fmt.Sprintf("chunks/0/0/%d_0_1048576", ino),
		Status: 404,
		Err:    errors.New("NoSuchKey"),
	}
}

// breakLevelCapture — захват лога с уровнем записи (для различения Warn/Debug).
type breakLevelCapture struct {
	mu    sync.Mutex
	lines []breakLogLine
}

type breakLogLine struct {
	level logrus.Level
	msg   string
}

func (h *breakLevelCapture) Fire(e *logrus.Entry) error {
	h.mu.Lock()
	h.lines = append(h.lines, breakLogLine{level: e.Level, msg: e.Message})
	h.mu.Unlock()
	return nil
}

func (h *breakLevelCapture) Levels() []logrus.Level { return logrus.AllLevels }

func (h *breakLevelCapture) count(level logrus.Level, substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, l := range h.lines {
		if l.level == level && strings.Contains(l.msg, substr) {
			n++
		}
	}
	return n
}

// breakFileByTerminal — доводит файл до терминала обнаружения: одна джоба с
// типизированной причиной и readErr=EIO; метка поставлена.
func breakFileByTerminal(t *testing.T, p *Provider, backend *fakeFetchBackend, store *fakeStore, idx *Index, d *cfapi.Dispatcher, ino uint64, path string, size int) BrokenMark {
	t.Helper()
	data := patternBytes(size)
	backend.files[path] = data
	if err := idx.Put(ino, path); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = syscall.EIO
		f.cause = missingCause(ino)
	}
	backend.mu.Unlock()
	job := fetchJob(ino, 0, int64(size))
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	mark, ok := p.broken.LookupIno(ino)
	if !ok {
		t.Fatalf("inode %d not marked broken after terminal", ino)
	}
	return mark
}

// TestFetchMissingObjectFailsFastAndMarks — терминал обнаружения: ровно один
// ответ STATUS_OBJECT_NAME_NOT_FOUND на запрошенный диапазон, один Pread,
// буфер в пуле, джоба снята с учёта, метка полная, Warn FETCH_JOB
// phase=failed cause=broken status=0xc0000034.
func TestFetchMissingObjectFailsFastAndMarks(t *testing.T) {
	p, backend, store, idx, d := newFetchTestProvider(t)
	const size = 1 << 20
	data := patternBytes(size)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = syscall.EIO
		f.cause = missingCause(7)
	}
	backend.mu.Unlock()
	hook := &logCapture{}
	logger.AddHook(hook)

	job := fetchJob(7, 0, size)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1 (ровно один CfExecute)", len(calls))
	}
	if calls[0].status != cfapi.StatusObjectNameNotFound {
		t.Fatalf("status = %#x, ожидается 0xc0000034", uint32(calls[0].status))
	}
	if calls[0].offset != 0 || calls[0].length != size || len(calls[0].data) != 0 {
		t.Fatalf("ответ-отказ: offset=%d length=%d data=%d, want запрошенный диапазон без данных", calls[0].offset, calls[0].length, len(calls[0].data))
	}
	if f := backend.file(); f == nil || f.calls != 1 {
		t.Fatalf("вызовов Pread = %v, ожидается 1", f)
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
	if d.ActiveFetch() != 0 {
		t.Errorf("джоба не снята с учёта: ActiveFetch = %d", d.ActiveFetch())
	}
	mark, ok := p.broken.LookupIno(7)
	if !ok {
		t.Fatal("метки нет после терминала")
	}
	if mark.Ino != 7 || mark.Path != "/file.bin" || mark.Reason != BrokenReasonObjectMissing || mark.Since.IsZero() {
		t.Fatalf("метка неполная: %+v", mark)
	}
	if mark.Detail == "" || !strings.Contains(mark.Detail, missingCause(7).(*object.NotFoundError).Key) {
		t.Fatalf("Detail без ключа объекта: %q", mark.Detail)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "phase=failed", "cause=broken", "status=0xc0000034")); n != 1 {
		t.Fatalf("FETCH_JOB phase=failed cause=broken записей = %d, ожидается 1", n)
	}
}

// TestFetchMissingObjectPortionedCoversRemainder — порционная джоба 10 МиБ,
// отказ на второй порции: доставленная порция не перекрыта, финальный ответ —
// STATUS_OBJECT_NAME_NOT_FOUND на остаток [8 МиБ, 10 МиБ).
func TestFetchMissingObjectPortionedCoversRemainder(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 10 << 20 // 2 порции: 8 + 2 МиБ
	data := patternBytes(size)
	backend.files["/big.bin"] = data
	if err := idx.Put(8, "/big.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 2 {
				f.readErr = syscall.EIO
				f.cause = missingCause(8)
			}
		}
	}
	backend.mu.Unlock()

	job := fetchJob(8, 0, size)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}

	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (порция 1 + отказ на остаток)", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion {
		t.Fatalf("порция 1: status=%#x offset=%d length=%d", uint32(calls[0].status), calls[0].offset, calls[0].length)
	}
	if !bytes.Equal(calls[0].data, data[:hydrationPortion]) {
		t.Fatal("порция 1 не совпала с backend")
	}
	last := calls[1]
	if last.status != cfapi.StatusObjectNameNotFound {
		t.Fatalf("финальный статус = %#x, ожидается 0xc0000034", uint32(last.status))
	}
	if last.offset != hydrationPortion || last.length != size-hydrationPortion {
		t.Fatalf("финальный ответ: offset=%d length=%d, want остаток [%d,%d)", last.offset, last.length, hydrationPortion, size)
	}
	if _, ok := p.broken.LookupIno(8); !ok {
		t.Fatal("метки нет после порционного отказа с доказательством")
	}
}

// TestFetchMissingObjectAfterAbandonStillMarks — доказательство переживает
// abandon часов (поток В): ответ — отмена на остаток, метка поставлена,
// следующее задание получает мгновенный отказ.
func TestFetchMissingObjectAfterAbandonStillMarks(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 1 << 20
	data := patternBytes(size)
	backend.files["/slow.bin"] = data
	if err := idx.Put(103, "/slow.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	block := make(chan struct{})
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = syscall.EIO
		f.cause = missingCause(103)
		f.onRead = func(call int, off int64) {
			<-block // Pread висит: часы истекают до возврата чтения
		}
	}
	backend.mu.Unlock()
	p.WithFetchFirstByteTimeout(100 * time.Millisecond)

	job := fetchJob(103, 0, size)
	if err := p.runFetchJob(context.Background(), job, nil); err != errFetchAbandoned {
		t.Fatalf("runFetchJob = %v, ожидается errFetchAbandoned", err)
	}
	close(block) // чтение возвращается с readErr+cause: abandon уже был

	calls := store.transferCalls()
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	if calls = store.transferCalls(); len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1 (cancel на остаток)", len(calls))
	}
	if calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("status = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(calls[0].status))
	}
	if calls[0].offset != 0 || calls[0].length != size {
		t.Fatalf("cancel-ответ: offset=%d length=%d, want остаток [0,%d)", calls[0].offset, calls[0].length, size)
	}
	waitFor(t, func() bool {
		_, ok := p.broken.LookupIno(103)
		return ok
	})
	if got, _ := p.broken.LookupIno(103); got.Reason != BrokenReasonObjectMissing {
		t.Fatalf("reason = %s, want %s", got.Reason, BrokenReasonObjectMissing)
	}

	// следующее задание файла — мгновенный отказ без backend
	opens := backend.opens()
	backend.mu.Lock()
	backend.fileHook = nil
	backend.mu.Unlock()
	job2 := fetchJob(103, 0, size)
	if err := handleFetchData(context.Background(), p, job2); err != nil {
		t.Fatalf("handleFetchData(2): %v", err)
	}
	calls2 := store.transferCalls()
	if len(calls2) != 2 || calls2[1].status != cfapi.StatusObjectNameNotFound {
		t.Fatalf("второе задание: ответов=%d, статус %+v, ожидается мгновенный отказ", len(calls2), calls2)
	}
	if backend.opens() != opens {
		t.Fatalf("открытий backend после метки = %d, want %d", backend.opens(), opens)
	}
}

// TestFetchBrokenMarkIsIdempotent — повторная постановка метки того же inode
// не меняет Since и не пишет Warn «marked broken» повторно.
func TestFetchBrokenMarkIsIdempotent(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	hook := diagHook(t)
	mark := breakFileByTerminal(t, p, backend, store, idx, nil, 21, "/idem.bin", 1<<20)
	if n := hook.count("marked broken"); n != 1 {
		t.Fatalf("Warn marked broken = %d, ожидается 1", n)
	}

	// второй терминал той же джобы (джоба уже в полёте, когда метка встала):
	// Mark возвращает false — Since сохраняется, Warn нет
	job := fetchJob(21, 0, 1<<20)
	diag := &fetchDiag{start: time.Now(), missing: missingCause(21), fsPath: "/idem.bin"}
	p.markPlaceholderBroken(job, diag)
	got, ok := p.broken.LookupIno(21)
	if !ok {
		t.Fatal("метка пропала")
	}
	if !got.Since.Equal(mark.Since) {
		t.Fatalf("Since изменился: %v → %v", mark.Since, got.Since)
	}
	if n := hook.count("marked broken"); n != 1 {
		t.Fatalf("повторная постановка пишет Warn marked broken (%d раз)", n)
	}
}

// TestFetchBrokenNotMarkedOnOpenError — ENOENT на открытии: ответ
// STATUS_OBJECT_NAME_NOT_FOUND, метки нет (удаление — не потеря данных).
func TestFetchBrokenNotMarkedOnOpenError(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 1 << 20
	if err := idx.Put(31, "/gone.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.openErr = syscall.ENOENT
	backend.mu.Unlock()

	job := fetchJob(31, 0, size)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusObjectNameNotFound {
		t.Fatalf("ответ = %+v, ожидается один STATUS_OBJECT_NAME_NOT_FOUND", calls)
	}
	if _, ok := p.broken.LookupIno(31); ok {
		t.Fatal("метка поставлена по ошибке открытия — недопустимо")
	}
}

// TestFetchBrokenNotMarkedOnTransientErrors — недоказанные исходы: статус по
// fetchStatusOf, метки нет, следующее задание читает backend. Отдельный
// случай — abandon по часам без типизированной причины: метки нет.
func TestFetchBrokenNotMarkedOnTransientErrors(t *testing.T) {
	cases := []struct {
		name    string
		readErr error
	}{
		{"EIO без причины", syscall.EIO},
		{"EOF", io.EOF},
		{"отмена", context.Canceled},
		{"таймаут", utils.ErrFuncTimeout},
		{"нетипизированный 503", errors.New("503 Service Unavailable")},
		{"ENOENT из меты", syscall.ENOENT},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, backend, store, idx, _ := newFetchTestProvider(t)
			const size = 1 << 20
			data := patternBytes(size)
			backend.files["/t.bin"] = data
			if err := idx.Put(41, "/t.bin"); err != nil {
				t.Fatalf("index put: %v", err)
			}
			backend.mu.Lock()
			backend.fileHook = func(f *fakeFetchFile) {
				f.readErr = c.readErr
			}
			backend.mu.Unlock()

			job := fetchJob(41, 0, size)
			if err := handleFetchData(context.Background(), p, job); err != nil {
				t.Fatalf("handleFetchData: %v", err)
			}
			calls := store.transferCalls()
			if len(calls) != 1 {
				t.Fatalf("ответов = %d, ожидается 1", len(calls))
			}
			if want := fetchStatusOf(c.readErr); calls[0].status != want {
				t.Fatalf("status = %#x, ожидается по fetchStatusOf %#x", uint32(calls[0].status), uint32(want))
			}
			if _, ok := p.broken.LookupIno(41); ok {
				t.Fatalf("метка поставлена по недоказанной ошибке %v", c.readErr)
			}

			// следующее задание открывает backend и читает данные
			backend.mu.Lock()
			backend.fileHook = nil
			backend.mu.Unlock()
			job2 := fetchJob(41, 0, size)
			if err := handleFetchData(context.Background(), p, job2); err != nil {
				t.Fatalf("handleFetchData(2): %v", err)
			}
			calls = store.transferCalls()
			if len(calls) != 2 || calls[1].status != cfapi.StatusSuccess {
				t.Fatalf("второе задание не прочитало backend: %+v", calls)
			}
			if backend.opens() != 2 {
				t.Fatalf("открытий = %d, ожидается 2", backend.opens())
			}
		})
	}

	// abandon по часам без типизированной причины — ответ отмены, метки нет.
	t.Run("abandon без причины", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		const size = 1 << 20
		data := patternBytes(size)
		backend.files["/slow2.bin"] = data
		if err := idx.Put(104, "/slow2.bin"); err != nil {
			t.Fatalf("index put: %v", err)
		}
		block := make(chan struct{})
		backend.mu.Lock()
		backend.fileHook = func(f *fakeFetchFile) {
			f.readErr = syscall.EIO // причина нетипизированная
			f.onRead = func(call int, off int64) {
				<-block
			}
		}
		backend.mu.Unlock()
		p.WithFetchFirstByteTimeout(100 * time.Millisecond)

		job := fetchJob(104, 0, size)
		if err := p.runFetchJob(context.Background(), job, nil); err != errFetchAbandoned {
			t.Fatalf("runFetchJob = %v, ожидается errFetchAbandoned", err)
		}
		close(block)
		waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
		if calls := store.transferCalls(); calls[0].status != cfapi.StatusCloudFileRequestCanceled {
			t.Fatalf("status = %#x, ожидается отменный", uint32(calls[0].status))
		}
		waitFor(t, func() bool { return p.progress.hydrateActive.Load() == 0 })
		time.Sleep(50 * time.Millisecond) // обработчик после ответа — окно постановки метки
		if _, ok := p.broken.LookupIno(104); ok {
			t.Fatal("метка поставлена по abandon без типизированной причины")
		}
	})
}

// TestFetchBrokenPlaceholderRefusedInstantly — повторное задание помеченного
// файла: один ответ STATUS_OBJECT_NAME_NOT_FOUND, без открытия backend и
// Pread, буферы свободны, FETCH-проба не выполняется, терминал
// phase=failed cause=broken.
func TestFetchBrokenPlaceholderRefusedInstantly(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 1 << 20
	hook := diagHook(t)
	breakFileByTerminal(t, p, backend, store, idx, nil, 51, "/refused.bin", size)
	opens := backend.opens()

	backend.mu.Lock()
	backend.fileHook = nil
	backend.mu.Unlock()
	job := fetchJob(51, 0, size)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}

	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("ответов = %d, ожидается 2 (терминал + отказ)", len(calls))
	}
	refusal := calls[1]
	if refusal.status != cfapi.StatusObjectNameNotFound || refusal.offset != 0 || refusal.length != size {
		t.Fatalf("отказ: %+v, ожидается STATUS_OBJECT_NAME_NOT_FOUND на запрошенный диапазон", refusal)
	}
	if backend.opens() != opens {
		t.Fatalf("отказ открыл backend: %d → %d", opens, backend.opens())
	}
	if f := backend.file(); f != nil && f.calls != 1 {
		t.Fatalf("вызовов Pread = %d, ожидается 1 (только первое задание)", f.calls)
	}
	if p.bufs.Busy() != 0 {
		t.Fatalf("буфер не возвращён: Busy = %d", p.bufs.Busy())
	}
	// проба асинхронная (fire-and-forget горутина) — снимаем подсчёт после окна
	time.Sleep(300 * time.Millisecond)
	probe := 0
	for _, l := range hook.messages {
		if strings.HasSuffix(l, "fetch-phase=probe") {
			probe++
		}
	}
	if probe != 0 {
		t.Fatalf("FETCH-проба выполнена для битого файла (%d раз)", probe)
	}
	if len(fetchLines(hook, "FETCH_JOB", "phase=failed", "cause=broken")) != 2 {
		t.Fatalf("терминалов phase=failed cause=broken = %d, ожидается 2", len(fetchLines(hook, "FETCH_JOB", "phase=failed", "cause=broken")))
	}
}

// TestFetchBrokenRefusalBypassesAggregatorAndWidening — при метке отказ идёт
// мимо окна агрегации и мимо сессии (без RESTART и без открытия backend).
// Сессия сценария — на-лету (change fix-cfapi-hydration-restart-rejected),
// иначе «0 RESTART» выполнялся бы тривиально (widening не-на-лету сессий
// выключен вовсе).
func TestFetchBrokenRefusalBypassesAggregatorAndWidening(t *testing.T) {
	p, backend, store, _, _ := newFetchTestProvider(t)
	p.WithFetchAggregate(true)
	const size = 64 << 20
	// файл в индексе и в backend: без мгновенного отказа джоба дошла бы до
	// агрегатора — открытие backend и успешный ответ ловятся ассертами ниже
	backend.files["/agg.bin"] = patternBytes(1 << 20)
	if err := p.idx.Put(61, "/agg.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	mark := BrokenMark{Ino: 61, Path: "/agg.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	hook := captureOnTheFlyLog(t)
	sess := p.hydration.addOnTheFly(int64(61), 0, size, hydrationBlock)
	if sess == nil {
		t.Fatal("сессия не создана")
	}

	job := fetchJob(61, 0, 1<<20) // мелкая джоба — без метки ушла бы в агрегатор
	job.FileKey = int64(61)       // сессия адресуется FileKey — widening был бы доступен
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusObjectNameNotFound {
		t.Fatalf("ответ = %+v, ожидается один STATUS_OBJECT_NAME_NOT_FOUND", calls)
	}
	if calls[0].offset != 0 || calls[0].length != 1<<20 {
		t.Fatalf("отказ: offset=%d length=%d, want запрошенный диапазон", calls[0].offset, calls[0].length)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Fatalf("RESTART вызван %d раз, ожидается 0", n)
	}
	if backend.opens() != 0 {
		t.Fatalf("backend открыт %d раз, ожидается 0", backend.opens())
	}
	// Сессионный терминал (отказ) — один pin-наблюдатель.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestFetchBrokenCanceledJobAnswersCanceled — отменённое задание помеченного
// inode отвечает отменой (I11), метка не расширяется.
func TestFetchBrokenCanceledJobAnswersCanceled(t *testing.T) {
	p, backend, store, _, _ := newFetchTestProvider(t)
	mark := BrokenMark{Ino: 71, Path: "/canceled.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	job := fetchJob(71, 0, 1<<20)
	job.Cancel.Store(true)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответ = %+v, ожидается один отменный", calls)
	}
	if backend.opens() != 0 {
		t.Fatalf("backend открыт при отмене: %d", backend.opens())
	}
}

// TestFetchBrokenRefusalEndsAfterExternalClear — CLI снял метку надгробием в
// общий журнал; провайдер после Sync отказывается от метки и читает backend.
func TestFetchBrokenRefusalEndsAfterExternalClear(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 1 << 20
	dir := t.TempDir()
	reg, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	reg.syncEvery = 0
	p.WithBrokenRegistry(reg)
	t.Cleanup(func() { _ = reg.Close() })

	data := patternBytes(size)
	backend.files["/cleared.bin"] = data
	if err := idx.Put(81, "/cleared.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = syscall.EIO
		f.cause = missingCause(81)
	}
	backend.mu.Unlock()
	job := fetchJob(81, 0, size)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	if _, ok := reg.LookupIno(81); !ok {
		t.Fatal("метка не в журнале реестра")
	}

	// второй процесс снимает метку надгробием
	reg2, err := NewBrokenRegistry(dir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(2): %v", err)
	}
	defer reg2.Close()
	if cleared, err := reg2.ClearPath("/cleared.bin"); err != nil || !cleared {
		t.Fatalf("ClearPath = %v, %v", cleared, err)
	}

	// следующее задание провайдера: Sync подхватывает надгробие, чтение backend
	backend.mu.Lock()
	backend.fileHook = nil
	backend.mu.Unlock()
	job2 := fetchJob(81, 0, size)
	if err := handleFetchData(context.Background(), p, job2); err != nil {
		t.Fatalf("handleFetchData(2): %v", err)
	}
	calls := store.transferCalls()
	if len(calls) != 2 || calls[1].status != cfapi.StatusSuccess {
		t.Fatalf("после снятия метки backend не прочитан: %+v", calls)
	}
	if backend.opens() != 2 {
		t.Fatalf("открытий = %d, ожидается 2", backend.opens())
	}
	if _, ok := reg.LookupIno(81); ok {
		t.Fatal("метка не снята после Sync")
	}
}

// TestFetchBrokenTerminalReleasesLaneBackoff — терминал
// STATUS_OBJECT_NAME_NOT_FOUND классифицируется исходом OK планировщика
// полос: пауза файла не начинается (образец TestFetchLanesBackoffNoHoldOnReadError).
func TestFetchBrokenTerminalReleasesLaneBackoff(t *testing.T) {
	const MiB = int64(1) << 20
	p, _, _, _, _ := newFetchTestProvider(t)
	l, clock := newTestLanes(t, 2, nil)
	clock.now = clock.now.Add(61 * time.Second)
	l.tick(clock.now)

	out := fetchOutcomeOf(newFetchRun(p, fetchJob(31, 0, 1<<20)), &fetchTerm{status: cfapi.StatusObjectNameNotFound})
	if out != fetchOutcomeOK {
		t.Fatalf("fetchOutcomeOf(ObjectNameNotFound) = %v, ожидается OK", out)
	}
	l.noteOutcome(31, out)
	job := fetchJob(31, 0, 8*MiB)
	l.admit(job, 8*MiB, true, false)
	lj := acquireSync(t, l, false)
	if lj.job.FileID != 31 {
		t.Fatalf("получена джоба %+v, ожидается fileID=31 без паузы", lj.job.FileID)
	}
	l.mu.Lock()
	_, held := l.backoff[31]
	l.mu.Unlock()
	if held {
		t.Error("терминал по отсутствию объекта начал паузу файла")
	}
	l.done(lj)
}

// TestFetchBrokenMarkedLoggedOnce — ровно одна Warn FETCH_BROKEN … marked
// broken на inode (повторная джоба получает отказ, а не новый терминал).
func TestFetchBrokenMarkedLoggedOnce(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	hook := diagHook(t)
	breakFileByTerminal(t, p, backend, store, idx, nil, 91, "/once.bin", 1<<20)

	backend.mu.Lock()
	backend.fileHook = nil
	backend.mu.Unlock()
	job := fetchJob(91, 0, 1<<20)
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData(2): %v", err)
	}

	if n := hook.count("FETCH_BROKEN"); n < 1 {
		t.Fatalf("FETCH_BROKEN записей нет")
	}
	if n := hook.count("marked broken"); n != 1 {
		t.Fatalf("Warn marked broken = %d, ожидается ровно 1", n)
	}
}

// TestBrokenRefusalLogRateLimited — ограничение частоты диагностики
// мгновенных отказов: в окне brokenRefusalLogInterval — один Warn instant
// refusal и одна Warn FETCH_JOB phase=failed, прочие на Debug; после окна —
// Warn снова. Часы реестра подменены.
func TestBrokenRefusalLogRateLimited(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	now := time.Now()
	p.broken.now = func() time.Time { return now }
	mark := BrokenMark{Ino: 95, Path: "/rate.bin", Reason: BrokenReasonObjectMissing, Since: now}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	hook := &breakLevelCapture{}
	logger.AddHook(hook)
	old := logger.Level
	logger.Level = logrus.DebugLevel
	t.Cleanup(func() { logger.Level = old })

	refuse := func() {
		t.Helper()
		job := fetchJob(95, 0, 1<<20)
		if err := handleFetchData(context.Background(), p, job); err != nil {
			t.Fatalf("handleFetchData: %v", err)
		}
	}
	refuse() // 1: Warn instant refusal + Warn FETCH_JOB
	now = now.Add(time.Second)
	refuse() // 2: Debug
	now = now.Add(time.Second)
	refuse() // 3: Debug
	if n := hook.count(logrus.WarnLevel, "instant refusal"); n != 1 {
		t.Fatalf("Warn instant refusal = %d, ожидается 1 в окне", n)
	}
	if n := hook.count(logrus.WarnLevel, "FETCH_JOB"); n != 1 {
		t.Fatalf("Warn FETCH_JOB = %d, ожидается 1 в окне", n)
	}
	if n := hook.count(logrus.DebugLevel, "instant refusal"); n != 2 {
		t.Fatalf("Debug instant refusal = %d, ожидается 2", n)
	}
	if n := hook.count(logrus.DebugLevel, "phase=failed"); n != 2 || hook.count(logrus.DebugLevel, "cause=broken") != 2 {
		t.Fatalf("Debug FETCH_JOB phase=failed = %d / cause=broken = %d, ожидается 2", hook.count(logrus.DebugLevel, "phase=failed"), hook.count(logrus.DebugLevel, "cause=broken"))
	}

	now = now.Add(brokenRefusalLogInterval + time.Second)
	refuse() // 4: окно истекло — Warn снова
	if n := hook.count(logrus.WarnLevel, "instant refusal"); n != 2 {
		t.Fatalf("Warn instant refusal после окна = %d, ожидается 2", n)
	}
	if n := hook.count(logrus.WarnLevel, "FETCH_JOB"); n != 2 {
		t.Fatalf("Warn FETCH_JOB после окна = %d, ожидается 2", n)
	}
}

// failUpdateStore — фикстура отказа Update в revalidatePlaceholder.
type failUpdateStore struct {
	placeholderStore
	err error
}

func (s *failUpdateStore) Update(path string, fsMetadata cfapi.CFFileMetadata, flags uint32) error {
	return s.err
}

// TestRevalidatePlaceholderClearsBrokenMark — успешное обновление плейсхолдера
// до серверной версии снимает метку в памяти и в журнале.
func TestRevalidatePlaceholderClearsBrokenMark(t *testing.T) {
	p, _, fstore, _, _ := newFetchTestProvider(t)
	entry := BackendEntry{Name: "r.bin", Inode: 44, Size: 1234}
	local := filepath.Join(p.root, "r.bin")
	mark := BrokenMark{Ino: 44, Path: "/r.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}

	if err := p.revalidatePlaceholder(entry, "/r.bin", local, false); err != nil {
		t.Fatalf("revalidatePlaceholder: %v", err)
	}
	fstore.mu.Lock()
	updates := len(fstore.updates)
	fstore.mu.Unlock()
	if updates != 1 {
		t.Fatalf("Update записан %d раз, ожидается 1", updates)
	}
	if _, ok := p.broken.LookupIno(44); ok {
		t.Fatal("метка не снята после успешного Update")
	}
}

// TestRevalidatePlaceholderKeepsMarkOnUpdateFailure — отказ Update оставляет
// метку (обновление не состоялось).
func TestRevalidatePlaceholderKeepsMarkOnUpdateFailure(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	entry := BackendEntry{Name: "r.bin", Inode: 45, Size: 1234}
	local := filepath.Join(p.root, "r.bin")
	p.store = &failUpdateStore{placeholderStore: p.store, err: errFake("fake: update failed")}
	mark := BrokenMark{Ino: 45, Path: "/r.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}

	if err := p.revalidatePlaceholder(entry, "/r.bin", local, false); err == nil {
		t.Fatal("revalidatePlaceholder должен вернуть ошибку отказавшего Update")
	}
	if _, ok := p.broken.LookupIno(45); !ok {
		t.Fatal("метка снята при отказавшем Update")
	}
}

// TestUploadSyncedClearsBrokenMark — успешная финализация выгрузки снимает
// метку inode; чужой inode — no-op.
func TestUploadSyncedClearsBrokenMark(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	mark := BrokenMark{Ino: 55, Path: "/up.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	mark2 := mark
	mark2.Ino = 56
	if _, err := p.broken.Mark(mark2); err != nil {
		t.Fatalf("Mark(2): %v", err)
	}

	p.noteUploadSynced(44) // чужой inode — no-op
	if _, ok := p.broken.LookupIno(55); !ok {
		t.Fatal("чужой inode снял метку")
	}
	if _, ok := p.broken.LookupIno(56); !ok {
		t.Fatal("чужой inode снял чужую метку")
	}
	p.noteUploadSynced(55)
	if _, ok := p.broken.LookupIno(55); ok {
		t.Fatal("метка выгруженного файла не снята")
	}
	if _, ok := p.broken.LookupIno(56); !ok {
		t.Fatal("метка чужого inode снята")
	}
}

// TestFinalizeIngestClearsBrokenMark — снятие метки идёт через точку вызова
// noteUploadSynced в finalizeIngest (ingest.go): успешная финализация
// выгрузки снимает метку inode выгруженного файла.
func TestFinalizeIngestClearsBrokenMark(t *testing.T) {
	p, backend, _, _, _, _ := newIngestTestProvider(t)
	backend.mu.Lock()
	backend.files["/fin.txt"] = patternBytes(4)
	backend.inodes["/fin.txt"] = 42
	backend.mu.Unlock()
	local := filepath.Join(p.root, "fin.txt")
	if err := os.WriteFile(local, patternBytes(10), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mark := BrokenMark{Ino: 42, Path: "/fin.txt", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}

	f := &fakeIngestFile{b: backend, path: "/fin.txt", ino: 42}
	// сигнатура fix-cfapi-replay-idempotency: inode числом, результат —
	// (доведена ли финализация, ошибка)
	completed, err := p.finalizeIngest(context.Background(), ingestTask{fsPath: "/fin.txt", local: local, key: "/fin.txt"}, true, f.ino, 10, time.Unix(1700000100, 0), nil)
	if err != nil {
		t.Fatalf("finalizeIngest: %v", err)
	}
	if !completed {
		t.Fatal("finalizeIngest не доведена — снятие метки не проверено")
	}
	if _, ok := p.broken.LookupIno(42); ok {
		t.Fatal("метка выгруженного файла не снята finalizeIngest")
	}
}

// TestBrokenMarkPrunesOrphans — постановка метки терминалом снимает метки-
// сироты (pruneBroken на терминале обнаружения), живая остаётся; прямой
// вызов pruneBroken — та же семантика.
func TestBrokenMarkPrunesOrphans(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 1 << 20
	orphan := BrokenMark{Ino: 9999, Path: "/orphan.mov", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(orphan); err != nil {
		t.Fatalf("Mark(orphan): %v", err)
	}

	breakFileByTerminal(t, p, backend, store, idx, nil, 111, "/live.mov", size)
	if _, ok := p.broken.LookupIno(111); !ok {
		t.Fatal("живая метка не поставлена")
	}
	if _, ok := p.broken.LookupIno(9999); ok {
		t.Fatal("сирота не снята постановкой метки (pruneBroken в markPlaceholderBroken)")
	}

	// прямой вызов: метки, чей inode не в индексе, сняты
	if _, err := p.broken.Mark(BrokenMark{Ino: 8888, Path: "/orphan2.mov", Reason: BrokenReasonObjectMissing, Since: time.Now()}); err != nil {
		t.Fatalf("Mark(orphan2): %v", err)
	}
	p.pruneBroken()
	if _, ok := p.broken.LookupIno(8888); ok {
		t.Fatal("сирота не снята прямым pruneBroken")
	}
	if _, ok := p.broken.LookupIno(111); !ok {
		t.Fatal("живая метка снята pruneBroken ошибочно")
	}
}

// TestStartPrunesBrokenOrphans — pruneBroken на старте провайдера снимает
// метки, чей inode отсутствует в индексе; живые остаются (вызов в Start
// после hasDataPath).
func TestStartPrunesBrokenOrphans(t *testing.T) {
	api := &fakeSyncRootAPI{registered: true}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{"/": nil}}
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(40, "/g.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	p := New(t.TempDir(), "pool-vol", api, cfapi.NewDispatcher(cfapi.DefaultQueueOptions()))
	p.backend = backend
	p.idx = idx
	orphan := BrokenMark{Ino: 7001, Path: "/orphan.mov", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(orphan); err != nil {
		t.Fatalf("Mark(orphan): %v", err)
	}
	live := BrokenMark{Ino: 40, Path: "/g.bin", Reason: BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := p.broken.Mark(live); err != nil {
		t.Fatalf("Mark(live): %v", err)
	}

	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if serr := p.Stop(); serr != nil {
			t.Errorf("Stop: %v", serr)
		}
	})
	if _, ok := p.broken.LookupIno(7001); ok {
		t.Error("сирота не снята при старте (pruneBroken в Start)")
	}
	if _, ok := p.broken.LookupIno(40); !ok {
		t.Error("живая метка снята при старте ошибочно")
	}
}
