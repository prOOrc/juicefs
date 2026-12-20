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

// Тесты отвергнутого RESTART_HYDRATION и сессии явной гидратации движка
// (change fix-cfapi-hydration-restart-rejected; якоря спеки — имена тестов):
// widening отвечает RESTART только сессиям-НА-ЛЕТУ — джобы сессии
// osStore.Hydrate (поддиапазоны выбрал движок, расширять нечего) обслуживаются
// данными порциями/монолитом; открытие сессии явной гидратации гасит widening
// перекрытых сессий-на-лету того же файла; отказ CfExecute(RESTART) не
// оставляет джобу без ответа — расширение сессии отключается до её конца,
// часы взводятся заново, джоба обслуживается общим путём (ровно один
// TRANSFER_DATA на запрошенный диапазон либо код отказа), исход полос — по
// финальному ответу. Реальный CfExecute невоспроизводим — отказ инъекцией
// fakeStore.restartErr, backend — fakeFetchBackend (инвариант «Движок
// проверяется без CfAPI»); лог — captureOnTheFlyLog/diagHook (Debug), каждый
// тест с сессией-на-лету дожидается своего pin-наблюдателя.
// mutate_test_job_number: 65
package cfprovider

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// restartRejectedErr — отказ CfExecute(RESTART_HYDRATION) со стенда 19.12:
// ERROR_CLOUD_FILE_INVALID_REQUEST (0x8007017c) на explicit-джобах явной
// гидратации (int32-литерал — HRESULT знаковый, как в transferFailStore).
func restartRejectedErr() error {
	return &cfapi.HRESULTError{Call: "CfExecute", Code: cfapi.HRESULT(-2147024516)} // 0x8007017c
}

// setRestartErr — инъекция отказа RestartHydration в fakeStore (поле под mu).
func setRestartErr(store *fakeStore) {
	store.mu.Lock()
	store.restartErr = restartRejectedErr()
	store.mu.Unlock()
}

// explicitJob — FETCH_DATA явной гидратации: поддиапазон CfHydratePlaceholder
// (флаг CallbackFetchDataFlagExplicitHydration — платформа выбирает размер
// сам), FileKey — ключ реестра сессий.
func explicitJob(fileID uint64, fileKey int64, off, length int64) *cfapi.FetchDataJob {
	job := widenJob(fileID, fileKey, off, length)
	job.Flags |= cfapi.CallbackFetchDataFlagExplicitHydration
	return job
}

// TestFetchExplicitSessionSmallJobServedWithoutRestart — спека «Сессия явной
// гидратации движка»: джобы сессии, открытой osStore.Hydrate
// (p.hydration.add — НЕ на-лету), не расширяются ни при каком Length:
// поддиапазон 64 МиБ/F (11182080 — короче W и не доходит до конца сессии)
// доставляется двумя порциями ≤ P, поддиапазон 48 МиБ/F (ровно P) — монолитом;
// данных байт-в-байт, RESTART и phase=restarted нет, терминалы completed
// с hresult=0x0.
func TestFetchExplicitSessionSmallJobServedWithoutRestart(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(24 << 20)
	backend.files["/explicit.bin"] = data
	if err := idx.Put(6501, "/explicit.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	const fileKey = int64(8501)
	hook := diagHook(t)

	// Сессия явной гидратации [0, 64 МиБ) — как osStore.Hydrate (движок сам
	// открыл и сам режет splitRanges).
	sess := p.hydration.add(fileKey, 0, 64<<20, hydrationBlock)
	defer p.hydration.remove(fileKey, sess)

	// «Поддиапазон 64 МиБ/F»: len 11182080 < W и off+len < конец сессии —
	// до change'а такие джобы получали RESTART (0x8007017c) и не получали
	// ответа (стенд 19.12); теперь — две порции [off,+P) и [off+P,+len).
	for _, off := range []int64{0, 11182080} {
		if err := handleFetchData(context.Background(), p, explicitJob(6501, fileKey, off, 11182080)); err != nil {
			t.Fatalf("explicit-джоба off=%d: handleFetchData: %v", off, err)
		}
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Fatalf("RESTART'ов = %d, ожидается 0 (widening сессии osStore.Hydrate неприменим)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 4 {
		t.Fatalf("ответов = %d, ожидается 4 (две джобы по две порции)", len(calls))
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess {
			t.Errorf("порция %d: status = %#x, ожидается SUCCESS", i, uint32(c.status))
		}
		if !bytes.Equal(c.data, data[c.offset:c.offset+c.length]) {
			t.Errorf("порция %d [%d,%d): данные не совпали с backend", i, c.offset, c.offset+c.length)
		}
	}
	if calls[0].offset != 0 || calls[0].length != hydrationPortion || calls[1].offset != hydrationPortion || calls[1].length != 11182080-hydrationPortion {
		t.Errorf("джоба off=0: порции [%d,%d)/[%d,%d), ожидается [0,+P)/[P,+11182080)",
			calls[0].offset, calls[0].length, calls[1].offset, calls[1].length)
	}
	if calls[2].offset != 11182080 || calls[3].offset != 11182080+hydrationPortion || calls[3].length != 11182080-hydrationPortion {
		t.Errorf("джоба off=11182080: порции [%d,%d)/[%d,%d), ожидается [11182080,+P)/[+P,+len)",
			calls[2].offset, calls[2].length, calls[3].offset, calls[3].length)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "session=on", "explicit=1", "phase=completed", "hresult=0x0")); n != 2 {
		t.Errorf("терминалов completed explicit session=on = %d, ожидается 2", n)
	}
	if n := len(fetchLines(hook, "phase=restarted")); n != 0 {
		t.Errorf("записей phase=restarted = %d, ожидается 0", n)
	}
	if n := p.progress.hydrateDone.Load(); n != 2 {
		t.Errorf("hydrateDone = %d, ожидается 2", n)
	}

	// «Поддиапазон 48 МиБ/F»: ровно P — один TRANSFER_DATA (монолит, len == P
	// порций не требует).
	p.hydration.remove(fileKey, sess)
	sess = p.hydration.add(fileKey, 0, 48<<20, hydrationBlock)
	if err := handleFetchData(context.Background(), p, explicitJob(6501, fileKey, hydrationPortion, hydrationPortion)); err != nil {
		t.Fatalf("explicit-джоба 48 МиБ/F: handleFetchData: %v", err)
	}
	calls = store.transferCalls()
	if len(calls) != 5 {
		t.Fatalf("ответов = %d, ожидается 5 (монолит поддиапазона ровно P)", len(calls))
	}
	last := calls[4]
	if last.status != cfapi.StatusSuccess || last.offset != hydrationPortion || last.length != hydrationPortion || !bytes.Equal(last.data, data[hydrationPortion:2*hydrationPortion]) {
		t.Errorf("монолит: status=%#x [%d,%d), ожидается SUCCESS [P,+P) с данными backend", uint32(last.status), last.offset, last.offset+last.length)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("RESTART'ов всего = %d, ожидается 0", n)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "session=on", "explicit=1", "phase=completed", "hresult=0x0")); n != 3 {
		t.Errorf("терминалов completed explicit session=on = %d, ожидается 3", n)
	}
	if n := len(fetchLines(hook, "phase=restarted")); n != 0 {
		t.Errorf("записей phase=restarted = %d, ожидается 0", n)
	}
	if n := p.progress.hydrateDone.Load(); n != 3 {
		t.Errorf("hydrateDone = %d, ожидается 3 (по числу джоб)", n)
	}
	if n := p.progress.hydrateFailed.Load(); n != 0 {
		t.Errorf("hydrateFailed = %d, ожидается 0", n)
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буферы не возвращены в пул: Busy = %d", busy)
	}
}

// TestHydrationSessionWideningOnlyOnTheFly — якорь D1/D5 (чистый реестр):
// widening-решение сессии osStore.Hydrate — всегда «нет» (RESTART не выдаётся,
// summaryState — restarts=0 widening=na), сессии-на-лету — по прежним
// guard'ам (спека «Session-on-the-fly»); wideningOff здесь — механизм гашения
// расширения D2/D3, сам сценарий D3 (обслуживание после отказа) не
// выполняется — он в TestFetchRestartRejected*; повтор wideningOff на уже
// отключённой сессии — no-op (одна Debug-запись).
func TestHydrationSessionWideningOnlyOnTheFly(t *testing.T) {
	reg := newHydrationRegistry()

	// Сессия явной гидратации: расширять нечего — джобы поддиапазонов выбрал
	// движок, такой RESTART платформа отвергает (0x8007017c, стенд 19.12).
	sess := reg.add(1, 0, 64<<20, hydrationBlock)
	if ok, n := sess.widening(0, 4096); ok || n != 0 {
		t.Fatalf("widening сессии osStore.Hydrate(0,4096) = (%v,%d), ожидается (false,0)", ok, n)
	}
	if ok, n := sess.widening(11182080, 11182080); ok || n != 0 {
		t.Fatalf("widening сессии osStore.Hydrate(11182080,11182080) = (%v,%d), ожидается (false,0)", ok, n)
	}
	if jobs, restarts, widening := sess.summaryState(); jobs != 0 || restarts != 0 || widening != "na" {
		t.Fatalf("summaryState сессии osStore.Hydrate = (%d,%d,%s), ожидается (0,0,na)", jobs, restarts, widening)
	}

	// Сессия-на-лету: widening сохранён без изменений (спека
	// «Session-on-the-fly for pinned self-fetch»); served — как на fetch-пути
	// (джоба сессии обслужена до widening-решения).
	otf := reg.addOnTheFly(2, 0, 64<<20, hydrationBlock)
	otf.served()
	if ok, n := otf.widening(0, 4096); !ok || n != hydrationBlock {
		t.Fatalf("widening сессии-на-лету(0,4096) = (%v,%d), ожидается (true, W)", ok, n)
	}
	if jobs, restarts, widening := otf.summaryState(); jobs != 1 || restarts != 1 || widening != "on" {
		t.Fatalf("summaryState сессии-на-лету = (%d,%d,%s), ожидается (1,1,on)", jobs, restarts, widening)
	}

	// wideningOff: первое — отключение до конца сессии (Debug-запись), второе
	// — no-op (второй записи нет, флаг уже false). Debug-записи до хука
	// доходят только на уровне Debug (captureOnTheFlyLog).
	hook := captureOnTheFlyLog(t)
	otf.wideningOff("restart rejected off=0 len=4096")
	otf.wideningOff("second call must be a no-op")
	if n := hook.count("widening disabled"); n != 1 {
		t.Errorf("Debug-записей widening disabled = %d, ожидается 1 (повтор — no-op)", n)
	}
	if _, _, widening := otf.summaryState(); widening != "off" {
		t.Errorf("summaryState после wideningOff = %s, ожидается off", widening)
	}
	if ok, _ := otf.widening(4096, 4096); ok {
		t.Error("widening прошёл после wideningOff")
	}
}

// TestFetchExplicitSessionDisablesOnTheFlyWidening — якорь D2 (перекрытие):
// сессия-на-лету файла, затем сессия явной гидратации того же диапазона
// (pin-revalidate — основной путь) — расширение сессии-на-лету гасится до её
// конца. D2 — правило для НЕявных джоб: НЕявная джоба через lookupFor(…, false)
// попадает в сессию-на-лету (первая в списке файла) и доставляется данными
// ровно диапазона (0 RESTART — расширение уже погашено); явная джоба после
// итерации 2 сессий-на-лету не обслуживает — она числится на сессии
// osStore.Hydrate (покрыто TestFetchExplicitJobMixedCountsOnExplicitSession).
func TestFetchExplicitSessionDisablesOnTheFlyWidening(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 12 << 20
	data := patternBytes(int(size))
	local := onTheFlyFile(t, p, backend, store, idx, 6502, "overlap.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8502)
	hook := captureOnTheFlyLog(t)

	otf := p.hydration.addOnTheFly(fileKey, 0, 64<<20, hydrationBlock)
	p.hydration.add(fileKey, 0, 64<<20, hydrationBlock)
	// Расширение сессии-на-лету выключено фактом открытия явной сессии.
	if ok, _ := otf.widening(0, 4096); ok {
		t.Fatal("widening сессии-на-лету прошёл после открытия перекрывающей сессии osStore.Hydrate")
	}
	if n := hook.count("widening disabled"); n != 1 {
		t.Fatalf("Debug-записей widening disabled = %d, ожидается 1 (гашение при add)", n)
	}
	if _, _, widening := otf.summaryState(); widening != "off" {
		t.Fatalf("summaryState сессии-на-лету = %s, ожидается off", widening)
	}

	// НЕявная джоба (lookupFor(…, false) находит сессию-на-лету — первая в
	// списке файла): 0 RESTART (widening погашен D2), порции с данными ровно
	// диапазона; watcher сессии-на-лету дожидается (pin активен).
	job := widenJob(6502, fileKey, 0, 11182080)
	job.Path = local
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData: %v", err)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("RESTART'ов = %d, ожидается 0 (расширение перекрытой сессии выключено)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 2 || calls[0].offset != 0 || calls[0].length != hydrationPortion || calls[1].offset != hydrationPortion || calls[1].length != 11182080-hydrationPortion {
		t.Fatalf("ответов = %d (%+v), ожидается две порции ровно [0, 11182080)", len(calls), calls)
	}
	for i, c := range calls {
		if c.status != cfapi.StatusSuccess || !bytes.Equal(c.data, data[c.offset:c.offset+c.length]) {
			t.Errorf("порция %d: данные не совпали с backend", i)
		}
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestHydrationRegistryAddDisjointKeepsWidening — негативный контроль D2
// (чистый реестр): открытие сессии явной гидратации НЕПЕРЕКРЫВАЮЩЕГОСЯ
// диапазона того же файла widening сессии-на-лету не гасит (мутант «add
// гасит widening всех сессий-на-лету файла без проверки перекрытия» —
// красный); перекрывающийся диапазон гасит — wideningOff (одна Debug-запись).
func TestHydrationRegistryAddDisjointKeepsWidening(t *testing.T) {
	hook := captureOnTheFlyLog(t)
	reg := newHydrationRegistry()
	otf := reg.addOnTheFly(1, 0, 4<<20, hydrationBlock)

	// Неперекрывающаяся сессия явной гидратации [8, 12 МиБ) того же файла:
	// сессия-на-лету [0, 4 МиБ) продолжает расширять.
	reg.add(1, 8<<20, 12<<20, hydrationBlock)
	if ok, n := otf.widening(0, 4096); !ok || n != 4<<20 {
		t.Fatalf("widening сессии-на-лету после add [8,12 МиБ) = (%v,%d), ожидается (true, 4 МиБ — остаток сессии)", ok, n)
	}
	if _, _, widening := otf.summaryState(); widening != "on" {
		t.Fatalf("summaryState сессии-на-лету = %s, ожидается on", widening)
	}
	if n := hook.count("widening disabled"); n != 0 {
		t.Errorf("Debug-записей widening disabled = %d, ожидается 0 (диапазоны не перекрываются)", n)
	}

	// Перекрывающаяся сессия [2, 3 МиБ) гасит widening сессии-на-лету до её
	// конца.
	reg.add(1, 2<<20, 3<<20, hydrationBlock)
	if ok, _ := otf.widening(4096, 4096); ok {
		t.Fatal("widening сессии-на-лету прошёл после add перекрывающегося диапазона")
	}
	if _, _, widening := otf.summaryState(); widening != "off" {
		t.Fatalf("summaryState сессии-на-лету = %s, ожидается off", widening)
	}
	if n := hook.count("widening disabled"); n != 1 {
		t.Errorf("Debug-записей widening disabled = %d, ожидается 1 (перекрытие — wideningOff)", n)
	}
}

// TestFetchRestartRejectedServesData — спека «Отказ рестарта в сессии-на-лету»
// (страховка D3): CfExecute(RESTART) отвергнут — джоба НЕ бросается:
// расширение сессии отключено, Warn FETCH_RESTART_REJECTED с HRESULT отказа,
// ровно один TRANSFER_DATA SUCCESS с данными, терминал phase=completed с
// hresult=0x0; hydrateFailed не тронут, abandon/worker released нет.
func TestFetchRestartRejectedServesData(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = 64 << 20
	local := onTheFlyFile(t, p, backend, store, idx, 6503, "rejected.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8503)
	hook := captureOnTheFlyLog(t)
	p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	setRestartErr(store)

	job := widenJob(6503, fileKey, 0, 4096)
	job.Path = local
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData err = %v, ожидается nil (джоба обслужена данными)", err)
	}
	rests := store.restartCalls()
	if len(rests) != 1 {
		t.Fatalf("ответов RESTART = %d, ожидается 1", len(rests))
	}
	if r := rests[0]; r.flags != cfapi.OperationRestartHydrationFlagNone {
		t.Errorf("flags рестарта = %#x, ожидается NONE", r.flags)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != 4096 {
		t.Fatalf("ответов = %d (%+v), ожидается ровно один SUCCESS [0, 4096)", len(calls), calls)
	}
	if !bytes.Equal(calls[0].data, backend.files["/rejected.bin"][:4096]) {
		t.Error("ответ не совпал с backend (данные байт-в-байт)")
	}
	if n := hook.countWarn("FETCH_RESTART_REJECTED"); n != 1 {
		t.Fatalf("Warn FETCH_RESTART_REJECTED = %d, ожидается 1", n)
	}
	if n := len(fetchLines(hook, "FETCH_RESTART_REJECTED", "off=0 len=4096 block=33554432 hresult=0x8007017c")); n != 1 {
		t.Fatalf("запись отказа без параметров джобы/HRESULT: %v", fetchLines(hook, "FETCH_RESTART_REJECTED"))
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "phase=completed", "status=0x0", "respLen=4096", "hresult=0x0")); n != 1 {
		t.Fatalf("терминалов completed = %d, ожидается 1 (ответ данными): %v", n, fetchLines(hook, "FETCH_JOB", "phase="))
	}
	if n := len(fetchLines(hook, "phase=restarted")); n != 0 {
		t.Errorf("записей phase=restarted = %d, ожидается 0 (рестарт отвергнут — фаза read)", n)
	}
	if n := p.progress.hydrateDone.Load(); n != 1 {
		t.Errorf("hydrateDone = %d, ожидается 1", n)
	}
	if n := p.progress.hydrateFailed.Load(); n != 0 {
		t.Errorf("hydrateFailed = %d, ожидается 0 (отказ RESTART — не неудачная гидратация)", n)
	}
	if n := hook.count("worker released"); n != 0 {
		t.Errorf("предупреждений worker released = %d, ожидается 0", n)
	}
	if n := hook.count("fetch-first-byte"); n != 0 {
		t.Errorf("предупреждений fetch-first-byte = %d, ожидается 0", n)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestFetchRestartRejectedDisablesWideningAndKeepsServing — спека
// «Расширение отключено после отказа»: джоба на другом offset той же сессии
// после отвергнутого RESTART обслуживается данными сразу (второго RESTART
// нет), summaryState — off; каждый ответ — свой pin-наблюдатель.
func TestFetchRestartRejectedDisablesWideningAndKeepsServing(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = 64 << 20
	data := patternBytes(int(size))
	local := onTheFlyFile(t, p, backend, store, idx, 6504, "after-reject.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8504)
	hook := captureOnTheFlyLog(t)
	sess := p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	setRestartErr(store)

	// Первая джоба: RESTART отвергнут, ответ данными.
	if err := handleFetchData(context.Background(), p, widenJob(6504, fileKey, 0, 4096)); err != nil {
		t.Fatalf("первая джоба: handleFetchData err = %v", err)
	}
	if n := len(store.restartCalls()); n != 1 {
		t.Fatalf("RESTART'ов после первой джобы = %d, ожидается 1", n)
	}

	// Вторая джоба на другом offset: расширение уже выключено — данных без
	// нового RESTART.
	job := widenJob(6504, fileKey, 4096, 4096)
	job.Path = local
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("вторая джоба: handleFetchData err = %v", err)
	}
	if n := len(store.restartCalls()); n != 1 {
		t.Errorf("RESTART'ов = %d, ожидается 1 (wideningOff после отказа — до конца сессии)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 2 || calls[1].offset != 4096 || calls[1].length != 4096 || !bytes.Equal(calls[1].data, data[4096:8192]) {
		t.Fatalf("вторая джоба: %+v, ожидается один SUCCESS [4096, 8192) с данными", calls)
	}
	if _, _, widening := sess.summaryState(); widening != "off" {
		t.Errorf("summaryState сессии = %s, ожидается off", widening)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 2 })
}

// TestFetchRestartRejectedRearmsFirstByteClock — якорь D6: часы остановлены
// перед RESTART; после отказа взводятся заново — стоящее чтение backend
// бросается abandon'ом дедлайна первого байта (слот свободен, ровно один
// cancel-ответ на недоставленный остаток, терминал cause=watchdog).
func TestFetchRestartRejectedRearmsFirstByteClock(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = 64 << 20
	local := onTheFlyFile(t, p, backend, store, idx, 6505, "rearm.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8505)
	hook := captureOnTheFlyLog(t)
	p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	setRestartErr(store)
	release := make(chan struct{})
	p.fbackend = &stalledFetchBackend{inner: backend, release: release}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	p.WithFetchFirstByteTimeout(50 * time.Millisecond)

	job := widenJob(6505, fileKey, 0, 4096)
	job.Path = local
	done := make(chan error, 1)
	go func() {
		done <- handleFetchData(context.Background(), p, job)
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(1150 * time.Millisecond):
		t.Fatal("выполнение не освободилось за предел + 1 c (часы не перевзведены после отказа)")
	}
	if err != errFetchAbandoned {
		t.Fatalf("handleFetchData err = %v, ожидается errFetchAbandoned", err)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusCloudFileRequestCanceled || calls[0].offset != 0 || calls[0].length != 4096 || len(calls[0].data) != 0 {
		t.Fatalf("ответ оставленной джобы = %+v, ожидается один cancel-ответ [0, 4096) без данных", calls)
	}
	if n := hook.count("fetch-first-byte"); n != 1 {
		t.Errorf("предупреждений fetch-first-byte = %d, ожидается 1 (дедлайн заново)", n)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "phase=canceled", "cause=watchdog")); n != 1 {
		t.Errorf("терминалов canceled cause=watchdog = %d, ожидается 1: %v", n, fetchLines(hook, "FETCH_JOB", "phase="))
	}
	if n := hook.countWarn("FETCH_RESTART_REJECTED"); n != 1 {
		t.Errorf("Warn FETCH_RESTART_REJECTED = %d, ожидается 1", n)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestFetchRestartRejectedLaneOutcomeFollowsFinalAnswer — спека «Удержание
// полос по финальному ответу» (D4): (а) отказ RESTART + успешный ответ
// данными — пауза файла НЕ начинается (терминал completed снимает/не
// начинает); (б) отказ RESTART + отвергнутый CfExecute ответа — одна попытка
// TRANSFER_DATA, пауза файла есть, терминал (Warn) несёт hresult отказа.
func TestFetchRestartRejectedLaneOutcomeFollowsFinalAnswer(t *testing.T) {
	t.Run("успешный ответ данными — пауза файла нет", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
		const size = 64 << 20
		const fileID = 6506
		local := onTheFlyFile(t, p, backend, store, idx, fileID, "lanes-ok.bin", size, cfapi.PinStatePinned)
		const fileKey = int64(8506)
		hook := captureOnTheFlyLog(t)
		p.WithFetchLanes(true, "")
		lanes := p.newFetchLanesIfEnabled()
		if lanes == nil {
			t.Fatal("планировщик полос не создан")
		}
		p.fetchLanesPtr.Store(lanes)
		p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
		setRestartErr(store)

		job := widenJob(fileID, fileKey, 0, 4096)
		job.Path = local
		if err := handleFetchData(context.Background(), p, job); err != nil {
			t.Fatalf("handleFetchData err = %v", err)
		}
		calls := store.transferCalls()
		if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].length != 4096 {
			t.Fatalf("ответов = %d (%+v), ожидается один SUCCESS [0, 4096)", len(calls), calls)
		}
		lanes.mu.Lock()
		_, held := lanes.backoff[fileID]
		lanes.mu.Unlock()
		if held {
			t.Error("пауза файла начата (ответ данными — исход OK, удержание не начинается)")
		}
		if n := p.progress.hydrateFailed.Load(); n != 0 {
			t.Errorf("hydrateFailed = %d, ожидается 0", n)
		}
		waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
	})

	t.Run("отвергнутый ответ — пауза файла есть", func(t *testing.T) {
		p, backend, store, idx, _ := newFetchTestProvider(t)
		p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
		const size = 64 << 20
		const fileID = 6507
		local := onTheFlyFile(t, p, backend, store, idx, fileID, "lanes-fail.bin", size, cfapi.PinStatePinned)
		const fileKey = int64(8507)
		hook := captureOnTheFlyLog(t)
		p.WithFetchLanes(true, "")
		lanes := p.newFetchLanesIfEnabled()
		if lanes == nil {
			t.Fatal("планировщик полос не создан")
		}
		p.fetchLanesPtr.Store(lanes)
		p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
		setRestartErr(store)
		// Худший случай (O2 ложна): ответ данными тоже отвергнут фильтром.
		p.store = &transferFailStore{fakeStore: store}

		job := widenJob(fileID, fileKey, 0, 4096)
		job.Path = local
		if err := handleFetchData(context.Background(), p, job); err != nil {
			t.Fatalf("handleFetchData err = %v", err)
		}
		calls := store.transferCalls()
		if len(calls) != 1 || calls[0].length != 4096 {
			t.Fatalf("ответов = %d (%+v), ожидается одна попытка [0, 4096)", len(calls), calls)
		}
		lanes.mu.Lock()
		_, held := lanes.backoff[fileID]
		lanes.mu.Unlock()
		if !held {
			t.Error("пауза файла не начата (отвергнутый ответ — исход Rejected)")
		}
		// Терминал (Warn) несёт hresult отвергнутого CfExecute (у
		// transferFailStore литерал 0x8000141e — design.md O4(в)).
		if n := hook.countWarn("FETCH_JOB"); n != 1 {
			t.Fatalf("Warn FETCH_JOB = %d, ожидается 1 (терминал с hrFail)", n)
		}
		if n := len(fetchLines(hook, "FETCH_JOB", "hresult=0x8000141e")); n != 1 {
			t.Fatalf("терминал без hresult отказа: %v", fetchLines(hook, "FETCH_JOB", "phase="))
		}
		waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
	})
}

// TestFetchExplicitJobDoesNotCreateOnTheFlySession — итерация 2, D9a (форма
// стенда G-R6 — pinmix): явная джоба (CLI-гидрация запиненного файла, сессии
// osStore.Hydrate нет) сессию-на-лету НЕ создаёт — ни прямым вызовом, ни на
// fetch-пути: guard до любого I/O (ни STANDARD-запроса, ни регистрации), джоба
// обслуживается общим путём ровно диапазона (один SUCCESS [0, 8388608)),
// без RESTART, RESTART_REJECTED и watcher'а; проверка FETCH_WHOLE_FILE
// декларативная — FileSize джобы равен 0, требование «весь файл» ложно.
func TestFetchExplicitJobDoesNotCreateOnTheFlySession(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = 64 << 20
	local := onTheFlyFile(t, p, backend, store, idx, 6508, "no-otf.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8508)
	hook := captureOnTheFlyLog(t)

	// Прямая проверка guard'а (до любого I/O): сессии нет, реестр пуст,
	// STANDARD-запросов нет.
	if sess := p.sessionOnTheFly(explicitJob(6508, fileKey, 0, 8388608)); sess != nil {
		t.Fatalf("sessionOnTheFly создал сессию для явной джобы: [%d,%d)", sess.start, sess.end)
	}
	if n := registrySessionCount(p.hydration, fileKey); n != 0 {
		t.Fatalf("сессий в реестре = %d, ожидается 0 (явная джоба сессию-на-лету не создаёт)", n)
	}
	if n := standardOfCallsSnapshot(store); n != 0 {
		t.Errorf("StandardInfoOf = %d, ожидается 0 (guard до pin-проверки)", n)
	}

	// Та же джоба на fetch-пути: без сессии — общий путь, монолит ровно
	// диапазона.
	job := explicitJob(6508, fileKey, 0, 8388608)
	job.Path = local
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("handleFetchData err = %v, ожидается nil (джоба обслужена данными)", err)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("RESTART'ов = %d, ожидается 0", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != 8388608 {
		t.Fatalf("ответов = %d (%+v), ожидается ровно один SUCCESS [0, 8388608)", len(calls), calls)
	}
	if !bytes.Equal(calls[0].data, backend.files["/no-otf.bin"][:8388608]) {
		t.Error("ответ не совпал с backend (данные байт-в-байт)")
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "session=off", "explicit=1", "phase=completed", "status=0x0", "respLen=8388608", "hresult=0x0")); n != 1 {
		t.Fatalf("терминалов completed session=off explicit=1 = %d, ожидается 1: %v", n, fetchLines(hook, "FETCH_JOB", "phase="))
	}
	for _, tok := range []string{"phase=restarted", "on-the-fly hydration session", "FETCH_RESTART fileID=", onTheFlyToken, "FETCH_WHOLE_FILE"} {
		if n := hook.count(tok); n != 0 {
			t.Errorf("записей %q = %d, ожидается 0 (явная джоба вне widening)", tok, n)
		}
	}
	if n := hook.countWarn("FETCH_RESTART_REJECTED"); n != 0 {
		t.Errorf("Warn FETCH_RESTART_REJECTED = %d, ожидается 0", n)
	}
	if n := standardOfCallsSnapshot(store); n != 0 {
		t.Errorf("StandardInfoOf = %d, ожидается 0 (ни pin-проверки, ни watcher'а)", n)
	}
	if n := p.progress.hydrateDone.Load(); n != 1 {
		t.Errorf("hydrateDone = %d, ожидается 1", n)
	}
	if n := p.progress.hydrateFailed.Load(); n != 0 {
		t.Errorf("hydrateFailed = %d, ожидается 0", n)
	}
	if busy := p.bufs.Busy(); busy != 0 {
		t.Errorf("буферы не возвращены в пул: Busy = %d", busy)
	}
}

// TestFetchExplicitJobSkipsOnTheFlySession — итерация 2, D9b (путь П2): явная
// джоба при живой сессии-на-лету файла её НЕ обслуживает (нет served/observe/
// widening/watcher'а) — идёт общим путём; НЕявная мелкая джоба того же файла
// по-прежнему попадает в сессию-на-лету и расширяется RESTART'ом (I12 —
// неявные джобы без изменений).
func TestFetchExplicitJobSkipsOnTheFlySession(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 64 << 20
	local := onTheFlyFile(t, p, backend, store, idx, 6509, "skip-otf.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8509)
	hook := captureOnTheFlyLog(t)
	otf := p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	defer p.hydration.remove(fileKey, otf)

	// Явная джоба: сессию-на-лету пропускает — общий путь, монолит ровно
	// диапазона; счётчики и guard'ы сессии-на-лету не тронуты.
	job := explicitJob(6509, fileKey, 0, 8388608)
	job.Path = local
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("явная джоба: handleFetchData err = %v", err)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Fatalf("RESTART'ов = %d, ожидается 0 (явная джоба сессию-на-лету не обслуживает)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != 8388608 || !bytes.Equal(calls[0].data, backend.files["/skip-otf.bin"][:8388608]) {
		t.Fatalf("явная джоба: %+v, ожидается один SUCCESS [0, 8388608) с данными backend", calls)
	}
	if jobs, restarts, widening := otf.summaryState(); jobs != 0 || restarts != 0 || widening != "on" {
		t.Errorf("summaryState сессии-на-лету = (%d,%d,%s), ожидается (0,0,on)", jobs, restarts, widening)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "session=off", "explicit=1", "phase=completed", "hresult=0x0")); n != 1 {
		t.Errorf("терминалов completed session=off explicit=1 = %d, ожидается 1", n)
	}
	if n := hook.count(onTheFlyToken); n != 0 {
		t.Errorf("watcher'ов сессии-на-лету = %d, ожидается 0", n)
	}
	if n := standardOfCallsSnapshot(store); n != 0 {
		t.Errorf("StandardInfoOf = %d, ожидается 0", n)
	}

	// НЕявная мелкая джоба: прежнее поведение — widening сессии-на-лету,
	// RESTART (flags NONE), watcher keep.
	widen := widenJob(6509, fileKey, 8388608, 4096)
	widen.Path = local
	if err := handleFetchData(context.Background(), p, widen); err != nil {
		t.Fatalf("неявная джоба: handleFetchData err = %v", err)
	}
	rests := store.restartCalls()
	if len(rests) != 1 {
		t.Fatalf("RESTART'ов после неявной джобы = %d, ожидается 1", len(rests))
	}
	if r := rests[0]; r.flags != cfapi.OperationRestartHydrationFlagNone {
		t.Errorf("flags рестарта = %#x, ожидается NONE", r.flags)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "session=on", "explicit=0", "phase=restarted")); n != 1 {
		t.Errorf("терминалов restarted session=on explicit=0 = %d, ожидается 1", n)
	}
	if jobs, restarts, widening := otf.summaryState(); jobs != 1 || restarts != 1 || widening != "on" {
		t.Errorf("summaryState сессии-на-лету = (%d,%d,%s), ожидается (1,1,on)", jobs, restarts, widening)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
	if n := standardOfCallsSnapshot(store); n != 1 {
		t.Errorf("StandardInfoOf = %d, ожидается 1 (watcher keep)", n)
	}
}

// TestFetchExplicitJobMixedCountsOnExplicitSession — итерация 2, путь П3
// (pin-revalidate: сессия-на-лету открыта раньше сессии osStore.Hydrate):
// явная джоба числится на сессии движка, которая её обслужила (I11 — точный
// jobs= в HYDRATE_SUMMARY); сессия-на-лету её не обслуживает и не расширяет
// (widening погашен D2). НЕявная мелкая джоба — на сессии-на-лету (первая в
// списке), доставляется данными без RESTART.
func TestFetchExplicitJobMixedCountsOnExplicitSession(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = 64 << 20
	local := onTheFlyFile(t, p, backend, store, idx, 6510, "mixed-otf.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8510)
	hook := captureOnTheFlyLog(t)
	otf := p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	exp := p.hydration.add(fileKey, 0, size, hydrationBlock)
	defer p.hydration.remove(fileKey, otf)
	defer p.hydration.remove(fileKey, exp)

	// Явная джоба: обслужена сессией osStore.Hydrate (сессия-на-лету в списке
	// первая — пропущена по роду джобы).
	job := explicitJob(6510, fileKey, 0, 8388608)
	job.Path = local
	if err := handleFetchData(context.Background(), p, job); err != nil {
		t.Fatalf("явная джоба: handleFetchData err = %v", err)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Fatalf("RESTART'ов = %d, ожидается 0", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].offset != 0 || calls[0].length != 8388608 || !bytes.Equal(calls[0].data, backend.files["/mixed-otf.bin"][:8388608]) {
		t.Fatalf("явная джоба: %+v, ожидается один SUCCESS [0, 8388608) с данными backend", calls)
	}
	// Точный счётчик jobs= (I11): явная джоба числится на сессии движка.
	if jobs, _, _ := exp.summaryState(); jobs != 1 {
		t.Fatalf("jobs сессии osStore.Hydrate = %d, ожидается 1 (явная джоба обслужена и числится на сессии движка)", jobs)
	}
	if _, restarts, widening := exp.summaryState(); restarts != 0 || widening != "na" {
		t.Errorf("summaryState сессии osStore.Hydrate = (restarts=%d, widening=%s), ожидается (0, na)", restarts, widening)
	}
	if jobs, restarts, widening := otf.summaryState(); jobs != 0 || restarts != 0 || widening != "off" {
		t.Errorf("summaryState сессии-на-лету = (%d,%d,%s), ожидается (0,0,off) — гашение D2", jobs, restarts, widening)
	}
	if n := len(fetchLines(hook, "FETCH_JOB", "session=on", "explicit=1", "phase=completed", "hresult=0x0")); n != 1 {
		t.Errorf("терминалов completed session=on explicit=1 = %d, ожидается 1", n)
	}
	if n := hook.count(onTheFlyToken); n != 0 {
		t.Errorf("watcher'ов сессии-на-лету = %d, ожидается 0", n)
	}

	// НЕявная мелкая джоба: сессия-на-лету (первая в списке) обслужила данными,
	// RESTART нет (widening погашен D2), watcher keep.
	widen := widenJob(6510, fileKey, 8388608, 4096)
	widen.Path = local
	if err := handleFetchData(context.Background(), p, widen); err != nil {
		t.Fatalf("неявная джоба: handleFetchData err = %v", err)
	}
	calls = store.transferCalls()
	if len(calls) != 2 || calls[1].status != cfapi.StatusSuccess || calls[1].offset != 8388608 || calls[1].length != 4096 || !bytes.Equal(calls[1].data, backend.files["/mixed-otf.bin"][8388608:8392704]) {
		t.Fatalf("неявная джоба: %+v, ожидается один SUCCESS [8388608, 8392704) с данными", calls)
	}
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("RESTART'ов = %d, ожидается 0 (widening перекрытой сессии погашен D2)", n)
	}
	if jobs, restarts, widening := otf.summaryState(); jobs != 1 || restarts != 0 || widening != "off" {
		t.Errorf("summaryState сессии-на-лету = (%d,%d,%s), ожидается (1,0,off)", jobs, restarts, widening)
	}
	if jobs, _, _ := exp.summaryState(); jobs != 1 {
		t.Errorf("jobs сессии osStore.Hydrate = %d, ожидается 1", jobs)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestFetchSessionStateOfExplicitJob — итерация 2, D9b/D9c (чистый реестр):
// session= и lookupFor классифицируют по роду джобы — явная джоба считается
// только на сессии osStore.Hydrate (сессии-на-лету пропускаются), неявная —
// на первой покрывающей сессии списка; lookup — прежняя обёртка (неявные).
// nil-реестр и ключ 0 — na/nil.
func TestFetchSessionStateOfExplicitJob(t *testing.T) {
	reg := newHydrationRegistry()
	otf := reg.addOnTheFly(8509, 0, 4<<20, hydrationBlock)

	// Только сессия-на-лету: неявная джоба — on, явная — off.
	if st := fetchSessionStateOf(reg, 8509, 0, false); st != "on" {
		t.Errorf("session= неявной джобы = %s, ожидается on", st)
	}
	if st := fetchSessionStateOf(reg, 8509, 0, true); st != "off" {
		t.Errorf("session= явной джобы = %s, ожидается off (сессия-на-лету пропущена)", st)
	}

	// Обе сессии (сессия-на-лету в списке первая): явная — на сессии
	// osStore.Hydrate, неявная — на сессии-на-лету.
	exp := reg.add(8509, 0, 4<<20, hydrationBlock)
	if st := fetchSessionStateOf(reg, 8509, 0, false); st != "on" {
		t.Errorf("session= неявной джобы = %s, ожидается on", st)
	}
	if st := fetchSessionStateOf(reg, 8509, 0, true); st != "on" {
		t.Errorf("session= явной джобы = %s, ожидается on", st)
	}
	if s := reg.lookupFor(8509, 0, true); s != exp {
		t.Error("lookupFor(true) вернул не сессию osStore.Hydrate")
	}
	if s := reg.lookupFor(8509, 0, false); s != otf {
		t.Error("lookupFor(false) вернул не первую сессию списка (сессию-на-лету)")
	}
	if s := reg.lookup(8509, 0); s != otf {
		t.Error("lookup (обёртка неявной джобы) вернул не сессию-на-лету")
	}

	// Реестр только с сессией add (ключ 8510): джоба любого рода — на сессии.
	reg2 := newHydrationRegistry()
	exp2 := reg2.add(8510, 0, 4<<20, hydrationBlock)
	if s := reg2.lookupFor(8510, 0, true); s != exp2 {
		t.Error("lookupFor(true) вернул не сессию add (ключ 8510)")
	}
	if st := fetchSessionStateOf(reg2, 8510, 0, false); st != "on" {
		t.Errorf("session= неявной джобы = %s, ожидается on", st)
	}
	if st := fetchSessionStateOf(reg2, 8510, 0, true); st != "on" {
		t.Errorf("session= явной джобы = %s, ожидается on", st)
	}

	// nil-реестр и ключ 0 — определять не по чему.
	if st := fetchSessionStateOf(nil, 1, 0, true); st != "na" {
		t.Errorf("session= без реестра = %s, ожидается na", st)
	}
	if st := fetchSessionStateOf(reg, 0, 0, true); st != "na" {
		t.Errorf("session= с ключом 0 = %s, ожидается na", st)
	}
	var nilReg *hydrationRegistry
	if s := nilReg.lookupFor(1, 0, true); s != nil {
		t.Error("lookupFor без реестра вернул сессию")
	}
}
