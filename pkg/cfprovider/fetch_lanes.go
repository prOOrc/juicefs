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

// Константы backoff файла (change add-fetch-worker-release-antihang,
// design.md D8, амендимент D8 17.12): после abandon или отвергнутого
// фильтром ответа следующие джобы файла удерживаются в полосе — 2 с после
// первого исхода, удвоение при каждом следующем до потолка 30 с (база взята
// равной PausePoll — разблокировка запаздывает не больше тика планировщика).
// ЭСКАЛАЦИЯ (живой факт стенда 17.12 — перманентные серверные висяки на
// meta-Read не должны ретраиться каждые 30 с вечно): с 4-го исхода серии
// кап удваивается за каждый новый abandon — 60 с, 120 с, 240 с, … до
// fetchBackoffLongCap 10 минут. Запись файла без исходов 10 минут
// удаляется (TTL-чистка не трогает запись с живым until).
// ИСКЛЮЧЕНИЕ (change fix-cfapi-backoff-after-interrupted-hydration):
// отвергнутый ответ после ухода потребителя (отметка «потребитель ушёл»,
// константы ниже) серию паузы не строит, не удлиняет и не снимает —
// ветка нейтрализации в noteOutcome.
const (
	fetchBackoffBase        = 2 * time.Second
	fetchBackoffMax         = 30 * time.Second
	fetchBackoffIdleTTL     = 10 * time.Minute
	fetchBackoffCapAttempts = 3                // первые исходы серии — быстрый ритм (транзиентные зависания)
	fetchBackoffLongCap     = 10 * time.Minute // потолок эскалации капа
)

// Отметка «потребитель ушёл» (change fix-cfapi-backoff-after-interrupted-
// hydration): уход потребителя (хендл закрыт) платформа оформляет отменой
// его запросов и отвержением ответов на них (0x8007018e). Для планировщика
// полос такой отвергнутый ответ — не признак зависания: серия паузы файла
// после него не строится (ветка нейтрализации в noteOutcome — исключение
// из таблицы пауз выше).
const (
	// fetchFilterIOTimeout — наблюдённый на стенде IO-таймаут фильтра: отмена
	// запроса приходит ровно через 60 с после FETCH_DATA (serve-int2e.log.err
	// 19.12: постановка 18:57:31.8 → CANCEL_FETCH_DATA 18:58:31.799894), с
	// флагом IO timeout или без него. Опорное значение для порога ниже.
	fetchFilterIOTimeout = 60 * time.Second
	// fetchConsumerGoneMaxAge — порог возраста задания-владельца отмены: 3/4
	// таймаута фильтра. Отмена молодого задания — потребитель закрыл хендл
	// (W5ka: 3,4 с; W5k: ≈11,4 с); отмена по таймауту приходит не раньше
	// таймаута фильтра (запас 15 с). Джоба 44,7 МиБ на стенде обслуживается
	// 35-38 с — порог выше: «закрыл, не дождавшись конца джобы» попадает в
	// отметку.
	fetchConsumerGoneMaxAge = fetchFilterIOTimeout * 3 / 4
	// fetchConsumerGoneTTL — срок жизни отметки: терминалы заданий, застрявших
	// в CfExecute на момент отмены, возвращаются через секунды (W5ka: 8,9 с);
	// двух таймаутов фильтра достаточно. Дольше отметка мешала бы учёту
	// подлинных отказов заданий, поставленных до неё.
	fetchConsumerGoneTTL = 2 * fetchFilterIOTimeout
)

// consumerGoneCancel — чистый предикат отметки «потребитель ушёл»: отмена
// относится к заданию моложе fetchConsumerGoneMaxAge и не несёт флага IO
// timeout (CallbackCancelFlagIOTimeout — фильтр прервал запрос по своему
// таймауту; тот же класс, что ClassifyCancelFlags даёт «timeout»).
// Отрицательный возраст отметки не даёт.
func consumerGoneCancel(age time.Duration, flags uint32) bool {
	return age >= 0 && age < fetchConsumerGoneMaxAge && flags&cfapi.CallbackCancelFlagIOTimeout == 0
}

// noteConsumerGone — поставить или обновить отметку «потребитель ушёл»
// файла: момент — по часам планировщика. Debug-запись — по одной на вызов,
// вне mu. Вызывается наблюдателем отмены на стеке колбэка.
func (l *fetchLanes) noteConsumerGone(fileID uint64, age time.Duration, flags uint32) {
	if fileID == 0 {
		return
	}
	now := l.now()
	l.mu.Lock()
	l.consumerGone[fileID] = now
	l.mu.Unlock()
	logger.Debugf("%s", fetchBackoffMarkText(fileID, age, flags))
}

// consumerGoneLocked — нейтрален ли исход Rejected джобы файла (вызывается
// под l.mu): у файла жива отметка (не старше fetchConsumerGoneTTL) и джоба
// поставлена в очередь не позже отметки. Нулевой queuedAt (задание вне
// диспетчера) — не нейтрален: отметка действует только на задания с
// известным моментом постановки.
func (l *fetchLanes) consumerGoneLocked(now time.Time, fileID uint64, queuedAt time.Time) bool {
	if queuedAt.IsZero() {
		return false
	}
	at, ok := l.consumerGone[fileID]
	if !ok || now.After(at.Add(fetchConsumerGoneTTL)) {
		return false
	}
	return !queuedAt.After(at)
}

// fetchBackoffMarkText — чистая сборка Debug-записи отметки.
func fetchBackoffMarkText(fileID uint64, age time.Duration, flags uint32) string {
	return fmt.Sprintf("FETCH_BACKOFF fileID=%d: consumer gone mark set (cancel age=%dms flags=%#x)",
		fileID, age.Milliseconds(), flags)
}

// fetchBackoffNeutralizedText — чистая сборка Debug-записи нейтрализованного
// исхода; since — возраст отметки на момент исхода.
func fetchBackoffNeutralizedText(fileID uint64, since time.Duration) string {
	return fmt.Sprintf("FETCH_BACKOFF fileID=%d: rejected outcome neutralized (consumer gone mark set %s ago)",
		fileID, since.Truncate(time.Millisecond))
}

// fetchBackoffHeldNeutralizedText — чистая сборка Debug-записи исхода,
// нейтрализованного отметкой «отмена удержана» (change
// fix-cfapi-avstall-reject-after-hold, design.md D6); since — возраст отметки
// на момент исхода.
func fetchBackoffHeldNeutralizedText(fileID uint64, since time.Duration) string {
	return fmt.Sprintf("FETCH_BACKOFF fileID=%d: rejected outcome neutralized (cancel held %s ago)",
		fileID, since.Truncate(time.Millisecond))
}

// fetchBackoff — пауза файла после неудачных исходов (design.md D8,
// амендимент D8 17.12): число исходов в серии (удвоение с эскалацией капа
// после третьего исхода), срок разблокировки, момент последнего исхода
// (диагностика; серия и TTL-чистка считаются от until — конца паузы).
type fetchBackoff struct {
	attempts    int
	until       time.Time
	lastFailure time.Time // диагностическое: заполняется, читается тестами
}

// fetchOutcome — исход терминала fetch-джобы для backoff файла (design.md
// D8): успех снимает паузу, abandon и отвергнутый ответ удваивают её.
type fetchOutcome int

const (
	fetchOutcomeOK        fetchOutcome = iota // completed
	fetchOutcomeAbandoned                     // abandon по часам прогресса (D1)
	fetchOutcomeRejected                      // CfExecute вернул ошибочный HRESULT
)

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
	// yieldPending — компенсация уступки при abandon (change
	// add-fetch-worker-release-antihang, design.md D5): shouldYield
	// увеличивает yielding одновременно с постановкой флага; yieldBack
	// снимает флаг (штатный путь), done при живом флаге делает yielding--
	// (воркер покинул уступить-цикл по abandon — acquire(afterYield=true)
	// не последует). Симметрия инварианта I3.
	yieldPending bool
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

	mu           sync.Mutex
	high, low    list.List               // очереди полос (FIFO, хвост — PushBack)
	running      []*laneJob              // выполняемые джобы (дедупликация, design.md D7; ≤ workers записей, проверка O(workers))
	runHigh      int                     // выполняемые джобы из HIGH
	runLow       int                     // выполняемые джобы из LOW
	idle         int                     // воркеры, паркующиеся в acquire (свободные)
	yielding     int                     // джобы между решением shouldYield и повторным acquire
	paused       bool                    // пауза LOW-полосы (sentinel-файл)
	pauseStart   time.Time               // момент постановки на паузу (заморозка aging)
	lastHighAt   time.Time               // последнее поступление HIGH (окно HighGrace)
	lastPromoAt  time.Time               // последний aging-перенос (не чаще раза в AgeAfter)
	yieldTotal   int                     // накопленные уступки из-за HIGH (yielded маркера)
	highWaitMax  time.Duration           // max ожидание незащищённых HIGH до вывода маркера
	backoff      map[uint64]fetchBackoff // паузы файлов по FileID (design.md D8)
	consumerGone map[uint64]time.Time    // отметки «потребитель ушёл» по FileID (design.md D2)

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
		cfg:          cfg,
		workers:      workers,
		now:          now,
		lastHighAt:   now(),
		backoff:      make(map[uint64]fetchBackoff),
		consumerGone: make(map[uint64]time.Time),
		wake:         make(chan struct{}, 1),
		stopC:        make(chan struct{}),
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
// popReadyLocked пропускает перекрытые (дедуп, design.md D7) и джобы файлов
// в паузе (backoff, design.md D8) с оставлением в полосе — выборка берёт
// первую берущуюся; взятая джоба попадает в running (для дедупа).
func (l *fetchLanes) pickLocked(now time.Time) *laneJob {
	if lj := l.popReadyLocked(laneHigh); lj != nil {
		l.runHigh++
		l.running = append(l.running, lj)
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
			l.running = append(l.running, lj)
			return lj
		}
	}
	return nil
}

// popReadyLocked — первая берущаяся джоба полосы: отменённые выбрасываются
// (выброс при выборке; onDrop — снятие с учёта диспетчера, реестр активных
// заданий не течёт; ответа фильтру нет — kernel сам отменил запрос),
// перекрытые выполняемой (design.md D7) и джобы файлов в паузе (design.md
// D8) ОСТАЮТСЯ в полосе — воркер не занимается.
func (l *fetchLanes) popReadyLocked(lane fetchLane) *laneJob {
	q := &l.low
	if lane == laneHigh {
		q = &l.high
	}
	now := l.now()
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
		if l.heldLocked(now, lj.job.FileID) || l.overlapBlockedLocked(lj) {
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
// (для цепочки сигналов после успешной выборки); согласован с правилами
// выборки (design.md D7/D8): перекрытые и файлы в паузе не считаются.
func (l *fetchLanes) pickableLocked(now time.Time) bool {
	if l.firstPickableLocked(laneHigh) {
		return true
	}
	return !l.paused && l.low.Len() > 0 && l.runLow < l.workers-l.reserveLocked(now) && l.firstPickableLocked(laneLow)
}

// firstPickableLocked — есть ли в полосе джоба, которую воркер мог бы взять
// сейчас (не отменена — такие выбрасываются при выборке, не в паузе файла,
// не перекрыта выполняемой; design.md D7/D8).
func (l *fetchLanes) firstPickableLocked(lane fetchLane) bool {
	q := &l.low
	if lane == laneHigh {
		q = &l.high
	}
	now := l.now()
	for e := q.Front(); e != nil; e = e.Next() {
		lj := e.Value.(*laneJob)
		if lj.job.Cancel.Load() {
			return true // будет выброшена при выборке — выборка что-то вернёт
		}
		if !l.heldLocked(now, lj.job.FileID) && !l.overlapBlockedLocked(lj) {
			return true
		}
	}
	return false
}

// pickableHighLocked — первая берущаяся HIGH и число берущихся HIGH
// (design.md D7: правило дедупликации учитывается в shouldYield —
// «голова HIGH — первая берущаяся, счёт ждущих HIGH — число берущихся»).
func (l *fetchLanes) pickableHighLocked(now time.Time) (*laneJob, int) {
	var first *laneJob
	n := 0
	for e := l.high.Front(); e != nil; e = e.Next() {
		lj := e.Value.(*laneJob)
		if lj.job.Cancel.Load() || (!l.heldLocked(now, lj.job.FileID) && !l.overlapBlockedLocked(lj)) {
			if first == nil {
				first = lj
			}
			n++
		}
	}
	return first, n
}

// fetchSizeClassOf — класс размера для дедупликации (design.md D7):
// обе джобы одного класса — обе короче окна агрегации (4 МиБ) либо обе
// не короче.
func fetchSizeClassOf(length int64) int {
	if length < fetchAggWindowBytes {
		return 0 // мелкая
	}
	return 1 // гигант
}

// rangesOverlap — пересечение обязательных диапазонов [off, off+len):
// пустые диапазоны (len <= 0) не пересекаются ни с чем.
func rangesOverlap(off1, len1, off2, len2 int64) bool {
	if len1 <= 0 || len2 <= 0 {
		return false
	}
	return off1 < off2+len2 && off2 < off1+len1
}

// heldLocked — файл в паузе (design.md D8): джобы файла не берутся до
// until (остаются в полосе, воркер не занят).
func (l *fetchLanes) heldLocked(now time.Time, fileID uint64) bool {
	if fileID == 0 {
		return false // джобы без FileID (тестовые) паузой не блокируются
	}
	b, ok := l.backoff[fileID]
	if !ok {
		return false
	}
	return now.Before(b.until)
}

// overlapBlockedLocked — дедупликация (design.md D7): планировщик не берёт
// ждущую джобу J, пока есть выполняемая R, для которой одновременно: тот же
// job.FileID (inode — есть у всех колбэчных джоб), пересекаются
// обязательные диапазоны, одинаковый класс размера (обе короче 4 МиБ либо
// обе не короче) и R в HIGH либо в той же полосе, что J. HIGH-джоба не ждёт
// LOW-джобу; мелкая не ждёт гиганта; гигант за гигантом (зомби-цикл
// re-issue) и мелкая за мелкой — дедуплицируются. Файл без FileID не
// блокирует (нет идентичности). В legacy FIFO планировщика нет — правило
// не действует.
func (l *fetchLanes) overlapBlockedLocked(lj *laneJob) bool {
	if lj.job.FileID == 0 {
		return false
	}
	for _, r := range l.running {
		if r == lj {
			continue
		}
		if r.job.FileID != lj.job.FileID {
			continue
		}
		if r.lane != laneHigh && r.lane != lj.lane {
			continue
		}
		if fetchSizeClassOf(r.job.RequiredLength) != fetchSizeClassOf(lj.job.RequiredLength) {
			continue
		}
		if !rangesOverlap(r.job.RequiredOffset, r.job.RequiredLength, lj.job.RequiredOffset, lj.job.RequiredLength) {
			continue
		}
		return true
	}
	return false
}

// runningHasLocked — джоба ещё числится выполняемой (ревью MINOR 3:
// shouldYield уступает только живого владельца); срез ≤ workers записей —
// линейный поиск допустим.
func (l *fetchLanes) runningHasLocked(lj *laneJob) bool {
	for _, r := range l.running {
		if r == lj {
			return true
		}
	}
	return false
}

// removeRunningLocked — снятие выполняемой джобы с учёта дедупликации
// (done/yieldBack); срез ≤ workers записей — линейный поиск допустим.
func (l *fetchLanes) removeRunningLocked(lj *laneJob) {
	for i, r := range l.running {
		if r == lj {
			l.running = append(l.running[:i], l.running[i+1:]...)
			return
		}
	}
}

// noteOutcome — исход терминала джобы (design.md D8, амендимент D8 17.12,
// итерация 2 ревью; change fix-cfapi-backoff-after-interrupted-hydration):
// OK снимает паузу файла; Abandoned — удвоение от базы до потолка 30 с в
// первых трёх исходах серии, далее кап удваивается за каждый исход до
// 10 минут и держится стабильно; Rejected — то же, КРОМЕ исхода после ухода
// потребителя (нейтрален: у файла жива отметка «потребитель ушёл» и джоба
// поставлена в очередь не позже неё — запись backoff не трогается).
// queuedAt — вариадический момент постановки джобы в очередь (существующие
// вызовы тестов без аргумента сохраняются — прецедент classifyFetch/admit;
// нулевой момент — «не нейтрален»). Серия продолжается, пока исходы приходят
// не позже IdleTTL от конца паузы; после until + IdleTTL тишины запись
// вычищается и следующий abandon начинает новую серию с базы. Сигнал на
// выходе — разблокировка запаздывает не больше тика планировщика
// (design.md D8: база паузы взята равной PausePoll).
func (l *fetchLanes) noteOutcome(fileID uint64, out fetchOutcome, queuedAt ...time.Time) {
	if fileID == 0 {
		return
	}
	var queued time.Time
	if len(queuedAt) > 0 {
		queued = queuedAt[0]
	}
	now := l.now()
	var neutralFor time.Duration
	neutral := false
	l.mu.Lock()
	switch out {
	case fetchOutcomeOK:
		delete(l.backoff, fileID)
	case fetchOutcomeAbandoned, fetchOutcomeRejected:
		if out == fetchOutcomeRejected && l.consumerGoneLocked(now, fileID, queued) {
			// Нейтральный исход (design.md D4/D5): ответ отвергнут, потому что
			// потребитель ушёл. Запись backoff не трогается — серия не
			// начинается, не удлиняется и не снимается.
			neutral, neutralFor = true, now.Sub(l.consumerGone[fileID])
			break
		}
		b, ok := l.backoff[fileID]
		// Серия продолжается, пока исходы приходят не позже IdleTTL от КОНЦА
		// паузы (ревью MAJOR-1 амендимента: серия 8-го исхода с паузой 10 мин
		// = прежний TTL не сбрасывается собственным потолком — кап держится
		// стабильно); после until + IdleTTL тишины запись вычищается — файл
		// «зажил заново» с базы (например, сервер починили).
		if ok && now.After(b.until.Add(fetchBackoffIdleTTL)) {
			ok = false
		}
		if !ok {
			b = fetchBackoff{} // новая серия с базы
		}
		b.attempts++
		// Пауза (амендимент D8 17.12): первые fetchBackoffCapAttempts исходов
		// серии — удвоение от базы с потолком 30 с (быстрый ритм для
		// транзиентных зависаний); далее кап удваивается за каждый новый
		// abandon до fetchBackoffLongCap (перманентные серверные висяки на
		// meta-Read не ретраятся каждые 30 с вечно).
		var d time.Duration
		if b.attempts <= fetchBackoffCapAttempts {
			d = fetchBackoffBase << (b.attempts - 1) // 2/4/8 с
			if d > fetchBackoffMax {
				d = fetchBackoffMax
			}
		} else {
			d = fetchBackoffMax << (b.attempts - fetchBackoffCapAttempts) // 60/120/240/480 с…
			if d > fetchBackoffLongCap || d <= 0 {
				d = fetchBackoffLongCap // потолок эскалации (и переполнение сдвига)
			}
		}
		b.until = now.Add(d)
		b.lastFailure = now
		l.backoff[fileID] = b
	}
	// TTL: тишина дольше IdleTTL от КОНЦА паузы вычищает запись (рост
	// ограничен числом файлов с неудачами). Запись с ЖИВЫМ until не
	// вычищается раньше срока паузы. Отметка «потребитель ушёл» вычищается
	// по своему сроку (fetchConsumerGoneTTL).
	for id, e := range l.backoff {
		if now.After(e.until.Add(fetchBackoffIdleTTL)) {
			delete(l.backoff, id)
		}
	}
	for id, at := range l.consumerGone {
		if now.After(at.Add(fetchConsumerGoneTTL)) {
			delete(l.consumerGone, id)
		}
	}
	l.mu.Unlock()
	if neutral {
		logger.Debugf("%s", fetchBackoffNeutralizedText(fileID, neutralFor))
	}
	l.signal()
}

// shouldYield — запрос уступки обработчиком LOW-джобы между порциями
// (design.md D4, спека «Выполняемая LOW-джоба ДОЛЖНА уступать…»): пауза —
// уступка вне бюджета (HOLD), ДО проверки защиты — carve-out'а для
// защищённых в спеке «Пауза LOW-полосы» нет, приостановка фона обязана
// останавливать любую выполняемую LOW-джобу («не позже PausePoll плюс одна
// граница порции ни одна LOW-джоба не выполняется»); паузная уступка не
// трогает ticket/preempt — защита (бюджет MaxPreempt) сохраняется после
// снятия паузы. Без паузы — первая берущаяся HIGH ждёт ≥ PreemptAfter,
// берущихся HIGH больше, чем свободных воркеров и уже уступающих, джоба не
// защищена и не исчерпала бюджет MaxPreempt. HIGH-джобы не уступают.
// Оба пути ставят yieldPending одновременно с yielding++ (design.md D5:
// компенсация в done, если воркер покинул уступить-цикл по abandon).
// Воркер уже покинул джобу (done после abandon, ревью MINOR 3) — уступать
// некому: проверка «lj в running» в ТОЙ ЖЕ критической секции, что
// yielding++ — окно «isAbandoned в хуке прошёл, потом воркер вышел»
// закрыто (инвариант I3).
func (l *fetchLanes) shouldYield(lj *laneJob) bool {
	if lj == nil || lj.lane == laneHigh {
		return false
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.runningHasLocked(lj) {
		return false
	}
	// Пауза: выполняемые LOW уступают на следующей проверке (спека
	// «Пауза LOW-полосы»); такие уступки НЕ учитываются в MaxPreempt и
	// действуют в том числе на защищённых (бюджет исчерпан).
	if l.paused {
		lj.pauseYld = true
		lj.ticket = false
		l.yielding++
		lj.yieldPending = true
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
	hj, waiting := l.pickableHighLocked(now)
	if hj == nil {
		return false
	}
	if now.Sub(hj.enqAt) < l.cfg.PreemptAfter {
		return false
	}
	// Берущихся HIGH больше, чем свободных воркеров и уже уступающих: иначе
	// свободные воркеры сами возьмут HIGH (выборка HIGH-first).
	if waiting <= l.idle+l.yielding {
		return false
	}
	// Билет: ровно одна уступка на одну ждущую HIGH.
	lj.ticket = true
	lj.pauseYld = false
	l.yielding++
	lj.yieldPending = true
	return true
}

// yieldBack — возврат уступившей джобы в хвост LOW (design.md D4, спека:
// «джоба SHALL вернуться в хвост LOW»); билетная уступка учитывается в
// yielded маркера и в бюджете MaxPreempt (исчерпание — защита);
// паузная — вне учёта. Ожидание в полосе начинается заново. Джоба снята с
// учёта дедупликации (выполняемой больше не является); флаг yieldPending
// снят — декремент yielding выполнит acquire(afterYield=true) воркера.
func (l *fetchLanes) yieldBack(lj *laneJob) {
	now := l.now()
	l.mu.Lock()
	if lj.lane == laneHigh {
		l.runHigh--
	} else {
		l.runLow--
	}
	l.removeRunningLocked(lj)
	if lj.ticket {
		lj.ticket = false
		l.yieldTotal++
		lj.preempt++
		if lj.preempt >= l.cfg.MaxPreempt {
			lj.protected = true
		}
	}
	lj.pauseYld = false
	lj.yieldPending = false
	lj.lane = laneLow
	lj.enqAt = now
	l.low.PushBack(lj)
	l.mu.Unlock()
	l.signal()
}

// done — джоба обслужена до ответа (design.md, хуки): слот освобождён,
// сигнал — освободившийся слот может открыть LOW для паркующихся
// воркеров. Джоба снимается с учёта дедупликации (design.md D7: после
// терминала ИЛИ abandon перекрывающаяся ждущая джоба перестаёт
// блокироваться). Компенсация yielding (design.md D5, инвариант I3):
// shouldYield успел увеличить yielding, а воркер покинул уступить-цикл по
// abandon — декремент здесь, acquire(afterYield=true) не последует.
func (l *fetchLanes) done(lj *laneJob) {
	l.mu.Lock()
	if lj.lane == laneHigh {
		l.runHigh--
	} else {
		l.runLow--
	}
	l.removeRunningLocked(lj)
	if lj.yieldPending {
		lj.yieldPending = false
		if l.yielding > 0 {
			l.yielding--
		}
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
// выполняются. Правило дедупликации учитывается (design.md D7): переносится
// только НЕперекрытая голова — перекрытая голова остаётся в LOW и встанет
// в HIGH после терминала/abandon выполняемой.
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
	if l.overlapBlockedLocked(head) {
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
