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

// Тесты сессии-на-лету для self-fetch запиненных файлов (change
// add-session-on-the-fly, follow-up add-fetch-diagnostics; вердикт
// mac-архитектора «быстрый путь, guard'ы сессий и widening переиспользуются»):
// платформенная pin-гидрация (cldflt U5) идёт МИМО store.Hydrate — self-fetch
// без сессии дробится на 4–36 КиБ джобы (~12 КиБ/с). Якоря: pin-проверка —
// ТОЛЬКО при создании сессии (один STANDARD-запрос на файл; на пути ответа
// синхронных StandardInfoOf нет — circular wait, инцидент 12.12); снятие
// после unpin — асинхронно после терминала джобы (watchOnTheFlyPin,
// Eventually по логу pin-probe), следующая джоба — монолит; гоночное
// двойное создание дедуплицируется реестром. Store — fakeStore (STANDARD
// PinState/StatOf — карты, standardOfCalls — счётчик хука), backend —
// fakeFetchBackend (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// onTheFlyToken — grep-якорь асинхронного watcher'а pin (watchOnTheFlyPin):
// каждый сеанс сессии-на-лету в тестах дожидается своего watcher'а по числу
// записей — детерминизм счётчика StandardInfoOf и отсутствие утечки
// горутин в следующие тесты (logCapture не снимается до конца прогона).
const onTheFlyToken = "on-the-fly pin-probe"

// onTheFlyFile — файл под сессию-на-лету: данные в backend, путь в индексе,
// STANDARD-запись (pin state) и логический размер (StatOf) в fakeStore.
// Возвращает локальный путь плейсхолдера (NormalizedPath задания в проде).
func onTheFlyFile(t *testing.T, p *Provider, backend *fakeFetchBackend, store *fakeStore, idx *Index, ino uint64, name string, size int64, pinState uint32) string {
	t.Helper()
	backend.files["/"+name] = patternBytes(int(size))
	if err := idx.Put(ino, "/"+name); err != nil {
		t.Fatalf("index put: %v", err)
	}
	local := filepath.Join(p.root, name)
	store.mu.Lock()
	if store.standard == nil {
		store.standard = map[string]*cfapi.CFPlaceholderStandardInfo{}
	}
	if store.stats == nil {
		store.stats = map[string]fakeStat{}
	}
	store.standard[local] = &cfapi.CFPlaceholderStandardInfo{PinState: pinState}
	store.stats[local] = fakeStat{size: size}
	store.mu.Unlock()
	return local
}

// setPin меняет pin-состояние STANDARD-записи пути (модель unpin/re-pin
// пользователя — sessionOnTheFly и watchOnTheFlyPin читают STANDARD через
// StandardInfoOf, как osStore).
func setPin(store *fakeStore, local string, pinState uint32) {
	store.mu.Lock()
	store.standard[local].PinState = pinState
	store.mu.Unlock()
}

// standardOfCallsSnapshot — число STANDARD-запросов StandardInfoOf хука
// fakeStore (детерминизм: watcher'ы дожидаются по логу onTheFlyToken).
func standardOfCallsSnapshot(store *fakeStore) int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.standardOfCalls
}

// registrySessionCount — число сессий файла в реестре (прямой доступ
// in-package: счётчик нужен только тестам дедупликации).
func registrySessionCount(reg *hydrationRegistry, fileKey int64) int {
	if reg == nil {
		return 0
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(reg.sessions[fileKey])
}

// captureOnTheFlyLog — hook лога на Debug-уровне (logCapture не снимается до
// конца прогона; уровень пакета по умолчанию Info — Debug-строки watcher'а
// не выдаёт). Восстановление уровня — по Cleanup (логгер — синглтон пакета).
func captureOnTheFlyLog(t *testing.T) *logCapture {
	t.Helper()
	hook := &logCapture{}
	prevLevel := logger.GetLevel()
	logger.AddHook(hook)
	logger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() { logger.SetLevel(prevLevel) })
	return hook
}

// TestFetchOnTheFlyPinnedSelfRestart — спека «Self-fetch запиненного файла
// без сессии»: джоба к самому себе (initiator=self) по запиненному
// плейсхолдеру создаёт сессию-на-лету [0, размер) с блоком W и бюджетом
// 2×ceil(диапазон/W)+8 и отвечает RESTART_HYDRATION БЕЗ чтения backend и
// БЕЗ TransferData. Pin-проверка — один STANDARD-запрос при создании плюс
// один асинхронный у watcher'а (pin активен — сессия остаётся); других
// StandardInfoOf нет.
func TestFetchOnTheFlyPinnedSelfRestart(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1} // как у заданий fetchJob — initiator=self
	const size = int64(4) << 20
	local := onTheFlyFile(t, p, backend, store, idx, 81, "pin.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8001)
	hook := captureOnTheFlyLog(t)

	job := widenJob(81, fileKey, 0, 4096)
	job.Path = local
	handleFetchData(context.Background(), p, job)

	rests := store.restartCalls()
	if len(rests) != 1 {
		t.Fatalf("ответов RESTART_HYDRATION = %d, ожидается 1 (transfers=%d)", len(rests), len(store.transferCalls()))
	}
	if r := rests[0]; r.flags != cfapi.OperationRestartHydrationFlagNone {
		t.Errorf("flags = %#x, ожидается NONE", r.flags)
	}
	if n := len(store.transferCalls()); n != 0 {
		t.Errorf("TRANSFER_DATA при рестарте = %d, ожидается 0 (ответ без данных)", n)
	}
	if backend.opens() != 0 {
		t.Errorf("backend открыт при рестарте: %d открытий, ожидается 0", backend.opens())
	}
	sess := p.hydration.lookup(fileKey, 0)
	if sess == nil {
		t.Fatal("сессия-на-лету не зарегистрирована")
	}
	if !sess.isOnTheFly() {
		t.Error("сессия не помечена как на-лету")
	}
	if sess.start != 0 || sess.end != size || sess.block != hydrationBlock {
		t.Errorf("диапазон сессии [%d,%d) block=%d, ожидается [0,%d) block=W", sess.start, sess.end, sess.block, size)
	}
	if _, budget := sess.restartStats(); budget != 2*int((size+hydrationBlock-1)/hydrationBlock)+8 {
		t.Errorf("бюджет рестартов = %d, ожидается %d (2×ceil(диапазон/W)+8)", budget, 2*int((size+hydrationBlock-1)/hydrationBlock)+8)
	}
	if p.hydration.lookup(fileKey, size-1) == nil {
		t.Error("сессия не покрывает конец диапазона файла")
	}
	// Pin-проверка: создание (sync) + watcher (async, pin активен — keep).
	// Больше StandardInfoOf на пути ответа нет.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
	if n := standardOfCallsSnapshot(store); n != 2 {
		t.Errorf("StandardInfoOf = %d, ожидается 2 (создание + watcher keep); лишний вызов — синхронная перепроверка на пути ответа", n)
	}
	if p.hydration.lookup(fileKey, 0) == nil {
		t.Error("watcher снял сессию при активном pin")
	}
}

// TestFetchOnTheFlyNotPinnedAndForeign — спеки «Файл НЕ запинен — без
// сессии» и «сессия — только для self»: self-fetch не-запиненного файла и
// foreign-джоба запиненного обслуживаются монолитом (данные байт-в-байт),
// RESTART не выпускается, сессия не регистрируется, watcher не заводится
// (стандартный запрос — только одна pin-проверка создания первой джобы).
func TestFetchOnTheFlyNotPinnedAndForeign(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = int64(4) << 20
	local := onTheFlyFile(t, p, backend, store, idx, 82, "plain.bin", size, cfapi.PinStateUnpinned)
	const fileKey = int64(8002)
	hook := captureOnTheFlyLog(t)

	// Self-fetch НЕ-запиненного файла — монолит без сессии; одна отклонённая
	// pin-проверка создания.
	job := widenJob(82, fileKey, 0, 4096)
	job.Path = local
	handleFetchData(context.Background(), p, job)
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("не-запиненный self-fetch получил RESTART: %d", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || calls[0].length != 4096 || !bytes.Equal(calls[0].data, patternBytes(int(size))[:4096]) {
		t.Fatalf("не-запиненный self-fetch: %+v, ожидается монолит 4096 с данными", calls)
	}
	if p.hydration.lookup(fileKey, 0) != nil {
		t.Error("сессия создана для не-запиненного файла")
	}
	if n := standardOfCallsSnapshot(store); n != 1 {
		t.Errorf("StandardInfoOf = %d, ожидается 1 (pin-проверка создания отклонена)", n)
	}

	// Запиненный файл, но foreign-инициатор — сессии-на-лету нет: pin-гидрация
	// движка является self-fetch'ем, чужие чтения сессию не заводят (и не
	// тратят STANDARD-запрос).
	setPin(store, local, cfapi.PinStatePinned)
	foreign := widenJob(82, fileKey, 0, 4096)
	foreign.ConnectionKey = cfapi.ConnectionKey{Internal: 2}
	handleFetchData(context.Background(), p, foreign)
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("foreign-джоба запиненного файла получила RESTART: %d", n)
	}
	calls = store.transferCalls()
	if len(calls) != 2 || calls[1].length != 4096 || !bytes.Equal(calls[1].data, patternBytes(int(size))[:4096]) {
		t.Fatalf("foreign-джоба: %+v, ожидается второй монолит 4096 с данными", calls)
	}
	if p.hydration.lookup(fileKey, 0) != nil {
		t.Error("сессия создана для foreign-инициатора")
	}
	if n := standardOfCallsSnapshot(store); n != 1 {
		t.Errorf("StandardInfoOf = %d, ожидается 1 (foreign-джоба не проверяет pin)", n)
	}
	if n := hook.count(onTheFlyToken); n != 0 {
		t.Errorf("watcher pin запущен без сессии-на-лету: %d записей", n)
	}
}

// TestFetchOnTheFlyGuards — спеки «Один restart на offset» и «Неэффективный
// restart» на сессии-на-лету: повторный fetch на расширенном offset не
// выпускает второй RESTART (данные монолитом), а observe (len < W/2 на
// расширенном offset) отключает расширение ДО КОНЦА сессии — джоба на
// другом offset больше не рестартует. Пин-перепроверок на пути ответа нет:
// три сессионные джобы — три асинхронных watcher'а (pin активен — keep).
func TestFetchOnTheFlyGuards(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = int64(4) << 20
	// Путь задания не задаётся: pin-проверка создания идёт по индексу
	// (fallback onTheFlyPathOf — NormalizedPath у джоб гуардов пуст).
	onTheFlyFile(t, p, backend, store, idx, 83, "guard.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8003)
	hook := captureOnTheFlyLog(t)

	// Первая джоба — сессия-на-лету и RESTART на offset 0.
	handleFetchData(context.Background(), p, widenJob(83, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Fatalf("первый fetch: RESTART'ов = %d, ожидается 1", n)
	}
	// Повтор на том же offset: «один на offset», данные монолитом; len < W/2
	// на расширенном offset — observe гасит расширение.
	handleFetchData(context.Background(), p, widenJob(83, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Errorf("повторный fetch на тот же offset получил второй RESTART: всего %d", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].length != 4096 || !bytes.Equal(calls[0].data, patternBytes(int(size))[:4096]) {
		t.Fatalf("повторный fetch обслужен %d ответами (%+v), ожидается один монолит 4096", len(calls), calls)
	}
	// Джоба на другом offset: расширение отключено (неэффективность) — без
	// RESTART, монолит.
	handleFetchData(context.Background(), p, widenJob(83, fileKey, 4096, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Errorf("джоба на другом offset получила RESTART после неэффективности: всего %d", n)
	}
	calls = store.transferCalls()
	if len(calls) != 2 || calls[1].offset != 4096 || calls[1].length != 4096 {
		t.Fatalf("третья джоба: %+v, ожидается монолит 4096 на off=4096", calls)
	}
	sess := p.hydration.lookup(fileKey, 0)
	if sess == nil {
		t.Fatal("сессия-на-лету пропала при активном pin")
	}
	if _, _, widening := sess.summaryState(); widening != "off" {
		t.Errorf("widening сессии = %q, ожидается off (guard неэффективности)", widening)
	}
	// Три сессионные джобы — три watcher'а (keep); перепроверок на пути
	// ответа нет: счётчик StandardInfoOf = 1 создание + 3 watcher'а.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 3 })
	if n := standardOfCallsSnapshot(store); n != 4 {
		t.Errorf("StandardInfoOf = %d, ожидается 4 (создание + 3 watcher'а keep)", n)
	}
}

// TestFetchOnTheFlyUnpinAsyncRemoval — спека «После снятия pin сессия
// снята»: unpin сессия-на-лету синхронно не наблюдает (перепроверок на пути
// ответа нет) — джоба, пришедшая сразу после unpin, ещё получает RESTART от
// живой сессии, а её асинхронный watcher снимает сессию; СЛЕДУЮЩАЯ джоба
// видит отсутствие сессии, не создаёт новой (файл не pinned) и уходит
// монолитом без RESTART.
func TestFetchOnTheFlyUnpinAsyncRemoval(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = int64(4) << 20
	local := onTheFlyFile(t, p, backend, store, idx, 84, "unpin.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8004)
	hook := captureOnTheFlyLog(t)

	// Self-fetch запиненного файла — сессия-на-лету и RESTART; watcher keep.
	handleFetchData(context.Background(), p, widenJob(84, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Fatalf("запиненный fetch: RESTART'ов = %d, ожидается 1", n)
	}
	if p.hydration.lookup(fileKey, 0) == nil {
		t.Fatal("сессия-на-лету не зарегистрирована")
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })

	// Unpin (модель CfSetPinState пользователем).
	setPin(store, local, cfapi.PinStateUnpinned)

	// Джоба сразу после unpin: синхронной перепроверки нет — сессия ещё жива,
	// RESTART; её watcher снимает сессию асинхронно.
	handleFetchData(context.Background(), p, widenJob(84, fileKey, 8192, 4096))
	if n := len(store.restartCalls()); n != 2 {
		t.Errorf("джоба после unpin: RESTART'ов = %d, ожидается 2 (сессия ещё не снята асинхронно)", n)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 2 })
	if p.hydration.lookup(fileKey, 8192) != nil {
		t.Error("сессия-на-лету не снята watcher'ом после unpin")
	}

	// СЛЕДУЮЩАЯ джоба: сессии нет, новая не создаётся (не pinned) — монолит
	// без RESTART; одна отклонённая pin-проверка создания, watcher'а нет.
	handleFetchData(context.Background(), p, widenJob(84, fileKey, 12288, 4096))
	if n := len(store.restartCalls()); n != 2 {
		t.Errorf("джоба после снятия сессии: RESTART'ов = %d, ожидается 2 (без новых)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].offset != 12288 || calls[0].length != 4096 || !bytes.Equal(calls[0].data, patternBytes(int(size))[12288:12288+4096]) {
		t.Fatalf("джоба после снятия сессии: %+v, ожидается монолит 4096 на off=12288 с данными", calls)
	}
	if p.hydration.lookup(fileKey, 12288) != nil {
		t.Error("новая сессия создана для не-запиненного файла")
	}
	// Счётчик: 1 создание + 2 watcher'а + 1 отклонённая pin-проверка.
	if n := standardOfCallsSnapshot(store); n != 4 {
		t.Errorf("StandardInfoOf = %d, ожидается 4 (создание + 2 watcher'а + отклонённая проверка)", n)
	}
	if n := hook.count(onTheFlyToken); n != 2 {
		t.Errorf("watcher'ов = %d, ожидается 2 (у джобы без сессии watcher'а нет)", n)
	}
}

// TestFetchOnTheFlyCreationDedup — спека «Гонка двойного создания»: параллельные
// self-fetch одного файла дедуплицируются реестром (addOnTheFly возвращает
// существующую покрывающую сессию) — одна сессия, оба fetch'а рестартуют;
// не-перекрывающийся диапазон создаёт отдельную сессию.
func TestFetchOnTheFlyCreationDedup(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = int64(8) << 20
	onTheFlyFile(t, p, backend, store, idx, 85, "dedup.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8005)
	hook := captureOnTheFlyLog(t)

	// Юнит-часть дедупа: повторный addOnTheFly того же диапазона возвращает
	// ту же сессию; не-перекрывающийся start — новую.
	first := p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	second := p.hydration.addOnTheFly(fileKey, 0, size, hydrationBlock)
	if first != second {
		t.Fatal("повторный addOnTheFly создал вторую сессию того же диапазона")
	}
	if n := registrySessionCount(p.hydration, fileKey); n != 1 {
		t.Fatalf("сессий в реестре = %d, ожидается 1", n)
	}
	third := p.hydration.addOnTheFly(fileKey, size, 2*size, hydrationBlock)
	if third == first {
		t.Fatal("не-перекрывающийся диапазон переиспользовал чужую сессию")
	}
	if n := registrySessionCount(p.hydration, fileKey); n != 2 {
		t.Fatalf("сессий в реестре = %d, ожидается 2 (по одной на диапазон)", n)
	}
	p.hydration.remove(fileKey, first)
	p.hydration.remove(fileKey, third)

	// Сквозная гонка: два self-fetch одновременно (lookup и add не атомарны)
	// — одна сессия на файл, оба fetch'а рестартуют (offsets разные), данных
	// нет, backend не открыт.
	jobA := widenJob(85, fileKey, 0, 4096)
	jobB := widenJob(85, fileKey, 4096, 4096)
	jobB.TransferKey = cfapi.TransferKey(300)
	jobB.RequestKey = cfapi.RequestKey(400)
	var wg sync.WaitGroup
	wg.Add(2)
	for _, j := range []*cfapi.FetchDataJob{jobA, jobB} {
		go func(job *cfapi.FetchDataJob) {
			defer wg.Done()
			handleFetchData(context.Background(), p, job)
		}(j)
	}
	wg.Wait()
	if n := registrySessionCount(p.hydration, fileKey); n != 1 {
		t.Errorf("гонка создала %d сессий, ожидается 1 (дедуп addOnTheFly)", n)
	}
	if n := len(store.restartCalls()); n != 2 {
		t.Errorf("RESTART'ов = %d, ожидается 2 (по одному на offset)", n)
	}
	if n := len(store.transferCalls()); n != 0 {
		t.Errorf("TRANSFER_DATA при рестартах = %d, ожидается 0", n)
	}
	if backend.opens() != 0 {
		t.Errorf("backend открыт при рестартах: %d", backend.opens())
	}
	// Оба fetch'а обслужены сессией — два watcher'а (keep, pin активен).
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 2 })
	if p.hydration.lookup(fileKey, 0) == nil {
		t.Error("сессия пропала при активном pin")
	}
}

// TestFetchOnTheFlyWatchErrorKeepsSession — design D2: отказ STANDARD-запроса
// в watcher-пробе — НЕ unpin: сессия остаётся (снимается только ОПРЕДЕЛЁННЫЙ
// ответ не-Pinned / «не плейсхолдер», StandardInfoOfPath-сентинел). Отказ
// инъектируется стандартным хуком fakeStore (standardOfErr) — тот же канал,
// что у классификации identity (A1).
func TestFetchOnTheFlyWatchErrorKeepsSession(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1}
	const size = int64(4) << 20
	local := onTheFlyFile(t, p, backend, store, idx, 86, "watcherr.bin", size, cfapi.PinStatePinned)
	const fileKey = int64(8006)
	hook := captureOnTheFlyLog(t)

	// Сессия-на-лету создана, watcher keep (pin активен).
	handleFetchData(context.Background(), p, widenJob(86, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Fatalf("первый fetch: RESTART'ов = %d, ожидается 1", n)
	}
	if p.hydration.lookup(fileKey, 0) == nil {
		t.Fatal("сессия-на-лету не зарегистрирована")
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })

	// Отказ STANDARD-запроса: watcher НЕ снимает сессию (ответа нет —
	// снимать нечем, D2); сессионные джобы продолжают рестартовать.
	store.mu.Lock()
	if store.standardOfErr == nil {
		store.standardOfErr = map[string]error{}
	}
	store.standardOfErr[local] = errFake("fake: state query failed")
	store.mu.Unlock()
	handleFetchData(context.Background(), p, widenJob(86, fileKey, 8192, 4096))
	if n := len(store.restartCalls()); n != 2 {
		t.Errorf("джоба при отказе проверки: RESTART'ов = %d, ожидается 2", n)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 2 })
	if p.hydration.lookup(fileKey, 8192) == nil {
		t.Error("watcher снял сессию по ОТКАЗАВШЕМУСЯ запросу состояния (против D2)")
	}

	// Определённый ответ не-Pinned (ошибка устранена, unpin): watcher снимает.
	setPin(store, local, cfapi.PinStateUnpinned)
	store.mu.Lock()
	delete(store.standardOfErr, local)
	store.mu.Unlock()
	handleFetchData(context.Background(), p, widenJob(86, fileKey, 12288, 4096))
	if n := len(store.restartCalls()); n != 3 {
		t.Errorf("джоба перед снятием: RESTART'ов = %d, ожидается 3 (сессия ещё жива)", n)
	}
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 3 })
	if p.hydration.lookup(fileKey, 12288) != nil {
		t.Error("watcher не снял сессию по определённому не-Pinned")
	}

	// Следующая джоба: сессии нет, создание отклонено (не pinned) — монолит.
	handleFetchData(context.Background(), p, widenJob(86, fileKey, 16384, 4096))
	if n := len(store.restartCalls()); n != 3 {
		t.Errorf("джоба после снятия: RESTART'ов = %d, ожидается 3 (без новых)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].offset != 16384 || calls[0].length != 4096 || !bytes.Equal(calls[0].data, patternBytes(int(size))[16384:16384+4096]) {
		t.Fatalf("джоба после снятия: %+v, ожидается монолит 4096 на off=16384 с данными", calls)
	}
	// Счётчик: 2 создания (первый и последний fetch) + 3 watcher'а.
	if n := standardOfCallsSnapshot(store); n != 5 {
		t.Errorf("StandardInfoOf = %d, ожидается 5 (2 создания + 3 watcher'а)", n)
	}
}
