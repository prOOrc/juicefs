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

// Копирование размера файла колбэка в задание FETCH_DATA (change
// fix-cfapi-write-cold-placeholder, задача 2.1): признак требования
// платформы «весь файл» — RequiredLength == FileSize — читается из
// CF_CALLBACK_INFO.FileSize. cldapi.dll не вызывается (фейковый диспетчер).
package cfapi

import (
	"testing"
)

// TestFetchDataCallbackCopiesFileSize — thunk fetchDataCallback кладёт
// CFCallbackInfo.FileSize в FetchDataJob.FileSize задания диспетчера
// (подмена диспетчера, как в dispatcher_test.go); при FileSize 0 — 0
// (задание вне колбэка размера не несёт — требование не распознаётся).
func TestFetchDataCallbackCopiesFileSize(t *testing.T) {
	fake := &fakeDispatcher{}
	SetDispatcher(fake)
	defer SetDispatcher(nil)

	var params CFCallbackParameters

	// Размер нёсся: 4 МиБ.
	var info CFCallbackInfo
	info.ConnectionKey = ConnectionKey{Internal: 1}
	info.FileSize = 4194304
	if rc := fetchDataCallback(&info, &params); rc != 0 {
		t.Fatalf("fetchDataCallback вернул %d, ожидается 0 (VOID)", rc)
	}
	if len(fake.fetchJobs) != 1 {
		t.Fatalf("fetchJobs = %d, ожидается 1", len(fake.fetchJobs))
	}
	if job := fake.fetchJobs[0]; job.FileSize != 4194304 {
		t.Errorf("FileSize задания = %d, ожидается 4194304", job.FileSize)
	}

	// Размера нет (0) — задание вне колбэка с размером.
	var empty CFCallbackInfo
	empty.ConnectionKey = ConnectionKey{Internal: 2}
	if rc := fetchDataCallback(&empty, &params); rc != 0 {
		t.Fatalf("fetchDataCallback вернул %d, ожидается 0 (VOID)", rc)
	}
	if len(fake.fetchJobs) != 2 {
		t.Fatalf("fetchJobs = %d, ожидается 2", len(fake.fetchJobs))
	}
	if job := fake.fetchJobs[1]; job.FileSize != 0 {
		t.Errorf("FileSize задания без размера = %d, ожидается 0", job.FileSize)
	}
}
