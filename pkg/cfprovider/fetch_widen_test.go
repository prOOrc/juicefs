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

// Тесты расширения мелких FETCH_DATA активной сессии (change
// add-explicit-self-hydration, дизайн C2, задача T3; якоря спеки — имена
// тестов): решение widening'а и guard'ы — один RESTART на offset, отключение
// при неэффективности (повторный fetch с len < W/2), бюджет
// 2×ceil(диапазон/W)+8, хвост сессии и крупная джоба — без RESTART, нет
// сессии — обычный монолит. Widening — ТОЛЬКО сессий-на-лету (change
// fix-cfapi-hydration-restart-rejected): сессии сценариев открываются
// addOnTheFly, каждый тест с провайдером дожидается своего pin-наблюдателя
// (onTheFlyToken). Пакет cfprovider, последовательные; реальный
// CfExecute невоспроизводим — store подменный (fakeStore.RestartHydration),
// backend — fakeFetchBackend (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// widenJob — FETCH_DATA задания сессии: fileID — inode (FileID, индекс),
// fileKey — ключ реестра сессий (CF_CALLBACK_INFO.FileId), FileIdentity —
// эхо identity колбэка (inode LE 8 байт, как шлёт thunk).
func widenJob(fileID uint64, fileKey int64, off, length int64) *cfapi.FetchDataJob {
	job := fetchJob(fileID, off, length)
	job.FileKey = fileKey
	identity := make([]byte, 8)
	binary.LittleEndian.PutUint64(identity, fileID)
	job.FileIdentity = identity
	return job
}

// TestFetchWideningDecision — спека «Мелкий fetch в сессии» и «Нет сессии»:
// мелкий fetch (4096) файла с активной сессией отвечает RESTART_HYDRATION
// (флаги NONE, эхо identity) БЕЗ чтения backend и БЕЗ TransferData; джоба
// того же файла ВНЕ сессии обслуживается обычным монолитом.
func TestFetchWideningDecision(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/widen.bin"] = patternBytes(4 << 20)
	if err := idx.Put(71, "/widen.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	const fileKey = int64(7001)
	hook := captureOnTheFlyLog(t)
	sess := p.hydration.addOnTheFly(fileKey, 0, 216<<20, hydrationBlock) // спека: сессия [0, 216 МиБ)

	handleFetchData(context.Background(), p, widenJob(71, fileKey, 0, 4096))

	rests := store.restartCalls()
	if len(rests) != 1 {
		t.Fatalf("ответов RESTART_HYDRATION = %d, ожидается 1 (transfers=%d)", len(rests), len(store.transferCalls()))
	}
	r := rests[0]
	if r.flags != cfapi.OperationRestartHydrationFlagNone {
		t.Errorf("flags = %#x, ожидается NONE", r.flags)
	}
	job := widenJob(71, fileKey, 0, 4096)
	if r.transferKey != job.TransferKey || r.requestKey != job.RequestKey {
		t.Errorf("ключи ответа (%d/%d) не совпали с заданием (%d/%d)", r.transferKey, r.requestKey, job.TransferKey, job.RequestKey)
	}
	if !bytes.Equal(r.identity, job.FileIdentity) {
		t.Error("эхо identity не совпало с identity колбэка")
	}
	if n := len(store.transferCalls()); n != 0 {
		t.Errorf("TRANSFER_DATA при рестарте = %d, ожидается 0 (ответ без данных)", n)
	}
	if backend.opens() != 0 {
		t.Errorf("backend открыт при рестарте: %d открытий, ожидается 0", backend.opens())
	}
	p.hydration.remove(fileKey, sess)

	// «Нет сессии»: тот же файл без активной сессии — обычный монолит
	// (данные байт-в-байт, RESTART не выпускается).
	handleFetchData(context.Background(), p, widenJob(71, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Errorf("вне сессии RESTART выпущен: %d всего, ожидается 1 (только первый)", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("вне сессии ответов TRANSFER_DATA = %d, ожидается 1", len(calls))
	}
	if calls[0].status != cfapi.StatusSuccess || calls[0].length != 4096 || !bytes.Equal(calls[0].data, patternBytes(4 << 20)[:4096]) {
		t.Errorf("вне сессии джоба: status=%#x len=%d (ожидается монолит 4096 с данными)", uint32(calls[0].status), calls[0].length)
	}
	// Один сессионный терминал (рестарт) — один pin-наблюдатель; вторая джоба
	// вне сессии наблюдателя не заводит.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestFetchWideningTailAndLarge — спека «Хвост сессии» и «Уже крупный
// fetch»: джоба с off+len >= конец сессии и джоба с len >= W обслуживаются
// без RESTART_HYDRATION (доставка данных обычным путём — крупная порциями,
// C4).
func TestFetchWideningTailAndLarge(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const end = int64(32) << 20 // сессия [0, 32 МиБ)
	backend.files["/tail.bin"] = patternBytes(int(end))
	if err := idx.Put(72, "/tail.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	const fileKey = int64(7002)
	hook := captureOnTheFlyLog(t)
	sess := p.hydration.addOnTheFly(fileKey, 0, end, hydrationBlock)

	// Хвост: off+len == конец сессии — без RESTART, монолит 4096.
	handleFetchData(context.Background(), p, widenJob(72, fileKey, end-4096, 4096))
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("хвост сессии получил RESTART: %d, ожидается 0", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].offset != end-4096 || calls[0].length != 4096 {
		t.Fatalf("хвост: ответов %d (%+v), ожидается один 4096 на off=%d", len(calls), calls, end-4096)
	}

	// Уже крупный fetch: len == W — без RESTART; доставка порциями (C4).
	store.mu.Lock()
	store.transfers = nil
	store.mu.Unlock()
	handleFetchData(context.Background(), p, widenJob(72, fileKey, 0, hydrationBlock))
	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("крупный fetch получил RESTART: %d, ожидается 0", n)
	}
	calls = store.transferCalls()
	if len(calls) != int(hydrationBlock/hydrationPortion) {
		t.Fatalf("крупная джоба: порций %d, ожидается %d", len(calls), hydrationBlock/hydrationPortion)
	}
	for i, c := range calls {
		wantOff := int64(i) * hydrationPortion
		if c.status != cfapi.StatusSuccess || c.offset != wantOff || c.length != hydrationPortion {
			t.Errorf("порция %d: status=%#x off=%d len=%d, ожидается success %d+%d", i, uint32(c.status), c.offset, c.length, wantOff, hydrationPortion)
		}
	}
	p.hydration.remove(fileKey, sess)
	// Обе джобы сессионные (хвост и крупная) — два pin-наблюдателя.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 2 })
}

// TestFetchWideningOnePerOffset — спека «Один restart на offset»: повторный
// fetch на уже расширенный offset отвечает обычной доставкой без второго
// RESTART_HYDRATION.
func TestFetchWideningOnePerOffset(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/once.bin"] = patternBytes(4 << 20)
	if err := idx.Put(73, "/once.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	const fileKey = int64(7003)
	hook := captureOnTheFlyLog(t)
	sess := p.hydration.addOnTheFly(fileKey, 0, 216<<20, hydrationBlock)

	handleFetchData(context.Background(), p, widenJob(73, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Fatalf("первый fetch: RESTART'ов = %d, ожидается 1", n)
	}
	handleFetchData(context.Background(), p, widenJob(73, fileKey, 0, 4096))
	if n := len(store.restartCalls()); n != 1 {
		t.Errorf("повторный fetch на тот же offset получил второй RESTART: всего %d", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].length != 4096 {
		t.Errorf("повторный fetch обслужен %d ответами (%+v), ожидается один обычный 4096", len(calls), calls)
	}
	p.hydration.remove(fileKey, sess)
	// Обе джобы сессионные (рестарт и повтор) — два pin-наблюдателя.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 2 })
}

// TestHydrationSessionWideningOnePerOffsetGuard — изолированный guard «один
// restart на offset» на уровне реестра (без backend и fetch-пути): повторное
// widening-решение на том же offset не выдаёт второй RESTART (мутант без
// s.restarted[off] — красный). Повтор длиной ровно W/2 — guard
// неэффективности (len < W/2) не включает: отказ именно от guard'а offset'а.
func TestHydrationSessionWideningOnePerOffsetGuard(t *testing.T) {
	s := newHydrationRegistry().addOnTheFly(1, 0, 216<<20, hydrationBlock)
	if ok, n := s.widening(0, 4096); !ok || n != hydrationBlock {
		t.Fatalf("widening(0,4096) = (%v,%d), ожидается (true, W)", ok, n)
	}
	// observe с len = W/2 (НЕ < W/2) расширение не отключает.
	s.observe(0, hydrationBlock/2)
	if _, _, widening := s.summaryState(); widening != "on" {
		t.Fatalf("summaryState после observe(0, W/2) = %s, ожидается on (неэффективности нет)", widening)
	}
	if ok, _ := s.widening(0, hydrationBlock/2); ok {
		t.Fatal("второй RESTART на том же offset выдан (guard «один на offset» не сработал)")
	}
}

// TestHydrationSessionWideningLargeJobGuard — изолированный guard «уже
// крупный fetch» на уровне реестра (без backend): джоба длиной ровно W
// сессии [0, 64 МиБ) не расширяется (мутант без length >= s.block —
// красный), джоба длиной W/2 того же offset расширяется.
func TestHydrationSessionWideningLargeJobGuard(t *testing.T) {
	s := newHydrationRegistry().addOnTheFly(1, 0, 64<<20, hydrationBlock)
	if ok, _ := s.widening(0, hydrationBlock); ok {
		t.Fatal("джоба длиной W расширена (guard length >= W не сработал)")
	}
	if ok, n := s.widening(0, hydrationBlock/2); !ok || n != hydrationBlock {
		t.Fatalf("widening(0, W/2) = (%v,%d), ожидается (true, W)", ok, n)
	}
}

// TestFetchWideningCanceledJob — спека «Отмена гидратации» (SoT
// domain-cfapi-provider) на сессионном пути: отменённая джоба активной
// сессии получает cancel-ответ (запрошенный диапазон без данных), а НЕ
// RESTART_HYDRATION; backend не открывается.
func TestFetchWideningCanceledJob(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	backend.files["/cancel-w.bin"] = patternBytes(1 << 20)
	if err := idx.Put(74, "/cancel-w.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	const fileKey = int64(7004)
	hook := captureOnTheFlyLog(t)
	sess := p.hydration.addOnTheFly(fileKey, 0, 216<<20, hydrationBlock)

	job := widenJob(74, fileKey, 0, 4096)
	job.Cancel.Store(true) // отмена в очереди: воркер обнаружит до старта
	handleFetchData(context.Background(), p, job)

	if n := len(store.restartCalls()); n != 0 {
		t.Errorf("отменённая сессионная джоба получила RESTART_HYDRATION: %d", n)
	}
	calls := store.transferCalls()
	if len(calls) != 1 {
		t.Fatalf("ответов = %d, ожидается 1 (ровно один cancel-ответ)", len(calls))
	}
	c := calls[0]
	if c.status != cfapi.StatusCloudFileRequestCanceled {
		t.Errorf("status = %#x, ожидается CLOUD_FILE_REQUEST_CANCELED", uint32(c.status))
	}
	if c.transferKey != job.TransferKey || c.length != 4096 || len(c.data) != 0 {
		t.Errorf("cancel-ответ: keys=%d/%d len=%d data=%d, ожидается запрошенный 4096 без данных", c.transferKey, c.requestKey, c.length, len(c.data))
	}
	if backend.opens() != 0 {
		t.Errorf("backend открыт при отменённом задании: %d", backend.opens())
	}
	p.hydration.remove(fileKey, sess)
	// Сессионный терминал (cancel-ответ) — один pin-наблюдатель.
	waitFor(t, func() bool { return hook.count(onTheFlyToken) == 1 })
}

// TestFetchWideningIneffectiveGuard — спека «Неэффективный restart»
// (дизайн C2): повторный fetch на расширённом offset с len < W/2 отключает
// расширение ДО КОНЦА сессии — любые offsets, включая нерасширенные, больше
// не рестартуют; observe без повтора на расширенном offset флаг не гасит.
func TestFetchWideningIneffectiveGuard(t *testing.T) {
	// Сессия widening-сценария — на-лету (change
	// fix-cfapi-hydration-restart-rejected): guard'ы принадлежат сессиям-на-лету.
	s := newHydrationRegistry().addOnTheFly(1, 0, 216<<20, hydrationBlock)

	// Первый fetch мелкий — расширение активно.
	if ok, n := s.widening(0, 4096); !ok || n != hydrationBlock {
		t.Fatalf("widening(0,4096) = (%v,%d), ожидается (true, W)", ok, n)
	}
	// Повторный fetch на том же offset с len < W/2 — платформа игнорирует
	// рестарт; observe гасит effective.
	s.observe(0, 4096)
	if ok, _ := s.widening(0, 4096); ok {
		t.Error("widening на расширенном offset прошёл после неэффективности")
	}
	if ok, _ := s.widening(hydrationBlock, 4096); ok {
		t.Error("widening на другом offset прошёл после неэффективности (отключение до конца сессии)")
	}
	if _, _, widening := s.summaryState(); widening != "off" {
		t.Errorf("summary widening = %q, ожидается off", widening)
	}

	// Control: свежая сессия — повторный fetch на НЕрасширенном offset флаг
	// не гасит (guard срабатывает только на расширённом offset).
	fresh := newHydrationRegistry().addOnTheFly(1, 0, 216<<20, hydrationBlock)
	if ok, _ := fresh.widening(0, 4096); !ok {
		t.Fatal("control: первый widening не прошёл")
	}
	fresh.observe(hydrationBlock, 4096) // нерасширенный offset
	if ok, _ := fresh.widening(hydrationBlock, 4096); !ok {
		t.Error("observe на нерасширенном offset погасил расширение")
	}
}

// TestFetchWideningBudget — спека «Бюджет restart'ов исчерпан»: сессия
// диапазона W несёт бюджет 2×ceil(range/W)+8 = 10; рестарты по разным
// offsets исчерпывают бюджет — следующий widening отказывает (до конца
// сессии).
func TestFetchWideningBudget(t *testing.T) {
	// Сессия widening-сценария — на-лету (change
	// fix-cfapi-hydration-restart-rejected).
	s := newHydrationRegistry().addOnTheFly(1, 0, hydrationBlock, hydrationBlock)
	wantCap := 2*1 + 8
	if _, budget := s.restartStats(); budget != wantCap {
		t.Fatalf("бюджет = %d, ожидается %d (2×ceil(range/W)+8)", budget, wantCap)
	}
	granted := 0
	for i := 0; i <= wantCap; i++ {
		ok, _ := s.widening(int64(i)*4096, 4096)
		if ok {
			granted++
		}
	}
	if granted != wantCap {
		t.Errorf("выдано RESTART'ов = %d, ожидается %d (после бюджета — отказ)", granted, wantCap)
	}
	if ok, _ := s.widening(int64(wantCap+1)*4096, 4096); ok {
		t.Error("widening после исчерпания бюджета прошёл")
	}
}
