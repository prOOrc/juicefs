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

// Package cfprovider — движок провайдера Windows Cloud Files API
// (design.md): жизненный цикл соединения с sync root, индекс,
// плейсхолдеры, пулы гидратации и выгрузки (этапы 2+ лестницы MVP).
//
// Обращения к cldapi.dll — только через интерфейс cfapi.SyncRootAPI:
// движок проверяется на подменной реализации без зарегистрированного
// sync root (design.md, инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/utils"
)

var logger = utils.GetLogger("cfprovider")

// DefaultFetchWorkers — размер пула гидратации по умолчанию (design.md
// D3/D7); единая точка правды для флага --hydration-workers serve (значение
// флага по умолчанию) и New. Переопределяется WithFetchWorkers (замер M2
// при N=1/8/64 параллельных FETCH_DATA).
const DefaultFetchWorkers = 4

// DefaultFetchWatchdogTimeout — сторожевой интервал fetch-задания по
// умолчанию (change add-fetch-watchdog-timeout, design.md D2): единая точка
// правды для флага --fetch-watchdog-timeout serve (значение по умолчанию)
// и New. Переопределяется WithFetchWatchdogTimeout (гидрация объектов
// крупнее ~100 МБ на медленном backend — таймаут 15 минут на стенде).
// С change add-fetch-worker-release-antihang (design.md D1/D11) — предел
// ОТСУТСТВИЯ ПРОГРЕССА после первой передачи фильтру (до неё действует
// DefaultFetchFirstByteTimeout); по истечении джоба оставляется (abandon).
const DefaultFetchWatchdogTimeout = 60 * time.Second

// DefaultFetchFirstByteTimeout — дедлайн первого байта fetch-задания по
// умолчанию (change add-fetch-worker-release-antihang, design.md D1): время
// с момента старта read-фазы до первого события прогресса (возврат Pread с
// данными), в течение которого джоба обязана начать передавать данные;
// по истечении джоба оставляется с причиной first-byte. Единая точка правды
// для флага --fetch-first-byte-timeout serve и New; переопределяется
// WithFetchFirstByteTimeout.
const DefaultFetchFirstByteTimeout = 30 * time.Second

// DefaultFetchAggWindows — глобальный лимит окон агрегации fetch по умолчанию
// (change add-fetch-aggregator, design.md D5: 8 × 4 МиБ = 32 МиБ памяти,
// минимум 4); единая точка правды для флага --fetch-agg-windows serve
// (значение по умолчанию) и New. Переопределяется WithFetchAggWindows.
const DefaultFetchAggWindows = 8

// Provider — провайдер Cloud Files API (design.md): проверка регистрации,
// единственный экземпляр (именованный mutex), подключение
// CfConnectSyncRoot с таблицей callback'ов; с подключённым data path
// (WithData) — наполнение плейсхолдерами, маркер готовности, воркер
// наполнения детей каталогов (этап 2) и пул гидратации FETCH_DATA
// (этап 3 лестницы MVP).
type Provider struct {
	root     string // путь sync root, например %USERPROFILE%\AgioDrive
	volume   string // имя тома для логов (маркер готовности)
	api      cfapi.SyncRootAPI
	dispatch cfapi.CallbackDispatcher // nil никогда: New ставит заглушку-логгер

	// Data path этапа 2 (WithData; nil — режим этапа 1 без наполнения):
	fsys     *fs.FileSystem   // pkg/fs поверх meta+chunk (design.md Integration Points)
	idx      *Index           // inode → путь, журнал в каталоге состояния
	backend  backendLister    // записи backend (реально — BackendFS)
	fbackend fetchBackend     // данные backend для гидрации (реально — fsFetchBackend)
	store    placeholderStore // локальный диск + CfAPI (реально — osStore)
	local    localLister      // локальное перечисление каталогов (реально — osLocalLister)

	// Пул гидратации (этап 3, design.md D7): fetchWorkers — число воркеров
	// (конфиг — WithFetchWorkers/флаг --hydration-workers; дефолт 4),
	// bufs — страница-выровненные буферы TRANSFER_DATA (VirtualAlloc,
	// вне Go-кучи — M3).
	fetchWorkers int
	bufs         *cfapi.BufferPool
	// hydration — реестр сессий явной гидратации (change
	// add-explicit-self-hydration, дизайн C2; общий экземпляр с osStore):
	// osStore.Hydrate открывает сессию файла на время CfHydratePlaceholder,
	// воркеры пула опрашивают её для widening-решения FETCH_DATA. Создаётся
	// в New — ненулевой всегда.
	hydration *hydrationRegistry
	// Исполнители явной гидратации по требованию «весь файл» (change
	// fix-cfapi-write-cold-placeholder): очередь задач, реестр задач в работе
	// (дедуп по FileID), мьютекс реестра. Канал создаётся в New.
	wholeFileMu sync.Mutex
	// wholeFileInflight — реестр задач файла в работе: рукопожатие записи
	// (change fix-cfapi-whole-file-single-read); тип значения — указатель.
	wholeFileInflight map[uint64]*wholeFileHandshake
	wholeFileCh       chan wholeFileTask
	// Отметки «требование прервано» по FileID (change
	// fix-cfapi-whole-file-resume): под wholeFileMu; nil — отметок нет (до
	// первой постановки и после Stop).
	wholeFileInterrupted map[uint64]wholeFileInterrupt
	// Отметки «отмена удержана» по FileID (change
	// fix-cfapi-avstall-reject-after-hold): под wholeFileMu; nil — отметок
	// нет (до первого удержания и после Stop); создаётся лениво.
	wholeFileCancelHeld map[uint64]time.Time
	// blockSelfImplicit — флаг подключения BlockSelfImplicitHydration
	// (consts.go 0x8; change add-explicit-self-hydration, дизайн C5): с
	// флагом serve --block-self-implicit-hydration фильтр блокирует
	// НЕЯВНУЮ гидратацию плейсхолдеров собственными чтениями провайдера
	// (явная CfHydratePlaceholder не затрагивается). Дефолт false — прежнее
	// поведение; конфиг — WithBlockSelfImplicitHydration.
	blockSelfImplicit bool
	// fetchInflight — fetch-джобы, начатые и не завершённые (change
	// add-fetch-diagnostics, design.md D2): инкремент на started-записи
	// handleFetchData, декремент defer'ом; значение — в каждой FETCH_JOB.
	fetchInflight atomic.Int64

	// Агрегация мелких fetch-джоб (change add-fetch-aggregator, design.md
	// D8/D10): fetchAgg — агрегатор пер-файловых окон (nil — выключено,
	// дефолт --fetch-aggregate OFF: прежний монолит без изменений);
	// fetchAggWindows — глобальный лимит окон (--fetch-agg-windows,
	// дефолт DefaultFetchAggWindows, минимум 4). Опции — до Start.
	fetchAgg        *fetchAggregator
	fetchAggWindows int

	// Полосы приоритетов FETCH_DATA (change add-fetch-priority-lanes,
	// design.md D1): fetchLanesCfg — конфиг (дефолты defaultFetchLanes-
	// Config, переопределение With* до Start; дефолт — полосы выключены,
	// legacy FIFO); fetchLanesPtr — активный планировщик, публикуется
	// startFetchPool при включённых полосах для репортера маркера queue
	// (атомарно — репортер читает без блокировок; nil — legacy-режим,
	// маркер не выводится, sentinel не опрашивается).
	fetchLanesCfg fetchLanesConfig
	fetchLanesPtr atomic.Pointer[fetchLanes]

	// Пул выгрузки (этап 5, design.md D8/D9): istore — CfAPI-операции
	// плейсхолдеров write-пути (PlaceholderState/SetInSync), ibackend —
	// write-API pkg/fs (ставится WithData); ingestWorkers воркеров
	// разбирают очередь коалисера (объединение уведомлений по пути с
	// задержкой ingestDelay; часы clock — injectable для тестов).
	// Повтор открытия занятого локального файла — ingestRetryDelay →
	// ingestMaxRetryDelay (design.md D8 шаг 3); та же база — повторы
	// удаления занятого файла на финализации (U18-α replace-after-upload,
	// до ingestRemoveAttempts попыток; remover — точка подмены в тестах).
	// ingestFailed — задания, снятые после отказа пересоздания
	// плейсхолдера (диагностика, аналог walk failed; контент выгружен —
	// повторит следующий close/рестарт). readOnly (--read-only serve)
	// отключает выгрузку: классификация close-уведомлений и notify-операций
	// игнорирует всё с однократным логом (спека «Режим без записи»).
	istore              ingestStore
	ibackend            ingestBackend
	remover             localRemover
	ingestWorkers       int
	ingestDelay         time.Duration
	ingestRetryDelay    time.Duration
	ingestMaxRetryDelay time.Duration
	stateQueryTimeout   time.Duration // потолок STANDARD-запроса (U19; injectable — тесты)
	// Бюджеты зависших вызовов выгрузки (change cfapi-ingest-read-deadline;
	// injectable — тесты, дефолты — константы ingest.go): открытие источника,
	// порция чтения и блокирующий вызов финализации исполняются под
	// бюджетом; исчерпание — исход errSourceStuck (задача-отказ, журнал,
	// кулдаун). stopWait — жёсткий потолок ожидания воркеров в Stop.
	ingestOpenBudget     time.Duration
	ingestReadBudget     time.Duration
	ingestFinalizeBudget time.Duration
	stopWait             time.Duration
	// fetchWatchdogTimeout — сторожевой интервал fetch-задания гидрации
	// (change add-fetch-watchdog-timeout): с change
	// add-fetch-worker-release-antihang (design.md D1/D11) — предел
	// отсутствия прогресса после первой передачи фильтру; дефолт
	// DefaultFetchWatchdogTimeout, конфиг — WithFetchWatchdogTimeout (флаг
	// --fetch-watchdog-timeout serve; опции — до Start).
	fetchWatchdogTimeout time.Duration
	// fetchFirstByteTimeout — дедлайн первого байта fetch-задания (change
	// add-fetch-worker-release-antihang, design.md D1): предел от старта
	// read-фазы до первого события прогресса; дефолт
	// DefaultFetchFirstByteTimeout, конфиг — WithFetchFirstByteTimeout
	// (флаг --fetch-first-byte-timeout serve; опции — до Start).
	fetchFirstByteTimeout time.Duration
	// wholeFileIssueWait — предел ожидания уведомления о выдаче запроса
	// гидратации до первого TransferData (change
	// fix-cfapi-whole-file-single-read); DefaultWholeFileIssueWait в New,
	// 0 — ранний порядок выключен (тесты порядка линии).
	wholeFileIssueWait time.Duration
	// fetchLive — живые fetch-джобы по FileID (change
	// add-fetch-worker-release-antihang, design.md D9): счётчик под отдельным
	// мьютексом (не p.mu — горячий путь каждого выполнения); инкремент в
	// начале serveFetchJob, декремент в finish() и в ветке уступки; читается
	// горутиной FETCH-пробы — проба пропускается при живой гидратации файла.
	fetchLiveMu sync.Mutex
	fetchLive   map[uint64]int
	// ingestStuckCnt — задачи, снятые исходом «вызов не вернулся за бюджет»
	// (диагностика; в строку [progress] не входит — исход редкий, наблюдаем
	// Warn'ом [ingest_source_stuck] и Warn'ом [ingest_stop_cap]).
	ingestStuckCnt atomic.Int64
	ingestFailed   atomic.Int64
	clock          ingestClock
	readOnly       bool
	readOnlyOnce   sync.Once

	// Счётчики прогресса (change add-progress-markers, design.md D3;
	// progress.go): гидрация — задания FETCH_DATA, выгрузка — runIngest.
	// active — датчики в работе, done/bytes — накопительные; failed выгрузки
	// — существующий ingestFailed выше; queued — снапшоты очередей (не
	// хранится). Читаются репортером маркеров [progress].
	progress progressCounters

	// Журнал невыполненных операций backend (этап 6, design.md D9, задачи
	// 6.3/6.5; ставится WithJournal из serve): неуспешные выгрузка/удаление/
	// переименование/mkdir повторяются replayer'ом с нарастающей паузой
	// journalRetryBase → journalRetryMax, в том числе после перезапуска.
	// ingestDb — коалисер пула выгрузки (для reconcile/queueUpload);
	// activeUploads — активные выгрузки для отмены при REMOVED (задача 6.5);
	// syncRootWarnOnce — однократный Warn удаления sync root (задача 6.2);
	// dirRenameOld — сопоставление OLD/NEW_NAME dir-событий watcher'а.
	journal          *Journal
	journalRetryBase time.Duration
	journalRetryMax  time.Duration
	ingestDbMu       sync.Mutex
	ingestDb         *ingestDebouncer
	uploadLocks      sync.Map // lower(fsPath) → *sync.Mutex (сериализация выгрузок пути)
	activeMu         sync.Mutex
	activeUploads    map[string]*uploadHandle
	syncRootWarnOnce sync.Once

	// Warn-once исхода «финализация повтором не доведена» (change
	// fix-cfapi-replay-idempotency, ревью 2 MINOR 1b; journal.go
	// warnFinalizePendingOnce): ключ — lower fsPath; состояние снимается,
	// когда финализация доведена либо квитанция перестала совпадать.
	finalizeWarnMu    sync.Mutex
	finalizeWarned    map[string]bool
	dirRenameMu       sync.Mutex
	dirRenamePending  []string // FIFO OLD_NAME-событий (пары по смежности с NEW)
	dirRenameOldLimit int

	// Реестр битых плейсхолдеров (change fix-cfapi-fetch-fail-fast,
	// design.md D8/D12): broken — метки «битый»; в New — реестр в памяти
	// без файла (тесты не проверяют nil), serve заменяет его опцией
	// WithBrokenRegistry до Start на реестр с журналом broken.journal.
	broken *BrokenRegistry

	// Кулдаун заблокированных источников выгрузки (change
	// cfapi-ingest-open-budget): после исхода «источник занят» повторные
	// задачи пути не делают ни одного вызова открытия до истечения срока
	// (первый исход — 30с, удвоение при повторных исходах до 5м; сброс —
	// первый успешный запуск по пути). В памяти процесса — рестарт
	// сбрасывает (by design: replayer-бэкофф продолжает держать темп);
	// записи снимаются успешным открытием, а не по сроку — TTL нужен для
	// удвоения (рост ограничен числом путей с исходом «занят»).
	blockedMu    sync.Mutex
	blockedUntil map[string]ingestBlockedEntry

	// Регистр незакоммиченных FETCH-гидраций с расхождением размеров (change
	// cfapi-fetch-hydration-commitment, design.md D8; needsresize.go):
	// FETCH-проба (fetch.go) пишет запись до передачи данных, коммит на
	// close-completion (commitHydrationAfterClose) и гвард выгрузки
	// (uploadSizeGuard) читают/снимают её. Ключ — lower fsPath, TTL —
	// needsResizeTTL; в памяти процесса — рестарт сбрасывает (следующий
	// FETCH перевзводит).
	needsResize *needsResizeRegistry

	// Реестр зависших вызовов (change cfapi-ingest-read-deadline, design.md
	// §3): живость ОСТАВЛЕННЫХ вызовов — отдельный от blockedUntil реестр с
	// композитным ключом (lower(путь), фаза open/read/finalize) и не более
	// одной записи на ключ. Создание — момент оставления вызова (исчерпание
	// бюджета либо отмена Stop'ом); снятие — поздний возврат (late), TTL
	// ingestStuckTTL — ленивый предохранитель. Задача пути с живой записью
	// любой фазы переносится гейтом runIngest без обращения к файлу
	// (кулдаун продлевается удвоением до потолка).
	stuckMu sync.Mutex
	stuck   map[string]*ingestStuckEntry

	// Детектор AV-stall (change fix-cfapi-av-scan-stall, avstall.go):
	// наблюдение fetch-пар «монолит отвечен → поздняя джоба отвергнута
	// 0x8007018e» и счётчики событий; файл состояния —
	// WithAVScanStateFile (serve: filepath.Join(stateDir, AVScanStateName)).
	// Создаётся в New — ненулевой всегда; Start сбрасывает счётчики и пишет
	// нулевое состояние (файл состояния — если подключён).
	avScan *avScanWatch

	// Супрессия собственных событий watcher'а (U18-α replace-after-upload):
	// финализация удаляет и пересоздаёт локальную запись — remove/create
	// события watcher'а на САМОГО себя классифицировались как «plain →
	// upload» (в окне отсутствия/пересоздания записи) и создавали
	// самоподдерживающуюся петлю повторных выгрузок (живой ретест 27.11).
	// Перед remove финализация ставит дедлайн на ключ (lower fsPath);
	// classify до истечения дедлайна событие игнорирует. Записи истекают
	// естественно и вручную не удаляются (рост ограничен числом выгрузок).
	selfEventMu    sync.Mutex
	selfEventUntil map[string]time.Time

	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// design.md): надстройка над окном selfEventUntil — знает, ЧТО мы
	// мутировали (идентичности удалённого/размещённого, признак завершения,
	// живой размещённый объект, счётчик ожидаемых эхо REMOVED) и решает
	// эхо/пользовательский сигнал по совпадению идентичности/живости/счётчика
	// (selfMutationGate); окно остаётся фолбэком для сигналов без записи.
	// Ключ — lower fsPath, срок жизни записи — selfEventSuppressWindow,
	// ленивое истечение по часам провайдера; тот же домен блокировки
	// (selfEventMu, короткие критические секции — Lstat гейта вне мьютекса).
	selfMutations map[string]*selfMutationRecord

	// Реестр переносов, выполненных применителем событий
	// (fix-cfapi-events-echo-identity D2): эхо переноса опознаётся по ПАРЕ
	// путей (lower(old)\x00lower(new)) — окно супрессии по пути глотало бы и
	// mv пользователя тех же путей (proposal п. 6). Перед os.Rename
	// применитель записывает пару со сроком selfEventSuppressWindow (те же
	// часы, что markSelfEvent); notifyRenamePaths сверяет пару уведомления.
	// Записи истекают лениво (при обращении), как selfEventUntil.
	selfRenameMu    sync.Mutex
	selfRenameUntil map[string]time.Time

	// Подписчик на серверные события hub (add-cfapi-events-consumer,
	// design.md D2/D13; ставится WithEvents из serve после WithJournal):
	// конфиг P1–P14, клиент меты (EventsMeta), курсор events.cursor, кольцо
	// дедупликации, буфер событий. nil — подписка выключена (флаг
	// --events-subscription не задан): поведение без изменений (design.md D13).
	events *Events

	// Старт пула выгрузки (StartIngest из serve после маркера готовности;
	// guard — как у walk): ingestMu/ingestStarted.
	ingestMu      sync.Mutex
	ingestStarted bool

	// Воркеры этапа 2: жизненный цикл внутренних горутин (наполнение,
	// готовность, walk) — канал stop, закрывается в Stop; wg ждёт их
	// завершения. Отдельный mutex: Stop держит p.mu во время wg.Wait —
	// воркеры читают stop без p.mu, иначе взаимная блокировка. stopCtx —
	// контекст, отменяемый в фазе B потолка Stop (change
	// cfapi-ingest-read-deadline): воркеры приходят из serve и их ctx Stop
	// не отменяет — AfterFunc boundedCtx доносит отмену до вызовов под
	// бюджетом.
	stopMu     sync.RWMutex
	stop       chan struct{}
	stopCtx    context.Context
	stopCancel context.CancelFunc
	wg         sync.WaitGroup

	// Маркер готовности (спека «Готовность», «Hub недоступен»): выводится
	// ровно один раз за запуск — после соединения и наполнения верхнего
	// уровня; readyLoop повторяет попытки с нарастающей паузой. readyCh —
	// для WaitReady: старт фонового walk после маркера (design.md D6, такт 2).
	readyOnce  sync.Once
	ready      atomic.Bool
	readyCh    chan struct{}
	retryDelay time.Duration // база нарастающей паузы; тесты сокращают

	// Фоновый walk hub (design.md D6, такт 2; walk.go): параметры retry
	// листинга (транзиентные ошибки — backoff) и интервала прогресса;
	// тесты сокращают. rootSubdirs — стартовая очередь из populateTopLevel;
	// walkStarted исключает второй walk на запуск провайдера.
	// Точки входа обхода (design.md D14, задача 6.1): walkRunning —
	// эксклюзивность BFS (RunWalk возвращает ErrWalkRunning вторым
	// параллельным вызовом; ставится и StartWalk). walkTouchSince — снимок
	// seq журнала касаний на время BFS (design.md D15, задача 7.1;
	// walkTouchDisabled — вне обхода): обходы эксклюзивны (walkRunning) и
	// populateTopLevel завершается до старта walk (design.md D13), поле
	// читается/пишется под walkMu. Тесты зовут runWalk/populateDirectory
	// напрямую — снимок передаётся полем, а не параметром.
	walkRetryDelay       time.Duration
	walkRetryMax         time.Duration
	walkProgressInterval time.Duration
	walkMu               sync.Mutex
	rootSubdirs          []string
	walkStarted          bool
	walkRunning          bool
	walkTouchSince       uint64

	// Цикл reconciler'а (change fix-cfapi-write-meta-create, design.md §3):
	// компенсирующий локальный rescan (потеря событий watcher'а,
	// переполнение очереди диспетчера, недоказанные записи) и точечные
	// сверки каталогов. Запросы — неблокирующие: флаг rescanPending +
	// последняя причина, множество rescanDirs (каталог → причина), сигнал —
	// буферизованный канал rescanWake ёмкости 1. rescanLastEnd — момент
	// окончания последнего скана (часы провайдера) для анти-шторма
	// localRescanMinInterval; rescanUnprovenPasses — подряд проходы с
	// unproven > 0 (потолок localRescanUnprovenMax, дальше — только
	// периодический скан). Интервалы и период опроса отброшенных заданий —
	// настраиваемые поля (injectable — тесты), значения по умолчанию —
	// константы rescan.go. Счётчики — наблюдаемость (строки маркеров не
	// зависят от них). localScanRunning — эксклюзивность скана (под p.mu,
	// рядом с walkRunning); walkPending — «запрошен обход»: скан уступает
	// между каталогами, обход стартует после завершения скана (инвариант
	// «обход и локальный скан не выполняются одновременно», ревью M5).
	// rescanDirRetries — попытки точечной сверки каталога при транзиентном
	// отказе листинга (потолок dirReconcileRetriesMax, пауза
	// dirReconcileRetryDelay — восстановление плейсхолдера подтверждённой
	// выгрузки не теряется при кратком отказе hub, ревью M4).
	rescanMu               sync.Mutex
	rescanWake             chan struct{}
	rescanPending          bool
	rescanReason           string
	rescanDirs             map[string]string
	rescanDirRetries       map[string]int
	rescanDirNotBefore     map[string]time.Time // каталог → срок повтора точечной сверки (ретрай без блокировки цикла)
	rescanLastEnd          time.Time
	rescanUnprovenPasses   int
	localScanRunning       bool
	walkPending            bool
	localRescanInterval    time.Duration
	localRescanMinInterval time.Duration
	walkScanWaitBudget     time.Duration // бюджет ожидания уступки скана обходом (ревью финал: injectable)
	dirReconcileRetryDelay time.Duration
	dropPollInterval       time.Duration
	watchOverflowCnt       atomic.Int64
	localRescanCnt         atomic.Int64
	dirReconcileCnt        atomic.Int64

	mu         sync.Mutex
	running    bool
	conn       *cfapi.Connection   // удерживает таблицу callback'ов и контекст всё соединение (design.md D7)
	ownConnKey cfapi.ConnectionKey // снимок ключа СВОЕГО подключения (задача 1.3): self-детект FETCH по совпадению; запись в Start до запуска пулов, Stop не трогает — чтение воркерами без гонок
	mutex      windows.Handle      // именованный mutex единственного экземпляра
}

// New создаёт провайдера для sync root root. api == nil — реальный
// cldapi.dll (cfapi.OS); dispatch == nil — заглушка-логгер: задания
// callback'ов только логируются и не блокируют фильтр (пулы воркеров —
// этапы 2+; в тестах передаётся *cfapi.Dispatcher).
func New(root, volume string, api cfapi.SyncRootAPI, dispatch cfapi.CallbackDispatcher) *Provider {
	if api == nil {
		api = cfapi.OS
	}
	if dispatch == nil {
		dispatch = &loggingDispatcher{}
	}
	// Реестр сессий явной гидратации (change add-explicit-self-hydration):
	// один экземпляр на Provider, osStore держит тот же указатель —
	// Hydrate открывает сессии, fetch-воркеры опрашивают (C2).
	hydration := newHydrationRegistry()
	return &Provider{
		root:                   root,
		volume:                 volume,
		api:                    api,
		dispatch:               dispatch,
		backend:                nil,
		store:                  &osStore{fanout: hydrationFanoutOf(DefaultFetchWorkers), sessions: hydration},
		local:                  osLocalLister{},
		fetchWorkers:           DefaultFetchWorkers,
		bufs:                   cfapi.NewBufferPool(DefaultFetchWorkers),
		hydration:              hydration,
		wholeFileCh:            make(chan wholeFileTask, wholeFileQueueCap),
		istore:                 &osStore{},
		remover:                osRemover{},
		ingestWorkers:          DefaultIngestWorkers,
		ingestDelay:            ingestDebounceDelay,
		ingestRetryDelay:       500 * time.Millisecond,
		ingestMaxRetryDelay:    30 * time.Second,
		stateQueryTimeout:      stateQueryTimeout,
		ingestOpenBudget:       ingestOpenBudget,
		ingestReadBudget:       ingestReadBudget,
		ingestFinalizeBudget:   ingestFinalizeBudget,
		stopWait:               ingestStopWait,
		fetchWatchdogTimeout:   DefaultFetchWatchdogTimeout,
		fetchFirstByteTimeout:  DefaultFetchFirstByteTimeout,
		wholeFileIssueWait:     DefaultWholeFileIssueWait,
		fetchLive:              make(map[uint64]int),
		fetchAggWindows:        DefaultFetchAggWindows,
		fetchLanesCfg:          defaultFetchLanesConfig(),
		selfEventUntil:         make(map[string]time.Time),
		selfMutations:          make(map[string]*selfMutationRecord),
		selfRenameUntil:        make(map[string]time.Time),
		blockedUntil:           make(map[string]ingestBlockedEntry),
		needsResize:            newNeedsResizeRegistry(needsResizeTTL),
		stuck:                  make(map[string]*ingestStuckEntry),
		avScan:                 newAVScanWatch(),
		clock:                  wallClock{},
		journalRetryBase:       journalRetryBase,
		journalRetryMax:        journalRetryMax,
		activeUploads:          make(map[string]*uploadHandle),
		finalizeWarned:         make(map[string]bool),
		dirRenameOldLimit:      256,
		broken:                 newBrokenRegistryMemory(),
		retryDelay:             2 * time.Second,
		readyCh:                make(chan struct{}),
		walkRetryDelay:         time.Second,
		walkRetryMax:           30 * time.Second,
		walkProgressInterval:   5 * time.Second,
		walkTouchSince:         walkTouchDisabled,
		rescanWake:             make(chan struct{}, 1),
		rescanDirs:             make(map[string]string),
		rescanDirRetries:       make(map[string]int),
		rescanDirNotBefore:     make(map[string]time.Time),
		dirReconcileRetryDelay: 2 * time.Second,
		localRescanInterval:    localRescanInterval,
		localRescanMinInterval: localRescanMinInterval,
		walkScanWaitBudget:     DefaultWalkScanWaitBudget,
		dropPollInterval:       defaultDropPollInterval,
	}
}

// WithJournal подключает журнал невыполненных операций backend (этап 6,
// design.md D9; serve создаёт его в каталоге состояния рядом с индексом).
// Без журнала невыполненные операции не повторяются после перезапуска
// (режим диагностики/тестов этапа 5).
func (p *Provider) WithJournal(j *Journal) *Provider {
	p.journal = j
	return p
}

// WithBrokenRegistry подключает реестр битых плейсхолдеров с журналом
// broken.journal (change fix-cfapi-fetch-fail-fast, design.md D12; serve
// создаёт его в каталоге состояния рядом с индексом). Без реестра с файлом
// метки живут в памяти процесса и теряются при рестарте (режим тестов).
func (p *Provider) WithBrokenRegistry(r *BrokenRegistry) *Provider {
	p.broken = r
	return p
}

// WithNeedsResizeFile подключает файл регистра незакоммиченных FETCH-гидраций
// (change fix-cfapi-replay-idempotency, задача 5.2/D6; serve вызывает после
// WithJournal с путём NeedsResizeJournalPath(stateDir)): гвард «эхо откатанной
// гидрации» восстанавливается при старте и действует после жёсткого
// рестарта. Отказ подключения — Warn, регистр продолжает работать в памяти
// (как до change'а). Пустой путь — no-op (режим без каталога состояния).
func (p *Provider) WithNeedsResizeFile(path string) *Provider {
	if path == "" {
		return p
	}
	if p.needsResize == nil {
		p.needsResize = newNeedsResizeRegistry(needsResizeTTL)
	}
	if err := p.needsResize.attachFile(path); err != nil {
		logger.Warnf("needsresize journal %s unavailable; registry stays in memory: %v", path, err)
	}
	return p
}

// WithData подключает data path (design.md Integration Points): fs.FileSystem
// поверх meta+chunk и индекс плейсхолдеров. Только после этого Start
// запускает наполнение и маркер готовности; без data path провайдер работает
// в режиме этапа 1 (соединение без наполнения — тесты).
func (p *Provider) WithData(fsys *fs.FileSystem, idx *Index) *Provider {
	p.fsys = fsys
	p.idx = idx
	if fsys != nil {
		p.backend = NewBackendFS(fsys)
		p.fbackend = fsFetchBackend{fsys: fsys}
		p.ibackend = fsIngestBackend{fsys: fsys}
		idx.SetResolver(func(ctx context.Context, ino uint64) (string, bool) {
			return resolveInoMeta(ctx, p, ino)
		})
	}
	return p
}

// WithFetchWorkers задаёт размер пула гидратации (design.md D7; флаг
// --hydration-workers serve, замер M2 при N=1/8/64). Значения < 1
// приводятся к 1. Буферный пул пересоздаётся под новый размер, пока в нём
// нет ни занятых, ни свободных буферов (конфигурация до Start; при живых
// буферах пул сохраняется прежний).
func (p *Provider) WithFetchWorkers(n int) *Provider {
	if n < 1 {
		n = 1
	}
	p.fetchWorkers = n
	// Fanout явной гидратации (change add-explicit-self-hydration, C3):
	// osStore держит F = max(1, workers/2); store может быть подменён
	// тестами — замена только для родного osStore.
	if s, ok := p.store.(*osStore); ok {
		s.fanout = hydrationFanoutOf(n)
	}
	if p.bufs == nil || poolUnused(p.bufs) {
		if p.bufs != nil {
			p.bufs.Close()
		}
		p.bufs = cfapi.NewBufferPool(n)
	}
	return p
}

// WithBlockSelfImplicitHydration включает флаг подключения
// BlockSelfImplicitHydration (change add-explicit-self-hydration, дизайн
// C5; флаг serve --block-self-implicit-hydration, дефолт OFF — прежнее
// поведение): фильтр блокирует неявную гидратацию плейсхолдеров чтениями
// самого провайдера; явная CfHydratePlaceholder не затрагивается. Опции —
// до Start.
func (p *Provider) WithBlockSelfImplicitHydration(on bool) *Provider {
	p.blockSelfImplicit = on
	return p
}

// WithFetchWatchdogTimeout задаёт сторожевой интервал fetch-задания
// гидрации (change add-fetch-watchdog-timeout, design.md D1; флаг
// --fetch-watchdog-timeout serve): с change
// add-fetch-worker-release-antihang (design.md D1/D11) — предел отсутствия
// прогресса после первой передачи фильтру, по истечении джоба оставляется
// (abandon, fetch_run.go). Неположительные значения (в том числе 0 —
// «выключено» нет: зависший fetch без прогресса занимал бы слот воркера
// бессрочно) приводятся к DefaultFetchWatchdogTimeout. Опции вызываются до
// Start (значение фиксируется до старта воркеров).
func (p *Provider) WithFetchWatchdogTimeout(d time.Duration) *Provider {
	if d <= 0 {
		d = DefaultFetchWatchdogTimeout
	}
	p.fetchWatchdogTimeout = d
	return p
}

// WithFetchFirstByteTimeout задаёт дедлайн первого байта fetch-задания
// (change add-fetch-worker-release-antihang, design.md D1; флаг
// --fetch-first-byte-timeout serve): предел от старта read-фазы до первого
// события прогресса, по истечении джоба оставляется с причиной first-byte.
// Неположительные значения приводятся к DefaultFetchFirstByteTimeout
// («выключено» нет). Опции вызываются до Start.
func (p *Provider) WithFetchFirstByteTimeout(d time.Duration) *Provider {
	if d <= 0 {
		d = DefaultFetchFirstByteTimeout
	}
	p.fetchFirstByteTimeout = d
	return p
}

// WithIngestWorkers задаёт размер пула выгрузки (design.md D8; дефолт
// DefaultIngestWorkers; тесты сокращают до 1). Значения < 1 приводятся к 1.
func (p *Provider) WithIngestWorkers(n int) *Provider {
	if n < 1 {
		n = 1
	}
	p.ingestWorkers = n
	return p
}

// WithFetchAggregate включает агрегацию мелких FETCH_DATA-джоб (change
// add-fetch-aggregator, design.md D8; флаг serve --fetch-aggregate, дефолт
// OFF — прежний монолит без изменений: приёмка A/B на одном билде, перевод
// в ON — отдельное решение владельца после цифр стенда). Создаёт агрегатор
// с текущим fetchAggWindows и вешает сброс окон на удаление сессии файла
// из реестра по любой причине (design.md D7). Опции — до Start.
func (p *Provider) WithFetchAggregate(on bool) *Provider {
	if !on || p.fetchAgg != nil {
		return p
	}
	opt := defaultAggOptions()
	opt.maxWindows = p.fetchAggWindows
	p.fetchAgg = newFetchAggregator(opt)
	// Сброс окон при удалении/сбросе сессии файла (design.md D7, спека
	// «Границы и сброс»): Hydrate-поток и on-the-fly unpin — все удаления
	// проходят hydrationRegistry.remove; ложный сброс стоит одного
	// re-open ~70 мс (design.md D1).
	if p.hydration != nil {
		p.hydration.onRemove = func(fileKey int64) {
			p.fetchAgg.resetFile(fileKey, aggResetSession)
		}
	}
	return p
}

// WithFetchAggWindows задаёт глобальный лимит окон агрегации (change
// add-fetch-aggregator, design.md D5; флаг serve --fetch-agg-windows):
// 8 × 4 МиБ = 32 МиБ памяти на буферы по умолчанию; минимум 4. Если
// агрегатор уже создан (WithFetchAggregate раньше) — лимит применяется к
// нему. Опции — до Start.
func (p *Provider) WithFetchAggWindows(n int) *Provider {
	if n < fetchAggMinWindows {
		n = fetchAggMinWindows
	}
	p.fetchAggWindows = n
	if p.fetchAgg != nil {
		p.fetchAgg.opt.maxWindows = n
	}
	return p
}

// WithFetchLanes включает полосы приоритетов FETCH_DATA (change
// add-fetch-priority-lanes, design.md D1; флаг serve --fetch-lanes;
// production-обвязка включает явно — proposal, спека «Полосы ДОЛЖНЫ
// включаться явно»: без этой опции пул — прежний FIFO). pauseFile — путь
// sentinel-файла паузы LOW-полосы (serve: filepath.Join(state-dir,
// HydrationPausedFilename), design.md D5); пустая строка — пауза не
// настроена, файл не опрашивается (тесты). Опции — до Start.
func (p *Provider) WithFetchLanes(on bool, pauseFile string) *Provider {
	p.fetchLanesCfg.Enabled = on
	p.fetchLanesCfg.PauseFile = pauseFile
	return p
}

// WithFetchLanePausePoll задаёт каденс опроса sentinel-файла паузы
// (change add-fetch-priority-lanes, спека «Параметры полос»: тот же
// механизм, что WithFetchWorkers). Неположительное значение — дефолт
// (каденс таймера обязан быть положительным).
func (p *Provider) WithFetchLanePausePoll(d time.Duration) *Provider {
	if d <= 0 {
		d = DefaultFetchLanePausePoll
	}
	p.fetchLanesCfg.PausePoll = d
	return p
}

// WithFetchLanePreemptAfter задаёт ожидание головы HIGH, после которого
// запрашивается уступка LOW-джобы (change add-fetch-priority-lanes).
// Неположительное значение — уступка без ожидания (буквальная семантика
// спеки).
func (p *Provider) WithFetchLanePreemptAfter(d time.Duration) *Provider {
	p.fetchLanesCfg.PreemptAfter = d
	return p
}

// WithFetchLaneMaxPreempt задаёт бюджет уступок одной LOW-джобы из-за
// HIGH; исчерпание — защита от дальнейших уступок (change add-fetch-
// priority-lanes). Неположительное значение — уступок из-за HIGH нет
// (буквальная семантика спеки).
func (p *Provider) WithFetchLaneMaxPreempt(n int) *Provider {
	p.fetchLanesCfg.MaxPreempt = n
	return p
}

// WithFetchLaneAgeAfter задаёт срок ожидания головы LOW до aging-переноса
// в хвост HIGH (и минимальный интервал переносов; change add-fetch-
// priority-lanes). Неположительное значение — переносы не ограничены
// (буквальная семантика спеки).
func (p *Provider) WithFetchLaneAgeAfter(d time.Duration) *Provider {
	p.fetchLanesCfg.AgeAfter = d
	return p
}

// WithFetchLaneHighGrace задаёт окно адаптивного резерва с последнего
// поступления HIGH-джобы (change add-fetch-priority-lanes). Неположительное
// значение — резерв действует всегда (спека: «при HighGrace <= 0 резерв
// действует всегда»).
func (p *Provider) WithFetchLaneHighGrace(d time.Duration) *Provider {
	p.fetchLanesCfg.HighGrace = d
	return p
}

// WithFetchLaneReserveRatio задаёт делитель доли пула, держимой свободной
// от LOW в окне HighGrace: reserve = max(1, workers/ratio) (change
// add-fetch-priority-lanes). Значение < 1 нормализуется к дефолту при
// создании планировщика.
func (p *Provider) WithFetchLaneReserveRatio(n int) *Provider {
	p.fetchLanesCfg.ReserveRatio = n
	return p
}

// WithReadOnly включает режим без записи (флаг --read-only serve, спека
// «Режим без записи», задача 5.6): классификация close-уведомлений
// игнорирует всё — локальные изменения не передаются в backend; гидрация,
// walk и pin не меняются. Локальные файлы остаются на диске без изменений.
func (p *Provider) WithReadOnly(on bool) *Provider {
	p.readOnly = on
	return p
}

// hasDataPath — подключены ли backend и индекс (тесты ставят fake-backend
// напрямую, не через WithData).
func (p *Provider) hasDataPath() bool {
	return p.backend != nil && p.idx != nil
}

// poolUnused — в пуле нет ни занятых, ни свободных буферов (никогда не
// использовался либо закрыт с возвратом всех буферов): его можно закрыть и
// заменить.
func poolUnused(pool *cfapi.BufferPool) bool {
	allocs, frees := pool.Stats()
	return allocs == frees && pool.Busy() == 0 && pool.Idle() == 0
}

// Start запускает провайдера: проверка регистрации sync root, захват
// именованного mutex (второй экземпляр получает ошибку ДО подключения —
// спека «Второй экземпляр»), подключение к sync root. С подключённым data
// path дополнительно запускаются воркер наполнения детей каталогов и цикл
// готовности (наполнение верхнего уровня с повторами и маркер). Фоновый
// walk hub (design.md D6, такт 2) стартует отдельно — StartWalk из serve
// после маркера готовности. ctx — жизненный цикл движка; внутренние
// горутины останавливаются также Stop.
func (p *Provider) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		return errors.New("cfprovider: provider is already running")
	}
	if err := p.api.Available(); err != nil {
		return fmt.Errorf("cfprovider: cldapi.dll is not available (Windows 10 1709+ required): %w", err)
	}
	if !isSyncRootRegistered(p.api, p.root) {
		return fmt.Errorf("cfprovider: sync root %s is not registered; run 'juicefs clouddrive register --root %s' first", p.root, p.root)
	}

	// Единственный экземпляр: mutex до CfConnectSyncRoot (design.md D4).
	h, err := acquireInstanceMutex(p.root)
	if err != nil {
		return err
	}

	// Приёмник заданий устанавливается до подключения: callback'и могут
	// прийти сразу после CfConnectSyncRoot.
	cfapi.SetDispatcher(p.dispatch)
	// Флаги подключения: RequireFullFilePath всегда; BlockSelfImplicit-
	// Hydration — по serve --block-self-implicit-hydration (change
	// add-explicit-self-hydration, C5: с флагом неявная гидратация
	// собственными чтениями заблокирована фильтром, явная — разрешена).
	connectFlags := cfapi.ConnectFlagRequireFullFilePath
	if p.blockSelfImplicit {
		connectFlags |= cfapi.ConnectFlagBlockSelfImplicitHydration
	}
	conn, err := p.api.Connect(p.root, cfapi.CallbackTable(), 0, connectFlags)
	if err != nil {
		cfapi.SetDispatcher(nil)
		_ = windows.CloseHandle(h)
		return fmt.Errorf("cfprovider: CfConnectSyncRoot(%s): %w", p.root, err)
	}
	p.conn = conn
	// Self-детект FETCH (задача 1.3): снимок ключа своего подключения до
	// запуска пулов — воркеры читают без блокировок (happens-before через
	// go-запуски; повторный Start начинается после wg.Wait() остановки).
	p.ownConnKey = conn.Key
	p.mutex = h
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	// stopCtx — отменяющий контекст фазы B потолка Stop (change
	// cfapi-ingest-read-deadline): независим от ctx Start'а (воркеры и так
	// наследуют его через boundedCtx; фаза B отменяет только вызовы под
	// бюджетом). На повторный Start создаётся заново — прежний был отменён
	// в Stop.
	p.stopCtx, p.stopCancel = context.WithCancel(context.Background())
	p.stopMu.Unlock()
	p.running = true
	// Детектор AV-stall (change fix-cfapi-av-scan-stall): счётчики — с
	// момента запуска serve; нулевой снимок пишется в файл состояния (если
	// подключён WithAVScanStateFile) до старта пулов — отказ записи не
	// мешает serve, детектор продолжает вести счётчики в памяти.
	p.avScan.reset()
	if err := p.avScan.writeStateFile(); err != nil {
		logger.Warnf("av-stall state file: %v", err)
	}
	// Пул буферов закрывается в Stop (задача 3.3: гарантированный возврат);
	// на повторный Start он создаётся заново под текущий размер пула
	// гидратации — замена безопасна, пока нет ни занятых, ни свободных
	// буферов (воркеры на этот момент не запущены).
	if p.bufs == nil || poolUnused(p.bufs) {
		if p.bufs != nil {
			p.bufs.Close()
		}
		p.bufs = cfapi.NewBufferPool(p.fetchWorkers)
	}
	if p.hasDataPath() {
		// Реестр битых плейсхолдеров (change fix-cfapi-fetch-fail-fast,
		// design.md D6): сироты (inode исчез из индекса) снимаются при
		// старте ДО строки загрузки — число в ней живое.
		p.pruneBroken()
		if n := p.broken.Len(); n > 0 {
			logger.Infof("broken placeholders loaded: %d", n)
		}
		p.wg.Add(2)
		go func() {
			defer p.wg.Done()
			runPopulation(ctx, p)
		}()
		go func() {
			defer p.wg.Done()
			p.readyLoop(ctx)
		}()
		// Маркеры прогресса [progress] (change add-progress-markers):
		// периодические строки гидрации/выгрузки с каденсом 2 с.
		p.startProgressReporter(ctx)
	}
	if p.fbackend != nil && p.idx != nil {
		// Пул гидратации (design.md D7, этап 3): воркеры обслуживают
		// очередь FETCH_DATA диспетчера и переполнения (U13).
		p.startFetchPool(ctx)
	}
	logger.Infof("provider connected to sync root %s (volume %s)", p.root, p.volume)
	return nil
}

// Stop останавливает провайдера: отключение CfDisconnectSyncRoot,
// остановка внутренних горутин и освобождение именованного mutex.
// Идемпотентен: на не запущенном провайдере ничего не делает.
func (p *Provider) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running {
		return nil
	}
	var firstErr error
	cfapi.SetDispatcher(nil)
	if err := p.api.DisconnectSyncRoot(p.conn.Key); err != nil {
		firstErr = fmt.Errorf("cfprovider: CfDisconnectSyncRoot(%s): %w", p.root, err)
		logger.Error(firstErr)
	}
	p.conn = nil
	// Остановка воркеров этапа 2 до закрытия mutex: горутины завершаются
	// по закрытию stop, Stop ждёт их завершения под жёстким потолком stopWait
	// (change cfapi-ingest-read-deadline, design.md §4): зависший под бюджетом
	// вызов больше не может задерживать Stop навсегда.
	p.stopMu.Lock()
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
	p.stopMu.Unlock()
	// Цикл наблюдения посадки детектора AV-stall (change
	// fix-cfapi-av-scan-stall, итерация 3) остановлен до awaitWorkers: он
	// числится в p.wg и на тиках выполняет StandardInfoOf — Stop не должен
	// ждать его под потолком дольше необходимого; события на остановке не
	// фиксируются (design.md «Состояние»).
	p.avScan.stopLanding()
	p.awaitWorkers()
	// Слив очереди задач «весь файл» и очистка реестра (change
	// fix-cfapi-write-cold-placeholder, ревью): исполнители остановлены —
	// задачи, оставшиеся в wholeFileCh (до wholeFileQueueCap), исполнялись бы
	// после повторного Start гидратациями прошлого запуска. Воркеров нет —
	// канал и реестр никто не читает; дедуп снимается, следующее требование
	// ставится заново. Отметки «требование прервано» (change
	// fix-cfapi-whole-file-resume) очищаются здесь же: не переживают Stop.
	// Отметки «отмена удержана» (change
	// fix-cfapi-avstall-reject-after-hold) не переживают Stop по той же
	// причине — повторный Start начинает без подавлений.
	p.wholeFileMu.Lock()
	for {
		select {
		case <-p.wholeFileCh:
			continue
		default:
		}
		break
	}
	p.wholeFileInflight = nil
	p.wholeFileInterrupted = nil
	p.wholeFileCancelHeld = nil
	p.wholeFileMu.Unlock()
	// Сброс окон агрегации ПОСЛЕ остановки воркеров (change
	// add-fetch-aggregator, T3: shutdown → resetAll): джобы не отвечаются,
	// фон-заполнения остановлены и дожидается, хэндлы закрыты, буферы
	// отброшены. Фон-горутины агрегатора в wg не входят — ожидание внутри.
	if p.fetchAgg != nil {
		p.fetchAgg.resetAll()
	}
	// stopCtx не протекает за Stop (ревью P3): на обычном пути он не
	// отменялся и жил до следующего Start; после awaitWorkers ни один
	// bounded-контекст не жив — отмена безопасна на обоих путях.
	p.stopMu.RLock()
	stopCancel := p.stopCancel
	p.stopMu.RUnlock()
	if stopCancel != nil {
		stopCancel()
	}
	// Воркеры завершены (буферы возвращены defer'ами) — пул можно закрыть.
	if p.bufs != nil {
		p.bufs.Close()
	}
	// Полосы остановлены вместе с воркерами (lanes.stop из их выходов и из
	// run-цикла); указатель снимается — репортер маркеров больше не читает
	// прежний планировщик, до следующего Start маркера queue нет (change
	// add-fetch-priority-lanes).
	p.fetchLanesPtr.Store(nil)
	// Walk завершён (goroutine'ы в wg) — разрешён на следующем запуске.
	p.walkMu.Lock()
	p.walkStarted = false
	p.walkMu.Unlock()
	// Пул выгрузки завершён — разрешён на следующем запуске; коалисер
	// снимается (queueUpload после остановки уходит в журнал).
	p.ingestMu.Lock()
	p.ingestStarted = false
	p.ingestDbMu.Lock()
	p.ingestDb = nil
	p.ingestDbMu.Unlock()
	p.ingestMu.Unlock()
	if p.mutex != 0 {
		// «Освобождение» mutex — закрытие единственного хендла: объект
		// уничтожается, следующий экземпляр сможет его создать. ReleaseMutex
		// не используется: владение mutex привязано к OS-потоку и ненадёжно
		// для горутин; mutex здесь — маркер существования, а не блокировка.
		if err := windows.CloseHandle(p.mutex); err != nil {
			logger.Warnf("CloseHandle(mutex): %v", err)
		}
		p.mutex = 0
	}
	p.running = false
	logger.Infof("provider stopped for sync root %s", p.root)
	return firstErr
}

// awaitWorkers — ожидание завершения горутин провайдера под жёстким
// потолком stopWait (change cfapi-ingest-read-deadline, design.md §4;
// спека «Потолок завершения Stop»). Две фазы: фаза A — чистое ожидание
// stopWait−drain; воркеры, не завершившиеся за неё, стоят в вызовах под
// бюджетом (до 30с — Stop навсегда ждать не может). Фаза B — отмена
// stopCtx (AfterFunc boundedCtx доносит до вызовов под бюджетом) и окно
// drain: воркеры обрабатывают исход stuck (журнал, кулдаун, запись реестра)
// поверх остановленного провайдера, чтобы снимок реестра в строке Warn был
// точным. Срыв потолка — ровно одно Warn с числом записей реестра и
// снимком (путь, фаза, возраст, причина: stop/budget). Обычный путь —
// возврат в фазе A без предупреждения. Прод-стоп приложения —
// TerminateProcess (A6): потолок обслуживает тесты и программные стопы;
// оставленные горутины после возврата Stop делают только late (закрытие
// дескриптора + снятие записи реестра).
func (p *Provider) awaitWorkers() {
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	drain := p.stopWait / 4 // фаза сброса: воркеры отмечают записи после отмены
	timer := time.NewTimer(p.stopWait - drain)
	defer timer.Stop()
	select {
	case <-done:
		return // обычный путь: воркеры закрылись в фазе A — без предупреждения
	case <-timer.C:
	}
	p.stopMu.RLock()
	cancel := p.stopCancel
	p.stopMu.RUnlock()
	if cancel != nil {
		cancel()
	}
	timer.Reset(drain)
	select {
	case <-done:
	case <-timer.C:
	}
	// Срыв потолка: одно Warn со снимком реестра зависших вызовов
	// (маркер [ingest_stop_cap] — единый корреляционный ключ таймлайна).
	live := p.ingestStuckSnapshot()
	var details strings.Builder
	now := p.clock.Now()
	for _, e := range live {
		cause := "budget"
		if e.byStop {
			cause = "stop"
		}
		fmt.Fprintf(&details, "; %s phase=%s age=%s cause=%s", e.key, e.phase, now.Sub(e.since).Truncate(time.Second), cause)
	}
	logger.Warnf("ingest stop cap %s: workers did not finish in %s; budget contexts cancelled; stuck calls: %d%s [ingest_stop_cap]",
		p.stopWait.Truncate(time.Millisecond), (p.stopWait - drain).Truncate(time.Millisecond), len(live), details.String())
}

// readyLoop добивается наполнения верхнего уровня и после успеха выводит
// маркер готовности ровно один раз (спеки «Готовность», «Hub недоступен»):
// недоступный hub (ошибки чтения backend) не завершает процесс — попытки
// продолжаются с нарастающей паузой до успеха, отмены ctx или Stop.
func (p *Provider) readyLoop(ctx context.Context) {
	const maxDelay = 30 * time.Second
	delay := p.retryDelay
	for attempt := 1; ; attempt++ {
		err := populateTopLevel(ctx, p)
		if err == nil {
			p.markReady()
			return
		}
		stop := p.stopChan()
		if ctx.Err() != nil || stop == nil {
			return
		}
		logger.Warnf("top-level population attempt %d failed: %v; retrying in %s", attempt, err, delay)
		if !sleepCtx(ctx, stop, delay) {
			return
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// stopChan — снимок канала остановки (nil после Stop).
func (p *Provider) stopChan() chan struct{} {
	p.stopMu.RLock()
	defer p.stopMu.RUnlock()
	return p.stop
}

// markReady выводит маркер готовности `OK, <имя тома> is ready` ровно один
// раз за запуск (design.md D4, контракт для supervisor'а agio-drive) и
// закрывает readyCh — сигнал старта фонового walk (design.md D6, такт 2).
func (p *Provider) markReady() {
	p.readyOnce.Do(func() {
		p.ready.Store(true)
		close(p.readyCh)
		logger.Infof("OK, %s is ready", p.volume)
	})
}

// Ready — выведен ли уже маркер готовности.
func (p *Provider) Ready() bool {
	return p.ready.Load()
}

// WaitReady ждёт маркер готовности, отмену ctx или остановку провайдера:
// true — маркер выведен (верхний уровень заселён, можно стартовать walk —
// design.md D6, такт 2). false — остановка без маркера.
func (p *Provider) WaitReady(ctx context.Context) bool {
	stop := p.stopChan()
	select {
	case <-p.readyCh:
		return true
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	}
}

// setRootSubdirs сохраняет подкаталоги верхнего уровня — стартовую очередь
// фонового walk (design.md D6, шаг 5 Execution Flow: «очередь = каталоги
// верхнего уровня»).
func (p *Provider) setRootSubdirs(dirs []string) {
	p.walkMu.Lock()
	p.rootSubdirs = dirs
	p.walkMu.Unlock()
}

// takeRootSubdirs забирает стартовую очередь walk (повторный вызов — nil).
func (p *Provider) takeRootSubdirs() []string {
	p.walkMu.Lock()
	defer p.walkMu.Unlock()
	dirs := p.rootSubdirs
	p.rootSubdirs = nil
	return dirs
}

// sleepCtx ждёт d либо первой из отмен: ctx или закрытия stop.
func sleepCtx(ctx context.Context, stop chan struct{}, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return false
		case <-stop:
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	case <-timer.C:
		return true
	}
}

// fsPathOf переводит локальный путь в путь в стиле fs (разделитель "/", от
// корня): путь корня → "/", ребёнок → "/sub", относительный вход ("sub")
// трактуется как путь относительно корня → "/sub". Пустой ввод и путь вне
// sync root по обоим вариантам префикса (другой том, ".."-побег, чужой
// префикс-каталог) → "" — не парсится: вызывающий код решает, что делать
// (handleFetchPlaceholders падает в резолв через FileIdentity).
//
// Префикс корня распознаётся в ДВУХ вариантах (живая проба U2, 2026-11-27:
// фильтр с RequireFullFilePath шлёт NormalizedPath БЕЗ буквы диска —
// относительный имени тома DOS: `\Users\<user>\AgioDrive\companies`):
// с томом (`C:\Users\<user>\AgioDrive`) и без (`\Users\<user>\AgioDrive`).
// Вариант без тома сравнивается по «хвосту» — ведущие разделители (в т.ч.
// удвоенные после Clean) отрезаются. Сравнение без учёта регистра
// (файловая система Windows регистронезависима, регистр NormalizedPath
// фильтр не гарантирует), но ХВОСТ ПУТИ строится из исходного cleaned:
// backend — регистрозависимый том (change fix-cfapi-backend-path-case),
// понижение регистра хвоста писало бы в backend lower-пути и в индекс
// (дефект фантом-инцидента 13.12; git-археология: вербатим-версия 0af291fc
// была понижена 1493ed39).
func (p *Provider) fsPathOf(localPath string) string {
	if localPath == "" {
		return ""
	}
	cleaned := filepath.Clean(localPath) // "/" и "\\" → "\", ".." схлопываются
	low := strings.ToLower(cleaned)
	// Срез хвоста из cleaned по длине префикса, совпавшего в low, корректен,
	// пока ToLower сохраняет длину в байтах (единственное исключение —
	// U+0130 и подобные); при расхождении длин — прежнее поведение (хвост
	// из low): консервативно и не портит путь мусорным срезом.
	relFrom := cleaned
	if len(low) != len(cleaned) {
		relFrom = low
	}

	// Относительный вход (без тома и без ведущего разделителя) — уже
	// относительно sync root.
	if !strings.HasPrefix(low, `\`) && filepath.VolumeName(cleaned) == "" {
		rel := filepath.ToSlash(cleaned)
		if rel == ".." || strings.HasPrefix(rel, "../") {
			return "" // побег за пределы корня
		}
		if rel == "." {
			return "/"
		}
		return "/" + rel
	}

	rootFull := strings.ToLower(filepath.Clean(p.root))
	rootNoVol := strings.TrimPrefix(rootFull, strings.ToLower(filepath.VolumeName(p.root)))
	var rel string
	matched := false
	switch {
	case low == rootFull || low == rootNoVol:
		matched = true // корень
	case strings.HasPrefix(low, rootFull+`\`):
		matched = true
		rel = filepath.ToSlash(relFrom[len(rootFull)+1:])
	default:
		// Вариант без тома: сравнение по «хвосту» — ведущие разделители
		// отрезаются с обеих сторон ( `\Users\...`, `\\Users\...`).
		rootTail := strings.TrimPrefix(rootNoVol, `\`)
		tail := strings.TrimLeft(low, `\`)
		if rootTail != "" && tail != "" {
			switch {
			case tail == rootTail:
				matched = true // корень
			case strings.HasPrefix(tail, rootTail+`\`):
				matched = true
				// Хвост cleaned в координатах low: len(tail) байтов от конца
				// (ведущие разделители отрезаны поровну), минус совпавший
				// префикс rootTail+разделитель.
				rel = filepath.ToSlash(relFrom[len(relFrom)-len(tail)+len(rootTail)+1:])
			}
		}
	}
	if !matched {
		return "" // вне sync root по обоим вариантам префикса — FileID-ветка
	}
	if rel == "" {
		return "/"
	}
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "" // ".."-побег за пределы корня
	}
	return "/" + rel
}

// backendPathOf — канонизация пути «существующей записи» через индекс
// (change fix-cfapi-backend-path-case, задача 1.2): claimed сравнивается
// по lower-ключу (LookupPath — Windows-семантика lookup'ов), найденная
// запись возвращается verbatim (Path из byIno, как записано при создании
// плейсхолдера — регистр backend); записи нет — claimed как есть.
// Применяется ТОЛЬКО в роли существующей записи (удаления, old-rename,
// проба, FETCH-каталог, выгрузка известного): в роли нового имени
// канонизация запрещена — case-only rename схлопнулся бы в no-op
// (design.md D2). Канонизация — lookup в локальном индексе, backend не
// трогается (инвариант R2: классификация без backend-вызовов).
func (p *Provider) backendPathOf(claimed string) string {
	if claimed == "" || claimed == "/" || p.idx == nil {
		return claimed
	}
	ino, ok := p.idx.LookupPath(claimed)
	if !ok {
		return claimed
	}
	if real, ok := p.idx.Path(ino); ok && real != "" {
		return real
	}
	return claimed
}

// acquireInstanceMutex захватывает именованный mutex единственного экземпляра
// провайдера для корня root. Имя производное от пути sync root (санитизирован:
// запрещённые в имени mutex символы заменяются), пространство имён Local —
// контроль в рамках сессии пользователя (сервисов у прототипа нет; поведение
// второго CfConnectSyncRoot на тот же корень — проба U10). Хендл закрывается
// в Stop — «освобождение» единственного экземпляра.
func acquireInstanceMutex(root string) (windows.Handle, error) {
	name := mutexName(root)
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, fmt.Errorf("cfprovider: mutex name %q: %w", name, err)
	}
	h, err := windows.CreateMutex(nil, false, namePtr)
	if err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			// Хендл валиден даже при ERROR_ALREADY_EXISTS — закрываем его.
			_ = windows.CloseHandle(h)
			return 0, fmt.Errorf("cfprovider: another provider instance for %s is already running (mutex %s)", root, name)
		}
		return 0, fmt.Errorf("cfprovider: CreateMutex(%s): %w", name, err)
	}
	return h, nil
}

// mutexName — имя mutex для sync root root.
func mutexName(root string) string {
	safe := strings.Map(func(r rune) rune {
		switch r {
		case '\\', '/', ':', '"', '<', '>', '|', '?', '*':
			return '_'
		}
		return r
	}, root)
	return `Local\juicefs-clouddrive-` + safe
}

// isSyncRootRegistered проверяет регистрацию sync root: успешный запрос
// CF_SYNC_ROOT_BASIC_INFO по пути означает, что путь под зарегистрированным
// sync root (ошибка — не зарегистрирован или cldflt не видит корень;
// живое поведение — проба U1, в тестах — подменный api).
func isSyncRootRegistered(api cfapi.SyncRootAPI, root string) bool {
	var info cfapi.CFSyncRootBasicInfo
	buf := (*[unsafe.Sizeof(info)]byte)(unsafe.Pointer(&info))[:]
	var returned uint32
	return api.GetSyncRootInfoByPath(root, cfapi.SyncRootInfoBasic, buf, &returned) == nil
}

// loggingDispatcher — заглушка приёмника заданий этапа 1: каждое задание
// callback'а логируется и отбрасывается без ввода-вывода и без блокировки —
// фильтр не ломается (thunk возвращается сразу). Пулы воркеров движка,
// разбирающие очереди, — задачи этапов 2+.
type loggingDispatcher struct{}

func (loggingDispatcher) OnFetchData(job *cfapi.FetchDataJob) error {
	logger.Debugf("drop FETCH_DATA: transferKey=%d file=%d off=%d len=%d", job.TransferKey, job.FileID, job.RequiredOffset, job.RequiredLength)
	return nil
}

func (loggingDispatcher) OnCancelFetchData(job *cfapi.CancelFetchDataJob) error {
	logger.Debugf("drop CANCEL_FETCH_DATA: transferKey=%d", job.TransferKey)
	return nil
}

func (loggingDispatcher) OnFetchPlaceholders(job *cfapi.FetchPlaceholdersJob) error {
	logger.Debugf("drop FETCH_PLACEHOLDERS: transferKey=%d pattern=%q", job.TransferKey, job.Pattern)
	return nil
}

func (loggingDispatcher) OnCancelFetchPlaceholders(job *cfapi.CancelFetchPlaceholdersJob) error {
	logger.Debugf("drop CANCEL_FETCH_PLACEHOLDERS: transferKey=%d", job.TransferKey)
	return nil
}

func (loggingDispatcher) OnNotifyFileCloseCompletion(job *cfapi.NotifyFileCloseCompletionJob) error {
	logger.Debugf("drop NOTIFY_FILE_CLOSE_COMPLETION: path=%q size=%d", job.Path, job.FileSize)
	return nil
}

func (loggingDispatcher) OnNotifyFileRenamed(job *cfapi.NotifyFileRenamedJob) error {
	logger.Debugf("drop NOTIFY_FILE_RENAMED: %q -> %q", job.SourcePath, job.TargetPath)
	return nil
}

func (loggingDispatcher) OnNotifyFileDeleted(job *cfapi.NotifyFileDeletedJob) error {
	logger.Debugf("drop NOTIFY_FILE_DELETED: path=%q", job.Path)
	return nil
}

func (loggingDispatcher) OnNotifyDehydrate(job *cfapi.NotifyDehydrateJob) error {
	logger.Debugf("drop NOTIFY_DEHYDRATE: path=%q", job.Path)
	return nil
}

func (loggingDispatcher) OnNotifyDirectoryCreated(job *cfapi.NotifyDirectoryCreatedJob) error {
	logger.Debugf("drop NOTIFY_DIRECTORY_CREATED: path=%q", job.Path)
	return nil
}

func (loggingDispatcher) OnNotifyDirectoryRenamed(job *cfapi.NotifyDirectoryRenamedJob) error {
	logger.Debugf("drop NOTIFY_DIRECTORY_RENAMED: %q -> %q", job.SourcePath, job.TargetPath)
	return nil
}

func (loggingDispatcher) OnNotifyDirectoryDeleted(job *cfapi.NotifyDirectoryDeletedJob) error {
	logger.Debugf("drop NOTIFY_DIRECTORY_DELETED: path=%q", job.Path)
	return nil
}
