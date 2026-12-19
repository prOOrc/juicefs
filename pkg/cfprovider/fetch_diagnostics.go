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

// Диагностика fetch-пути (change add-fetch-diagnostics, design.md D1–D7):
// однострочные key=value-записи FETCH_JOB / FETCH_CANCEL / REVALIDATE —
// только наблюдаемость, поведение чтения/ответа не меняется (инвариант I1).
// Тексты записей — чистые функции (тесты сверяют текст без захвата лога);
// эмит — logFetchJob/logRevalidate с проверкой уровня до форматирования
// (design.md Risks: стоимость логирования на read-пути ничтожна).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// hresultCancelResponseRejected — HRESULT 0x8007018e, которым CfExecute
// отвергает ответ со статусом отмены (design.md D6, задача 3.2). Декод
// certutil (14.12): Win32 398 «The cloud operation was canceled by user» —
// диапазон ERROR_CLOUD_FILE_* (cldflt-специфика; прежнее неверное имя
// POSSIBLE_DEADLOCK снято). В тексте записи — только код, символьное имя —
// здесь.
const hresultCancelResponseRejected uint32 = 0x8007018e

// fetchDiag — счётчики и признак отмены одного fetch-задания (design.md
// D1/D2: «счётчики на job»; в pkg/cfapi.FetchDataJob поле добавить нельзя
// — diag живёт рядом, создаётся в handleFetchData и передаётся в
// readFetch). bytes/pieces/lastPiece/readErr пишет только горутина
// воркера; cancel/watchdog — атомарные (писатели: воркер и таймер
// watchdog'а).
type fetchDiag struct {
	start     time.Time   // старт обслуживания задания (монотонные часы, D8)
	lastPiece time.Time   // старт последней порции (pieceMs)
	bytes     int64       // прочитано на текущий момент
	pieces    int         // завершённых порций
	cancel    atomic.Bool // CANCEL_FETCH_DATA дошёл до джобы (filter-cancel)
	watchdog  atomic.Bool // fetch-watchdog сработал до терминала
	readErr   error       // ошибка чтения/открытия/резолва (failed/deadline/shutdown)
	// missing — доказанное отсутствие объекта (change
	// fix-cfapi-fetch-fail-fast, design.md D5): ошибка Pread или ReadCause
	// файла, удовлетворяющая utils.ErrObjectNotFound; пишется только
	// горутиной воркера.
	missing error
	// broken — метка «битый» файла задания (design.md D6): мгновенный отказ
	// по реестру; заполняется fetchBroken до read-фазы.
	broken *BrokenMark
	// fsPath — fs-путь файла (openFetchFile при успехе): Path метки.
	fsPath string
	// quietTerminal — терминальная FETCH_JOB мгновенного отказа без чтения
	// (design.md D10): на Debug, если окно Warn этого inode ещё не истекло.
	quietTerminal bool
	// yielded — уступка полосы (change add-fetch-priority-lanes, задача
	// 2.2): readFetchPortioned остановился до ответа ядру по решению
	// планировщика; пишет только горутина воркера.
	yielded bool
}

// fetchXferOf — transfer key задания для записей (design.md D1):
// hex при ненулевом ключе, na — задание ключа не несёт.
func fetchXferOf(tk cfapi.TransferKey) string {
	if tk == 0 {
		return "na"
	}
	return "0x" + strconv.FormatInt(int64(tk), 16)
}

// fetchInitiatorOf — чистый классификатор инициатора задания (design.md
// D4, задача 1.4): self — подключение колбэка совпало с СВОИМ (own);
// foreign — чужое; unknown — колбэк не раскрыл источник. Поле-источник в
// задании одно — ConnectionKey (ProcessInfo thunk'и не маршаллят, см.
// initiatorOf), поэтому unknown — только при пустом ConnectionKey.
func fetchInitiatorOf(conn, own cfapi.ConnectionKey) string {
	if conn == (cfapi.ConnectionKey{}) {
		return "unknown"
	}
	if conn == own {
		return "self"
	}
	return "foreign"
}

// fetchExplicitOf — чистый предикат явной гидратации задания: флаг
// CallbackFetchDataFlagExplicitHydration колбэка (change
// fix-cfapi-hydration-restart-rejected, итерация 2): такие джобы не создают
// сессию-на-лету и не обслуживаются ею (fetch.go, hydration.go).
func fetchExplicitOf(job *cfapi.FetchDataJob) bool {
	return job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0
}

// fetchCauseOf — причина отмены для терминальной записи (design.md D3):
// filter-cancel — CANCEL-колбэк дошёл до джобы; deadline/shutdown — из
// ошибки контекста джобы на терминальной записи (истёк дедлайн / отменён
// ctx serve: mctx readFetch — потомок ctx воркера, его отмена = остановка
// движка); watchdog — сторожевой таймер сработал до терминала (warn-only:
// корреляция «задание уже было помечено сторожем», не прерывание);
// other — источник не идентифицирован.
func fetchCauseOf(diag *fetchDiag) string {
	if diag.cancel.Load() {
		return "filter-cancel"
	}
	if diag.readErr != nil {
		if errors.Is(diag.readErr, context.DeadlineExceeded) {
			return "deadline"
		}
		if errors.Is(diag.readErr, context.Canceled) {
			return "shutdown"
		}
	}
	if diag.watchdog.Load() {
		return "watchdog"
	}
	// change fix-cfapi-fetch-fail-fast (design.md D10): отказ по метке и
	// терминал обнаружения получают cause=broken; причина watchdog
	// оставленной джобы сохраняется (проверка выше).
	if diag.broken != nil || diag.missing != nil {
		return "broken"
	}
	return "other"
}

// fetchTerminalPhaseOf — терминальная фаза FETCH_JOB по статусу
// отправленного ответа: успех — completed, отмена — canceled, прочий
// отказ — failed.
func fetchTerminalPhaseOf(status cfapi.NTStatus) string {
	switch status {
	case cfapi.StatusSuccess:
		return "completed"
	case cfapi.StatusCloudFileRequestCanceled:
		return "canceled"
	default:
		return "failed"
	}
}

// fetchTerm — терминальные поля записи (design.md D1): отправленный ответ
// и исход CfExecute.
type fetchTerm struct {
	status  cfapi.NTStatus // отправленный CompletionStatus
	respLen int64          // отправленный Length (на отказе — RequiredLength)
	hresult uint32         // HRESULT CfExecute (0 — успех)
	hrFail  bool           // CfExecute завершился с ошибкой
	errText string         // err=<...> — ошибка чтения (отличная от отмены)
}

// hresultOfErr — HRESULT из ошибки CfExecute (*cfapi.HRESULTError).
func hresultOfErr(err error) (uint32, bool) {
	var hr *cfapi.HRESULTError
	if errors.As(err, &hr) {
		return uint32(hr.Code), true
	}
	return 0, false
}

// fetchJobText — чистая сборка текста FETCH_JOB (design.md D1): одна
// grep-абельная key=value-строка, ключи в порядке контракта D1. now —
// точка форматирования (elapsed/pieceMs — по монотонным часам, D8).
// session — принадлежность джобы активной сессии явной гидратации (change
// add-explicit-self-hydration, C7: on|off|na — fetchSessionStateOf);
// explicit — флаг CallbackFetchDataFlagExplicitHydration колбэка (change
// add-explicit-hydration-high, задача 1.4: 0|1 — отладка полосы на стенде,
// новый маркер [progress] не вводится); term — только на терминальных
// фазах; cause — на canceled всегда, на failed — если идентифицирован
// (не other).
func fetchJobText(job *cfapi.FetchDataJob, initiator, session, phase string, diag *fetchDiag, inflight int64, now time.Time, term *fetchTerm) string {
	explicit := 0
	if job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0 {
		explicit = 1
	}
	var b strings.Builder
	fmt.Fprintf(&b, "FETCH_JOB fileID=%d xfer=%s off=%d len=%d initiator=%s session=%s explicit=%d inflight=%d phase=%s bytes=%d pieces=%d elapsed=%dms",
		job.FileID, fetchXferOf(job.TransferKey), job.RequiredOffset, job.RequiredLength,
		initiator, session, explicit, inflight, phase, diag.bytes, diag.pieces, now.Sub(diag.start).Milliseconds())
	if phase == "piece" {
		fmt.Fprintf(&b, " pieceMs=%d", now.Sub(diag.lastPiece).Milliseconds())
	}
	if term != nil {
		cause := fetchCauseOf(diag)
		if phase == "canceled" || (phase == "failed" && cause != "other") {
			fmt.Fprintf(&b, " cause=%s", cause)
		}
		fmt.Fprintf(&b, " status=%#x respLen=%d hresult=%#x", uint32(term.status), term.respLen, term.hresult)
		if term.errText != "" {
			fmt.Fprintf(&b, " err=%s", term.errText)
		}
	}
	return b.String()
}

// logFetchJob — эмит FETCH_JOB-записи (design.md D5): started/piece/
// completed/restarted — Debug (с проверкой уровня до форматирования);
// canceled/failed и неудачный HRESULT CfExecute — Warn. Исключение (change
// fix-cfapi-fetch-fail-fast, design.md D10): терминальная запись мгновенного
// отказа по метке (diag.quietTerminal) — на Debug, если окно Warn этого
// inode ещё не истекло.
func (p *Provider) logFetchJob(job *cfapi.FetchDataJob, phase string, diag *fetchDiag, term *fetchTerm, now time.Time) {
	warn := (phase == "canceled" || phase == "failed" || (term != nil && term.hrFail)) && !diag.quietTerminal
	if !warn && !logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}
	// session= — сессия, обслуживающая джобу (change add-explicit-self-
	// hydration, C7; итерация 2 fix-cfapi-hydration-restart-rejected — по
	// роду джобы: явная джоба считается только на сессии osStore.Hydrate):
	// реестр опрашивается на каждой FETCH_JOB-записи — стенд-гейт T8.3
	// отличает сессионные джобы.
	text := fetchJobText(job, fetchInitiatorOf(job.ConnectionKey, p.ownConnKey), fetchSessionStateOf(p.hydration, job.FileKey, job.RequiredOffset, fetchExplicitOf(job)), phase, diag, p.fetchInflight.Load(), now, term)
	if warn {
		logger.Warnf("%s", text)
	} else {
		logger.Debugf("%s", text)
	}
}

// fetchRestartText — чистая сборка FETCH_RESTART (change
// add-explicit-self-hydration, C2): мелкий fetch активной сессии отвечен
// RESTART_HYDRATION — файл, диапазон, запрошенный платформе блок и счётчик
// бюджета. Запись дополнительная: FETCH_JOB-формат не меняется.
func fetchRestartText(job *cfapi.FetchDataJob, block int64, restarts, budget int) string {
	return fmt.Sprintf("FETCH_RESTART fileID=%d xfer=%s off=%d len=%d block=%d restarts=%d budget=%d",
		job.FileID, fetchXferOf(job.TransferKey), job.RequiredOffset, job.RequiredLength, block, restarts, budget)
}

// fetchRestartRejectedText — чистая сборка Warn-записи FETCH_RESTART_REJECTED
// (change fix-cfapi-hydration-restart-rejected): RESTART_HYDRATION отвергнут
// платформой, джоба обслуживается данными. block — запрошенный платформе
// блок; hresult — код HRESULT отказа (hrKnown=false — ошибка без HRESULT:
// na). Запись дополнительная: форматы FETCH_JOB и FETCH_RESTART не меняются.
func fetchRestartRejectedText(job *cfapi.FetchDataJob, block int64, hresult uint32, hrKnown bool) string {
	hr := "na"
	if hrKnown {
		hr = fmt.Sprintf("%#x", hresult)
	}
	return fmt.Sprintf("FETCH_RESTART_REJECTED fileID=%d xfer=%s off=%d len=%d block=%d hresult=%s",
		job.FileID, fetchXferOf(job.TransferKey), job.RequiredOffset, job.RequiredLength, block, hr)
}

// fetchCancelText — чистая сборка текста FETCH_CANCEL (spec, задача 2.2):
// fileID и xfer задания. NTSTATUS в колбэке не несётся (CancelFetchDataJob
// содержит только ключи/флаги/диапазон — cancel-флаги классифицирует
// диспетчер), ключ опускается.
func fetchCancelText(job *cfapi.FetchDataJob) string {
	return fmt.Sprintf("FETCH_CANCEL fileID=%d xfer=%s", job.FileID, fetchXferOf(job.TransferKey))
}

// fetchCancelRejectedText — чистая сборка Warn-записи class=
// cancel-response-rejected (design.md D6, задача 3.1): чтение было
// прервано отменой, CfExecute отверг CANCEL-статус ответа — параметры
// отправленного ответа.
func fetchCancelRejectedText(job *cfapi.FetchDataJob, cause string, term *fetchTerm) string {
	return fmt.Sprintf("FETCH_CANCEL_REJECTED fileID=%d xfer=%s off=%d len=%d cause=%s class=cancel-response-rejected status=%#x respLen=%d hresult=%#x",
		job.FileID, fetchXferOf(job.TransferKey), job.RequiredOffset, job.RequiredLength,
		cause, uint32(term.status), term.respLen, term.hresult)
}

// --- FETCH_BROKEN (change fix-cfapi-fetch-fail-fast, design.md D10) ---

// fetchBrokenMarkedText — Warn-запись постановки метки «битый» (ровно один
// раз на inode — при первой постановке).
func fetchBrokenMarkedText(job *cfapi.FetchDataJob, m BrokenMark) string {
	return fmt.Sprintf("FETCH_BROKEN fileID=%d path=%s: data object missing (reason=%s detail=%q): placeholder marked broken",
		job.FileID, m.Path, m.Reason, m.Detail)
}

// fetchBrokenRefusedText — запись мгновенного отказа по метке: Warn в окне
// brokenRefusalLogInterval на inode, прочие — Debug.
func fetchBrokenRefusedText(job *cfapi.FetchDataJob, m BrokenMark) string {
	return fmt.Sprintf("FETCH_BROKEN fileID=%d path=%s: instant refusal (since=%s reason=%s)",
		job.FileID, m.Path, m.Since.UTC().Format(time.RFC3339), m.Reason)
}

// truncateRunes — усечение по рунам до limit с «…» на конце.
func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}

// revalidateText — чистая сборка текста REVALIDATE (design.md D7): шаги
// PIN-revalidate гидрации. deadline — остаток дедлайна контекста (none —
// контекста на пути нет); read/elapsed — hydrate-end; err — отказ шага.
func revalidateText(fileID uint64, step string, size int64, hasDeadline bool, remaining time.Duration, read int64, elapsedMs int64, errText string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "REVALIDATE fileID=%d step=%s size=%d", fileID, step, size)
	if step == "hydrate-begin" || step == "hydrate-end" {
		if hasDeadline {
			if remaining < 0 {
				remaining = 0
			}
			fmt.Fprintf(&b, " deadline=%dms", remaining.Milliseconds())
		} else {
			b.WriteString(" deadline=none")
		}
	}
	if step == "hydrate-end" {
		fmt.Fprintf(&b, " read=%d elapsed=%dms", read, elapsedMs)
	}
	if errText != "" {
		fmt.Fprintf(&b, " err=%s", errText)
	}
	return b.String()
}

// logRevalidate — эмит REVALIDATE-записи (design.md D7): Debug;
// hydrate-end с ошибкой — Warn.
func logRevalidate(fileID uint64, step string, size int64, hasDeadline bool, remaining time.Duration, read int64, elapsedMs int64, errText string) {
	if errText == "" && !logger.IsLevelEnabled(logrus.DebugLevel) {
		return
	}
	text := revalidateText(fileID, step, size, hasDeadline, remaining, read, elapsedMs, errText)
	if errText != "" && step == "hydrate-end" {
		logger.Warnf("%s", text)
	} else {
		logger.Debugf("%s", text)
	}
}

// logRevalidateStep — REVALIDATE-запись шага unpin/update/repin
// (err — отказ шага, design.md D7).
func logRevalidateStep(fileID uint64, step string, size int64, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	logRevalidate(fileID, step, size, false, 0, 0, 0, errText)
}

// logRevalidateHydrateBegin — REVALIDATE step=hydrate-begin: размер и
// остаток дедлайна контекста (hasDeadline=false — контекста нет).
func logRevalidateHydrateBegin(fileID uint64, size int64, hasDeadline bool, remaining time.Duration) {
	logRevalidate(fileID, "hydrate-begin", size, hasDeadline, remaining, 0, 0, "")
}

// logRevalidateHydrateEnd — REVALIDATE step=hydrate-end: прочитано,
// elapsed, err (Warn при ошибке).
func logRevalidateHydrateEnd(fileID uint64, size int64, hasDeadline bool, remaining time.Duration, read int64, elapsed time.Duration, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	logRevalidate(fileID, "hydrate-end", size, hasDeadline, remaining, read, elapsed.Milliseconds(), errText)
}

// --- FETCH_AGG (change add-fetch-aggregator, design.md D9): полные записи ---
// --- только на редкие события; buffer-hit — счётчики + сводка ≤ 1/5 c.    ---

// fetchAggWindowOpenText — чистая сборка записи открытия окна (якорь или
// read-ahead вперёд, ra=): файл, якорь, размер, признак RA-окна.
func fetchAggWindowOpenText(fileID uint64, off, size int64, ra bool) string {
	return fmt.Sprintf("FETCH_AGG fileID=%d event=window-open off=%d size=%d ra=%t", fileID, off, size, ra)
}

// fetchAggReadAheadStartedText — чистая сборка записи старта фон-заполнения
// файла (intent подтверждён): файл и позиция курсора.
func fetchAggReadAheadStartedText(fileID uint64, off int64) string {
	return fmt.Sprintf("FETCH_AGG fileID=%d event=read-ahead-started off=%d", fileID, off)
}

// fetchAggEvictText — чистая сборка записи вытеснения файла по глобальному
// лимиту окон: причина и число освобождённых окон.
func fetchAggEvictText(fileID uint64, reason string, windows int) string {
	return fmt.Sprintf("FETCH_AGG fileID=%d event=evict reason=%s windows=%d", fileID, reason, windows)
}

// fetchAggFillErrorText — чистая сборка записи ошибки фон-заполнения (Warn):
// файл, offset порции, текст ошибки.
func fetchAggFillErrorText(fileID uint64, off int64, errText string) string {
	return fmt.Sprintf("FETCH_AGG fileID=%d event=fill-error off=%d err=%s", fileID, off, errText)
}

// fetchAggResetText — чистая сборка записи сброса состояния файла: причина
// (session/cancel/file-change/dehydrate/ttl/shutdown) и число освобождённых
// окон.
func fetchAggResetText(fileID uint64, reason string, windows int) string {
	return fmt.Sprintf("FETCH_AGG fileID=%d event=reset reason=%s windows=%d", fileID, reason, windows)
}

// fetchAggStreamRewindText — чистая сборка записи переноса потока файла (change
// fix-cfapi-readahead-stale-stream, design.md D7): файл, причина, прежний и
// новый курсор, число выведенных из оборота окон впереди.
func fetchAggStreamRewindText(fileID uint64, reason string, from, to int64, windows int) string {
	return fmt.Sprintf("FETCH_AGG fileID=%d event=stream-rewind reason=%s from=%d to=%d windows=%d", fileID, reason, from, to, windows)
}

// fetchAggSummaryText — чистая сборка FETCH_AGG_SUMMARY (из sweep, ≤ 1/5 c,
// design.md D9): счётчики попаданий/продлений/промахов/фона/вытеснений,
// first-touch и переносов потока, живые окна/файлы.
func fetchAggSummaryText(st aggStats, windows, files int) string {
	return fmt.Sprintf("FETCH_AGG_SUMMARY hits=%d hitBytes=%d opens=%d extends=%d misses=%d syncBytes=%d fillBytes=%d fillErrs=%d evictions=%d windows=%d files=%d firstTouch=%d rewinds=%d",
		st.Hits, st.HitBytes, st.Opens, st.Extends, st.Misses, st.SyncReadBytes, st.FillBytes, st.FillErrors, st.Evictions, windows, files, st.FirstTouches, st.Rewinds)
}
