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

// Пул гидратации (design.md D7, задачи 3.1–3.5): воркеры разбирают очередь
// FETCH_DATA диспетчера, разрешают inode в путь (индекс → ResolveIno, U12),
// читают данные через fetchBackend (минимальная поверхность pkg/fs —
// fs.Open/Pread порциями не больше fetchBlock, 4 MiB) и завершают каждое
// задание РОВНО ОДНИМ CfExecute(TRANSFER_DATA) — с данными или с кодом
// отказа (инвариант design.md). CANCEL_FETCH_DATA ставит флаг job.Cancel
// (реестр всех заданий передачи в диспетчере; адрес — RequestKey либо
// равный обязательный диапазон, change fix-cfapi-cancel-key-aliasing);
// воркер проверяет флаг между порциями и отвечает статусом отмены; буфер
// возвращается в пул defer'ом. Переполнение очереди (U13): отброшенное
// задание попадает в канал переполнения диспетчера, отдельная горутина
// отвечает на него StatusCloudFileRequestCanceled — из воркера, не из
// thunk'а (thunk без I/O).
//
// Замер M2 (design.md D11, задача 3.5): длительность и байты каждого
// задания логируются Debugf; число воркеров — конфиг (WithFetchWorkers /
// --hydration-workers), ёмкость очереди — QueueOptions.FetchData.
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
)

// fetchBlock — порция чтения backend (design.md D7: «порциями не больше
// 4 MiB»; проверка отмены — между порциями; проба U4 — выравнивание и
// размер буфера TRANSFER_DATA).
const fetchBlock = 4 << 20

// fetchProbeTimeout — верхняя граница асинхронной FETCH-пробы (change
// cfapi-delete-fetch-terminal, задача 2.1): ограничивает backendEntryStat
// (List backend) в горутине пробы. cfapi/Lstat-вызовы ctx не принимают —
// на патологическом пути горутина может зависнуть в syscall до его
// разблокировки; это принятый компромисс: проба вне воркер-пула, слоты
// воркеров не исчерпывает, ответ фильтру уже передан.
const fetchProbeTimeout = 30 * time.Second

// fetchProbeSkipGrace — срок ожидания затишья файла перед пропуском пробы
// (change add-fetch-worker-release-antihang, design.md D9 с фактурной
// поправкой): живая гидратация файла держится ДЛЯЩИМСЯ занятием (застрявшая
// или секундная джоба) — проба за grace не дожидается и пропускается без
// открытия файла; быстрые последовательные джобы того же файла освобождают
// счётчик за микросекунды — проба выполняется (последняя джоба серии всегда
// пробует, инвариант «пропуск пробы теряет регистрацию needsResize» не
// срабатывает на обычном трафике).
const fetchProbeSkipGrace = 50 * time.Millisecond

// fetchFile — открытый для чтения файл: минимальная поверхность *fs.File,
// нужная гидрации. Реальная реализация — *fs.File (fs.FileSystem.Open
// с flags=0, как в cmd/clouddrive.go cloudDriveHash); подменная — в тестах.
type fetchFile interface {
	// Pread читает len(b) байт с offset; err — io.EOF при чтении за концом
	// файла, syscall.Errno — ошибка слоя fs/meta.
	Pread(ctx meta.Context, b []byte, off int64) (int, error)
	// Close закрывает файл (снятие read-хендла; вызывается defer'ом).
	Close(ctx meta.Context) syscall.Errno
}

// fetchBackend — источник данных гидрации: минимальная поверхность
// fs.FileSystem, нужная чтению. Реальная реализация — fsFetchBackend;
// подменная — в тестах (инвариант «Движок проверяется без CfAPI»).
type fetchBackend interface {
	// Open открывает путь (стиль fs: "/", "/a/b") для чтения.
	Open(ctx meta.Context, path string) (fetchFile, syscall.Errno)
}

// fsFetchBackend — fetchBackend на fs.FileSystem этапа 2 (WithData).
type fsFetchBackend struct {
	fsys *fs.FileSystem
}

func (b fsFetchBackend) Open(ctx meta.Context, path string) (fetchFile, syscall.Errno) {
	// flags != 0 обязателен: fs.open с нулевыми флагами пропускает meta-Open,
	// и на зашифрованном томе Open-ответ не доставляет FEK — чтение AGDF-блоков
	// падает EIO (живой кейс 27.11 facility-маунта: FETCH читал файлы без FEK).
	// MODE_MASK_R без W — fs.open открывает O_RDONLY и выполняет meta-Open.
	return b.fsys.Open(ctx, path, vfs.MODE_MASK_R)
}

// startFetchPool запускает пул гидратации: p.fetchWorkers воркеров очереди
// FETCH_DATA и одну горутину ответов на переполнение (U13). С включёнными
// полосами (change add-fetch-priority-lanes, спека «Полосы ДОЛЖНЫ
// включаться явно») между очередью и воркерами ставится планировщик
// fetchLanes: фидер принимает джобы (nextIngress) и admit'ит их в полосы,
// воркеры разбирают полосы acquire'ем; горутины фидера, run-цикла и
// воркеров — в той же группе ожидания, что legacy-воркеры. Без полос —
// прежний FIFO (воркеры сами читают очередь). Вызывается из Start при
// подключённом data path; в logging/fallback-режиме (dispatch — заглушка
// этапа 1, очередей нет) пул не запускается — служба всегда работает с
// реальным диспетчером.
func (p *Provider) startFetchPool(ctx context.Context) {
	d, ok := p.dispatch.(*cfapi.Dispatcher)
	if !ok {
		// Заглушка-логгер этапа 1 очередей не имеет — гидрации нет (тесты
		// и stage-1 режим; serve всегда передаёт *cfapi.Dispatcher).
		return
	}
	// Снимок канала остановки на жизнь пула (паттерн walk/runPopulation):
	// Stop закрывает канал и зануляет p.stop под stopMu — захваченный
	// закрытый канал читаем навсегда, select не зависает.
	stop := p.stopChan()
	if stop == nil {
		return
	}
	logger.Debugf("hydration pool started: workers=%d queue=%d block=%d", p.fetchWorkers, d.QueueCapacity().FetchData, fetchBlock)
	// Эффективные сторожевые интервалы при старте (change
	// add-fetch-watchdog-timeout, design.md D6; change
	// add-fetch-worker-release-antihang, задача 2.2): подстроки для grep —
	// «fetch watchdog timeout» (сохранена дословно) и «fetch first byte
	// timeout»; токены fetch-watchdog/fetch-first-byte строки НЕ содержат
	// (не мешать счёту предупреждений watchdog'а).
	logger.Infof("hydration pool: workers=%d, fetch watchdog timeout %s, fetch first byte timeout %s", p.fetchWorkers, p.fetchWatchdogTimeout, p.fetchFirstByteTimeout)
	// Полосы приоритетов (change add-fetch-priority-lanes): nil — legacy
	// FIFO (существующее поведение, спека «legacy-режим»).
	lanes := p.newFetchLanesIfEnabled()
	if lanes != nil {
		// Выброшенные при выборке отменённые джобы (отмена до взятия
		// воркером) минуют handleFetchData — здесь повторяются оба его
		// отменных действия (fetchLanesOnDrop).
		lanes.onDrop = p.fetchLanesOnDrop(d)
		// Наблюдатель отмены (change fix-cfapi-backoff-after-interrupted-
		// hydration): только при полосах — в legacy FIFO пауз и отметок нет.
		// Диспетчер живёт с момента подключения — поле читается и пишется
		// под его mu.
		d.SetOnFetchCancel(p.fetchLanesOnCancel(lanes))
		// Публикация до старта воркеров: репортер маркеров читает без
		// блокировок (атомарный указатель).
		p.fetchLanesPtr.Store(lanes)
		logger.Infof("hydration pool: lanes enabled (pause file %q, pause poll %s, preempt after %s, max preempt %d, age after %s, high grace %s, reserve ratio %d)",
			lanes.cfg.PauseFile, lanes.pollInterval(), lanes.cfg.PreemptAfter, lanes.cfg.MaxPreempt, lanes.cfg.AgeAfter, lanes.cfg.HighGrace, lanes.cfg.ReserveRatio)
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			lanes.run(stop)
		}()
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.fetchLanesFeeder(ctx, d, lanes, stop)
		}()
		for i := 0; i < p.fetchWorkers; i++ {
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				p.fetchLanesWorker(ctx, lanes, stop)
			}()
		}
	} else {
		for i := 0; i < p.fetchWorkers; i++ {
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				p.fetchWorker(ctx, d, stop)
			}()
		}
	}
	// Исполнители явной гидратации по требованию «весь файл» (change
	// fix-cfapi-write-cold-placeholder) — вне пула FETCH, тот же stop.
	p.startWholeFileHydrators(ctx, stop)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.fetchOverflowDrain(ctx, d, stop)
	}()
}

// nextIngress — приём следующего задания из очереди FETCH_DATA (задача
// 3.1: то же выражение select, что у legacy-воркера до вынесения): ctx,
// stop и канал диспетчера. ok=false — остановка пула (ctx отменён или
// stop закрыт); nil-джоба (закрытие канала диспетчером) пропускается
// вызывающим.
func nextIngress(ctx context.Context, d *cfapi.Dispatcher, stop chan struct{}) (*cfapi.FetchDataJob, bool) {
	select {
	case <-ctx.Done():
		return nil, false
	case <-stop:
		return nil, false
	case job := <-d.FetchData():
		return job, true
	}
}

// logFetchQueueWait — точка таймлайна FETCH «старт воркера» (задача 1.2):
// время от постановки в канал диспетчером до взятия — голодание очереди
// (H1: FETCH к самому себе ждёт занятых воркеров) видно в логе. Задания
// вне диспетчера (тесты) — QueuedAt нулевой, лог опускается.
func logFetchQueueWait(job *cfapi.FetchDataJob) {
	if job.QueuedAt.IsZero() {
		return
	}
	logger.Debugf("FETCH_DATA fileID=%d: worker picked job after queue wait %s", job.FileID, time.Since(job.QueuedAt).Truncate(time.Millisecond))
}

// fetchLanesOnDrop — хук выбрасывания отменённой джобы при выборке из
// полосы (change add-fetch-priority-lanes; спека «Отменённые ядром джобы
// ДОЛЖНЫ выбрасываться при выборке»). Отменённая в очереди/полосе джоба
// минует handleFetchData — хук повторяет оба его отменных действия: сброс
// пер-файловых окон агрегатора (change add-fetch-aggregator, спека
// «Границы и сброс состояния агрегации»: CANCEL_FETCH_DATA, дошедший до
// джобы, сбрасывает состояние файла; no-op для неизвестного ключа) и
// снятие с учёта диспетчера (реестр активных заданий не течёт; ответа
// фильтру нет — фильтр сам отменил запрос).
func (p *Provider) fetchLanesOnDrop(d *cfapi.Dispatcher) func(*cfapi.FetchDataJob) {
	return func(j *cfapi.FetchDataJob) {
		if p.fetchAgg != nil {
			p.fetchAgg.resetFile(j.FileKey, aggResetCancel)
		}
		d.Complete(j)
	}
}

// fetchLanesOnCancel — наблюдатель отмены для планировщика полос (change
// fix-cfapi-backoff-after-interrupted-hydration, design.md D1–D3, D6):
// отмена, отнесённая диспетчером к заданию файла моложе
// fetchConsumerGoneMaxAge (задание адресовано либо диапазон отмены вложен
// в его диапазон) и не помеченная флагом IO timeout, ставит файлу отметку
// «потребитель ушёл» — отвергнутые ответы заданий, поставленных в очередь
// до отметки, серию паузы не строят. Вызывается на стеке колбэка
// CANCEL_FETCH_DATA вне mu диспетчера: только арифметика времени и короткая
// критическая секция планировщика. Планировщик снят (Stop: p.fetchLanesPtr
// больше не указывает на него) — no-op: наблюдатель переживает остановку
// пула, снятый планировщик — нет.
func (p *Provider) fetchLanesOnCancel(lanes *fetchLanes) func(*cfapi.FetchDataJob, *cfapi.CancelFetchDataJob) {
	return func(hit *cfapi.FetchDataJob, cancel *cfapi.CancelFetchDataJob) {
		if p.fetchLanesPtr.Load() != lanes {
			return
		}
		if hit.FileID == 0 || hit.QueuedAt.IsZero() {
			return // без FileID или момента постановки признака нет
		}
		age := time.Since(hit.QueuedAt)
		if !consumerGoneCancel(age, cancel.Flags) {
			return
		}
		lanes.noteConsumerGone(hit.FileID, age, cancel.Flags)
	}
}

// fetchWorker — воркер пула гидратации (legacy FIFO): задание из очереди
// FETCH_DATA → runFetchJob (без уступки — design.md D3). Остановка — отмена
// ctx или закрытие stop (воркер дорабатывает текущее задание — каждый
// получает ровно один ответ; abandon освобождает воркер раньше возврата
// блокирующего вызова, ответ доставляет оставленный обработчик).
func (p *Provider) fetchWorker(ctx context.Context, d *cfapi.Dispatcher, stop chan struct{}) {
	for {
		job, ok := nextIngress(ctx, d, stop)
		if !ok {
			return
		}
		if job == nil {
			continue
		}
		logFetchQueueWait(job)
		_ = p.runFetchJob(ctx, job, nil)
	}
}

// fetchLanesFeeder — фидер полос (change add-fetch-priority-lanes,
// design.md D1): принимает задания из очереди FETCH_DATA тем же
// nextIngress и admit'ит в полосы (классификация по инициатору и длине;
// high-подсказок в движке пока нет — false, см. design.md «Решения
// кодера»). Признак флага ExplicitHydration колбэка передаётся в admit
// (change add-explicit-hydration-high: блоки приложения «Скачать сейчас»
// ≤ HighLenMax — HIGH независимо от инициатора; контракт движок↔апп).
// Фидер живёт в группе ожидания пула — при полосах очередь
// диспетчера постоянно опустошается (overflow в production не срабатывает,
// design.md, риски).
func (p *Provider) fetchLanesFeeder(ctx context.Context, d *cfapi.Dispatcher, lanes *fetchLanes, stop chan struct{}) {
	for {
		job, ok := nextIngress(ctx, d, stop)
		if !ok {
			return
		}
		if job == nil {
			continue
		}
		explicit := job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0
		lanes.admit(job, job.RequiredLength, p.initiatorOf(job.ConnectionKey) == "self", false, explicit)
	}
}

// fetchLanesWorker — воркер пула с полосами (change add-fetch-priority-
// lanes, design.md D1): acquire → runFetchJob (с фабрикой хука уступки,
// design.md D5) → done ровно один раз на взятие — после терминала
// обработчика или после abandon (errFetchAbandoned: слот свободен, счётчики
// полос симметричны, оставленный обработчик счётчики не трогает) — либо
// yieldBack + повторный acquire (afterYield — симметрия учёта yielding).
// Остановка — отмена ctx, закрытие stop или lanes.stop(): каждый выход
// воркера гасит планировщик (идемпотентно — design.md, инварианты); джоба,
// уступить-цикл которой прерван остановкой, остаётся неотвеченной — при
// остановке пула это допустимо (существующее поведение: воркер дорабатывает
// текущее задание).
func (p *Provider) fetchLanesWorker(ctx context.Context, lanes *fetchLanes, stop chan struct{}) {
	defer lanes.stop()
	afterYield := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		default:
		}
		lj, ok := lanes.acquire(afterYield)
		if !ok {
			return
		}
		afterYield = false
		logFetchQueueWait(lj.job)
		err := p.runFetchJob(ctx, lj.job, func(run *fetchRun) bool {
			// Хук уступки глохнет после abandon (design.md D5): воркер уже
			// покинул уступить-цикл — новая уступка сломала бы учёт yielding.
			if run.isAbandoned() {
				return false
			}
			return lanes.shouldYield(lj)
		})
		if errors.Is(err, errFetchYielded) {
			lanes.yieldBack(lj)
			afterYield = true
			continue
		}
		lanes.done(lj) // в том числе после errFetchAbandoned (I2)
	}
}

// fetchOverflowDrain отвечает на задания, отброшенные при переполнении
// очереди FETCH_DATA (U13): ровно один CfExecute со статусом отмены из
// воркера (не из thunk'а — thunk без I/O). Задание уже снято с учёта
// диспетчером; Complete — страховка от гонки (no-op для снятых).
func (p *Provider) fetchOverflowDrain(ctx context.Context, d *cfapi.Dispatcher, stop chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case job := <-d.FetchDataOverflow():
			if job == nil {
				continue
			}
			logger.Warnf("FETCH_DATA queue overflow: fileID=%d off=%d len=%d; answering request canceled", job.FileID, job.RequiredOffset, job.RequiredLength)
			// Отказ тоже несёт запрошенный диапазон (см. handleFetchData:
			// Length=0 отвергается фильтром).
			if err := p.store.TransferData(job.ConnectionKey, job.TransferKey, job.RequestKey, cfapi.StatusCloudFileRequestCanceled, job.RequiredOffset, job.RequiredLength, nil); err != nil {
				logger.Warnf("FETCH_DATA overflow answer: %v", err)
			}
			// Отброшенное задание — неудачная гидрация (change
			// add-progress-markers): чтение не состоялось, фильтр получил
			// отказ; до ответа задание видно в queued (канал переполнения).
			p.progress.hydrateFailed.Add(1)
			d.Complete(job)
		}
	}
}

// fetchHooks — хуки выполнения джобы (nil-поля — нет хука).
type fetchHooks struct {
	yield func() bool // уступка полосы (lanes.shouldYield); nil — без уступки
}

// runFetchJob выполняет джобу в отдельной горутине и возвращает управление
// воркеру либо по терминалу обработчика, либо в момент abandon (design.md
// D3) — слот свободен, не дожидаясь возврата блокирующего вызова backend.
// Обработчик числится в p.wg: Add идёт, пока счётчик держит сам воркер
// (wg.Add при нулевом счётчике запрещён — здесь он ненулевой). yield —
// фабрика хука уступки: получает объект выполнения, чтобы заглохнуть после
// abandon (D5); nil — без уступки (legacy FIFO, тесты).
func (p *Provider) runFetchJob(ctx context.Context, job *cfapi.FetchDataJob, yield func(run *fetchRun) bool) error {
	run := newFetchRun(p, job)
	defer run.stopClock()
	var h fetchHooks
	if yield != nil {
		h.yield = func() bool { return yield(run) }
	}
	done := make(chan error, 1)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		done <- p.serveFetchJob(ctx, job, run, h)
	}()
	select {
	case err := <-done:
		return err
	case <-run.abandonCh():
		return errFetchAbandoned
	}
}

// handleFetchData — прежний вход для существующих вызовов и тестов: та же
// джоба, синхронно, без обёртки горутиной (часы прогресса и abandon
// действуют — design.md D3); возврат errFetchAbandoned при сработавших
// часах, errFetchYielded при уступке.
func handleFetchData(ctx context.Context, p *Provider, job *cfapi.FetchDataJob, yld ...func() bool) error {
	var h fetchHooks
	if len(yld) > 0 {
		h.yield = yld[0]
	}
	run := newFetchRun(p, job)
	defer run.stopClock()
	return p.serveFetchJob(ctx, job, run, h)
}

// abandonAnswer — ответ оставленной джобы (design.md D4): diag.readErr =
// errFetchAbandoned (НЕ context.Canceled — fetchCauseOf даёт watchdog
// через diag.watchdog, который обработчик ставит перед терминальной
// записью; diag.cancel не трогается — фильтр отмены не слал). Возвращает
// кортеж ответа: статус отмены на НЕДОСТАВЛЕННЫЙ остаток
// [RequiredOffset+delivered, RequiredOffset+RequiredLength) — тот же вид,
// что ветка job.Cancel между порциями; формирование answerOff/answerLength
// — в общем пути ответа serveFetchJob.
func abandonAnswer(run *fetchRun, diag *fetchDiag, delivered int64, release func()) (cfapi.NTStatus, []byte, int64, int64, func()) {
	if delivered >= run.job.RequiredLength {
		// Недоставленного остатка нет: вся джоба доставлена фильтру (последняя
		// порция прошла после срабатывания часов) — cancel-ответ был бы с
		// Length=0 и отвергнут фильтром (0x8007017c, ревью MAJOR 1). Ответ —
		// штатный успех порционного пути: финального CfExecute нет, терминал
		// phase=completed (спека: «Терминал completed SHALL снимать
		// удержание» — fetchOutcomeOf классифицирует по статусу ответа).
		logger.Debugf("FETCH_DATA fileID=%d: abandoned after full delivery of %d bytes: answering success (portioned, no final CfExecute)", run.job.FileID, delivered)
		return cfapi.StatusSuccess, nil, delivered, delivered, release
	}
	diag.readErr = errFetchAbandoned
	logger.Debugf("FETCH_DATA fileID=%d: abandoned: answering canceled on remainder [%d,%d) after %d of %d bytes",
		run.job.FileID, run.job.RequiredOffset+delivered, run.job.RequiredOffset+run.job.RequiredLength, delivered, run.job.RequiredLength)
	return cfapi.StatusCloudFileRequestCanceled, nil, delivered, delivered, release
}

// fetchOutcomeOf — исход терминала для backoff файла (design.md D8, ревью
// MAJOR 2): Abandoned — ТОЛЬКО abandon часов с cancel-ответом на остаток
// (term.status отмены): ответ, доставленный после срабатывания часов
// финальной передачей (в том числе полный успех порционного пути), — не
// пауза. Ошибочный HRESULT CfExecute (в том числе отвергнутый ответ-отмена
// 0x8007018e) — Rejected. Отказ чтения backend (EIO/EOF) и RESTART-ответ —
// OK: снятие паузы файла, не начало (спека «Терминал completed SHALL снимать
// удержание», «RESTART-ответ … под дедлайн не попадает»).
func fetchOutcomeOf(run *fetchRun, term *fetchTerm) fetchOutcome {
	if term != nil && term.status == cfapi.StatusCloudFileRequestCanceled && run.isAbandoned() {
		return fetchOutcomeAbandoned
	}
	if term != nil && term.hrFail {
		return fetchOutcomeRejected
	}
	return fetchOutcomeOK
}

// noteFetchOutcome — хук терминала джобы в планировщик полос (design.md
// D8): backoff файла по исходу. nil-планировщик (legacy FIFO — пауз нет,
// спека «В legacy FIFO удержание SHALL NOT действовать») и джобы без
// FileID (тестовые) — no-op. Исключение (change
// fix-cfapi-avstall-reject-after-hold, design.md D5): отвергнутый исход
// файла с живой отметкой «отмена удержана» нейтрален — запись backoff не
// трогается; решение здесь, а не в noteOutcome: отметка — состояние задачи
// «весь файл» (wholeFileMu), не планировщика.
func (p *Provider) noteFetchOutcome(job *cfapi.FetchDataJob, run *fetchRun, term *fetchTerm) {
	if job.FileID == 0 {
		return
	}
	l := p.fetchLanesPtr.Load()
	if l == nil {
		return // legacy FIFO: пауз и отметок нет
	}
	out := fetchOutcomeOf(run, term)
	if out == fetchOutcomeRejected {
		if since, live := p.wholeFileCancelHeldLive(job.FileID); live {
			logger.Debugf("%s", fetchBackoffHeldNeutralizedText(job.FileID, since))
			return
		}
	}
	l.noteOutcome(job.FileID, out, job.QueuedAt)
}

// serveFetchJob обслуживает одно задание гидрации: разрешение inode →
// путь, чтение backend порциями, ровно один CfExecute(TRANSFER_DATA) —
// с данными или с кодом отказа (инвариант design.md). Терминальность
// (change cfapi-delete-fetch-terminal, задача 2.1, ремонт P2): ответ
// фильтру передаётся СРАЗУ после чтения; FETCH-проба перенесена ПОСЛЕ
// ответа — fire-and-forget горутина с bounded ctx. Стенд-локализация
// 12.12 (раунды 1–2: read → read-ok → probe без probe-ok ~60 с): проба
// в пути ответа выполняла синхронный I/O по гидрируемому пути
// (PlaceholderStandardInfoByPath + Lstat) и блокировалась на локе
// фильтра, который сам ждал ответ FETCH (circular wait), — сессии
// терминались только по таймаутам фильтра с протухшими ключами
// (transfer-fail err=CfExecute) и перезапускались по кругу.
//
// Часы прогресса и abandon (change add-fetch-worker-release-antihang,
// design.md D1/D3/D6): часы взводятся на старте read-фазы
// (fetchFirstByteTimeout) и перезаряжаются событиями прогресса (Pread с
// данными, передача порции); срабатывание — abandon: слот воркера освобождён
// воркером, контекст backend-вызова отменён, обработчик отвечает отменой на
// недоставленный остаток и доводит джобу до ровно одного ответа. Возврат
// errFetchAbandoned — выполнение завершилось оставлением (воркеру уже
// отдан errFetchAbandoned по каналу abandon; compat-вход handleFetchData
// возвращает его вызывающему).
//
// Возврат errFetchYielded (change add-fetch-priority-lanes, design.md D4,
// задача 2.2): yld-хук (полосы приоритетов) попросил уступить между
// порциями readFetchPortioned — джоба возвращается в хвост LOW БЕЗ ответа
// ядру, без терминальной записи и без учёта done/failed; воркер после
// yieldBack обслужит её заново.
//
// Пост-шаг требования «весь файл» (change fix-cfapi-write-cold-placeholder):
// после успешного ответа на неявное требование платформы «весь файл»
// ([0, FileSize), флаг 0 — открытие на запись, создание секции после
// FILE_FLAG_SEQUENTIAL_SCAN) джоба ставит задачу явной гидратации файла —
// неблокирующе, вне пути ответа (fetch_wholefile.go). Ответ джобы не
// меняется; замеры посадки данных и Hydrate выполняет только исполнитель
// вне пула FETCH.
//
// Ранняя задача и рукопожатие (change fix-cfapi-whole-file-single-read):
// ДО чтения backend (после блока widening) джоба-требование ставит раннюю
// задачу файла (startWholeFileEarlyHydration) — исполнитель вне пула FETCH
// выдаёт запрос гидратации; перед первым TransferData с данными путь ответа
// ждёт уведомления «запрос выдан» не дольше wholeFileIssueWait (gate.await —
// в fetchOrRead/readFetch/readFetchPortioned, до stopClockIfActive). Запрос
// выдан — платформа сажает данные самого ответа (одно чтение backend),
// повторная постановка после ответа не выполняется (finishWholeFileEarly);
// не выдан (timeout/stopped/done/declined/отмена) — ранняя задача отзывается
// (gate.release), а после успешного ответа ставится задача порядка линии —
// полный откат.
func (p *Provider) serveFetchJob(ctx context.Context, job *cfapi.FetchDataJob, run *fetchRun, h fetchHooks) error {
	// Датчик активной гидрации (change add-progress-markers): инкремент на
	// срок ответа фильтру; декремент — в finish, вместе с Complete (до
	// старта асинхронной пробы — проба активностью сессии не считается).
	p.progress.hydrateActive.Add(1)
	// Фаза сессии (задача 2.3): атомарная строка, обновляется перед каждым
	// маркером фазы; часы читают её без блокировок (текст Warn).
	var phase atomic.Value // string
	phase.Store("accepted")
	run.bindPhase(func() string {
		ph, _ := phase.Load().(string)
		return ph
	})
	// Отмена контекста backend-вызова (design.md D6): jctx — родитель mctx
	// (openFetchFile/агрегатор) и аргумент fetchPathOf/fetchOrRead; abandon
	// часов вызывает jcancel — ResolveIno/Open/Pread идут через gRPC меты
	// с этим контекстом и возвращаются с ошибкой, ожидания агрегатора
	// слушают ctx.Done().
	jctx, jcancel := context.WithCancel(ctx)
	run.bindCancel(jcancel)
	defer jcancel()
	// Живые джобы файла (design.md D9): FETCH-проба после ответа
	// пропускается, пока файл гидратируется другой джобой. Декремент —
	// там же, где снимается hydrateActive (finish и ветка уступки).
	if job.FileID != 0 {
		p.fetchLiveInc(job.FileID)
	}
	// Терминал сессии (задачи 2.1/2.3): ровно один раз — при завершении
	// ОТВЕТА (после TransferData), до старта асинхронной пробы; defer —
	// страховка от паники: задание снято с учёта, датчик активности не течёт.
	var finished atomic.Bool
	finish := func() {
		if finished.CompareAndSwap(false, true) {
			p.progress.hydrateActive.Add(-1)
			if job.FileID != 0 {
				p.fetchLiveDec(job.FileID)
			}
			if d, ok := p.dispatch.(*cfapi.Dispatcher); ok {
				d.Complete(job)
			}
		}
	}
	defer finish()
	// Диагностика задания (change add-fetch-diagnostics, design.md D1/D2):
	// счётчики порций и признак отмены; abandon часов помечает
	// diag.watchdog для cause на терминальной записи (перед ней).
	diag := &fetchDiag{start: time.Now()}
	// Инструментирование пробы U3 (этап 3): FileIdentity передаётся в
	// параметрах FETCH_DATA — задание логируется целиком (Debug). Точка
	// таймлайна FETCH «получение колбэка» (задача 1.2) + идентичность
	// инициатора (задача 1.3): initiator=self — FETCH к самому себе
	// (совпадение ConnectionKey; ProcessInfo в заданиях нет — thunk'и не
	// маршаллят CFProcessInfo), прямой признак H1 самоблокировки.
	logger.Debugf("FETCH_DATA: transferKey=%d requestKey=%d fileID=%d off=%d len=%d optional=%d+%d flags=%#x initiator=%s conn=%d path=%q",
		job.TransferKey, job.RequestKey, job.FileID, job.RequiredOffset, job.RequiredLength,
		job.OptionalOffset, job.OptionalLength, job.Flags, p.initiatorOf(job.ConnectionKey), job.ConnectionKey.Internal, job.Path)
	// Диапазон продолжения в отметку — на СТАРТЕ задания (change
	// fix-cfapi-whole-file-resume, итерация 3, design.md D25): явные запросы
	// платформы над ещё летящими заданиями серии приходят раньше их ответов,
	// когда задача продолжения уже в работе; запись до ответа — их диапазоны
	// не теряются. Одна короткая критическая секция, без I/O.
	p.recordWholeFileResumeRange(job)
	started := time.Now()
	// Маркер фазы «чтение backend» (change cfapi-delete-fetch-terminal,
	// задача 1.1): границы фаз для локализации park-point (design.md) —
	// P1 = нет этого маркера после принятого колбэка. В момент старта
	// read-фазы взводятся часы прогресса (design.md D1) — на дедлайн
	// первого байта; каждое событие прогресса перезаряжает.
	phase.Store("read")
	run.arm(p.fetchFirstByteTimeout)
	logger.Debugf("fetch %s: fetch-phase=read off=%d len=%d", job.Path, job.RequiredOffset, job.RequiredLength)
	// FETCH_JOB phase=started (change add-fetch-diagnostics, design.md D2):
	// перед readFetch; inflight считает начатые и не завершённые задания —
	// инкремент здесь (в записи задание учтено), декремент defer'ом.
	p.fetchInflight.Add(1)
	defer p.fetchInflight.Add(-1)
	p.logFetchJob(job, "started", diag, nil, time.Now())
	// Мгновенный отказ по метке «битый» (change fix-cfapi-fetch-fail-fast,
	// design.md D6): только для живого задания — отменённое отвечает отменой
	// в readFetch (I11). Сессии, widening/RESTART и агрегатор не участвуют.
	broken := !job.Cancel.Load() && p.fetchBroken(job, diag)
	// Сессия явной гидратации (change add-explicit-self-hydration, дизайн
	// C2): widening-решение ДО чтения backend — RESTART отвечает без данных,
	// платформа пере-запрашивает гидратацию своими порциями; widening —
	// только сессий-НА-ЛЕТУ (change fix-cfapi-hydration-restart-rejected):
	// джобы сессии osStore.Hydrate (поддиапазоны выбрал движок) доставляются
	// общим путём. served считает каждую обслуженную джобу сессии
	// (HYDRATE_SUMMARY, T7); observe гасит расширение при неэффективности
	// платформы; guard'ы — в widening. Отменённая джоба (спека «Отмена
	// гидратации» — SoT domain-cfapi-provider) widening НЕ получает:
	// проваливается в readFetch с его cancel-веткой — cancel-ответ, а не
	// рестарт.
	// Род джобы (итерация 2): явная гидратация в widening не участвует —
	// сессию-на-лету не создаёт и сессией-на-лету не обслуживается.
	explicit := fetchExplicitOf(job)
	sess := p.hydration.lookupFor(job.FileKey, job.RequiredOffset, explicit)
	// Детектор AV-stall (change fix-cfapi-av-scan-stall, инвариант I1):
	// факты джобы собираются до обслуживания БЕЗ I/O (флаг explicit, сеанс;
	// инициатор не участвует — итерация 2); путь и размер файла читаются
	// после ответа (avScanProbeSize внутри noteAVScan — ревью итерации 2,
	// п. 5). inSession — принадлежность сеансу явной гидратации (явная
	// гидратация исключается из первой половины пары).
	av := p.avScanCandidateOf(job, sess != nil)
	// Сессия-на-лету (change add-session-on-the-fly, follow-up
	// add-fetch-diagnostics): платформенная pin-гидрация запиненных файлов
	// (cldflt U5) идёт МИМО store.Hydrate — self-fetch без сессии дробится
	// на 4–36 КиБ джобы (~12 КиБ/с). Pin-проверка — ТОЛЬКО при создании
	// сессии (один STANDARD-запрос на файл, до регистрации); на пути ответа
	// синхронного I/O по гидрируемому пути нет — pendинг-FETCH блокируется
	// на локе фильтра (circular wait, инцидент 12.12, комментарий выше).
	// Снятие сессии после unpin — асинхронно после терминала джобы
	// (watchOnTheFlyPin): следующая джоба файла не находит сессию и уходит
	// монолитом (новая не создаётся — файл не pinned).
	if sess == nil && !job.Cancel.Load() && !broken && p.initiatorOf(job.ConnectionKey) == "self" {
		sess = p.sessionOnTheFly(job)
	}
	if sess != nil && !job.Cancel.Load() && !broken {
		sess.served()
		sess.observe(job.RequiredOffset, job.RequiredLength)
		if ok, n := sess.widening(job.RequiredOffset, job.RequiredLength); ok {
			// RESTART-ответ терминален и под дедлайн первого байта НЕ попадает
			// (спека «Дедлайн первого байта fetch-job»): часы остановлены —
			// abandon на рестарт-пути невозможен, джоба доводится до
			// RESTART-ответа обработчиком.
			run.stopClock()
			phase.Store("restart")
			logger.Debugf("fetch %s: fetch-phase=restart off=%d len=%d block=%d", job.Path, job.RequiredOffset, job.RequiredLength, n)
			restarts, budget := sess.restartStats()
			logger.Debugf("%s", fetchRestartText(job, n, restarts, budget))
			rerr := p.store.RestartHydration(job.ConnectionKey, job.TransferKey, job.RequestKey, job.FileIdentity, cfapi.OperationRestartHydrationFlagNone)
			if rerr == nil {
				// Терминальная FETCH_JOB phase=restarted (C7): данных джоба не
				// несла — bytes=0, respLen=0; сессия видна в session=on.
				term := &fetchTerm{status: cfapi.StatusSuccess, respLen: 0}
				p.logFetchJob(job, "restarted", diag, term, time.Now())
				// Хук терминала в планировщик полос (design.md D8): RESTART —
				// исход OK, пауза файла снимается (не начинается).
				p.noteFetchOutcome(job, run, term)
				// Асинхронная проверка pin — и на RESTART-пути (change
				// add-session-on-the-fly): без неё unpin между рестартами не
				// снимал бы сессию никогда (ранний return минует post-finish
				// watcher ниже).
				if sess.isOnTheFly() {
					p.watchOnTheFlyPin(job, sess)
				}
				return nil
			}
			// CfExecute отверг рестарт (change fix-cfapi-hydration-restart-
			// rejected): ответа у фильтра нет. Джоба НЕ бросается — иначе
			// фильтр ждёт свой таймаут (~60 с) и пере-запрашивает (стенд
			// 19.12: 0x8007017c на explicit-джобах, минуты вместо секунд).
			// Расширение сессии отключается до её конца, часы взводятся
			// заново, джоба обслуживается данными общим путём — ровно один
			// TRANSFER_DATA на запрошенный диапазон либо код отказа. Отказ
			// учитывается записью FETCH_RESTART_REJECTED, не счётчиком
			// неудачных гидратаций; исход полос — по финальному ответу.
			sess.wideningOff(fmt.Sprintf("restart rejected off=%d len=%d", job.RequiredOffset, job.RequiredLength))
			hr, hrKnown := hresultOfErr(rerr)
			logger.Warnf("%s", fetchRestartRejectedText(job, n, hr, hrKnown))
			phase.Store("read")
			logger.Debugf("fetch %s: fetch-phase=restart-rejected off=%d len=%d: serving data", job.Path, job.RequiredOffset, job.RequiredLength)
			run.arm(run.limitOf())
		}
	}
	// Ранняя задача требования «весь файл» (change
	// fix-cfapi-whole-file-single-read): запрос гидратации должен быть выдан
	// до первого TransferData с данными — платформа сажает данные самого
	// ответа, файл читается из backend один раз. Постановка неблокирующая, без
	// I/O; выдаёт запрос исполнитель вне пула FETCH.
	gate := p.startWholeFileEarlyHydration(job, sess, jctx, broken)
	// Обслуживание джобы: окно агрегации (change add-fetch-aggregator,
	// guard «session == nil && len < B» в fetchOrRead) или прежний монолит.
	status, buf, length, delivered, release := p.fetchOrRead(jctx, job, diag, sess, h.yield, run, gate)
	gate.release() // выход до первого TransferData с данными — отзыв ранней задачи
	// Часы остановлены АТОМАРНО с проверкой abandon по возврате обслуживания
	// (design.md D3/D4, ревью MAJOR 2/MINOR 4): false — часы сработали в фазе
	// чтения, воркер уже получил errFetchAbandoned и освободил слот —
	// обработчик остаётся единственным ответчиком и отвечает отменой на
	// недоставленный остаток (проверки после Pread — внутри
	// readFetch/readFetchPortioned, до ветки ошибки чтения). true — abandon
	// не был и теперь невозможен: фаза ответа (CfExecute) под дедлайном не
	// живёт, терминал классифицируется по статусу ответа (completed снимает
	// паузу файла, ревью MAJOR 2), и ветка уступки ниже решается без гонки
	// select'а воркера с abandonCh.
	if !run.stopClockIfActive() {
		status, buf, length, delivered, release = abandonAnswer(run, diag, delivered, release)
	}
	// Уступка полосы (change add-fetch-priority-lanes, design.md D4, задача
	// 2.2): джоба вернётся в хвост LOW и будет обслужена заново — ответа
	// ядру НЕТ, терминальной записи НЕТ, учёта done/failed НЕТ. Complete не
	// вызывается: реестр активных заданий диспетчера должен видеть джобу —
	// CANCEL_FETCH_DATA адресуется по нему, пока джоба ждёт в полосе.
	// Буфер недоставленной порции возвращён пулу немедленно (CfExecute для
	// него не будет); датчик активности снимается — джоба не читается.
	// Ветка возможна ТОЛЬКО при true от stopClockIfActive выше: abandon
	// не был и невозможен — воркер получит errFetchYielded по done-каналу
	// (не гонку с закрытым abandonCh), джоба не теряется (I1).
	if diag.yielded {
		logger.Debugf("FETCH_DATA fileID=%d: yielded back to low lane after %d of %d bytes", job.FileID, diag.bytes, job.RequiredLength)
		release()
		if finished.CompareAndSwap(false, true) {
			p.progress.hydrateActive.Add(-1)
			if job.FileID != 0 {
				p.fetchLiveDec(job.FileID)
			}
		}
		return errFetchYielded
	}
	// Сброс окон агрегации при отмене задания (change add-fetch-aggregator,
	// спека «Границы и сброс состояния агрегации»): CANCEL_FETCH_DATA, дошедший
	// до джобы (до старта или между порциями), сбрасывает пер-файловое
	// состояние; ложный сброс стоит одного re-open ~70 мс (design.md D1).
	if job.Cancel.Load() && p.fetchAgg != nil {
		p.fetchAgg.resetFile(job.FileKey, aggResetCancel)
	}
	if status == cfapi.StatusSuccess {
		phase.Store("read-ok")
		logger.Debugf("fetch %s: fetch-phase=read-ok len=%d", job.Path, length)
	} else {
		phase.Store("read-err")
		logger.Debugf("fetch %s: fetch-phase=read-err status=%#x len=%d", job.Path, uint32(status), length)
	}
	// Буфер живёт до ответа фильтру (release defer'ом): CfExecute читает
	// его синхронно внутри TransferData — возврат в пул до CfExecute дал бы
	// VirtualFree/переиспользование под живыми данными.
	defer release()
	if length > 0 && length <= int64(len(buf)) {
		buf = buf[:length] // буфер начинается на странице-выровненной базе; срез — ровно передаваемые данные
	}
	// Отказ гидрации: в ответе ОБЯЗАН стоять ЗАПРОШЕННЫЙ диапазон — Length=0
	// фильтр отвергает ERROR_CLOUD_FILE_INVALID_REQUEST (0x8007017c, живой
	// кейс 27.11 facility-маунта: отказ ответа не завершал гидратацию, файл
	// застревал в re-fetch-цикле, открытые на него CreateFile подвисали).
	// Паттерн сэмпла MS CloudMirror (FileCopierWithProgress.cpp:78-84):
	// Buffer=NULL, Offset=RequiredFileOffset, Length=RequiredLength,
	// CompletionStatus=код отказа — читающий процесс получает ошибку сразу.
	// Обработку незакоммиченной гидрации несет регистр needsResize: запись
	// снимает commitHydrationAfterClose на close-completion (ingest.go),
	// гвард runIngest — страховкой.
	answerOff := job.RequiredOffset
	answerLength := length
	if status != cfapi.StatusSuccess {
		answerLength = job.RequiredLength
	}
	// Порционная доставка сессионной джобы (change
	// add-explicit-self-hydration, дизайн C4, инвариант I4): доставленные
	// порции перекрывать нельзя — финальный ответ покрывает ТОЛЬКО остаток
	// [off+delivered, ...); полный успех остатка не имеет — финального
	// CfExecute нет (respLen записи — суммарно доставленное).
	portioned := delivered > 0
	if portioned {
		if status != cfapi.StatusSuccess {
			answerLength = job.RequiredLength - delivered
		} else {
			answerLength = length - delivered
		}
		answerOff = job.RequiredOffset + delivered
		buf = nil
	}
	transferStart := time.Now()
	// Маркер фазы «передача фильтру» (задача 1.1). len — фактический ответ
	// (отказная передача несёт запрошенный диапазон).
	phase.Store("transfer")
	logger.Debugf("fetch %s: fetch-phase=transfer len=%d status=%#x", job.Path, answerLength, uint32(status))
	var transferErr error
	if !(portioned && status == cfapi.StatusSuccess && answerLength <= 0) {
		transferErr = p.store.TransferData(job.ConnectionKey, job.TransferKey, job.RequestKey, status, answerOff, answerLength, buf)
	}
	if transferErr != nil {
		logger.Warnf("FETCH_DATA fileID=%d: transfer status=%#x: %v", job.FileID, uint32(status), transferErr)
	}
	// Терминальная FETCH_JOB (change add-fetch-diagnostics, design.md D2):
	// после возврата CfExecute, на обоих путях (существующая строка Warn
	// выше сохранена — I2). Фаза — по статусу отправленного ответа; уровень
	// — Warn при прерывании/ошибке чтения/неудачном HRESULT CfExecute (D5).
	term := &fetchTerm{status: status, respLen: answerLength}
	if portioned && status == cfapi.StatusSuccess {
		term.respLen = length // порциями доставлена вся джоба
	}
	if hr, ok := hresultOfErr(transferErr); ok {
		term.hresult = hr
		term.hrFail = true
	}
	if diag.readErr != nil {
		term.errText = diag.readErr.Error()
	}
	// Деталь доказанного отсутствия объекта (change fix-cfapi-fetch-fail-fast,
	// design.md D6): текст типизированной причины в err= терминальной записи.
	if diag.missing != nil {
		term.errText = truncateRunes(diag.missing.Error(), brokenDetailMax)
	}
	// Причина watchdog на терминальной записи оставленной джобы (design.md
	// D3/D4, инвариант I1): abandon часов — до записи; fetchCauseOf видит
	// diag.watchdog и даёт cause=watchdog (diag.cancel не тронут).
	if run.isAbandoned() {
		diag.watchdog.Store(true)
	}
	// Хук терминала в планировщик полос (design.md D8): backoff файла по
	// исходу (abandon/rejected — пауза растёт; ok — снимается).
	p.noteFetchOutcome(job, run, term)
	p.logFetchJob(job, fetchTerminalPhaseOf(status), diag, term, time.Now())
	// Отвергнутый ответ-отмена (change add-fetch-diagnostics, design.md D6,
	// задача 3.1): чтение было прервано отменой, CfExecute отверг
	// CANCEL-статус ответа HRESULT 0x8007018e (Win32 398 «The cloud
	// operation was canceled by user», диапазон ERROR_CLOUD_FILE_* — см.
	// fetch_diagnostics.go; в тексте записи только код). Влияет ли отказ на
	// ретрай-цикл — не утверждается: запись — факт, не диагноз.
	if term.hrFail && status == cfapi.StatusCloudFileRequestCanceled && term.hresult == hresultCancelResponseRejected {
		logger.Warnf("%s", fetchCancelRejectedText(job, fetchCauseOf(diag), term))
	}
	// Точка таймлайна FETCH «ответ TRANSFER» (задача 1.2): длительность
	// CfExecute и переданные байты.
	logger.Debugf("FETCH_DATA fileID=%d: transfer answered in %s (status=%#x bytes=%d)", job.FileID, time.Since(transferStart).Truncate(time.Millisecond), uint32(status), answerLength)
	// Счётчики прогресса (change add-progress-markers): успешное задание —
	// done и прочитанные байты (сумма порций из readFetch); любой неуспешный
	// статус (отказ backend, отмена, EOF) — одно неудачное задание: каждое
	// завершение учитывается ровно один раз.
	if status == cfapi.StatusSuccess {
		p.progress.hydrateDone.Add(1)
		p.progress.hydrateBytes.Add(length)
	} else {
		p.progress.hydrateFailed.Add(1)
	}
	// Финал фазы передачи (задача 1.1); ок/отказ — по ошибке CfExecute, не
	// по статусу гидрации (отказный ответ фильтру — штатная передача).
	if transferErr != nil {
		phase.Store("transfer-fail")
		logger.Debugf("fetch %s: fetch-phase=transfer-fail err=%v", job.Path, transferErr)
	} else {
		phase.Store("transfer-ok")
		logger.Debugf("fetch %s: fetch-phase=transfer-ok bytes=%d", job.Path, answerLength)
	}
	// Замер M2 (design.md D11, задача 3.5): длительность и байты задания
	// (срок ответа фильтру — проба в замер не входит).
	logger.Debugf("FETCH_DATA done: fileID=%d status=%#x bytes=%d dur=%s",
		job.FileID, uint32(status), length, time.Since(started).Truncate(time.Microsecond))
	// Терминал: ответ фильтру завершён — Complete и датчик активности
	// снимаются ДО старта асинхронной пробы (задачи 2.1/2.3): воркер пула
	// освобождён, сессия достигла терминала независимо от пробы и от
	// последующих close-уведомлений.
	finish()
	// Требование платформы «весь файл» (change fix-cfapi-write-cold-placeholder):
	// ответ уже передан, задание снято с учёта; ставим задачу явной гидратации
	// файла — вне пути ответа, вне воркера (изоляция пула). Только успешный
	// ответ вне сессии, без метки «битый» и отмены: отказ backend повторять
	// нечем, сессия уже гидратирует, метка отвечает мгновенным отказом раньше;
	// отвергнутый CfExecute (term.hrFail) до фильтра не дошёл — повторное
	// чтение и гидратация были бы впустую (ревью).
	// Продолжение прерванного требования (change fix-cfapi-whole-file-resume):
	// после ухода потребителя платформа возобновляет прерванный transferKey
	// ranged-запросами без нового требования; успешный ответ такого задания
	// файла с живой отметкой «требование прервано» ставит задачу продолжения —
	// та же очередь и дедуп, с базовым замером отметки. Гварды общие с веткой
	// требования; на пути ответа — только чтение карты в памяти.
	if status == cfapi.StatusSuccess && !term.hrFail && !broken && sess == nil && !job.Cancel.Load() &&
		job.FileID != 0 {
		if wholeFileRequirement(job) {
			// Ранняя задача владеет файлом (запрос выдан и не отказал до конца
			// ответа) — повторная постановка не нужна; иначе — порядок линии
			// (change fix-cfapi-whole-file-single-read).
			if !p.finishWholeFileEarly(job, gate) {
				p.scheduleWholeFileHydration(job)
			}
		} else if wholeFileResumeJob(job) {
			if m, live := p.wholeFileInterruptedLive(job.FileID, job.FileSize); live {
				p.scheduleWholeFileResume(job, m)
			}
		}
	}
	// Детектор AV-stall (change fix-cfapi-av-scan-stall): наблюдение после
	// ответа и снятия Complete (ревью итерации 2, п. 4: файловый I/O и лог
	// записи состояния не задерживают освобождение воркера) — факты ответа
	// (status) и исхода CfExecute (term.hrFail/term.hresult), признак
	// дошедшей отмены; на ответ фильтру и возвращаемое значение не влияет
	// (инвариант I1 — статус и данные к этому моменту уже отправлены).
	av.status, av.hrFail, av.hresult = status, term.hrFail, term.hresult
	av.cancelled = diag.cancel.Load()
	p.noteAVScan(av)
	// Постановка метки «битый» (change fix-cfapi-fetch-fail-fast,
	// design.md D6/D5): после ответа, вне пути ответа — и для терминала
	// обнаружения, и для abandon с доказательством (поток В).
	if diag.missing != nil {
		p.markPlaceholderBroken(job, diag)
	}
	// Асинхронная проверка pin сессии-на-лету после терминала джобы (change
	// add-session-on-the-fly): не-Pinned — сессия снята, следующая джоба
	// файла уходит монолитом. Рядом с FETCH-пробой — та же модель
	// fire-and-forget вне воркер-пула.
	if sess != nil && sess.isOnTheFly() {
		p.watchOnTheFlyPin(job, sess)
	}
	// FETCH-проба ПОСЛЕ ответа (задача 2.1, ремонт P2 «Не-блокирующая
	// проба FETCH»; change cfapi-fetch-hydration-commitment — семантика
	// регистрации): гидрация, начавшаяся на in-sync плейсхолдере с S_p != S_b,
	// регистрируется в needsResize — по закрытии файла коммит выполняет
	// commitHydrationAfterClose (ingest.go), страховкой остаётся гвард
	// выгрузки uploadSizeGuard. Fire-and-forget горутина вне воркер-пула:
	// зависший syscall пробы (cfapi/Lstat ctx не принимают) не удерживает
	// воркер и не исчерпывает слоты пула — принятый компромисс, горутина
	// может дожить до конца такого syscall'а. Ошибка пробы только
	// логируется (поведение регистрации не меняется); bounded ctx
	// ограничивает List backend в backendEntryStat.
	//
	// Скип при живой гидратации файла (change add-fetch-worker-release-
	// antihang, design.md D9, задача 4.3): пока у FileID есть другие джобы
	// между стартом выполнения и finish(), проба пропускается — БЕЗ открытия
	// файла и без fetch-probe-failed (проба открывает запись только на
	// чтение с полным совместным доступом, но конкуренция за фильтр при
	// параллельной гидратации лишняя). Последняя джоба серии пробует всегда.
	// Ещё один скип (change fix-cfapi-fetch-fail-fast, design.md D6): для
	// файла с меткой «битый» и терминала обнаружения проба бессмысленна —
	// данных у файла нет.
	if diag.broken == nil && diag.missing == nil {
		go func() {
			if p.probeSkipForLiveHydration(job) {
				phase.Store("probe-skip")
				logger.Debugf("fetch %s: fetch-phase=probe-skip fileID=%d: file is being hydrated by another job, probe skipped", job.Path, job.FileID)
				return
			}
			probeCtx, cancel := context.WithTimeout(context.Background(), fetchProbeTimeout)
			defer cancel()
			phase.Store("probe")
			logger.Debugf("fetch %s: fetch-phase=probe", job.Path)
			probeErr := p.probeFetchMismatch(probeCtx, job)
			if probeErr != nil {
				logger.Debugf("fetch %s: fetch-phase=probe-fail err=%v", job.Path, probeErr)
				return
			}
			logger.Debugf("fetch %s: fetch-phase=probe-ok", job.Path)
		}()
	}
	// Исход выполнения (design.md D3): оставленная джоба доведена до ровно
	// одного ответа — воркер уже получил errFetchAbandoned по каналу abandon;
	// совместимый вход handleFetchData возвращает его вызывающему.
	if run.isAbandoned() {
		return errFetchAbandoned
	}
	return nil
}

// sessionOnTheFly — сессия на лету для self-fetch запиненного файла (change
// add-session-on-the-fly; follow-up add-fetch-diagnostics, вердикт mac-
// архитектора: «быстрый путь, guard'ы сессий и widening переиспользуются»).
// Пин-гидрация платформой (cldflt U5) идёт FETCH_DATA к самому себе МИМО
// store.Hydrate: файл запинен (STANDARD PinState PINNED) и offset в пределах
// логического размера плейсхолдера → в общий реестр регистрируется сессия
// [offset, округлённый вниз до W, размер файла), block=W — дальше обычный
// widening/порционный путь (RESTART, budget, «один на offset» — те же;
// RESTART ответит и на ЭТУ джобу, платформа пере-запросит крупными
// порциями). Pin-проверка — ЕДИНСТВЕННЫЙ синхронный STANDARD-запрос на
// путь ответа (раз на файл, до регистрации сессии; перепроверок на джобах
// нет — pendинг-FETCH блокируется на локе фильтра, инцидент 12.12; снятие —
// watchOnTheFlyPin). Не pinned/не плейсхолдер/путь не раскрыт/пустой файл —
// nil: текущее поведение (монолит). Явная гидратация (итерация 2 change
// fix-cfapi-hydration-restart-rejected) сессию-на-лету не создаёт вовсе:
// guard первой строкой, ДО любого I/O (pin-проверки и Lstat) — у явной джобы
// вне сессии osStore.Hydrate нет синхронного запроса состояния на пути ответа.
func (p *Provider) sessionOnTheFly(job *cfapi.FetchDataJob) *hydrationSession {
	if job.FileKey == 0 || job.RequiredOffset < 0 || fetchExplicitOf(job) {
		return nil // явная гидратация сессию-на-лету не создаёт — до любого I/O
	}
	path := p.onTheFlyPathOf(job)
	if path == "" {
		return nil
	}
	pinned, size := p.pinnedSizeOf(path)
	if !pinned || size <= 0 || job.RequiredOffset >= size {
		return nil
	}
	start := job.RequiredOffset - job.RequiredOffset%hydrationBlock
	sess := p.hydration.addOnTheFly(job.FileKey, start, size, hydrationBlock)
	logger.Debugf("FETCH_DATA fileID=%d: on-the-fly hydration session [%d,%d) ready for pinned self-fetch path=%s off=%d len=%d", job.FileID, sess.start, sess.end, path, job.RequiredOffset, job.RequiredLength)
	return sess
}

// watchOnTheFlyPin — асинхронная проверка pin сессии-на-лету после
// терминала джобы (change add-session-on-the-fly). Сессия-на-лету не
// наблюдает unpin (нет владельца-потока с фиксацией исхода, как у
// osStore.Hydrate); синхронная перепроверка на fetch-воркере запрещена —
// STANDARD-запрос при pendинг-FETCH блокируется на локе фильтра (circular
// wait, инцидент 12.12; FETCH-проба вынесена после ответа по той же
// причине). ОПРЕДЕЛЁННЫЙ ответ не-Pinned или определённое «не плейсхолдер» —
// сессия снята: следующая джоба файла не находит сессию (монолит) и не
// создаёт новую (файл не pinned). Отказ запроса состояния (ошибка, путь не
// раскрыт — definite=false) — сессия остаётся до следующей проверки:
// активную гидрацию не рвём из-за отказавшего запроса (design.md D2).
func (p *Provider) watchOnTheFlyPin(job *cfapi.FetchDataJob, sess *hydrationSession) {
	go func() {
		path := p.onTheFlyPathOf(job)
		pinned, definite := p.pinnedStillOf(path)
		if path == "" || pinned || !definite {
			logger.Debugf("FETCH_DATA fileID=%d: on-the-fly pin-probe keep session [%d,%d) path=%q pinned=%t definite=%t", job.FileID, sess.start, sess.end, path, pinned, definite)
			return
		}
		p.hydration.remove(job.FileKey, sess)
		logger.Debugf("FETCH_DATA fileID=%d: on-the-fly pin-probe dropped session [%d,%d): file is no longer pinned", job.FileID, sess.start, sess.end)
	}()
}

// onTheFlyPathOf — локальный путь плейсхолдера для pin-операций сессии-на-
// лету (создание и асинхронная проверка): NormalizedPath задания (прод:
// полный путь sync root — тот же путь, что у STANDARD-запроса FETCH-пробы)
// или индекс (inode → fs-путь → путь под sync root). Пустая строка — путь
// не раскрыт ни одним источником: сессия не создаётся; существующая —
// остаётся до проверки, которая путь раскроет. Второй ступени readFetch
// (ResolveIno с подъёмом по родителям) здесь нет: это meta-I/O, на пути
// создания лишний (пин-гидрация таргетирует плейсхолдеры из индекса), а
// асинхронная проверка просто оставляет сессию.
func (p *Provider) onTheFlyPathOf(job *cfapi.FetchDataJob) string {
	if job.Path != "" {
		return job.Path
	}
	if p.idx == nil {
		return ""
	}
	if rel, ok := p.idx.Path(job.FileID); ok {
		return localJoin(p.root, rel)
	}
	return ""
}

// pinnedSizeOf — pin-факт и логический размер плейсхолдера для создания
// сессии-на-лету: STANDARD-запрос (PinState; ответ «не плейсхолдер» —
// определённый) и Lstat (S_p — размер метаданных фильтра, те же источники,
// что у osStore.Hydrate). Единственный синхронный запрос состояния на пути
// ответа — раз на файл, до регистрации сессии (см. sessionOnTheFly).
// Ошибка/не плейсхолдер/каталог — (false, 0): сессии-на-лету быть не должно.
func (p *Provider) pinnedSizeOf(path string) (bool, int64) {
	info, isPlaceholder, err := p.store.StandardInfoOf(path)
	if err != nil || !isPlaceholder || info.PinState != cfapi.PinStatePinned {
		return false, 0
	}
	size, _, isDir, err := p.store.StatOf(path)
	if err != nil || isDir {
		return false, 0
	}
	return true, size
}

// pinnedStillOf — pin ещё активен? Вызывается ТОЛЬКО из асинхронной
// проверки watchOnTheFlyPin (после терминала джобы) — синхронных запросов
// состояния на пути ответа нет. Возврат (pinned, definite): definite=true —
// ответ ПОЛУЧЕН и определён (в т.ч. определённое «не плейсхолдер» —
// StandardInfoOfPath по сентинелу); definite=false — отказ запроса или
// нераскрытый путь, ответа нет. Снимает сессию только вызывающий при
// !pinned && definite; при отказе сессия остаётся (design.md D2 — активную
// гидрацию не рвём из-за отказавшего запроса состояния).
func (p *Provider) pinnedStillOf(path string) (pinned, definite bool) {
	if path == "" {
		return false, false
	}
	info, isPlaceholder, err := p.store.StandardInfoOf(path)
	if err != nil {
		return false, false
	}
	if !isPlaceholder {
		return false, true
	}
	return info.PinState == cfapi.PinStatePinned, true
}

// fetchPathOf — резолв пути задания по inode: карта индекса, промах —
// ResolveIno с подъёмом по родителям (U12). Общий для readFetch и хука
// агрегации (change add-fetch-aggregator): агрегатору путь нужен ДО решения
// об открытии — буферные попадания открывать backend не должны. ResolveIno
// кеширует найденный путь в карту — стоимость на джобу после первого промаха
// сводится к lookup.
func (p *Provider) fetchPathOf(ctx context.Context, fileID uint64) (string, bool) {
	path, ok := p.idx.Path(fileID)
	if !ok {
		path, ok = p.idx.ResolveIno(ctx, fileID)
	}
	return path, ok
}

// openFetchFile — общий хелпер открытия backend fetch-путей (change
// add-fetch-aggregator, design.md D3): резолв пути (fetchPathOf) и Open через
// fbackend (MODE_MASK_R — FEK-семантика по построению). Возврат: mctx
// (Cancel — на вызывающем, после Close), открытый файл, путь. status !=
// StatusSuccess — diag.readErr и логи выставлены здесь: путь не разрешился →
// StatusObjectNameNotFound, Open отказал → StatusFromErrno(errno).
func (p *Provider) openFetchFile(ctx context.Context, job *cfapi.FetchDataJob, diag *fetchDiag) (mctx meta.Context, f fetchFile, path string, status cfapi.NTStatus) {
	path, ok := p.fetchPathOf(ctx, job.FileID)
	if !ok {
		logger.Warnf("FETCH_DATA fileID=%d: path not resolved (index miss, no parent chain)", job.FileID)
		diag.readErr = errors.New("path not resolved (index miss, no parent chain)")
		return nil, nil, "", cfapi.StatusObjectNameNotFound
	}
	mctx = meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	// Точка таймлайна FETCH «открытие backend» (задача 1.2): длительность Open
	// отделяет медленный backend (H4) от медленного провайдера (H1/H3).
	openStart := time.Now()
	f, errno := p.fbackend.Open(mctx, path)
	openDur := time.Since(openStart).Truncate(time.Millisecond)
	if errno != 0 {
		logger.Debugf("FETCH_DATA fileID=%d path=%s: backend open failed after %s: errno=%d (class=%s)", job.FileID, path, openDur, errno, filterErrorClassOf(errno))
		diag.readErr = errno
		return mctx, nil, path, cfapi.StatusFromErrno(errno)
	}
	logger.Debugf("FETCH_DATA fileID=%d path=%s: backend open in %s", job.FileID, path, openDur)
	diag.fsPath = path // change fix-cfapi-fetch-fail-fast: Path метки «битый»
	return mctx, f, path, cfapi.StatusSuccess
}

// fetchOrRead — обслуживание джобы: окно агрегации (change
// add-fetch-aggregator) или монолит readFetch. Гварды агрегатора (D7):
// сессии нет, отмены нет, ключ файла раскрыт, границы корректны и
// len < B — иначе прежний монолит без изменений (I6). yld — хук уступки
// полос (nil — вне полос/тесты; добирается до readFetchPortioned). run —
// часы прогресса выполнения (progress/abandon, design.md D1/D2). gate —
// ожидание выдачи запроса гидратации требования «весь файл» (change
// fix-cfapi-whole-file-single-read): nil — ранней задачи нет, ожидания нет;
// ожидание стоит до возврата ответа агрегатора.
func (p *Provider) fetchOrRead(ctx context.Context, job *cfapi.FetchDataJob, diag *fetchDiag, sess *hydrationSession, yld func() bool, run *fetchRun, gate *wholeFileGate) (cfapi.NTStatus, []byte, int64, int64, func()) {
	// Мгновенный отказ по метке «битый» (change fix-cfapi-fetch-fail-fast,
	// design.md D6): без Open, без чтения, без буфера и без агрегатора —
	// общий путь ответа (I1/I7).
	if diag.broken != nil {
		return cfapi.StatusObjectNameNotFound, nil, 0, 0, func() {}
	}
	if sess == nil && p.fetchAgg != nil && !job.Cancel.Load() && job.FileKey != 0 &&
		job.RequiredOffset >= 0 && job.RequiredLength > 0 && job.RequiredLength < p.fetchAgg.windowBytes() {
		status, buf, length, release, ok := p.fetchAggAnswer(ctx, job)
		if ok {
			// diag.bytes — для терминальной FETCH_JOB (change
			// add-fetch-diagnostics): байты джобы известны здесь.
			diag.bytes = length
			if gate != nil {
				// Ожидание выдачи до возврата ответа агрегатора (change
				// fix-cfapi-whole-file-single-read): после ожидания —
				// перепроверка abandon и отмены, как в монолите (ответ
				// агрегатора ещё не передан фильтру — отмена покрывает всё
				// задание, данных доставлено 0).
				gate.await()
				if run.isAbandoned() {
					return abandonAnswer(run, diag, 0, release)
				}
				if job.Cancel.Load() {
					logger.Debugf("FETCH_DATA fileID=%d: canceled after %d of %d bytes", job.FileID, 0, job.RequiredLength)
					diag.cancel.Store(true)
					logger.Debugf("%s", fetchCancelText(job))
					return cfapi.StatusCloudFileRequestCanceled, nil, 0, 0, release
				}
			}
			return status, buf, length, 0, release
		}
	}
	return p.readFetch(ctx, job, diag, sess, yld, run, gate)
}

// fetchAggAnswer — ответ джобы из окна агрегации: буфер — из пула
// (страница-выровненный, U4), байты — из окна (serve копирует в буфер джобы;
// буфер окна никогда не уходит в TransferData, design.md D1). ok=false —
// агрегатор не взял джобу (buf возвращён пулу) — вызывающий идёт в readFetch.
func (p *Provider) fetchAggAnswer(ctx context.Context, job *cfapi.FetchDataJob) (cfapi.NTStatus, []byte, int64, func(), bool) {
	a := p.fetchAgg
	path, ok := p.fetchPathOf(ctx, job.FileID)
	if !ok {
		return 0, nil, 0, nil, false // монолит ответит NotFound по своим логам
	}
	buf, release := p.bufs.Get(int(job.RequiredLength))
	if buf == nil {
		return 0, nil, 0, nil, false
	}
	open := func(octx context.Context) (fetchFile, error) {
		mctx := meta.WrapWithCancel(octx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
		defer mctx.Cancel()
		f, errno := p.fbackend.Open(mctx, path)
		if errno != 0 {
			return nil, errno
		}
		return f, nil
	}
	outcome := a.serve(ctx, job.FileKey, job.FileID, 0, job.RequiredOffset, job.RequiredLength, buf, open)
	if outcome == aggMiss {
		release()
		return 0, nil, 0, nil, false
	}
	return cfapi.StatusSuccess, buf, job.RequiredLength, release, true
}

// readFetch читает данные задания: путь по inode (индекс, промах —
// ResolveIno с подъёмом по родителям, U12), чтение fetchBackend порциями
// не больше fetchBlock с проверкой job.Cancel между порциями. Возвращает
// (статус, буфер, длину, доставлено, release): успех монолита —
// StatusSuccess с buf[:length]; любой отказ — код статуса с nil-буфером.
// delivered > 0 — сессионная джоба доставлялась порциями (C4): length —
// суммарно доставленное, буфера нет, финальный ответ вызывающего покрывает
// только остаток (I4). Буфер берётся из пула (страница-выровненный
// VirtualAlloc); release возвращает его пулу — вызывающий ОБЯЗАН вызвать
// release после ответа фильтру (страницы не должны
// освободиться/переиспользоваться до CfExecute). sess — сессия явной
// гидратации файла (nil — вне сессий; lookup выполнен в serveFetchJob
// перед widening-решением — здесь же задаёт порционный режим). diag (change
// add-fetch-diagnostics) копит счётчики порций и причину отмены; yielded —
// уступка полос (change add-fetch-priority-lanes). yld — хук уступки
// (nil — поведение прежнее), добирается до порционного пути. run — часы
// прогресса (change add-fetch-worker-release-antihang, design.md D1/D2):
// Pread с n > 0 перезаряжает их (progress), abandon проверяется до Open,
// после Open, перед каждым Pread и после него (порядок после Pread:
// СНАЧАЛА abandon, ЗАТЕМ ветка ошибки чтения). gate — ожидание выдачи
// запроса гидратации требования «весь файл» (change
// fix-cfapi-whole-file-single-read): nil-safe, ожидание — до возврата
// успеха монолита.
func (p *Provider) readFetch(ctx context.Context, job *cfapi.FetchDataJob, diag *fetchDiag, sess *hydrationSession, yld func() bool, run *fetchRun, gate *wholeFileGate) (cfapi.NTStatus, []byte, int64, int64, func()) {
	noRelease := func() {}
	// Отмена до начала работы (задание могло быть отменено в очереди).
	if job.Cancel.Load() {
		logger.Debugf("FETCH_DATA fileID=%d: canceled before start", job.FileID)
		// FETCH_CANCEL до отмены джобы + cause=filter-cancel на терминальной
		// записи (change add-fetch-diagnostics, задача 2.1/2.2).
		diag.cancel.Store(true)
		logger.Debugf("%s", fetchCancelText(job))
		return cfapi.StatusCloudFileRequestCanceled, nil, 0, 0, noRelease
	}
	// Границы диапазона — до проверки длины: отрицательный offset при
	// RequiredLength == 0 в противном случае отвечал бы успехом.
	if job.RequiredOffset < 0 || job.RequiredLength < 0 {
		diag.readErr = errors.New("invalid required range")
		return cfapi.StatusCloudFileInvalidRequest, nil, 0, 0, noRelease
	}
	if job.RequiredLength == 0 {
		return cfapi.StatusSuccess, nil, 0, 0, noRelease
	}
	// Порционный режим крупных джоб (change add-explicit-self-hydration, C4
	// — сессии; итерация 3б add-fetch-aggregator — несессионные гиганты):
	// джоба крупнее P держит буфер не больше порции и доставляется порциями
	// ≤ P немедленным TransferData — каждая порция сбрасывает практический
	// таймаут фильтра (120 с): монолит read-all-then-answer гигантской джобы
	// на просадке бэкенда клинился таймаутом с потерей всех прочитанных
	// байтов (батчи mount-progress pass len=61-78 МиБ). Память на джобу
	// ограничена P даже для гигантских диапазонов (I4/M3).
	portionCap := job.RequiredLength
	if job.RequiredLength > hydrationPortion {
		portionCap = hydrationPortion
	}
	buf, release := p.bufs.Get(int(portionCap))
	if buf == nil {
		diag.readErr = errors.New("no buffer for required length")
		return cfapi.StatusInsufficientResources, nil, 0, 0, noRelease
	}
	// Abandon до Open (design.md «Changes»): часы истекли до открытия
	// backend — открывать нечего, ответ отмены на весь диапазон.
	if run.isAbandoned() {
		return abandonAnswer(run, diag, 0, release)
	}
	mctx, f, path, status := p.openFetchFile(ctx, job, diag)
	if mctx != nil {
		defer mctx.Cancel()
	}
	// Close-defer ДО abandon-проверки (ревью MINOR 5): abandon после Open не
	// оставляет открытый хендл backend (Close — на выходе любым путём).
	if status == cfapi.StatusSuccess {
		defer func() {
			if errno := f.Close(mctx); errno != 0 {
				logger.Warnf("FETCH_DATA %s: close: %v", path, errno)
			}
		}()
	}
	// Abandon после Open — ДО ветки ошибки чтения (design.md): ошибка
	// отменённого backend-вызова не уходит в терминал phase=failed.
	if run.isAbandoned() {
		return abandonAnswer(run, diag, 0, release)
	}
	if status != cfapi.StatusSuccess {
		return status, nil, 0, 0, release
	}
	// Джоба крупнее порции (сессионная или несессионная) — порционная
	// доставка (change add-explicit-self-hydration, C4; итерация 3б):
	// буфер уже размера P (см. portionCap), каждая порция доставляется
	// немедленно; отказ/отмена покрывает только остаток.
	if portionCap < job.RequiredLength {
		return p.readFetchPortioned(mctx, job, diag, f, path, buf, release, yld, run, gate)
	}
	done := int64(0)
	readStart := time.Now()
	for done < job.RequiredLength {
		// Отмена (CANCEL_FETCH_DATA) — между порциями (design.md D7,
		// задача 3.3): ответ статусом отмены, буфер вернёт release().
		if job.Cancel.Load() {
			logger.Debugf("FETCH_DATA fileID=%d: canceled after %d of %d bytes", job.FileID, done, job.RequiredLength)
			// FETCH_CANCEL до отмены джобы + cause=filter-cancel на
			// терминальной записи (change add-fetch-diagnostics).
			diag.cancel.Store(true)
			logger.Debugf("%s", fetchCancelText(job))
			return cfapi.StatusCloudFileRequestCanceled, nil, 0, 0, release
		}
		// Abandon перед каждым Pread (design.md «Changes»).
		if run.isAbandoned() {
			return abandonAnswer(run, diag, 0, release)
		}
		end := done + fetchBlock
		if end > job.RequiredLength {
			end = job.RequiredLength
		}
		portion := buf[done:end]
		diag.lastPiece = time.Now() // старт порции — для pieceMs (design.md D1)
		n, err := f.Pread(mctx, portion, job.RequiredOffset+done)
		if n < 0 {
			n = 0
		}
		if n < len(portion) {
			// Короткое чтение: хвост обнуляется — буфер из пула может
			// содержать данные предыдущего задания (чужие байты не должны
			// уйти фильтру; страницы VirtualAlloc нулевые только при первой
			// фиксации).
			clear(portion[n:])
		}
		// Abandon после Pread — ДО ветки ошибки чтения (design.md):
		// ошибка отменённого backend-вызова не уходит в терминал
		// phase=failed cause=other. Доказательство отсутствия объекта
		// (change fix-cfapi-fetch-fail-fast, поток В) переживает abandon:
		// метка будет поставлена после ответа отмены.
		if run.isAbandoned() {
			if cause := fetchMissingCause(f, err); cause != nil {
				diag.missing = cause
			}
			return abandonAnswer(run, diag, 0, release)
		}
		if err != nil {
			// Ошибка чтения backend — один CfExecute с кодом отказа
			// (задача 3.4), процесс жив. Точка таймлайна «чтение backend»:
			// длительность до ошибки и класс (задача 1.2).
			logger.Debugf("FETCH_DATA fileID=%d path=%s: read error after %s of %d bytes: %v (class=%s)", job.FileID, path, time.Since(readStart).Truncate(time.Millisecond), done, err, filterErrorClassOf(err))
			status, missing := fetchReadFailure(f, err)
			diag.readErr = err
			diag.missing = missing
			return status, nil, 0, 0, release
		}
		if n == 0 {
			// Нет прогресса без ошибки — конец данных (defensive; Pread
			// обычно возвращает io.EOF).
			diag.readErr = io.EOF
			return cfapi.StatusEndOfFile, nil, 0, 0, release
		}
		// Прогресс чтения (design.md D2): Pread вернул n > 0 — backend
		// отдаёт данные, часы перезаряжаются на актуальный предел.
		run.progress(int64(n), false)
		done += int64(n)
		diag.bytes = done
		diag.pieces++
		// FETCH_JOB phase=piece (change add-fetch-diagnostics, design.md
		// D2/D5): после каждой успешной порции multi-piece задания — одна
		// запись на порцию (задание с len не больше fetchBlock — без piece).
		if job.RequiredLength > fetchBlock {
			p.logFetchJob(job, "piece", diag, nil, time.Now())
		}
	}
	// Точка таймлайна FETCH «чтение backend» (задача 1.2): порции и
	// длительность чтения — медленный backend (H4) виден отдельно от
	// ожидания очереди и ответа TRANSFER.
	logger.Debugf("FETCH_DATA fileID=%d path=%s: read %d of %d bytes in %s", job.FileID, path, done, job.RequiredLength, time.Since(readStart).Truncate(time.Millisecond))
	if gate != nil {
		// Ожидание выдачи запроса гидратации до первого ответа с данными
		// (change fix-cfapi-whole-file-single-read): чтение шло параллельно,
		// воркер задержан один раз. После ожидания — перепроверка abandon и
		// отмены, как в итерациях монолита.
		gate.await()
		if run.isAbandoned() {
			return abandonAnswer(run, diag, 0, release)
		}
		if job.Cancel.Load() {
			logger.Debugf("FETCH_DATA fileID=%d: canceled after %d of %d bytes", job.FileID, done, job.RequiredLength)
			diag.cancel.Store(true)
			logger.Debugf("%s", fetchCancelText(job))
			return cfapi.StatusCloudFileRequestCanceled, nil, 0, 0, release
		}
	}
	return cfapi.StatusSuccess, buf, done, 0, release
}

// readFetchPortioned — порционная доставка сессионной джобы крупнее P
// (change add-explicit-self-hydration, дизайн C4, инвариант I4): читать
// порциями ≤ P (фрагментами fetchBlock — та же гранулярность diag) и
// немедленно доставлять каждую TRANSFER_DATA; CfExecute синхронный — буфер
// порции переиспользуется следующей (память на джобу ≤ P плюс backend-
// буфер). Отмена — между порциями: дальнейших доставок нет. Короткое чтение
// backend (конец данных раньше диапазона джобы) — джоба ошибкой; частичная
// порция НЕ доставляется (ни один TRANSFER_DATA не несёт байты за пределами
// доступных данных). Отказ покрывает только остаток — caller (serveFetch-
// Job) отвечает [off+delivered, off+len) кодом отказа (I4). buf — буфер
// порции из пула; release возвращает его пулу. yld — хук уступки полос
// (change add-fetch-priority-lanes, design.md D4, задача 2.1): перед
// КАЖДОЙ порцией LOW-джоба может уступить ждущей HIGH или паузе — тогда
// (diag.yielded=true) чтение прекращается ДО ответа ядру и caller
// возвращает errFetchYielded; nil-хук — поведение прежнее (все
// существующие вызовы). Внутри порции чтение не прерывается (non-goal:
// инкрементальный resume и отмена in-flight чтения вне скоупа). run — часы
// прогресса (change add-fetch-worker-release-antihang, design.md D2):
// Pread с n > 0 и успешная передача порции перезаряжают их; abandon
// проверяется перед каждым sub-Pread и после него, перед передачей порции
// и после неё (порядок после Pread: СНАЧАЛА abandon, ЗАТЕМ ветка ошибки).
// gate — ожидание выдачи запроса гидратации требования «весь файл» (change
// fix-cfapi-whole-file-single-read): nil-safe, ожидание — перед передачей
// ПЕРВОЙ порции.
func (p *Provider) readFetchPortioned(mctx meta.Context, job *cfapi.FetchDataJob, diag *fetchDiag, f fetchFile, path string, buf []byte, release func(), yld func() bool, run *fetchRun, gate *wholeFileGate) (cfapi.NTStatus, []byte, int64, int64, func()) {
	readStart := time.Now()
	delivered := int64(0)
	// Удержание отмены (change fix-cfapi-whole-file-resume, итерация 3,
	// design.md D20): одна Debug-запись event=cancel-held на джобу при
	// первом удержании.
	held := false
	for delivered < job.RequiredLength {
		// Отмена — между порциями (C4): текущая порция доводится до конца,
		// следующей доставки нет. Отмена сильнее уступки: ответ статусом
		// отмены — штатный терминал. Исключение (design.md D20): явная джоба
		// файла с задачей «весь файл» в работе и моложе предела удержания не
		// отвечает отменой — разрыв transferKey платформой сделал бы
		// соседние джобы фантомами; джоба доставляет до полного покрытия,
		// терминал — обычный completed. Запись FETCH_CANCEL (и diag.cancel)
		// не делается — детектор AV-stall видит неотменённую джобу (D21).
		if job.Cancel.Load() {
			if p.holdWholeFileCancel(job) {
				// Отметка «отмена удержана» (change
				// fix-cfapi-avstall-reject-after-hold, design.md D1): каждое
				// применение удержания продлевает её — повторные запросы
				// платформы и их отвержение следуют за ответом удержанной
				// джобы.
				p.noteWholeFileCancelHeld(job.FileID)
				if !held {
					held = true // локальная переменная функции: одна запись на джобу
					logger.Debugf("%s", fetchWholeResumeHoldText(job.FileID, job.FileSize, job.RequiredOffset, job.RequiredLength, delivered))
				}
			} else {
				logger.Debugf("FETCH_DATA fileID=%d: canceled after %d of %d bytes", job.FileID, delivered, job.RequiredLength)
				diag.cancel.Store(true)
				logger.Debugf("%s", fetchCancelText(job))
				return cfapi.StatusCloudFileRequestCanceled, nil, delivered, delivered, release
			}
		}
		// Abandon перед передачей порции и перед sub-Pread (design.md
		// «Changes»): часы истекли — чтение прекращается, ответ отмены
		// покрывает остаток от последней доставленной порции.
		if run.isAbandoned() {
			return abandonAnswer(run, diag, delivered, release)
		}
		// Точка уступки (change add-fetch-priority-lanes, задача 2.1):
		// решение планировщика — между порциями. Статус 0 здесь не
		// используется: caller обязан проверить diag.yielded до статуса.
		if yld != nil && yld() {
			diag.yielded = true
			logger.Debugf("FETCH_DATA fileID=%d: lane yield requested after %d of %d bytes", job.FileID, delivered, job.RequiredLength)
			return 0, nil, delivered, delivered, release
		}
		end := delivered + hydrationPortion
		if end > job.RequiredLength {
			end = job.RequiredLength
		}
		portionStart := job.RequiredOffset + delivered
		portionLen := end - delivered
		portion := buf[:portionLen]
		have := 0
		for have < len(portion) {
			sub := portion[have:]
			// Abandon перед sub-Pread (design.md «Changes»).
			if run.isAbandoned() {
				return abandonAnswer(run, diag, delivered, release)
			}
			diag.lastPiece = time.Now() // старт фрагмента — pieceMs (design.md D1)
			n, err := f.Pread(mctx, sub, job.RequiredOffset+delivered+int64(have))
			if n < 0 {
				n = 0
			}
			// Abandon после sub-Pread — ДО ветки ошибки чтения (design.md).
			// Доказательство отсутствия объекта переживает abandon
			// (change fix-cfapi-fetch-fail-fast, поток В).
			if run.isAbandoned() {
				if cause := fetchMissingCause(f, err); cause != nil {
					diag.missing = cause
				}
				return abandonAnswer(run, diag, delivered, release)
			}
			if err != nil {
				// Ошибка чтения backend — джоба ошибкой, доставленные порции
				// не перекрываются: финальный ответ caller'а покрывает
				// остаток (I4).
				logger.Debugf("FETCH_DATA fileID=%d path=%s: read error after %s of %d bytes: %v (class=%s)", job.FileID, path, time.Since(readStart).Truncate(time.Millisecond), delivered+int64(have), err, filterErrorClassOf(err))
				status, missing := fetchReadFailure(f, err)
				diag.readErr = err
				diag.missing = missing
				return status, nil, delivered, delivered, release
			}
			if n == 0 {
				// Короткое чтение backend (нет прогресса): конец данных
				// раньше диапазона джобы — частичная порция не доставляется.
				diag.readErr = io.EOF
				return cfapi.StatusEndOfFile, nil, delivered, delivered, release
			}
			// Прогресс чтения (design.md D2): фрагмент получен.
			run.progress(int64(n), false)
			have += n
			diag.bytes = delivered + int64(have)
			diag.pieces++
			// FETCH_JOB phase=piece — как в монолите (change
			// add-fetch-diagnostics): по фрагменту fetchBlock.
			if job.RequiredLength > fetchBlock {
				p.logFetchJob(job, "piece", diag, nil, time.Now())
			}
		}
		// Ожидание выдачи запроса гидратации до ПЕРВОЙ порции с данными
		// (change fix-cfapi-whole-file-single-read): чтение первой порции
		// шло параллельно выдаче; после ожидания — перепроверка abandon и
		// отмены теми же ветками, что в начале итерации.
		if gate != nil && delivered == 0 {
			gate.await()
			if run.isAbandoned() {
				return abandonAnswer(run, diag, delivered, release)
			}
			if job.Cancel.Load() {
				if p.holdWholeFileCancel(job) {
					p.noteWholeFileCancelHeld(job.FileID)
					if !held {
						held = true
						logger.Debugf("%s", fetchWholeResumeHoldText(job.FileID, job.FileSize, job.RequiredOffset, job.RequiredLength, delivered))
					}
				} else {
					logger.Debugf("FETCH_DATA fileID=%d: canceled after %d of %d bytes", job.FileID, delivered, job.RequiredLength)
					diag.cancel.Store(true)
					logger.Debugf("%s", fetchCancelText(job))
					return cfapi.StatusCloudFileRequestCanceled, nil, delivered, delivered, release
				}
			}
		}
		// Немедленная доставка порции (C4): фильтр получает данные регулярно
		// — снижен риск таймаута fetch на медленном потоке (R5).
		transferErr := p.store.TransferData(job.ConnectionKey, job.TransferKey, job.RequestKey, cfapi.StatusSuccess, portionStart, portionLen, portion)
		if transferErr != nil {
			logger.Warnf("FETCH_DATA fileID=%d: portion transfer status=%#x: %v", job.FileID, uint32(cfapi.StatusSuccess), transferErr)
			diag.readErr = fmt.Errorf("transfer portion [%d,%d): %w", portionStart, portionStart+portionLen, transferErr)
			return cfapi.StatusInternalError, nil, delivered, delivered, release
		}
		logger.Debugf("FETCH_DATA fileID=%d path=%s: portion delivered off=%d len=%d", job.FileID, path, portionStart, portionLen)
		// Прогресс передачи (design.md D2): порция доставлена фильтру —
		// часы перезаряжаются на предел простоя.
		run.progress(portionLen, true)
		delivered = end
		diag.bytes = delivered
		// Abandon после передачи порции (design.md «Changes»): доставленное
		// уже продвинуто — ответ покрывает ТОЛЬКО остаток (I4, без
		// перекрытия доставленной порции). На последней порции остатка нет —
		// abandonAnswer отвечает успехом (без Length=0).
		if run.isAbandoned() {
			return abandonAnswer(run, diag, delivered, release)
		}
	}
	// Вся джоба доставлена порциями (ревью MAJOR 1): часы остановлены —
	// финальный CfExecute у этой джобы отсутствует, abandon не может
	// превратить терминал completed в cancel-ответ.
	run.stopClock()
	logger.Debugf("FETCH_DATA fileID=%d path=%s: read %d of %d bytes in %s (portioned)", job.FileID, path, delivered, job.RequiredLength, time.Since(readStart).Truncate(time.Millisecond))
	return cfapi.StatusSuccess, nil, delivered, delivered, release
}

// initiatorOf — self-детект инициатора задания по совпадению ConnectionKey
// (задача 1.3, design.md D3): свой процесс = своё подключение. ProcessInfo в
// заданиях нет (thunk'и не маршаллят CFProcessInfo, ConnectFlags не требует —
// подключение RequireProcessInfo вне скоупа), поэтому единственный признак
// «FETCH к самому себе» (H1 самоблокировка через неявную гидрацию) —
// совпадение с ключом СВОЕГО подключения: он регистрируется в Connect и
// снимается в Start (ownConnKey) до запуска пулов — запись без гонок
// (горутины-читатели создаются после записи; Stop поле не трогает).
// Процессы-читатели не различаются: все чужие подключения — «foreign»
// (внутри чужого процесса читателей может быть много); механизм коммита
// FETCH-гидрации (change cfapi-fetch-hydration-commitment) адресуется ПУТЕМ
// (регистр needsResize, ключ lower fsPath), а не процессом инициатора —
// незакоммиченная гидрация обрабатывается на close-completion любого
// читателя.
func (p *Provider) initiatorOf(key cfapi.ConnectionKey) string {
	// Классификатор — чистая функция fetchInitiatorOf (change
	// add-fetch-diagnostics, задача 1.4): поведение на реальных колбэках
	// прежнее (ConnectionKey ненулевой всегда — unknown недостижим).
	return fetchInitiatorOf(key, p.ownConnKey)
}

// probeSkipForLiveHydration — пропуск пробы при живой гидратации файла
// (change add-fetch-worker-release-antihang, design.md D9): у FileID есть
// другие джобы между стартом выполнения и finish(). Счётчик живых джоб
// переоценивается в течение fetchProbeSkipGrace: ДЛЯЩАЯСЯ гидратация
// (застрявшая в backend-вызове или секундная параллельная джоба) остаётся
// занятой весь grace — проба пропускается БЕЗ открытия файла и без
// fetch-probe-failed; микросекундное перекрытие быстрых последовательных
// джоб того же файла разрешается затишьем внутри grace — проба выполняется.
// Вызов — в горутине пробы (вне воркер-пула): ожидание не задерживает ответ
// фильтру (уже передан) и слоты воркеров.
func (p *Provider) probeSkipForLiveHydration(job *cfapi.FetchDataJob) bool {
	if !p.fetchLiveBusy(job.FileID) {
		return false
	}
	deadline := time.Now().Add(fetchProbeSkipGrace)
	for p.fetchLiveBusy(job.FileID) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	return p.fetchLiveBusy(job.FileID)
}

// probeFetchMismatch — FETCH-проба (change cfapi-fetch-hydration-commitment,
// design.md): гидрация, начавшаяся на in-sync плейсхолдере с объявленным
// размером S_p, отличным от размера бэкенд-записи S_b, регистрируется в
// needsResize. Смена cfapi-delete-fetch-terminal (задача 2.1, ремонт P2):
// вызывается ПОСЛЕ ответа фильтру — в fire-and-forget горутине; раньше проба
// стояла в пути ответа до TransferData и её синхронный I/O по гидрируемому
// пути (STANDARD-запрос + Lstat) блокировался на локе фильтра (стенд 12.12:
// circular wait с FETCH). Только чтение метаданных (STANDARD-запрос через
// istore + свежий List каталога backend); при равных размерах ни записи в
// регистр, ни логов (D7). Любой отказ пробы — маркер fetch-probe-failed,
// регистр не трогается (спека «Ошибка чтения состояния на FETCH»). Возврат
// ошибки — только для маркера фазы probe-fail (change
// cfapi-delete-fetch-terminal, задача 1.1): поведение не меняется.
func (p *Provider) probeFetchMismatch(ctx context.Context, job *cfapi.FetchDataJob) error {
	// Без NormalizedPath (фильтр не прислал — поле опционально) пробовать не
	// по чему; без листера backend сравнение размеров невозможно (без data
	// path FETCH-заданий не бывает; тесты остаются без вызовов cldapi.dll).
	if job.Path == "" || p.backend == nil {
		return nil
	}
	// Проба адресует СУЩЕСТВУЮЩУЮ запись backend — путь канонизируется по
	// индексу (change fix-cfapi-backend-path-case), иначе List родителя по
	// регистру задания не находит запись и гидрация падает NoSuchKey-классом.
	fsPath := p.backendPathOf(p.fsPathOf(job.Path))
	if fsPath == "" || fsPath == "/" {
		return nil
	}
	facts, err := p.placeholderFactsOf(job.Path)
	if err != nil {
		logger.Warnf("FETCH_DATA fileID=%d path=%s: placeholder probe failed: %v fetch-probe-failed", job.FileID, fsPath, err)
		return err
	}
	be, berr := p.backendEntryStat(ctx, fsPath)
	if berr != nil {
		// Отказ свежего List — вторая половина пробы: тот же маркер, запись
		// не заводится (сверка размеров не состоялась).
		logger.Warnf("FETCH_DATA fileID=%d path=%s: backend entry probe failed: %v fetch-probe-failed", job.FileID, fsPath, berr)
		return berr
	}
	if facts.Declared == be.Size {
		return nil // горячий путь: размеры равны — ни записи, ни логов (D7)
	}
	// Регистр — только на in-sync плейсхолдере (D2): не in-sync несёт правку
	// пользователя, коммит по записи уничтожил бы её.
	if facts.InSync {
		p.needsResize.Record(strings.ToLower(fsPath), facts.Declared, be.Size)
	}
	logger.Infof("FETCH_DATA fileID=%d path=%s: declared=%d backend=%d insync=%v fetch-mismatch", job.FileID, fsPath, facts.Declared, be.Size, facts.InSync)
	return nil
}

// fetchStatusOf — ошибка Pread → NTSTATUS ответа TRANSFER_DATA (задача 3.4):
// context.Canceled — движок останавливается (ctx serve отменён, mctx с ним)
// — отменный статус, как при CANCEL_FETCH_DATA; io.EOF — конец данных
// (backend короче плейсхолдера — гонка с усечением); errno — таблица
// StatusFromErrno, остальное — STATUS_INTERNAL_ERROR.
func fetchStatusOf(err error) cfapi.NTStatus {
	if errors.Is(err, context.Canceled) {
		return cfapi.StatusCloudFileRequestCanceled
	}
	if errors.Is(err, io.EOF) {
		return cfapi.StatusEndOfFile
	}
	var eno syscall.Errno
	if errors.As(err, &eno) {
		return cfapi.StatusFromErrno(eno)
	}
	return cfapi.StatusInternalError
}

// fetchMissingCause — доказанное отсутствие объекта данных у файла джобы
// (change fix-cfapi-fetch-fail-fast, design.md D5): либо ошибка Pread несёт
// сентинел (подменные backend'ы тестов), либо файл раскрыл типизированную
// причину через ReadCause (*fs.File). nil — доказательства нет.
func fetchMissingCause(f fetchFile, err error) error {
	if errors.Is(err, utils.ErrObjectNotFound) {
		return err
	}
	if c, ok := f.(interface{ ReadCause() error }); ok {
		if cause := c.ReadCause(); errors.Is(cause, utils.ErrObjectNotFound) {
			return cause
		}
	}
	return nil
}

// fetchReadFailure — статус ответа и типизированная причина ошибки чтения:
// доказанное отсутствие объекта — StatusObjectNameNotFound, прочее —
// прежняя таблица fetchStatusOf.
func fetchReadFailure(f fetchFile, err error) (cfapi.NTStatus, error) {
	if cause := fetchMissingCause(f, err); cause != nil {
		return cfapi.StatusObjectNameNotFound, cause
	}
	return fetchStatusOf(err), nil
}

// fetchBroken — мгновенный отказ по метке «битый» (change
// fix-cfapi-fetch-fail-fast, design.md D6): заполняет diag.broken, пишет
// FETCH_BROKEN instant refusal (Warn в окне brokenRefusalLogInterval на
// inode, прочие — Debug) и глушит Warn терминальной FETCH_JOB в том же
// окне (diag.quietTerminal). Подхват надгробий CLI --clear — SyncIfDue
// (не чаще brokenSyncInterval) на пути запроса метки, без фонового опроса.
// FileID == 0 (джобы тестов) не помечается и не отказывает (I6 — критерий
// noteFetchOutcome).
func (p *Provider) fetchBroken(job *cfapi.FetchDataJob, diag *fetchDiag) bool {
	if job.FileID == 0 || p.broken == nil {
		return false
	}
	_ = p.broken.SyncIfDue() // подхват надгробий CLI --clear
	mark, ok := p.broken.LookupIno(job.FileID)
	if !ok {
		return false
	}
	diag.broken = &mark
	if p.broken.NoteRefusal(job.FileID) {
		logger.Warnf("%s", fetchBrokenRefusedText(job, mark))
	} else {
		logger.Debugf("%s", fetchBrokenRefusedText(job, mark))
		diag.quietTerminal = true // терминальная FETCH_JOB — на Debug
	}
	return true
}

// markPlaceholderBroken — постановка метки «битый» после ответа фильтру
// (change fix-cfapi-fetch-fail-fast, design.md D6): Warn FETCH_BROKEN ровно
// один раз на inode — при первой постановке; отказ журнала не теряет метку
// (провайдер логирует «mark not persisted»); окна агрегации файла с
// недостающими данными сбрасываются; сироты чистятся.
func (p *Provider) markPlaceholderBroken(job *cfapi.FetchDataJob, diag *fetchDiag) {
	if job.FileID == 0 || p.broken == nil || diag.missing == nil {
		return
	}
	mark := BrokenMark{
		Ino:    job.FileID,
		Path:   diag.fsPath,
		Reason: BrokenReasonObjectMissing,
		Since:  time.Now(),
		Detail: truncateRunes(diag.missing.Error(), brokenDetailMax),
	}
	added, err := p.broken.Mark(mark)
	switch {
	case err != nil:
		logger.Warnf("%s (mark not persisted: %v)", fetchBrokenMarkedText(job, mark), err)
	case added:
		logger.Warnf("%s", fetchBrokenMarkedText(job, mark))
	}
	if p.fetchAgg != nil {
		p.fetchAgg.resetByIno(job.FileID) // окна файла с недостающими данными не нужны
	}
	p.pruneBroken()
}
