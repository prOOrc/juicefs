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

// Тест продолжения потока за монолитом (change
// fix-cfapi-readahead-stale-stream, итерация ревью 2 — замечания 3, 5 и 6):
// джоба-продолжение, ушедшая монолитом из спана живого окна, двигает фронтир
// последовательных чтений окна, поэтому первый монолит в кулдауне не рвёт
// цепочку продолжений — поток позади курсора возвращает себе поезд не позднее
// кулдауна, даже пока чужой фон-заполнение живо; джоба с разрывом, ушедшая
// монолитом, фронтир не двигает; монолиты не двигают high-water окна, а джоба
// с разрывом на пути бюджета фронта — фронтир. Критичные к регрессии джобы
// (на мутантах кулдауна они ждут мьютекс хэндла за запаркованным фоном)
// подаются с дедлайном — aggServeDeadline. Имя теста — строка Verified-by
// дельты specs/domain-cfapi-provider/spec.md. Харнесс и помощники
// fetchagg_stream_test.go (aggStream, streamWinAt, windowOffs, offsEqual,
// aggCursor) — без правок.
//
// mutate_test_job_number: 41
package cfprovider

import (
	"bytes"
	"sync"
	"testing"
	"time"
)

// aggServeDeadline — критичная джоба aggServe в горутине с дедлайном
// (замечание 5 ревью 2): на мутантах кулдауна переносов и гварда first-touch
// джоба ждёт мьютекс хэндла за запаркованным на гейте фоном, и синхронный
// вызов превращает регрессию в 10-минутный «panic: test timed out»; дедлайн
// даёт FAIL за секунды. На корректном коде джоба завершается за миллисекунды
// — поведение тестов не меняется. Канал с буфером и закрываемый cleanup'ом
// гейт позволяют горутине завершиться и после дедлайна.
func aggServeDeadline(t *testing.T, a *fetchAggregator, backend *aggTestBackend, path string, key int64, ino uint64, off, length int64, want aggOutcome, what string) {
	t.Helper()
	type served struct {
		oc aggOutcome
	}
	done := make(chan served, 1)
	go func() {
		_, oc := aggServe(a, backend, path, key, ino, off, length)
		done <- served{oc: oc}
	}()
	select {
	case r := <-done:
		if r.oc != want {
			t.Fatalf("%s: outcome=%d, ожидается %d", what, r.oc, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: джоба off=%d не завершилась за 10 с — ждёт мьютекс хэндла за запаркованным фоном", what, off)
	}
}

// TestFetchAggStreamContinuationAfterMiss — сценарий «Монолит не разрывает
// цепочку продолжений» и живо-фоновая ветка сценария «Кулдаун переносов».
func TestFetchAggStreamContinuationAfterMiss(t *testing.T) {
	const mib = int64(1) << 20

	// Кулдаун переносов гарантирован (1 ч), его истечение — белым ящиком по
	// rewoundAt: без sleep. Сам кулдаун проверяет таблица
	// TestFetchAggBackwardStreamRewindTable.
	expireRewindCooldown := func(a *fetchAggregator, key int64) {
		a.mu.Lock()
		a.files[key].rewoundAt = time.Now().Add(-2 * time.Hour)
		a.mu.Unlock()
	}

	t.Run("кулдаун при живом чужом фоне", func(t *testing.T) {
		const (
			key = int64(202)
			ino = uint64(202)
		)
		opt := defaultAggOptions()
		opt.rewindCooldown = time.Hour // «в кулдауне» гарантировано
		opt.intentBytes = 1 << 20      // поток A не подтверждает intent в первом окне
		a := newFetchAggregator(opt)
		t.Cleanup(a.resetAll)
		backend := &aggTestBackend{files: map[string][]byte{"/cont.bin": patternBytes(int(48 * mib))}}
		data := backend.files["/cont.bin"]
		oc := func(off, length int64) aggOutcome {
			_, o := aggServe(a, backend, "/cont.bin", key, ino, off, length)
			return o
		}
		win0 := func() aggStreamWin {
			t.Helper()
			w, ok := streamWinAt(aggStream(a, key), 0)
			if !ok {
				t.Fatalf("окно [0, 4 МиБ) отсутствует: окна %v", windowOffs(a, key))
			}
			return w
		}

		// Поток A: якорь, first-touch (префикс 69632), попадания до фронтира.
		if o := oc(0, 4096); o != aggOpened {
			t.Fatalf("якорь A: outcome=%d, ожидается aggOpened", o)
		}
		if o := oc(4096, 4096); o != aggExtended {
			t.Fatalf("first-touch A: outcome=%d, ожидается aggExtended", o)
		}
		for off := int64(8192); off <= 65536; off += 4096 {
			if o := oc(off, 4096); o != aggHit {
				t.Fatalf("попадание A off=%d: outcome=%d, ожидается aggHit", off, o)
			}
		}
		// Поток B уводит курсор; продолжение A — перенос #1 (чужого фона нет).
		if o := oc(16*mib, 4096); o != aggOpened {
			t.Fatalf("якорь B: outcome=%d, ожидается aggOpened", o)
		}
		if o := oc(69632, 4096); o != aggExtended || a.snapshot().Rewinds != 1 {
			t.Fatalf("перенос #1: outcome=%d rewinds=%d, ожидается aggExtended/1", o, a.snapshot().Rewinds)
		}
		// B переанкоривается с intent: синхронный чанк читается (off < 18 МиБ),
		// первая порция фона встаёт на гейте — фон запаркован, держит хэндл.
		// Гейт закрывается на любом выходе под-теста, включая дедлайн джобы
		// ниже: resetAll в cleanup дожидается выхода фона, и запаркованный на
		// гейте фон без закрытия гейта вешал бы сброс.
		base := backend.openedOf("/cont.bin").preadCalls()
		gate := backend.openedOf("/cont.bin").setGate(18 * mib)
		gateOnce := &sync.Once{}
		closeGate := func() { gateOnce.Do(func() { close(gate) }) }
		t.Cleanup(closeGate)
		if o := oc(16*mib+4096, mib); o != aggOpened {
			t.Fatalf("повторный якорь B: outcome=%d, ожидается aggOpened", o)
		}
		waitFor(t, func() bool { return backend.openedOf("/cont.bin").preadCalls() >= base+3 })
		if st := aggStream(a, key); !st.filling || st.fillWin != 16*mib+4096 { // переанкор B после переноса №1: новое окно с off = 16 МиБ+4096
			t.Fatalf("чужой фон не запаркован: filling=%v fillWin=%d", st.filling, st.fillWin)
		}
		if c := aggCursor(a, key); c != 16*mib+mib+4096 {
			t.Fatalf("курсор до монолита = %d, ожидается %d", c, 16*mib+mib+4096)
		}

		// Продолжение A в кулдауне при живом фоне — монолит (I4). Фронтир
		// окна при этом двигается: цепочка продолжений не рвётся. Джоба
		// подаётся с дедлайном: на мутантах кулдауна она уходит в перенос и
		// ждёт мьютекс хэндла за запаркованным фоном — регрессия даёт FAIL за
		// секунды, а не 10-минутный таймаут (замечание 5 ревью 2).
		aggServeDeadline(t, a, backend, "/cont.bin", key, ino, 73728, 4096, aggMiss, "продолжение в кулдауне при живом фоне")
		if s := a.snapshot(); s.Rewinds != 1 || s.Misses != 1 {
			t.Fatalf("после монолита в кулдауне: rewinds=%d misses=%d, ожидается 1/1", s.Rewinds, s.Misses)
		}
		if w := win0(); w.seqEnd != 77824 {
			t.Fatalf("фронтир окна после монолита = %d, ожидается 77824: монолит разорвал цепочку продолжений (filled=%d)", w.seqEnd, w.filled)
		}
		if w := win0(); w.filled != 73728 {
			t.Errorf("монолит записал данные в окно: filled=%d, ожидается 73728", w.filled)
		}
		if c := aggCursor(a, key); c != 16*mib+mib+4096 {
			t.Errorf("монолит двигал курсор: %d, ожидается %d", c, 16*mib+mib+4096)
		}

		// Джоба с разрывом, ушедшая монолитом, фронтир не двигает: чужое
		// чтение в спане окна не отбирает продолжение у потока (дедлайн — как
		// у продолжения выше). Монолиты ветки f.filling не двигают и
		// high-water окна: intent-порог считают только джобы, обслуженные из
		// окна (замечание 6 ревью 2).
		aggServeDeadline(t, a, backend, "/cont.bin", key, ino, 131072, 4096, aggMiss, "джоба с разрывом при живом фоне")
		if w := win0(); w.seqEnd != 77824 {
			t.Fatalf("фронтир изменён джобой с разрывом: %d, ожидается 77824", w.seqEnd)
		}
		a.mu.Lock()
		high := a.files[key].windows[0].high
		a.mu.Unlock()
		if high != 73728 {
			t.Errorf("монолиты ветки f.filling двигали high-water окна: %d, ожидается 73728", high)
		}
		if c := aggCursor(a, key); c != 16*mib+mib+4096 {
			t.Errorf("джоба с разрывом двигала курсор: %d, ожидается %d", c, 16*mib+mib+4096)
		}

		// Кулдаун истёк: следующее продолжение A выполняет перенос при всё
		// ещё запаркованном чужом фоне. Продление джобы делит хэндл с
		// запаркованной порцией — джоба подаётся параллельно, гейт снимается
		// после переноса (перенос выполняется до Pread джобы).
		expireRewindCooldown(a, key)
		type jobResult struct {
			dst []byte
			oc  aggOutcome
		}
		jobDone := make(chan jobResult, 1)
		go func() {
			dst, o := aggServe(a, backend, "/cont.bin", key, ino, 77824, 4096)
			jobDone <- jobResult{dst: dst, oc: o}
		}()
		waitFor(t, func() bool {
			s := aggStream(a, key)
			return s.cursor == 81920 && offsEqual(windowOffs(a, key), []int64{0})
		})
		if s := a.snapshot(); s.Rewinds != 2 {
			t.Errorf("перенос #2 не выполнен: rewinds=%d, ожидается 2", s.Rewinds)
		}
		if st := aggStream(a, key); !st.filling {
			t.Error("чужой фон вышел до снятия гейта — перенос отменил фон (I12)")
		}
		closeGate()
		r := <-jobDone
		if r.oc != aggExtended {
			t.Fatalf("продолжение после кулдауна при живом фоне: outcome=%d, ожидается aggExtended", r.oc)
		}
		if !bytes.Equal(r.dst, data[77824:81920]) {
			t.Fatal("продолжение после кулдауна: данные не совпали с backend")
		}
		waitFor(t, func() bool { return !aggStream(a, key).filling })
		if s := a.snapshot(); s.Misses != 2 {
			t.Errorf("misses = %d, ожидается 2 (монолит в кулдауне и джоба с разрывом; продолжение после кулдауна — без промаха)", s.Misses)
		}
		if bufCount, free := aggBuffers(a); bufCount != 2 || free != 1 {
			t.Errorf("буферы: bufCount=%d free=%d, ожидается 2/1 (буфер чужого окна освобождён фоном)", bufCount, free)
		}
		// Цепочка продолжений жива: следующая джоба потока — снова окно.
		if o := oc(81920, 4096); o != aggExtended {
			t.Errorf("следующее продолжение: outcome=%d, ожидается aggExtended", o)
		}
		if w := win0(); w.seqEnd != 86016 {
			t.Errorf("фронтир = %d, ожидается 86016", w.seqEnd)
		}
	})

	t.Run("бюджет фронта своего окна", func(t *testing.T) {
		const (
			key = int64(203)
			ino = uint64(203)
		)
		opt := defaultAggOptions()
		opt.fillWait = 30 * time.Millisecond // бюджет ожидания фронта — тестовый
		a := newFetchAggregator(opt)
		t.Cleanup(a.resetAll)
		backend := &aggTestBackend{files: map[string][]byte{"/own.bin": patternBytes(int(8 * mib))}}
		serve := func(off, length int64) aggOutcome {
			_, o := aggServe(a, backend, "/own.bin", key, ino, off, length)
			return o
		}
		const prefix = 64<<10 + 1<<20
		if o := serve(0, 32<<10); o != aggOpened {
			t.Fatalf("якорь: outcome=%d, ожидается aggOpened", o)
		}
		// Гейт с 1 МиБ: синхронный чанк (off 64 КиБ) читается, первая порция
		// фона (off 64 КиБ + 1 МиБ) запаркована. Гейт закрывается на любом
		// выходе под-теста (замечание 5 ревью 2): resetAll в cleanup
		// дожидается выхода запаркованного фона.
		gate := backend.openedOf("/own.bin").setGate(1 << 20)
		gateOnce := &sync.Once{}
		closeGate := func() { gateOnce.Do(func() { close(gate) }) }
		t.Cleanup(closeGate)
		if o := serve(32<<10, 32<<10); o != aggExtended {
			t.Fatalf("intent-джоба: outcome=%d, ожидается aggExtended", o)
		}
		waitFor(t, func() bool {
			st := aggStream(a, key)
			return st.filling && len(st.windows) == 1 && st.windows[0].filled == prefix
		})
		// Попадания до конца префикса: фронтир окна — на фронте заполнения.
		for off := int64(65536); off < prefix; off += 4096 {
			if o := serve(off, 4096); o != aggHit {
				t.Fatalf("попадание off=%d: outcome=%d, ожидается aggHit", off, o)
			}
		}
		// Продолжение за фронтом СВОЕГО окна: ждёт бюджет и уходит монолитом —
		// фронтир двигается, префикс и курсор — нет.
		if o := serve(prefix, 4096); o != aggMiss {
			t.Fatalf("продолжение за фронтом своего окна: outcome=%d, ожидается aggMiss", o)
		}
		w, ok := streamWinAt(aggStream(a, key), 0)
		if !ok {
			t.Fatal("окно [0, 4 МиБ) отсутствует")
		}
		if w.seqEnd != prefix+4096 {
			t.Fatalf("фронтир после монолита (бюджет фронта) = %d, ожидается %d", w.seqEnd, prefix+4096)
		}
		if w.filled != prefix {
			t.Errorf("монолит заполнил окно: filled=%d, ожидается %d", w.filled, prefix)
		}
		// Джоба с разрывом на том же пути (бюджет фронта исчерпан) фронтир не
		// двигает — двигает только продолжение (замечание 6 ревью 2).
		if o := serve(prefix+8192, 4096); o != aggMiss {
			t.Fatalf("джоба с разрывом за фронтом своего окна: outcome=%d, ожидается aggMiss", o)
		}
		w, ok = streamWinAt(aggStream(a, key), 0)
		if !ok {
			t.Fatal("окно [0, 4 МиБ) отсутствует")
		}
		if w.seqEnd != prefix+4096 {
			t.Fatalf("фронтир изменён джобой с разрывом (бюджет фронта): %d, ожидается %d", w.seqEnd, prefix+4096)
		}
		a.mu.Lock()
		high := a.files[key].windows[0].high
		a.mu.Unlock()
		if high != prefix {
			t.Errorf("монолит двигал high-water окна: %d, ожидается %d", high, prefix)
		}
		if c := aggCursor(a, key); c != prefix {
			t.Errorf("монолит двигал курсор: %d, ожидается %d", c, prefix)
		}
		if s := a.snapshot(); s.Misses != 2 || s.Rewinds != 0 {
			t.Errorf("счётчики: misses=%d rewinds=%d, ожидается 2/0 (продолжение за фронтом и джоба с разрывом)", s.Misses, s.Rewinds)
		}
		closeGate()
		waitFor(t, func() bool { return !aggStream(a, key).filling })
	})
}
