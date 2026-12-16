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

// Полосы приоритетов очереди FETCH_DATA (change add-fetch-priority-lanes,
// design.md D1–D8): планировщик между очередью Dispatcher (приём —
// nextIngress в fetch.go, тот же select, что у legacy-воркера) и воркерами
// пула. Две FIFO-полосы HIGH/LOW: классификация при поступлении
// (classifyFetch — инициатор, high-подсказка, порог порционирования),
// HIGH-first с адаптивным резервом под интерактив (workers/ReserveRatio в
// окне HighGrace с последнего поступления HIGH), уступка выполняемой
// LOW-джобы ждущей HIGH между порциями readFetchPortioned (errFetchYielded
// без ответа ядру; билеты — ровно одна уступка на ждущую HIGH; бюджет
// MaxPreempt → защита), пауза LOW-полосы sentinel-файлом (HOLD: джобы
// держатся в полосе, выполняемые уступают вне бюджета, без рестарта
// движка), aging головы LOW в хвост HIGH (AgeAfter, время паузы не
// считается), выбрасывание отменённых ядром джоб при выборке и маркер
// `[progress] queue: high=N low=M active=K paused=B yielded=U
// high_wait_ms=W` (эмиссия в progressReporter на тике, каденс 2 с).
//
// Инварианты (design.md): Dispatcher, очередь и overflow не меняются;
// legacy-режим (полосы выключены) не создаёт планировщик — поведение пула
// прежнее, sentinel не опрашивается, маркер не выводится. Ожидания —
// только вне мьютекса (каналы wake/stopC); сигналы на admit/done/
// yieldBack/снятии паузы/тике плюс повторный сигнал после успешной выборки
// при оставшейся работе — нет потерянных пробуждений. yielding
// симметрично: плюс в shouldYield (оба пути), минус в первом acquire
// после уступить-цикла. Очереди — container/list: уступившая джоба с
// буфером порции не держится срезом массива (design.md D8).
package cfprovider

import (
	"container/list"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// Дефолты параметров полос (спека «Параметры полос ДОЛЖНЫ иметь значения
// по умолчанию»); переопределение — With* опциями провайдера (тем же
// механизмом, каким задаётся число воркеров — WithFetchWorkers).
const (
	// DefaultFetchLanePausePoll — каденс опроса sentinel-файла паузы.
	DefaultFetchLanePausePoll = 2 * time.Second
	// DefaultFetchLanePreemptAfter — сколько ждёт голова HIGH, прежде чем
	// запрашивать уступку LOW-джобы.
	DefaultFetchLanePreemptAfter = 1 * time.Second
	// DefaultFetchLaneMaxPreempt — бюджет уступок одной LOW-джобы (далее —
	// защита от дальнейших уступок).
	DefaultFetchLaneMaxPreempt = 3
	// DefaultFetchLaneAgeAfter — срок ожидания головы LOW до переноса в
	// хвост HIGH (и минимальный интервал между переносами).
	DefaultFetchLaneAgeAfter = 60 * time.Second
	// DefaultFetchLaneHighGrace — окно после поступления HIGH-джобы, в
	// течение которого держится резерв под интерактив.
	DefaultFetchLaneHighGrace = 60 * time.Second
	// DefaultFetchLaneReserveRatio — доля пула, держимая свободной от LOW
	// в окне HighGrace: reserve = max(1, workers/ReserveRatio).
	DefaultFetchLaneReserveRatio = 3
)

// HydrationPausedFilename — имя sentinel-файла паузы LOW-полосы в
// каталоге состояния (design.md D5): `<state-dir>\hydration-paused`.
// Файлом управляет пользователь через апп (Change B
// add-hydration-queue-control); движок файл не создаёт и не удаляет.
const HydrationPausedFilename = "hydration-paused"

// errFetchYielded — исход уступить-джобы (design.md D4): handleFetchData
// возвращает его ДО ответа ядру; джоба возвращается в хвост LOW. Не
// считается failed/done в прогресс-учёте и не пишется терминальной записью.
var errFetchYielded = errors.New("fetch job yielded back to the low lane")

// fetchLane — полоса очереди.
type fetchLane int

const (
	laneHigh fetchLane = iota // интерактив: чужие читатели, подсказки, мелкие self
	laneLow                   // фон движка: гигантские батчи прогрева/пинов
)

// String — имя полосы для логов.
func (l fetchLane) String() string {
	if l == laneHigh {
		return "high"
	}
	return "low"
}

// classifyFetch — чистая классификация джобы в полосу (design.md D2,
// спека «Планировщик ДОЛЖЕН классифицировать FETCH_DATA-джобы…»): инициатор
// не движок — всегда HIGH (внешний читатель любой длины); явная
// high-подсказка движка — HIGH; инициатор-движок и длина не больше
// HighLenMax (порог порционирования readFetchPortioned) — HIGH
// (интерактивные мелкие чтения владельца); гигант движка — LOW (фоновые
// батчи mount-progress-прогрева и пинов). hintedHigh — место под реестр
// подсказок: в движке его пока нет, production-фидер передаёт false
// (решение кодера в design.md).
//
// explicitHydration — признак флага CallbackFetchDataFlagExplicitHydration
// в колбэке (change add-explicit-hydration-high, правило 3: после
// hintedHigh и !selfInitiated, до правила длины): блок приложения
// («Скачать сейчас» ≤ HighLenMax) — HIGH независимо от инициатора. Блоки
// длиннее HighLenMax полосу по флагу не меняют (гигант остаётся LOW —
// иначе движковые store.Hydrate-гиганты перестали бы уступать).
// Параметр вариадический: контракт формально закрепляет существующие
// вызовы (feeder), а существующие тесты (fetch_lanes_test.go) не правятся —
// они продолжают вызывать 4-аргументную форму (флаг не задан = false).
func classifyFetch(highLenMax, length int64, selfInitiated, hintedHigh bool, explicitHydration ...bool) fetchLane {
	explicit := len(explicitHydration) > 0 && explicitHydration[0]
	switch {
	case !selfInitiated:
		return laneHigh
	case hintedHigh:
		return laneHigh
	case explicit && length <= highLenMax:
		// Явная гидрация приложения ≤ HighLenMax — контракт движок↔апп
		// (change add-explicit-hydration-high): правило выделено отдельной
		// веткой до правила длины.
		return laneHigh
	case length <= highLenMax:
		return laneHigh
	default:
		return laneLow
	}
}

// laneJob — джоба в полосе (design.md D8): указатель живёт в list.List
// (уступившая джоба с недоставленным буфером не держится срезом массива).
// Все поля, кроме job, пишет планировщик под mu.
type laneJob struct {
	job     *cfapi.FetchDataJob // задание диспетчера (владелец буфера/ответа)
	lane    fetchLane           // текущая полоса (admit; aging LOW→HIGH; yieldBack → LOW)
	enqAt   time.Time           // момент постановки в текущую полосу (ожидание)
	preempt int                 // число уступок из-за HIGH (бюджет MaxPreempt)
	// protected — защита от уступок из-за HIGH: выставляется при исчерпании
	// бюджета MaxPreempt и при aging-переносе в HIGH. Защищённая и попавшая
	// в HIGH джоба не уступает по HIGH и не учитывается в high_wait
	// маркера; ПАУЗА сильнее защиты — выполняемая защищённая LOW уступает
	// на границе порции вне бюджета (спека «Пауза LOW-полосы», carve-out'а
	// для защищённых нет).
	protected bool
	// ticket — билет уступки (design.md «Число уступок равно числу
	// непокрытых HIGH»): выдаётся в shouldYield ровно одной джобе на
	// ждущую непокрытую HIGH; учитывается в yieldBack (уступка из-за HIGH,
	// не пауза).
	ticket bool
	// pauseYld — уступка по паузе: вне бюджета MaxPreempt и вне yielded
	// маркера (спека «Пауза LOW-полосы»).
	pauseYld bool
}

// fetchLanesConfig — параметры полос (design.md, эскиз): собирается в New
// из дефолтов и переопределяется With* до Start; HighLenMax — порог
// порционирования (hydrationPortion). Неположительные значения
// интерпретируются буквально по спеке: HighGrace <= 0 — резерв действует
// всегда; AgeAfter <= 0 — перенос не ограничен; PreemptAfter <= 0 —
// уступка без ожидания; MaxPreempt <= 0 — уступок из-за HIGH нет.
// PausePoll <= 0 — дефолт (каденс таймера обязан быть положительным).
type fetchLanesConfig struct {
	Enabled      bool          // полосы включены (WithFetchLanes)
	PauseFile    string        // sentinel-файл паузы; пуст — не опрашивается
	HighLenMax   int64         // порог HIGH-классификации self-джоб (= порция)
	PausePoll    time.Duration // каденс опроса sentinel
	PreemptAfter time.Duration // ожидание головы HIGH до запроса уступки
	MaxPreempt   int           // бюджет уступок джобы из-за HIGH
	AgeAfter     time.Duration // срок ожидания LOW до aging-переноса
	HighGrace    time.Duration // окно адаптивного резерва
	ReserveRatio int           // доля пула под резерв (workers/ratio, min 1)
}

// defaultFetchLanesConfig — конфиг по умолчанию (спека «Пул без
// переопределений использует значения по умолчанию»): полосы выключены
// (legacy FIFO), sentinel не задан.
func defaultFetchLanesConfig() fetchLanesConfig {
	return fetchLanesConfig{
		Enabled:      false,
		PauseFile:    "",
		HighLenMax:   hydrationPortion,
		PausePoll:    DefaultFetchLanePausePoll,
		PreemptAfter: DefaultFetchLanePreemptAfter,
		MaxPreempt:   DefaultFetchLaneMaxPreempt,
		AgeAfter:     DefaultFetchLaneAgeAfter,
		HighGrace:    DefaultFetchLaneHighGrace,
		ReserveRatio: DefaultFetchLaneReserveRatio,
	}
}

// fetchQueueSnapshot — снимок полос для маркера очереди (design.md D7):
// high/low — ждущие в полосах, active — занятые воркеры, paused — пауза,
// yielded — накопленные уступки из-за HIGH, highWait — максимальное
// ожидание незащищённых HIGH с прошлого вывода.
type fetchQueueSnapshot struct {
	high     int
	low      int
	active   int
	paused   bool
	yielded  int
	highWait time.Duration
}

// formatQueueMarker — маркер очереди (design.md D7, спека «Движок ДОЛЖЕН
// выводить маркер очереди»): фиксированный порядок ключей, контракт с
// аппом (Change B add-hydration-queue-control).
func formatQueueMarker(s fetchQueueSnapshot) string {
	return fmt.Sprintf("[progress] queue: high=%d low=%d active=%d paused=%t yielded=%d high_wait_ms=%d",
		s.high, s.low, s.active, s.paused, s.yielded, s.highWait.Milliseconds())
}

// queueMarkerState — состояние серии эмиссии маркера очереди (правило —
// как у серий progressKindState): на каждом тике при непустом состоянии
// (K > 0 или N + M > 0 или B = true); одна финальная строка при переходе
// в простой или изменении в простом; тишина в простом без паузы.
type queueMarkerState struct {
	inSeries bool
	last     fetchQueueSnapshot
}

// step решает эмиссию маркера очереди на тике репортера. Изменение в
// простом сравняется по СТАБИЛЬНОЙ части снапшота (без high_wait): W —
// величина «с прошлого вывода», сбрасывается каждым выводом и сама по
// себе изменением состояния не считается (иначе сброс W в простоте
// порождал бы одиночную строку на каждый следующий тик).
func (st *queueMarkerState) step(s fetchQueueSnapshot) string {
	nonIdle := s.active > 0 || s.high+s.low > 0 || s.paused
	stable := s
	stable.highWait = 0
	lastStable := st.last
	lastStable.highWait = 0
	var line string
	switch {
	case nonIdle:
		line = formatQueueMarker(s)
		st.inSeries = true
	case st.inSeries || stable != lastStable:
		line = formatQueueMarker(s)
		st.inSeries = false
	default:
		return ""
	}
	st.last = s
	return line
}

// fetchLanes — планировщик полос (design.md D1): один экземпляр на пул
// гидратации; фидер складывает джобы из очереди Dispatcher, воркеры
// разбирают полосы acquire'ем. mu — короткие критические секции; все
// ожидания (wake/stopC) — вне мьютекса.
type fetchLanes struct {
	cfg     fetchLanesConfig
	workers int                       // размер пула (для резерва; < 1 → 1)
	onDrop  func(*cfapi.FetchDataJob) // выброшенные при выборке отменённые: сброс окон агрегатора + снятие с учёта (fetchLanesOnDrop)
	now     func() time.Time          // часы (time.Now; тесты подставляют фейковые)

	mu          sync.Mutex
	high, low   list.List     // очереди полос (FIFO, хвост — PushBack)
	runHigh     int           // выполняемые джобы из HIGH
	runLow      int           // выполняемые джобы из LOW
	idle        int           // воркеры, паркующиеся в acquire (свободные)
	yielding    int           // джобы между решением shouldYield и повторным acquire
	paused      bool          // пауза LOW-полосы (sentinel-файл)
	pauseStart  time.Time     // момент постановки на паузу (заморозка aging)
	lastHighAt  time.Time     // последнее поступление HIGH (окно HighGrace)
	lastPromoAt time.Time     // последний aging-перенос (не чаще раза в AgeAfter)
	yieldTotal  int           // накопленные уступки из-за HIGH (yielded маркера)
	highWaitMax time.Duration // max ожидание незащищённых HIGH до вывода маркера

	wake     chan struct{} // сигнал воркерам «состояние могло измениться» (cap 1)
	stopC    chan struct{} // закрытие — stop()
	stopOnce sync.Once
}

// newFetchLanes — планировщик для пула из workers воркеров; конфиг
// нормализуется (workers < 1 → 1, ReserveRatio < 1 → дефолт, PausePoll
// <= 0 → дефолт). lastHighAt — момент создания: резерв под интерактив
// активен с самого старта пула (решение кодера в design.md).
func newFetchLanes(cfg fetchLanesConfig, workers int) *fetchLanes {
	if workers < 1 {
		workers = 1
	}
	if cfg.ReserveRatio < 1 {
		cfg.ReserveRatio = DefaultFetchLaneReserveRatio
	}
	if cfg.PausePoll <= 0 {
		cfg.PausePoll = DefaultFetchLanePausePoll
	}
	now := time.Now
	return &fetchLanes{
		cfg:        cfg,
		workers:    workers,
		now:        now,
		lastHighAt: now(),
		wake:       make(chan struct{}, 1),
		stopC:      make(chan struct{}),
	}
}

// pollInterval — каденс опроса sentinel (конфиг нормализован в
// newFetchLanes; страховка для планировщиков, собранных вручную).
func (l *fetchLanes) pollInterval() time.Duration {
	if l.cfg.PausePoll <= 0 {
		return DefaultFetchLanePausePoll
	}
	return l.cfg.PausePoll
}

// signal — неблокирующий сигнал «состояние могло измениться» (cap 1:
// со-битые сигналы схлопываются, состояние перепроверяется под mu).
func (l *fetchLanes) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// stop — остановка планировщика (идемпотентно): закрывает stopC — все
// acquire и run разблокируются немедленно. Вызывается при завершении
// legacy-цикла воркера (ctx/stop) и из run (design.md, инварианты).
func (l *fetchLanes) stop() {
	l.stopOnce.Do(func() {
		close(l.stopC)
		l.signal()
	})
}

// admit — постановка джобы фидером (design.md, хуки): классификация и
// хвост соответствующей полосы, сигнал воркерам. explicitHydration —
// вариадический признак флага ExplicitHydration колбэка (change
// add-explicit-hydration-high; см. classifyFetch — существующие вызовы
// без флага не правятся).
func (l *fetchLanes) admit(job *cfapi.FetchDataJob, length int64, selfInitiated, hintedHigh bool, explicitHydration ...bool) {
	explicit := len(explicitHydration) > 0 && explicitHydration[0]
	lane := classifyFetch(l.cfg.HighLenMax, length, selfInitiated, hintedHigh, explicit)
	lj := &laneJob{job: job, lane: lane, enqAt: l.now()}
	l.mu.Lock()
	if lane == laneHigh {
		l.lastHighAt = lj.enqAt
		l.high.PushBack(lj)
	} else {
		l.low.PushBack(lj)
	}
	l.mu.Unlock()
	l.signal()
}

// acquire — взятие следующей джобы воркером (design.md, хуки): голова
// HIGH; иначе голова LOW при отсутствии паузы и свободном LOW-слоте
// (runLow < workers - reserve). afterYield — первый вызов после
// yieldBack: снимает учёт уступающей джобы (инвариант симметрии).
// Блокируется до джобы или stop(); ok=false — остановка пула.
func (l *fetchLanes) acquire(afterYield bool) (*laneJob, bool) {
	first := true
	for {
		l.mu.Lock()
		if afterYield && first {
			// Минус yielding (симметрия с плюсом в shouldYield) — ровно
			// один раз на уступить-цикл воркера.
			if l.yielding > 0 {
				l.yielding--
			}
			first = false
		}
		now := l.now()
		if lj := l.pickLocked(now); lj != nil {
			more := l.pickableLocked(now)
			l.mu.Unlock()
			if more {
				// Работа осталась — разбудить следующего (нет потерянных
				// пробуждений при coalescing сигналов).
				l.signal()
			}
			return lj, true
		}
		l.idle++
		l.mu.Unlock()
		select {
		case <-l.wake:
		case <-l.stopC:
			l.mu.Lock()
			if l.idle > 0 {
				l.idle--
			}
			l.mu.Unlock()
			return nil, false
		}
		l.mu.Lock()
		l.idle--
		l.mu.Unlock()
	}
}

// pickLocked — выборка джобы: HIGH-first; LOW — без паузы и в пределах
// LOW-слотов. Отменённые ядром джобы выбрасываются при выборке (спека
// «Отменённые ядром джобы ДОЛЖНЫ выбрасываться при выборке»): воркер не
// занимается, ответ фильтру не требуется — он сам запросил отмену.
func (l *fetchLanes) pickLocked(now time.Time) *laneJob {
	if lj := l.popReadyLocked(laneHigh); lj != nil {
		l.runHigh++
		if !lj.protected {
			// Ожидание незащищённой HIGH — в high_wait маркера (защищённые
			// — aging-переносы — приоритет и так получили).
			if w := now.Sub(lj.enqAt); w > l.highWaitMax {
				l.highWaitMax = w
			}
		}
		return lj
	}
	if !l.paused && l.low.Len() > 0 && l.runLow < l.workers-l.reserveLocked(now) {
		if lj := l.popReadyLocked(laneLow); lj != nil {
			l.runLow++
			return lj
		}
	}
	return nil
}

// popReadyLocked — голова полосы, пропуская отменённые (выброс при
// выборке); onDrop — снятие с учёта диспетчера (реестр активных заданий
// не течёт; ответа фильтру нет — kernel сам отменил запрос).
func (l *fetchLanes) popReadyLocked(lane fetchLane) *laneJob {
	q := &l.low
	if lane == laneHigh {
		q = &l.high
	}
	for e := q.Front(); e != nil; {
		lj := e.Value.(*laneJob)
		next := e.Next()
		if lj.job.Cancel.Load() {
			q.Remove(e)
			logger.Debugf("FETCH_DATA fileID=%d: dropped canceled job from %s lane", lj.job.FileID, lane)
			if l.onDrop != nil {
				l.onDrop(lj.job)
			}
			e = next
			continue
		}
		q.Remove(e)
		return lj
	}
	return nil
}

// reserveLocked — резерв под интерактив (design.md D3, спека
// «Диспетчеризация ДОЛЖНА быть HIGH-first…»): max(1, workers/ratio), пока
// с последнего поступления HIGH не прошло HighGrace; HighGrace <= 0 —
// резерв действует всегда.
func (l *fetchLanes) reserveLocked(now time.Time) int {
	if l.cfg.HighGrace > 0 && now.Sub(l.lastHighAt) >= l.cfg.HighGrace {
		return 0
	}
	r := l.workers / l.cfg.ReserveRatio
	if r < 1 {
		r = 1
	}
	return r
}

// pickableLocked — есть ли работа, которую воркер мог бы взять сейчас
// (для цепочки сигналов после успешной выборки).
func (l *fetchLanes) pickableLocked(now time.Time) bool {
	if l.high.Len() > 0 {
		return true
	}
	return !l.paused && l.low.Len() > 0 && l.runLow < l.workers-l.reserveLocked(now)
}

// shouldYield — запрос уступки обработчиком LOW-джобы между порциями
// (design.md D4, спека «Выполняемая LOW-джоба ДОЛЖНА уступать…»): пауза —
// уступка вне бюджета (HOLD), ДО проверки защиты — carve-out'а для
// защищённых в спеке «Пауза LOW-полосы» нет, приостановка фона обязана
// останавливать любую выполняемую LOW-джобу («не позже PausePoll плюс одна
// граница порции ни одна LOW-джоба не выполняется»); паузная уступка не
// трогает ticket/preempt — защита (бюджет MaxPreempt) сохраняется после
// снятия паузы. Без паузы — голова HIGH ждёт ≥ PreemptAfter, ждущих HIGH
// больше, чем свободных воркеров и уже уступающих, джоба не защищена и не
// исчерпала бюджет MaxPreempt. HIGH-джобы не уступают.
func (l *fetchLanes) shouldYield(lj *laneJob) bool {
	if lj == nil || lj.lane == laneHigh {
		return false
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// Пауза: выполняемые LOW уступают на следующей проверке (спека
	// «Пауза LOW-полосы»); такие уступки НЕ учитываются в MaxPreempt и
	// действуют в том числе на защищённых (бюджет исчерпан).
	if l.paused {
		lj.pauseYld = true
		lj.ticket = false
		l.yielding++
		return true
	}
	if lj.protected {
		return false
	}
	// Бюджет уступок: MaxPreempt исчерпан — защита (спека «бюджет
	// уступок»; MaxPreempt <= 0 — уступок из-за HIGH нет).
	if lj.preempt >= l.cfg.MaxPreempt {
		return false
	}
	head := l.high.Front()
	if head == nil {
		return false
	}
	hj := head.Value.(*laneJob)
	if now.Sub(hj.enqAt) < l.cfg.PreemptAfter {
		return false
	}
	// Ждущих HIGH больше, чем свободных воркеров и уже уступающих: иначе
	// свободные воркеры сами возьмут HIGH (выборка HIGH-first).
	if l.high.Len() <= l.idle+l.yielding {
		return false
	}
	// Билет: ровно одна уступка на одну ждущую HIGH.
	lj.ticket = true
	lj.pauseYld = false
	l.yielding++
	return true
}

// yieldBack — возврат уступившей джобы в хвост LOW (design.md D4, спека:
// «джоба SHALL вернуться в хвост LOW»); билетная уступка учитывается в
// yielded маркера и в бюджете MaxPreempt (исчерпание — защита);
// паузная — вне учёта. Ожидание в полосе начинается заново.
func (l *fetchLanes) yieldBack(lj *laneJob) {
	now := l.now()
	l.mu.Lock()
	if lj.lane == laneHigh {
		l.runHigh--
	} else {
		l.runLow--
	}
	if lj.ticket {
		lj.ticket = false
		l.yieldTotal++
		lj.preempt++
		if lj.preempt >= l.cfg.MaxPreempt {
			lj.protected = true
		}
	}
	lj.pauseYld = false
	lj.lane = laneLow
	lj.enqAt = now
	l.low.PushBack(lj)
	l.mu.Unlock()
	l.signal()
}

// done — джоба обслужена до ответа (design.md, хуки): слот освобождён,
// сигнал — освободившийся слот может открыть LOW для паркующихся
// воркеров.
func (l *fetchLanes) done(lj *laneJob) {
	l.mu.Lock()
	if lj.lane == laneHigh {
		l.runHigh--
	} else {
		l.runLow--
	}
	l.mu.Unlock()
	l.signal()
}

// checkPause — опрос sentinel-файла паузы (спека «Пауза LOW-полосы»):
// файл существует — пауза; любая ошибка проверки (в том числе отсутствие
// файла) — «нет паузы». Пустой PauseFile — пауза не настроена, файл не
// опрашивается. Читается при старте пула (run) и далее каждые PausePoll.
func (l *fetchLanes) checkPause(now time.Time) {
	if l.cfg.PauseFile == "" {
		return
	}
	_, err := os.Stat(l.cfg.PauseFile)
	l.setPaused(now, err == nil)
}

// setPaused — перевод паузы (design.md D5, HOLD): LOW не диспетчеризуется
// и выполняемые LOW уступают на следующей проверке; при снятии паузы —
// ожидания LOW-джоб, застигнутых паузой, замораживаются (время паузы не
// считается — спека aging) и воркеры получают сигнал.
func (l *fetchLanes) setPaused(now time.Time, paused bool) {
	l.mu.Lock()
	if l.paused == paused {
		l.mu.Unlock()
		return
	}
	l.paused = paused
	var wake bool
	if paused {
		l.pauseStart = now
	} else {
		d := now.Sub(l.pauseStart)
		for e := l.low.Front(); e != nil; e = e.Next() {
			lj := e.Value.(*laneJob)
			// Заморозка распространяется на джобы, застигнутые паузой;
			// поступившие/уступившие во время паузы ждут с нуля.
			if lj.enqAt.Before(l.pauseStart) {
				lj.enqAt = lj.enqAt.Add(d)
			}
		}
		wake = true
	}
	l.mu.Unlock()
	if wake {
		l.signal() // снятие паузы — сигнал (инвариант design.md)
	}
}

// ageTick — aging головы LOW (design.md D6, спека «LOW-джобы НЕ ДОЛЖНЫ
// голодать»): голова, ждавшая не меньше AgeAfter (время паузы не
// считается — заморозка в setPaused), переносится в хвост HIGH с защитой;
// не чаще одного переноса за AgeAfter; во время паузы переносы не
// выполняются.
func (l *fetchLanes) ageTick(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.paused || l.low.Len() == 0 {
		return
	}
	if now.Sub(l.lastPromoAt) < l.cfg.AgeAfter {
		return
	}
	head := l.low.Front().Value.(*laneJob)
	if now.Sub(head.enqAt) < l.cfg.AgeAfter {
		return
	}
	l.low.Remove(l.low.Front())
	head.lane = laneHigh
	head.protected = true
	l.high.PushBack(head)
	l.lastPromoAt = now
	// Сигнал — неблокирующая посылка, безопасна под mu (ожидания воркеров
	// стоят на канале wake, а не на мьютексе).
	l.signal()
}

// tick — один шаг фонового цикла (design.md, инварианты: сигнал на тике —
// переоценка резерва по истечении HighGrace, aging, смена паузы).
// Отдельный метод — тесты двигают время без реального каденса.
func (l *fetchLanes) tick(now time.Time) {
	l.checkPause(now)
	l.ageTick(now)
	l.signal()
}

// run — фоновый цикл планировщика (design.md, эскиз): чтение sentinel при
// старте пула (спека «Пауза…»: «Файл SHALL читаться при старте пула») и
// далее каждые PausePoll — опрос паузы, aging и сигнал воркерам. Остановка
// — закрытие stop (пул остановлен) или stopC (lanes.stop()).
func (l *fetchLanes) run(stop chan struct{}) {
	l.tick(l.now())
	ticker := time.NewTicker(l.pollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			l.stop()
			return
		case <-ticker.C:
			l.tick(l.now())
		}
	}
}

// snapshot — снимок полос для маркера очереди (design.md D7): счётчики,
// пауза, накопленные уступки и максимальное ожидание незащищённых HIGH
// с прошлого вывода (включая ждущих сейчас) — с сбросом highWaitMax
// (W считается заново между выводами маркера).
func (l *fetchLanes) snapshot() fetchQueueSnapshot {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	s := fetchQueueSnapshot{
		high:    l.high.Len(),
		low:     l.low.Len(),
		active:  l.runHigh + l.runLow,
		paused:  l.paused,
		yielded: l.yieldTotal,
	}
	w := l.highWaitMax
	for e := l.high.Front(); e != nil; e = e.Next() {
		lj := e.Value.(*laneJob)
		if lj.protected {
			continue
		}
		if d := now.Sub(lj.enqAt); d > w {
			w = d
		}
	}
	l.highWaitMax = 0
	s.highWait = w
	return s
}

// newFetchLanesIfEnabled — планировщик полос для пула гидратации; nil —
// полосы выключены: legacy FIFO без опроса sentinel и без маркера (спека
// «Полосы ДОЛЖНЫ включаться явно; без них диспетчеризация остаётся FIFO»).
func (p *Provider) newFetchLanesIfEnabled() *fetchLanes {
	if !p.fetchLanesCfg.Enabled {
		return nil
	}
	return newFetchLanes(p.fetchLanesCfg, p.fetchWorkers)
}
