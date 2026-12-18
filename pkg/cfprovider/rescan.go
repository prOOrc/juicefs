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

// Цикл reconciler'а (change fix-cfapi-write-meta-create, design.md §3,
// дефект D3): компенсирующий локальный rescan — запросы по переполнению
// буфера watcher'а, восстановлению watcher'а и росту счётчика отброшенных
// заданий диспетчера, коалесцирование и минимальный интервал между сканами,
// периодический страховочный скан; точечная сверка каталога по листингу hub
// (восстановление плейсхолдера после отказа пересоздания, дефект D4).
// Одновременно — не более одного скана; полный обход держит слот: запрос
// снимается до ближайшего периодического тика или следующего запроса.
//
// Запросы неблокирующие (безопасны до старта цикла и из тестов): флаг
// rescanPending + последняя причина, множество каталогов, сигнал —
// буферизованный канал ёмкости 1. Паузы — p.sleepJournal (часы провайдера,
// injectable); скан — под контекстом, отменяемым закрытием stop.
package cfprovider

import (
	"context"
	"sort"
	"time"
)

// localRescanInterval — период страховочного скана (тикер цикла).
const localRescanInterval = 15 * time.Minute

// localRescanMinInterval — минимум между окончанием одного скана и началом
// следующего (анти-шторм триггеров).
const localRescanMinInterval = time.Minute

// localRescanUnprovenMax — подряд проходов с unproven > 0, после которых
// unproven-retry уступает периодическому скану (постоянная ошибка листинга
// одного каталога не превращается в скан каждую минуту).
const localRescanUnprovenMax = 3

// dirReconcileRetriesMax — потолок повторов точечной сверки каталога при
// транзиентном отказе листинга (восстановление плейсхолдера подтверждённой
// выгрузки не теряется при кратком отказе hub; постоянный отказ не крутит
// очередь вхолостую — дальнейшее покрытие полным обходом).
const dirReconcileRetriesMax = 3

// defaultDropPollInterval — период опроса Dispatcher.Dropped() роутером
// (значение поля по умолчанию; injectable — тесты).
const defaultDropPollInterval = 2 * time.Second

// requestLocalRescan — запрос локального скана (неблокирующий; последняя
// причина побеждает). Безопасен до старта цикла.
func (p *Provider) requestLocalRescan(reason string) {
	p.rescanMu.Lock()
	p.rescanPending = true
	p.rescanReason = reason
	p.rescanMu.Unlock()
	select {
	case p.rescanWake <- struct{}{}:
	default:
	}
}

// requestDirReconcile — запрос точечной сверки каталога по листингу hub
// (неблокирующий; повторный запрос того же каталога обновляет причину).
func (p *Provider) requestDirReconcile(dir, reason string) {
	p.rescanMu.Lock()
	if p.rescanDirs == nil {
		p.rescanDirs = make(map[string]string)
	}
	p.rescanDirs[dir] = reason
	p.rescanMu.Unlock()
	select {
	case p.rescanWake <- struct{}{}:
	default:
	}
}

// pendingRescan — ожидается ли скан и его последняя причина (без снятия
// запроса; снимает dropRescanRequest).
func (p *Provider) pendingRescan() (string, bool) {
	p.rescanMu.Lock()
	defer p.rescanMu.Unlock()
	return p.rescanReason, p.rescanPending
}

// pendingDirReconciles — снимок очереди точечных сверок (диагностика/тесты).
func (p *Provider) pendingDirReconciles() map[string]string {
	p.rescanMu.Lock()
	defer p.rescanMu.Unlock()
	out := make(map[string]string, len(p.rescanDirs))
	for dir, reason := range p.rescanDirs {
		out[dir] = reason
	}
	return out
}

// takeDirRequests — забрать очередь точечных сверок (цикл обрабатывает
// все накопленные каталоги за одну фазу).
func (p *Provider) takeDirRequests() map[string]string {
	p.rescanMu.Lock()
	reqs := p.rescanDirs
	p.rescanDirs = make(map[string]string)
	p.rescanMu.Unlock()
	return reqs
}

// dropRescanRequest — снять запрос скана (исполнен либо снят гейтом).
func (p *Provider) dropRescanRequest() {
	p.rescanMu.Lock()
	p.rescanPending = false
	p.rescanReason = ""
	p.rescanMu.Unlock()
}

// rescanWait — сколько ждать до следующего скана (анти-шторм: не раньше
// localRescanMinInterval после окончания предыдущего); 0 — можно сразу.
func (p *Provider) rescanWait() time.Duration {
	p.rescanMu.Lock()
	defer p.rescanMu.Unlock()
	if p.rescanLastEnd.IsZero() {
		return 0
	}
	elapsed := p.clock.Now().Sub(p.rescanLastEnd)
	if elapsed >= p.localRescanMinInterval {
		return 0
	}
	return p.localRescanMinInterval - elapsed
}

// walkOrScanRunning — идёт полный обход или локальный скан (слот снимка
// журнала касаний занят: параллельный скан стёр бы снимок обхода).
func (p *Provider) walkOrScanRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.walkRunning || p.localScanRunning
}

// noteWatcherOverflow — триггер «переполнение буфера watcher'а» (watcher.go,
// ветка ERROR_NOTIFY_ENUM_DIR/ERROR_MORE_DATA): счётчик + запрос скана.
func (p *Provider) noteWatcherOverflow() {
	p.watchOverflowCnt.Add(1)
	p.requestLocalRescan("watcher-overflow")
}

// runReconcileLoop — цикл reconciler'а (design.md §3): точечные сверки
// каталогов, затем локальный скан по запросу (с анти-штормом и гейтом
// обходов); тикер ставит периодический запрос. Стартует в startIngestPool до
// watcher'а; выход — отмена ctx или закрытие stop.
func (p *Provider) runReconcileLoop(ctx context.Context, stop chan struct{}) {
	interval := p.localRescanInterval
	if interval <= 0 {
		interval = localRescanInterval // гард: Provider без New (ревью NIT 11)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			p.requestLocalRescan("periodic")
		case <-p.rescanWake:
		}
		if !p.reconcileOnce(ctx, stop) {
			return
		}
	}
}

// reconcileOnce — одна фаза обработки запросов: точечные сверки каталогов,
// затем локальный скан (ожидание анти-шторма пересматривает фазу без
// ожидания нового сигнала). false — остановка (ctx/stop).
func (p *Provider) reconcileOnce(ctx context.Context, stop chan struct{}) bool {
	for {
		for _, dir := range sortedDirRequests(p.takeDirRequests()) {
			if ctx.Err() != nil || stopClosed(stop) {
				return false
			}
			if p.dirRetryWait(dir.dir) > 0 {
				// Срок ретрая не пришёл: каталог обратно в очередь БЕЗ
				// будильника — к сроку цикл разбудит AfterFunc ретрая
				// (ревью финал M6: цикл не блокируется паузой).
				p.deferDirRequest(dir.dir, dir.reason)
				continue
			}
			p.reconcileDirFromHub(ctx, dir.dir, dir.reason)
		}
		reason, ok := p.pendingRescan()
		if !ok {
			return true
		}
		if wait := p.rescanWait(); wait > 0 {
			// Анти-шторм: не раньше localRescanMinInterval после предыдущего
			// скана; после паузы фаза пересматривается без сигнала.
			if !p.sleepJournal(ctx, stop, wait) {
				return false
			}
			continue
		}
		if p.walkOrScanRunning() {
			// Полный обход идёт: снимок журнала касаний занят — запрос
			// снимается (следующее выполнение — периодический тик или новый
			// запрос; спека «Полный обход идёт»).
			p.dropRescanRequest()
			logger.Debugf("local rescan %s: skipped, walk or local scan is running", reason)
			return true
		}
		p.dropRescanRequest()
		p.runLocalScan(ctx, reason)
		return true
	}
}

// sortedDirRequest — пара (каталог, причина) в детерминированном порядке
// (карта запросов обрабатывается в отсортированном по пути порядке —
// стабильные логи и тесты).
type sortedDirRequest struct {
	dir    string
	reason string
}

func sortedDirRequests(reqs map[string]string) []sortedDirRequest {
	out := make([]sortedDirRequest, 0, len(reqs))
	for dir, reason := range reqs {
		out = append(out, sortedDirRequest{dir: dir, reason: reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].dir < out[j].dir })
	return out
}

// reconcileDirFromHub — точечная сверка каталога по листингу hub (design.md
// §3): populateDirectory того же примитива, что walk — плейсхолдер
// отсутствующего локально имени создаётся веткой to-create, reconcileDir
// того же вызова ставит в очередь удаления записи индекса без файла.
// Ошибка листинга — Warn [dir_reconcile]; транзиентная — каталог
// возвращается в очередь с отсрочкой dirReconcileRetryDelay и потолком
// dirReconcileRetriesMax (ревью M4: восстановление плейсхолдера
// подтверждённой выгрузки не теряется при кратком отказе hub и при рестарте
// — replayer в это время снимает операцию с квитанцией). Выполняется под
// слотом локальной активности (acquireLocalActivity, ревью итерации 3): под
// живым обходом или сканом сверка пропускается без повтора — каталог покроет
// populateDirectory того же прохода. Ретрай неблокирующий: not-before
// dirReconcileRetryDelay + будильник rescanWake (scheduleDirRetry), цикл не спит.
func (p *Provider) reconcileDirFromHub(ctx context.Context, dir, reason string) {
	// Слот той же эксклюзивности, что скан (ревью финал M6): walkPending/
	// walkTouchSince и populateDirectory не пересекаются с обходом и
	// сканом — обход не может стартовать между гейтом и populate.
	if !p.acquireLocalActivity(dir, reason) {
		return
	}
	defer p.releaseLocalActivity()
	if p.backend == nil {
		logger.Warnf("dir reconcile %s: backend lister unavailable (%s) [dir_reconcile]", dir, reason)
		return
	}
	entries, err := p.backend.List(ctx, dir)
	if err != nil {
		logger.Warnf("dir reconcile %s: list: %v (%s) [dir_reconcile]", dir, err, reason)
		if classifyListError(err) == listTransient {
			// Ретрай без блокировки цикла: notBefore + AfterFunc-будильник.
			p.scheduleDirRetry(dir, reason)
		}
		return
	}
	populateDirectory(ctx, p, dir, entries)
	p.dirReconcileCnt.Add(1)
	p.clearDirReconcileRetries(dir)
	logger.Infof("dir reconcile %s: completed (%s) [dir_reconcile]", dir, reason)
}

// acquireLocalActivity — атомарный захват слота локальной активности
// (localScanRunning) для точечной сверки: false — идёт обход либо скан.
func (p *Provider) acquireLocalActivity(dir, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.walkRunning || p.localScanRunning {
		logger.Debugf("dir reconcile %s: skipped, walk or local scan is running (%s) [dir_reconcile]", dir, reason)
		return false
	}
	p.localScanRunning = true
	return true
}

// releaseLocalActivity — слот отдан; сигнал уступки обходу снят (не
// залипает — ревью финал M1; ждущий в своём цикле beginWalk захватывает
// слот по факту localScanRunning == false).
func (p *Provider) releaseLocalActivity() {
	p.mu.Lock()
	p.localScanRunning = false
	p.walkPending = false
	p.mu.Unlock()
}

// scheduleDirRetry — ретрай точечной сверки после транзиентного отказа:
// счётчик попыток с потолком dirReconcileRetriesMax (исчерпан — каталог
// дропается с Warn), каталог в очереди со сроком notBefore и AfterFunc-
// будильник (цикл не блокируется паузой — ревью финал M6).
func (p *Provider) scheduleDirRetry(dir, reason string) {
	p.rescanMu.Lock()
	if p.rescanDirRetries == nil {
		p.rescanDirRetries = make(map[string]int)
	}
	p.rescanDirRetries[dir]++
	retries := p.rescanDirRetries[dir]
	if retries > dirReconcileRetriesMax {
		delete(p.rescanDirRetries, dir)
		delete(p.rescanDirNotBefore, dir)
		p.rescanMu.Unlock()
		logger.Warnf("dir reconcile %s: transient list error persists; retries exhausted (%d), requeue dropped (%s) [dir_reconcile]", dir, dirReconcileRetriesMax, reason)
		return
	}
	if p.rescanDirs == nil {
		p.rescanDirs = make(map[string]string)
	}
	p.rescanDirs[dir] = reason
	delay := p.dirReconcileRetryDelay
	p.rescanDirNotBefore[dir] = time.Now().Add(delay)
	p.rescanMu.Unlock()
	// Будилька цикла к сроку (AfterFunc — вне жизненного цикла провайдера;
	// просроченная будилька остановленного цикла — no-op в буфер канала).
	time.AfterFunc(delay, func() {
		select {
		case p.rescanWake <- struct{}{}:
		default:
		}
	})
}

// dirRetryWait — сколько до срока ретрая каталога (0 — можно исполнять;
// срок в прошлом снимается).
func (p *Provider) dirRetryWait(dir string) time.Duration {
	p.rescanMu.Lock()
	defer p.rescanMu.Unlock()
	nb, ok := p.rescanDirNotBefore[dir]
	if !ok {
		return 0
	}
	d := time.Until(nb)
	if d <= 0 {
		delete(p.rescanDirNotBefore, dir)
		return 0
	}
	return d
}

// deferDirRequest — каталог возвращён в очередь без будильника (срок ещё
// не пришёл; разбудит AfterFunc ретрая).
func (p *Provider) deferDirRequest(dir, reason string) {
	p.rescanMu.Lock()
	if p.rescanDirs == nil {
		p.rescanDirs = make(map[string]string)
	}
	p.rescanDirs[dir] = reason
	p.rescanMu.Unlock()
}

// clearDirReconcileRetries — счётчик и срок ретрая каталога сброшены после
// успешной сверки.
func (p *Provider) clearDirReconcileRetries(dir string) {
	p.rescanMu.Lock()
	delete(p.rescanDirRetries, dir)
	delete(p.rescanDirNotBefore, dir)
	p.rescanMu.Unlock()
}
