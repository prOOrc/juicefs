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

// Тесты диагностики fetch-пути (change add-fetch-diagnostics, задачи 1–5;
// якоря спеки domain-cfapi-provider — имена тестов): FETCH_JOB
// started/piece/completed/canceled/failed, FETCH_CANCEL,
// cancel-response-rejected (0x8007018e) и REVALIDATE begin/end. Тексты
// записей — чистые функции fetch_diagnostics.go, эмит проверяется через
// logCapture + baseline-паттерн events_stream_test.go:424. Логгер
// глобальный — тесты последовательные, БЕЗ t.Parallel; уровень Debug
// ставится на время теста и восстанавливается cleanup'ом. Реальный
// CfExecute в юнитах невоспроизводим — HRESULT-ветка подстановкой ошибки
// в обёртку fakeStore (design.md Testing).
package cfprovider

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// diagHook — logCapture с уровнем Debug на время теста: Debug-записи
// (started/piece/completed/FETCH_CANCEL/REVALIDATE) доходят до хука, уровень
// восстанавливается cleanup'ом (остальные тесты пакета — при Info). Уровень
// меняется/читается АТОМАРНО (SetLevel/GetLevel, финальное интеграционное
// ревью NIT): прямая запись logger.Level гоняла с вытекшей goroutine
// FETCH-пробы, читающей уровень логгера (под -race падало).
func diagHook(t *testing.T) *logCapture {
	t.Helper()
	hook := &logCapture{}
	logger.AddHook(hook)
	old := logger.GetLevel()
	logger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		logger.SetLevel(old)
	})
	return hook
}

// findLine — индекс первой строки хука, содержащей ВСЕ подстроки
// (-1 — нет такой).
func findLine(hook *logCapture, substrs ...string) int {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	for i, m := range hook.messages {
		if containsAll(m, substrs) {
			return i
		}
	}
	return -1
}

// fetchLines — копия всех строк хука, содержащих ВСЕ подстроки
// (подсчёт и дамп при отказе).
func fetchLines(hook *logCapture, substrs ...string) []string {
	hook.mu.Lock()
	defer hook.mu.Unlock()
	var out []string
	for _, m := range hook.messages {
		if containsAll(m, substrs) {
			out = append(out, m)
		}
	}
	return out
}

func containsAll(m string, substrs []string) bool {
	for _, s := range substrs {
		if !strings.Contains(m, s) {
			return false
		}
	}
	return true
}

// hrStore — обёртка fakeStore: TransferData фиксирует ответ как обычно,
// но возвращает заданную ошибку (HRESULT-ветка: реальный CfExecute в
// юнитах невоспроизводим — design.md Testing).
type hrStore struct {
	*fakeStore
	err error
}

func (s *hrStore) TransferData(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, status cfapi.NTStatus, offset, length int64, buf []byte) error {
	base := s.fakeStore.TransferData(conn, transferKey, requestKey, status, offset, length, buf)
	if s.err != nil {
		return s.err
	}
	return base
}

// TestFetchJobStartedRecord — спека «Старт джобы»: перед readFetch запись
// FETCH_JOB phase=started на Debug с off/len запрошенного диапазона,
// initiator, inflight (задание учтено) и нулевым прогрессом; single-piece
// задание piece-записей не пишет. Подтест классификатора инициатора —
// чистая функция self/foreign/unknown (задача 5.4).
func TestFetchJobStartedRecord(t *testing.T) {
	p, backend, _, idx, _ := newFetchTestProvider(t)
	data := patternBytes(5 << 20)
	backend.files["/start.bin"] = data
	if err := idx.Put(31, "/start.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	hook := diagHook(t)

	// Чтение последнего MiB файла: single-piece (len не больше fetchBlock),
	// ненулевой offset в записи.
	handleFetchData(context.Background(), p, fetchJob(31, 4<<20, 1<<20))

	started := fetchLines(hook, "FETCH_JOB", "phase=started", "fileID=31")
	if len(started) != 1 {
		t.Fatalf("started-записей = %d, ожидается 1: %v", len(started), fetchLines(hook, "FETCH_JOB", "fileID=31"))
	}
	s := started[0]
	for _, key := range []string{
		"off=4194304", "len=1048576", // запрошенный диапазон
		"xfer=0x83",     // transfer key колбэка (100+31) в hex
		"initiator=",    // self|foreign|unknown
		"inflight=1",    // задание учтено как начатое
		"bytes=0",       // прогресса ещё нет
		"pieces=0",      //
		"elapsed=",      // монотонные часы (D8)
		"phase=started", //
	} {
		if !strings.Contains(s, key) {
			t.Errorf("started-запись без %q: %s", key, s)
		}
	}
	if !strings.Contains(s, "initiator=foreign") {
		t.Errorf("initiator = %q, ожидается foreign (своя ключ-пара не зарегистрирована, ключ ненулевой)", s)
	}
	// Терминал single-piece задания: без piece-записей, ровно один completed.
	if n := len(fetchLines(hook, "phase=piece", "fileID=31")); n != 0 {
		t.Errorf("piece-записей у single-piece задания = %d, ожидается 0", n)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "phase=completed", "fileID=31")); n != 1 {
		t.Errorf("completed-записей = %d, ожидается 1", n)
	}

	// Классификатор инициатора (задача 5.4): self — совпадение с СВОИМ
	// подключением, foreign — чужое, unknown — колбэк без ConnectionKey.
	t.Run("initiator classifier", func(t *testing.T) {
		conn := cfapi.ConnectionKey{Internal: 7}
		if got := fetchInitiatorOf(conn, conn); got != "self" {
			t.Errorf("fetchInitiatorOf(self) = %q, ожидается self", got)
		}
		if got := fetchInitiatorOf(conn, cfapi.ConnectionKey{Internal: 8}); got != "foreign" {
			t.Errorf("fetchInitiatorOf(foreign) = %q, ожидается foreign", got)
		}
		if got := fetchInitiatorOf(cfapi.ConnectionKey{}, conn); got != "unknown" {
			t.Errorf("fetchInitiatorOf(unknown) = %q, ожидается unknown", got)
		}
	})
}

// TestFetchJobPieceRecords — спека «Прогресс multi-piece джобы»: у задания
// с len больше порции — piece-запись за каждую завершённую порцию
// (10 MiB > P — порционная доставка итерации 3б: 8+2 МиБ) с накопленными
// bytes/pieces и pieceMs порции; задание с len не больше порции — без
// piece-записей.
func TestFetchJobPieceRecords(t *testing.T) {
	p, backend, _, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20) // 3 порции: 4 + 4 + 2 MiB
	backend.files["/piece.bin"] = data
	if err := idx.Put(32, "/piece.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	hook := diagHook(t)

	handleFetchData(context.Background(), p, fetchJob(32, 0, int64(len(data))))

	pieces := fetchLines(hook, "FETCH_JOB", "phase=piece", "fileID=32")
	if len(pieces) != 2 {
		t.Fatalf("piece-записей = %d, ожидается 2 (по порции ≤ P): %v", len(pieces), pieces)
	}
	// Накопленные счётчики: после первой порции 8 MiB/1, после второй
	// 10 MiB/2; у каждой — pieceMs длительности.
	for i, want := range []string{"bytes=8388608 pieces=1", "bytes=10485760 pieces=2"} {
		if !strings.Contains(pieces[i], want) {
			t.Errorf("piece-запись %d без %q: %s", i+1, want, pieces[i])
		}
		if !strings.Contains(pieces[i], "pieceMs=") {
			t.Errorf("piece-запись %d без pieceMs: %s", i+1, pieces[i])
		}
		if !strings.Contains(pieces[i], "elapsed=") {
			t.Errorf("piece-запись %d без elapsed: %s", i+1, pieces[i])
		}
	}
	// Терминал multi-piece задания: итоговые bytes/pieces.
	completed := fetchLines(hook, "FETCH_JOB", "phase=completed", "fileID=32")
	if len(completed) != 1 {
		t.Fatalf("completed-записей = %d, ожидается 1", len(completed))
	}
	if !strings.Contains(completed[0], "bytes=10485760 pieces=2") {
		t.Errorf("completed без итоговых bytes/pieces: %s", completed[0])
	}

	// Single-piece: джоба с len не больше порции не пишет phase=piece.
	backend.files["/one.bin"] = patternBytes(1 << 20)
	if err := idx.Put(39, "/one.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	handleFetchData(context.Background(), p, fetchJob(39, 0, 1<<20))
	if n := len(fetchLines(hook, "phase=piece", "fileID=39")); n != 0 {
		t.Errorf("single-piece задание пишет piece-записи: %d", n)
	}
	if n := len(fetchLines(hook, "phase=completed", "fileID=39")); n != 1 {
		t.Errorf("completed-записей single-piece = %d, ожидается 1", n)
	}
}

// TestFetchJobCompletedRecord — спека «Джоба завершена»: терминальная
// запись с итоговыми bytes/pieces/elapsed, отправленными status/respLen
// и hresult CfExecute (0x0 — успех); cause на completed не пишется.
func TestFetchJobCompletedRecord(t *testing.T) {
	p, backend, _, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/done.bin"] = data
	if err := idx.Put(33, "/done.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	hook := diagHook(t)

	handleFetchData(context.Background(), p, fetchJob(33, 0, int64(len(data))))

	completed := fetchLines(hook, "FETCH_JOB", "phase=completed", "fileID=33")
	if len(completed) != 1 {
		t.Fatalf("completed-записей = %d, ожидается 1: %v", len(completed), completed)
	}
	c := completed[0]
	for _, key := range []string{
		"bytes=1048576", "pieces=1", "elapsed=", // итог чтения
		"status=0x0", "respLen=1048576", // отправленный ответ
		"hresult=0x0", // CfExecute успешен
	} {
		if !strings.Contains(c, key) {
			t.Errorf("completed-запись без %q: %s", key, c)
		}
	}
	if strings.Contains(c, "cause=") {
		t.Errorf("completed-запись несёт cause: %s", c)
	}
}

// TestFetchJobCanceledRecord — спека «Джоба прервана отменой»: отмена между
// порциями — терминальная запись phase=canceled на Warn с cause=filter-cancel,
// прогрессом на момент прерывания (bytes/pieces) и параметрами отправленного
// ответа (status/respLen, hresult).
func TestFetchJobCanceledRecord(t *testing.T) {
	p, backend, _, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20)
	backend.files["/cancel.bin"] = data
	if err := idx.Put(34, "/cancel.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	job := fetchJob(34, 0, int64(len(data)))
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				// Отмена во время первой порции: воркер увидит флаг перед
				// второй (проверка между порциями).
				job.Cancel.Store(true)
			}
		}
	}
	backend.mu.Unlock()
	hook := diagHook(t)

	handleFetchData(context.Background(), p, job)

	canceled := fetchLines(hook, "FETCH_JOB", "phase=canceled", "fileID=34")
	if len(canceled) != 1 {
		t.Fatalf("canceled-записей = %d, ожидается 1: %v", len(canceled), fetchLines(hook, "FETCH_JOB", "fileID=34"))
	}
	c := canceled[0]
	for _, key := range []string{
		"cause=filter-cancel",       // источник отмены (design.md D3)
		"bytes=8388608", "pieces=1", // прогресс: порция 1 доставлена (итерация 3б)
		"hresult=0x0",       // CfExecute успешен (fake-ответ принят)
		"status=0xc000cf1b", // отправленный CompletionStatus
		"respLen=2097152",   // отправленный Length = ТОЛЬКО остаток (I4)
	} {
		if !strings.Contains(c, key) {
			t.Errorf("canceled-запись без %q: %s", key, c)
		}
	}
}

// TestFetchJobFailedRecord — спека «Джоба упала»: ошибка чтения, отличная
// от отмены — терминальная запись phase=failed на Warn с err, прогрессом
// и параметрами ответа; идентифицированная причина (дедлайн контекста) —
// cause=deadline на failed-записи, неидентифицированная (EIO) — без cause.
func TestFetchJobFailedRecord(t *testing.T) {
	p, backend, _, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/ioerr-d.bin"] = data
	if err := idx.Put(35, "/ioerr-d.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = syscall.EIO
	}
	backend.mu.Unlock()
	hook := diagHook(t)

	handleFetchData(context.Background(), p, fetchJob(35, 0, int64(len(data))))

	failed := fetchLines(hook, "FETCH_JOB", "phase=failed", "fileID=35")
	if len(failed) != 1 {
		t.Fatalf("failed-записей = %d, ожидается 1: %v", len(failed), failed)
	}
	f := failed[0]
	for _, key := range []string{
		"err=",              // текст ошибки чтения
		"bytes=0",           // порция не завершилась
		"pieces=0",          //
		"elapsed=",          //
		"hresult=0x0",       // CfExecute успешен
		"status=0xc0000185", // EIO → STATUS_IO_DEVICE_ERROR
		"respLen=1048576",   // отправленный Length = RequiredLength
	} {
		if !strings.Contains(f, key) {
			t.Errorf("failed-запись без %q: %s", key, f)
		}
	}
	if strings.Contains(f, "cause=") {
		t.Errorf("failed-запись несёт cause при неидентифицированной причине: %s", f)
	}

	// Дедлайн контекста (задача 5.2): ошибка context.DeadlineExceeded —
	// cause=deadline на терминальной записи (design.md D3).
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.readErr = context.DeadlineExceeded
	}
	backend.mu.Unlock()
	backend.files["/deadline.bin"] = patternBytes(1 << 20)
	if err := idx.Put(45, "/deadline.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	handleFetchData(context.Background(), p, fetchJob(45, 0, int64(len(data))))
	deadline := fetchLines(hook, "FETCH_JOB", "fileID=45")
	if len(deadline) == 0 || findLine(hook, "FETCH_JOB", "fileID=45", "phase=failed", "cause=deadline") < 0 {
		t.Fatalf("нет failed-записи с cause=deadline: %v", deadline)
	}
	// Статус ответа прежний (DeadlineExceeded не маппится в отмену —
	// поведение чтения/ответа не меняется): STATUS_INTERNAL_ERROR.
	if !strings.Contains(deadline[len(deadline)-1], "status=0xc00000e5") {
		t.Errorf("failed-запись дедлайна без status=0xc00000e5: %s", deadline[len(deadline)-1])
	}
}

// TestCancelResponseRejectedRecord — спека «CfExecute отвергает ответ со
// статусом отмены» (design.md D6): на HRESULT 0x8007018e при отправке
// CANCEL-ответа — дополнительная Warn с class=cancel-response-rejected и
// параметрами отправленного ответа; существующая строка Warn :292 сохранена.
func TestCancelResponseRejectedRecord(t *testing.T) {
	p, backend, fstore, idx, _ := newFetchTestProvider(t)
	data := patternBytes(10 << 20)
	backend.files["/rej.bin"] = data
	if err := idx.Put(36, "/rej.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	// HRESULT 0x8007018e подстановкой в ошибку TransferData: реальный
	// CfExecute в юнитах невоспроизводим (design.md Testing).
	u := uint32(hresultCancelResponseRejected)
	store := &hrStore{fakeStore: fstore, err: &cfapi.HRESULTError{Call: "CfExecute", Code: cfapi.HRESULT(int32(u))}}
	p.store = store
	// Отмена ДО старта чтения (отменено в очереди): доставленных порций нет
	// (delivered=0) — ответ отмены покрывает ВЕСЬ запрошенный диапазон;
	// hrStore отвергает его HRESULT'ом 0x8007018e (design.md D6).
	job := fetchJob(36, 0, int64(len(data)))
	job.Cancel.Store(true)
	hook := diagHook(t)

	handleFetchData(context.Background(), p, job)

	rejected := fetchLines(hook, "class=cancel-response-rejected")
	if len(rejected) != 1 {
		t.Fatalf("cancel-response-rejected записей = %d, ожидается 1: %v", len(rejected), rejected)
	}
	r := rejected[0]
	for _, key := range []string{
		"FETCH_CANCEL_REJECTED", "fileID=36", "xfer=0x88", "off=0", "len=10485760",
		"cause=filter-cancel", // чтение прервано отменой (design.md D6)
		"status=0xc000cf1b",   // отправленный CompletionStatus
		"respLen=10485760",    // отправленный Length
		"hresult=0x8007018e",  // код в тексте, символьное имя — в коде
	} {
		if !strings.Contains(r, key) {
			t.Errorf("cancel-response-rejected запись без %q: %s", key, r)
		}
	}
	// Терминальная canceled-запись задания тоже на месте (hresult от
	// CfExecute); существующая строка Warn об отказе CfExecute сохранена (I2).
	if findLine(hook, "FETCH_JOB", "phase=canceled", "fileID=36", "hresult=0x8007018e") < 0 {
		t.Error("нет терминальной canceled-записи с hresult CfExecute")
	}
	if findLine(hook, "FETCH_DATA fileID=36: transfer status=0xc000cf1b") < 0 {
		t.Error("существующая строка Warn об отказе CfExecute исчезла (I2)")
	}
}

// TestFetchCancelRecord — спека «Получен CANCEL-колбэк»: при обнаружении
// отмены джобы (CANCEL_FETCH_DATA дошёл до задания) запись FETCH_CANCEL
// с fileID и xfer пишется на Debug ДО отмены джобы — раньше терминальной
// canceled-записи; NTSTATUS колбэк не несёт — ключа нет. Ровно одна на
// задание.
func TestFetchCancelRecord(t *testing.T) {
	p, _, _, _, _ := newFetchTestProvider(t)
	job := fetchJob(37, 0, 1<<20)
	job.Cancel.Store(true) // отмена в очереди: воркер обнаружит до старта
	hook := diagHook(t)

	handleFetchData(context.Background(), p, job)

	cancels := fetchLines(hook, "FETCH_CANCEL", "fileID=37", "xfer=0x89")
	if len(cancels) != 1 {
		t.Fatalf("FETCH_CANCEL записей = %d, ожидается 1: %v", len(cancels), cancels)
	}
	if strings.Contains(cancels[0], "status=") {
		t.Errorf("FETCH_CANCEL несёт статус (колбэк NTSTATUS не несёт): %s", cancels[0])
	}
	ci := findLine(hook, "FETCH_CANCEL", "fileID=37")
	ti := findLine(hook, "FETCH_JOB", "phase=canceled", "fileID=37")
	if ci < 0 || ti < 0 {
		t.Fatalf("записей нет: FETCH_CANCEL@%d canceled@%d", ci, ti)
	}
	if ci > ti {
		t.Errorf("FETCH_CANCEL@%d позже терминальной canceled@%d (должна быть до отмены джобы)", ci, ti)
	}
}

// TestRevalidateHydrateRecords — спека «Begin/end шаги гидрации revalidate»:
// на пути PIN-revalidate (revalidatePlaceholder) шаги unpin/update/repin и
// пара hydrate-begin (размер, остаток дедлайна — контекста нет, deadline=none)
// → hydrate-end (прочитано, elapsed, err) пишутся по порядку; ошибка
// гидрации — hydrate-end на Warn с err.
func TestRevalidateHydrateRecords(t *testing.T) {
	p, _, fstore, _, _ := newFetchTestProvider(t)
	entry := BackendEntry{Name: "r.bin", Inode: 44, Size: 1234}
	local := filepath.Join(p.root, "r.bin")
	hook := diagHook(t)

	if err := p.revalidatePlaceholder(entry, "/r.bin", local, true); err != nil {
		t.Fatalf("revalidatePlaceholder: %v", err)
	}

	// Порядок шагов: unpin → update → repin → hydrate-begin → hydrate-end.
	positions := make([]int, 0, 5)
	for _, step := range []string{"step=unpin", "step=update", "step=repin", "step=hydrate-begin", "step=hydrate-end"} {
		pos := findLine(hook, "REVALIDATE", "fileID=44", step)
		if pos < 0 {
			t.Fatalf("нет REVALIDATE %s: %v", step, fetchLines(hook, "REVALIDATE", "fileID=44"))
		}
		positions = append(positions, pos)
		if n := len(fetchLines(hook, "REVALIDATE", "fileID=44", step)); n != 1 {
			t.Errorf("REVALIDATE %s записей = %d, ожидается 1", step, n)
		}
	}
	for i := 1; i < len(positions); i++ {
		if positions[i-1] > positions[i] {
			t.Errorf("шаг %d позже шага %d (порядок цепочки нарушен): %v", i+1, i, positions)
		}
	}
	begin := fetchLines(hook, "REVALIDATE", "step=hydrate-begin", "fileID=44")[0]
	if !strings.Contains(begin, "size=1234") || !strings.Contains(begin, "deadline=none") {
		t.Errorf("hydrate-begin без size/deadline: %s", begin)
	}
	end := fetchLines(hook, "REVALIDATE", "step=hydrate-end", "fileID=44")[0]
	for _, key := range []string{"size=1234", "read=1234", "elapsed="} {
		if !strings.Contains(end, key) {
			t.Errorf("hydrate-end без %q: %s", key, end)
		}
	}

	// Ошибка гидрации (Warn при ошибке): hydrate-end с err, обновление
	// не отменяется — прежняя Warn-ветка «update kept» на месте.
	fstore.mu.Lock()
	fstore.hydrateErrs = map[string]error{local: errFake("fake: hydrate failed")}
	fstore.mu.Unlock()
	if err := p.revalidatePlaceholder(entry, "/r.bin", local, true); err != nil {
		t.Fatalf("revalidatePlaceholder с ошибкой гидрации: %v", err)
	}
	endErr := fetchLines(hook, "REVALIDATE", "step=hydrate-end", "fileID=44", "err=fake: hydrate failed")
	if len(endErr) != 1 {
		t.Fatalf("hydrate-end с err записей = %d, ожидается 1: %v", len(endErr), endErr)
	}
	if strings.Contains(endErr[0], "read=1234") {
		t.Errorf("hydrate-end с ошибкой несёт read=1234: %s", endErr[0])
	}
	if findLine(hook, "revalidate: pinned re-hydration failed (update kept)") < 0 {
		t.Error("прежняя Warn-ветка ошибки гидрации исчезла (I2)")
	}
}

// --- Порционная доставка сессионных джобов (change ---
// --- add-explicit-self-hydration, дизайн C4, задача T4).          ---

// sessionDeliveryScenario — джоба сессии по файлу /session.bin: данные
// backend, индекс (fileID — inode), сессия [0, end) на fileKey (end 0 —
// сессия не открывается).
func sessionDeliveryScenario(t *testing.T, p *Provider, backend *fakeFetchBackend, idx *Index, data []byte, fileID uint64, fileKey int64, end int64) *hydrationSession {
	t.Helper()
	backend.files["/session.bin"] = data
	if err := idx.Put(fileID, "/session.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	if end <= 0 {
		return nil
	}
	return p.hydration.add(fileKey, 0, end, hydrationBlock)
}

// transferSummary — суммарные байты успешных ответов и число вызовов
// TransferData (диагностика отказов).
func transferSummary(calls []transferCall) (successBytes int64, n int) {
	for _, c := range calls {
		if c.status == cfapi.StatusSuccess {
			successBytes += c.length
		}
		n++
	}
	return successBytes, n
}

// TestSessionDeliveryPortions — спека «Джоба 32 МиБ»: сессионная джоба
// покрывает 32 МиБ при P = 8 МиБ — четыре TRANSFER_DATA вызова с длинами
// 8 МиБ на смежных offset, данные байт-в-байт; суммарно доставлена вся
// джоба (respLen терминальной записи — суммарно доставленное).
func TestSessionDeliveryPortions(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(int(32 << 20)) // 32 МиБ = 4 порции P=8 МиБ
	const fileKey = int64(8100)
	sess := sessionDeliveryScenario(t, p, backend, idx, data, 81, fileKey, int64(len(data)))

	handleFetchData(context.Background(), p, widenJob(81, fileKey, 0, int64(len(data))))

	calls := store.transferCalls()
	if len(calls) != 4 {
		t.Fatalf("TRANSFER_DATA вызовов = %d, ожидается 4 (32 МиБ / P=8 МиБ)", len(calls))
	}
	for i, c := range calls {
		wantOff := int64(i) * hydrationPortion
		if c.status != cfapi.StatusSuccess || c.offset != wantOff || c.length != hydrationPortion {
			t.Errorf("порция %d: status=%#x off=%d len=%d, ожидается success %d+%d", i, uint32(c.status), c.offset, c.length, wantOff, hydrationPortion)
			continue
		}
		if !bytes.Equal(c.data, data[wantOff:wantOff+hydrationPortion]) {
			t.Errorf("порция %d: данные не совпали с backend", i)
		}
	}
	if got, _ := transferSummary(calls); got != int64(len(data)) {
		t.Errorf("доставлено %d байт, ожидается %d (без пропусков)", got, len(data))
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер порции не возвращён в пул: Busy = %d", p.bufs.Busy())
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("крупная сессионная джоба получила RESTART: %d", n)
	}
	p.hydration.remove(fileKey, sess)
}

// TestSessionDeliverySmallJobMonolith — спека «Малая сессионная джоба»:
// сессионная джоба с Length ≤ P доставляется одним TRANSFER_DATA вызовом.
func TestSessionDeliverySmallJobMonolith(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	const fileKey = int64(8101)
	sess := sessionDeliveryScenario(t, p, backend, idx, data, 81, fileKey, int64(len(data)))

	handleFetchData(context.Background(), p, widenJob(81, fileKey, 0, int64(len(data))))

	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("TRANSFER_DATA вызовов = %d, ожидается 1 (монолит малой джобы)", len(calls))
	}
	if c := calls[0]; c.status != cfapi.StatusSuccess || c.offset != 0 || c.length != int64(len(data)) || !bytes.Equal(c.data, data) {
		t.Errorf("монолит: status=%#x off=%d len=%d", uint32(c.status), c.offset, c.length)
	}
	p.hydration.remove(fileKey, sess)
}

// TestSessionDeliveryForeignPortioned — спека «Foreign джоба» (в ред.
// итерации 3б): джоба вне активных сессий явной гидратации крупнее P
// доставляется ПОРЦИЯМИ (как несессионная вообще; сессионный путь не
// затронут) — 32 МиБ = 4 порции ≤ P смежными TransferData без финала.
func TestSessionDeliveryForeignPortioned(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(int(32 << 20))
	sessionDeliveryScenario(t, p, backend, idx, data, 81, 8199, 0) // файл с сессией по ДРУГОМУ ключу
	// Джоба без FileKey (вне реестра сессий) по тому же файлу.
	job := fetchJob(81, 0, int64(len(data)))

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 4 {
		t.Fatalf("TRANSFER_DATA вызовов = %d, ожидается 4 (32 МиБ / порция 8 МиБ)", len(calls))
	}
	off := int64(0)
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || c.offset != off || c.length > hydrationPortion || !bytes.Equal(c.data, data[off:off+c.length]) {
			t.Errorf("foreign порция %d: status=%#x off=%d (ожидается %d) len=%d", i, uint32(c.status), c.offset, off, c.length)
		}
		off += c.length
	}
	if off != int64(len(data)) {
		t.Errorf("сумма порций = %d, ожидается %d", off, len(data))
	}
}

// TestSessionDeliveryCancel — спека «Отмена между порциями»: CANCEL между
// порциями — дальнейших TRANSFER_DATA нет; доставленное сохраняется,
// терминальный ответ со статусом отмены покрывает ТОЛЬКО остаток (I4).
func TestSessionDeliveryCancel(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(int(32 << 20))
	const fileKey = int64(8102)
	sess := sessionDeliveryScenario(t, p, backend, idx, data, 81, fileKey, int64(len(data)))
	job := widenJob(81, fileKey, 0, int64(len(data)))
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				// Отмена во время первой порции: порция доводится до конца,
				// доставляется — следующей доставки нет (проверка между
				// порциями).
				job.Cancel.Store(true)
			}
		}
	}
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 2 {
		t.Fatalf("TRANSFER_DATA вызовов = %d (%+v), ожидается 2: порция 8 МиБ + остаток отмены", len(calls), calls)
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != hydrationPortion {
		t.Errorf("порция: status=%#x off=%d len=%d, ожидается success 0+8МиБ", uint32(calls[0].status), calls[0].offset, calls[0].length)
	}
	last := calls[1]
	if last.status != cfapi.StatusCloudFileRequestCanceled {
		t.Errorf("терминальный статус = %#x, ожидается REQUEST_CANCELED", uint32(last.status))
	}
	if last.offset != hydrationPortion || last.length != int64(len(data))-hydrationPortion {
		t.Errorf("остаток отмены: off=%d len=%d, ожидается %d+%d (только остаток, I4)", last.offset, last.length, hydrationPortion, int64(len(data))-hydrationPortion)
	}
	if len(last.data) != 0 {
		t.Errorf("остаток отмены несёт данные: %d байт", len(last.data))
	}
	if p.bufs.Busy() != 0 {
		t.Errorf("буфер порции не возвращён: Busy = %d", p.bufs.Busy())
	}
	p.hydration.remove(fileKey, sess)
}

// TestSessionDeliveryShortRead — спека «Короткое чтение backend»: backend
// вернул меньше байт, чем диапазон джобы — джоба завершается ошибкой
// (END_OF_FILE), ни один TRANSFER_DATA не несёт байты за пределами
// доступных данных (частичная порция не доставляется), отказ покрывает
// только остаток.
func TestSessionDeliveryShortRead(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const total = int64(32) << 20
	avail := patternBytes(int(10 << 20)) // данных только 10 МиБ из 32
	const fileKey = int64(8103)
	sess := sessionDeliveryScenario(t, p, backend, idx, avail, 81, fileKey, total)

	handleFetchData(context.Background(), p, widenJob(81, fileKey, 0, total))

	var success []transferCall
	var term transferCall
	for _, c := range store.transferCalls() {
		if c.status == cfapi.StatusSuccess {
			success = append(success, c)
		} else {
			term = c
		}
	}
	// Доставлена только полная первая порция (8 МиБ реальных данных).
	if len(success) != 1 || success[0].offset != 0 || success[0].length != hydrationPortion || !bytes.Equal(success[0].data, avail[:hydrationPortion]) {
		t.Fatalf("успешных порций %d (%+v), ожидается одна 8 МиБ с реальными данными", len(success), success)
	}
	if term.status != cfapi.StatusEndOfFile {
		t.Errorf("терминальный статус = %#x, ожидается END_OF_FILE", uint32(term.status))
	}
	if term.offset != hydrationPortion || term.length != total-hydrationPortion {
		t.Errorf("остаток отказа: off=%d len=%d, ожидается %d+%d (только остаток, I4)", term.offset, term.length, hydrationPortion, total-hydrationPortion)
	}
	// Ни один ответ не несёт байты за пределами доступных 10 МиБ.
	for _, c := range store.transferCalls() {
		if c.length > 0 && len(c.data) > 0 {
			if c.offset+int64(len(c.data)) > int64(len(avail)) {
				t.Errorf("ответ [%d,%d) уходит за пределы доступных данных %d", c.offset, c.offset+int64(len(c.data)), len(avail))
			}
		}
	}
	p.hydration.remove(fileKey, sess)
}

// TestFetchRestartRejectedText — чистая сборка Warn-записи
// FETCH_RESTART_REJECTED (change fix-cfapi-hydration-restart-rejected):
// HRESULT отказа с ключом hresult= (известный код — %#x, ошибка без
// HRESULT — na); параметры джобы и запрошенный блок — всегда.
func TestFetchRestartRejectedText(t *testing.T) {
	job := fetchJob(31, 4096, 4096)
	for _, tc := range []struct {
		name    string
		block   int64
		hresult uint32
		hrKnown bool
		want    string
	}{
		{
			name:    "hresult известен",
			block:   hydrationBlock,
			hresult: 0x8007017c,
			hrKnown: true,
			want:    "FETCH_RESTART_REJECTED fileID=31 xfer=0x83 off=4096 len=4096 block=33554432 hresult=0x8007017c",
		},
		{
			name:    "ошибка без HRESULT — na",
			block:   4096,
			hresult: 0,
			hrKnown: false,
			want:    "FETCH_RESTART_REJECTED fileID=31 xfer=0x83 off=4096 len=4096 block=4096 hresult=na",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fetchRestartRejectedText(job, tc.block, tc.hresult, tc.hrKnown); got != tc.want {
				t.Errorf("fetchRestartRejectedText =\n%s\nожидается\n%s", got, tc.want)
			}
		})
	}
}
