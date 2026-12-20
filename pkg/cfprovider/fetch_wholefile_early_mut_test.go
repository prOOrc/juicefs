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

// Тесты-убийцы выживших мутаций мутационного прогона change
// fix-cfapi-whole-file-single-read (задача «Мутации» tasks.md): переходы
// рукопожатия, не покрытые существующими тестами. Харнесс — как в
// fetch_wholefile_early_test.go: конструктор New с fakeSyncRootAPI,
// реестр задач wholeFileInflight под wholeFileMu, предикат
// wholeFileInflightHolds (fetch_wholefile_test.go). Тесты не зависят от
// включённости механизма гидратации требования — выполняются и в сборке
// nowholefile.
package cfprovider

import (
	"errors"
	"testing"
)

// mutate_test_job_number: 71

// TestWholeFileEarlyMutClaimRemovesRegistry — убийца мутации m5 «claim не
// снимает запись реестра»: отзыв ранней задачи через claim (путь gate.release
// без await — ответ без данных) обязан снять запись файла из реестра
// releaseWholeFileHandshake по identity. Существующие тесты снимают реестр
// через releaseWholeFileHandshake и wholeFileDone напрямую (2.2) либо
// компенсируются снятием в finishWholeFileEarly (2.6/2.7) — прямое действие
// claim не покрыто.
func TestWholeFileEarlyMutClaimRemovesRegistry(t *testing.T) {
	p := New(t.TempDir(), "early-vol", &fakeSyncRootAPI{registered: true}, nil)
	const id = uint64(905)
	const size = int64(1 << 20)
	hs := newWholeFileHandshake(id, size, true)
	p.wholeFileMu.Lock()
	p.wholeFileInflight = map[uint64]*wholeFileHandshake{id: hs}
	p.wholeFileMu.Unlock()
	if !wholeFileInflightHolds(p, id) {
		t.Fatal("запись не зарегистрирована — тест не доказывает снятие")
	}
	if hs.claim(p) {
		t.Fatal("claim без выдачи вернул истину, ожидается false (отзыв)")
	}
	if wholeFileInflightHolds(p, id) {
		t.Error("claim (отзыв) не снял запись реестра по identity")
	}
	if !hs.outcome().withdrawn {
		t.Error("после claim признак отзыва не выставлен")
	}
}

// TestWholeFileEarlyMutTryIssueWithdrawn — убийца мутации m4 «tryIssue не
// проверяет отзыв»: на отозванной задаче tryIssue обязан вернуть
// errWholeFileWithdrawn и не отмечать выдачу. Признак отзыва выставлен без
// закрытия канала (в обход claim) — детекция ассертом, а не паникой
// повторного close, которой существующий тест 2.2 ловит эту мутацию.
func TestWholeFileEarlyMutTryIssueWithdrawn(t *testing.T) {
	hs := newWholeFileHandshake(906, 1<<20, true)
	hs.mu.Lock()
	hs.withdrawn = true // отзыв без закрытия канала
	hs.mu.Unlock()
	if err := hs.tryIssue(); !errors.Is(err, errWholeFileWithdrawn) {
		t.Fatalf("tryIssue отозванной задачи = %v, ожидается errWholeFileWithdrawn", err)
	}
	if hs.issued() {
		t.Error("выдача отмечена на отозванной задаче")
	}
	select {
	case <-hs.resolvedCh():
		t.Error("неудачная tryIssue закрыла канал resolved")
	default:
	}
}
