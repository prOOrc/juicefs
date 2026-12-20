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

// Тесты инварианта потока агрегации, first-touch чанка, intent по попаданию
// в буфер и сброса на дегидратацию (change fix-cfapi-readahead-stale-stream):
// имена тестов — строки Verified-by дельты
// specs/domain-cfapi-provider/spec.md один в один. Харнесс существующий, без
// правок: aggTestBackend/aggTestFile/aggServe/aggState/aggBuffers
// (fetchagg_test.go), waitFor/patternBytes (fetch_test.go), logCapture
// (provider_test.go), notifyJournalTestProvider (ingest_test.go). Записи
// FETCH_AGG проверяются разностью хук-счётчиков: базовая линия снимается до
// фазы, хуки пакета не снимаются.
//
// mutate_test_job_number: 32
package cfprovider

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta"
)

// aggStreamWin — снимок окна для тестов потока (под a.mu).
type aggStreamWin struct {
	off, end, filled int64
	seqEnd           int64
	touched, dead    bool
	refs             int
}

// aggStreamSnap — снимок состояния потока файла (под a.mu).
type aggStreamSnap struct {
	exists  bool
	cursor  int64
	filling bool
	fillWin int64 // off окна-цели фона; -1 — цели нет
	windows []aggStreamWin
}

// aggStream — снимок состояния потока файла (белый ящик, под a.mu).
func aggStream(a *fetchAggregator, key int64) aggStreamSnap {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.files[key]
	if !ok {
		return aggStreamSnap{fillWin: -1}
	}
	s := aggStreamSnap{exists: true, cursor: f.cursor, filling: f.filling, fillWin: -1}
	if f.fillWin != nil {
		s.fillWin = f.fillWin.off
	}
	for _, w := range f.windows {
		s.windows = append(s.windows, aggStreamWin{off: w.off, end: w.off + w.size, filled: w.filled, seqEnd: w.seqEnd, touched: w.touched, dead: w.dead, refs: w.refs})
	}
	return s
}

// aggCursor — курсор файла (под a.mu); -1 — состояния нет.
func aggCursor(a *fetchAggregator, key int64) int64 {
	s := aggStream(a, key)
	if !s.exists {
		return -1
	}
	return s.cursor
}

// streamWinAt — окно с данным off из снимка потока (ok=false — окна нет).
func streamWinAt(s aggStreamSnap, off int64) (aggStreamWin, bool) {
	for _, w := range s.windows {
		if w.off == off {
			return w, true
		}
	}
	return aggStreamWin{}, false
}

// windowOffs — off живых окон файла (под a.mu; nil — состояния нет).
func windowOffs(a *fetchAggregator, key int64) []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, ok := a.files[key]
	if !ok {
		return nil
	}
	offs := make([]int64, 0, len(f.windows))
	for _, w := range f.windows {
		offs = append(offs, w.off)
	}
	return offs
}

// offsEqual — множества off окон совпадают (порядок не важен).
func offsEqual(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	for _, g := range got {
		found := false
		for _, w := range want {
			if g == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// TestFetchAggStaleCursorLazyReaderGetsFill — регрессия F2 (сценарий «Первый
// lazy-читатель после явной гидратации едет на поезде»): курсор уведён к EOF
// «явной гидратацией» — первый lazy-читатель 4 КиБ получает перенос потока,
// first-touch, intent по попаданию и RA-окна; данные всех джоб байт-в-байт.
func TestFetchAggStaleCursorLazyReaderGetsFill(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	const (
		key = int64(96)
		ino = uint64(96)
	)
	const mib = int64(1) << 20
	backend := &aggTestBackend{files: map[string][]byte{"/stale.bin": patternBytes(int(48 * mib))}}
	data := backend.files["/stale.bin"]
	hook := &logCapture{}
	logger.AddHook(hook)

	// «Явная гидратация»: джобы 1 МиБ с шагом 8 МиБ и хвост с 39 МиБ (до
	// конца файла 40 МиБ) — курсор уходит на EOF.
	for _, off := range []int64{0, 8 * mib, 16 * mib, 24 * mib, 32 * mib} {
		dst, oc := aggServe(a, backend, "/stale.bin", key, ino, off, mib)
		if oc != aggOpened {
			t.Fatalf("явная джоба off=%d: outcome=%d, ожидается aggOpened", off, oc)
		}
		if !bytes.Equal(dst, data[off:off+mib]) {
			t.Fatalf("явная джоба off=%d: данные не совпали с backend", off)
		}
	}
	dst, oc := aggServe(a, backend, "/stale.bin", key, ino, 39*mib, mib)
	if oc != aggOpened {
		t.Fatalf("хвостовая явная джоба: outcome=%d, ожидается aggOpened", oc)
	}
	if !bytes.Equal(dst, data[39*mib:40*mib]) {
		t.Fatal("хвостовая явная джоба: данные не совпали с backend")
	}
	if c := aggCursor(a, key); c != 40*mib {
		t.Fatalf("курсор = %d, ожидается 41943040 (EOF явной гидратации)", c)
	}
	// Фоны явной гидратации дочитывают свои окна.
	waitFor(t, func() bool { return !aggStream(a, key).filling })

	baseExt := a.snapshot().Extends
	baseFill := a.snapshot().FillBytes
	baseRewinds := hook.count("event=stream-rewind")

	// Первый lazy-читатель: 2048 джоб len=4096 подряд от 0.
	const lazyJobs = 2048
	for i := 0; i < lazyJobs; i++ {
		off := int64(i) * 4096
		dst, oc := aggServe(a, backend, "/stale.bin", key, ino, off, 4096)
		if oc == aggMiss {
			t.Fatalf("lazy-джоба %d (off=%d): aggMiss", i, off)
		}
		if !bytes.Equal(dst, data[off:off+4096]) {
			t.Fatalf("lazy-джоба %d (off=%d): данные не совпали с backend", i, off)
		}
	}

	s := a.snapshot()
	if s.Misses != 0 {
		t.Errorf("misses = %d, ожидается 0 (читатель едет поездом, без монолитов)", s.Misses)
	}
	if d := s.Extends - baseExt; d > 4 {
		t.Errorf("синхронных продлений читателя = %d, ожидается ≤ 4 (якорь, перенос+first-touch, якорь и first-touch RA-окна)", d)
	}
	if s.Rewinds != 1 {
		t.Errorf("rewinds = %d, ожидается 1 (ровно один перенос потока)", s.Rewinds)
	}
	if n := hook.count("event=stream-rewind") - baseRewinds; n != 1 {
		t.Errorf("записей event=stream-rewind = %d, ожидается 1", n)
	}
	if n := hook.count("from=41943040 to=8192"); n != 1 {
		t.Errorf("записей переноса с from=41943040 to=8192 = %d, ожидается 1", n)
	}
	wantRA := fetchAggReadAheadStartedText(ino, 65536)
	if hook.count(wantRA) == 0 {
		t.Errorf("нет записи %q — first-touch и intent по попаданию не довели читателя до фона", wantRA)
	}

	// Фон дочитывает окна поезда читателя.
	waitFor(t, func() bool { return !aggStream(a, key).filling })
	s = a.snapshot()
	if d := s.FillBytes - baseFill; d < 7*mib {
		t.Errorf("fillBytes читателя = %d, ожидается ≥ 7 МиБ (фон окон [0,4МиБ) и [4МиБ,8МиБ))", d)
	}
	st := aggStream(a, key)
	win0, win4 := false, false
	for _, w := range st.windows {
		if w.off >= 16*mib {
			t.Errorf("окно поезда явной гидратации off=%d осталось живым после переноса", w.off)
		}
		if w.off == 0 || w.off == 4*mib {
			if w.filled != w.end-w.off {
				t.Errorf("окно off=%d не дочитано фоном: filled=%d end=%d", w.off, w.filled, w.end)
			}
		}
		if w.off == 0 {
			win0 = true
		}
		if w.off == 4*mib {
			win4 = true
		}
	}
	if !win0 {
		t.Error("окно [0, 4 МиБ) потока читателя отсутствует")
	}
	if !win4 {
		t.Error("RA-окно [4 МиБ, 8 МиБ) не создано")
	}
}

// TestFetchAggBackwardStreamRewindTable — таблица детекта переноса потока
// (сценарии «Продолжение позади курсора переносит поток», «Чтение без
// продолжения поток не переносит», «Продолжение не позади курсора поток не
// переносит», «Кулдаун переносов», «Перенос потока виден одной записью без
// шторма»): каждый кейс — свежий агрегатор; run выполняет джобы и
// промежуточные проверки, затем — общие проверки кейса.
func TestFetchAggBackwardStreamRewindTable(t *testing.T) {
	const (
		key = int64(97)
		ino = uint64(97)
	)
	const mib = int64(1) << 20
	hook := &logCapture{}
	logger.AddHook(hook)

	// serveJob — джоба с проверкой исхода (не монолит) и данных.
	serveJob := func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, off, length int64) {
		t.Helper()
		dst, oc := aggServe(a, backend, "/rewind.bin", key, ino, off, length)
		if oc == aggMiss {
			t.Fatalf("джоба off=%d: aggMiss", off)
		}
		if !bytes.Equal(dst, backend.files["/rewind.bin"][off:off+length]) {
			t.Fatalf("джоба off=%d: данные не совпали с backend", off)
		}
	}
	// hitsTo — попадания в префикс окна [0, B) до seqEnd (frontier 69632).
	hitsTo := func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
		t.Helper()
		for off := int64(8192); off <= 65536; off += 4096 {
			serveJob(t, a, backend, off, 4096)
		}
	}

	type rewindCase struct {
		name     string
		tune     func(*aggOptions)
		run      func(t *testing.T, a *fetchAggregator, backend *aggTestBackend)
		cursor   int64   // ожидаемый курсор в конце кейса
		offs     []int64 // ожидаемые off живых окон
		rewinds  int64
		logDelta int    // дельта записей event=stream-rewind
		logSub   string // подстрока единственной записи ("" — не проверять)
	}
	cases := []rewindCase{
		{
			name: "продолжение позади курсора — перенос",
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 16*mib, 4096)
				serveJob(t, a, backend, 24*mib, 4096)
				serveJob(t, a, backend, 4096, 4096)
			},
			cursor:   8192,
			offs:     []int64{0},
			rewinds:  1,
			logDelta: 1,
			logSub:   "from=25169920 to=8192 windows=2",
		},
		{
			name: "окна позади сохраняются",
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 4*mib+8192, 4096)
				serveJob(t, a, backend, 24*mib, 4096)
				serveJob(t, a, backend, 4*mib+12288, 4096)
			},
			cursor:   4*mib + 16384,
			offs:     []int64{0, 4*mib + 8192},
			rewinds:  1,
			logDelta: 1,
			logSub:   "from=25169920 to=4210688 windows=1",
		},
		{
			name: "разрыв позади курсора — без переноса",
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 16*mib, 4096)
				serveJob(t, a, backend, 8192, 4096)
			},
			cursor:   16*mib + 4096,
			offs:     []int64{0, 16 * mib},
			rewinds:  0,
			logDelta: 0,
		},
		{
			name: "повторное чтение — без переноса",
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 16*mib, 4096)
				dst, oc := aggServe(a, backend, "/rewind.bin", key, ino, 0, 4096)
				if oc != aggHit {
					t.Fatalf("повторная джоба: outcome=%d, ожидается aggHit", oc)
				}
				if !bytes.Equal(dst, backend.files["/rewind.bin"][:4096]) {
					t.Fatal("повторная джоба: данные не совпали с backend")
				}
			},
			cursor:   16*mib + 4096,
			offs:     []int64{0, 16 * mib},
			rewinds:  0,
			logDelta: 0,
		},
		{
			name: "продолжение не позади курсора — без переноса",
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 4096, 4096)
			},
			cursor:   8192,
			offs:     []int64{0},
			rewinds:  0,
			logDelta: 0,
		},
		{
			name: "кулдаун",
			tune: func(opt *aggOptions) {
				opt.rewindCooldown = 400 * time.Millisecond
			},
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				// Пока окно голодно (перенос заблокирован кулдауном), фон не
				// запускается — без предохранителя «не целиком позади курсора»
				// в fillDueLocked каждое попадание давало бы startFill с
				// пустой целью и запись read-ahead-started (design.md D4).
				baseRA := hook.count("event=read-ahead-started")
				baseFill := a.snapshot().FillBytes
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 16*mib, 4096)
				serveJob(t, a, backend, 4096, 4096)   // перенос #1
				serveJob(t, a, backend, 16*mib, 4096) // новый якорь, курсор вперёд
				hitsTo(t, a, backend)                 // попадания до фронтира 69632
				serveJob(t, a, backend, 69632, 4096)  // в интервале кулдауна — без переноса
				if n := hook.count("event=read-ahead-started") - baseRA; n != 0 {
					t.Errorf("голодное окно запустило фон: записей read-ahead-started = %d, ожидается 0", n)
				}
				if d := a.snapshot().FillBytes - baseFill; d != 0 {
					t.Errorf("прирост fillBytes = %d, ожидается 0 (фон не запускается)", d)
				}
				if s := a.snapshot(); s.Rewinds != 1 {
					t.Fatalf("в интервале кулдауна: rewinds = %d, ожидается 1", s.Rewinds)
				}
				if c := aggCursor(a, key); c != 16*mib+4096 {
					t.Fatalf("в интервале кулдауна: курсор = %d, ожидается %d", c, 16*mib+4096)
				}
				if offs := windowOffs(a, key); !offsEqual(offs, []int64{0, 16 * mib}) {
					t.Fatalf("в интервале кулдауна: окна = %v, ожидается [0, 16 МиБ]", offs)
				}
				time.Sleep(450 * time.Millisecond)
				serveJob(t, a, backend, 73728, 4096) // кулдаун истёк — перенос #2
			},
			cursor:   77824,
			offs:     []int64{0},
			rewinds:  2,
			logDelta: 1, // повторная запись ограничена rewindLogEvery
		},
		{
			name: "ограничение записи",
			tune: func(opt *aggOptions) {
				opt.rewindCooldown = 0
				opt.rewindLogEvery = time.Hour
				opt.intentBytes = 1 << 30
			},
			run: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend) {
				serveJob(t, a, backend, 0, 4096)
				serveJob(t, a, backend, 16*mib, 4096)
				serveJob(t, a, backend, 4096, 4096) // #1
				hitsTo(t, a, backend)               // попадания до фронтира 69632
				serveJob(t, a, backend, 16*mib, 4096)
				serveJob(t, a, backend, 69632, 4096) // #2
				serveJob(t, a, backend, 16*mib, 4096)
				serveJob(t, a, backend, 73728, 4096) // #3
			},
			cursor:   77824,
			offs:     []int64{0},
			rewinds:  3,
			logDelta: 1, // записи #2 и #3 ограничены rewindLogEvery
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			opt := defaultAggOptions()
			if tc.tune != nil {
				tc.tune(&opt)
			}
			a := newFetchAggregator(opt)
			t.Cleanup(a.resetAll)
			backend := &aggTestBackend{files: map[string][]byte{"/rewind.bin": patternBytes(int(48 * mib))}}
			baseRews := a.snapshot().Rewinds
			baseLogs := hook.count("event=stream-rewind")

			tc.run(t, a, backend)

			if s := a.snapshot(); s.Rewinds-baseRews != tc.rewinds {
				t.Errorf("rewinds = %d, ожидается %d", s.Rewinds-baseRews, tc.rewinds)
			}
			if n := hook.count("event=stream-rewind") - baseLogs; n != tc.logDelta {
				t.Errorf("записей event=stream-rewind = %d, ожидается %d", n, tc.logDelta)
			}
			if c := aggCursor(a, key); c != tc.cursor {
				t.Errorf("курсор = %d, ожидается %d", c, tc.cursor)
			}
			if offs := windowOffs(a, key); !offsEqual(offs, tc.offs) {
				t.Errorf("окна = %v, ожидается %v", offs, tc.offs)
			}
			if tc.logSub != "" {
				if n := hook.count(tc.logSub); n != 1 {
					t.Errorf("записей с подстрокой %q = %d, ожидается 1", tc.logSub, n)
				}
			}
		})
	}
}

// TestFetchAggRewindWithStaleFillAndReArm — сценарии «Перенос при живом
// фон-заполнении» и «Окно с подтверждённым intent снова получает фон»:
// джоба-продолжение при живом чужом фоне обслуживается синхронным
// продлением (не монолитом), чужое окно выводится, фон выходит сам и буфер
// освобождает; окно потока с подтверждённым intent после переноса снова
// цель фона — без синхронного чанка.
func TestFetchAggRewindWithStaleFillAndReArm(t *testing.T) {
	const (
		key = int64(98)
		ino = uint64(98)
	)
	const mib = int64(1) << 20
	hook := &logCapture{}
	logger.AddHook(hook)

	// Фаза A — перенос при живом чужом фоне.
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{"/rearm.bin": patternBytes(int(32 * mib))}}
	baseRewinds := hook.count("event=stream-rewind")

	if _, oc := aggServe(a, backend, "/rearm.bin", key, ino, 0, 4096); oc != aggOpened {
		t.Fatalf("якорь окна потока: outcome=%d", oc)
	}
	if _, oc := aggServe(a, backend, "/rearm.bin", key, ino, 16*mib, 32<<10); oc != aggOpened {
		t.Fatalf("якорь чужого окна: outcome=%d", oc)
	}
	// Гейт чтения с 17 МиБ: синхронный чанк (off < 17 МиБ) читается, фон
	// встаёт на гейте.
	gate := backend.openedOf("/rearm.bin").setGate(17 * mib)
	if _, oc := aggServe(a, backend, "/rearm.bin", key, ino, 16*mib+32<<10, 32<<10); oc != aggExtended {
		t.Fatalf("intent-джоба: outcome=%d, ожидается aggExtended", oc)
	}
	waitFor(t, func() bool {
		st := aggStream(a, key)
		if !st.filling {
			return false
		}
		w, ok := streamWinAt(st, 16*mib)
		return ok && w.off+w.filled >= 17*mib
	})
	// Фон обязан быть УЖЕ внутри Pread чужого окна (5-й вызов Pread хэндла —
	// счётчик растёт на входе, до гейта): иначе перенос возможен до пина
	// (refs=0), и оба исхода законны, а тест кодирует ровно один — буфер
	// выведенного окна остаётся у живого владельца.
	waitFor(t, func() bool { return backend.openedOf("/rearm.bin").preadCalls() == 5 })
	if w, ok := streamWinAt(aggStream(a, key), 16*mib); !ok || w.refs != 1 {
		t.Fatalf("фон не запиновал чужое окно: ok=%v refs=%d", ok, w.refs)
	}

	// Джоба-продолжение в окне, целиком позади курсора: перенос при живом
	// фоне + синхронное продление (НЕ монолит). Фон на гейте удерживает
	// мьютекс хэндла (порция <= одной — в проде ~0.4 с), поэтому джоба
	// подаётся параллельно: перенос выполняется веткой f.filling в
	// serveCovered ДО её Pread, отпущенный гейт завершает порцию фона, и
	// джоба дообслуживается — «после отпускания фон-заполнение завершилось
	// само» (сценарий спеки).
	type rewindJob struct {
		dst []byte
		oc  aggOutcome
	}
	jobDone := make(chan rewindJob, 1)
	go func() {
		dst, oc := aggServe(a, backend, "/rearm.bin", key, ino, 4096, 4096)
		jobDone <- rewindJob{dst: dst, oc: oc}
	}()
	// Перенос уже выполнен (до Pread джобы): курсор перенесён, чужое окно
	// выведено.
	waitFor(t, func() bool {
		s := aggStream(a, key)
		return s.cursor == 8192 && offsEqual(windowOffs(a, key), []int64{0})
	})
	// I12: перенос НЕ отменяет фон — при закрытом гейте фон обязан
	// оставаться живым (на мутанте fillCancel фона он выходит сразу).
	i12Deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(i12Deadline) {
		if !aggStream(a, key).filling {
			t.Error("фон отменён/вышел при переносе (I12: rewind не вызывает fillCancel)")
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Фон выходит сам по dead-окну и освобождает его буфер; хэндл отпускается
	// — джоба завершает синхронное продление.
	close(gate)
	rj := <-jobDone
	if rj.oc != aggExtended {
		t.Fatalf("джоба-продолжение при живом фоне: outcome=%d, ожидается aggExtended", rj.oc)
	}
	if !bytes.Equal(rj.dst, backend.files["/rearm.bin"][4096:8192]) {
		t.Fatal("джоба-продолжение: данные не совпали с backend")
	}
	if st := aggStream(a, key); st.cursor != 8192 {
		t.Errorf("курсор = %d, ожидается 8192 (конец джобы-продолжения)", st.cursor)
	}
	if !offsEqual(windowOffs(a, key), []int64{0}) {
		t.Errorf("окна = %v, ожидается [0] (чужое окно выведено)", windowOffs(a, key))
	}
	if s := a.snapshot(); s.Rewinds != 1 {
		t.Errorf("rewinds = %d, ожидается 1", s.Rewinds)
	}
	if n := hook.count("event=stream-rewind") - baseRewinds; n != 1 {
		t.Errorf("записей event=stream-rewind = %d, ожидается 1", n)
	}

	waitFor(t, func() bool { return !aggStream(a, key).filling })
	if bufCount, free := aggBuffers(a); bufCount != 2 || free != 1 {
		t.Errorf("буферы: live=%d free=%d, ожидается 2/1 (буфер чужого окна освобождён фоном)", bufCount, free)
	}
	if w, ok := streamWinAt(aggStream(a, key), 0); !ok || w.filled != 69632 {
		t.Errorf("окно [0, 4 МиБ): filled=%d (ok=%v), ожидается 69632 (first-touch перенесённой джобы)", w.filled, ok)
	}

	// Фаза B — перезапуск фона окна с подтверждённым intent после переноса.
	// Малая порция фона ограничивает забег фона по окну [0, 4 МиБ), пока
	// курсор не уведён: префикс окна к моменту цикла попаданий — порядка
	// 320–576 КиБ (чанк 256 КиБ + <= одной порции), иначе фронт extensions
	// уезжал бы за пределы разумного числа джоб и зависел от темпа фона.
	bOpt := defaultAggOptions()
	bOpt.fillPortion = 256 << 10
	a2 := newFetchAggregator(bOpt)
	t.Cleanup(a2.resetAll)
	backend2 := &aggTestBackend{files: map[string][]byte{"/rearm2.bin": patternBytes(int(32 * mib))}}
	serveB := func(t *testing.T, off, length int64) {
		t.Helper()
		dst, oc := aggServe(a2, backend2, "/rearm2.bin", key, ino, off, length)
		if oc == aggMiss {
			t.Fatalf("джоба off=%d: aggMiss", off)
		}
		if !bytes.Equal(dst, backend2.files["/rearm2.bin"][off:off+length]) {
			t.Fatalf("джоба off=%d: данные не совпали с backend", off)
		}
	}
	serveB(t, 0, 32<<10)
	serveB(t, 32<<10, 32<<10) // intent: чанк 256 КиБ + старт фона
	serveB(t, 16*mib, 4096)   // курсор уходит за конец окна [0, 4 МиБ)
	waitFor(t, func() bool { return !aggStream(a2, key).filling })
	if w, ok := streamWinAt(aggStream(a2, key), 0); !ok || w.filled >= w.end {
		t.Fatalf("окно [0, 4 МиБ) не должно быть завершено: filled=%d end=%d (ok=%v)", w.filled, w.end, ok)
	}

	// Джобы-продолжения от 65536: попадания в префикс, затем перенос — фон
	// перезапускается на окно потока без синхронного чанка. Цикл ограничен
	// концом окна (1008 джоб): за его пределами джобы якорят новые окна,
	// и переноса в окне [0, 4 МиБ) не будет.
	baseSync := a2.snapshot().SyncReadBytes
	rewinds := int64(0)
	jobs := 0
	for off := int64(65536); off < 4*mib && jobs < 1008; off, jobs = off+4096, jobs+1 {
		serveB(t, off, 4096)
		if s := a2.snapshot(); s.Rewinds > 0 {
			rewinds = s.Rewinds
			break
		}
	}
	if rewinds != 1 {
		t.Fatalf("rewinds = %d после %d джоб, ожидается 1", rewinds, jobs)
	}
	if d := a2.snapshot().SyncReadBytes - baseSync; d > 64<<10 {
		t.Errorf("прирост синхронных байт = %d, ожидается ≤ 64 КиБ (перезапуск фона без синхронного чанка)", d)
	}
	st2 := aggStream(a2, key)
	if !st2.filling {
		t.Error("фон не перезапущен после переноса окна с подтверждённым intent")
	}
	if st2.fillWin != 0 {
		t.Errorf("цель фона = %d, ожидается 0 (окно потока)", st2.fillWin)
	}
	waitFor(t, func() bool {
		w, ok := streamWinAt(aggStream(a2, key), 0)
		return ok && w.filled == w.end
	})
}

// TestFetchAggFirstTouchChunkTable — сценарии «Вторая подряд-идущая мелкая
// джоба читает чанк 64 КиБ», «Разовые чтения first-touch не запускают» и
// «Джобы от 16 КиБ first-touch не получают»: каждый кейс — свежий
// агрегатор; для кейсов без запуска фона intent-порог отодвинут.
func TestFetchAggFirstTouchChunkTable(t *testing.T) {
	const (
		key = int64(99)
		ino = uint64(99)
	)
	const mib = int64(1) << 20
	type jobPair struct{ off, length int64 }
	type firstTouchCase struct {
		name      string
		noIntent  bool // opt.intentBytes = 1<<30 (фон заведомо не стартует)
		fileBytes int
		jobs      []jobPair
		check     func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome)
	}
	cases := []firstTouchCase{
		{
			name:      "4 КиБ",
			fileBytes: int(8 * mib),
			jobs:      []jobPair{{0, 4096}, {4096, 4096}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if f := backend.openedOf("/ft.bin"); f.preadCalls() != 2 {
					t.Errorf("preadCalls = %d, ожидается 2 (якорь + один чанк)", f.preadCalls())
				}
				if f := backend.openedOf("/ft.bin"); f.bytesRead() != 69632 {
					t.Errorf("bytesRead = %d, ожидается 69632", f.bytesRead())
				}
				if w, ok := streamWinAt(aggStream(a, key), 0); !ok || w.filled != 69632 {
					t.Errorf("filled = %d (ok=%v), ожидается 69632", w.filled, ok)
				}
				if s := a.snapshot(); s.FirstTouches != 1 {
					t.Errorf("firstTouch = %d, ожидается 1", s.FirstTouches)
				}
			},
		},
		{
			name:      "8 КиБ",
			fileBytes: int(8 * mib),
			jobs:      []jobPair{{0, 8192}, {8192, 8192}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if f := backend.openedOf("/ft.bin"); f.preadCalls() != 2 {
					t.Errorf("preadCalls = %d, ожидается 2", f.preadCalls())
				}
				if f := backend.openedOf("/ft.bin"); f.bytesRead() != 73728 {
					t.Errorf("bytesRead = %d, ожидается 73728", f.bytesRead())
				}
				if w, ok := streamWinAt(aggStream(a, key), 0); !ok || w.filled != 73728 {
					t.Errorf("filled = %d (ok=%v), ожидается 73728", w.filled, ok)
				}
				if s := a.snapshot(); s.FirstTouches != 1 {
					t.Errorf("firstTouch = %d, ожидается 1", s.FirstTouches)
				}
			},
		},
		{
			name:      "16 КиБ — без first-touch",
			fileBytes: int(8 * mib),
			jobs:      []jobPair{{0, 16384}, {16384, 16384}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if f := backend.openedOf("/ft.bin"); f.bytesRead() != 32768 {
					t.Errorf("bytesRead = %d, ожидается 32768 (только диапазоны джоб)", f.bytesRead())
				}
				if s := a.snapshot(); s.FirstTouches != 0 {
					t.Errorf("firstTouch = %d, ожидается 0 (джобы от 16 КиБ чанк не получают)", s.FirstTouches)
				}
			},
		},
		{
			name:      "разрыв — без first-touch",
			noIntent:  true,
			fileBytes: int(8 * mib),
			jobs:      []jobPair{{0, 4096}, {65536, 4096}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if f := backend.openedOf("/ft.bin"); f.bytesRead() != 69632 {
					t.Errorf("bytesRead = %d, ожидается 69632 (от префикса до конца джобы с разрывом)", f.bytesRead())
				}
				if s := a.snapshot(); s.FirstTouches != 0 {
					t.Errorf("firstTouch = %d, ожидается 0 (джоба с разрывом не продолжение)", s.FirstTouches)
				}
				if w, ok := streamWinAt(aggStream(a, key), 0); !ok || w.touched {
					t.Errorf("touched = %v (ok=%v), ожидается false", w.touched, ok)
				}
			},
		},
		{
			name:      "повторное чтение",
			noIntent:  true,
			fileBytes: int(8 * mib),
			jobs:      []jobPair{{0, 4096}, {0, 4096}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if outs[1] != aggHit {
					t.Errorf("исход повторной джобы = %d, ожидается aggHit", outs[1])
				}
				if f := backend.openedOf("/ft.bin"); f.preadCalls() != 1 {
					t.Errorf("preadCalls = %d, ожидается 1 (повторная — из буфера)", f.preadCalls())
				}
				if s := a.snapshot(); s.FirstTouches != 0 {
					t.Errorf("firstTouch = %d, ожидается 0 (повторное чтение не продолжение)", s.FirstTouches)
				}
			},
		},
		{
			name:      "один на окно",
			noIntent:  true,
			fileBytes: int(8 * mib),
			jobs:      []jobPair{{0, 4096}, {4096, 4096}, {69632, 4096}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if f := backend.openedOf("/ft.bin"); f.bytesRead() != 73728 {
					t.Errorf("bytesRead = %d, ожидается 73728 (второго first-touch нет)", f.bytesRead())
				}
				if s := a.snapshot(); s.FirstTouches != 1 {
					t.Errorf("firstTouch = %d, ожидается 1 (не более одного на окно)", s.FirstTouches)
				}
			},
		},
		{
			name:      "конец файла",
			noIntent:  true,
			fileBytes: 32768,
			jobs:      []jobPair{{0, 4096}, {4096, 4096}},
			check: func(t *testing.T, a *fetchAggregator, backend *aggTestBackend, outs []aggOutcome) {
				if f := backend.openedOf("/ft.bin"); f.bytesRead() != 32768 {
					t.Errorf("bytesRead = %d, ожидается 32768 (чанк ограничен концом данных)", f.bytesRead())
				}
				if w, ok := streamWinAt(aggStream(a, key), 0); !ok || w.filled != 32768 {
					t.Errorf("filled = %d (ok=%v), ожидается 32768", w.filled, ok)
				}
				if s := a.snapshot(); s.FirstTouches != 1 {
					t.Errorf("firstTouch = %d, ожидается 1", s.FirstTouches)
				}
				for i, oc := range outs {
					if oc == aggMiss {
						t.Errorf("джоба %d не отвечена (aggMiss)", i)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			opt := defaultAggOptions()
			if tc.noIntent {
				opt.intentBytes = 1 << 30
			}
			a := newFetchAggregator(opt)
			t.Cleanup(a.resetAll)
			backend := &aggTestBackend{files: map[string][]byte{"/ft.bin": patternBytes(tc.fileBytes)}}

			outs := make([]aggOutcome, 0, len(tc.jobs))
			for _, j := range tc.jobs {
				dst, oc := aggServe(a, backend, "/ft.bin", key, ino, j.off, j.length)
				outs = append(outs, oc)
				if !bytes.Equal(dst, backend.files["/ft.bin"][j.off:j.off+j.length]) {
					t.Fatalf("джоба off=%d: данные не совпали с backend", j.off)
				}
			}
			tc.check(t, a, backend, outs)
		})
	}
}

// TestFetchAggIntentOnBufferHitStartsFill — сценарий «Intent подтверждён
// попаданиями в буфер»: порог, достигнутый джобами из буфера, запускает фон
// без синхронного чанка — синхронно прочитан ровно first-touch префикс.
func TestFetchAggIntentOnBufferHitStartsFill(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	const (
		key = int64(200)
		ino = uint64(200)
	)
	const mib = int64(1) << 20
	backend := &aggTestBackend{files: map[string][]byte{"/hintent.bin": patternBytes(int(8 * mib))}}
	data := backend.files["/hintent.bin"]
	hook := &logCapture{}
	logger.AddHook(hook)

	// Якорь + first-touch: префикс 69632.
	if _, oc := aggServe(a, backend, "/hintent.bin", key, ino, 0, 4096); oc != aggOpened {
		t.Fatalf("якорь: outcome=%d", oc)
	}
	if _, oc := aggServe(a, backend, "/hintent.bin", key, ino, 4096, 4096); oc != aggExtended {
		t.Fatalf("продолжение: outcome=%d", oc)
	}
	if aggStream(a, key).filling {
		t.Fatal("фон стартовал до intent-порога (фронтир 8192 < 64 КиБ)")
	}

	// 13 попаданий в префикс (off 8192..57344, high 61440): порог не
	// достигнут — фона нет.
	for i := int64(0); i < 13; i++ {
		off := 8192 + i*4096
		dst, oc := aggServe(a, backend, "/hintent.bin", key, ino, off, 4096)
		if oc != aggHit {
			t.Fatalf("попадание off=%d: outcome=%d, ожидается aggHit", off, oc)
		}
		if !bytes.Equal(dst, data[off:off+4096]) {
			t.Fatalf("попадание off=%d: данные не совпали с backend", off)
		}
		if aggStream(a, key).filling {
			t.Fatalf("фон стартовал на попадании off=%d до intent-порога", off)
		}
	}

	// 14-е попадание (off 61440, конец 65536) подтверждает intent попаданием
	// в буфер: фон запущен, синхронного чанка нет.
	dst, oc := aggServe(a, backend, "/hintent.bin", key, ino, 61440, 4096)
	if oc != aggHit {
		t.Fatalf("подтверждающее попадание: outcome=%d, ожидается aggHit", oc)
	}
	if !bytes.Equal(dst, data[61440:65536]) {
		t.Fatal("подтверждающее попадание: данные не совпали с backend")
	}
	if !aggStream(a, key).filling {
		t.Fatal("фон не запущен после попадания с концом 65536")
	}
	want := fetchAggReadAheadStartedText(ino, 65536)
	if n := hook.count(want); n != 1 {
		t.Errorf("записей %q = %d, ожидается 1", want, n)
	}
	s := a.snapshot()
	if s.SyncReadBytes != 69632 {
		t.Errorf("syncBytes = %d, ожидается 69632 (синхронного чанка 1 МиБ нет)", s.SyncReadBytes)
	}
	if s.FirstTouches != 1 {
		t.Errorf("firstTouch = %d, ожидается 1", s.FirstTouches)
	}
	if s.Hits != 14 {
		t.Errorf("hits = %d, ожидается 14", s.Hits)
	}
	if s.Misses != 0 {
		t.Errorf("misses = %d, ожидается 0", s.Misses)
	}
	waitFor(t, func() bool {
		w, ok := streamWinAt(aggStream(a, key), 0)
		return ok && w.filled == w.end
	})
}

// TestFetchAggRandomAccessNoFirstTouchNoReadAhead — страж случайного доступа
// (зелёный и до change): пять джоб 4 КиБ с несмежными смещениями в каждом из
// трёх файлов — first-touch, перенос, фон и read-ahead не запускаются,
// данные верны, I2 (≤ 4 окон на файл) соблюдён.
func TestFetchAggRandomAccessNoFirstTouchNoReadAhead(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	const mib = int64(1) << 20
	paths := []string{"/rand0.bin", "/rand1.bin", "/rand2.bin"}
	keys := []int64{300, 301, 302}
	// Несмежные смещения: каждая джоба — якорь собственного окна (вне спанов
	// и вторых половин чужих окон — read-ahead не запускается).
	offs := []int64{5*mib + 123, 9*mib + 4567, 15*mib + 891, 1*mib + 777, 14*mib + 31337}
	backend := &aggTestBackend{files: map[string][]byte{}}
	for _, path := range paths {
		backend.files[path] = patternBytes(int(16 * mib))
	}
	hook := &logCapture{}
	logger.AddHook(hook)

	base := a.snapshot()
	baseRewindLogs := hook.count("event=stream-rewind")
	baseRALogs := hook.count("event=read-ahead-started")
	baseRAWins := hook.count("ra=true")

	for i, path := range paths {
		key := keys[i]
		for _, off := range offs {
			dst, oc := aggServe(a, backend, path, key, uint64(key), off, 4096)
			if oc == aggMiss {
				t.Fatalf("%s: джоба off=%d: aggMiss", path, off)
			}
			if !bytes.Equal(dst, backend.files[path][off:off+4096]) {
				t.Fatalf("%s: джоба off=%d: данные не совпали с backend", path, off)
			}
		}
		if f := backend.openedOf(path); f.preadCalls() != 5 {
			t.Errorf("%s: preadCalls = %d, ожидается 5 (по одному холодному на запрос)", path, f.preadCalls())
		}
		if st := aggStream(a, key); st.filling {
			t.Errorf("%s: фон запущен на случайном доступе", path)
		}
		if n := len(aggStream(a, key).windows); n > 4 {
			t.Errorf("%s: окон %d > 4 (I2 нарушен)", path, n)
		}
	}

	s := a.snapshot()
	if d := s.FirstTouches - base.FirstTouches; d != 0 {
		t.Errorf("прирост firstTouch = %d, ожидается 0 (нет продолжений)", d)
	}
	if d := s.Rewinds - base.Rewinds; d != 0 {
		t.Errorf("прирост rewinds = %d, ожидается 0 (нет продолжений позади курсора)", d)
	}
	if d := s.FillBytes - base.FillBytes; d != 0 {
		t.Errorf("прирост fillBytes = %d, ожидается 0 (фон не запускается)", d)
	}
	if n := hook.count("event=stream-rewind") - baseRewindLogs; n != 0 {
		t.Errorf("записей event=stream-rewind = %d, ожидается 0", n)
	}
	if n := hook.count("event=read-ahead-started") - baseRALogs; n != 0 {
		t.Errorf("записей event=read-ahead-started = %d, ожидается 0", n)
	}
	if n := hook.count("ra=true") - baseRAWins; n != 0 {
		t.Errorf("RA-окон (ra=true) = %d, ожидается 0", n)
	}
}

// TestNotifyDehydrateResetsAggregator — сценарий «Сброс при дегидратации»:
// NOTIFY_DEHYDRATE сбрасывает состояние агрегации inode после ACK_DEHYDRATE
// (хэндл закрыт, чтение по нему исключено); чужой inode цел; уведомления для
// inode без состояния — ACK без записей сброса.
func TestNotifyDehydrateResetsAggregator(t *testing.T) {
	p, _, store, _, _, _, _ := notifyJournalTestProvider(t)
	aggBackend := &aggTestBackend{files: map[string][]byte{
		"/deh.bin":   patternBytes(1 << 20),
		"/other.bin": patternBytes(1 << 20),
	}}
	p.fbackend = aggBackend
	p.WithFetchAggregate(true)
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	if _, oc := aggServe(a, aggBackend, "/deh.bin", 5000, 50, 0, 4096); oc != aggOpened {
		t.Fatalf("окно /deh.bin: outcome=%d", oc)
	}
	if _, oc := aggServe(a, aggBackend, "/other.bin", 5100, 51, 0, 4096); oc != aggOpened {
		t.Fatalf("окно /other.bin: outcome=%d", oc)
	}
	hDeh := aggHandleOf(a, 5000)
	if hDeh == nil {
		t.Fatal("хэндл /deh.bin не найден")
	}
	hook := &logCapture{}
	logger.AddHook(hook)

	p.notifyDehydrate(&cfapi.NotifyDehydrateJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		FileID:        50,
		Path:          filepath.Join(p.root, "deh.bin"),
	})

	// РОВНО ОДИН ACK со статусом успеха и ключами уведомления (прежний
	// инвариант).
	if n := store.dehydrateAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	ack := store.lastDehydrateAck()
	if ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
	if ack.conn != testConn || ack.transferKey != testTransfer || ack.requestKey != testRequest {
		t.Errorf("ack ключи = %+v, ожидаются тестовые", ack)
	}
	// Состояние inode 50 сброшено: файл удалён из реестра, хэндл закрыт,
	// чтение по нему исключено (I7).
	if aggState(a, 5000).exists {
		t.Error("состояние inode 50 не сброшено дегидратацией")
	}
	if f := aggBackend.openedOf("/deh.bin"); f.closeCalls() != 1 {
		t.Errorf("закрытий хэндла /deh.bin = %d, ожидается 1", f.closeCalls())
	}
	if _, err := hDeh.pread(meta.Background(), make([]byte, 16), 0); err != errAggHandleClosed {
		t.Errorf("чтение по закрытому хэндлу: err=%v, ожидается %v", err, errAggHandleClosed)
	}
	// Чужой inode не затронут.
	if !aggState(a, 5100).exists {
		t.Error("состояние чужого inode 51 удалено")
	}
	if f := aggBackend.openedOf("/other.bin"); f.closeCalls() != 0 {
		t.Error("хэндл чужого файла закрыт")
	}
	if n := hook.count("event=reset reason=dehydrate windows=1"); n != 1 {
		t.Errorf("записей event=reset reason=dehydrate windows=1 = %d, ожидается 1", n)
	}

	// Повторы: inode 50 (состояния уже нет) и inode 999 — по одному ACK,
	// записей сброса больше нет.
	p.notifyDehydrate(&cfapi.NotifyDehydrateJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		FileID:        50,
		Path:          filepath.Join(p.root, "deh.bin"),
	})
	p.notifyDehydrate(&cfapi.NotifyDehydrateJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		FileID:        999,
		Path:          filepath.Join(p.root, "ghost.bin"),
	})
	if n := store.dehydrateAckCount(); n != 3 {
		t.Errorf("ack'ов = %d, ожидается 3 (по одному на уведомление)", n)
	}
	if n := hook.count("event=reset reason=dehydrate"); n != 1 {
		t.Errorf("записей сброса = %d, ожидается 1 (inode без состояния — no-op)", n)
	}
}

// TestFetchAggStreamRewindTextAndSummary — чистые сборщики записей:
// перенос потока, сводка с firstTouch=/rewinds= в хвосте (префикс до files=
// прежнего формата), сброс с причиной dehydrate.
func TestFetchAggStreamRewindTextAndSummary(t *testing.T) {
	want := "FETCH_AGG fileID=96 event=stream-rewind reason=backward-stream from=41943040 to=8192 windows=2"
	if got := fetchAggStreamRewindText(96, aggRewindBackward, 41943040, 8192, 2); got != want {
		t.Errorf("fetchAggStreamRewindText = %q, ожидается %q", got, want)
	}

	got := fetchAggSummaryText(aggStats{FirstTouches: 3, Rewinds: 1}, 2, 1)
	const oldPrefix = "FETCH_AGG_SUMMARY hits=0 hitBytes=0 opens=0 extends=0 misses=0 syncBytes=0 fillBytes=0 fillErrs=0 evictions=0 windows=2 files=1"
	if !strings.HasPrefix(got, oldPrefix) {
		t.Errorf("префикс сводки изменился: %q", got)
	}
	const tail = " firstTouch=3 rewinds=1"
	if !strings.HasSuffix(got, tail) {
		t.Errorf("сводка не оканчивается %q: %q", tail, got)
	}
	if !strings.Contains(got, "firstTouch=3 rewinds=1") {
		t.Errorf("в сводке нет firstTouch=3 rewinds=1: %q", got)
	}

	if got := fetchAggResetText(96, aggResetDehydrate, 1); !strings.Contains(got, "reason=dehydrate") {
		t.Errorf("fetchAggResetText = %q, нет reason=dehydrate", got)
	}
}
