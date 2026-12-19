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
