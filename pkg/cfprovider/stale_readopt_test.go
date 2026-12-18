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

// Тесты самовосстановления stale-записей движковой эры (change
// fix-cfapi-stale-readopt): adopt каталогов без мутации диска, recreate
// дефидрированных плейсхолдеров с уплывшим инодом, запрет выгрузки
// дефидрированного источника при таймауте персеквест-классификации.

package cfprovider

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// TestClassifyOccupiedStaleDirAdopt — плоский каталог старой эры (plain,
// Mkdir без placeholder-регистрации) усыновляется индексом БЕЗ мутации
// диска, поддерево идёт в обход (спека «Walk восстанавливает stale-записи»).
func TestClassifyOccupiedStaleDirAdopt(t *testing.T) {
	const ino = uint64(401)
	root := t.TempDir()
	localPath := filepath.Join(root, "staledir")
	rel := "/staledir"
	if err := os.Mkdir(localPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	p, idx := newTestProvider(t, root, &fakeBackend{}, &fakeStore{localReal: map[string]bool{localPath: true}})
	res := &dirPopulation{dir: "/"}
	examples := []string{}

	classifyOccupied(p, res, BackendEntry{Name: "staledir", Inode: ino, IsDir: true}, rel, localPath, true, &examples)

	if got, ok := idx.Path(ino); !ok || got != rel {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается %q", ino, got, ok, rel)
	}
	if res.adopted != 1 || res.skipped != 1 || res.conflicts != 0 {
		t.Errorf("adopted=%d skipped=%d conflicts=%d, ожидается 1/1/0", res.adopted, res.skipped, res.conflicts)
	}
	if len(res.subdirs) != 1 || res.subdirs[0] != rel {
		t.Errorf("subdirs = %v, ожидается [%s] (спуск в поддерево)", res.subdirs, rel)
	}
	if fs, ok := p.store.(interface{ convertCalls() []convertCall }); ok {
		if n := len(fs.convertCalls()); n != 0 {
			t.Errorf("конверсий = %d, ожидается 0 (каталог не мутируется)", n)
		}
	}
}

// TestClassifyOccupiedForeignStaleDirAdopt — наш stale-плейсхолдер-каталог
// (8-байтный формат, инод ≠ hub) усыновляется так же, без пересоздания.
func TestClassifyOccupiedForeignStaleDirAdopt(t *testing.T) {
	const ino = uint64(402)
	root := t.TempDir()
	localPath := filepath.Join(root, "staledir")
	rel := "/staledir"
	if err := os.Mkdir(localPath, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	p, idx := newTestProvider(t, root, &fakeBackend{}, &fakeStore{
		local: map[string]bool{localPath: true},
		standard: map[string]*cfapi.CFPlaceholderStandardInfo{
			localPath: fakeStdInfoWithIdentity(ino + 1),
		},
	})
	res := &dirPopulation{dir: "/"}
	examples := []string{}

	classifyOccupied(p, res, BackendEntry{Name: "staledir", Inode: ino, IsDir: true}, rel, localPath, true, &examples)

	if got, ok := idx.Path(ino); !ok || got != rel {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается %q", ino, got, ok, rel)
	}
	if res.adopted != 1 || res.conflicts != 0 || len(res.subdirs) != 1 {
		t.Errorf("adopted=%d conflicts=%d subdirs=%d, ожидается 1/0/1", res.adopted, res.conflicts, len(res.subdirs))
	}
	if fs, ok := p.store.(interface{ convertCalls() []convertCall }); ok {
		if n := len(fs.convertCalls()); n != 0 {
			t.Errorf("конверсий = %d, ожидается 0 (каталог не пересоздаётся)", n)
		}
	}
}

// TestClassifyOccupiedStaleFileRecreate — дефидрированный плейсхолдер с
// уплывшим инодом пересоздаётся из hub-записи: convert с hub-инодом,
// пара (hub-инод, путь) в индексе, конфликтов нет.
func TestClassifyOccupiedStaleFileRecreate(t *testing.T) {
	const hubIno = uint64(403)
	const staleIno = uint64(404)
	root := t.TempDir()
	localPath := filepath.Join(root, "stale.bin")
	rel := "/stale.bin"
	p, idx := newTestProvider(t, root, &fakeBackend{}, &fakeStore{
		local: map[string]bool{localPath: true},
		standard: map[string]*cfapi.CFPlaceholderStandardInfo{
			localPath: fakeStdInfoWithIdentity(staleIno),
		},
	})
	res := &dirPopulation{dir: "/"}
	examples := []string{}

	classifyOccupied(p, res, BackendEntry{Name: "stale.bin", Inode: hubIno, Size: 5, MtimeSec: 1}, rel, localPath, true, &examples)

	if got, ok := idx.Path(hubIno); !ok || got != rel {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается %q", hubIno, got, ok, rel)
	}
	if res.createdFiles != 1 || res.conflicts != 0 {
		t.Errorf("createdFiles=%d conflicts=%d, ожидается 1/0", res.createdFiles, res.conflicts)
	}
	fs, ok := p.store.(interface{ convertCalls() []convertCall })
	if !ok {
		t.Fatal("store без convertCalls")
	}
	calls := fs.convertCalls()
	if len(calls) != 1 || calls[0].ino != hubIno {
		t.Errorf("конверсии = %+v, ожидается одна с hub-инодом %d", calls, hubIno)
	}
}

// TestClassifyOccupiedRecreateEexistNoLoop — EEXIST-переклассификация
// (allowCreate=false) recreate не повторяет: конфликт без мутаций (без
// зацикливания).
func TestClassifyOccupiedRecreateEexistNoLoop(t *testing.T) {
	const hubIno = uint64(405)
	const staleIno = uint64(406)
	root := t.TempDir()
	localPath := filepath.Join(root, "stale.bin")
	p, _ := newTestProvider(t, root, &fakeBackend{}, &fakeStore{
		local: map[string]bool{localPath: true},
		standard: map[string]*cfapi.CFPlaceholderStandardInfo{
			localPath: fakeStdInfoWithIdentity(staleIno),
		},
	})
	res := &dirPopulation{dir: "/"}
	examples := []string{}

	classifyOccupied(p, res, BackendEntry{Name: "stale.bin", Inode: hubIno, Size: 5, MtimeSec: 1}, "/stale.bin", localPath, false, &examples)

	if res.conflicts != 1 || res.createdFiles != 0 {
		t.Errorf("conflicts=%d createdFiles=%d, ожидается 1/0 (EEXIST без recreate)", res.conflicts, res.createdFiles)
	}
	if fs, ok := p.store.(interface{ convertCalls() []convertCall }); ok {
		if n := len(fs.convertCalls()); n != 0 {
			t.Errorf("конверсий = %d, ожидается 0", n)
		}
	}
}

// hangingIstore — istore с зависающим StandardInfo для одного пути
// (симуляция занятой записи, U19): все прочие вызовы делегируются.
type hangingIstore struct {
	*fakeIngestStore
	hangPath string
}

func (h *hangingIstore) StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, error) {
	if path == h.hangPath {
		// Дольше stateQueryTimeout (3s): boundedSyncState уйдёт по таймауту.
		time.Sleep(4 * time.Second)
		return nil, errFake("fake: hung call cancelled")
	}
	return h.fakeIngestStore.StandardInfo(path)
}

// TestIngestTimeoutStalePlaceholderDropped — stale_readopt: таймаут
// персеквест-классификации неизвестной записи с атрибут-положительным
// источником — задание снимается БЕЗ выгрузки (спека «Выгрузка
// дефидрированного плейсхолдера запрещена»).
func TestIngestTimeoutStalePlaceholderDropped(t *testing.T) {
	p, backend, _, fstore, _, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "stale.wav")
	// Источник — виртуализованный плейсхолдер (атрибут-положительный):
	// реального файла на диске нет (контент только серверный).
	fstore.local[local] = true
	p.istore = &hangingIstore{fakeIngestStore: p.istore.(*fakeIngestStore), hangPath: local}

	task := ingestTask{fsPath: "/stale.wav", local: local, key: "/stale.wav"}
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (задание снято)", err)
	}
	backend.mu.Lock()
	n := len(backend.files)
	backend.mu.Unlock()
	if n != 0 {
		t.Errorf("записей backend = %d, ожидается 0 (выгрузки не было)", n)
	}
}

// TestIngestTimeoutPlainFallbackStillUploads — атрибут-отрицательный
// источник (реальный файл пользователя) при таймауте классификации
// выгружается по прежнему фолбэку «как новый файл».
func TestIngestTimeoutPlainFallbackStillUploads(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "plain.bin")
	data := []byte("plain-user-file-content")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Атрибут-отрицательный источник: StateOf видит обычный файл.
	fstore.localReal[local] = true
	p.istore = &hangingIstore{fakeIngestStore: p.istore.(*fakeIngestStore), hangPath: local}

	task := ingestTask{fsPath: "/plain.bin", local: local, key: "/plain.bin"}
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	if got := backend.content("/plain.bin"); !bytes.Equal(got, data) {
		t.Errorf("контент backend = %d байт, ожидается %d (фолбэк выгрузки работает)", len(got), len(data))
	}
	if _, ok := idx.Path(backend.inodeOf("/plain.bin")); !ok {
		t.Error("выгруженная запись не попала в индекс")
	}
}

// errFake уже определён в identity_test.go; компилятор видит оба файла.
var _ = errors.New
