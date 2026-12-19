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

// Агрегация мелких FETCH_DATA-джоб и read-ahead (change add-fetch-aggregator,
// design.md D1–D10): пер-файловые окна агрегации размером B (4 МиБ), кэш
// backend-хэндла на файл, растущий префикс заполнения, intent-порог 64 КиБ,
// read-ahead окно вперёд, глобальный лимит окон с вытеснением LRU, TTL
// неактивности, сбросы на cancel/сессии/события/shutdown. Диагностика —
// FETCH_AGG на редкие события и FETCH_AGG_SUMMARY ≤ 1/5 c (fetch_diagnostics.go).
//
// Блокировки (design.md D6): порядок a.mu → h.mu; под a.mu — только копии
// буфера джобы и изменения состояния, никакого I/O и ожиданий; мутации окна
// (buf/filled) сериализуются w.busy; хэндл сериализует Pread/Close своим
// мьютексом (closed-флаг исключает чтение по закрытому хэндлу, I7). Буферы
// окон — свои (free-list внутри агрегатора, D5), BufferPool TRANSFER_DATA не
// используется; буфер джобы — страница-выровненный из пула провайдера (U4),
// копия из окна обязательна — буфер окна никогда не уходит в TransferData (D1).
package cfprovider

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
)

const (
	// fetchAggWindowBytes — B, размер окна агрегации (спека «Окно агрегации
	// fetch-джоб»): len < B обслуживается окном, len ≥ B — прежний монолит.
	fetchAggWindowBytes = int64(4) << 20

	// fetchAggFillPortion — порция заполнения окна: фон-порции ≤ 1 МиБ
	// (спека) и синхронный intent-чанк ≥ 1 МиБ (design.md D4). Конвенция
	// коротких чтений fetch.go сохраняется (проверки отмены между порциями).
	fetchAggFillPortion = int64(1) << 20

	// fetchAggIntentBytes — intent-порог (спека «Read-ahead окон агрегации»):
	// фон-заполнение окна стартует только после 64 КиБ последовательного
	// чтения из него; без порога разовые чтения заголовков на тысячах файлов
	// давали бы 4 МиБ I/O на файл (design.md D4).
	fetchAggIntentBytes = int64(64) << 10

	// fetchAggMaxPerFile — верхняя граница окон на файл (инвариант I2):
	// ≤ 4 окон = ≤ 16 МиБ на файл (design.md D4, эскиз mac 831a3bb).
	fetchAggMaxPerFile = 4

	// fetchAggFillGoroutines — глобальный лимит фон-горутин заполнения (D4).
	fetchAggFillGoroutines = 2

	// fetchAggTTL — TTL неактивности файла: окна, хэндл и буферы
	// освобождаются, если по файлу не было обслуженных джоб 60 c (спека
	// «Границы и сброс состояния агрегации»).
	fetchAggTTL = 60 * time.Second

	// fetchAggSweepInterval — минимальный интервал свипов TTL и сводок
	// FETCH_AGG_SUMMARY (design.md D1: «не чаще раза в 5 с»).
	fetchAggSweepInterval = 5 * time.Second

	// fetchAggMinWindows — минимум глобального лимита окон (design.md D5:
	// «8 окон × 4 МиБ = 32 МиБ default, минимум 4»; флаг --fetch-agg-windows).
	fetchAggMinWindows = 4

	// fetchAggFillWait — бюджет ожидания фронта заполнения СВОЕГО окна
	// (итерация 3, спека «Окно агрегации fetch-джоб» в ред. живого трафика):
	// джоба вне опубликованного префикса при фон-заполнении её окна ждёт
	// публикации порций до этого бюджета (последовательный читатель едет на
	// фронте — hit-поток вместо монолитов), дальше — монолит. Завершения
	// фона ожидание не превышает (цель I4 сохранена).
	fetchAggFillWait = 2 * time.Second

	// fetchAggFirstTouchBytes — first-touch чанк (change
	// fix-cfapi-readahead-stale-stream, design.md D3): объём синхронного
	// чтения при второй подряд-идущей мелкой джобе окна. Холодный Pread стоит
	// запрос, а не байты (290–500 мс и на 4 КиБ, и на блок — стенд 19.12),
	// поэтому чанк равен intent-порогу: 16 холодных чтений по 4 КиБ до порога
	// (~5 с) заменяются двумя.
	fetchAggFirstTouchBytes = int64(64) << 10

	// fetchAggFirstTouchMaxJob — граница «мелкой» джобы first-touch: его
	// получают джобы, которым до intent-порога нужно больше четырёх чтений
	// (4 КиБ, 8 КиБ). Джобы от 16 КиБ first-touch не получают — порог и так
	// близко, а разовые чтения заголовков не должны платить 64 КиБ лишних.
	fetchAggFirstTouchMaxJob = fetchAggIntentBytes / 4

	// fetchAggRewindCooldown — минимальный интервал между переносами потока
	// одного файла (design.md D2): не чаще одного переноса в секунду на файл —
	// защита от пинг-понга двух последовательных потоков в одном файле.
	fetchAggRewindCooldown = time.Second

	// fetchAggRewindLogInterval — минимальный интервал Info-записей о переносе
	// потока одного файла (design.md D7): первый перенос серии виден на стенде
	// сразу, повторные — счётчиком сводки; без шторма.
	fetchAggRewindLogInterval = 30 * time.Second
)

// aggOptions — параметры агрегатора (design.md D4/D5); дефолты — константы
// выше и DefaultFetchAggWindows (provider.go). Тесты уменьшают лимиты/TTL
// для детерминизма.
type aggOptions struct {
	maxWindows      int           // глобальный лимит живых окон (I1)
	windowBytes     int64         // B — размер окна и буфера
	fillPortion     int64         // порция фон/intent-заполнения
	intentBytes     int64         // intent-порог последовательного чтения
	maxPerFile      int           // лимит окон на файл (I2)
	fillSlots       int           // глобальный лимит фон-горутин
	ttl             time.Duration // TTL неактивности файла
	sweepEvery      time.Duration // интервал свипов (TTL + сводка)
	fillWait        time.Duration // бюджет ожидания фронта заполнения своего окна
	firstTouchBytes int64         // first-touch чанк (design.md D3)
	rewindCooldown  time.Duration // минимальный интервал переносов потока файла (D2)
	rewindLogEvery  time.Duration // минимальный интервал Info-записей о переносе (D7)
}

// defaultAggOptions — производственные параметры (D4/D5/D8).
func defaultAggOptions() aggOptions {
	return aggOptions{
		maxWindows:      DefaultFetchAggWindows,
		windowBytes:     fetchAggWindowBytes,
		fillPortion:     fetchAggFillPortion,
		intentBytes:     fetchAggIntentBytes,
		maxPerFile:      fetchAggMaxPerFile,
		fillSlots:       fetchAggFillGoroutines,
		ttl:             fetchAggTTL,
		sweepEvery:      fetchAggSweepInterval,
		fillWait:        fetchAggFillWait,
		firstTouchBytes: fetchAggFirstTouchBytes,
		rewindCooldown:  fetchAggRewindCooldown,
		rewindLogEvery:  fetchAggRewindLogInterval,
	}
}

// aggOutcome — исход обслуживания джобы агрегатором (design.md D10):
// aggMiss — агрегатор не взял джобу (монолит); aggHit — из буфера окна;
// aggOpened — окно создано этой джобой (якорь); aggExtended — окно
// существовало и было продлено до диапазона джобы. Все исходы, кроме
// aggMiss, означают: dst заполнен ровно length байтами диапазона.
type aggOutcome int

const (
	aggMiss aggOutcome = iota
	aggHit
	aggOpened
	aggExtended
)

// aggStats — снимок счётчиков агрегации (design.md D9): hits — джобы из
// буфера, hitBytes — байты из буфера, opens — созданные окна (window-open),
// extends — продления окон, misses — джобы, ушедшие монолитом после вызова
// serve, syncReadBytes — синхронно прочитанные байты (хвост джобы + intent-
// чанк), fillBytes — байты фон-заполнения, fillErrors — ошибки заполнения,
// evictions — вытеснения файлов по глобальному лимиту, firstTouches —
// first-touch чанки (design.md D3), rewinds — переносы потока (design.md D2).
type aggStats struct {
	Hits          int64
	HitBytes      int64
	Opens         int64
	Extends       int64
	Misses        int64
	SyncReadBytes int64
	FillBytes     int64
	FillErrors    int64
	Evictions     int64
	FirstTouches  int64 // first-touch чанки (design.md D3)
	Rewinds       int64 // переносы потока (design.md D2)
}

// Причины сбросов/вытеснений — значения reason= записи FETCH_AGG (D9).
const (
	aggResetSession    = "session"     // удаление/сброс сессии файла (любая причина)
	aggResetCancel     = "cancel"      // CANCEL_FETCH_DATA дошёл до джобы
	aggResetFileChange = "file-change" // событие изменения/удаления файла (events)
	aggResetTTL        = "ttl"         // TTL неактивности (sweep)
	aggResetShutdown   = "shutdown"    // Stop провайдера после остановки воркеров
	aggResetDehydrate  = "dehydrate"   // NOTIFY_DEHYDRATE файла (change fix-cfapi-readahead-stale-stream)
	aggEvictReason     = "lru"         // вытеснение по глобальному лимиту окон
	aggEvictTrain      = "train"       // перестройка поезда: окно файла позади курсора уступает место новому (итерация 3)
)

// aggRewindBackward — причина переноса потока (не сброс): значение reason=
// записи FETCH_AGG event=stream-rewind (change
// fix-cfapi-readahead-stale-stream, design.md D2/D7).
const aggRewindBackward = "backward-stream"

// errAggHandleClosed — попытка чтения через закрытый хэндл (гвард I7;
// сериализация Pread/Close мьютексом делает его недостижимым в штатных
// путях — страховка от гонки сброса с продлением).
var errAggHandleClosed = errors.New("fetch aggregator: handle closed")

// aggOpen — открытие backend для кэша хэндлов: та же последовательность, что
// у монолита (fetch.go openFetchFile — ResolveIno → Open с MODE_MASK_R,
// FEK-семантика по построению, D3). Провайдер замыкает путь и fbackend.
type aggOpen func(ctx context.Context) (fetchFile, error)

// aggHandle — кэшированный backend-хэндл файла (design.md D3): один на файл,
// живёт, пока у файла есть окна. Все Pread/Close под собственным мьютексом
// (сериализация); closed-флаг исключает Pread после Close (I7).
type aggHandle struct {
	f      fetchFile
	mu     sync.Mutex
	closed bool
}

// pread — чтение через хэндл под мьютексом: Close ждёт завершения идущих
// Pread, новый Pread после Close отвергается (I7 — чтение по закрытому
// хэндлу исключено).
func (h *aggHandle) pread(mctx meta.Context, b []byte, off int64) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return 0, errAggHandleClosed
	}
	return h.f.Pread(mctx, b, off)
}

// close — закрытие хэндла ровно один раз; meta-контекст фоновый (вызывается
// вне контекста джоб — вытеснение/сброс/shutdown).
func (h *aggHandle) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	mctx := meta.WrapWithCancel(context.Background(), uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	if errno := h.f.Close(mctx); errno != 0 {
		logger.Warnf("FETCH_AGG: handle close: %v", errno)
	}
}

// aggWindow — окно агрегации [off, off+size) (design.md D2/D10): якорь на off
// первой непокрытой джобы (НЕ выровнен на B — выравнивание читало бы до 4 МиБ
// позади курсора), buf — свой буфер len = B из free-list, filled —
// опубликованный префикс (локальный, от w.off). Coverage = вложение префикса
// w.off <= off && off+len <= w.off+filled (инвариант I3).
//
// Мутации buf/filled — под w.busy (продление джобой, intent-чанк, фон-порция);
// чтения состояния — под a.mu агрегатора; срезы buf для pread захватываются
// под a.mu. Владение буфером: каждый пользователь (продлевающая джоба,
// intent-чанк, фон-порция) держит пин refs>0 на весь срок обращения — retire
// (сброс/вытеснение/TTL) буфер запиненного окна не трогает; мёртвое окно
// освобождает буфер сам владелец в точке отпускания busy/пина
// (releaseWindow/unpinWindow, ровно один раз по w.buf != nil) — free-list не
// выдаёт буфер, пока в него пишут (тихая порча исключена, panic на nil —
// тоже).
type aggWindow struct {
	off    int64         // якорь окна (абсолютный)
	size   int64         // логический размер min(B, остаток файла); при неизвестном размере — B, сжимается по EOF
	buf    []byte        // буфер окна, len = B
	filled int64         // опубликованный префикс (локальный)
	high   int64         // high-water обслуженных джоб (локальный) — intent-порог
	busy   chan struct{} // сериализация мутаций окна (ёмкость 1)
	intent bool          // intent подтверждён (фон-заполнение разрешено)
	refs   int           // пины продлевающих джоб (под a.mu)
	eof    bool          // окно обрезано по фактическому концу данных (EOF)
	err    error         // ошибка заполнения — окно инертно (джобы монолитом)
	dead   bool          // вытеснено/сброшено — публикации и фон игнорируют
	// seqEnd — фронтир последовательных чтений окна (change
	// fix-cfapi-readahead-stale-stream, design.md D2): конец последней
	// обслуженной джобы, начавшейся не позади фронтира (-1 — окно ещё не
	// обслуживалось). Джоба с off == w.seqEnd — продолжение потока: основание
	// first-touch чанка и переноса потока. Под a.mu; обновление — noteSeq по
	// каждой обслуженной джобе (попадание, продление, якорь) и по джобе-
	// продолжению, ушедшей монолитом из serveCovered (её обслуживает монолитный
	// путь — продолжение потока не теряется; итерация ревью 2).
	seqEnd int64
	// touched — first-touch чанк окна выполнен (не более одного на окно, D3).
	touched bool
}

// aggFile — пер-файловое состояние агрегатора (design.md D10): окна, кэш
// хэндла, singleflight открытия, курсор и фон-заполнение. Все поля под a.mu.
type aggFile struct {
	key     int64  // CF_FILE_ID — ключ реестра (0 — джобы вне колбэка, не агрегируются)
	ino     uint64 // inode — корреляция с FETCH_JOB и сброс по событиям (D11)
	windows []*aggWindow
	h       *aggHandle
	// opening — singleflight открытия хэндла (D6): chan создан — открытие в
	// полёте, конкурентная джоба ждёт канал (ограничено ctx джобы); открывший
	// публикует f.h и закрывает канал; отказ — закрытие без значения (ждущие
	// уходят монолитом).
	opening chan *aggHandle
	filling bool // жива фон-горутина заполнения (одна на файл, D4)
	// fillWin — окно-цель фон-горутины (D10; итерация 3): джоба вне префикса
	// СВОЕГО окна-цели ждёт фронт ограниченно (hit-поток последовательного
	// чтения), чужое окно — монолит немедленно.
	fillWin *aggWindow
	// fillProgress — сигнал публикации порции (ёмкость 1, неблокирующая
	// посылка): ожидающие фронта джобы просыпаются на каждой порции, на
	// выходе фона и на retire файла.
	fillProgress chan struct{}
	fillDone     chan struct{}      // закрытие — фон-горутина вышла (ожидание сбросом)
	fillCancel   context.CancelFunc // отмена ctx фон-заполнения (сброс/вытеснение)
	cursor       int64              // furthest обслуженная позиция (окна позади — фон не читает)
	lastUsed     time.Time          // последняя обслуженная джоба (TTL/LRU)
	dead         bool               // файл вытеснен/сброшен — новые окна и фон запрещены
	// rewoundAt — момент последнего переноса потока (кулдаун, design.md D2;
	// нулевое значение — переносов не было).
	rewoundAt time.Time
	// rewindLoggedAt — момент последней Info-записи о переносе потока (D7).
	rewindLoggedAt time.Time
}

// windowCovering — окно, целиком покрывающее диапазон [off, off+length)
// своим спаном (под a.mu). Содержимое может быть не опубликовано — решение
// (буфер/продление/монолит) принимает вызывающий.
func (f *aggFile) windowCovering(off, length int64) *aggWindow {
	for _, w := range f.windows {
		if w.dead {
			continue
		}
		if off >= w.off && off+length <= w.off+w.size {
			return w
		}
	}
	return nil
}

// spanContaining — окно, в спане которого лежит off (под a.mu): джоба,
// начинающаяся внутри чужого окна, но не помещающаяся в нём (граница окон),
// идёт монолитом — перекрывающиеся окна не создаются (решение кодера).
func (f *aggFile) spanContaining(off int64) *aggWindow {
	for _, w := range f.windows {
		if w.dead {
			continue
		}
		if off >= w.off && off < w.off+w.size {
			return w
		}
	}
	return nil
}

// leadingWindow — ведущее окно файла (максимальный off; под a.mu): попадание
// чтений во вторую половину ведущего окна создаёт следующее окно вперёд (D4).
func (f *aggFile) leadingWindow() *aggWindow {
	var lead *aggWindow
	for _, w := range f.windows {
		if w.dead {
			continue
		}
		if lead == nil || w.off > lead.off {
			lead = w
		}
	}
	return lead
}

// nextFillTarget — цель фон-заполнения: первое по off неполное окно не позади
// курсора (под a.mu; design.md D4 — «окна позади курсора фон не читает»).
func (f *aggFile) nextFillTarget() *aggWindow {
	var best *aggWindow
	for _, w := range f.windows {
		if w.dead || w.err != nil || w.eof || w.filled >= w.size {
			continue
		}
		if w.off+w.size <= f.cursor {
			continue
		}
		if best == nil || w.off < best.off {
			best = w
		}
	}
	return best
}

// busyWindows — число запиненных окон файла (под a.mu): файл с продлевающей
// джобой не вытесняется (буфер и хэндл живы до её завершения).
func (f *aggFile) busyWindows() int {
	n := 0
	for _, w := range f.windows {
		if w.refs > 0 {
			n++
		}
	}
	return n
}

// fetchAggregator — агрегатор мелких fetch-джоб (design.md D10): реестр
// пер-файловых состояний, free-list буферов, семафор фон-горутин, атомарные
// счётчики. Все поля под mu, кроме счётчиков (atomics).
type fetchAggregator struct {
	opt   aggOptions
	mu    sync.Mutex
	files map[int64]*aggFile

	// free — свободные буферы окон (D5): живых + свободных ≤ maxWindows
	// (bufCount — счётчик аллокаций минус отброшенные). Буферы свои —
	// BufferPool TRANSFER_DATA не используется (design.md D5).
	free     [][]byte
	bufCount int

	// fillSem — ≤ fillSlots фон-горутин заполнения глобально (инвариант I1/D4).
	fillSem chan struct{}

	// closing — resetAll выполнен (shutdown): буферы отбрасываются, а не
	// возвращаются в free-list.
	closing   bool
	lastSweep time.Time

	// Счётчики (design.md D9, atomics).
	hits          atomic.Int64
	hitBytes      atomic.Int64
	opens         atomic.Int64
	extends       atomic.Int64
	misses        atomic.Int64
	syncReadBytes atomic.Int64
	fillBytes     atomic.Int64
	fillErrors    atomic.Int64
	evictions     atomic.Int64
	firstTouches  atomic.Int64
	rewinds       atomic.Int64
}

// newFetchAggregator — агрегатор с опциями opt (нормализация бессмысленных
// значений — к производственным константам).
func newFetchAggregator(opt aggOptions) *fetchAggregator {
	if opt.windowBytes <= 0 {
		opt.windowBytes = fetchAggWindowBytes
	}
	if opt.fillPortion <= 0 {
		opt.fillPortion = fetchAggFillPortion
	}
	if opt.intentBytes < 0 {
		opt.intentBytes = 0
	}
	if opt.maxPerFile < 1 {
		opt.maxPerFile = 1
	}
	if opt.fillSlots < 1 {
		opt.fillSlots = 1
	}
	if opt.firstTouchBytes <= 0 {
		opt.firstTouchBytes = fetchAggFirstTouchBytes
	}
	if opt.rewindCooldown < 0 {
		opt.rewindCooldown = fetchAggRewindCooldown
	}
	if opt.rewindLogEvery < 0 {
		opt.rewindLogEvery = fetchAggRewindLogInterval
	}
	return &fetchAggregator{
		opt:     opt,
		files:   make(map[int64]*aggFile),
		fillSem: make(chan struct{}, opt.fillSlots),
	}
}

// windowBytes — B (гвард хука: джобы len ≥ B монолитом).
func (a *fetchAggregator) windowBytes() int64 { return a.opt.windowBytes }

// snapshot — снимок счётчиков (design.md D10).
func (a *fetchAggregator) snapshot() aggStats {
	return aggStats{
		Hits:          a.hits.Load(),
		HitBytes:      a.hitBytes.Load(),
		Opens:         a.opens.Load(),
		Extends:       a.extends.Load(),
		Misses:        a.misses.Load(),
		SyncReadBytes: a.syncReadBytes.Load(),
		FillBytes:     a.fillBytes.Load(),
		FillErrors:    a.fillErrors.Load(),
		Evictions:     a.evictions.Load(),
		FirstTouches:  a.firstTouches.Load(),
		Rewinds:       a.rewinds.Load(),
	}
}

// aggLogItem — отложенная запись FETCH_AGG: собирается под a.mu (I/O под
// блокировкой запрещён, D1/D6), эмитится после Unlock.
type aggLogItem struct {
	text string
	warn bool
}

// emitAggLogs — эмиссия отложенных записей (после Unlock).
func emitAggLogs(items []aggLogItem) {
	for _, it := range items {
		if it.warn {
			logger.Warnf("%s", it.text)
		} else {
			logger.Infof("%s", it.text)
		}
	}
}

// serve — обслуживание мелкой джобы окном агрегации (design.md D10): ключ —
// CF_FILE_ID файла, ino — inode (корреляция/сбросы), fileSize — логический
// размер файла (0 — неизвестен: окна размером B, clamp по EOF, RA-окно после
// eof-окна не создаётся — решение кодера), dst — буфер джобы (страница-
// выровненный из пула провайдера), open — открытие backend. aggMiss — джоба
// уходит монолитом; остальные исходы — dst заполнен length байтами.
//
// Гварды (инвариант I6): length за границами, len ≥ B — монолит.
func (a *fetchAggregator) serve(ctx context.Context, key int64, ino uint64, fileSize, off, length int64, dst []byte, open aggOpen) aggOutcome {
	if length <= 0 || off < 0 || length >= a.opt.windowBytes || length > int64(len(dst)) {
		a.misses.Add(1)
		return aggMiss
	}
	a.sweep()
	now := time.Now()

	a.mu.Lock()
	f := a.files[key]
	if f == nil {
		f = &aggFile{key: key, ino: ino, lastUsed: now, fillProgress: make(chan struct{}, 1)}
		a.files[key] = f
	}
	f.lastUsed = now
	if w := f.windowCovering(off, length); w != nil {
		return a.serveCovered(ctx, f, w, off, length, dst, open)
	}
	return a.serveAnchor(ctx, f, off, length, fileSize, dst, open)
}

// noteSeq — продвижение фронтира последовательных чтений окна (под a.mu;
// change fix-cfapi-readahead-stale-stream, design.md D2): джоба, начавшаяся
// не позади фронтира, двигает его к своему концу; джоба позади фронтира
// (повторное чтение, чтение с перекрытием) фронтир не двигает. Продолжение
// потока — off == w.seqEnd — проверяется ДО вызова.
func noteSeq(w *aggWindow, off, length int64) {
	if off >= w.seqEnd {
		w.seqEnd = off + length
	}
}

// rewindDueLocked — основание переноса потока (под a.mu; change
// fix-cfapi-readahead-stale-stream, design.md D2): джоба — продолжение
// последовательного чтения окна (off == w.seqEnd), окно целиком позади курсора
// файла и кулдаун переносов истёк.
func (a *fetchAggregator) rewindDueLocked(f *aggFile, w *aggWindow, off int64, now time.Time) bool {
	return off == w.seqEnd && w.off+w.size <= f.cursor && now.Sub(f.rewoundAt) >= a.opt.rewindCooldown
}

// rewindLocked — перенос потока файла назад (под a.mu; design.md D2): курсор —
// к концу джобы-продолжения, окна файла впереди её окна выводятся из оборота
// (dead; буферы незапиненных — в free-list, запиненных — за их владельцами,
// протокол итерации 3 design.md add-fetch-aggregator). Хэндл файла живёт,
// фон не отменяется (I12): живая горутина фона выходит по dead-окну сама либо
// переключается на окно потока. Возвращает отложенную Info-запись (эмиссия —
// после Unlock) или nil, когда запись ограничена интервалом rewindLogEvery.
func (a *fetchAggregator) rewindLocked(f *aggFile, w *aggWindow, to int64, now time.Time) *aggLogItem {
	from := f.cursor
	f.cursor = to
	f.rewoundAt = now
	a.rewinds.Add(1)
	dropped := 0
	live := f.windows[:0]
	for _, x := range f.windows {
		if x != w && !x.dead && x.off > w.off {
			x.dead = true
			dropped++
			if x.refs > 0 || x.buf == nil {
				continue // буфер за живым владельцем: releaseWindow/unpinWindow
			}
			a.putBufLocked(x.buf)
			x.buf = nil
			continue
		}
		live = append(live, x)
	}
	f.windows = live
	if now.Sub(f.rewindLoggedAt) < a.opt.rewindLogEvery {
		return nil
	}
	f.rewindLoggedAt = now
	item := aggLogItem{text: fetchAggStreamRewindText(f.ino, aggRewindBackward, from, to, dropped)}
	return &item
}

// serveCovered — джоба в спане существующего окна (a.mu ЗАДЕРЖАН, все пути
// Unlock): попадание в опубликованный префикс — буфер (I3) и intent по
// попаданию (change fix-cfapi-readahead-stale-stream, design.md D4); вне
// префикса при активном фон-заполнении — монолит без ожидания (I4), кроме
// продолжения в окне, целиком позади курсора, с истёкшим кулдауном — перенос
// потока (D2) и синхронное продление; иначе — синхронное продление окна (D2/D6
// add-fetch-aggregator). Джоба-продолжение, ушедшая монолитом из живого окна,
// двигает фронтир последовательных чтений окна (noteSeq): монолитный путь
// обслуживает её читателю, продолжение потока не теряется (итерация ревью 2,
// I8).
func (a *fetchAggregator) serveCovered(ctx context.Context, f *aggFile, w *aggWindow, off, length int64, dst []byte, open aggOpen) aggOutcome {
	localEnd := off + length - w.off
	// Ограниченное ожидание фронта заполнения СВОЕГО окна (итерация 3, спека
	// в ред. живого трафика): джоба вне префикса при фон-заполнении её окна
	// ждёт публикации порций в рамках бюджета (≤ fillWait, ctx джобы) —
	// последовательный читатель едет на фронте (hit-поток вместо монолитов).
	// Чужое окно/нет фона/eof-окно — монолит немедленно (I4: ожидание чужого
	// read-ahead и завершения фона по-прежнему запрещены).
	if w.err == nil && !w.eof && localEnd > w.filled && f.filling && f.fillWin == w {
		if !a.awaitFillFront(ctx, f, w, localEnd) {
			if off == w.seqEnd {
				noteSeq(w, off, length) // продолжение ушло монолитом — фронтир двигается (I8)
			}
			a.misses.Add(1)
			a.mu.Unlock()
			return aggMiss
		}
	}
	if w.err == nil && localEnd <= w.filled {
		// Попадание в буфер (I3): копия диапазона под a.mu (D1 — «под ним
		// только копии 4КБ и изменения состояния»).
		copy(dst, w.buf[off-w.off:localEnd])
		a.hits.Add(1)
		a.hitBytes.Add(length)
		noteSeq(w, off, length)
		if localEnd > w.high {
			w.high = localEnd
		}
		if off+length > f.cursor {
			f.cursor = off + length
		}
		closes, logs := a.maybeReadAheadLocked(f, w, off+length)
		// Intent по попаданию (design.md D4): порог, достигнутый джобами из
		// буфера, запускает фон без синхронного чанка — данные этой джобе уже
		// выданы.
		due, _ := a.fillDueLocked(f, w)
		a.mu.Unlock()
		a.closeHandles(closes)
		emitAggLogs(logs)
		if due {
			a.startFill(f)
		}
		return aggHit
	}
	if w.err != nil {
		// Инертное окно — монолит.
		a.misses.Add(1)
		a.mu.Unlock()
		return aggMiss
	}
	var rewound *aggLogItem
	if f.filling {
		// Фон-заполнение того же файла: монолит БЕЗ ожидания фона (спека
		// «Ответ не ждёт чужой read-ahead», I4) — кроме продолжения в окне,
		// целиком позади курсора, с истёкшим кулдауном переносов: перенос
		// потока (design.md D2) выводит из оборота чужие окна впереди, и джоба
		// обслуживается синхронным продлением; живой фон сам выходит по
		// dead-окнам либо переключается на окно потока.
		now := time.Now()
		if !a.rewindDueLocked(f, w, off, now) {
			// Монолит (I4) обслужит джобу. Продолжение потока (off == seqEnd)
			// и за монолитом остаётся продолжением: фронтир двигается той же
			// noteSeq, что у обслуженной джобы. Без этого первый монолит в
			// кулдауне оставлял seqEnd позади потока (следующие джобы — уже
			// не продолжения: ни переноса, ни first-touch), и до выхода
			// чужого фона поток читал монолитом по 4 КиБ (итерация ревью 2,
			// I8). Джоба с разрывом фронтир не двигает: чужое чтение в спане
			// окна не отбирает продолжение у потока.
			if off == w.seqEnd {
				noteSeq(w, off, length)
			}
			a.misses.Add(1)
			a.mu.Unlock()
			return aggMiss
		}
		rewound = a.rewindLocked(f, w, off+length, now)
	}
	// Синхронное продление (D2/D6): пин окна, затем busy+хэндл вне a.mu.
	w.refs++
	h, opening, openHere := a.prepareHandleLocked(f)
	a.mu.Unlock()
	if rewound != nil {
		emitAggLogs([]aggLogItem{*rewound})
	}

	h, ok := a.awaitHandle(ctx, f, h, opening, openHere, open)
	if !ok {
		a.unpinWindow(w)
		a.misses.Add(1)
		return aggMiss
	}
	if !a.extendWindow(ctx, f, w, h, off, length, dst) {
		a.unpinWindow(w)
		a.misses.Add(1)
		return aggMiss
	}
	a.unpinWindow(w)
	a.afterServed(ctx, f, w, h, off, length)
	return aggExtended
}

// awaitFillFront — ограниченное ожидание фронта заполнения своего окна
// (итерация 3): вызывается ПОД a.mu, отпускает его на время ожидания и
// возвращает под a.mu. Джоба просыпается на каждой опубликованной порции
// (fillProgress), на выходе фона и на retire; covered=true — префикс
// докрыл диапазон (ответ из буфера), false — бюджет fillWait исчерпан /
// ctx отменён / окно умерло или инертно / фон кончился не докрыв — монолит.
// Завершение фона ожидание не превышает: все выходы фона сигналят
// fillProgress (fillFile-порции, wrapper-выход, retireLocked).
func (a *fetchAggregator) awaitFillFront(ctx context.Context, f *aggFile, w *aggWindow, localEnd int64) bool {
	timer := time.NewTimer(a.opt.fillWait)
	defer timer.Stop()
	timedOut := false
	for {
		if f.dead || w.dead || w.err != nil {
			return false
		}
		if localEnd <= w.filled {
			return true
		}
		if !f.filling || timedOut || ctx.Err() != nil {
			return false
		}
		prog := f.fillProgress
		a.mu.Unlock() // ожидание строго вне a.mu (D1/D6)
		select {
		case <-prog:
		case <-timer.C:
			timedOut = true
		case <-ctx.Done():
		}
		a.mu.Lock()
	}
}

// serveAnchor — джоба без покрывающего окна (a.mu ЗАДЕРЖАН, все пути Unlock):
// якорь нового окна на off (D2) с лимитами — на файле ≤ maxPerFile окон (I2),
// буферы в рамках глобального бюджета (I1, вытеснение LRU при исчерпании).
// Джоба, начинающаяся внутри спана чужого окна, но не помещающаяся в нём,
// монолитом (перекрытия окон не создаются).
func (a *fetchAggregator) serveAnchor(ctx context.Context, f *aggFile, off, length, fileSize int64, dst []byte, open aggOpen) aggOutcome {
	// Кап окон (I2) проверяется в newWindowLocked с перестройкой поезда
	// (итерация 3): якорь за спаном файла на капе вытесняет своё старое
	// окно, а не уходит вечным монолитом.
	if f.dead || f.spanContaining(off) != nil {
		a.misses.Add(1)
		a.mu.Unlock()
		return aggMiss
	}
	size := a.opt.windowBytes
	if fileSize > 0 {
		if rest := fileSize - off; rest < size {
			if rest <= 0 {
				a.misses.Add(1) // за концом известного файла — монолит (EOF ответит монолит)
				a.mu.Unlock()
				return aggMiss
			}
			size = rest
		}
	}
	w, closes, logs := a.newWindowLocked(f, off, size)
	if w == nil {
		a.misses.Add(1)
		a.mu.Unlock()
		a.closeHandles(closes)
		emitAggLogs(logs)
		return aggMiss
	}
	w.refs++ // пин: продление вне a.mu
	h, opening, openHere := a.prepareHandleLocked(f)
	a.mu.Unlock()
	a.closeHandles(closes)
	emitAggLogs(logs)

	h, ok := a.awaitHandle(ctx, f, h, opening, openHere, open)
	if !ok {
		a.unpinWindow(w)
		a.misses.Add(1)
		return aggMiss
	}
	if !a.extendWindow(ctx, f, w, h, off, length, dst) {
		a.unpinWindow(w)
		a.misses.Add(1)
		return aggMiss
	}
	a.unpinWindow(w)
	logFetchAgg(fetchAggWindowOpenText(f.ino, w.off, w.size, false))
	a.afterServed(ctx, f, w, h, off, length)
	return aggOpened
}

// prepareHandleLocked — хэндл или singleflight открытия (под a.mu, D6):
// готовый хэндл; чужое открытие в полёте — канал для ожидания; иначе это
// джоба открывает (chan создаётся здесь).
func (a *fetchAggregator) prepareHandleLocked(f *aggFile) (*aggHandle, chan *aggHandle, bool) {
	if f.h != nil {
		return f.h, nil, false
	}
	if f.opening != nil {
		return nil, f.opening, false // ждать чужое открытие (не дублировать open)
	}
	f.opening = make(chan *aggHandle, 1)
	return nil, f.opening, true
}

// awaitHandle — публикация/ожидание хэндла singleflight'а (D6): готовый
// хэндл — сразу; открывший джоба выполняет open ВНЕ a.mu, публикует f.h под
// a.mu и закрывает канал; ждущие получают хэндл или nil (отказ/смерть файла)
// — монолит.
func (a *fetchAggregator) awaitHandle(ctx context.Context, f *aggFile, h *aggHandle, opening chan *aggHandle, openHere bool, open aggOpen) (*aggHandle, bool) {
	if !openHere {
		if h != nil {
			return h, true // готовый хэндл файла
		}
		if opening == nil {
			return nil, false // страховка: ждать нечего и открытого нет
		}
		select {
		case h, ok := <-opening:
			if !ok || h == nil {
				return nil, false
			}
			return h, true
		case <-ctx.Done():
			return nil, false
		}
	}
	nh, oerr := a.openHandle(ctx, open)
	a.mu.Lock()
	f.opening = nil // ждущие держат ссылку на канал; новые увидят f.h или откроют заново
	if oerr != nil || f.dead {
		a.mu.Unlock()
		close(opening) // nil ждущим — монолит
		if oerr == nil && nh != nil {
			nh.close() // файл умер, пока открывали
		}
		return nil, false
	}
	if f.h == nil {
		f.h = nh
		h = nh
	} else {
		// Паранойя-гонка (при chan-гварде недостижимо): чужой хэндл уже
		// опубликован — лишний закрывается, ждущим отдаётся опубликованный.
		dup := nh
		h = f.h
		a.mu.Unlock()
		dup.close()
		opening <- h
		close(opening)
		return h, true
	}
	a.mu.Unlock()
	opening <- h
	close(opening)
	return h, true
}

// openHandle — открытие backend в aggHandle (D3): сама последовательность
// ResolveIno/Open — в open-замыкании провайдера (FEK-семантика MODE_MASK_R).
func (a *fetchAggregator) openHandle(ctx context.Context, open aggOpen) (*aggHandle, error) {
	if open == nil {
		return nil, errors.New("fetch aggregator: no open func")
	}
	fx, err := open(ctx)
	if err != nil {
		return nil, err
	}
	return &aggHandle{f: fx}, nil
}

// extendWindow — синхронное продление окна до конца джобы (design.md D2), с
// переносом потока и first-touch чанком (change
// fix-cfapi-readahead-stale-stream, design.md D2/D3): под busy хвост
// [filled, readEnd) читается через кэш-хэндл в буфер окна, префикс
// публикуется; readEnd — конец джобы, а для второй подряд-идущей мелкой джобы
// — first-touch чанк (fetchAggFirstTouchBytes, не дальше конца окна). Окно
// запинено вызывающим (refs>0) — вытеснение и сброс буфер не переиспользуют.
// Возврат false — джоба монолитом (мёртвое окно, ошибка backend, EOF/короткое
// чтение не покрыли диапазон).
func (a *fetchAggregator) extendWindow(ctx context.Context, f *aggFile, w *aggWindow, h *aggHandle, off, length int64, dst []byte) bool {
	select {
	case w.busy <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	defer func() {
		<-w.busy
		a.releaseWindow(w) // мёртвое окно — буфер освобождает владелец busy
	}()

	a.mu.Lock()
	if f.dead || w.dead || w.err != nil {
		a.mu.Unlock()
		return false
	}
	localEnd := off + length - w.off
	if localEnd <= w.filled {
		// Сосед/фон успел продлить до нужного префикса — готовый буфер (I3).
		copy(dst, w.buf[off-w.off:localEnd])
		a.hits.Add(1)
		a.hitBytes.Add(length)
		noteSeq(w, off, length)
		if localEnd > w.high {
			w.high = localEnd
		}
		if off+length > f.cursor {
			f.cursor = off + length
		}
		a.mu.Unlock()
		return true
	}
	start := w.filled
	// Продолжение потока (design.md D2): джоба начинается ровно на фронтире
	// последовательных чтений окна. Фронтир обновляется по завершённым джобам
	// под a.mu ДО отпускания busy — здесь видны все ранее обслуженные джобы
	// окна. Продолжение в окне, целиком позади курсора, — перенос потока.
	now := time.Now()
	var rewound *aggLogItem
	if a.rewindDueLocked(f, w, off, now) {
		rewound = a.rewindLocked(f, w, off+length, now)
	}
	// First-touch чанк (design.md D3): вторая подряд-идущая мелкая джоба окна
	// при недостигнутом intent-пороге читает одним Pread firstTouchBytes от
	// префикса (не дальше конца окна) — не более одного на окно.
	readEnd := localEnd
	if off == w.seqEnd && !w.touched && length < fetchAggFirstTouchMaxJob && w.high < a.opt.intentBytes && !w.eof {
		w.touched = true
		a.firstTouches.Add(1)
		if ft := start + a.opt.firstTouchBytes; ft > readEnd && ft <= w.size {
			readEnd = ft
		}
	}
	// Срез буфера захватывается под a.mu: с пином (refs>0) и busy retire
	// буфер не трогает — срез жив до завершения pread (владелец отпускает
	// буфер только в releaseWindow после завершения всех обращений).
	buf := w.buf[start:readEnd]
	bufOff := w.off + start
	a.mu.Unlock() // I/O строго вне a.mu (D1/D6)
	if rewound != nil {
		emitAggLogs([]aggLogItem{*rewound})
	}

	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	n, rerr := h.pread(mctx, buf, bufOff)
	if n < 0 {
		n = 0
	}

	a.mu.Lock()
	if f.dead || w.dead {
		// Сброс/вытеснение посреди чтения: результат отбрасывается, джоба
		// монолитом; чтений по закрытому хэндлу нет (h.mu сериализовал).
		a.mu.Unlock()
		return false
	}
	a.syncReadBytes.Add(int64(n))
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		w.err = rerr // окно инертно — джобы файла монолитом
		a.mu.Unlock()
		return false
	}
	if newFilled := start + int64(n); newFilled > w.filled {
		w.filled = newFilled
	}
	if errors.Is(rerr, io.EOF) || n == 0 {
		w.eof = true // EOF обрезает окно по фактическому концу данных (D2)
		w.size = w.filled
	}
	if localEnd > w.filled {
		// Диапазон джобы не покрыт (EOF/короткое чтение) — монолит ответит
		// точным статусом (StatusEndOfFile).
		a.mu.Unlock()
		return false
	}
	if localEnd > w.high {
		w.high = localEnd
	}
	noteSeq(w, off, length)
	if off+length > f.cursor {
		f.cursor = off + length
	}
	a.extends.Add(1)
	// Копия джобе под a.mu — как в попаданиях: последний доступ к буферу до
	// отпускания busy/releaseWindow (defer'ом).
	copy(dst, w.buf[off-w.off:localEnd])
	a.mu.Unlock()
	return true
}

// releaseWindow — отпускание буфера МЁРТВОГО окна (под a.mu): retire
// оставил буфер за живым владельцем (refs>0), владелец освобождает его сам
// в точке отпускания busy/пина — ровно один раз (гард w.buf != nil).
// putBuf при closing отбрасывает буфер (bufCount--), иначе — free-list.
func (a *fetchAggregator) releaseWindow(w *aggWindow) {
	a.mu.Lock()
	if w.dead && w.buf != nil {
		a.putBufLocked(w.buf)
		w.buf = nil
	}
	a.mu.Unlock()
}

// unpinWindow — снятие пина продлевающей джобы/фона (под a.mu): последний
// пин мёртвого окна освобождает его буфер (если busy-владелец не освободил
// раньше — releaseWindow, ровно один раз по w.buf != nil).
func (a *fetchAggregator) unpinWindow(w *aggWindow) {
	a.mu.Lock()
	w.refs--
	if w.dead && w.refs == 0 && w.buf != nil {
		a.putBufLocked(w.buf)
		w.buf = nil
	}
	a.mu.Unlock()
}

// maybeReadAheadLocked — RA-окно вперёд при попадании чтения во вторую
// половину ведущего окна (под a.mu, design.md D4): следующее окно
// [end, end+B) создаётся, пока на файле меньше maxPerFile окон (I2) и ведущее
// окно не eof-окно («RA-окно после eof-окна не создаётся»). Возвращает
// хэндлы к закрытию ПОСЛЕ Unlock (D6) и отложенные записи.
func (a *fetchAggregator) maybeReadAheadLocked(f *aggFile, w *aggWindow, jobEnd int64) ([]*aggHandle, []aggLogItem) {
	lead := f.leadingWindow()
	if lead == nil || lead != w || lead.eof {
		return nil, nil
	}
	if jobEnd <= lead.off+lead.size/2 {
		return nil, nil
	}
	nw, closes, logs := a.newWindowLocked(f, lead.off+lead.size, a.opt.windowBytes)
	if nw != nil {
		logs = append(logs, aggLogItem{text: fetchAggWindowOpenText(f.ino, nw.off, nw.size, true)})
	}
	return closes, logs
}

// fillDueLocked — требуется ли запуск фон-заполнения после обслуженной джобы
// окна w (под a.mu; change fix-cfapi-readahead-stale-stream, design.md D4).
// Окно живо, не инертно, не завершено и не целиком позади курсора (иначе его
// не возьмёт nextFillTarget), фон файла не живёт. due=true — фон запускает
// вызывающий после Unlock; withChunk=true — intent подтверждён этой джобой
// (порог high-water): до запуска фона синхронный чанк >= 1 МиБ. Уже
// подтверждённый intent (w.intent) перезапускает фон без чанка: окно,
// оставшееся без фона позади курсора, после переноса потока снова цель.
func (a *fetchAggregator) fillDueLocked(f *aggFile, w *aggWindow) (due, withChunk bool) {
	if f.filling || f.dead || w.dead || w.err != nil || w.eof || w.filled >= w.size || w.off+w.size <= f.cursor {
		return false, false
	}
	if w.intent {
		return true, false
	}
	if w.high < a.opt.intentBytes {
		return false, false
	}
	w.intent = true
	return true, true
}

// afterServed — пост-обработка обслуженной джобы (D4): intent-порог (64 КиБ
// последовательного чтения из окна) — синхронный чанк ≥1 МиБ + фон-горутина;
// окно с подтверждённым intent без фона — перезапуск фона; RA-окно вперёд при
// попадании во вторую половину ведущего окна. I/O — вне a.mu.
func (a *fetchAggregator) afterServed(ctx context.Context, f *aggFile, w *aggWindow, h *aggHandle, off, length int64) {
	a.mu.Lock()
	due, withChunk := a.fillDueLocked(f, w)
	closes, logs := a.maybeReadAheadLocked(f, w, off+length)
	a.mu.Unlock()
	a.closeHandles(closes)
	emitAggLogs(logs)
	if !due {
		return
	}
	if withChunk {
		a.mu.Lock()
		w.refs++ // пин на время синхронного чанка (вытеснение не трогает)
		a.mu.Unlock()
		a.syncFillChunk(ctx, f, w, h)
		a.unpinWindow(w)
	}
	a.startFill(f)
}

// syncFillChunk — синхронный intent-чанк ≥1 МиБ (design.md D4): при
// подтверждении intent окно дочитывается одной порцией до запуска фона.
func (a *fetchAggregator) syncFillChunk(ctx context.Context, f *aggFile, w *aggWindow, h *aggHandle) {
	select {
	case w.busy <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() {
		<-w.busy
		a.releaseWindow(w) // мёртвое окно — буфер освобождает владелец busy
	}()

	a.mu.Lock()
	if f.dead || w.dead || w.err != nil || w.eof || w.filled >= w.size {
		a.mu.Unlock()
		return
	}
	start := w.filled
	portion := w.size - start
	if portion > a.opt.fillPortion {
		portion = a.opt.fillPortion
	}
	// Срез буфера под a.mu: пин (refs>0) + busy — retire буфер не трогает.
	buf := w.buf[start : start+portion]
	bufOff := w.off + start
	a.mu.Unlock()

	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	n, rerr := h.pread(mctx, buf, bufOff)
	if n < 0 {
		n = 0
	}

	a.mu.Lock()
	if f.dead || w.dead {
		a.mu.Unlock()
		return
	}
	if n > 0 {
		if start+int64(n) > w.filled {
			w.filled = start + int64(n)
		}
		a.syncReadBytes.Add(int64(n))
	}
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		w.err = rerr
		a.mu.Unlock()
		return
	}
	if errors.Is(rerr, io.EOF) || n == 0 {
		w.eof = true
		w.size = w.filled
	}
	a.mu.Unlock()
}

// startFill — фон-горутина заполнения файла (design.md D4): одна на файл,
// глобально ≤ fillSlots (fillSem; при исчерпании слотов фон откладывается —
// intent-чанк уже дочитан синхронно).
func (a *fetchAggregator) startFill(f *aggFile) {
	a.mu.Lock()
	if f.dead || f.filling {
		a.mu.Unlock()
		return
	}
	select {
	case a.fillSem <- struct{}{}:
	default:
		a.mu.Unlock()
		return
	}
	f.filling = true
	// fillWin — синхронно ДО запуска горутины (итерация 3): джоба, пришедшая
	// сразу после startFill, видит цель и едет на фронте; горутина
	// переустанавливает fillWin на каждой итерации выбора.
	if wt := f.nextFillTarget(); wt != nil {
		f.fillWin = wt
	}
	done := make(chan struct{})
	f.fillDone = done
	fctx, cancel := context.WithCancel(context.Background())
	f.fillCancel = cancel
	cursor := f.cursor
	a.mu.Unlock()
	logFetchAgg(fetchAggReadAheadStartedText(f.ino, cursor))
	go func() {
		defer close(done)
		defer cancel()
		a.fillFile(fctx, f)
		a.mu.Lock()
		f.filling = false
		f.fillWin = nil // цели больше нет — ожидающие немедленно решаются
		if f.fillProgress != nil {
			select {
			case f.fillProgress <- struct{}{}:
			default:
			}
		}
		a.mu.Unlock()
		<-a.fillSem
	}()
}

// fillFile — цикл фон-заполнения (design.md D4): от окна с курсора по
// возрастанию off порциями ≤ fillPortion с публикацией префикса после каждой;
// окна позади курсора не читаются; EOF обрезает окно; ошибка — окно инертно,
// запись fill-error, фон останавливается. Выход — нет целей, смерть файла
// (сброс/вытеснение) или отмена fctx.
func (a *fetchAggregator) fillFile(fctx context.Context, f *aggFile) {
	for {
		a.mu.Lock()
		if f.dead {
			a.mu.Unlock()
			return
		}
		w := f.nextFillTarget()
		if w == nil {
			a.mu.Unlock()
			return
		}
		h := f.h
		if h == nil {
			a.mu.Unlock()
			return
		}
		// Пин цели фона на итерацию (refs++): retire пропускает запиненные
		// окна — буфер активного заполнения не уходит в free-list, пока фон
		// пишет в него после Unlock (владение буфером — у владельца busy+refs).
		w.refs++
		f.fillWin = w // цель фона: ожидающие фронта джобы СВОЕГО окна ждут
		a.mu.Unlock()

		select {
		case w.busy <- struct{}{}:
		case <-fctx.Done():
			a.unpinWindow(w) // пин снят — мёртвое окно освободит буфер
			return
		}
		a.mu.Lock()
		if f.dead || w.dead {
			a.mu.Unlock()
			<-w.busy
			a.releaseWindow(w)
			a.unpinWindow(w)
			return
		}
		start := w.filled
		if start >= w.size {
			a.mu.Unlock()
			<-w.busy
			a.releaseWindow(w)
			a.unpinWindow(w)
			continue
		}
		portion := w.size - start
		if portion > a.opt.fillPortion {
			portion = a.opt.fillPortion
		}
		// Срез буфера под a.mu: пин + busy — retire буфер не трогает, срез
		// жив до завершения pread.
		buf := w.buf[start : start+portion]
		bufOff := w.off + start
		a.mu.Unlock()

		mctx := meta.WrapWithCancel(fctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
		n, rerr := h.pread(mctx, buf, bufOff)
		if n < 0 {
			n = 0
		}
		mctx.Cancel()

		a.mu.Lock()
		if f.dead || w.dead {
			a.mu.Unlock()
			<-w.busy
			a.releaseWindow(w)
			a.unpinWindow(w)
			return
		}
		if n > 0 {
			if start+int64(n) > w.filled {
				w.filled = start + int64(n)
			}
			a.fillBytes.Add(int64(n))
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			w.err = rerr
			a.fillErrors.Add(1)
			item := aggLogItem{text: fetchAggFillErrorText(f.ino, bufOff, rerr.Error()), warn: true}
			a.mu.Unlock()
			<-w.busy
			a.releaseWindow(w)
			a.unpinWindow(w)
			emitAggLogs([]aggLogItem{item})
			return
		}
		if errors.Is(rerr, io.EOF) || n == 0 {
			w.eof = true
			w.size = w.filled
		}
		if f.fillProgress != nil {
			select {
			case f.fillProgress <- struct{}{}:
			default:
			}
		}
		a.mu.Unlock()
		<-w.busy
		a.releaseWindow(w)
		a.unpinWindow(w)
	}
}

// takeBufLocked — буфер окна: из free-list либо новая аллокация в рамках
// бюджета (инвариант D5: живых + свободных ≤ maxWindows).
func (a *fetchAggregator) takeBufLocked() []byte {
	if n := len(a.free); n > 0 {
		b := a.free[n-1]
		a.free = a.free[:n-1]
		return b
	}
	if a.bufCount < a.opt.maxWindows {
		a.bufCount++
		return make([]byte, a.opt.windowBytes)
	}
	return nil
}

// putBufLocked — возврат буфера в free-list (D5: «буфер в free-list» при
// вытеснении); при closing — отбрасывается.
func (a *fetchAggregator) putBufLocked(b []byte) {
	if a.closing || len(a.free) >= a.opt.maxWindows {
		a.bufCount--
		return
	}
	a.free = append(a.free, b)
}

// newWindowLocked — окно [off, off+size) для файла (под a.mu): буфер из
// free-list/новый; при исчерпании бюджета — вытеснение LRU-файла (D5, спека
// «Лимит памяти и вытеснение»). Возвращает окно (nil — лимит на файл исчерпан
// или вытеснять нечего), хэндлы к закрытию ПОСЛЕ Unlock (D6) и отложенные
// записи.
func (a *fetchAggregator) newWindowLocked(f *aggFile, off, size int64) (*aggWindow, []*aggHandle, []aggLogItem) {
	var closes []*aggHandle
	var logs []aggLogItem
	if len(f.windows) >= a.opt.maxPerFile {
		// Лимит окон на файл (I2: ≤ maxPerFile): якорные и RA-окна — через
		// одну точку. Поезд на капе ПЕРЕСТРАИВАЕТСЯ (итерация 3): окно файла,
		// целиком позади курсора (а при отсутствии таких — старейшее
		// незапиненное), уступает место новому — последовательное чтение
		// любого объёма держит hit-поток, миссы не вечны.
		if !a.evictOwnWindowLocked(f, &logs) {
			return nil, closes, logs
		}
	}
	buf := a.takeBufLocked()
	for buf == nil {
		if !a.evictLRULocked(f, &closes, &logs) {
			return nil, closes, logs
		}
		buf = a.takeBufLocked()
	}
	w := &aggWindow{
		off:    off,
		size:   size,
		buf:    buf,
		busy:   make(chan struct{}, 1),
		seqEnd: -1,
	}
	f.windows = append(f.windows, w)
	a.opens.Add(1)
	return w, closes, logs
}

// evictOwnWindowLocked — перестройка поезда окон файла (итерация 3, под
// a.mu): файл на капе, джоба якорится за пределами спана — одно СВОЁ окно
// уступает место. Кандидаты: не dead и не запинено (refs==0 — живые
// владельцы busy/пина неприкосновенны, буфер у них); предпочтение — окну,
// ЦЕЛИКОМ позади курсора с минимальным off (голова поезда), фолбэк —
// старейшему незапиненному (jump-чтение: частично прочитанное окно тоже
// уступает — возврат читателя просто переанкорится/дочитается). Буфер — в
// free-list, хэндл файла жив (остальные окна его используют).
func (a *fetchAggregator) evictOwnWindowLocked(f *aggFile, logs *[]aggLogItem) bool {
	var victim *aggWindow
	var fallback *aggWindow
	for _, w := range f.windows {
		if w.dead || w.refs > 0 {
			continue
		}
		if fallback == nil || w.off < fallback.off {
			fallback = w
		}
		if w.off+w.size <= f.cursor && (victim == nil || w.off < victim.off) {
			victim = w
		}
	}
	if victim == nil {
		victim = fallback
	}
	if victim == nil {
		return false
	}
	victim.dead = true
	if victim.buf != nil {
		a.putBufLocked(victim.buf)
		victim.buf = nil
	}
	for i, w := range f.windows {
		if w == victim {
			f.windows = append(f.windows[:i], f.windows[i+1:]...)
			break
		}
	}
	*logs = append(*logs, aggLogItem{text: fetchAggEvictText(f.ino, aggEvictTrain, 1)})
	return true
}

// evictLRULocked — вытеснение LRU-файла без запиненных окон (под a.mu;
// exclude — файл, чьё окно создаётся: сам себя не кандидат — эвикция своего
// состояния осиротила бы создаваемое окно). При отсутствии кандидатов окно
// не создаётся (джоба монолитом). Окна мертвы, буферы незапиненных — в
// free-list (запиненных — за их владельцами), хэндл отложен к Close, фон
// остановлен отменой ctx.
func (a *fetchAggregator) evictLRULocked(exclude *aggFile, closes *[]*aggHandle, logs *[]aggLogItem) bool {
	var victim *aggFile
	for _, cand := range a.files {
		if cand == exclude || cand.busyWindows() > 0 {
			continue
		}
		if victim == nil || cand.lastUsed.Before(victim.lastUsed) {
			victim = cand
		}
	}
	if victim == nil {
		return false
	}
	delete(a.files, victim.key) // вытесненный файл уходит из реестра
	ino, windows, h := a.retireLocked(victim)
	if h != nil {
		*closes = append(*closes, h)
	}
	*logs = append(*logs, aggLogItem{text: fetchAggEvictText(ino, aggEvictReason, windows)})
	a.evictions.Add(1)
	return true
}

// retireLocked — вывод файла из оборота (под a.mu): dead, фон-ctx отменён,
// буферы — в free-list (запиненные отбрасываются — их пишет продлевающая
// джоба), хэндл отцеплён (Close — вызывающий, вне a.mu, D6). Возвращает ino,
// число окон для записи FETCH_AGG и отцеплённый хэндл (nil — не было).
func (a *fetchAggregator) retireLocked(f *aggFile) (uint64, int, *aggHandle) {
	f.dead = true
	if f.fillCancel != nil {
		f.fillCancel()
	}
	windows := len(f.windows)
	for _, w := range f.windows {
		w.dead = true
		// Буфер запиненного окна (refs>0) НЕ трогается: его читает/пишет
		// живой владелец (продлевающая джоба или фон-заполнение) после
		// Unlock — освобождение за ним (unpinWindow/releaseWindow, ровно
		// один раз по w.buf != nil). Иначе free-list выдал бы буфер новому
		// окну поверх идущего Pread (тихая порча) или владелец взял бы срез
		// по nil (panic).
		if w.refs > 0 || w.buf == nil {
			continue
		}
		a.putBufLocked(w.buf)
		w.buf = nil
	}
	// Ожидающие фронта просыпаются немедленно (dead → монолит), а не по
	// истечении бюджета ожидания.
	if f.fillProgress != nil {
		select {
		case f.fillProgress <- struct{}{}:
		default:
		}
	}
	f.windows = nil
	h := f.h
	f.h = nil // close — вызывающий вне a.mu (D6)
	return f.ino, windows, h
}

// resetFile — сброс состояния файла (design.md D7, спека «Границы и сброс»):
// окна и буферы освобождены, фон остановлен, хэндл закрыт; ожидание выхода
// фон-горутины (fillDone) — после Unlock, ограничено отменой fill-ctx.
func (a *fetchAggregator) resetFile(key int64, reason string) {
	a.mu.Lock()
	f, ok := a.files[key]
	if !ok {
		a.mu.Unlock()
		return
	}
	delete(a.files, key)
	ino, windows, h := a.retireLocked(f)
	done := f.fillDone
	a.mu.Unlock()
	if h != nil {
		h.close()
	}
	if done != nil {
		<-done // фон остановлен (I7): его Pread завершены до возврата
	}
	logFetchAgg(fetchAggResetText(ino, reason, windows))
}

// resetByIno — сброс по inode (change add-fetch-aggregator, D11): события
// изменения/удаления файла приходят с backend-inode; окна файла с прежним
// содержимым устаревают.
func (a *fetchAggregator) resetByIno(ino uint64) {
	a.resetIno(ino, aggResetFileChange)
}

// resetIno — сброс по inode с причиной записи FETCH_AGG (change
// fix-cfapi-readahead-stale-stream, design.md D5): все состояния файла с этим
// inode (обычно одно) сбрасываются через resetFile; для inode без состояния —
// no-op без записи.
func (a *fetchAggregator) resetIno(ino uint64, reason string) {
	a.mu.Lock()
	var keys []int64
	for k, f := range a.files {
		if f.ino == ino {
			keys = append(keys, k)
		}
	}
	a.mu.Unlock()
	for _, k := range keys {
		a.resetFile(k, reason)
	}
}

// resetAll — сброс всего состояния (shutdown, T3: после остановки воркеров):
// буферы отбрасываются, фон остановлен и дожидается, хэндлы закрыты.
func (a *fetchAggregator) resetAll() {
	type retired struct {
		f       *aggFile
		ino     uint64
		windows int
		done    chan struct{}
	}
	a.mu.Lock()
	a.closing = true
	var all []retired
	var handles []*aggHandle
	for k, f := range a.files {
		delete(a.files, k)
		ino, windows, h := a.retireLocked(f)
		if h != nil {
			handles = append(handles, h)
		}
		all = append(all, retired{f: f, ino: ino, windows: windows, done: f.fillDone})
	}
	a.mu.Unlock()
	for _, h := range handles {
		h.close()
	}
	for _, r := range all {
		if r.done != nil {
			<-r.done
		}
		logFetchAgg(fetchAggResetText(r.ino, aggResetShutdown, r.windows))
	}
}

// sweep — свип TTL неактивности + сводка счётчиков (design.md D1/D9):
// не чаще раза в sweepEvery; файлы без обслуженных джоб дольше ttl — сброс.
func (a *fetchAggregator) sweep() {
	now := time.Now()
	a.mu.Lock()
	if now.Sub(a.lastSweep) < a.opt.sweepEvery {
		a.mu.Unlock()
		return
	}
	a.lastSweep = now
	var handles []*aggHandle
	var resets []aggLogItem
	var doneChans []chan struct{}
	for k, f := range a.files {
		if now.Sub(f.lastUsed) <= a.opt.ttl {
			continue
		}
		delete(a.files, k)
		ino, windows, h := a.retireLocked(f)
		if h != nil {
			handles = append(handles, h)
		}
		if f.fillDone != nil {
			doneChans = append(doneChans, f.fillDone)
		}
		resets = append(resets, aggLogItem{text: fetchAggResetText(ino, aggResetTTL, windows)})
	}
	liveWindows, liveFiles := 0, len(a.files)
	for _, f := range a.files {
		liveWindows += len(f.windows)
	}
	st := a.snapshot()
	a.mu.Unlock()
	for _, h := range handles {
		h.close()
	}
	for _, done := range doneChans {
		<-done
	}
	emitAggLogs(resets)
	logFetchAgg(fetchAggSummaryText(st, liveWindows, liveFiles))
}

// closeHandles — закрытие хэндлов после Unlock (D6: Close не под a.mu).
func (a *fetchAggregator) closeHandles(handles []*aggHandle) {
	for _, h := range handles {
		h.close()
	}
}

// logFetchAgg — эмит FETCH_AGG (редкие события, design.md D9): Info — записи
// замеряемы на стенде без Debug-уровня; fill-error — Warn.
func logFetchAgg(text string) {
	logger.Infof("%s", text)
}
