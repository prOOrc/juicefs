//go:build windows && nowholefile
// +build windows,nowholefile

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

// Значение хука гидратации требования в тест-сборке гейта S10 (change
// fix-cfapi-av-scan-stall, итерация 3, задача 10.1): парный к
// fetch_wholefile_on_test.go — оба несут один и тот же тест с разными
// билд-тегами, ровно один компилируется (как fetch_wholefile_on.go /
// fetch_wholefile_off.go в проде).
package cfprovider

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// mutate_test_job_number: 64

// TestWholeFileHydrationEnabledByDefault — постановка задач гидратации
// требования отключена тегом сборки (сам тест назван одинаково с парным
// файлом: под любым набором тегов значение хука сверяется).
func TestWholeFileHydrationEnabledByDefault(t *testing.T) {
	if wholeFileHydrationEnabled() {
		t.Fatal("wholeFileHydrationEnabled = true в тест-сборке с отключающим тегом, ожидается false")
	}
}

// TestFetchWholeFileResumeDisabledByBuildTag — спека «Сборка без гидратации
// требования» (change fix-cfapi-whole-file-resume, инвариант I10): постановка
// задачи продолжения отключена тем же тегом — та же Debug-запись
// result=drop reason=disabled-by-build-tag, записи event=trigger нет, очередь
// пуста.
func TestFetchWholeFileResumeDisabledByBuildTag(t *testing.T) {
	p, _, store, _, _ := newFetchTestProvider(t)
	const size = int64(1 << 20)
	path := filepath.Join(p.root, "resume-off.bin")
	wholeFileStoreSet(store, path, 0)
	hook := wholeFileLogCapture(t)
	m := wholeFileInterrupt{size: size, onDisk: 0, at: time.Now()}

	if p.scheduleWholeFileResume(wholeFileJob(101, size, path), m) {
		t.Fatal("задача продолжения поставлена в сборке с отключающим тегом")
	}
	if n := hook.count("result=drop reason=disabled-by-build-tag"); n != 1 {
		t.Errorf("записей result=drop reason=disabled-by-build-tag = %d, ожидается 1", n)
	}
	if levels := wholeFileLogLevels(hook, "result=drop"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи drop = %v, ожидается [Debug]", levels)
	}
	if n := hook.count("event=trigger"); n != 0 {
		t.Errorf("записей event=trigger = %d, ожидается 0", n)
	}
	if n := len(p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileResumeRangedAnswerDroppedByBuildTag — спека «Сборка без
// гидратации требования» (сквозной негатив, замечание 6 ревью; design.md
// R11, инвариант I10): живая отметка «требование прервано» и успешный
// ranged-ответ файла через handleFetchData — задача продолжения не ставится,
// ответ данными прежний, та же Debug-запись
// result=drop reason=disabled-by-build-tag, event=trigger нет.
func TestFetchWholeFileResumeRangedAnswerDroppedByBuildTag(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = int64(1 << 20)
	backend.files["/resume-off-ranged.bin"] = patternBytes(int(size))
	if err := idx.Put(102, "/resume-off-ranged.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "resume-off-ranged.bin")
	resumeArmMark(t, p, store, 102, size, path, 65536)
	hook := wholeFileLogCapture(t)

	handleFetchData(context.Background(), p, resumeRangedJob(102, size, path))

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || len(calls[0].data) == 0 {
		t.Fatalf("ответ ranged-задания: %+v, ожидается один успешный с данными", calls)
	}
	if n := len(p.wholeFileCh); n != 0 {
		t.Errorf("задач в wholeFileCh = %d, ожидается 0", n)
	}
	if n := hook.count("result=drop reason=disabled-by-build-tag"); n != 1 {
		t.Errorf("записей result=drop reason=disabled-by-build-tag = %d, ожидается 1", n)
	}
	if levels := wholeFileLogLevels(hook, "result=drop"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
		t.Errorf("уровень записи drop = %v, ожидается [Debug]", levels)
	}
	if n := hook.count("event=trigger"); n != 0 {
		t.Errorf("записей event=trigger = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileCancelNotHeldByBuildTag — спека «Сборка без гидратации
// требования» (change fix-cfapi-whole-file-resume, итерация 3, design.md
// D23): задач «весь файл» в этой сборке нет — удержание отмены невозможно,
// отмена явной джобы отвечается немедленно по действующему правилу, записей
// event=cancel-held и FETCH_WHOLE_RESUME нет.
func TestFetchWholeFileCancelNotHeldByBuildTag(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = int64(24 << 20) // три порции hydrationPortion
	backend.files["/held-off.bin"] = patternBytes(int(size))
	if err := idx.Put(110, "/held-off.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "held-off.bin")
	hook := wholeFileLogCapture(t)
	job := fetchJob(110, 0, size)
	job.FileSize = size
	job.Path = path
	job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
	job.QueuedAt = time.Now().Add(-3 * time.Second)
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				job.Cancel.Store(true)
			}
		}
	}
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, job)

	// Порция 1 доставлена, остаток покрыт немедленным ответом отмены.
	calls := store.transferCalls()
	if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответы %+v, ожидается порция 1 + немедленный ответ отмены", calls)
	}
	if calls[1].offset != hydrationPortion || calls[1].length != size-hydrationPortion {
		t.Errorf("ответ отмены: [%d,+%d), ожидается остаток [%d,+%d)", calls[1].offset, calls[1].length, hydrationPortion, size-hydrationPortion)
	}
	if n := hook.count("event=cancel-held"); n != 0 {
		t.Errorf("записей event=cancel-held = %d, ожидается 0", n)
	}
	if n := hook.count("FETCH_WHOLE_RESUME"); n != 0 {
		t.Errorf("записей FETCH_WHOLE_RESUME = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileCancelHeldMarkNotSetByBuildTag — сценарий «Сборка без
// гидратации требования» (change fix-cfapi-avstall-reject-after-hold): задач
// «весь файл» в этой сборке нет — удержание отмены невозможно, отметка «отмена
// удержана» не ставится; отмена явной джобы без задачи отвечается немедленно
// по действующему правилу, записей event=cancel-held, reason=cancel-held и
// cancel held нет (по образцу TestFetchWholeFileCancelNotHeldByBuildTag).
func TestFetchWholeFileCancelHeldMarkNotSetByBuildTag(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	const size = int64(24 << 20) // три порции hydrationPortion
	backend.files["/held-off2.bin"] = patternBytes(int(size))
	if err := idx.Put(111, "/held-off2.bin"); err != nil {
		t.Fatalf("idx put: %v", err)
	}
	path := filepath.Join(p.root, "held-off2.bin")
	hook := wholeFileLogCapture(t)
	job := fetchJob(111, 0, size)
	job.FileSize = size
	job.Path = path
	job.Flags = cfapi.CallbackFetchDataFlagExplicitHydration
	job.QueuedAt = time.Now().Add(-3 * time.Second)
	backend.mu.Lock()
	backend.fileHook = func(f *fakeFetchFile) {
		f.onRead = func(call int, off int64) {
			if call == 1 {
				job.Cancel.Store(true)
			}
		}
	}
	backend.mu.Unlock()

	handleFetchData(context.Background(), p, job)

	// Ответ отменой немедленно (порция 1 + остаток покрыт ответом отмены).
	calls := store.transferCalls()
	if len(calls) != 2 || calls[1].status != cfapi.StatusCloudFileRequestCanceled {
		t.Fatalf("ответы %+v, ожидается порция 1 + немедленный ответ отмены", calls)
	}
	// Отметки нет и записей подавления/нейтрализации нет.
	if _, live := p.wholeFileCancelHeldLive(111); live {
		t.Fatal("в сборке с отключающим тегом поставлена отметка «отмена удержана»")
	}
	if n := hook.count("event=cancel-held"); n != 0 {
		t.Errorf("записей event=cancel-held = %d, ожидается 0", n)
	}
	if n := hook.count("reason=cancel-held"); n != 0 {
		t.Errorf("записей reason=cancel-held = %d, ожидается 0", n)
	}
	if n := hook.count("cancel held"); n != 0 {
		t.Errorf("записей cancel held = %d, ожидается 0", n)
	}
}

// TestFetchWholeFileEarlyDisabledByBuildTag — спека «Сборка без гидратации
// требования» (задача 2.23 change fix-cfapi-whole-file-single-read): при
// любом сроке ожидания ранняя задача не ставится, ожидания и записей
// FETCH_WHOLE_EARLY нет, после ответа — Debug-запись
// result=drop reason=disabled-by-build-tag (порядок линии без задач).
func TestFetchWholeFileEarlyDisabledByBuildTag(t *testing.T) {
	cases := []struct {
		name string
		wait time.Duration
	}{
		{"предел по умолчанию", DefaultWholeFileIssueWait},
		{"иное положительное значение", 500 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, idx, _ := newFetchTestProvider(t)
			// Срок ожидания положительный: тег сборки сильнее настройки.
			p.wholeFileIssueWait = tc.wait
			const size = int64(1 << 20)
			backend.files["/early-off.bin"] = patternBytes(int(size))
			if err := idx.Put(120, "/early-off.bin"); err != nil {
				t.Fatalf("idx put: %v", err)
			}
			path := filepath.Join(p.root, "early-off.bin")
			hook := wholeFileLogCapture(t)

			handleFetchData(context.Background(), p, wholeFileJob(120, size, path))

			if n := hook.count("FETCH_WHOLE_EARLY"); n != 0 {
				t.Errorf("записей FETCH_WHOLE_EARLY = %d, ожидается 0", n)
			}
			if n := len(p.wholeFileCh); n != 0 {
				t.Errorf("задач в wholeFileCh = %d, ожидается 0 (ранняя задача не ставится)", n)
			}
			if wholeFileInflightHolds(p, 120) {
				t.Error("файл числится в работе — ранняя задача поставлена в сборке nowholefile")
			}
			calls := store.transferCalls()
			if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || len(calls[0].data) != int(size) {
				t.Fatalf("ответ джобы: %+v, ожидается один успешный с данными", calls)
			}
			if n := hook.count("result=drop reason=disabled-by-build-tag"); n != 1 {
				t.Errorf("записей result=drop reason=disabled-by-build-tag = %d, ожидается 1", n)
			}
			if levels := wholeFileLogLevels(hook, "result=drop"); len(levels) != 1 || levels[0] != logrus.DebugLevel {
				t.Errorf("уровень записи drop = %v, ожидается [Debug]", levels)
			}
		})
	}
}
