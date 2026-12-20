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

// Сессии явной гидратации (change add-explicit-self-hydration, дизайн C2–C4):
// osStore.Hydrate гидратирует pinned-плейсхолдеры явным вызовом платформы
// CfHydratePlaceholder (handle от CfOpenFileWithOplock, вне FETCH-колбэк-
// потоков — гейт T2) вместо чтения через sync root, которым cldflt 26300
// дробит само-чтение на 4 КиБ FETCH_DATA (~12 КиБ/с). Диапазон [0, S_p)
// режется splitRanges на ≤ F смежных поддиапазонов (F = max(1, workers/2) —
// резерв пула под интерактивные чтения владельца) и выполняется параллельно;
// на время гидратации в реестре открыта СЕССИЯ файла: её джобы доставляются
// порциями без пропусков и перекрытий (fetch.go), widening RESTART'ом
// неприменим (поддиапазоны выбрал сам движок; расширение — ТОЛЬКО сессии-на-
// лету, change fix-cfapi-hydration-restart-rejected, с guard'ами: один
// RESTART на offset; отключение при неэффективности; бюджет). Реестр,
// widening, splitRanges и порции — платформенно-независимая логика;
// CfHydratePlaceholder — живой стенд-гейт (T2/T8): юниты выполняются на
// подменных хуках без cldapi.dll.
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

const (
	// hydrationBlock — блок расширения W (дизайн C2): мелкие FETCH_DATA
	// активной сессии расширяются RESTART_HYDRATION до этого блока; стенд-гейт
	// T8.3 — «нет джобов < 1 МиБ», цели агрегата (≥ 120 МБ/мин) рассчитаны на
	// джобы W-блочными.
	hydrationBlock = int64(32) << 20

	// hydrationPortion — порция доставки сессионной джобы P (дизайн C4):
	// джобы сессии крупнее P доставляются последовательными TRANSFER_DATA
	// по ≤ P (память на джобу ≤ P плюс backend-буфер; CfExecute синхронный —
	// порция за порцией); 8 МиБ ≈ 16 с на порцию при 0.5 МБ/с — запас до
	// таймаута fetch на медленном потоке (R5).
	hydrationPortion = int64(8) << 20
)

// hydrationFanoutOf — число параллельных поддиапазонов явной гидратации
// (дизайн C3): F = max(1, workers/2) — половина пула гидратации, резерв под
// интерактивные чтения владельца.
func hydrationFanoutOf(workers int) int64 {
	f := int64(workers / 2)
	if f < 1 {
		f = 1
	}
	return f
}

// hydrationSession — активная сессия явной гидратации одного файла (дизайн
// C2): диапазон одного потока гидратации [start, end); widening мелких
// FETCH_DATA — только у сессий-на-лету (change
// fix-cfapi-hydration-restart-rejected), сессия потока osStore.Hydrate
// обслуживает свои джобы порциями. Все поля под mu — writers: горутины явной
// гидратации (add/remove) и воркеры пула (observe/widening/served).
type hydrationSession struct {
	start int64 // начало диапазона сессии
	end   int64 // конец диапазона сессии (исключительно)
	block int64 // W — блок расширения

	mu           sync.Mutex
	restarted    map[int64]bool // offsets с выпущенным RESTART («один на offset»)
	restartCount int            // выпущено RESTART_HYDRATION
	restartCap   int            // бюджет: 2×ceil(диапазон/W) + 8
	effective    bool           // false — расширение отключено до конца сессии
	jobs         int            // обслуженных FETCH-джобов сессии (summary T7)

	// onTheFly — сессия-на-лету (мини-change c1-gap-pin-driven): создана
	// self-fetch'ем запиненного файла (fetch.go sessionOnTheFly), а не
	// потоком osStore.Hydrate; pin перепроверяется на следующих джобах
	// (ленивый жизненный цикл — unpin снимает сессию). Пишется один раз
	// при регистрации под mu.
	onTheFly bool
}

// newHydrationSession — сессия диапазона [start, end) с блоком block:
// бюджет рестартов 2×ceil(диапазон/W) + 8 (дизайн C2), расширение активно.
func newHydrationSession(start, end, block int64) *hydrationSession {
	rangeLen := end - start
	if rangeLen < 0 {
		rangeLen = 0
	}
	budget := int((rangeLen+block-1)/block)*2 + 8
	return &hydrationSession{
		start:      start,
		end:        end,
		block:      block,
		restarted:  make(map[int64]bool),
		restartCap: budget,
		effective:  true,
	}
}

// observe — наблюдение джобы сессии ДО widening-решения (дизайн C2):
// повторный fetch на расширённом offset с Length < W/2 — платформа
// игнорирует семантику рестарта; расширение отключается до конца сессии.
func (s *hydrationSession) observe(off, length int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.effective && s.restarted[off] && length < s.block/2 {
		s.effective = false
		logger.Debugf("hydration session [%d,%d): widening disabled: repeated fetch off=%d len=%d after restart", s.start, s.end, off, length)
	}
}

// widening — widening-решение джобы сессии (дизайн C2): ТОЛЬКО сессия-на-лету
// (change fix-cfapi-hydration-restart-rejected): len < W, джоба не доходит до
// конца сессии, offset ещё не расширялся, бюджет не исчерпан → RESTART (true,
// размер запрошенного платформе блока — не более остатка сессии); иначе
// обычная доставка. Сессия потока osStore.Hydrate не расширяет никогда:
// поддиапазоны CfHydratePlaceholder выбрал сам движок, расширять нечего, а
// такой RESTART платформа отвергает (0x8007017c, стенд 19.12). Вызывается
// после observe.
func (s *hydrationSession) widening(off, length int64) (bool, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.onTheFly || !s.effective || length >= s.block || off+length >= s.end {
		return false, 0
	}
	if s.restarted[off] || s.restartCount >= s.restartCap {
		return false, 0
	}
	s.restarted[off] = true
	s.restartCount++
	n := s.block
	if rest := s.end - off; rest < n {
		n = rest
	}
	return true, n
}

// wideningOff — отключить расширение до конца сессии (change
// fix-cfapi-hydration-restart-rejected): платформа отвергла RESTART_HYDRATION
// либо диапазон сессии-на-лету перекрыт сессией явной гидратации того же
// файла. Повторный вызов — no-op. reason — текст Debug-записи.
func (s *hydrationSession) wideningOff(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.effective {
		return
	}
	s.effective = false
	logger.Debugf("hydration session [%d,%d): widening disabled: %s", s.start, s.end, reason)
}

// served — джоба сессии обслужена (любой исход: RESTART, порции, монолит) —
// счётчик summary (T7).
func (s *hydrationSession) served() {
	s.mu.Lock()
	s.jobs++
	s.mu.Unlock()
}

// summaryState — снимок счётчиков сессии для HYDRATE_SUMMARY: обслуженные
// джобы, выпущенные RESTART'ы и состояние расширения (on — активно; off —
// отключено guard'ом; na — сессия потока osStore.Hydrate, расширение
// неприменимо).
func (s *hydrationSession) summaryState() (jobs, restarts int, widening string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.onTheFly {
		return s.jobs, s.restartCount, "na"
	}
	return s.jobs, s.restartCount, wideningStateOf(s.effective)
}

// restartStats — снимок бюджета рестартов для диагностической записи
// FETCH_RESTART (выпущено / бюджет).
func (s *hydrationSession) restartStats() (count, budget int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restartCount, s.restartCap
}

// isOnTheFly — сессия-на-лету (self-fetch запиненного файла): такие сессии
// перепроверяют pin перед widening-решением (fetch.go) — unpin снимает
// сессию на первой следующей джобе файла.
func (s *hydrationSession) isOnTheFly() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onTheFly
}

// wideningStateOf — значение widening= в HYDRATE_SUMMARY/FETCH_JOB-тексте:
// on — расширение активно, off — отключено (неэффективность/бюджет).
func wideningStateOf(effective bool) string {
	if effective {
		return "on"
	}
	return "off"
}

// hydrationRegistry — реестр активных сессий (дизайн C2): ключ — CF_FILE_ID
// плейсхолдера (CF_CALLBACK_INFO.FileId колбэка ↔ CF_PLACEHOLDER_STANDARD_
// INFO.FileId потока гидратации), значение — список сессий файла (перекрытие
// диапазонов при параллельных Hydrate одного файла); lookup — по попаданию
// offset в [start, end). nil-реестр и ключ 0 — lookup без сессии (fetch вне
// сессий обслуживается монолитом).
type hydrationRegistry struct {
	mu       sync.Mutex
	sessions map[int64][]*hydrationSession
	// onRemove — хук после фактического удаления (change add-fetch-aggregator,
	// design.md D7: resetFile агрегатора на удаление/сброс сессии файла ПО
	// ЛЮБОЙ причине — Hydrate-поток, on-the-fly unpin; ложный сброс стоит
	// одного re-open ~70 мс). Вызывается ВНЕ mu (порядок блокировок a.mu →
	// h.mu агрегатора не должен пересекаться с mu реестра); nil — хука нет.
	onRemove func(fileKey int64)
}

func newHydrationRegistry() *hydrationRegistry {
	return &hydrationRegistry{sessions: make(map[int64][]*hydrationSession)}
}

// add — открыть сессию файла (ДО вызовов CfHydratePlaceholder потока).
// Расширение сессий-на-лету того же файла, перекрытых диапазоном [start, end),
// отключается до их конца — правило для НЕявных мелких джоб файла на время
// явной гидратации (чужое чтение запиненного файла, платформенная pin-
// гидрация): без D2 такая джоба нашла бы сессию-на-лету первой и выпустила
// бы RESTART на поддиапазонах движка (приём RESTART для неявных джоб
// неизвестен — design.md «Итерация 2», O5); явные джобы после итерации 2
// сессий-на-лету не обслуживают (change fix-cfapi-hydration-restart-rejected).
// Порядок блокировок
// mu реестра → mu сессии; обратного нет.
func (r *hydrationRegistry) add(fileKey int64, start, end, block int64) *hydrationSession {
	s := newHydrationSession(start, end, block)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cur := range r.sessions[fileKey] {
		if cur.isOnTheFly() && cur.start < end && start < cur.end {
			cur.wideningOff(fmt.Sprintf("overlapped by explicit hydration session [%d,%d)", start, end))
		}
	}
	r.sessions[fileKey] = append(r.sessions[fileKey], s)
	return s
}

// addOnTheFly — открыть сессию-НА-ЛЕТУ (change add-session-on-the-fly):
// та же структура и guard'ы, что у сессий явной гидратации, но владелец —
// не поток osStore.Hydrate, а сам fetch-путь (первый self-fetch запиненного
// файла). Флаг onTheFly ставится ДО публикации сессии в реестре — читатели
// (lookup) не видят сессию без флага. Дедупликация: гоночный self-fetch
// того же файла (lookup и add не атомарны) возвращает УЖЕ существующую
// сессию, покрывающую start (в т.ч. сессию явной гидратации, добавленную
// между lookup и add) — двойного создания нет.
func (r *hydrationRegistry) addOnTheFly(fileKey int64, start, end, block int64) *hydrationSession {
	s := newHydrationSession(start, end, block)
	s.mu.Lock()
	s.onTheFly = true
	s.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cur := range r.sessions[fileKey] {
		if cur.start <= start && start < cur.end {
			return cur
		}
	}
	r.sessions[fileKey] = append(r.sessions[fileKey], s)
	return s
}

// remove — закрыть сессию (после завершения потока гидратации); удаляется
// именно эта сессия — параллельные сессии файла остаются. После фактического
// удаления вызывается onRemove (вне mu) — сброс окон агрегации файла
// (change add-fetch-aggregator, design.md D7).
func (r *hydrationRegistry) remove(fileKey int64, s *hydrationSession) {
	r.mu.Lock()
	list := r.sessions[fileKey]
	for i, cur := range list {
		if cur == s {
			list = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(r.sessions, fileKey)
	} else {
		r.sessions[fileKey] = list
	}
	onRemove := r.onRemove
	r.mu.Unlock()
	if onRemove != nil {
		onRemove(fileKey)
	}
}

// lookup — сессия файла, покрывающая offset, для НЕявной джобы (nil —
// реестра нет, ключ 0 или сессии с покрытием нет): fetch обслуживается
// обычным путём.
func (r *hydrationRegistry) lookup(fileKey, offset int64) *hydrationSession {
	return r.lookupFor(fileKey, offset, false)
}

// lookupFor — сессия файла, покрывающая offset, с учётом рода джобы (change
// fix-cfapi-hydration-restart-rejected, итерация 2): явная джоба
// (CallbackFetchDataFlagExplicitHydration) обслуживается только сессией
// потока osStore.Hydrate — сессии-на-лету её не обслуживают (их widening
// платформа на явных джобах отвергает — 0x8007017c, стенд 19.12). Неявная
// джоба — первая покрывающая сессия списка, как прежде. Порядок блокировок
// mu реестра → mu сессии (isOnTheFly), как в add.
func (r *hydrationRegistry) lookupFor(fileKey, offset int64, explicit bool) *hydrationSession {
	if r == nil || fileKey == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions[fileKey] {
		if offset >= s.start && offset < s.end && !(explicit && s.isOnTheFly()) {
			return s
		}
	}
	return nil
}

// splitRanges — разрез [0, size) не более чем на fanout смежных
// поддиапазонов (дизайн C3, спека «Явная гидратация веером»): длины
// отличаются не более чем на 1 байт, объединение точно [0, size). Диапазон
// не крупнее блока W — единственный поддиапазон (спека «Малый файл»).
func splitRanges(size, fanout, block int64) [][2]int64 {
	if size <= 0 {
		return nil
	}
	if fanout < 1 {
		fanout = 1
	}
	if size <= block || fanout == 1 {
		return [][2]int64{{0, size}}
	}
	n := fanout
	if n > size {
		n = size // каждый поддиапазон не пуст
	}
	base := size / n
	rem := size % n
	ranges := make([][2]int64, 0, n)
	off := int64(0)
	for i := int64(0); i < n; i++ {
		ln := base
		if i < rem {
			ln++
		}
		ranges = append(ranges, [2]int64{off, off + ln})
		off += ln
	}
	return ranges
}

// fetchSessionStateOf — значение session= в FETCH_JOB (дизайн C7): on —
// джоба внутри активной сессии, обслуживающей её (явная джоба — только
// сессия osStore.Hydrate); off — реестр опрошен, сессии нет; na —
// определять не по чему (реестра нет или у задания нет FileKey).
func fetchSessionStateOf(reg *hydrationRegistry, fileKey, offset int64, explicit bool) string {
	if reg == nil || fileKey == 0 {
		return "na"
	}
	if reg.lookupFor(fileKey, offset, explicit) != nil {
		return "on"
	}
	return "off"
}

// hydrationSummaryText — чистая сборка HYDRATE_SUMMARY (дизайн C7, задача
// T7): одна grep-абельная key=value-строка на поток явной гидратации —
// путь, размер, поддиапазоны, длительность, обслуженные джобы, RESTART'ы,
// флаг расширения, результат (err — текст ошибки).
func hydrationSummaryText(path string, size int64, ranges int, dur time.Duration, jobs, restarts int, widening, result, errText string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "HYDRATE_SUMMARY path=%s size=%d ranges=%d dur=%dms jobs=%d restarts=%d widening=%s result=%s",
		path, size, ranges, dur.Milliseconds(), jobs, restarts, widening, result)
	if errText != "" {
		fmt.Fprintf(&b, " err=%s", errText)
	}
	return b.String()
}

// hydrateGate — рукопожатие раннего порядка на уровне веера гидратации
// (change fix-cfapi-whole-file-single-read); реализация — wholeFileHandshake
// провайдера, nil — обычная гидратация (без ожиданий, как в линии).
type hydrateGate interface {
	// tryIssue — вход в вызов платформы; ошибка — вызов не делать.
	tryIssue() error
	// resolvedCh — закрывается, когда первый поддиапазон вошёл в вызов либо
	// задача отозвана.
	resolvedCh() <-chan struct{}
	// issued — вход в вызов состоялся.
	issued() bool
}

// errWholeFileWithdrawn — ранняя задача отозвана до вызова платформы.
var errWholeFileWithdrawn = errors.New("whole-file hydration withdrawn before call")

// Hydrate — явная гидратация плейсхолдера (change add-explicit-self-hydration,
// дизайн C1/C3/C6; замена прежней гидрации чтением — os.ReadFile давал
// FETCH_DATA по 4096 байт со скоростью ~12 КиБ/с): S_p — логический размер
// плейсхолдера (метаданные фильтра — os.Lstat без гидрации); полностью
// гидратированный (OnDiskDataSize ≥ S_p) — без вызовов; иначе диапазон
// [0, S_p) режется splitRanges на ≤ F поддиапазонов (F = max(1,
// fetchWorkers/2)) и гидратируется параллельно CfHydratePlaceholder — handle
// от CfOpenFileWithOplock, поток горутин apply'ера (НЕ FETCH-колбэков;
// история AV спайка 5.2(3) — гейт T2 до включения на стенде). Сессия
// регистрируется ДО вызовов и снимается после: порционная доставка её джоб,
// session=on в FETCH_JOB, счётчик jobs= и сброс окон агрегатора; widening её
// джобам неприменим (change fix-cfapi-hydration-restart-rejected).
// Короткое замыкание: первая
// ошибка отменяет соседние поддиапазоны; ошибка возвращается вызывающему
// БЕЗ какого-либо чтения через sync root (чтение гидратации выполняет
// revalidate — данные уже валидны, fetch'ей нет). Ровно одна
// HYDRATE_SUMMARY-запись на поток (T7). Общее тело потока (сессия, веер,
// сводка) — hydrateExplicit (change fix-cfapi-whole-file-resume, итерация 3,
// design.md D27); без рукопожатия (change
// fix-cfapi-whole-file-single-read) — обычные вызовы Hydrate и HydrateRanges
// передают nil.
func (s *osStore) Hydrate(path string) error { return s.hydrate(path, nil) }

// HydrateIssued — Hydrate с рукопожатием gate: поддиапазон с началом
// диапазона входит в CfHydratePlaceholder первым, остальные ждут его входа.
// Тело потока то же; вызова платформы нет, когда покрывать нечего (пустой
// диапазон, уже гидратирован, отказ замеров) либо gate отозван.
func (s *osStore) HydrateIssued(path string, gate hydrateGate) error { return s.hydrate(path, gate) }

// hydrate — общее тело Hydrate и HydrateIssued (change
// fix-cfapi-whole-file-single-read): все ветки передают gate (nil — без
// рукопожатия) в hydrateExplicit.
func (s *osStore) hydrate(path string, gate hydrateGate) error {
	fanout := s.fanout
	if fanout < 1 {
		fanout = hydrationFanoutOf(DefaultFetchWorkers)
	}
	size, serr := s.sizeOf(path)
	switch {
	case serr != nil:
		return s.hydrateExplicit(path, 0, fmt.Errorf("placeholder size %s: %w", path, serr), 0, nil, [2]int64{}, gate)
	case size <= 0:
		// Пустой диапазон [0, 0): гидратировать нечего (покрытие тривиально).
		return s.hydrateExplicit(path, size, nil, 0, nil, [2]int64{}, gate)
	}
	onDisk, fileKey, ferr := s.onDiskOf(path)
	if ferr == nil && onDisk >= size {
		// Полностью гидратирован — FETCH_DATA-джобов не будет (спека
		// «Уже полностью гидратированный плейсхолдер»).
		logger.Debugf("hydrate %s: already hydrated (on-disk %d >= %d)", path, onDisk, size)
		return s.hydrateExplicit(path, size, nil, 0, nil, [2]int64{}, gate)
	}
	if ferr != nil {
		// STANDARD-запрос недоступен (не плейсхолдер/отказ): гидратация
		// продолжается БЕЗ сессии — fetch'и пойдут монолитом.
		logger.Debugf("hydrate %s: placeholder info unavailable: %v; hydrating without session", path, ferr)
		fileKey = 0
	}
	return s.hydrateExplicit(path, size, nil, fileKey, splitRanges(size, fanout, hydrationBlock), [2]int64{0, size}, gate)
}

// HydrateRanges — явная гидратация заданных поддиапазонов плейсхолдера
// (change fix-cfapi-whole-file-resume, итерация 3, design.md D27): задача
// продолжения гидрирует записанные диапазоны вместо веера на весь файл.
// Сессия явной гидратации на [первый.начало, последний.конец), веер по
// переданным диапазонам (без splitRanges), та же HYDRATE_SUMMARY
// (ranges=len(rngs), size — логический размер). Пустой список — без
// сессии, без веера и без записей.
func (s *osStore) HydrateRanges(path string, rngs [][2]int64) error {
	if len(rngs) == 0 {
		return nil
	}
	size, serr := s.sizeOf(path)
	if serr != nil {
		// Та же обёртка отказа замера размера, что у Hydrate: ошибка потока
		// с причиной и путём (сводка result=err собирается в hydrateExplicit).
		serr = fmt.Errorf("placeholder size %s: %w", path, serr)
	}
	var fileKey int64
	if serr == nil {
		if _, fk, ferr := s.onDiskOf(path); ferr == nil {
			fileKey = fk
		}
	}
	return s.hydrateExplicit(path, size, serr, fileKey, rngs, [2]int64{rngs[0][0], rngs[len(rngs)-1][1]}, nil)
}

// hydrateExplicit — общий поток явной гидратации (design.md итерации 3,
// D27): сессия fileKey на sessRange (fileKey 0 — без сессии), веер
// hydrateRanges по rngs, снятие сессии, ровно одна HYDRATE_SUMMARY (T7).
// sizeErr — отказ предшествующих запросов потока (замер размера у Hydrate и
// HydrateRanges); пустой rngs — веера нет (покрытие тривиально либо веер
// уже выполнен вызывающим решением «уже гидратирован»). gate != nil —
// только у HydrateIssued (change fix-cfapi-whole-file-single-read).
func (s *osStore) hydrateExplicit(path string, size int64, sizeErr error, fileKey int64, rngs [][2]int64, sessRange [2]int64, gate hydrateGate) error {
	start := time.Now()
	var sess *hydrationSession
	ranges := 0
	var herr error
	switch {
	case sizeErr != nil:
		herr = sizeErr
	case len(rngs) == 0:
		// Гидратировать нечего (покрытие тривиально).
	default:
		ranges = len(rngs)
		if fileKey != 0 && s.sessions != nil {
			sess = s.sessions.add(fileKey, sessRange[0], sessRange[1], hydrationBlock)
		}
		herr = s.hydrateRanges(path, rngs, gate)
	}
	if sess != nil {
		s.sessions.remove(fileKey, sess)
	}
	if errors.Is(herr, errWholeFileWithdrawn) {
		// Ранняя задача отозвана до вызова платформы (change
		// fix-cfapi-whole-file-single-read): потока гидратации не было —
		// сводка HYDRATE_SUMMARY не пишется, исполнитель завершает задачу
		// записью FETCH_WHOLE_EARLY event=withdrawn.
		logger.Debugf("hydrate %s: whole-file request withdrawn before call", path)
		return herr
	}
	// HYDRATE_SUMMARY (T7): ровно одна запись на поток явной гидратации;
	// ошибка — Warn с result=err.
	jobs, restarts, widening := 0, 0, "na"
	if sess != nil {
		jobs, restarts, widening = sess.summaryState()
	}
	result, errText := "ok", ""
	if herr != nil {
		result, errText = "err", herr.Error()
	}
	text := hydrationSummaryText(path, size, ranges, time.Since(start), jobs, restarts, widening, result, errText)
	if herr != nil {
		logger.Warnf("%s", text)
	} else {
		logger.Infof("%s", text)
	}
	return herr
}

// hydrateRanges — параллельная явная гидратация поддиапазонов (дизайн C3):
// errgroup с коротким замыканием — первая ошибка отменяет соседей (горутины,
// не начавшие вызов платформы, пропускают его), Wait возвращает первую
// ошибку; вызывающий (hydrateExplicit — потоки Hydrate и HydrateRanges)
// возвращает её БЕЗ чтения через sync root. gate != nil — ранний порядок
// (change fix-cfapi-whole-file-single-read): поддиапазон с началом диапазона
// входит в вызов первым — hook gate.tryIssue последней инструкцией перед
// вызовом платформы; остальные поддиапазоны ждут закрытия канала рукопожатия
// (вход первого либо отзыв) и при отзыве вызова не делают.
func (s *osStore) hydrateRanges(path string, rngs [][2]int64, gate hydrateGate) error {
	if len(rngs) == 0 {
		return nil
	}
	eg, ectx := errgroup.WithContext(context.Background())
	for i, r := range rngs {
		off, ln := r[0], r[1]-r[0]
		first, sibling := gate != nil && i == 0, gate != nil && i > 0
		eg.Go(func() error {
			if sibling {
				// Ранний порядок: поддиапазон с началом диапазона входит в
				// вызов первым; отозван либо отказал до вызова — остальные
				// вызова не делают.
				select {
				case <-gate.resolvedCh():
					if !gate.issued() {
						return nil
					}
				case <-ectx.Done():
					return nil
				}
			}
			if ectx.Err() != nil {
				return nil // короткое замыкание: ошибка соседа уже в группе
			}
			var hook func() error
			if first {
				hook = gate.tryIssue
			}
			if err := s.rangeHydrator(hook)(path, off, ln); err != nil {
				return fmt.Errorf("hydrate %s [%d,%d): %w", path, off, off+ln, err)
			}
			logger.Debugf("hydrate %s: range [%d,%d) hydrated", path, off, off+ln)
			return nil
		})
	}
	return eg.Wait()
}

// ReadHydrated — helper readPlaceholderHydrated (дизайн C5, таблица
// self-read sites): чтение контента локальной записи с гарантией явной
// гидратации — дегидрированный плейсхолдер гидратируется ДО os.ReadFile
// (мимо 4 КиБ self-чтений фильтра); ошибка гидратации — возврат без чтения.
// Вызывающие: резерв конфликта copyAsPlainFile (events_conflict.go); главным
// сайтом остаётся osStore.Hydrate (revalidate — чтение не нужно).
func (s *osStore) ReadHydrated(path string) ([]byte, error) {
	if err := s.Hydrate(path); err != nil {
		return nil, fmt.Errorf("hydrate before read %s: %w", path, err)
	}
	return os.ReadFile(path)
}

// sizeOf — логический размер плейсхолдера S_p: по умолчанию os.Lstat —
// метаданные фильтра доступны без открытия и гидрации (как StatOf). Хук —
// точка подмены в юнитах.
func (s *osStore) sizeOf(path string) (int64, error) {
	if s.placeholderSize != nil {
		return s.placeholderSize(path)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// onDiskOf — факты плейсхолдера для решения «уже гидратирован» и ключа
// сессии: по умолчанию STANDARD-запрос (cfapi.PlaceholderStandardInfoByPath) —
// OnDiskDataSize (дегидратированность) и FileId (CF_FILE_ID — тот же id, что
// несёт CF_CALLBACK_INFO.FileId в FETCH-колбэках сессии). Ошибка —
// консервативное продолжение гидратации без сессии. Хук — точка подмены.
func (s *osStore) onDiskOf(path string) (onDisk, fileID int64, err error) {
	if s.placeholderOnDisk != nil {
		return s.placeholderOnDisk(path)
	}
	info, err := cfapi.PlaceholderStandardInfoByPath(path, false)
	if err != nil {
		return 0, 0, err
	}
	return info.OnDiskDataSize, info.FileId, nil
}

// rangeHydrator — явная гидратация одного поддиапазона [off, off+len):
// по умолчанию CfOpenFileWithOplock → CfHydratePlaceholder(HydrateFlagNone,
// синхронно) → CfCloseHandle — handle от CfOpenFileWithOplock (не от
// произвольного CreateFile; ProtectedHandle закрывается только CfCloseHandle
// — change fix-cfapi-av-scan-stall), вызов из горутин apply'ера, не из
// FETCH-колбэк-потоков (дизайн C1, гейт T2). Хук — точка подмены в юнитах.
// hook != nil — вызывается последней инструкцией перед вызовом платформы
// (для точки подмены — перед вызовом хука теста); ошибка hook — вызова нет
// (change fix-cfapi-whole-file-single-read).
func (s *osStore) rangeHydrator(hook func() error) func(path string, off, length int64) error {
	if s.hydratePlaceholder != nil {
		return func(path string, off, length int64) error {
			if hook != nil {
				if err := hook(); err != nil {
					return err
				}
			}
			return s.hydratePlaceholder(path, off, length)
		}
	}
	if hook != nil {
		return func(path string, off, length int64) error {
			return defaultHydrateRangeIssued(path, off, length, hook)
		}
	}
	return defaultHydrateRange
}

func defaultHydrateRange(path string, off, length int64) error {
	return defaultHydrateRangeIssued(path, off, length, nil)
}

// defaultHydrateRangeIssued — поддиапазон без точки подмены: hook != nil —
// уведомление о выдаче запроса гидратации последней инструкцией перед
// CfHydratePlaceholder (change fix-cfapi-whole-file-single-read); ошибка
// hook (задача отозвана) — вызов платформы не делается.
func defaultHydrateRangeIssued(path string, off, length int64, hook func() error) error {
	var h syscall.Handle
	if err := cfapi.CfOpenFileWithOplock(path, cfapi.OpenFileFlagNone, &h); err != nil {
		return fmt.Errorf("CfOpenFileWithOplock(%s): %w", path, err)
	}
	defer func() {
		cfapi.CfCloseHandle(h)
	}()
	if hook != nil {
		if err := hook(); err != nil { // последняя инструкция перед вызовом платформы
			return err
		}
	}
	if err := cfapi.CfHydratePlaceholder(h, off, length, cfapi.HydrateFlagNone, 0); err != nil {
		return fmt.Errorf("CfHydratePlaceholder(%s, %d, %d): %w", path, off, length, err)
	}
	return nil
}
