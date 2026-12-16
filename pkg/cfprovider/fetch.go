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
// (реестр активных заданий диспетчера, адресация (TransferKey, RequestKey));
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
	// Эффективный сторожевой интервал при старте (change
	// add-fetch-watchdog-timeout, design.md D6): подстрока для grep —
	// «fetch watchdog timeout»; токен fetch-watchdog строка НЕ содержит
	// (не мешать счёту предупреждений watchdog'а).
	logger.Infof("hydration pool: workers=%d, fetch watchdog timeout %s", p.fetchWorkers, p.fetchWatchdogTimeout)
	// Полосы приоритетов (change add-fetch-priority-lanes): nil — legacy
	// FIFO (существующее поведение, спека «legacy-режим»).
	lanes := p.newFetchLanesIfEnabled()
	if lanes != nil {
		// Выброшенные при выборке отменённые джобы (отмена до взятия
		// воркером) минуют handleFetchData — здесь повторяются оба его
		// отменных действия (fetchLanesOnDrop).
		lanes.onDrop = p.fetchLanesOnDrop(d)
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

// fetchWorker — воркер пула гидратации (legacy FIFO): задание из очереди
// FETCH_DATA → handleFetchData. Остановка — отмена ctx или закрытие stop
// (воркер дорабатывает текущее задание — каждый получает ровно один ответ).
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
		handleFetchData(ctx, p, job)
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
// lanes, design.md D1): acquire → handleFetchData (с yld-хуком уступки
// между порциями) → done либо yieldBack + повторный acquire
// (afterYield — симметрия учёта yielding). Остановка — отмена ctx,
// закрытие stop или lanes.stop(): каждый выход воркера гасит планировщик
// (идемпотентно — design.md, инварианты); джоба, уступить-цикл которой
// прерван остановкой, остаётся неотвеченной — при остановке пула это
// допустимо (существующее поведение: воркер дорабатывает текущее задание).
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
		err := handleFetchData(ctx, p, lj.job, func() bool {
			return lanes.shouldYield(lj)
		})
		if errors.Is(err, errFetchYielded) {
			lanes.yieldBack(lj)
			afterYield = true
			continue
		}
		lanes.done(lj)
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

// handleFetchData обслуживает одно задание гидрации: разрешение inode →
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
// Возврат errFetchYielded (change add-fetch-priority-lanes, design.md D4,
// задача 2.2): yld-хук (полосы приоритетов) попросил уступить между
// порциями readFetchPortioned — джоба возвращается в хвост LOW БЕЗ ответа
// ядру, без терминальной записи и без учёта done/failed; воркер после
// yieldBack обслужит её заново. Хук опционален (вариадик): все
// существующие вызовы — монолитный путь без уступок.
func handleFetchData(ctx context.Context, p *Provider, job *cfapi.FetchDataJob, yld ...func() bool) error {
	var yldFn func() bool
	if len(yld) > 0 {
		yldFn = yld[0]
	}
	// Датчик активной гидрации (change add-progress-markers): инкремент на
	// срок ответа фильтру; декремент — в finish, вместе с Complete (до
	// старта асинхронной пробы — проба активностью сессии не считается).
	p.progress.hydrateActive.Add(1)
	// Фаза сессии для сторожа (задача 2.3): атомарная строка, обновляется
	// перед каждым маркером фазы; сторож читает её без блокировок.
	var phase atomic.Value // string
	phase.Store("accepted")
	// Терминал сессии (задачи 2.1/2.3): ровно один раз — при завершении
	// ОТВЕТА (после TransferData), до старта асинхронной пробы; defer —
	// страховка от паники: задание снято с учёта, датчик активности не течёт.
	var finished atomic.Bool
	finish := func() {
		if finished.CompareAndSwap(false, true) {
			p.progress.hydrateActive.Add(-1)
			if d, ok := p.dispatch.(*cfapi.Dispatcher); ok {
				d.Complete(job)
			}
		}
	}
	defer finish()
	// Диагностика задания (change add-fetch-diagnostics, design.md D1/D2):
	// счётчики порций и признак отмены; создаётся ДО сторожевого таймера —
	// watchdog помечает diag.watchdog для cause на терминальной записи.
	diag := &fetchDiag{start: time.Now()}
	// Сторожевой таймер сессии (задача 2.3): time.AfterFunc не блокирует
	// горячий путь и не держит воркер; при срабатывании — Warn с фазой,
	// на которой сессия остановлена, и путём. Останавливается в момент
	// терминала; finished-проверка гасит гонку срабатывания с терминалом.
	watchdog := time.AfterFunc(p.fetchWatchdogTimeout, func() {
		if finished.Load() {
			return // терминал достигнут в гонке со срабатыванием таймера
		}
		// Причина «watchdog» на терминальной записи (design.md D3): сеттинг
		// до логирования; таймер warn-only, прерывания не выполняет.
		diag.watchdog.Store(true)
		ph, _ := phase.Load().(string)
		logger.Warnf("fetch-watchdog path=%s fileID=%d: no terminal answer within %s (last phase=%s)", job.Path, job.FileID, p.fetchWatchdogTimeout, ph)
	})
	defer watchdog.Stop()
	// Инструментирование пробы U3 (этап 3): FileIdentity передаётся в
	// параметрах FETCH_DATA — задание логируется целиком (Debug). Точка
	// таймлайна FETCH «получение колбэка» (задача 1.2) + идентичность
	// инициатора (задача 1.3): initiator=self — FETCH к самому себе
	// (совпадение ConnectionKey; ProcessInfo в заданиях нет — thunk'и не
	// маршаллят CFProcessInfo), прямой признак H1 самоблокировки.
	logger.Debugf("FETCH_DATA: transferKey=%d requestKey=%d fileID=%d off=%d len=%d optional=%d+%d flags=%#x initiator=%s conn=%d path=%q",
		job.TransferKey, job.RequestKey, job.FileID, job.RequiredOffset, job.RequiredLength,
		job.OptionalOffset, job.OptionalLength, job.Flags, p.initiatorOf(job.ConnectionKey), job.ConnectionKey.Internal, job.Path)
	started := time.Now()
	// Маркер фазы «чтение backend» (change cfapi-delete-fetch-terminal,
	// задача 1.1): границы фаз для локализации park-point (design.md) —
	// P1 = нет этого маркера после принятого колбэка.
	phase.Store("read")
	logger.Debugf("fetch %s: fetch-phase=read off=%d len=%d", job.Path, job.RequiredOffset, job.RequiredLength)
	// FETCH_JOB phase=started (change add-fetch-diagnostics, design.md D2):
	// перед readFetch; inflight считает начатые и не завершённые задания —
	// инкремент здесь (в записи задание учтено), декремент defer'ом.
	p.fetchInflight.Add(1)
	defer p.fetchInflight.Add(-1)
	p.logFetchJob(job, "started", diag, nil, time.Now())
	// Сессия явной гидратации (change add-explicit-self-hydration, дизайн
	// C2): widening-решение ДО чтения backend — RESTART отвечает без данных,
	// платформа пере-запрашивает гидратацию своими порциями. served считает
	// каждую обслуженную джобу сессии (HYDRATE_SUMMARY, T7); observe гасит
	// расширение при неэффективности платформы; guard'ы — в widening.
	// Отменённая джоба (спека «Отмена гидратации» — SoT
	// domain-cfapi-provider) widening НЕ получает: проваливается в readFetch
	// с его cancel-веткой — cancel-ответ, а не рестарт.
	sess := p.hydration.lookup(job.FileKey, job.RequiredOffset)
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
	if sess == nil && !job.Cancel.Load() && p.initiatorOf(job.ConnectionKey) == "self" {
		sess = p.sessionOnTheFly(job)
	}
	if sess != nil && !job.Cancel.Load() {
		sess.served()
		sess.observe(job.RequiredOffset, job.RequiredLength)
		if ok, n := sess.widening(job.RequiredOffset, job.RequiredLength); ok {
			phase.Store("restart")
			logger.Debugf("fetch %s: fetch-phase=restart off=%d len=%d block=%d", job.Path, job.RequiredOffset, job.RequiredLength, n)
			restarts, budget := sess.restartStats()
			logger.Debugf("%s", fetchRestartText(job, n, restarts, budget))
			rerr := p.store.RestartHydration(job.ConnectionKey, job.TransferKey, job.RequestKey, job.FileIdentity, cfapi.OperationRestartHydrationFlagNone)
			term := &fetchTerm{status: cfapi.StatusSuccess, respLen: 0}
			if rerr != nil {
				// CfExecute отверг рестарт: ответа у фильтра нет — исходный
				// запрос завершится таймаутом фильтра и пере-запросом; отказ
				// учитывается как неудачная гидрация (change
				// add-progress-markers) и логируется.
				logger.Warnf("FETCH_DATA fileID=%d: restart hydration failed: %v", job.FileID, rerr)
				p.progress.hydrateFailed.Add(1)
				if hr, ok := hresultOfErr(rerr); ok {
					term.hresult = hr
					term.hrFail = true
				}
				term.errText = rerr.Error()
			}
			// Терминальная FETCH_JOB phase=restarted (C7): данных джоба не
			// несла — bytes=0, respLen=0; сессия видна в session=on.
			p.logFetchJob(job, "restarted", diag, term, time.Now())
			// Асинхронная проверка pin — и на RESTART-пути (change
			// add-session-on-the-fly): без неё unpin между рестартами не
			// снимал бы сессию никогда (ранний return минует post-finish
			// watcher ниже).
			if sess.isOnTheFly() {
				p.watchOnTheFlyPin(job, sess)
			}
			return nil
		}
	}
	// Обслуживание джобы: окно агрегации (change add-fetch-aggregator,
	// guard «session == nil && len < B» в fetchOrRead) или прежний монолит.
	status, buf, length, delivered, release := p.fetchOrRead(ctx, job, diag, sess, yldFn)
	// Уступка полосы (change add-fetch-priority-lanes, design.md D4, задача
	// 2.2): джоба вернётся в хвост LOW и будет обслужена заново — ответа
	// ядру НЕТ, терминальной записи НЕТ, учёта done/failed НЕТ. Complete не
	// вызывается: реестр активных заданий диспетчера должен видеть джобу —
	// CANCEL_FETCH_DATA адресуется по нему, пока джоба ждёт в полосе.
	// Буфер недоставленной порции возвращён пулу немедленно (CfExecute для
	// него не будет); датчик активности снимается — джоба не читается.
	if diag.yielded {
		logger.Debugf("FETCH_DATA fileID=%d: yielded back to low lane after %d of %d bytes", job.FileID, diag.bytes, job.RequiredLength)
		release()
		if finished.CompareAndSwap(false, true) {
			p.progress.hydrateActive.Add(-1)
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
	go func() {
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
// nil: текущее поведение (монолит).
func (p *Provider) sessionOnTheFly(job *cfapi.FetchDataJob) *hydrationSession {
	if job.FileKey == 0 || job.RequiredOffset < 0 {
		return nil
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
	return mctx, f, path, cfapi.StatusSuccess
}

// fetchOrRead — обслуживание джобы: окно агрегации (change
// add-fetch-aggregator) или монолит readFetch. Гварды агрегатора (D7):
// сессии нет, отмены нет, ключ файла раскрыт, границы корректны и
// len < B — иначе прежний монолит без изменений (I6). yld — хук уступки
// полос (nil — вне полос/тесты; добирается до readFetchPortioned).
func (p *Provider) fetchOrRead(ctx context.Context, job *cfapi.FetchDataJob, diag *fetchDiag, sess *hydrationSession, yld func() bool) (cfapi.NTStatus, []byte, int64, int64, func()) {
	if sess == nil && p.fetchAgg != nil && !job.Cancel.Load() && job.FileKey != 0 &&
		job.RequiredOffset >= 0 && job.RequiredLength > 0 && job.RequiredLength < p.fetchAgg.windowBytes() {
		status, buf, length, release, ok := p.fetchAggAnswer(ctx, job)
		if ok {
			// diag.bytes — для терминальной FETCH_JOB (change
			// add-fetch-diagnostics): байты джобы известны здесь.
			diag.bytes = length
			return status, buf, length, 0, release
		}
	}
	return p.readFetch(ctx, job, diag, sess, yld)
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
// гидратации файла (nil — вне сессий; lookup выполнен в handleFetchData
// перед widening-решением — здесь же задаёт порционный режим). diag (change
// add-fetch-diagnostics) копит счётчики порций и причину отмены; yielded —
// уступка полос (change add-fetch-priority-lanes). yld — хук уступки
// (nil — поведение прежнее), добирается до порционного пути.
func (p *Provider) readFetch(ctx context.Context, job *cfapi.FetchDataJob, diag *fetchDiag, sess *hydrationSession, yld func() bool) (cfapi.NTStatus, []byte, int64, int64, func()) {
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
	mctx, f, path, status := p.openFetchFile(ctx, job, diag)
	if mctx != nil {
		defer mctx.Cancel()
	}
	if status != cfapi.StatusSuccess {
		return status, nil, 0, 0, release
	}
	defer func() {
		if errno := f.Close(mctx); errno != 0 {
			logger.Warnf("FETCH_DATA %s: close: %v", path, errno)
		}
	}()
	// Джоба крупнее порции (сессионная или несессионная) — порционная
	// доставка (change add-explicit-self-hydration, C4; итерация 3б):
	// буфер уже размера P (см. portionCap), каждая порция доставляется
	// немедленно; отказ/отмена покрывает только остаток.
	if portionCap < job.RequiredLength {
		return p.readFetchPortioned(mctx, job, diag, f, path, buf, release, yld)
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
		if err != nil {
			// Ошибка чтения backend — один CfExecute с кодом отказа
			// (задача 3.4), процесс жив. Точка таймлайна «чтение backend»:
			// длительность до ошибки и класс (задача 1.2).
			logger.Debugf("FETCH_DATA fileID=%d path=%s: read error after %s of %d bytes: %v (class=%s)", job.FileID, path, time.Since(readStart).Truncate(time.Millisecond), done, err, filterErrorClassOf(err))
			diag.readErr = err
			return fetchStatusOf(err), nil, 0, 0, release
		}
		if n == 0 {
			// Нет прогресса без ошибки — конец данных (defensive; Pread
			// обычно возвращает io.EOF).
			diag.readErr = io.EOF
			return cfapi.StatusEndOfFile, nil, 0, 0, release
		}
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
// доступных данных). Отказ покрывает только остаток — caller (handleFetch-
// Data) отвечает [off+delivered, off+len) кодом отказа (I4). buf — буфер
// порции из пула; release возвращает его пулу. yld — хук уступки полос
// (change add-fetch-priority-lanes, design.md D4, задача 2.1): перед
// КАЖДОЙ порцией LOW-джоба может уступить ждущей HIGH или паузе — тогда
// (diag.yielded=true) чтение прекращается ДО ответа ядру и caller
// возвращает errFetchYielded; nil-хук — поведение прежнее (все
// существующие вызовы). Внутри порции чтение не прерывается (non-goal:
// инкрементальный resume и отмена in-flight чтения вне скоупа).
func (p *Provider) readFetchPortioned(mctx meta.Context, job *cfapi.FetchDataJob, diag *fetchDiag, f fetchFile, path string, buf []byte, release func(), yld func() bool) (cfapi.NTStatus, []byte, int64, int64, func()) {
	readStart := time.Now()
	delivered := int64(0)
	for delivered < job.RequiredLength {
		// Отмена — между порциями (C4): текущая порция доводится до конца,
		// следующей доставки нет. Отмена сильнее уступки: ответ статусом
		// отмены — штатный терминал.
		if job.Cancel.Load() {
			logger.Debugf("FETCH_DATA fileID=%d: canceled after %d of %d bytes", job.FileID, delivered, job.RequiredLength)
			diag.cancel.Store(true)
			logger.Debugf("%s", fetchCancelText(job))
			return cfapi.StatusCloudFileRequestCanceled, nil, delivered, delivered, release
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
			diag.lastPiece = time.Now() // старт фрагмента — pieceMs (design.md D1)
			n, err := f.Pread(mctx, sub, job.RequiredOffset+delivered+int64(have))
			if n < 0 {
				n = 0
			}
			if err != nil {
				// Ошибка чтения backend — джоба ошибкой, доставленные порции
				// не перекрываются: финальный ответ caller'а покрывает
				// остаток (I4).
				logger.Debugf("FETCH_DATA fileID=%d path=%s: read error after %s of %d bytes: %v (class=%s)", job.FileID, path, time.Since(readStart).Truncate(time.Millisecond), delivered+int64(have), err, filterErrorClassOf(err))
				diag.readErr = err
				return fetchStatusOf(err), nil, delivered, delivered, release
			}
			if n == 0 {
				// Короткое чтение backend (нет прогресса): конец данных
				// раньше диапазона джобы — частичная порция не доставляется.
				diag.readErr = io.EOF
				return cfapi.StatusEndOfFile, nil, delivered, delivered, release
			}
			have += n
			diag.bytes = delivered + int64(have)
			diag.pieces++
			// FETCH_JOB phase=piece — как в монолите (change
			// add-fetch-diagnostics): по фрагменту fetchBlock.
			if job.RequiredLength > fetchBlock {
				p.logFetchJob(job, "piece", diag, nil, time.Now())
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
		delivered = end
		diag.bytes = delivered
	}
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
