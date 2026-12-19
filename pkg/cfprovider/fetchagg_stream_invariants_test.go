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

// Тесты инвариантов и гвардов агрегатора, добавленные итерацией ревью
// (change fix-cfapi-readahead-stale-stream): владение буфером выведенного
// запиненного окна (I11), порядок «сброс агрегации ПОСЛЕ ACK_DEHYDRATE»,
// гвард first-touch по high-water intent-порога, причина file-change в
// обёртке resetByIno. Харнесс существующий; записи FETCH_AGG — разностью
// хук-счётчиков. Критичная к парку джоба теста гварда подаётся с дедлайном —
// помощник aggServeDeadline из fetchagg_stream_miss_test.go (замечание 5
// ревью 2).
//
// mutate_test_job_number: 40
package cfprovider

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// TestFetchAggRewindKeepsPinnedWindowBuffer — инвариант I11: буфер
// выведенного окна с живым владельцем (фон запинил окно и стоит на гейте) НЕ
// уходит в free-list при переносе — его освобождает владелец в точке
// отпускания. Пока фон запаркован, свободных буферов нет (окно другого файла
// обязано взять новую аллокацию); данные чужого окна после отпускания гейта
// байт-в-байт (на мутанте «free при refs>0» фон затирает чужое окно).
func TestFetchAggRewindKeepsPinnedWindowBuffer(t *testing.T) {
	const (
		key  = int64(198)
		ino  = uint64(198)
		key2 = int64(199)
	)
	const mib = int64(1) << 20
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	other := make([]byte, int(32*mib))
	for i := range other {
		other[i] = byte(i*13 + 5) // паттерн отличается от patternBytes
	}
	backend := &aggTestBackend{files: map[string][]byte{
		"/rearm.bin": patternBytes(int(32 * mib)),
		"/other.bin": other,
	}}

	if _, oc := aggServe(a, backend, "/rearm.bin", key, ino, 0, 4096); oc != aggOpened {
		t.Fatalf("якорь окна потока: outcome=%d", oc)
	}
	if _, oc := aggServe(a, backend, "/rearm.bin", key, ino, 16*mib, 32<<10); oc != aggOpened {
		t.Fatalf("якорь чужого окна: outcome=%d", oc)
	}
	gate := backend.openedOf("/rearm.bin").setGate(17 * mib)
	if _, oc := aggServe(a, backend, "/rearm.bin", key, ino, 16*mib+32<<10, 32<<10); oc != aggExtended {
		t.Fatalf("intent-джоба: outcome=%d, ожидается aggExtended", oc)
	}
	// Фон внутри Pread чужого окна (5-й вызов — счётчик растёт на входе, до
	// гейта): пин детерминирован.
	waitFor(t, func() bool { return backend.openedOf("/rearm.bin").preadCalls() == 5 })
	if w, ok := streamWinAt(aggStream(a, key), 16*mib); !ok || w.refs != 1 {
		t.Fatalf("фон не запиновал чужое окно: ok=%v refs=%d", ok, w.refs)
	}

	type rewindJob struct {
		dst []byte
		oc  aggOutcome
	}
	jobDone := make(chan rewindJob, 1)
	go func() {
		dst, oc := aggServe(a, backend, "/rearm.bin", key, ino, 4096, 4096)
		jobDone <- rewindJob{dst: dst, oc: oc}
	}()
	waitFor(t, func() bool { return aggCursor(a, key) == 8192 })

	// Пока фон запаркован (буфер выведенного окна у него), окно другого
	// файла берёт новую аллокацию: свободных буферов быть не должно.
	dst, oc := aggServe(a, backend, "/other.bin", key2, uint64(key2), 0, 3*mib)
	if oc != aggOpened {
		t.Fatalf("якорь другого файла: outcome=%d", oc)
	}
	if !bytes.Equal(dst, other[:3*mib]) {
		t.Fatal("другой файл: данные якоря не совпали с backend")
	}
	if bufCount, free := aggBuffers(a); bufCount != 4 || free != 0 {
		t.Errorf("буферы при живом владельце: bufCount=%d free=%d, ожидается 4/0 (буфер запиненного окна не в free-list)", bufCount, free)
	}

	close(gate)
	rj := <-jobDone
	if rj.oc != aggExtended {
		t.Fatalf("джоба-продолжение при живом фоне: outcome=%d, ожидается aggExtended", rj.oc)
	}
	waitFor(t, func() bool { return !aggStream(a, key).filling })

	// Чужое окно не затёрто фоном по выведенному буферу (порча на мутанте).
	for off := int64(0); off < 3*mib; off += 64 << 10 {
		hdst, hoc := aggServe(a, backend, "/other.bin", key2, uint64(key2), off, 64<<10)
		if hoc != aggHit {
			t.Fatalf("другой файл, попадание off=%d: outcome=%d, ожидается aggHit", off, hoc)
		}
		if !bytes.Equal(hdst, other[off:off+(64<<10)]) {
			t.Fatalf("порча: окно другого файла затёрто фоном по выведенному окну (off=%d)", off)
		}
	}
	// Буфер выведенного окна освобождён владельцем (фоном) ровно один раз.
	if bufCount, free := aggBuffers(a); bufCount != 4 || free != 1 {
		t.Errorf("буферы после выхода фона: bufCount=%d free=%d, ожидается 4/1", bufCount, free)
	}
}

// ackBeforeResetStore — декоратор istore: в момент AnswerDehydrate фиксирует,
// живо ли ещё состояние агрегации inode файла. Спека «Границы и сброс
// состояния агрегации» требует сброс ПОСЛЕ ответа ACK_DEHYDRATE.
type ackBeforeResetStore struct {
	ingestStore
	a         *fetchAggregator
	key       int64
	liveAtAck bool
}

func (s *ackBeforeResetStore) AnswerDehydrate(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error {
	s.liveAtAck = aggState(s.a, s.key).exists
	return s.ingestStore.AnswerDehydrate(conn, transferKey, requestKey, flags, status)
}

// TestNotifyDehydrateResetsAfterAck — сброс состояния агрегации выполняется
// ПОСЛЕ ответа ACK_DEHYDRATE: в момент ack состояние файла ещё живо, после
// notifyDehydrate — сброшено.
func TestNotifyDehydrateResetsAfterAck(t *testing.T) {
	p, _, store, _, _, _, _ := notifyJournalTestProvider(t)
	aggBackend := &aggTestBackend{files: map[string][]byte{"/ord.bin": patternBytes(1 << 20)}}
	p.fbackend = aggBackend
	p.WithFetchAggregate(true)
	a := p.fetchAgg
	t.Cleanup(a.resetAll)

	if _, oc := aggServe(a, aggBackend, "/ord.bin", 6000, 60, 0, 4096); oc != aggOpened {
		t.Fatalf("окно /ord.bin: outcome=%d", oc)
	}
	ord := &ackBeforeResetStore{ingestStore: store, a: a, key: 6000}
	p.istore = ord

	p.notifyDehydrate(&cfapi.NotifyDehydrateJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		FileID:        60,
		Path:          filepath.Join(p.root, "ord.bin"),
	})

	if n := store.dehydrateAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if !ord.liveAtAck {
		t.Error("состояние агрегации отсутствовало в момент ACK_DEHYDRATE — сброс выполнен до ack")
	}
	if aggState(a, 6000).exists {
		t.Error("состояние агрегации не сброшено после уведомления")
	}
}

// TestFetchAggFirstTouchGuardedByIntentHigh — гвард first-touch по
// high-water intent-порогу: продолжение с off == seqEnd при high >=
// intentBytes first-touch не получает (intent уже подтверждён). Малые порция
// и порог держат фронт fill у фронтира джоб, единственный слот фона занят
// запаркованным фоном соседнего файла — детерминированно без фон-заполнения.
func TestFetchAggFirstTouchGuardedByIntentHigh(t *testing.T) {
	a := newFetchAggregator(aggOptions{
		maxWindows:  DefaultFetchAggWindows,
		windowBytes: fetchAggWindowBytes,
		fillPortion: 4096,
		intentBytes: 4096,
		maxPerFile:  fetchAggMaxPerFile,
		fillSlots:   1,
		ttl:         fetchAggTTL,
		sweepEvery:  fetchAggSweepInterval,
		fillWait:    fetchAggFillWait,
	})
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{
		"/park.bin":  patternBytes(1 << 20),
		"/guard.bin": patternBytes(8 << 20),
	}}
	const (
		parkKey = int64(210)
		key     = int64(211)
	)

	// Соседний файл занимает единственный слот фона. Якорь 1 КиБ — ниже
	// intent-порога (фон ещё не стартует), поэтому гейт ставится
	// детерминированно между джобами; джоба 16 КиБ подтверждает intent:
	// синхронный чанк [17408, 21504) читается (off < гейта), первая же
	// порция фона встаёт на гейте (закрывается в cleanup — перед resetAll,
	// LIFO). Джоба подаётся с дедлайном (aggServeDeadline из
	// fetchagg_stream_miss_test.go, замечание 5 ревью 2): на мутанте
	// «порог first-touch /2» intent подтверждается раньше, джоба ждёт мьютекс
	// хэндла за запаркованным фоном — регрессия даёт FAIL за секунды, а не
	// 10-минутный таймаут.
	if _, oc := aggServe(a, backend, "/park.bin", parkKey, uint64(parkKey), 0, 1024); oc != aggOpened {
		t.Fatalf("якорь файла-парковки: outcome=%d", oc)
	}
	gate := backend.openedOf("/park.bin").setGate(21504)
	t.Cleanup(func() { close(gate) })
	aggServeDeadline(t, a, backend, "/park.bin", parkKey, uint64(parkKey), 1024, 16384, aggExtended, "intent-джоба файла-парковки")
	waitFor(t, func() bool { return backend.openedOf("/park.bin").preadCalls() == 4 })

	// Целевой файл: якорь 4 КиБ подтверждает intent (high = порога), чанк
	// 4 КиБ — префикс 8192; слот занят — фон не стартует.
	if _, oc := aggServe(a, backend, "/guard.bin", key, uint64(key), 0, 4096); oc != aggOpened {
		t.Fatalf("якорь: outcome=%d", oc)
	}
	// Попадание ровно до префикса: high растёт до 8192.
	dst, oc := aggServe(a, backend, "/guard.bin", key, uint64(key), 4096, 4096)
	if oc != aggHit {
		t.Fatalf("попадание: outcome=%d, ожидается aggHit", oc)
	}
	if !bytes.Equal(dst, backend.files["/guard.bin"][4096:8192]) {
		t.Fatal("попадание: данные не совпали с backend")
	}
	// Продолжение с off == seqEnd при high >= intentBytes: first-touch
	// запрещён гвардом.
	dst, oc = aggServe(a, backend, "/guard.bin", key, uint64(key), 8192, 4096)
	if oc != aggExtended {
		t.Fatalf("продолжение: outcome=%d, ожидается aggExtended", oc)
	}
	if !bytes.Equal(dst, backend.files["/guard.bin"][8192:12288]) {
		t.Fatal("продолжение: данные не совпали с backend")
	}
	if s := a.snapshot(); s.FirstTouches != 0 {
		t.Errorf("firstTouch = %d, ожидается 0 (high >= intent-порога)", s.FirstTouches)
	}
	if w, ok := streamWinAt(aggStream(a, key), 0); !ok || w.touched {
		t.Errorf("touched = %v (ok=%v), ожидается false", w.touched, ok)
	}
}

// TestFetchAggResetByInoReasonFileChange — обёртка resetByIno сбрасывает
// состояние с причиной file-change записи FETCH_AGG; чужой inode — no-op
// без записи.
func TestFetchAggResetByInoReasonFileChange(t *testing.T) {
	a := newFetchAggregator(defaultAggOptions())
	t.Cleanup(a.resetAll)
	backend := &aggTestBackend{files: map[string][]byte{"/fc.bin": patternBytes(1 << 20)}}
	const (
		key = int64(212)
		ino = uint64(212)
	)
	hook := &logCapture{}
	logger.AddHook(hook)

	if _, oc := aggServe(a, backend, "/fc.bin", key, ino, 0, 4096); oc != aggOpened {
		t.Fatalf("окно: outcome=%d", oc)
	}
	base := hook.count("event=reset")

	a.resetByIno(ino)
	if aggState(a, key).exists {
		t.Fatal("состояние не сброшено resetByIno")
	}
	if n := hook.count("event=reset reason=file-change windows=1") - base; n != 1 {
		t.Errorf("записей event=reset reason=file-change windows=1 = %d, ожидается 1", n)
	}

	// Чужой inode: состояние цело, записей сброса нет.
	if _, oc := aggServe(a, backend, "/fc.bin", key, ino, 4096, 4096); oc != aggOpened {
		t.Fatalf("повторное окно: outcome=%d", oc)
	}
	a.resetByIno(999999)
	if !aggState(a, key).exists {
		t.Fatal("чужой inode сбросил состояние")
	}
	if n := hook.count("event=reset") - base; n != 1 {
		t.Errorf("записей event=reset = %d, ожидается 1 (чужой inode — no-op)", n)
	}
}
