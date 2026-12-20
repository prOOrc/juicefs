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
	"sort"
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
	// wholeFileResumeTTL — срок жизни отметки «требование прервано» (change
	// fix-cfapi-whole-file-resume, design.md D4): предохранитель памяти. Срок,
	// который платформа хранит состояние прерванного transferKey, по журналу
	// не измерен (наблюдено ≥ 2 минут: продолжение живёт ~120 с и повторяет
	// диапазоны через ~100 с); значение равно fetchBackoffIdleTTL («файл
	// зажил заново»). Свыше срока продолжение не распознаётся — docs, Limits.
	wholeFileResumeTTL = 10 * time.Minute
	// wholeFileCancelHoldMax — предел возраста явной джобы, до которого её
	// отмена удерживается (change fix-cfapi-whole-file-resume, итерация 3,
	// design.md D20): таймаут фильтра минус запас на ответ отменой, который
	// платформа обязана принять. Отмена по таймауту фильтра (возраст ≥
	// fetchFilterIOTimeout) старше предела и удержания не даёт.
	wholeFileCancelHoldMax = fetchFilterIOTimeout - 10*time.Second
	// wholeFileResumeRangesMax — ёмкость списка диапазонов продолжения
	// отметки (design.md D25): не более 16 записей со слиянием пересекающихся
	// и смежных; список полон — новые диапазоны не записываются.
	wholeFileResumeRangesMax = 16
	// wholeFileCancelHeldTTL — срок жизни отметки «отмена удержана» (change
	// fix-cfapi-avstall-reject-after-hold, design.md D2): два таймаута фильтра —
	// тот же срок, что у отметки «потребитель ушёл» планировщика полос
	// (fetchConsumerGoneTTL) и с тем же основанием: за два таймаута фильтра
	// возвращаются все терминалы заданий, выпущенных вслед удержанным ответам.
	wholeFileCancelHeldTTL = fetchConsumerGoneTTL
)

// wholeFileTask — задача явной гидратации файла по требованию «весь файл».
type wholeFileTask struct {
	fileID uint64
	path   string // локальный путь плейсхолдера (NormalizedPath или индекс)
	size   int64
	// resume — задача продолжения прерванного требования (change
	// fix-cfapi-whole-file-resume, design.md D3): первый замер наблюдения
	// сравнивается с базовым замером onDiskBase, а не по правилу «рост не по
	// чему». Нулевые значения — задача V2.
	resume bool
	// onDiskBase — базовый замер OnDiskDataSize отметки «требование
	// прервано»; имеет смысл только при resume.
	onDiskBase int64
	// ranges — диапазоны продолжения, записанные отметкой на стартах
	// ranged-заданий файла (change fix-cfapi-whole-file-resume, итерация 3,
	// design.md D25/D26); задача продолжения гидрирует только их
	// (hydrateWholeFileRanges), не весь файл. Копия среза отметки на момент
	// постановки; пустой — задача продолжения старой разметки (веер).
	ranges [][2]int64
}

// wholeFileInterrupt — отметка «требование прервано» файла (change
// fix-cfapi-whole-file-resume, design.md D2): задача «весь файл» завершилась
// ошибкой Hydrate с кодом отмены. Пока отметка жива, успешный ответ неявного
// ranged-задания файла ставит задачу продолжения; её первый замер
// сравнивается с базовым (onDisk).
type wholeFileInterrupt struct {
	size   int64     // FileSize прерванной задачи: чужой размер — не продолжение
	onDisk int64     // базовый замер OnDiskDataSize после отказа Hydrate
	at     time.Time // момент постановки (часы провайдера); срок wholeFileResumeTTL
	// ranges — диапазоны продолжения (design.md D25, итерация 3): на старте
	// ranged-задания файла с живой отметкой диапазон задания дописывается
	// сюда (addResumeRange — слияние, ёмкость wholeFileResumeRangesMax);
	// срез заменяется целиком, на месте не мутирует.
	ranges [][2]int64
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

// wholeFileResumeJob — чистый предикат задания-кандидата продолжения
// (change fix-cfapi-whole-file-resume, design.md D1): задание с FileID и
// известным размером файла, не являющееся требованием «весь файл» и не явной
// гидратацией. Пригодность файла решает отметка (wholeFileInterruptedLive),
// спрос — успешный ответ (serveFetchJob).
func wholeFileResumeJob(job *cfapi.FetchDataJob) bool {
	return job.FileID != 0 && job.FileSize >= wholeFileFloor && !wholeFileRequirement(job) &&
		job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration == 0
}

// wholeFileResumeLanded — чистое правило первого замера задачи продолжения
// (design.md D3): посадка есть, если замер отличается от базового — данные
// посадил читатель либо состояние файла менял кто-то другой (дегидратация,
// замена). Равенство — платформа данные не сажает.
func wholeFileResumeLanded(onDisk, base int64) bool {
	return onDisk != base
}

// fetchWholeFileResumeText — Debug-запись продолжения (design.md D6), одна на
// событие: armed — отметка поставлена; trigger — задача продолжения поставлена;
// unarmed — отмена опознана, но базовый замер не удался (дополняется
// reason=measure-failed); partial — гидратация продолжения успехом с частичной
// посадкой (design.md итерации 3, D28). Путь файла не входит.
func fetchWholeFileResumeText(fileID uint64, size, onDisk int64, event string) string {
	return fmt.Sprintf("FETCH_WHOLE_RESUME fileID=%d size=%d onDisk=%d event=%s", fileID, size, onDisk, event)
}

// wholeFileCancelHold — чистый предикат удержания отмены (change
// fix-cfapi-whole-file-resume, итерация 3, design.md D20): явная джоба
// моложе предела wholeFileCancelHoldMax. Отрицательный возраст (некорректный
// момент постановки) удержания не даёт.
func wholeFileCancelHold(explicit bool, age time.Duration) bool {
	return explicit && age >= 0 && age < wholeFileCancelHoldMax
}

// holdWholeFileCancel — удерживать ли отмену джобы (design.md D20): явная
// гидратация и файл с задачей «весь файл» в работе (запись в
// wholeFileInflight — жива до отложенного wholeFileDone задачи). Только
// чтение карты под wholeFileMu и часы, без I/O — вызывается с пути ответа
// (readFetchPortioned, граница порций). В сборке nowholefile задач «весь
// файл» нет (design.md D23) — карта пуста и предикат ложен всегда.
func (p *Provider) holdWholeFileCancel(job *cfapi.FetchDataJob) bool {
	if job.FileID == 0 || job.QueuedAt.IsZero() {
		return false
	}
	explicit := job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0
	if !wholeFileCancelHold(explicit, time.Since(job.QueuedAt)) {
		return false
	}
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	_, busy := p.wholeFileInflight[job.FileID]
	return busy
}

// fetchWholeResumeHoldText — Debug-запись удержания отмены (design.md D20,
// D22), одна на джобу при первом удержании: префикс FETCH_WHOLE_RESUME,
// формат прочих записей (FETCH_JOB, FETCH_CANCEL, FETCH_DATA,
// CANCEL_FETCH_DATA, FETCH_BACKOFF) не меняет.
func fetchWholeResumeHoldText(fileID uint64, size, off, length, delivered int64) string {
	return fmt.Sprintf("FETCH_WHOLE_RESUME fileID=%d size=%d event=cancel-held off=%d len=%d delivered=%d",
		fileID, size, off, length, delivered)
}

// addResumeRange — чистое добавление диапазона [off, end) в список
// продолжения (design.md D25): пересекающиеся и смежные диапазоны сливаются,
// порядок — по началу; ёмкость wholeFileResumeRangesMax — новый (не
// сливающийся) диапазон в полный список не записывается, слив возможен
// всегда. Вырожденный диапазон (end <= off — пустое задание) покрытия не
// несёт и список не меняет. Входной срез не мутируется.
func addResumeRange(rngs [][2]int64, off, end int64) [][2]int64 {
	if end <= off {
		return rngs
	}
	out := make([][2]int64, 0, len(rngs)+1)
	lo, hi, added := off, end, false
	for _, r := range rngs {
		if r[1] < lo || r[0] > hi { // без контакта
			out = append(out, r)
			continue
		}
		if r[0] < lo {
			lo = r[0]
		}
		if r[1] > hi {
			hi = r[1]
		}
		added = true
	}
	if !added && len(out) >= wholeFileResumeRangesMax {
		return rngs
	}
	out = append(out, [2]int64{lo, hi})
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// recordWholeFileResumeRange — запись диапазона продолжения на СТАРТЕ
// ranged-задания файла с живой отметкой (design.md D25, итерация 3):
// заявки явных запросов платформы над ещё летящими заданиями серии приходят
// раньше ответов, когда задача продолжения уже в работе и дедуп отбросил бы
// повторный триггер. Отметки нет, срок истёк или размер файла иной — ничего
// не записывает. Одна короткая критическая секция, без I/O — вызывается с
// пути ответа (serveFetchJob, сразу после Debug-строки FETCH_DATA:).
func (p *Provider) recordWholeFileResumeRange(job *cfapi.FetchDataJob) {
	if !wholeFileResumeJob(job) {
		return
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	m, ok := p.wholeFileInterrupted[job.FileID]
	if !ok || !now.Before(m.at.Add(wholeFileResumeTTL)) || m.size != job.FileSize {
		return
	}
	m.ranges = addResumeRange(m.ranges, job.RequiredOffset, job.RequiredOffset+job.RequiredLength)
	p.wholeFileInterrupted[job.FileID] = m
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
	return p.enqueueWholeFileTask(job, -1, nil)
}

// scheduleWholeFileResume — постановка задачи продолжения прерванного
// требования (change fix-cfapi-whole-file-resume, design.md D1, D5): та же
// очередь, дедуп и ёмкость, задача с базовым замером отметки m и копией её
// диапазонов продолжения (design.md итерации 3, D25/D26 — срез отметки не
// мутирует на месте, копия на момент постановки). true — задача поставлена,
// Debug event=trigger; false — отказ постановки по правилам
// enqueueWholeFileTask (его запись drop).
func (p *Provider) scheduleWholeFileResume(job *cfapi.FetchDataJob, m wholeFileInterrupt) bool {
	if !wholeFileHydrationEnabled() {
		logger.Debugf("%s", fetchWholeFileDropText(job.FileID, p.onTheFlyPathOf(job), job.FileSize, "disabled-by-build-tag"))
		return false
	}
	if !p.enqueueWholeFileTask(job, m.onDisk, m.ranges) {
		return false
	}
	logger.Debugf("%s", fetchWholeFileResumeText(job.FileID, job.FileSize, m.onDisk, "trigger"))
	return true
}

// enqueueWholeFileTask — общая постановка задачи «весь файл» (тело прежней
// scheduleWholeFileHydration без проверки тега сборки): неблокирующе, не более
// одной задачи на FileID одновременно. onDiskBase < 0 — задача V2; иначе —
// задача продолжения с этим базовым замером и копией среза ranges (диапазоны
// продолжения, design.md итерации 3, D25). Возврат false — задача не
// поставлена (путь не раскрыт, задача файла уже в работе, очередь полна); на
// ответ джобы не влияет никак.
func (p *Provider) enqueueWholeFileTask(job *cfapi.FetchDataJob, onDiskBase int64, ranges [][2]int64) bool {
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
	task := wholeFileTask{fileID: job.FileID, path: path, size: job.FileSize}
	if onDiskBase >= 0 {
		task.resume, task.onDiskBase = true, onDiskBase
		task.ranges = append([][2]int64(nil), ranges...)
	}
	select {
	case p.wholeFileCh <- task:
		if p.wholeFileInflight == nil {
			p.wholeFileInflight = make(map[uint64]struct{})
		}
		p.wholeFileInflight[job.FileID] = struct{}{}
		// Новое требование платформы «весь файл» (change
		// fix-cfapi-avstall-reject-after-hold, design.md D2): прежний эпизод
		// удержания закрыт — его отметка снята, в той же критической секции,
		// что и регистрация wholeFileInflight. Снятие — только при УСПЕШНОЙ
		// постановке: отказ (задача файла в работе выше, очередь полна)
		// эпизод не закрывает, отметка остаётся до срока или следующей
		// постановки. delete по nil-карте — no-op.
		delete(p.wholeFileCancelHeld, job.FileID)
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

// armWholeFileInterrupted — постановка отметки после отказа Hydrate с кодом
// отмены (change fix-cfapi-whole-file-resume, design.md D2): базовый замер —
// один STANDARD-запрос исполнителя ПОСЛЕ отказа (часть явных джоб к этому
// моменту успела посадить данные; последний замер наблюдения дал бы заниженную
// базу). Замер не удался (файл исчез, не плейсхолдер) — отметки нет, в том
// числе прежде стоявшей (design.md D2/D4, замечание 2 ревью итерации 2):
// состояние файла после отказа замера неизвестно, Debug event=unarmed.
// Заодно чистит протухшие отметки других файлов (срок wholeFileResumeTTL).
// Карта создаётся лениво — как wholeFileInflight; после Stop поздняя задача
// может создать карту с одной записью (исполнителей нет — безвредно).
func (p *Provider) armWholeFileInterrupted(t wholeFileTask) {
	onDisk, ok := p.wholeFileOnDisk(t.path)
	if !ok {
		// Отметка обязана нести замер после последнего прерывания (design.md
		// D2): состояние файла после отказа замера неизвестно — прежняя
		// отметка снята, продолжение по ней не строится.
		p.clearWholeFileInterrupted(t.fileID)
		logger.Debugf("%s", fetchWholeFileResumeText(t.fileID, t.size, 0, "unarmed")+" reason=measure-failed")
		return
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	if p.wholeFileInterrupted == nil {
		p.wholeFileInterrupted = make(map[uint64]wholeFileInterrupt)
	}
	for id, m := range p.wholeFileInterrupted {
		// Срок «10 минут и более» (design.md D4): отметка мертва ровно в
		// момент at+TTL и позже — сравнение !Before, а не After.
		if !now.Before(m.at.Add(wholeFileResumeTTL)) {
			delete(p.wholeFileInterrupted, id)
		}
	}
	p.wholeFileInterrupted[t.fileID] = wholeFileInterrupt{size: t.size, onDisk: onDisk, at: now}
	p.wholeFileMu.Unlock()
	logger.Debugf("%s", fetchWholeFileResumeText(t.fileID, t.size, onDisk, "armed"))
}

// clearWholeFileInterrupted — снятие отметки: успех задачи, отказ без кода
// отмены, отказ замера (arm, event=unarmed), удаление/замена файла (события),
// Stop.
func (p *Provider) clearWholeFileInterrupted(fileID uint64) {
	p.wholeFileMu.Lock()
	delete(p.wholeFileInterrupted, fileID)
	p.wholeFileMu.Unlock()
}

// rebaseWholeFileInterrupted — пересчёт базы живой отметки того же размера
// (change fix-cfapi-whole-file-resume, design.md D3, правка итерации 2):
// задача продолжения, завершившаяся посадкой (skip), делает свой последний
// замер новой базой — чужое чтение файла не расходует продолжение, следующий
// успешный ranged-ответ сравнивает замер со свежим состоянием файла. Момент
// постановки не меняется: срок остаётся 10 минут от прерывания. Отметки нет
// или размер иной — ничего не записывает (снятая отметка не оживает):
// false. Задачи V2 не вызывают (I1).
func (p *Provider) rebaseWholeFileInterrupted(fileID uint64, size, onDisk int64) bool {
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	m, ok := p.wholeFileInterrupted[fileID]
	if !ok || m.size != size {
		return false
	}
	m.onDisk = onDisk
	p.wholeFileInterrupted[fileID] = m
	return true
}

// wholeFileInterruptedLive — живая отметка файла с тем же размером. Срок
// истёк или размер иной — отметка снята, false. Без I/O: чтение часов и одна
// короткая критическая секция — вызывается с пути ответа.
func (p *Provider) wholeFileInterruptedLive(fileID uint64, size int64) (wholeFileInterrupt, bool) {
	if fileID == 0 {
		return wholeFileInterrupt{}, false
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	m, ok := p.wholeFileInterrupted[fileID]
	if !ok {
		return wholeFileInterrupt{}, false
	}
	// Срок «10 минут и более» (design.md D4) и несовпадение размера файла:
	// отметка снята, false.
	if !now.Before(m.at.Add(wholeFileResumeTTL)) || m.size != size {
		delete(p.wholeFileInterrupted, fileID)
		return wholeFileInterrupt{}, false
	}
	return m, true
}

// noteWholeFileCancelHeld — поставить или продлить отметку «отмена удержана»
// файла (change fix-cfapi-avstall-reject-after-hold, design.md D1): момент —
// часы провайдера, срок — wholeFileCancelHeldTTL от последнего вызова.
// Вызывается с пути ответа (граница порций удержанной джобы): одна короткая
// критическая секция под wholeFileMu, без I/O и записей под замком. Заодно
// чистит протухшие отметки других файлов. Карта создаётся лениво — как
// wholeFileInflight. Нулевой FileID — ничего не делает.
func (p *Provider) noteWholeFileCancelHeld(fileID uint64) {
	if fileID == 0 {
		return
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	if p.wholeFileCancelHeld == nil {
		p.wholeFileCancelHeld = make(map[uint64]time.Time)
	}
	for id, at := range p.wholeFileCancelHeld {
		// Срок «2 минуты и более»: отметка мертва ровно в момент at+TTL и позже —
		// сравнение !Before, как у wholeFileResumeTTL.
		if !now.Before(at.Add(wholeFileCancelHeldTTL)) {
			delete(p.wholeFileCancelHeld, id)
		}
	}
	p.wholeFileCancelHeld[fileID] = now
}

// wholeFileCancelHeldLive — жива ли отметка «отмена удержана» файла и её
// возраст на часах провайдера (change fix-cfapi-avstall-reject-after-hold,
// design.md D1/D2). Срок истёк — запись удалена, false. Без I/O — вызывается
// с пути ответа (noteAVScan, noteFetchOutcome).
func (p *Provider) wholeFileCancelHeldLive(fileID uint64) (time.Duration, bool) {
	if fileID == 0 {
		return 0, false
	}
	now := p.clock.Now()
	p.wholeFileMu.Lock()
	defer p.wholeFileMu.Unlock()
	at, ok := p.wholeFileCancelHeld[fileID]
	if !ok {
		return 0, false
	}
	if age := now.Sub(at); age < wholeFileCancelHeldTTL {
		return age, true
	}
	delete(p.wholeFileCancelHeld, fileID)
	return 0, false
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
		if t.resume && waited == 0 {
			// Продолжение прерванного требования (change
			// fix-cfapi-whole-file-resume, design.md D3): первый замер
			// сравнивается с базовым, а не с «рост не по чему»: данные
			// читателя, севшие до замера, — посадка. Задача, завершившаяся
			// посадкой, пересчитывает базу отметки на свой последний замер
			// (design.md D3, правка итерации 2): чужое чтение файла не
			// расходует продолжение; момент постановки не меняется.
			if wholeFileResumeLanded(onDisk, t.onDiskBase) {
				p.rebaseWholeFileInterrupted(t.fileID, t.size, onDisk)
				return wholeFileSettleLanded
			}
		} else if wholeFileLanding(t.size, onDisk, prevOnDisk) {
			// Посадка на позднем замере задачи продолжения — тот же пересчёт
			// базы (задачи V2 без resume не трогают отметку).
			if t.resume {
				p.rebaseWholeFileInterrupted(t.fileID, t.size, onDisk)
			}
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

// hydrateWholeFileRanges — гидратация записанных диапазонов продолжения
// (change fix-cfapi-whole-file-resume, итерация 3, design.md D26): хранилище
// с возможностью HydrateRanges — только они (диапазонов фантомных в списке
// нет — зависания веера на них не будет); хранилище без метода (тестовые
// фейки) — откат на прежний веер Hydrate всего файла.
func (p *Provider) hydrateWholeFileRanges(t wholeFileTask) error {
	if rh, ok := p.store.(interface {
		HydrateRanges(path string, rngs [][2]int64) error
	}); ok {
		return rh.HydrateRanges(t.path, t.ranges)
	}
	return p.store.Hydrate(t.path)
}

// runWholeFileHydrate — задача: наблюдение посадки, затем явная гидратация
// файла вне пула FETCH существующим примитивом osStore.Hydrate (хендл
// CfOpenFileWithOplock, сессия явной гидратации, сводка HYDRATE_SUMMARY, no-op
// для гидратированного); задача продолжения с записанными диапазонами
// гидратирует только их (design.md итерации 3, D26). Одна строка
// FETCH_WHOLE_FILE на задачу: result=skip (Debug), result=ok (Info),
// result=err (Warn). Отмена явных джоб и ошибка backend — ошибка Hydrate:
// задача снята с учёта.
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
	// Продолжение с записанными диапазонами — гидратация только их (D26);
	// прочие задачи — прежний веер на весь файл.
	var err error
	if t.resume && len(t.ranges) > 0 {
		err = p.hydrateWholeFileRanges(t)
	} else {
		err = p.store.Hydrate(t.path)
	}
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
		// Продолжение прерванного требования (change
		// fix-cfapi-whole-file-resume, design.md D2): отмена потребителем
		// ставит файлу отметку. Снятие с учёта — ТОЛЬКО отложенный
		// wholeFileDone задачи (design.md D2, инвариант I12): явный вызов до
		// отметки вместе с отложенным снимал бы регистрацию задачи,
		// поставленной триггером в окно одной Debug-записи между записью
		// отметки и возвратом; такой триггер отброшен дедупом без записи и
		// повторяется следующим ranged-ответом.
		if avScanHydrateAborted(err) {
			p.armWholeFileInterrupted(t)
		} else {
			// Отказ без кода отмены — не признак спроса: отметка снята,
			// повторов нет (design.md D4, Execution Flow D).
			p.clearWholeFileInterrupted(t.fileID)
		}
		return
	}
	// Исход задачи продолжения (change fix-cfapi-whole-file-resume,
	// итерация 3, design.md D28): успех с замером OnDiskDataSize меньше
	// размера — частичная посадка: отметка ОСТАЁТСЯ (успех её не снимает) с
	// пересчитанной базой и прежним моментом, Debug event=partial; замер не
	// меньше размера либо отказ замера — прежнее снятие (продолжение не
	// нужно либо состояние файла неизвестно). Задачи V2 снимают отметку без
	// замера — как прежде (D4).
	if t.resume {
		if onDisk, ok := p.wholeFileOnDisk(t.path); ok && onDisk < t.size {
			p.rebaseWholeFileInterrupted(t.fileID, t.size, onDisk)
			logger.Debugf("%s", fetchWholeFileResumeText(t.fileID, t.size, onDisk, "partial"))
		} else {
			p.clearWholeFileInterrupted(t.fileID)
		}
	} else {
		p.clearWholeFileInterrupted(t.fileID)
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
