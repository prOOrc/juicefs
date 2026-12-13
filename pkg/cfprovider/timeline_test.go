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

// Тесты таймлайна диагностики (change cfapi-filter-timeout-diagnostics,
// задачи 1.2–1.4): присутствие полей в строках таймлайна FETCH (получение
// колбэка с initiator/conn, ожидание очереди воркером, открытие backend,
// чтение, ответ TRANSFER, итог), self/foreign-разметка инициатора по
// совпадению ConnectionKey и сбор позднего результата таймаувшегося
// state-query. cldapi.dll не вызывается — backend/store подменные.
package cfprovider

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// captureProviderLog — перехват Debug-лога пакета: буфер на время теста,
// восстановление по Cleanup (логгер — синглтон пакета; уровень Info по
// умолчанию Debug-строки не выдаёт). Возвращает буфер — поздние строки
// (сборщик late result) читаются из него после завершения fn.
func captureProviderLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prevOut, prevLevel := logger.Out, logger.GetLevel()
	logger.SetOutput(buf)
	logger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() {
		logger.SetOutput(prevOut)
		logger.SetLevel(prevLevel)
	})
	return buf
}

// TestFetchTimelineLogFields — задача 1.2: точки таймлайна FETCH присутствуют
// в Debug-логе с полями path/FileID; задача 1.3: initiator=self — по
// совпадению ConnectionKey с ownConnKey, чужой ключ — foreign.
func TestFetchTimelineLogFields(t *testing.T) {
	p, backend, _, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/timeline.bin"] = data
	if err := idx.Put(17, "/timeline.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	p.ownConnKey = cfapi.ConnectionKey{Internal: 1} // как у заданий fetchJob

	buf := captureProviderLog(t)
	handleFetchData(context.Background(), p, fetchJob(17, 0, int64(len(data))))

	out := buf.String()
	for _, want := range []string{
		// получение колбэка: initiator/conn (self-детект) и path/FileID
		"initiator=self conn=1",
		"FETCH_DATA: transferKey=117 requestKey=217 fileID=17",
		// открытие backend с длительностью
		"fileID=17 path=/timeline.bin: backend open in ",
		// чтение backend с байтами и длительностью
		"read 1048576 of 1048576 bytes in ",
		// ответ TRANSFER с длительностью и байтами
		"transfer answered in ",
		"status=0x0 bytes=1048576",
		// итог с полным total (существующая строка)
		"FETCH_DATA done: fileID=17 status=0x0 bytes=1048576 dur=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("в таймлайне нет ожидаемой строки %q\nполный лог:\n%s", want, out)
		}
	}

	// Чужой ключ подключения — foreign (self-детект только по совпадению).
	handleFetchData(context.Background(), p, func() *cfapi.FetchDataJob {
		foreign := fetchJob(17, 0, 1<<20)
		foreign.ConnectionKey = cfapi.ConnectionKey{Internal: 2}
		foreign.TransferKey = cfapi.TransferKey(910)
		foreign.RequestKey = cfapi.RequestKey(911)
		return foreign
	}())
	if !strings.Contains(buf.String(), "initiator=foreign conn=2") {
		t.Errorf("чужой ключ не помечен foreign\nполный лог:\n%s", buf.String())
	}
}

// TestFetchQueueWaitLog — задача 1.2: воркер логирует ожидание очереди
// (время от постановки диспетчером — штамп QueuedAt в OnFetchData — до
// взятия задания) и завершает задание полным таймлайном.
func TestFetchQueueWaitLog(t *testing.T) {
	p, backend, store, idx, d := newFetchTestProvider(t)
	data := patternBytes(64 << 10)
	backend.files["/queued.bin"] = data
	if err := idx.Put(19, "/queued.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}

	buf := captureProviderLog(t)
	stop := make(chan struct{})
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		p.fetchWorker(context.Background(), d, stop)
	}()
	job := fetchJob(19, 0, int64(len(data)))
	if err := d.OnFetchData(job); err != nil {
		t.Fatalf("OnFetchData: %v", err)
	}
	waitFor(t, func() bool { return len(store.transferCalls()) == 1 })
	close(stop)
	<-workerDone

	out := buf.String()
	for _, want := range []string{
		"worker picked job after queue wait ",
		"FETCH_DATA done: fileID=19 status=0x0 bytes=65536 dur=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("в таймлайне нет ожидаемой строки %q\nполный лог:\n%s", want, out)
		}
	}
}

// TestStateQueryLateResultLogged — задача 1.4: результат запроса, вернувшийся
// после таймаута (буфер канала cap 1 никем не читался), собирается фоновой
// горутиной и логируется с реальной длительностью и результатом; вызов при
// этом вернул errStateQueryTimeout сразу.
func TestStateQueryLateResultLogged(t *testing.T) {
	p, _, store, _, _, _ := newIngestTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	stuck := filepath.Join(p.root, "stuck.txt")
	if err := os.WriteFile(stuck, []byte("x"), 0o644); err != nil {
		t.Fatalf("write stuck: %v", err)
	}
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = stuck // блокируется ТОЛЬКО pending-delete путь
	store.mu.Unlock()

	buf := captureProviderLog(t)
	_, _, _, _, _, err := p.boundedSyncState(context.Background(), stuck)
	if !errors.Is(err, errStateQueryTimeout) {
		t.Fatalf("err = %v, ожидается errStateQueryTimeout", err)
	}
	close(gate) // запрос освобождается — поздний результат попадает сборщику
	waitFor(t, func() bool { return strings.Contains(buf.String(), "late result after") })

	out := buf.String()
	for _, want := range []string{
		"state query " + stuck + ": timed out after 50ms; treating as plain file",
		"state query " + stuck + ": late result after ",
		"isPlaceholder=false, inSync=false, err=fake: not a cloud file",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("в логе нет ожидаемой строки %q\nполный лог:\n%s", want, out)
		}
	}
}

// TestUploadPathLockWaitWarn — задача 1.5: ожидание per-path mutex дольше
// uploadLockWaitWarn логируется Warn с ключом пути; быстрый захват — без Warn.
func TestUploadPathLockWaitWarn(t *testing.T) {
	p, _, _, _, _, _ := newIngestTestProvider(t)
	const key = "/slow.txt"

	// Занять mutex и продержать его дольше порога: второй захват ждёт
	// детерминированно > uploadLockWaitWarn (Warn пишется в момент захвата,
	// поэтому перехват лога включается ДО освобождения).
	first := p.uploadPathLock(key)
	second := make(chan func(), 1)
	go func() {
		second <- p.uploadPathLock(key)
	}()
	time.Sleep(uploadLockWaitWarn + 200*time.Millisecond)
	buf := captureProviderLog(t)
	first()
	unlock2 := <-second
	unlock2()

	out := buf.String()
	for _, want := range []string{
		"ingest " + key + ": per-path mutex waited ",
		"another upload of this path is running",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("в логе нет ожидаемой строки %q\nполный лог:\n%s", want, out)
		}
	}

	// Быстрый захват (mutex свободен) — Warn нет.
	buf2 := captureProviderLog(t)
	unlock := p.uploadPathLock(key)
	unlock()
	if s := buf2.String(); strings.Contains(s, "per-path mutex waited") {
		t.Errorf("свободный mutex дал Warn:\n%s", s)
	}
}
