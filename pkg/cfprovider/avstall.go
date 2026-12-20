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

// Детектор AV-stall (change fix-cfapi-av-scan-stall, design.md «Детектор
// AV-stall», «Итерация 2», «Итерация 3», «Итерация 4», «Итерация 5»,
// «Итерация 6»): распознавание неудовлетворённого требования платформы
// «весь файл» по данным фильтра — не зависит от антивируса (воспроизводится
// и при исключённом Defender). Событие — по одной из ТРЁХ основ (basis=):
// (A) пара джоб одного файла — FETCH_DATA «весь файл» (RequiredOffset == 0,
// RequiredLength == FileSize), успешный whole-file запрос, не explicit, вне
// сеанса явной гидратации; затем в течение AVScanPairWindow другая джоба
// того же файла отвергнута CfExecute с 0x8007018e без предшествовавшего
// CANCEL_FETCH_DATA; событие пары фиксирует не воркер FETCH, а цикл
// наблюдения — после проверки по пути из снимка монолита, что плейсхолдер
// файла на месте (итерация 6, D27 — то же правило «файл наблюдения на
// месте», что у основ B и C): удалённый, перемещённый или заменённый файл —
// пара снята без события; проверка не дала определённого ответа — пара ждёт
// следующего замера не дольше AVScanPairWindow от ответа монолита; снимок
// монолита без пути — событие без подтверждения; (B) нет посадки данных —
// после успешного монолитного ответа файл ставится под наблюдение посадки
// (цикл AVScanLandPoll замеряет OnDiskDataSize), и если за AVScanLandGrace
// ни роста посадки, ни успешной explicit-джобы того же файла — событие
// (не позднее AVScanLandGrace + AVScanLandPoll); событие — только по
// успешному замеру тика решения (итерация 4): отказ замера — не
// доказательство «посадки нет», а «пути нет» (файл удалён или перемещён)
// снимает наблюдение без события;
// (C) неудачная гидратация требования — FETCH_WHOLE_FILE … result=err того
// же файла при живом наблюдении, но только когда файл наблюдения на месте
// (итерация 5): свежая проверка пути снимка монолита (STANDARD-запрос с
// потолком stateQueryTimeout, вне мьютекса) — «пути нет» либо по пути другая
// запись — события нет, наблюдение снято (Debug-запись); проверка не дала
// определённого ответа — событие отложено за циклом наблюдения
// (Debug-запись). Отмена гидратации потребителем или другим процессом —
// не событие: чистый предикат avScanHydrateAborted по таблице
// avScanHydrateAbortCodes, Debug-запись. Событие по любой основе снимает
// все ожидания того же файла — половину пары (seen), наблюдение посадки
// (land) и ожидающую пару основы A (событие B или C снимает и её;
// инвариант I2) — одно требование платформы даёт не более одного события
// при любом порядке основ. Движок видит только диапазон запроса ядра
// и размер данных на диске (whole-file запросы приходят и от mmap-секций) —
// Warn-запись FETCH_AV_STALL говорит это прямо (basis=/note=).
//
// Наблюдение, не вмешательство (инвариант I1): точки встраивания —
// serveFetchJob строит avScanCandidateOf после lookup сеанса и вызывает
// noteAVScan после построения term; статус ответа, данные и бюджеты
// FETCH_DATA не меняются; замеры посадки и проверка наличия файла пары —
// только в цикле наблюдения (одна горутина на провайдера, вне пула FETCH
// и вне пути ответа). Эмиссия дедуплицирована (Warn и маркер — не чаще
// AVScanWarnInterval; инвариант I4), счётчики events/files учитывают каждое
// событие и пишутся в файл состояния <state-dir>/av-stall.txt (одна
// JSON-строка, tmp + rename) при старте serve (нули) и на каждом событии.
// Часы — p.clock (injectable, как markSelfEvent).
package cfprovider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// Константы детектора (design.md).
const (
	// AVScanMonolithFloor — минимальный логический размер файла, для которого
	// запрос «весь файл» учитывается (файлы меньше читаются целиком штатно).
	AVScanMonolithFloor int64 = 64 << 10
	// AVScanPairWindow — окно связи «целевой запрос отвечен → поздняя джоба
	// файла отвергнута фильтром».
	AVScanPairWindow = 10 * time.Minute
	// AVScanWarnInterval — минимальный интервал между Warn-записями и
	// маркерами (счётчики учитывают каждое событие).
	AVScanWarnInterval = 10 * time.Minute
	// AVScanWatchLimit — не более N файлов в реестре ожидания.
	AVScanWatchLimit = 4096
	// AVScanStateName — файл состояния в каталоге состояния.
	AVScanStateName = "av-stall.txt"
)

// Константы итерации 3 (design.md «Итерация 3», «Льготный период»).
const (
	// AVScanLandPoll — период замеров посадки циклом наблюдения.
	AVScanLandPoll = time.Second
	// AVScanLandGrace — льготный период: время без признаков прогресса
	// посадки, по истечении которого фиксируется основа «нет посадки».
	AVScanLandGrace = 30 * time.Second
	// AVScanLandMaxAge — потолок возраста одного наблюдения.
	AVScanLandMaxAge = 10 * time.Minute
	// AVScanLandWatchLimit — не более N файлов под наблюдением посадки.
	AVScanLandWatchLimit = 256
)

// Основы события — значение поля basis= записи FETCH_AV_STALL.
const (
	avScanBasisPair          = "whole-file-fetch-answered-then-request-timeout"
	avScanBasisNoLanding     = "whole-file-fetch-answered-no-landing"
	avScanBasisHydrateFailed = "whole-file-hydration-failed"
)

// avScanCandidate — факты одной завершённой джобы для классификатора
// (design.md; fsPath — локальный путь чтения размера, из индекса и localJoin,
// нужен только Warn-записи).
type avScanCandidate struct {
	fileID    uint64
	off, leng int64
	fileSize  int64 // -1 — размер неизвестен
	sizeKnown bool
	explicit  bool   // флаг CallbackFetchDataFlagExplicitHydration
	inSession bool   // джоба принадлежит сеансу явной гидратации
	fsPath    string // локальный путь файла (пуст — путь не раскрыт)
	status    cfapi.NTStatus
	hrFail    bool
	hresult   uint32
	cancelled bool // CANCEL_FETCH_DATA дошёл до джобы
}

// avScanSeen — запомненный успешный монолитный ответ файла (первая половина
// пары): момент ответа, длина монолитного запроса и снимок файла НА МОМЕНТ
// монолита (локальный путь и логический размер — инвариант I3: запись —
// единственный канал с путём файла, и Warn строится из этого снимка, а не из
// кандидата отвергнутой джобы: у ranged-джобы путь и размер не читаются —
// fsPath пуст, fileSize = -1).
type avScanSeen struct {
	at       time.Time
	length   int64
	fsPath   string
	fileSize int64
}

// avScanPair — пара основы A, ожидающая подтверждения (итерация 6, D27):
// классификатор распознал «монолит отвечен → джоба того же файла отвергнута
// фильтром без отмены», но событие ещё не зафиксировано: до учёта цикл
// наблюдения проверяет по пути из снимка монолита, что плейсхолдер этого
// файла на месте (то же правило, что у хука C — avScanClassifyFile).
type avScanPair struct {
	rec    avScanStallRecord // запись события: всё, кроме events/files — их заполняет учёт при эмиссии
	seenAt time.Time         // момент ответа монолита: срок жизни пары — AVScanPairWindow от него
	noted  bool              // Debug-запись «event deferred» по этой паре уже была
}

// avScanClass — классификация джобы классификатором (design.md).
type avScanClass int

const (
	avScanNone     avScanClass = iota // джоба вне паттерна
	avScanMonolith                    // успешный whole-file запрос, не explicit, вне сеанса
	avScanStall                       // после такого ответа поздняя джоба файла отвергнута
)

// avScanClassify — чистая функция: решение по джобе и моменту прошлого
// успешного целевого ответа того же файла (zero — его не было). Порядок
// проверок (design.md, честность детектора): отказ 0x8007018e без отмены при
// живом монолите в окне — stall; успешный whole-file запрос (не explicit,
// вне сеанса) — monolith. Инициатор не участвует (итерация 2): все колбэки
// приходят на подключение движка, гвард self сделал бы детектор инертным.
func avScanClassify(c avScanCandidate, seenAt, now time.Time) avScanClass {
	if c.hrFail && c.hresult == hresultCancelResponseRejected && !c.cancelled &&
		!seenAt.IsZero() && now.Sub(seenAt) <= AVScanPairWindow {
		return avScanStall
	}
	if c.sizeKnown && c.off == 0 && c.leng == c.fileSize && c.fileSize >= AVScanMonolithFloor &&
		!c.explicit && !c.inSession &&
		c.status == cfapi.StatusSuccess && !c.hrFail {
		return avScanMonolith
	}
	return avScanNone
}

// avScanHydrateAbortCodes — коды возврата операции гидратации (младшие 32
// бита HRESULT), означающие отмену потребителем или другим процессом, а не
// отказ гидратации (design.md «Отмена гидратации — не событие»). Формы:
// HRESULT_FROM_WIN32(code) = 0x80070000 | code; HRESULT_FROM_NT(status) =
// status | FACILITY_NT_BIT (0x10000000). Значения сверены с Windows SDK
// 10.0.26100.0; появление в замере (S11) кода вне таблицы — основание
// дополнить её (задача 10.4).
var avScanHydrateAbortCodes = map[uint32]bool{
	hresultCancelResponseRejected: true, // 0x8007018E — ERROR_CLOUD_FILE_REQUEST_CANCELED (398) ← STATUS_CLOUD_FILE_REQUEST_CANCELED
	0x80070189:                    true, // ERROR_CLOUD_FILE_REQUEST_ABORTED (393) ← STATUS_CLOUD_FILE_REQUEST_ABORTED
	0x800703E3:                    true, // ERROR_OPERATION_ABORTED (995) ← STATUS_CANCELLED
	0x800704D3:                    true, // ERROR_REQUEST_ABORTED (1235)
	0xD0000120:                    true, // HRESULT_FROM_NT(STATUS_CANCELLED 0xC0000120)
	0xD000CF16:                    true, // HRESULT_FROM_NT(STATUS_CLOUD_FILE_REQUEST_ABORTED 0xC000CF16)
	0xD000CF1B:                    true, // HRESULT_FROM_NT(STATUS_CLOUD_FILE_REQUEST_CANCELED 0xC000CF1B)
}

// avScanHResultOf — код HRESULT ошибки; 0 — в цепочке нет *cfapi.HRESULTError.
func avScanHResultOf(err error) uint32 {
	var hr *cfapi.HRESULTError
	if errors.As(err, &hr) {
		return uint32(hr.Code)
	}
	return 0
}

// avScanHydrateAborted — чистый предикат: ошибка Hydrate означает отмену
// потребителем или другим процессом, а не отказ гидратации (код найден в
// таблице avScanHydrateAbortCodes).
func avScanHydrateAborted(err error) bool {
	return avScanHydrateAbortCodes[avScanHResultOf(err)]
}

// avScanLand — наблюдение посадки одного файла (итерация 3): снимок монолита
// (путь и размер для записи), последний замер и момент последнего прогресса
// (ответ монолита, рост OnDiskDataSize, успешная explicit-джоба).
type avScanLand struct {
	seen         avScanSeen
	onDisk       int64     // последний замер; -1 — замера не было
	lastProgress time.Time // последний признак прогресса посадки
	failNoted    bool      // первый отказ замера иного рода уже записан в Debug (итерация 4)
}

// avScanLandSample — один замер посадки для классификатора.
type avScanLandSample struct {
	placeholder bool          // STANDARD-запрос отвечал и запись — плейсхолдер
	measured    bool          // OnDiskDataSize известен (placeholder == true)
	gone        bool          // пути файла нет (avScanPathGone) — снять без события (итерация 4)
	onDisk      int64         // замер
	sinceProg   time.Duration // с последнего признака прогресса
	age         time.Duration // с ответа монолита
}

// avScanLandClass — решение классификатора посадки по одному замеру.
type avScanLandClass int

const (
	avScanLandWait     avScanLandClass = iota // наблюдение продолжается
	avScanLandProgress                        // OnDiskDataSize растёт
	avScanLandDone                            // посадка завершена — снять без события
	avScanLandDrop                            // не плейсхолдер — снять без события
	avScanLandGone                            // файла по пути замера нет — снять без события (итерация 4)
	avScanLandExpired                         // возраст достиг AVScanLandMaxAge — снять без события
	avScanLandStall                           // прогресса нет дольше AVScanLandGrace при успешном замере — событие
)

// avScanLandClassify — решение по замеру; prevOnDisk < 0 — замер первый
// (роста судить не по чему). «Нет посадки» — отсутствие ПРОГРЕССА, а не
// «меньше размера»: гидратация крупного файла идёт минутами, и событие
// возникает только когда прогресса нет дольше AVScanLandGrace — и только по
// успешному замеру этого тика (итерация 4): отказ замера не доказывает
// «посадки нет», запись с устаревшим onDisk не выводится. Порядок проверок
// существенен: пути нет — снять (наблюдать нечего) прежде любых выводов по
// возрасту и льготе; завершённая посадка снимает наблюдение даже при истёкшей
// льготе; запись старше потолка снимается без события даже при отсутствии
// прогресса (design.md «Чистая функция классификации»).
func avScanLandClassify(size, prevOnDisk int64, s avScanLandSample) avScanLandClass {
	switch {
	case s.gone:
		return avScanLandGone
	case !s.placeholder:
		return avScanLandDrop
	case s.measured && s.onDisk >= size:
		return avScanLandDone
	case s.age >= AVScanLandMaxAge:
		return avScanLandExpired
	case s.measured && prevOnDisk >= 0 && s.onDisk > prevOnDisk:
		return avScanLandProgress
	case s.measured && s.sinceProg >= AVScanLandGrace:
		return avScanLandStall
	}
	return avScanLandWait
}

// avScanPathGone — чистый предикат: ошибка замера посадки означает «файла по
// пути нет» (удалён, перемещён, удалён родительский каталог). Коды приходят
// двумя формами (pkg/cfapi/identity.go, StandardInfoOfPath): os.Lstat —
// *fs.PathError с syscall.Errno; запросный хендл — fmt.Errorf("open …: %w") с
// syscall.Errno (cfapi.go, openPlaceholderQueryHandle). Обе разворачивает
// errors.Is: Errno.Is(fs.ErrNotExist) на Windows покрывает ERROR_FILE_NOT_FOUND
// и ERROR_PATH_NOT_FOUND; %w-цепочку второй формы разворачивает только
// errors.Is. Прочие неуспехи (access denied — в том числе delete pending,
// sharing violation, отказ CfGetPlaceholderInfo) — false: определённого
// ответа «файла нет» нет, наблюдение продолжает ждать замера.
func avScanPathGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

// avScanFileState — состояние файла наблюдения по пути снимка монолита
// (итерация 5): основа C фиксируется только при Present.
type avScanFileState int

const (
	avScanFilePresent  avScanFileState = iota // плейсхолдер этого FileID либо плейсхолдер без определённой идентичности
	avScanFileGone                            // пути нет (avScanPathGone) — файл удалён или перемещён
	avScanFileReplaced                        // по пути обычная запись либо плейсхолдер с иной FileIdentity
	avScanFileUnknown                         // проверка не дала определённого ответа
)

// avScanClassifyFile — чистая функция: состояние файла наблюдения по ответу
// STANDARD-запроса пути из снимка. Идентичность записи — inode (первые 8
// байт FileIdentity, InodeIdentity), FileID джоб — те же 8 байт (fileIDOf):
// плейсхолдер с иной ненулевой идентичностью — другая запись под тем же
// именем. Идентичность не определена (нет или короче 8 байт — плейсхолдер
// вне договорённости движка, или ответ без структуры) — льготно Present:
// событие по файлу, который не доказано исчез, честнее молчания. Ошибка
// иного рода (отказ доступа, в том числе delete pending, занятость, отказ
// CfGetPlaceholderInfo, истечение потолка замера) — Unknown: определённого
// ответа нет.
func avScanClassifyFile(info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error, fileID uint64) avScanFileState {
	identity := uint64(0)
	if info != nil {
		identity = info.InodeIdentity()
	}
	switch {
	case err != nil && avScanPathGone(err):
		return avScanFileGone
	case err != nil:
		return avScanFileUnknown
	case !isPlaceholder:
		return avScanFileReplaced
	case identity != 0 && identity != fileID:
		return avScanFileReplaced
	}
	return avScanFilePresent
}

// avScanMeasureOf — замер посадки с потолком времени (итерация 5, D24).
// STANDARD-запрос по записи в pending-delete (rm пользователя в полёте до
// ACK_DELETE движка) блокируется в CreateFile (ingest.go stateQueryTimeout,
// U19): зависший замер не должен держать цикл наблюдения (одна горутина на
// все наблюдения) и исполнителя гидратации. Потолок — p.stateQueryTimeout;
// по истечении — errStateQueryTimeout: для тика это «замер иного рода»
// (Wait и Debug-запись measure failed), для хука C — avScanFileUnknown
// (событие отложено). Поздний результат теряется: канал с буфером 1 —
// горутина запроса завершается сама при ближайшем возврате из syscall.
func (p *Provider) avScanMeasureOf(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	timeout := p.stateQueryTimeout
	if timeout <= 0 {
		timeout = stateQueryTimeout
	}
	type measure struct {
		info          *cfapi.CFPlaceholderStandardInfo
		isPlaceholder bool
		err           error
	}
	ch := make(chan measure, 1)
	go func() {
		info, isPlaceholder, err := p.store.StandardInfoOf(path)
		ch <- measure{info: info, isPlaceholder: isPlaceholder, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case m := <-ch:
		return m.info, m.isPlaceholder, m.err
	case <-timer.C:
		return nil, false, errStateQueryTimeout
	}
}

// avScanState — снимок счётчиков детектора для файла состояния (одна
// JSON-строка; times — RFC3339, UTC, до секунд).
type avScanState struct {
	Events int64     `json:"events"`
	Files  int       `json:"files"`
	First  time.Time `json:"first"`
	Last   time.Time `json:"last"`
}

// avScanWatch — состояние детектора (design.md noteAVScan): реестр
// ожидания монолитов (вытеснение старше окна, потолок AVScanWatchLimit),
// счётчики событий/файлов, моменты first/last, дедупликация эмиссии и путь
// файла состояния. Поля счётчиков и реестра — под mu (fetch-воркеры через
// noteAVScan и Start через reset); запись файла состояния — дополнительно
// под stateMu: параллельные события пишут один tmp-файл, без очереди записи
// переезжают друг друга (ложные Warn «rename av-stall state» и отставание
// счётчика в файле). Порядок захвата один — stateMu → mu, обратного нет.
type avScanWatch struct {
	mu        sync.Mutex
	stateMu   sync.Mutex
	seen      map[uint64]avScanSeen
	land      map[uint64]*avScanLand // файлы под наблюдением посадки (итерация 3)
	pair      map[uint64]*avScanPair // пары основы A, ожидающие подтверждения (итерация 6)
	landStop  chan struct{}          // остановка цикла наблюдения; nil — цикл не запущен
	landHalt  bool                   // остановлено stopLanding: постановки наблюдения запрещены до reset (Start)
	events    int64
	files     map[uint64]bool
	first     time.Time
	last      time.Time
	lastWarn  time.Time
	stateFile string
	applied   uint64 // завершённые тики наблюдения (под mu; растёт последним, после применения, Debug-записей и эмиссии) — ждут тесты: с потолком D24 замер идёт в горутине
}

func newAVScanWatch() *avScanWatch {
	return &avScanWatch{
		seen:  make(map[uint64]avScanSeen),
		land:  make(map[uint64]*avScanLand),
		pair:  make(map[uint64]*avScanPair),
		files: make(map[uint64]bool),
	}
}

// WithAVScanStateFile подключает файл состояния детектора AV-stall (change
// fix-cfapi-av-scan-stall; serve: filepath.Join(stateDir, AVScanStateName),
// по образцу WithNeedsResizeFile). Пустой путь — no-op (режим без каталога
// состояния): счётчики живут в памяти процесса. Опции — до Start.
func (p *Provider) WithAVScanStateFile(path string) *Provider {
	if path == "" {
		return p
	}
	p.avScan.stateFile = path
	return p
}

// avScanCandidateOf — сбор фактов джобы до обслуживания (design.md: после
// lookup сеанса): флаг explicit, сеанс явной гидратации. БЕЗ I/O: чтение
// пути и размера файла (p.idx.Path + p.store.StatOf — os.Lstat, без
// data-доступа) вынесено в avScanProbeSize и выполняется ПОСЛЕ ответа
// фильтру (инвариант I1 — наблюдение не задерживает обслуживание).
func (p *Provider) avScanCandidateOf(job *cfapi.FetchDataJob, inSession bool) avScanCandidate {
	return avScanCandidate{
		fileID:    job.FileID,
		off:       job.RequiredOffset,
		leng:      job.RequiredLength,
		fileSize:  -1,
		explicit:  job.Flags&cfapi.CallbackFetchDataFlagExplicitHydration != 0,
		inSession: inSession,
	}
}

// avScanProbeSize — дополнение кандидата снимком файла: локальный путь из
// индекса p.idx.Path и логический размер p.store.StatOf (os.Lstat, без
// data-доступа) — только для джоб монолитной формы без исключающих
// признаков (RequiredOffset == 0, RequiredLength >= AVScanMonolithFloor,
// не explicit, вне сеанса): их классификация зависит от размера, остальные
// классифицируются без него (как ranged-джобы прежде). Раннего выхода по
// инициатору нет (итерация 2): иначе для monolith-кандидата на подключении
// движка не читаются путь и размер и первая половина пары не
// классифицируется. Вызывается ПОСЛЕ ответа фильтру (ревью итерации 2,
// п. 5: os.Lstat не в окне первого байта). Ошибка чтения размера/пути —
// размер неизвестен (классификация честно не узнаёт монолит).
func (p *Provider) avScanProbeSize(av *avScanCandidate) {
	if p.idx == nil || p.store == nil || av.sizeKnown ||
		av.explicit || av.inSession ||
		av.off != 0 || av.leng < AVScanMonolithFloor {
		return
	}
	rel, ok := p.idx.Path(av.fileID)
	if !ok {
		return
	}
	av.fsPath = localJoin(p.root, rel)
	if size, _, _, err := p.store.StatOf(av.fsPath); err == nil {
		av.fileSize = size
		av.sizeKnown = true
	}
}

// noteAVScan — точка наблюдения serveFetchJob (design.md: после построения
// term, рядом с logFetchJob): классификация и учёт под мьютексом детектора;
// эмиссия (Warn + маркер) и запись файла состояния — после снятия мьютекса
// по снимку. После stopLanding (landHalt до reset() при следующем Start) —
// ранний выход: детектор не фиксирует ничего. На возвращаемое значение
// serveFetchJob и статус ответа не влияет (инвариант I1).
func (p *Provider) noteAVScan(av avScanCandidate) {
	w := p.avScan
	if w == nil || av.fileID == 0 {
		return
	}
	// Снимок файла — после ответа фильтру (avScanProbeSize; ревью итерации
	// 2, п. 5), до захвата мьютекса детектора: I/O вне critical section.
	p.avScanProbeSize(&av)
	// Отметка «отмена удержана» (change fix-cfapi-avstall-reject-after-hold,
	// design.md D3): чтение вне мьютекса детектора — вложения mu → wholeFileMu
	// нет (инвариант J5). Только для джоб формы второй половины пары.
	var heldFor time.Duration
	cancelHeld := false
	if av.hrFail && av.hresult == hresultCancelResponseRejected && !av.cancelled {
		heldFor, cancelHeld = p.wholeFileCancelHeldLive(av.fileID)
	}
	w.mu.Lock()
	// Ранний выход по останову (ревью итерации 3): landHalt держится до
	// reset() при следующем Start — детектор не фиксирует ничего ни по
	// одной основе, до любой записи в seen/land/pair и учёта. Основы B и C
	// и подтверждение пары A (итерация 6) завязаны на цикл наблюдения, и
	// постановки после останова запрещены: без этого выхода поздняя пара
	// (монолит + отвергнутая джоба) воркеров, дорабатывающих in-flight
	// джобы после Stop, ставила бы пару и перезапускала цикл с p.wg.Add —
	// awaitWorkers ждал бы горутину весь stopWait (ложный Warn о срыве
	// потолка), а подтверждение шло бы уже после останова serve.
	if w.landHalt {
		w.mu.Unlock()
		return
	}
	now := p.clock.Now()
	var seenAt time.Time
	seen := avScanSeen{fileSize: -1}
	if s, ok := w.seen[av.fileID]; ok {
		seenAt = s.at
		seen = s
	}
	switch avScanClassify(av, seenAt, now) {
	case avScanMonolith:
		// Первая половина пары + постановка наблюдения посадки (итерация 3):
		// повторный монолит того же файла — новое требование платформы,
		// запись и наблюдение заменяются (design.md «Состояние»).
		w.evictSeen(now)
		s := avScanSeen{at: now, length: av.leng, fsPath: av.fsPath, fileSize: av.fileSize}
		w.seen[av.fileID] = s
		if w.watchAVScanLandingLocked(av.fileID, s, now) {
			p.ensureAVScanLandLoopLocked()
		}
		w.mu.Unlock()
	case avScanStall:
		// Основа A: после успешного монолита отвергнута джоба того же
		// файла. Одно требование — одно событие (инвариант I2): ожидания
		// того же файла сняты до учёта — первая половина пары израсходована,
		// наблюдение посадки снято (решение по требованию — за парой).
		// on_disk=-1 — у пары замеров посадки нет (design.md «Формат
		// записи»).
		// Итерация 6, D27: событие фиксирует не воркер FETCH, а цикл
		// наблюдения — после проверки, что файл снимка на месте (S12p-2:
		// файл удалён, а явные джобы задачи «весь файл» платформа отвергла
		// тем же кодом — без CANCEL_FETCH_DATA). Проверка —
		// STANDARD-запрос, поэтому только в тике, не здесь (инвариант I1).
		// Исключение (change fix-cfapi-avstall-reject-after-hold): при живой
		// отметке «отмена удержана» отвергнутая джоба — повторный запрос
		// платформы, а не вторая половина пары, — подавляется до учёта.
		if cancelHeld {
			// Повторный запрос после удержанной отмены (design.md D3): ответ
			// отвергнут платформой из-за разрыва transferKey после ответа
			// удержанной джобе, а не таймаутом запроса. Пара снята без события —
			// до учёта, до снятия seen/land и до постановки в реестр
			// подтверждения: ожидания требования прежние.
			w.mu.Unlock()
			logger.Debugf("%s", avScanPairHeldSuppressedText(av.fileID, av.off, av.leng, heldFor))
			return
		}
		elapsed := now.Sub(seenAt)
		delete(w.seen, av.fileID)
		delete(w.land, av.fileID)
		// Warn строится из снимка монолита (ревью итерации 2, п. 1;
		// инвариант I3: путь файла — только в записи).
		rec := avScanStallRecord{fileID: av.fileID, fsPath: seen.fsPath, size: seen.fileSize,
			monolithLen: seen.length, timeoutOff: av.off, timeoutLen: av.leng, onDisk: -1,
			elapsed: elapsed, basis: avScanBasisPair, note: avScanNotePair, root: p.root}
		if seen.fsPath == "" {
			// Снимка пути нет — подтвердить нечего: событие без проверки
			// (файл не доказано исчез — честнее события, чем молчания, D22).
			// Инвариант I2 и здесь полный: ожидающая пара того же FileID
			// (от монолита с путём, заменённого этим) снята — тик её не
			// подтвердит вторым событием.
			delete(w.pair, av.fileID)
			state, emit := w.accountStallLocked(av.fileID, now)
			rec.events, rec.files = state.Events, state.Files
			w.mu.Unlock()
			p.emitAVScanStall(rec, emit)
			return
		}
		// Повторная пара того же FileID до подтверждения заменяет ожидающую
		// (новое требование — новая пара).
		w.pair[av.fileID] = &avScanPair{rec: rec, seenAt: seenAt}
		p.ensureAVScanLandLoopLocked() // цикл мог выйти: наблюдение снято тиком до джобы
		w.mu.Unlock()
	default:
		// Итерация 3: успешная explicit-джоба файла под наблюдением —
		// признак прогресса посадки (гидратация требования идёт: задача
		// V2, clouddrive hydrate, pin — design.md «Основы события»).
		if av.explicit && av.status == cfapi.StatusSuccess && !av.hrFail {
			if l, ok := w.land[av.fileID]; ok {
				l.lastProgress = now
			}
		}
		w.mu.Unlock()
	}
}

// watchAVScanLandingLocked — постановка наблюдения посадки (под mu; design.md
// «Состояние», правила реестра land): только монолит с раскрытым путём и
// размером не ниже AVScanMonolithFloor; повторный монолит того же файла
// заменяет запись (новое требование — новое наблюдение, onDisk = -1); при
// потолке AVScanLandWatchLimit новое наблюдение не ставится (файл сверх
// потолка остаётся только на парной основе; вытеснения нет). После
// stopLanding (landHalt) — false: поздний монолит воркера, дорабатывающего
// in-flight джобу, не запускает цикл заново. true — запись поставлена:
// вызывающая сторона запускает цикл наблюдения.
func (w *avScanWatch) watchAVScanLandingLocked(fileID uint64, s avScanSeen, now time.Time) bool {
	if w.landHalt {
		return false
	}
	if s.fsPath == "" || s.fileSize < AVScanMonolithFloor {
		return false
	}
	if _, ok := w.land[fileID]; !ok && len(w.land) >= AVScanLandWatchLimit {
		return false
	}
	w.land[fileID] = &avScanLand{seen: s, onDisk: -1, lastProgress: now}
	return true
}

// accountStallLocked — учёт события под mu: счётчики events/files, моменты
// first/last, дедупликация эмиссии по AVScanWarnInterval (тело прежней ветки
// avScanStall; общее для всех основ итерации 3). emit — выводить Warn и
// маркер.
func (w *avScanWatch) accountStallLocked(fileID uint64, now time.Time) (avScanState, bool) {
	w.events++
	w.files[fileID] = true
	w.last = now
	if w.first.IsZero() {
		w.first = now
	}
	emit := w.lastWarn.IsZero() || now.Sub(w.lastWarn) >= AVScanWarnInterval
	if emit {
		w.lastWarn = now
	}
	return avScanSnapshotLocked(w), emit
}

// emitAVScanStall — эмиссия события вне mu: запись файла состояния под
// stateMu (ревью итерации 2, п. 3: параллельные события и старт serve пишут
// один tmp-файл; порядок захвата stateMu → mu — единственный), при emit —
// Warn FETCH_AV_STALL и маркер [progress] av-stall:.
func (p *Provider) emitAVScanStall(rec avScanStallRecord, emit bool) {
	w := p.avScan
	w.stateMu.Lock()
	w.mu.Lock()
	state := avScanSnapshotLocked(w)
	w.mu.Unlock()
	err := writeAVScanStateFile(w.stateFile, state)
	w.stateMu.Unlock()
	if err != nil {
		logger.Warnf("av-stall state file %s: %v", w.stateFile, err)
	}
	if emit {
		logger.Warnf("%s", avScanStallText(rec))
		logger.Info(formatAVScanMarker(state.Events, state.Files, state.Last.Unix()))
	}
}

// ensureAVScanLandLoopLocked — запуск цикла наблюдения при первой постановке
// (под mu; не запущен — landStop == nil). Одна горутина на провайдера,
// числится в p.wg (design.md «Состояние», D12).
func (p *Provider) ensureAVScanLandLoopLocked() {
	if p.avScan.landStop != nil {
		return
	}
	stop := make(chan struct{})
	p.avScan.landStop = stop
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.avScanLandLoop(stop)
	}()
}

// avScanLandLoop — единственная горутина наблюдения на провайдера, вне пула
// FETCH. Часы — p.clock (ingestClock, injectable): тик каждые AVScanLandPoll;
// пустой реестр — цикл выходит (до следующей постановки, landStop сбрасывает
// тик).
func (p *Provider) avScanLandLoop(stop <-chan struct{}) {
	timer := p.clock.NewTimer(AVScanLandPoll)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-timer.Fired():
		}
		if !p.avScanLandTick(stop) {
			return // реестр пуст — до следующей постановки
		}
		timer.Reset(AVScanLandPoll)
	}
}

// avScanLandTick — один проход реестра: снимок под mu, I/O (StandardInfoOf
// через avScanMeasureOf — с потолком stateQueryTimeout, итерация 5, D24)
// вне мьютекса и вне пути ответа FETCH (инвариант I1), применение под mu со
// свежим снимком времени и прогресса (замеры могут идти долго; успешная
// explicit-джоба, пришедшая во время замеров, продлевает льготу —
// классификация по снятому ДО замеров sinceProg дала бы ложное событие B у
// границы AVScanLandGrace) и с проверкой, что запись не снята и не заменена
// повторным монолитом во время замера. Отказ замера — не прогресс и не
// доказательство «посадки нет»: основа B — только по успешному замеру тика
// решения (итерация 4, D18); «пути нет» (avScanPathGone) снимает наблюдение
// без события (D17), по пути плейсхолдер с иной FileIdentity — тоже
// (итерация 5, D22, Debug «file replaced»), первая на наблюдение запись
// отказа иного рода — Debug (D19). Пары основы A (итерация 6, D27/D30) идут
// тем же порядком после посадки: снимок пар под тем же захватом mu, замеры
// после замеров посадки с той же проверкой останова между ними (D25),
// применение после применения посадки с повторной проверкой записи;
// подтверждённая пара и событие B снимают все ожидания того же файла —
// seen, land и ожидающую пару (инвариант I2).
// Останов (stop) между замерами — выход без применения: Stop не ждёт
// зависших замеров. false — оба реестра пусты (цикл завершается, landStop
// сбрасывается).
func (p *Provider) avScanLandTick(stop <-chan struct{}) bool {
	w := p.avScan
	w.mu.Lock()
	if len(w.land) == 0 && len(w.pair) == 0 { // итерация 6: цикл жив, пока есть пара без подтверждения
		if w.landStop == stop {
			w.landStop = nil
		}
		w.mu.Unlock()
		return false
	}
	type probe struct {
		id         uint64
		ptr        *avScanLand
		fsPath     string
		size       int64
		prevOnDisk int64
		err        error // ошибка StandardInfoOf; avScanPathGone(err) — файла по пути нет (итерация 4)
		replaced   bool  // по пути плейсхолдер с иной FileIdentity (итерация 5, D22)
		sample     avScanLandSample
	}
	now := p.clock.Now()
	probes := make([]probe, 0, len(w.land))
	for id, l := range w.land {
		pr := probe{id: id, ptr: l, fsPath: l.seen.fsPath, size: l.seen.fileSize, prevOnDisk: l.onDisk}
		pr.sample.placeholder = true
		pr.sample.sinceProg = now.Sub(l.lastProgress)
		pr.sample.age = now.Sub(l.seen.at)
		probes = append(probes, pr)
	}
	// Снимок пар основы A — под тем же захватом mu (итерация 6, D30); путь
	// проверки — из записи события пары (инвариант I3).
	type pairProbe struct {
		id            uint64
		ptr           *avScanPair
		fsPath        string
		info          *cfapi.CFPlaceholderStandardInfo
		isPlaceholder bool
		err           error
	}
	pairs := make([]pairProbe, 0, len(w.pair))
	for id, pr := range w.pair {
		pairs = append(pairs, pairProbe{id: id, ptr: pr, fsPath: pr.rec.fsPath})
	}
	w.mu.Unlock()
	for i := range probes {
		// Останов между замерами (Provider.Stop): остальные замеры
		// пропускаются (замер, уже ушедший в syscall на момент останова,
		// всё равно ждётся до stateQueryTimeout); применять тик не нужно
		// (stopLanding очистил реестр), цикл завершается по stop.
		select {
		case <-stop:
			return true
		default:
		}
		pr := &probes[i]
		info, isPlaceholder, err := p.avScanMeasureOf(pr.fsPath) // с потолком (D24)
		if err != nil {
			pr.err = err
			if avScanPathGone(err) {
				pr.sample.gone = true // файла по пути нет: снятие — в применении тика, под mu, после проверки записи
			}
			continue // замера нет: placeholder=true, measured=false — не прогресс и не доказательство (Stall требует measured)
		}
		if isPlaceholder && avScanClassifyFile(info, isPlaceholder, nil, pr.id) == avScanFileReplaced {
			// По пути — плейсхолдер с иной FileIdentity: наблюдать нечего (D22);
			// снятие — в применении тика, под mu, после проверки записи.
			pr.replaced = true
			pr.sample.gone = true
			continue
		}
		pr.sample.placeholder = isPlaceholder
		pr.sample.measured = isPlaceholder
		if isPlaceholder && info != nil {
			pr.sample.onDisk = info.OnDiskDataSize // не плейсхолдер — размер не читается
		}
	}
	// Пары основы A — после посадки: тот же потолок (D24) и та же проверка
	// останова между замерами (D25); avScanMeasureOf остаётся единственным
	// вызовом STANDARD-запроса в файле, вне мьютекса и вне пула FETCH
	// (инвариант I1).
	for i := range pairs {
		select {
		case <-stop:
			return true
		default:
		}
		pp := &pairs[i]
		pp.info, pp.isPlaceholder, pp.err = p.avScanMeasureOf(pp.fsPath)
	}
	w.mu.Lock()
	now = p.clock.Now() // свежий снимок времени: замеры за пределами мьютекса могли идти долго
	var emissions []avScanEmission
	var dropped, replaced, failed []*probe                                 // Debug-записи снятия и первого отказа замера — после снятия mu
	var pairGone, pairReplaced, pairDeferred, pairUnconfirmed []*pairProbe // подавления и отложения пар — после снятия mu (итерация 6)
	for i := range probes {
		pr := &probes[i]
		l, ok := w.land[pr.id]
		if !ok || l != pr.ptr {
			continue // снято (событие/Stop/reset) или заменено (повторный монолит) во время замера
		}
		if pr.sample.measured {
			l.onDisk = pr.sample.onDisk // последний замер — в запись события (on_disk=)
		}
		if pr.err != nil && !pr.sample.gone && !l.failNoted {
			// Первая на наблюдение Debug-запись отказа замера иного рода:
			// событие по нему не встаёт (Stall требует measured) — ветка не тихая.
			l.failNoted = true
			failed = append(failed, pr)
		}
		// Свежий снимок прогресса: lastProgress мог быть продлён
		// успешной explicit-джобой (noteAVScan) во время замеров.
		pr.sample.sinceProg = now.Sub(l.lastProgress)
		switch avScanLandClassify(pr.size, pr.prevOnDisk, pr.sample) {
		case avScanLandWait:
		case avScanLandProgress:
			l.lastProgress = now
		case avScanLandGone:
			// Файл удалён или перемещён во время наблюдения (итерация 4, D17),
			// либо по пути теперь плейсхолдер с иной FileIdentity (итерация 5,
			// D22): наблюдать нечего — снять без события, счётчики не меняются
			// (I2). seen не трогается — как у Done/Drop/Expired: парная основа
			// того же FileID доживает окно AVScanPairWindow.
			delete(w.land, pr.id)
			if pr.replaced {
				replaced = append(replaced, pr)
			} else {
				dropped = append(dropped, pr)
			}
		case avScanLandDone, avScanLandDrop, avScanLandExpired:
			delete(w.land, pr.id)
		case avScanLandStall:
			// Основа B (design.md «Основы события»): замер этого тика успешен,
			// прогресса нет дольше льготы. Одно требование — одно событие (I2) —
			// ожидания того же файла сняты до учёта, включая ожидающую пару
			// основы A (повторный монолит до её подтверждения): событие по
			// любой основе снимает все ожидания того же FileID.
			rec := avScanStallRecord{fileID: pr.id, fsPath: l.seen.fsPath, size: l.seen.fileSize,
				monolithLen: l.seen.length, timeoutOff: -1, timeoutLen: -1, onDisk: l.onDisk,
				elapsed: now.Sub(l.seen.at), basis: avScanBasisNoLanding, note: avScanNoteNoLanding, root: p.root}
			delete(w.land, pr.id)
			delete(w.seen, pr.id)
			delete(w.pair, pr.id)
			state, emit := w.accountStallLocked(pr.id, now)
			rec.events, rec.files = state.Events, state.Files
			emissions = append(emissions, avScanEmission{rec: rec, emit: emit})
		}
	}
	// Пары основы A — после применения посадки (итерация 6, D30): с
	// повторной проверкой, что пара не снята (Stop/reset) и не заменена
	// повторной парой во время замера.
	for i := range pairs {
		pp := &pairs[i]
		pr, ok := w.pair[pp.id]
		if !ok || pr != pp.ptr {
			continue // снято (Stop/reset) или заменено повторной парой во время замера
		}
		fileState := avScanClassifyFile(pp.info, pp.isPlaceholder, pp.err, pp.id)
		switch fileState {
		case avScanFilePresent:
			// Файл наблюдения на месте — основа A фиксируется. Одно
			// требование — одно событие (I2): ожидания того же файла сняты
			// классификацией пары; подтверждение снимает и те, что
			// поставлены повторным монолитом до подтверждения.
			delete(w.pair, pp.id)
			delete(w.seen, pp.id)
			delete(w.land, pp.id)
			state, emit := w.accountStallLocked(pp.id, now)
			pr.rec.events, pr.rec.files = state.Events, state.Files
			emissions = append(emissions, avScanEmission{rec: pr.rec, emit: emit})
		case avScanFileGone, avScanFileReplaced:
			// Файл удалён, перемещён или заменён другой записью: событие по
			// нему ничего не говорит пользователю — снять без события (I2).
			delete(w.pair, pp.id)
			if fileState == avScanFileGone {
				pairGone = append(pairGone, pp)
			} else {
				pairReplaced = append(pairReplaced, pp)
			}
		case avScanFileUnknown:
			// Проверка не дала определённого ответа (отказ доступа, потолок):
			// пара ждёт следующего тика — не дольше окна пары (D29).
			if now.Sub(pr.seenAt) > AVScanPairWindow {
				delete(w.pair, pp.id)
				pairUnconfirmed = append(pairUnconfirmed, pp)
			} else if !pr.noted {
				pr.noted = true
				pairDeferred = append(pairDeferred, pp)
			}
		}
	}
	w.mu.Unlock()
	for _, pr := range dropped {
		logger.Debugf("av-stall: landing watch dropped, file gone fileID=%d err=%v", pr.id, pr.err)
	}
	for _, pr := range replaced {
		logger.Debugf("av-stall: landing watch dropped, file replaced fileID=%d", pr.id)
	}
	for _, pr := range failed {
		logger.Debugf("av-stall: landing watch measure failed fileID=%d err=%v", pr.id, pr.err)
	}
	// Записи пар основы A (итерация 6): подавление по исчезновению/замене,
	// отложенная проверка — одна на пару, снятие по истечении окна пары
	// (D29). Без имени FETCH_AV_STALL и префикса маркера [progress] — их
	// ищут гейты стенда.
	for _, pp := range pairGone {
		logger.Debugf("av-stall: request timeout pair, event suppressed fileID=%d reason=path-gone timeout_off=%d timeout_len=%d err=%v",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen, pp.err)
	}
	for _, pp := range pairReplaced {
		logger.Debugf("av-stall: request timeout pair, event suppressed fileID=%d reason=file-replaced timeout_off=%d timeout_len=%d",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen)
	}
	for _, pp := range pairDeferred {
		logger.Debugf("av-stall: request timeout pair, event deferred fileID=%d timeout_off=%d timeout_len=%d err=%v",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen, pp.err)
	}
	for _, pp := range pairUnconfirmed {
		logger.Debugf("av-stall: request timeout pair, event dropped fileID=%d reason=unconfirmed timeout_off=%d timeout_len=%d err=%v",
			pp.id, pp.ptr.rec.timeoutOff, pp.ptr.rec.timeoutLen, pp.err)
	}
	for _, e := range emissions {
		p.emitAVScanStall(e.rec, e.emit) // Warn + маркер — только при emit
	}
	// Тик завершён целиком: применение под mu, Debug-записи и эмиссия — счётчик
	// растёт последним (тесты ждут его, а не момента «замер дошёл до store»).
	w.mu.Lock()
	w.applied++
	w.mu.Unlock()
	return true // реестр мог опустеть — цикл проверит это под mu на следующем тике
}

// stopLanding — остановка цикла наблюдения (Provider.Stop, до awaitWorkers):
// события больше не фиксируются. Останов держится до reset() при следующем
// Start: поздние монолиты воркеров, дорабатывающих in-flight джобы после
// закрытия stop (noteAVScan после ответа), не перезапускают цикл с
// p.wg.Add — иначе awaitWorkers ждёт такой горутине канал весь stopWait
// (ложный Warn о срыве потолка), а цикл утекает до AVScanLandMaxAge с
// событиями и записью файла состояния после останова. Очистка реестров
// seen/land/pair закрывает и поздние эмиссии, и подтверждение пары после
// останова: применение тика видит снятые записи (основа B после стопа
// невозможна), хук C не находит наблюдения, а ранний выход noteAVScan по
// landHalt закрывает основу A — поздняя пара (монолит + отвергнутая
// джоба) после останова не ставится и не подтверждается.
func (w *avScanWatch) stopLanding() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.landStop != nil {
		close(w.landStop)
		w.landStop = nil
	}
	w.landHalt = true
	w.seen = make(map[uint64]avScanSeen)
	w.land = make(map[uint64]*avScanLand)
	w.pair = make(map[uint64]*avScanPair)
}

// noteAVScanHydrateFailed — основа C (итерация 3, 5): FETCH_WHOLE_FILE …
// result=err при живом наблюдении — событие сразу, не дожидаясь льготного
// периода, но только если файл наблюдения на месте: проверка пути снимка
// (D20, D22) вне мьютекса и с потолком (D24); файл исчез или заменён — без
// события, наблюдение снято; проверка не дала ответа — без события, решение
// за циклом наблюдения (D21). Отмена гидратации (avScanHydrateAborted) и
// отсутствие наблюдения — без события (design.md «Точки встраивания», D16).
func (p *Provider) noteAVScanHydrateFailed(fileID uint64, err error) {
	w := p.avScan
	if w == nil || fileID == 0 {
		return
	}
	w.mu.Lock()
	l, ok := w.land[fileID]
	if !ok {
		w.mu.Unlock()
		return
	}
	if avScanHydrateAborted(err) {
		// Отмена потребителя — как в итерации 3: путь не проверяется, seen и
		// land снимаются, Debug-запись отмены прежняя.
		delete(w.land, fileID)
		delete(w.seen, fileID)
		w.mu.Unlock()
		logger.Debugf("av-stall: whole-file hydration canceled, event suppressed fileID=%d hresult=%#x", fileID, avScanHResultOf(err))
		return
	}
	fsPath, ptr := l.seen.fsPath, l
	w.mu.Unlock()

	// Проверка файла наблюдения — вне мьютекса и вне пути ответа FETCH (I1),
	// с потолком; путь — только из снимка монолита (I3).
	info, isPlaceholder, probeErr := p.avScanMeasureOf(fsPath)
	fileState := avScanClassifyFile(info, isPlaceholder, probeErr, fileID)
	hresult := avScanHResultOf(err)

	w.mu.Lock()
	// Повторная проверка записи: за время проверки наблюдение могло быть снято
	// (тик, Stop, reset) или заменено повторным монолитом — вердикт по старому
	// снимку его не трогает (как в применении тика).
	if l, ok = w.land[fileID]; !ok || l != ptr {
		w.mu.Unlock()
		return
	}
	switch fileState {
	case avScanFileGone, avScanFileReplaced:
		// Файл удалён, перемещён или заменён другой записью: событие по нему
		// ничего не говорит пользователю — снять без события (I2); seen не
		// трогать (D17: парная основа доживает окно AVScanPairWindow).
		delete(w.land, fileID)
		w.mu.Unlock()
		if fileState == avScanFileGone {
			logger.Debugf("av-stall: whole-file hydration failed, event suppressed fileID=%d reason=path-gone hresult=%#x err=%v", fileID, hresult, probeErr)
		} else {
			logger.Debugf("av-stall: whole-file hydration failed, event suppressed fileID=%d reason=file-replaced hresult=%#x", fileID, hresult)
		}
		return
	case avScanFileUnknown:
		// Проверка не дала определённого ответа: события сразу нет, наблюдение
		// живёт — решение за циклом (D21).
		w.mu.Unlock()
		logger.Debugf("av-stall: whole-file hydration failed, event deferred fileID=%d hresult=%#x err=%v", fileID, hresult, probeErr)
		return
	}
	now := p.clock.Now()
	rec := avScanStallRecord{fileID: fileID, fsPath: l.seen.fsPath, size: l.seen.fileSize,
		monolithLen: l.seen.length, timeoutOff: -1, timeoutLen: -1, onDisk: l.onDisk,
		elapsed: now.Sub(l.seen.at), basis: avScanBasisHydrateFailed, note: avScanNoteHydrateFailed, root: p.root}
	// Одно требование — одно событие (I2): событие C снимает все ожидания
	// того же FileID, включая ожидающую пару основы A (повторный монолит
	// до её подтверждения снова ставил land — хук C нашёл наблюдение).
	delete(w.land, fileID)
	delete(w.seen, fileID)
	delete(w.pair, fileID)
	state, emit := w.accountStallLocked(fileID, now)
	rec.events, rec.files = state.Events, state.Files
	w.mu.Unlock()
	p.emitAVScanStall(rec, emit)
}

// avScanSnapshotLocked — снимок счётчиков (под mu): времена — UTC до секунд,
// чтобы JSON файла состояния был чистым RFC3339.
func avScanSnapshotLocked(w *avScanWatch) avScanState {
	return avScanState{
		Events: w.events,
		Files:  len(w.files),
		First:  w.first.UTC().Truncate(time.Second),
		Last:   w.last.UTC().Truncate(time.Second),
	}
}

// evictSeen — вытеснение реестра ожидания (под mu): записи старше окна
// бесполезны (пара невозможна), потолок AVScanWatchLimit снимает самые
// старые. Вызывается перед вставкой нового монолита.
func (w *avScanWatch) evictSeen(now time.Time) {
	for id, seen := range w.seen {
		if now.Sub(seen.at) > AVScanPairWindow {
			delete(w.seen, id)
		}
	}
	for len(w.seen) >= AVScanWatchLimit {
		oldestID, oldestAt, found := uint64(0), time.Time{}, false
		for id, seen := range w.seen {
			if !found || seen.at.Before(oldestAt) {
				oldestID, oldestAt, found = id, seen.at, true
			}
		}
		if !found {
			break
		}
		delete(w.seen, oldestID)
	}
}

// reset — счётчики и реестр ожидания заново (старт serve: счётчики — с
// момента запуска, design.md). Снимает останов stopLanding: наблюдения
// нового запуска снова имеют право ставить цикл.
func (w *avScanWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = make(map[uint64]avScanSeen)
	w.land = make(map[uint64]*avScanLand)
	w.pair = make(map[uint64]*avScanPair)
	w.files = make(map[uint64]bool)
	w.events = 0
	w.first = time.Time{}
	w.last = time.Time{}
	w.lastWarn = time.Time{}
	w.landHalt = false
}

// writeStateFile — файл состояния нулевым снимком (tmp + rename). Пустой
// путь — no-op. Запись — под stateMu (тот же порядок stateMu → mu, что в
// noteAVScan: параллельные события не переезжают нулевой снимок старта).
func (w *avScanWatch) writeStateFile() error {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.mu.Lock()
	state := avScanSnapshotLocked(w)
	w.mu.Unlock()
	return writeAVScanStateFile(w.stateFile, state)
}

// Тексты записи FETCH_AV_STALL по основам (design.md «Формат записи»;
// инвариант I3 — антивирус не назван единственной причиной; remedy относится
// ко всем основам — «if the events persist», итерация 3, D15).
const (
	avScanNotePair          = "the engine sees the kernel request range only; the pair comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN and from real-time antivirus scans"
	avScanNoteNoLanding     = "the engine sees the kernel request range and the on-disk data size only; a whole-file request answered with no new on-disk data also comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN, from real-time antivirus scans and from streaming a whole file with a single read on engine builds without whole-file hydration"
	avScanNoteHydrateFailed = "the engine's own hydration of the whole-file request failed; the error is in the preceding FETCH_WHOLE_FILE result=err record"
	avScanRemedy            = "the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for %s"
)

// avScanStallRecord — поля Warn-записи FETCH_AV_STALL (все основы события):
// timeoutOff/timeoutLen — отвергнутая джоба основы A (-1 — её нет); onDisk —
// последний замер посадки (-1 — замера не было).
type avScanStallRecord struct {
	fileID                 uint64
	fsPath                 string
	size, monolithLen      int64
	timeoutOff, timeoutLen int64
	onDisk                 int64
	elapsed                time.Duration
	events                 int64
	files                  int
	basis, note            string
	root                   string
}

// avScanEmission — событие к эмиссии: запись и решение дедупликации
// (Warn и маркер — только при emit).
type avScanEmission struct {
	rec  avScanStallRecord
	emit bool
}

// avScanStallText — Warn-запись FETCH_AV_STALL (чистая функция; тесты
// сверяют текст). Единый набор ключей для всех основ; note=/remedy=%s —
// путь корня не экранируется. basis=/note= — честность детектора
// (инвариант I3): движок видит только диапазон запроса ядра и размер
// данных на диске; note= перечисляет все известные источники требования.
func avScanStallText(r avScanStallRecord) string {
	return fmt.Sprintf("FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0 monolith_len=%d timeout_off=%d timeout_len=%d elapsed=%ds on_disk=%d events=%d files=%d basis=%s note=\"%s\" remedy=\""+avScanRemedy+"\"",
		r.fileID, r.fsPath, r.size, r.monolithLen, r.timeoutOff, r.timeoutLen,
		int(r.elapsed.Seconds()), r.onDisk, r.events, r.files, r.basis, r.note, r.root)
}

// avScanPairHeldSuppressedText — Debug-запись подавления пары удержанной
// отменой (change fix-cfapi-avstall-reject-after-hold, design.md D6): тот же
// порядок ключей, что у подавлений path-gone / file-replaced в
// avScanLandTick; held= — возраст отметки на момент джобы. Без имени
// FETCH_AV_STALL и префикса маркера [progress] — их ищут гейты.
func avScanPairHeldSuppressedText(fileID uint64, off, leng int64, heldFor time.Duration) string {
	return fmt.Sprintf("av-stall: request timeout pair, event suppressed fileID=%d reason=cancel-held timeout_off=%d timeout_len=%d held=%s",
		fileID, off, leng, heldFor.Truncate(time.Millisecond))
}

// formatAVScanMarker — маркер приложения (контракт [progress]: фиксированный
// порядок ключей, key=value через пробел, без путей и кавычек; design.md).
func formatAVScanMarker(events int64, files int, last int64) string {
	return fmt.Sprintf("[progress] av-stall: events=%d files=%d last=%d", events, files, last)
}

// AVScanStateText — одна JSON-строка снимка (файл состояния).
func AVScanStateText(state avScanState) string {
	b, err := json.Marshal(state)
	if err != nil {
		// time.Time в снимке всегда валидны (UTC, до секунд) — ошибка
		// маршалинга не встречается; честный фолбэк вместо паники.
		return fmt.Sprintf(`{"events":%d,"files":%d,"first":%q,"last":%q}`,
			state.Events, state.Files, state.First.Format(time.RFC3339), state.Last.Format(time.RFC3339))
	}
	return string(b)
}

// ParseAVScanState — разбор файла состояния (одна JSON-строка; хвостовой
// перевод строки tolerated).
func ParseAVScanState(data []byte) (avScanState, error) {
	var st avScanState
	if err := json.Unmarshal(trimJSONLine(data), &st); err != nil {
		return avScanState{}, fmt.Errorf("cfprovider: parse av-stall state: %w", err)
	}
	return st, nil
}

// trimJSONLine — байты одной строки без хвостового перевода строки.
func trimJSONLine(data []byte) []byte {
	for len(data) > 0 && (data[len(data)-1] == '\n' || data[len(data)-1] == '\r' || data[len(data)-1] == ' ' || data[len(data)-1] == '\t') {
		data = data[:len(data)-1]
	}
	return data
}

// writeAVScanStateFile — запись снимка в файл состояния (tmp + rename);
// пустой путь — no-op.
func writeAVScanStateFile(path string, state avScanState) error {
	if path == "" {
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(AVScanStateText(state)+"\n"), 0o644); err != nil {
		return fmt.Errorf("cfprovider: write av-stall state %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cfprovider: rename av-stall state %s: %w", path, err)
	}
	return nil
}

// AVScanStatusLine — значение строки `AV stall:` команды status (change
// fix-cfapi-av-scan-stall, design.md): n/a без каталога состояния, none без
// файла состояния или без событий, иначе счётчики и время первого и
// последнего события. Испорченный файл состояния отличим от «нет событий»:
// Warn с причиной и значение corrupt — счётчики с нулями молча не
// подставляются (ревью итерации 2, п. 9). Читает ТОЛЬКО файл состояния
// (инвариант I8 — каталог состояния из статуса не пишется).
func AVScanStatusLine(stateDir string) string {
	if stateDir == "" {
		return "n/a (pass --state-dir or --volume-name to look up)"
	}
	path := filepath.Join(stateDir, AVScanStateName)
	data, err := os.ReadFile(path)
	if err != nil {
		return "none"
	}
	st, err := ParseAVScanState(data)
	if err != nil {
		logger.Warnf("av-stall state file %s: %v", path, err)
		return "corrupt"
	}
	if st.Events == 0 {
		return "none"
	}
	return fmt.Sprintf("events=%d files=%d first=%s last=%s",
		st.Events, st.Files, st.First.Format(time.RFC3339), st.Last.Format(time.RFC3339))
}
