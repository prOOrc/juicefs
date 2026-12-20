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

// Тесты явной гидратации osStore (change add-explicit-self-hydration,
// задачи T5/T7; якоря спеки — имена тестов): вызовы покрывают [0, S_p) ДО
// любого чтения через sync root, отказ гидратации — без чтения, полностью
// гидратированный плейсхолдер — без вызовов, splitRanges (fanout-резка с
// длинами ±1 байт и точным объединением), HYDRATE_SUMMARY — ровно одна
// запись на поток с полями пути/размера/поддиапазонов/длительности/джобов/
// рестартов/флага расширения/результата. Реальный CfHydratePlaceholder
// невоспроизводим в юнитах — хуки osStore (placeholderSize /
// placeholderOnDisk / hydratePlaceholder) подменены (инвариант «Движок
// проверяется без CfAPI»); путь несуществующий — ЛЮБОЕ чтение через sync
// root завершилось бы ошибкой ENOENT, поэтому успех Hydrate на
// несуществующем пути сам доказывает отсутствие чтений.
package cfprovider

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

// hydrateHooks — подменные хуки явной гидратации osStore: фиксированные
// размер/STANDARD-ответ, запись вызовов CfHydratePlaceholder с проверкой
// сессии в момент вызова. calls/inSession пишут параллельные горутины
// errgroup — appends под mu; чтения — из теста после Wait (happens-before
// через eg.Wait), snapshot-доступоры для единообразия.
type hydrateHooks struct {
	size      int64 // S_p (логический размер плейсхолдера)
	onDisk    int64 // OnDiskDataSize STANDARD-ответа
	fileKey   int64 // FileId STANDARD-ответа (ключ сессии)
	stdErr    error // отказ STANDARD-запроса (консервативно без сессии)
	sizeErr   error // отказ Lstat
	callErr   error // инъекция отказа CfHydratePlaceholder
	callsMu   sync.Mutex
	calls     [][2]int64 // гидратированные поддиапазоны [off, end)
	inSession []bool     // lookup(fileKey, off) в момент вызова (сессия открыта)
}

// record — фиксация вызова гидратации под локом (параллельные горутины fanout'а).
func (h *hydrateHooks) record(off, length int64, inSession bool) {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	h.calls = append(h.calls, [2]int64{off, off + length})
	h.inSession = append(h.inSession, inSession)
}

// recordedCalls — снимок вызовов (чтение тестом).
func (h *hydrateHooks) recordedCalls() [][2]int64 {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	return append([][2]int64(nil), h.calls...)
}

// recordedInSession — снимок признаков «сессия открыта в момент вызова».
func (h *hydrateHooks) recordedInSession() []bool {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	return append([]bool(nil), h.inSession...)
}

// newExplicitStore — osStore с подменными хуками и собственным реестром
// сессий (как в проде: один реестр на Provider, здесь — локальный).
func newExplicitStore(h *hydrateHooks) (*osStore, *hydrationRegistry) {
	reg := newHydrationRegistry()
	s := &osStore{
		fanout:   2,
		sessions: reg,
		placeholderSize: func(path string) (int64, error) {
			if h.sizeErr != nil {
				return 0, h.sizeErr
			}
			return h.size, nil
		},
		placeholderOnDisk: func(path string) (int64, int64, error) {
			if h.stdErr != nil {
				return 0, 0, h.stdErr
			}
			return h.onDisk, h.fileKey, nil
		},
		hydratePlaceholder: func(path string, off, length int64) error {
			in := false
			if reg != nil && h.fileKey != 0 {
				in = reg.lookup(h.fileKey, off) != nil
			}
			h.record(off, length, in)
			return h.callErr
		},
	}
	return s, reg
}

// assertRangesCovered — объединение поддиапазонов точно [0, size), длины
// отличаются не более чем на 1 байт, поддиапазоны смежны (без пропусков и
// перекрытий).
func assertRangesCovered(t *testing.T, what string, calls [][2]int64, size int64) {
	t.Helper()
	if size <= 0 {
		if len(calls) != 0 {
			t.Fatalf("%s: вызовов %d, ожидается 0 (пустой диапазон)", what, len(calls))
		}
		return
	}
	if len(calls) == 0 {
		t.Fatalf("%s: вызовов нет, ожидается покрытие [0,%d)", what, size)
	}
	// Порядок завершения горутин fanout'а недетерминирован — сортируем
	// копию по offset (проверка смежности/покрытия).
	sorted := append([][2]int64(nil), calls...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j][0] < sorted[j-1][0]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	off := int64(0)
	min, max := sorted[0][1]-sorted[0][0], sorted[0][1]-sorted[0][0]
	for i, r := range sorted {
		if r[0] != off {
			t.Fatalf("%s: поддиапазон %d начинается с %d, ожидается %d (пропуск/перекрытие/несмежность)", what, i, r[0], off)
		}
		if r[1] <= r[0] {
			t.Fatalf("%s: поддиапазон %d пуст", what, i)
		}
		if ln := r[1] - r[0]; ln < min {
			min = ln
		} else if ln > max {
			max = ln
		}
		off = r[1]
	}
	if off != size {
		t.Fatalf("%s: объединение [0,%d), ожидается [0,%d)", what, off, size)
	}
	if max-min > 1 {
		t.Fatalf("%s: длины отличаются на %d байт, ожидается не более 1", what, max-min)
	}
}

// TestHydrateExplicitBeforeRead — спека «Pinned dehydrated файл»:
// Hydrate выпускает CfHydratePlaceholder-вызовы, покрывающие [0, S_p), ДО
// любого чтения через sync root; сессия открыта в момент вызовов (порционная
// доставка, session=on; widening неприменим — change
// fix-cfapi-hydration-restart-rejected) и снята после; чтения нет — Hydrate
// на несуществующем пути завершился успехом.
func TestHydrateExplicitBeforeRead(t *testing.T) {
	h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4242}
	s, reg := newExplicitStore(h)
	const path = `Z:\nonexistent\sync-root\dehydrated.mov`

	if err := s.Hydrate(path); err != nil {
		t.Fatalf("Hydrate вернул ошибку (чтение через sync root на несуществующем пути — признак чтения): %v", err)
	}
	assertRangesCovered(t, "explicit hydrate", h.recordedCalls(), 96<<20)
	if len(h.recordedCalls()) != 2 {
		t.Errorf("вызовов CfHydratePlaceholder = %d, ожидается 2 (fanout F=2)", len(h.recordedCalls()))
	}
	// Сессия открыта в момент каждого вызова (fetch'и гидратации видны реестру).
	for i, in := range h.recordedInSession() {
		if !in {
			t.Errorf("вызов %d вне сессии явной гидратации (сессия обязана быть открыта ДО вызовов)", i)
		}
	}
	// Сессия снята после потока (реестр пуст).
	if reg.lookup(4242, 0) != nil {
		t.Error("сессия не снята после гидратации")
	}
}

// TestHydrateFailureSkipsRead — спека «Отказ явной гидратации»: любой
// отказ CfHydratePlaceholder — поток возвращает ошибку и НЕ читает контент
// через sync root (на несуществующем пути текст ошибки — гидратация, не
// ENOENT); короткое замыкание — соседние поддиапазоны отменяются; сессия
// снята.
func TestHydrateFailureSkipsRead(t *testing.T) {
	h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4243, callErr: errors.New("fake: hydrate rejected")}
	s, reg := newExplicitStore(h)
	const path = `Z:\nonexistent\sync-root\rejected.mov`

	err := s.Hydrate(path)
	if err == nil {
		t.Fatal("отказ CfHydratePlaceholder не дошёл до вызывающего")
	}
	if !strings.Contains(err.Error(), "fake: hydrate rejected") {
		t.Errorf("ошибка %v не содержит причины гидратации (путь несуществующий — ENOENT означал бы чтение)", err)
	}
	if len(h.recordedCalls()) == 0 {
		t.Error("вызовов гидратации нет")
	}
	if reg.lookup(4243, 0) != nil {
		t.Error("сессия не снята после отказа гидратации")
	}
}

// TestHydrateExplicitAlreadyHydrated — спека «Уже полностью гидратированный
// плейсхолдер»: OnDiskDataSize ≥ S_p — поток завершается без
// FETCH_DATA-джобов (вызовов CfHydratePlaceholder нет) и успешно.
func TestHydrateExplicitAlreadyHydrated(t *testing.T) {
	h := &hydrateHooks{size: 96 << 20, onDisk: 96 << 20, fileKey: 4244}
	s, reg := newExplicitStore(h)
	const path = `Z:\nonexistent\sync-root\hydrated.mov`

	if err := s.Hydrate(path); err != nil {
		t.Fatalf("Hydrate полностью гидратированного: %v", err)
	}
	if n := len(h.recordedCalls()); n != 0 {
		t.Errorf("вызовов CfHydratePlaceholder = %d, ожидается 0", n)
	}
	if reg.lookup(4244, 0) != nil {
		t.Error("сессия открыта для гидратированного плейсхолдера")
	}
}

// TestHydrationRangeSplit — спека «Крупный файл»: size > W и F ≥ 2 — ровно
// F поддиапазонов, длины ±1 байт, объединение точно [0, size); граничные
// случаи: fanout=1, размер не кратен fanout (остаток первому), fanout
// крупнее размера (по байту), size=0.
func TestHydrationRangeSplit(t *testing.T) {
	const W = hydrationBlock
	// Спека «Крупный файл»: 64 МиБ > W при F=2 — два поддиапазона по 32 МиБ.
	ranges := splitRanges(64<<20, 2, W)
	if len(ranges) != 2 {
		t.Fatalf("поддиапазонов = %d, ожидается 2", len(ranges))
	}
	assertRangesCovered(t, "64MiB/2", ranges, 64<<20)

	// Остаток не кратен fanout: 101 байт на 4 (блок 16) — длины 26,25,25,25 (±1).
	ranges = splitRanges(101, 4, 16)
	if len(ranges) != 4 {
		t.Fatalf("поддиапазонов = %d, ожидается 4", len(ranges))
	}
	assertRangesCovered(t, "101/4", ranges, 101)

	// fanout=1 — единственный поддиапазон.
	assertRangesCovered(t, "fanout=1", splitRanges(96<<20, 1, W), 96<<20)
	// fanout крупнее размера — по одному байту на поддиапазон (размер
	// крупнее блока).
	assertRangesCovered(t, "3/8", splitRanges(3, 8, 1), 3)
	// size=0 — покрытия нет.
	assertRangesCovered(t, "empty", splitRanges(0, 4, W), 0)
}

// TestHydrationRangeSplitSmall — спека «Малый файл»: size ≤ W —
// единственный CfHydratePlaceholder-вызов покрывает [0, placeholderSize),
// независимо от fanout.
func TestHydrationRangeSplitSmall(t *testing.T) {
	if ranges := splitRanges(1<<20, 8, hydrationBlock); len(ranges) != 1 || ranges[0] != [2]int64{0, 1 << 20} {
		t.Fatalf("splitRanges(1MiB, fanout=8) = %v, ожидается [[0,1MiB)]", ranges)
	}
	// Сквозной сценарий osStore: один вызов, точное покрытие.
	h := &hydrateHooks{size: 1 << 20, onDisk: 0, fileKey: 4245}
	s, _ := newExplicitStore(h)
	s.fanout = 8 // малый файл — fanout значения не имеет
	if err := s.Hydrate(`Z:\nonexistent\sync-root\small.mov`); err != nil {
		t.Fatalf("Hydrate малого файла: %v", err)
	}
	assertRangesCovered(t, "small", h.recordedCalls(), 1<<20)
	if len(h.recordedCalls()) != 1 {
		t.Errorf("вызовов = %d, ожидается 1", len(h.recordedCalls()))
	}
}

// TestHydrationSummaryLog — спека «Завершённый поток» (T7): ровно одна
// HYDRATE_SUMMARY на поток явной гидратации с полями пути, размера, числа
// поддиапазонов, длительности, обслуженных джобов, RESTART'ов, флага
// расширения и результата; ошибка — result=err с текстом.
func TestHydrationSummaryLog(t *testing.T) {
	hook := diagHook(t)
	h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4246}
	s, _ := newExplicitStore(h)
	const path = `Z:\nonexistent\sync-root\summary.mov`

	if err := s.Hydrate(path); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	ok := fetchLines(hook, "HYDRATE_SUMMARY", "path="+path)
	if len(ok) != 1 {
		t.Fatalf("HYDRATE_SUMMARY записей = %d, ожидается 1: %v", len(ok), fetchLines(hook, "HYDRATE_SUMMARY"))
	}
	line := ok[0]
	for _, key := range []string{
		"size=100663296", // S_p
		"ranges=2",       // поддиапазоны F=2
		"dur=",           // длительность
		"jobs=0",         // обслуженных джобов (в юните fetch'ей нет)
		"restarts=0",     // RESTART'ов
		"widening=na",    // расширение к потоку osStore.Hydrate неприменимо (change fix-cfapi-hydration-restart-rejected)
		"result=ok",      // результат
	} {
		if !strings.Contains(line, key) {
			t.Errorf("summary без %q: %s", key, line)
		}
	}

	// Ошибочный поток: ровно ещё одна запись, result=err и текст ошибки; тот
	// же набор ключей, что у успешной записи (поток osStore.Hydrate:
	// restarts=0, widening=na).
	h.callErr = errors.New("fake: summary failure")
	if err := s.Hydrate(path); err == nil {
		t.Fatal("второй Hydrate должен вернуть ошибку")
	}
	errLines := fetchLines(hook, "HYDRATE_SUMMARY", "result=err")
	if len(errLines) != 1 {
		t.Fatalf("HYDRATE_SUMMARY result=err записей = %d, ожидается 1", len(errLines))
	}
	for _, key := range []string{
		"size=100663296", // S_p
		"ranges=2",       // поддиапазоны F=2
		"dur=",           // длительность
		"jobs=0",         // обслуженных джобов (в юните fetch'ей нет)
		"restarts=0",     // RESTART'ов
		"widening=na",    // расширение к потоку osStore.Hydrate неприменимо (change fix-cfapi-hydration-restart-rejected)
		"result=err",     // результат
	} {
		if !strings.Contains(errLines[0], key) {
			t.Errorf("summary ошибки без %q: %s", key, errLines[0])
		}
	}
	if !strings.Contains(errLines[0], "fake: summary failure") {
		t.Errorf("summary ошибки без err=текста: %s", errLines[0])
	}
}

// TestOsStoreHydrateRanges — спека «Гидратация только диапазонов
// продолжения» (change fix-cfapi-whole-file-resume, итерация 3, design.md
// D27): HydrateRanges вызывает hydratePlaceholder ровно для переданных
// диапазонов (без splitRanges), сессия открыта в момент вызовов и снята,
// HYDRATE_SUMMARY с ranges=len(rngs) и result=ok; пустой список — ни одного
// вызова и ни одной записи; отказ диапазона — result=err, ошибка до
// вызывающего; отказ замера размера — result=err с обёрткой
// `placeholder size <path>:` (как у Hydrate), ни одного вызова.
func TestOsStoreHydrateRanges(t *testing.T) {
	rangesEq := func(got, want [][2]int64) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	t.Run("веер по переданным диапазонам", func(t *testing.T) {
		hook := diagHook(t)
		h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4250}
		s, reg := newExplicitStore(h)
		const path = `Z:\nonexistent\sync-root\ranges.mov`
		rngs := [][2]int64{{8 << 20, 24 << 20}, {64 << 20, 80 << 20}}

		if err := s.HydrateRanges(path, rngs); err != nil {
			t.Fatalf("HydrateRanges: %v", err)
		}
		calls := h.recordedCalls()
		// Порядок завершения горутин веера недетерминирован — сортируем копию.
		sorted := append([][2]int64(nil), calls...)
		for i := 1; i < len(sorted); i++ {
			for j := i; j > 0 && sorted[j][0] < sorted[j-1][0]; j-- {
				sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
			}
		}
		if !rangesEq(sorted, rngs) {
			t.Fatalf("вызовы = %v, ожидается ровно %v (без splitRanges)", sorted, rngs)
		}
		// Сессия открыта в момент каждого вызова (порционная доставка).
		for i, in := range h.recordedInSession() {
			if !in {
				t.Errorf("вызов %d вне сессии явной гидратации", i)
			}
		}
		// Сессия снята после потока.
		if reg.lookup(4250, 8<<20) != nil {
			t.Error("сессия не снята после HydrateRanges")
		}
		// HYDRATE_SUMMARY того же формата: ranges = число переданных.
		ok := fetchLines(hook, "HYDRATE_SUMMARY", "path="+path)
		if len(ok) != 1 {
			t.Fatalf("HYDRATE_SUMMARY записей = %d, ожидается 1: %v", len(ok), fetchLines(hook, "HYDRATE_SUMMARY"))
		}
		for _, key := range []string{"size=100663296", "ranges=2", "jobs=0", "restarts=0", "widening=na", "result=ok"} {
			if !strings.Contains(ok[0], key) {
				t.Errorf("summary без %q: %s", key, ok[0])
			}
		}
	})

	t.Run("пустой список", func(t *testing.T) {
		hook := diagHook(t)
		h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4251}
		s, _ := newExplicitStore(h)
		const path = `Z:\nonexistent\sync-root\ranges-empty.mov`

		if err := s.HydrateRanges(path, nil); err != nil {
			t.Fatalf("HydrateRanges(nil) = %v, ожидается nil", err)
		}
		if n := len(h.recordedCalls()); n != 0 {
			t.Errorf("вызовов hydratePlaceholder = %d, ожидается 0", n)
		}
		if n := len(fetchLines(hook, "HYDRATE_SUMMARY", "path="+path)); n != 0 {
			t.Errorf("HYDRATE_SUMMARY записей = %d, ожидается 0 (пустой список — без записей)", n)
		}
	})

	t.Run("отказ диапазона", func(t *testing.T) {
		hook := diagHook(t)
		h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4252, callErr: errors.New("fake: range rejected")}
		s, reg := newExplicitStore(h)
		const path = `Z:\nonexistent\sync-root\ranges-err.mov`

		err := s.HydrateRanges(path, [][2]int64{{0, 16 << 20}, {32 << 20, 48 << 20}})
		if err == nil {
			t.Fatal("отказ hydratePlaceholder не дошёл до вызывающего")
		}
		if !strings.Contains(err.Error(), "fake: range rejected") {
			t.Errorf("ошибка %v не содержит причины диапазона", err)
		}
		if len(h.recordedCalls()) == 0 {
			t.Error("вызовов гидратации нет")
		}
		if reg.lookup(4252, 0) != nil {
			t.Error("сессия не снята после отказа")
		}
		errLines := fetchLines(hook, "HYDRATE_SUMMARY", "path="+path)
		if len(errLines) != 1 || !strings.Contains(errLines[0], "ranges=2") || !strings.Contains(errLines[0], "result=err") {
			t.Fatalf("summary отказа = %v, ожидается одна запись ranges=2 result=err", errLines)
		}
		if !strings.Contains(errLines[0], "fake: range rejected") {
			t.Errorf("summary отказа без err=текста: %s", errLines[0])
		}
	})

	// Отказ замера размера (та же обёртка, что у Hydrate): ошибка с причиной
	// и путём до вызывающего, веера нет, ровно одна запись result=err.
	t.Run("отказ замера размера", func(t *testing.T) {
		hook := diagHook(t)
		h := &hydrateHooks{size: 96 << 20, onDisk: 0, fileKey: 4253, sizeErr: errors.New("fake: lstat failed")}
		s, reg := newExplicitStore(h)
		const path = `Z:\nonexistent\sync-root\ranges-sizeerr.mov`

		err := s.HydrateRanges(path, [][2]int64{{0, 16 << 20}, {32 << 20, 48 << 20}})
		if err == nil {
			t.Fatal("отказ замера размера не дошёл до вызывающего")
		}
		if !strings.Contains(err.Error(), "placeholder size "+path+":") || !strings.Contains(err.Error(), "fake: lstat failed") {
			t.Errorf("ошибка %v не содержит обёртки placeholder size и причины", err)
		}
		if n := len(h.recordedCalls()); n != 0 {
			t.Errorf("вызовов hydratePlaceholder = %d, ожидается 0 (веер не начинался)", n)
		}
		if reg.lookup(4253, 0) != nil {
			t.Error("сессия открыта для потока без веера")
		}
		errLines := fetchLines(hook, "HYDRATE_SUMMARY", "path="+path)
		if len(errLines) != 1 || !strings.Contains(errLines[0], "result=err") {
			t.Fatalf("summary отказа размера = %v, ожидается ровно одна запись result=err", errLines)
		}
		if !strings.Contains(errLines[0], "fake: lstat failed") {
			t.Errorf("summary отказа без err=текста: %s", errLines[0])
		}
	})
}
