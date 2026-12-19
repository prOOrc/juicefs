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
// AV-stall», «Итерация 2»): распознавание неудовлетворённого требования
// платформы «весь файл» по данным фильтра — не зависит от антивируса
// (воспроизводится и при исключённом Defender). Событие — только ПАРА джоб
// одного файла: FETCH_DATA «весь файл» (RequiredOffset == 0,
// RequiredLength == FileSize), успешный whole-file запрос, не explicit,
// вне сеанса явной гидратации; затем в течение AVScanPairWindow другая
// джоба того же файла отвергнута CfExecute с 0x8007018e без
// предшествовавшего CANCEL_FETCH_DATA. Движок видит только диапазон запроса
// ядра (whole-file запросы приходят и от mmap-секций) — половина пары без
// второй половины событием не считается, Warn-запись FETCH_AV_STALL говорит
// это прямо (basis=/note=).
//
// Наблюдение, не вмешательство (инвариант I1): точки встраивания —
// serveFetchJob строит avScanCandidateOf после lookup сеанса и вызывает
// noteAVScan после построения term; статус ответа, данные и бюджеты
// FETCH_DATA не меняются. Эмиссия дедуплицирована (Warn и маркер — не чаще
// AVScanWarnInterval; инвариант I4), счётчики events/files учитывают каждое
// событие и пишутся в файл состояния <state-dir>/av-stall.txt (одна
// JSON-строка, tmp + rename) при старте serve (нули) и на каждом событии.
// Часы — p.clock (injectable, как markSelfEvent).
package cfprovider

import (
	"encoding/json"
	"fmt"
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
	events    int64
	files     map[uint64]bool
	first     time.Time
	last      time.Time
	lastWarn  time.Time
	stateFile string
}

func newAVScanWatch() *avScanWatch {
	return &avScanWatch{
		seen:  make(map[uint64]avScanSeen),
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
// по снимку. На возвращаемое значение serveFetchJob и статус ответа не
// влияет (инвариант I1).
func (p *Provider) noteAVScan(av avScanCandidate) {
	w := p.avScan
	if w == nil || av.fileID == 0 {
		return
	}
	// Снимок файла — после ответа фильтру (avScanProbeSize; ревью итерации
	// 2, п. 5), до захвата мьютекса детектора: I/O вне critical section.
	p.avScanProbeSize(&av)
	w.mu.Lock()
	now := p.clock.Now()
	var seenAt time.Time
	seen := avScanSeen{fileSize: -1}
	if s, ok := w.seen[av.fileID]; ok {
		seenAt = s.at
		seen = s
	}
	switch avScanClassify(av, seenAt, now) {
	case avScanMonolith:
		w.evictSeen(now)
		w.seen[av.fileID] = avScanSeen{at: now, length: av.leng, fsPath: av.fsPath, fileSize: av.fileSize}
		w.mu.Unlock()
	case avScanStall:
		elapsed := now.Sub(seenAt)
		w.events++
		w.files[av.fileID] = true
		w.last = now
		if w.first.IsZero() {
			w.first = now
		}
		emit := w.lastWarn.IsZero() || now.Sub(w.lastWarn) >= AVScanWarnInterval
		if emit {
			w.lastWarn = now
		}
		w.mu.Unlock()
		// Запись файла состояния — под stateMu (ревью итерации 2, п. 3):
		// параллельные события и старт serve пишут один tmp-файл;
		// сериализация исключает ложные Warn «rename av-stall state» и
		// отставание счётчика. Снимок берётся здесь же (порядок захвата
		// stateMu → mu — единственный).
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
			// Warn строится из снимка монолита (ревью итерации 2, п. 1):
			// у отвергнутой ranged-джобы путь и размер не читаются — путь
			// и размер файла несёт avScanSeen первой половины пары
			// (инвариант I3: путь файла — только в записи).
			logger.Warnf("%s", avScanStallText(av.fileID, seen.fsPath, seen.fileSize, seen.length, av.off, av.leng, elapsed, state.Events, state.Files, p.root))
			logger.Info(formatAVScanMarker(state.Events, state.Files, now.Unix()))
		}
	default:
		w.mu.Unlock()
	}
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
// момента запуска, design.md).
func (w *avScanWatch) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = make(map[uint64]avScanSeen)
	w.files = make(map[uint64]bool)
	w.events = 0
	w.first = time.Time{}
	w.last = time.Time{}
	w.lastWarn = time.Time{}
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

// avScanStallText — Warn-запись FETCH_AV_STALL (чистая функция; тесты
// сверяют текст). basis=/note= — честность детектора (инвариант I3): движок
// видит только диапазон запроса ядра; note= перечисляет все известные
// источники пары (антивирус — не единственная причина); remedy ссылается на
// гидратацию требования движком и содержит путь корня (итерация 2).
func avScanStallText(fileID uint64, fsPath string, size, monolithLen, timeoutOff, timeoutLen int64, elapsed time.Duration, events int64, files int, root string) string {
	return fmt.Sprintf("FETCH_AV_STALL fileID=%d path=%s size=%d monolith_off=0 monolith_len=%d timeout_off=%d timeout_len=%d elapsed=%ds events=%d files=%d basis=whole-file-fetch-answered-then-request-timeout note=\"the engine sees the kernel request range only; the pair comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN and from real-time antivirus scans\" remedy=\"the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the pair persists, add a Defender exclusion for %s\"",
		fileID, fsPath, size, monolithLen, timeoutOff, timeoutLen, int(elapsed.Seconds()), events, files, root)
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
