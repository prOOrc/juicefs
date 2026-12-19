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

// Явная гидратация по требованию платформы «весь файл» (change
// fix-cfapi-write-cold-placeholder, решение V2): неявный FETCH_DATA
// [0, FileSize) с флагом 0, у которого нет самостоятельной посадки данных
// (открытие на запись холодного плейсхолдера, создание секции после
// FILE_FLAG_SEQUENTIAL_SCAN), при StreamingAllowed виснет на 60–121 с —
// платформа ждёт данные на диске, которых успешный ответ не создал.
// Ответ джобе не меняется; после успешного ответа (fetch.go, после finish())
// задача ставится в очередь, исполнители вне пула FETCH наблюдают посадку
// данных (OnDiskDataSize каждые 250 мс, не дольше 1 с) и при её отсутствии
// явно гидратируют файл существующим osStore.Hydrate (сессия явной
// гидратации — widening её джобам неприменим, change
// fix-cfapi-hydration-restart-rejected; CfHydratePlaceholder через
// CfOpenFileWithOplock, сводка HYDRATE_SUMMARY).
package cfprovider

import (
	"context"
	"fmt"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

const (
	// wholeFileFloor — минимальный FileSize, при котором задание «весь файл»
	// считается требованием платформы. 1 — требование не зависит от размера
	// (стенд 19.12: write-open холодных 1 МиБ / 16 МиБ / 128 МиБ — один и тот
	// же stall; spike: правка 4 МиБ и отображение 16 МиБ вылечены); верхнего
	// потолка нет (design.md D15).
	wholeFileFloor int64 = 1
	// wholeFileSettlePoll — интервал замеров OnDiskDataSize в задаче.
	wholeFileSettlePoll = 250 * time.Millisecond
	// wholeFileSettleMax — потолок ожидания посадки данных читателем: по
	// истечении без посадки задача вызывает Hydrate. Читатели сажают данные
	// сами за десятки–сотни миллисекунд после ответа (стенд 19.12, E5; spike:
	// skip на первом замере даже для рабочего mmap 256 МиБ).
	wholeFileSettleMax = time.Second
	// wholeFileQueueCap — ёмкость очереди задач; переполнение — отказ
	// постановки (ответ джобы не задерживается никогда).
	wholeFileQueueCap = 1024
	// wholeFileWorkers — число горутин-исполнителей вне пула FETCH. Каждое
	// чтение холодного файла целиком порождает задачу не короче
	// wholeFileSettlePoll, а поток таких заданий ограничен только числом
	// воркеров пула FETCH: 32 исполнителя дают не меньше 128 задач/с — выше
	// потока заданий пула при дефолтных четырёх воркерах.
	wholeFileWorkers = 32
)

// wholeFileTask — задача явной гидратации файла по требованию «весь файл».
type wholeFileTask struct {
	fileID uint64
	path   string // локальный путь плейсхолдера (NormalizedPath или индекс)
	size   int64
}

// wholeFileSettleVerdict — исход наблюдения посадки данных.
type wholeFileSettleVerdict int

const (
	wholeFileSettleStopped wholeFileSettleVerdict = iota // остановка serve
	wholeFileSettleLanded                                // данные сажает читатель — Hydrate не нужен
	wholeFileSettlePending                               // посадки нет — нужна Hydrate
)

// wholeFileRequirement — чистый предикат требования «весь файл»: нулевой
// offset, длина равна размеру файла колбэка, размер не ниже порога, колбэк
// не явной гидратации (флаг 0x2 — гидратация уже идёт). Инициатор не участвует:
// все колбэки приходят на подключение движка (fetchInitiatorOf даёт «self»).
func wholeFileRequirement(job *cfapi.FetchDataJob) bool {
	return job.FileSize >= wholeFileFloor && job.RequiredOffset == 0 &&
		job.RequiredLength == job.FileSize &&
		job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration == 0
}

// wholeFileLanding — чистая функция решения по соседним замерам: prevOnDisk
// меньше 0 — замер первый (рост судить не по чему). landed — данные на диске
// целиком либо подрастают (читатель сажает). Частично гидратированный до
// требования файл (после ranged-чтения) подрастанием не считается.
func wholeFileLanding(size, onDisk, prevOnDisk int64) bool {
	return onDisk >= size || (prevOnDisk >= 0 && onDisk > prevOnDisk)
}

// scheduleWholeFileHydration — постановка задачи после успешного ответа:
// неблокирующе, не более одной задачи на FileID одновременно. Возврат false —
// задача не поставлена (гидратация отключена тегом сборки nowholefile, путь
// не раскрыт, задача файла уже в работе, очередь полна); на ответ джобы не
// влияет никак. Запись FETCH_WHOLE_FILE на задачу одна — по решению
// исполнителя; здесь — только отказ постановки (Debug).
func (p *Provider) scheduleWholeFileHydration(job *cfapi.FetchDataJob) bool {
	// Тег сборки nowholefile — только тест-сборка гейта S10 (change
	// fix-cfapi-av-scan-stall, итерация 3): воспроизведение stall на линии
	// с влитой V2; в прод и релизные сборки тег не входит.
	if !wholeFileHydrationEnabled() {
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, p.onTheFlyPathOf(job), job.FileSize, "disabled-by-build-tag"))
		return false
	}
	if p.wholeFileCh == nil {
		return false
	}
	path := p.onTheFlyPathOf(job)
	if path == "" {
		return false
	}
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	if _, busy := p.wholeFileInflight[job.FileID]; busy {
		return false
	}
	select {
	case p.wholeFileCh <- wholeFileTask{fileID: job.FileID, path: path, size: job.FileSize}:
		if p.wholeFileInflight == nil {
			p.wholeFileInflight = make(map[uint64]struct{})
		}
		p.wholeFileInflight[job.FileID] = struct{}{}
		return true
	default:
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, path, job.FileSize, "queue-full"))
		return false
	}
}

// wholeFileDone — снятие задачи с учёта (любой исход): следующее требование
// того же файла ставится заново.
func (p *Provider) wholeFileDone(fileID uint64) {
	p.wholeFileMu.Lock()
	delete(p.wholeFileInflight, fileID)
	p.wholeFileMu.Unlock()
}

// startWholeFileHydrators — горутины-исполнители вне пула FETCH (изоляция:
// воркер FETCH_DATA не вызывает CfHydratePlaceholder). Запускаются вместе с
// пулом гидратации, останавливаются тем же каналом stop, числятся в p.wg.
func (p *Provider) startWholeFileHydrators(ctx context.Context, stop chan struct{}) {
	for i := 0; i < wholeFileWorkers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.wholeFileWorker(ctx, stop)
		}()
	}
}

func (p *Provider) wholeFileWorker(ctx context.Context, stop chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case t := <-p.wholeFileCh:
			p.runWholeFileHydrate(ctx, stop, t)
		}
	}
}

// wholeFileSettle — наблюдение посадки данных читателем: замеры OnDiskDataSize
// через wholeFileSettlePoll, не дольше wholeFileSettleMax, на инъектируемых
// часах провайдера. Читатель сажает данные сам — Landed (Hydrate не нужен);
// посадки нет — Pending по истечении потолка либо при отказе STANDARD-запроса;
// Stopped — остановка serve.
func (p *Provider) wholeFileSettle(ctx context.Context, stop chan struct{}, t wholeFileTask) wholeFileSettleVerdict {
	timer := p.clock.NewTimer(wholeFileSettlePoll)
	defer timer.Stop()
	prevOnDisk := int64(-1)
	for waited := time.Duration(0); ; waited += wholeFileSettlePoll {
		select {
		case <-ctx.Done():
			return wholeFileSettleStopped
		case <-stop:
			return wholeFileSettleStopped
		case <-timer.Fired():
		}
		onDisk, ok := p.wholeFileOnDisk(t.path)
		if !ok {
			return wholeFileSettlePending
		}
		if wholeFileLanding(t.size, onDisk, prevOnDisk) {
			return wholeFileSettleLanded
		}
		if waited >= wholeFileSettleMax {
			return wholeFileSettlePending
		}
		prevOnDisk = onDisk
		timer.Reset(wholeFileSettlePoll)
	}
}

// wholeFileOnDisk — OnDiskDataSize плейсхолдера (STANDARD-запрос хранилища);
// false — отказ запроса или не плейсхолдер.
func (p *Provider) wholeFileOnDisk(path string) (int64, bool) {
	info, isPlaceholder, err := p.store.StandardInfoOf(path)
	if err != nil || !isPlaceholder {
		return 0, false
	}
	return info.OnDiskDataSize, true
}

// runWholeFileHydrate — задача: наблюдение посадки, затем явная гидратация
// файла вне пула FETCH существующим примитивом osStore.Hydrate (хендл
// CfOpenFileWithOplock, сессия явной гидратации, сводка HYDRATE_SUMMARY, no-op
// для гидратированного). Одна строка FETCH_WHOLE_FILE на задачу: result=skip
// (Debug), result=ok (Info), result=err (Warn). Отмена явных джоб и ошибка
// backend — ошибка Hydrate: задача снята с учёта.
func (p *Provider) runWholeFileHydrate(ctx context.Context, stop chan struct{}, t wholeFileTask) {
	defer p.wholeFileDone(t.fileID)
	start := time.Now()
	switch p.wholeFileSettle(ctx, stop, t) {
	case wholeFileSettleStopped:
		return
	case wholeFileSettleLanded:
		logger.Debugf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "skip", time.Since(start), 0, ""))
		return
	}
	waited := time.Since(start)
	hydrateStart := time.Now()
	err := p.store.Hydrate(t.path)
	dur := time.Since(hydrateStart)
	if err != nil {
		logger.Warnf("%s", fetchWholeFileText(t.fileID, t.path, t.size, "err", waited, dur, err.Error()))
		// Детектор AV-stall, основа C (change fix-cfapi-av-scan-stall,
		// итерация 3): неудачная гидратация требования — событие сразу
		// (основа basis=whole-file-hydration-failed); отмена гидратации
		// потребителем — без события (предикат avScanHydrateAborted).
		// Вызов ПОСЛЕ записи result=err: ссылка в note= на «предшествующую
		// запись» верна; ошибка передаётся как есть, без оборачивания.
		p.noteAVScanHydrateFailed(t.fileID, err)
		return
	}
	logger.Infof("%s", fetchWholeFileText(t.fileID, t.path, t.size, "ok", waited, dur, ""))
}

// fetchWholeFileText — единственная запись FETCH_WHOLE_FILE — одна строка на
// решение задачи, фиксированный порядок ключей. result: skip — данные сажает
// читатель; ok — файл гидратирован движком; err — Hydrate завершился ошибкой
// (дополняется err=). waited — время наблюдения посадки до решения, dur —
// длительность Hydrate (для skip — 0). На запись ссылаются тексты
// FETCH_AV_STALL (change fix-cfapi-av-scan-stall, итерация 2).
func fetchWholeFileText(fileID uint64, path string, size int64, result string, waited, dur time.Duration, errText string) string {
	text := fmt.Sprintf("FETCH_WHOLE_FILE fileID=%d path=%s size=%d result=%s waited=%dms dur=%dms",
		fileID, path, size, result, waited.Milliseconds(), dur.Milliseconds())
	if errText != "" {
		text += " err=" + errText
	}
	return text
}

// fetchWholeFileDropText — задача не поставлена: reason называет причину
// (queue-full — очередь полна; disabled-by-build-tag — гидратация
// требования отключена тегом сборки nowholefile).
func fetchWholeFileDropText(fileID uint64, path string, size int64, reason string) string {
	return fmt.Sprintf("FETCH_WHOLE_FILE fileID=%d path=%s size=%d result=drop reason=%s", fileID, path, size, reason)
}
