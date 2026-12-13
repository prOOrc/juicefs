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

// Негативы регистра backend-путей (change fix-cfapi-backend-path-case,
// задачи 5.3–5.4, тест-модель T2–T11): канонизация существующих записей по
// индексу (T2), FETCH-наполнение (T3), проба (T4), выгрузка нового (T5) и
// известного (T6), mkdir/case-only rename (T7), удаление (T8), журнал по
// Ino (T9), ENOENT-наблюдаемость absent/deleted-case/ambiguous (T10),
// one-shot приведение индекса (T11). Двойники backend строгие exact-match
// (T0, ingest_test.go) — lower-промах не маскируется.
// cldapi.dll не вызывается (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// newBackendPathProvider — провайдер негативов регистра: подменные store
// (fakeStore) и пустой листер; индекс в руках теста. p.ibackend не
// подключён — для операций backend используется notifyJournalTestProvider.
func newBackendPathProvider(t *testing.T, dirs map[string][]BackendEntry) (*Provider, *fakeBackend, *fakeStore, *Index) {
	t.Helper()
	store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
	backend := &fakeBackend{dirs: dirs}
	p, idx := newTestProvider(t, t.TempDir(), backend, store)
	return p, backend, store, idx
}

// TestBackendPathCaseIndexCanonicalization — T2: backendPathOf канонизирует
// известную запись (LookupPath lower → byIno verbatim), неизвестную отдаёт
// как есть; корень и пустой путь — сквозные; без индекса — claimed.
func TestBackendPathCaseIndexCanonicalization(t *testing.T) {
	p, _, _, idx := newBackendPathProvider(t, map[string][]BackendEntry{})
	if err := idx.Put(7, "/Data/File.TXT"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if got := p.backendPathOf("/data/file.txt"); got != "/Data/File.TXT" {
		t.Errorf("backendPathOf(lower) = %q, ожидается /Data/File.TXT", got)
	}
	if got := p.backendPathOf("/unknown.bin"); got != "/unknown.bin" {
		t.Errorf("backendPathOf(неизвестной) = %q, ожидается без изменений", got)
	}
	if got := p.backendPathOf("/"); got != "/" {
		t.Errorf("backendPathOf(/) = %q, ожидается /", got)
	}
	if got := p.backendPathOf(""); got != "" {
		t.Errorf("backendPathOf(\"\") = %q, ожидается пусто", got)
	}
	withoutIdx := New(t.TempDir(), "v", nil, nil)
	if got := withoutIdx.backendPathOf("/any.txt"); got != "/any.txt" {
		t.Errorf("backendPathOf без индекса = %q, ожидается claimed", got)
	}
}

// TestBackendPathCaseFetchPlaceholdersDir — T3: каталог FETCH канонизируется
// (листинг бьёт в фактический каталог backend при любом регистре задания),
// legacy-записи переписываются на канонический регистр; при ошибке листинга
// записи индекса не переписываются (design.md D3).
func TestBackendPathCaseFetchPlaceholdersDir(t *testing.T) {
	t.Run("canonical-dir-and-legacy-rewrite", func(t *testing.T) {
		p, _, store, idx := newBackendPathProvider(t, map[string][]BackendEntry{
			"/Data": {{Name: "File.bin", Inode: 6, Size: 1, MtimeSec: 1}},
		})
		if err := idx.Put(5, "/Data"); err != nil {
			t.Fatalf("idx.Put dir: %v", err)
		}
		// Legacy-запись файла (lower, окно дефекта) — лечится наполнением.
		if err := idx.Put(6, "/data/file.bin"); err != nil {
			t.Fatalf("idx.Put file: %v", err)
		}

		job := &cfapi.FetchPlaceholdersJob{Path: filepath.Join(p.root, "dAtA"), TransferKey: cfapi.TransferKey(80)}
		handleFetchPlaceholders(context.Background(), p, job)

		answers := store.answerCalls()
		if len(answers) != 1 || answers[0].status != cfapi.StatusSuccess {
			t.Fatalf("ответов = %+v, ожидается один Success", answers)
		}
		if len(answers[0].names) != 1 || answers[0].names[0] != "File.bin" {
			t.Fatalf("записи ответа %v, ожидается [File.bin] — каталог /Data, не промах по регистру", answers[0].names)
		}
		if got, ok := idx.Path(5); !ok || got != "/Data" {
			t.Errorf("idx.Path(5) = (%q, %v), ожидается /Data", got, ok)
		}
		if got, ok := idx.Path(6); !ok || got != "/Data/File.bin" {
			t.Errorf("idx.Path(6) = (%q, %v), ожидается /Data/File.bin (legacy-перезапись каноническим регистром)", got, ok)
		}
	})

	t.Run("list-error-no-rewrite", func(t *testing.T) {
		store := &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}}
		backend := &fakeBackend{
			dirs: map[string][]BackendEntry{
				"/Data": {{Name: "File.bin", Inode: 6, Size: 1, MtimeSec: 1}},
			},
			failNum: 1, // первый листинг (канонизированного каталога) отказывает
		}
		p, idx := newTestProvider(t, t.TempDir(), backend, store)
		if err := idx.Put(5, "/Data"); err != nil {
			t.Fatalf("idx.Put dir: %v", err)
		}
		if err := idx.Put(6, "/data/file.bin"); err != nil {
			t.Fatalf("idx.Put file: %v", err)
		}

		job := &cfapi.FetchPlaceholdersJob{Path: filepath.Join(p.root, "dAtA"), TransferKey: cfapi.TransferKey(81)}
		handleFetchPlaceholders(context.Background(), p, job)

		answers := store.answerCalls()
		if len(answers) != 1 || answers[0].status == cfapi.StatusSuccess {
			t.Fatalf("ответов = %+v, ожидается один неуспешный (листинг отказал)", answers)
		}
		if got, ok := idx.Path(6); !ok || got != "/data/file.bin" {
			t.Errorf("idx.Path(6) = (%q, %v), ожидается /data/file.bin (при ошибке листинга записи не переписываются)", got, ok)
		}
	})
}

// TestBackendPathCaseFetchProbe — T4: FETCH-проба канонизирует путь — List
// родителя находит запись фактического регистра (backendEntryStat матчит
// имя точным сравнением); регистр needsResize — lower ключ задачи.
func TestBackendPathCaseFetchProbe(t *testing.T) {
	data := patternBytes(18)
	p, fbackend, store, facts, idx := newFetchProbeProvider(t, []BackendEntry{{Name: "File.bin", Inode: 7, Size: int64(len(data))}})
	fbackend.files["/File.bin"] = data
	if err := idx.Put(7, "/File.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	jobPath := filepath.Join(p.root, "FiLe.BIN") // регистр задания ≠ регистру backend
	facts.setFacts(jobPath, placeholderFacts{Declared: 4, InSync: true})

	hook := &logCapture{}
	logger.AddHook(hook)
	job := fetchJob(7, 0, int64(len(data)))
	job.Path = jobPath
	handleFetchData(context.Background(), p, job)

	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess || !bytes.Equal(calls[0].data, data) {
		t.Fatalf("передача нарушена пробой: %+v", calls)
	}
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending("/file.bin")
		return ok
	})
	if n := hook.count("fetch-probe-failed"); n != 0 {
		t.Errorf("маркер fetch-probe-failed: %d, ожидается 0 (проба нашла запись через канонизацию)", n)
	}
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 1 })
}

// TestBackendPathCaseUploadNewFile — T5: выгрузка нового файла — регистр
// входа verbatim (Create бьёт в фактическое имя), ключ задачи — явный
// lower, byIno после финализации — verbatim (усилитель :3240 не портит).
func TestBackendPathCaseUploadNewFile(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "MiXeD", "New.File.TXT")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	data := patternBytes(64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileSize: int64(len(data))}, false)
	if !ok {
		t.Fatal("новый файл не поставлен в очередь выгрузки")
	}
	if task.fsPath != "/MiXeD/New.File.TXT" {
		t.Fatalf("fsPath задачи = %q, ожидается /MiXeD/New.File.TXT (verbatim-хвост)", task.fsPath)
	}
	if task.key != "/mixed/new.file.txt" {
		t.Fatalf("ключ задачи = %q, ожидается /mixed/new.file.txt (явный lower)", task.key)
	}
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}

	if got := backend.content("/MiXeD/New.File.TXT"); !bytes.Equal(got, data) {
		t.Fatalf("контент backend по verbatim-пути = %d байт, ожидается %d", len(got), len(data))
	}
	backend.mu.Lock()
	keys := make([]string, 0, len(backend.files))
	for k := range backend.files {
		keys = append(keys, k)
	}
	backend.mu.Unlock()
	if len(keys) != 1 || keys[0] != "/MiXeD/New.File.TXT" {
		t.Fatalf("записи backend = %v, ожидается [/MiXeD/New.File.TXT] (lower-двойника нет)", keys)
	}
	ino := backend.inodeOf("/MiXeD/New.File.TXT")
	if got, ok := idx.Path(ino); !ok || got != "/MiXeD/New.File.TXT" {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается /MiXeD/New.File.TXT", ino, got, ok)
	}
	if calls := fstore.convertCalls(); len(calls) != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (замена после подтверждённого Flush)", len(calls))
	}
}

// TestBackendPathCaseUploadKnownFile — T6: выгрузка известного —
// канонизация по byIno: Create отвечает EEXIST (запись есть под
// фактическим регистром), контент поверх существующей записи OpenWrite'ом;
// lower-двойник не создаётся, регистр byIno сохраняется.
func TestBackendPathCaseUploadKnownFile(t *testing.T) {
	p, backend, store, _, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "Known.File.TXT")
	data := patternBytes(48)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(11, "/Known.File.TXT"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/Known.File.TXT"] = []byte("old")
	backend.inodes["/Known.File.TXT"] = 11
	backend.mu.Unlock()
	store.setStandard(local, cfapi.InSyncStateNotInSync) // изменённый плейсхолдер → to-upload

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false)
	if !ok {
		t.Fatal("изменённый плейсхолдер не поставлен в очередь выгрузки")
	}
	if task.fsPath != "/Known.File.TXT" {
		t.Fatalf("fsPath задачи = %q, ожидается /Known.File.TXT (канонизация по byIno)", task.fsPath)
	}
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}

	if backend.creates != 1 || backend.opens != 1 {
		t.Errorf("creates/opens = %d/%d, ожидается 1/1 (EEXIST → контент поверх существующей записи)", backend.creates, backend.opens)
	}
	if got := backend.content("/Known.File.TXT"); !bytes.Equal(got, data) {
		t.Errorf("контент известной записи не обновлён по каноническому пути")
	}
	backend.mu.Lock()
	_, lowerTwin := backend.files["/known.file.txt"]
	backend.mu.Unlock()
	if lowerTwin {
		t.Error("создан lower-двойник известной записи")
	}
	if got, ok := idx.Path(11); !ok || got != "/Known.File.TXT" {
		t.Errorf("idx.Path(11) = (%q, %v), ожидается /Known.File.TXT", got, ok)
	}
}

// TestBackendPathCaseMkdirAndCaseOnlyRename — T7: mkdir нового имени —
// регистр входа verbatim без канонизации; case-only rename не схлопывается:
// old канонизируется по byIno, new — как записано (design.md D2).
func TestBackendPathCaseMkdirAndCaseOnlyRename(t *testing.T) {
	p, backend, _, _, idx, _ := newIngestTestProvider(t)

	// mkdir: новое имя verbatim.
	dirLocal := filepath.Join(p.root, "NEWDIR")
	if err := os.Mkdir(dirLocal, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	p.notifyDirCreate(context.Background(), dirLocal)
	if !backend.hasDir("/NEWDIR") {
		t.Fatal("mkdir не дошёл до backend по verbatim-пути")
	}
	if _, ok := func() (uint64, bool) {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		ino, ok := backend.inodes["/newdir"]
		return ino, ok
	}(); ok {
		t.Error("mkdir создал lower-двойника каталога")
	}

	// Case-only rename: old по byIno, new как записано.
	if err := idx.Put(11, "/NEWDIR/Doc.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/NEWDIR/Doc.txt"] = []byte("x")
	backend.inodes["/NEWDIR/Doc.txt"] = 11
	backend.mu.Unlock()

	p.notifyRenamePaths(context.Background(), filepath.Join(dirLocal, "Doc.txt"), filepath.Join(dirLocal, "DOC.TXT"), 11, false, testConn, testTransfer, testRequest)

	backend.mu.Lock()
	_, oldGone := backend.files["/NEWDIR/Doc.txt"]
	newData, newOK := backend.files["/NEWDIR/DOC.TXT"]
	backend.mu.Unlock()
	if oldGone || !newOK {
		t.Fatalf("case-only rename не исполнен в backend: old присутствует=%v, new присутствует=%v", oldGone, newOK)
	}
	if string(newData) != "x" {
		t.Errorf("контент записи потерян при case-only rename")
	}
	if got, ok := idx.Path(11); !ok || got != "/NEWDIR/DOC.TXT" {
		t.Errorf("idx.Path(11) = (%q, %v), ожидается /NEWDIR/DOC.TXT (new как записано)", got, ok)
	}
}

// TestBackendPathCaseDeleteKnownCanonicalizes — T8: удаление известной
// записи при чужом регистре задания — по каноническому пути byIno;
// lower-двойника нет, индекс чистится, ack — успех.
func TestBackendPathCaseDeleteKnownCanonicalizes(t *testing.T) {
	p, backend, store, _, idx, j, log := notifyJournalTestProvider(t)
	if err := idx.Put(8, "/Data/File.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/Data/File.bin"] = []byte("x")
	backend.inodes["/Data/File.bin"] = 8
	backend.mu.Unlock()

	p.notifyDeletePath(filepath.Join(p.root, "dAtA", "fILE.bIn"), 8, false, testConn, testTransfer, testRequest)

	if backend.deletes != 1 {
		t.Fatalf("deletes = %d, ожидается 1", backend.deletes)
	}
	found := false
	for _, op := range log.snapshot() {
		if op == "delete:/Data/File.bin" {
			found = true
		}
		if strings.Contains(op, "delete:/data/file.bin") {
			t.Errorf("удаление прошло по lower-пути задания: %q", op)
		}
	}
	if !found {
		t.Error("удаление не по каноническому пути /Data/File.bin")
	}
	if _, ok := idx.Path(8); ok {
		t.Error("индекс не почищен")
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
	if n := store.deleteAckCount(); n != 1 || store.lastDeleteAck().status != cfapi.StatusSuccess {
		t.Errorf("ack = %d шт, статус %v", store.deleteAckCount(), store.lastDeleteAck().status)
	}
}

// TestBackendPathCaseDeleteDirCanonicalizes — T8 для каталога (сценарий
// «Delete uses index path and identity guard»: файл ИЛИ каталог): удаление
// КАТАЛОГА при чужом регистре задания — Rmdir по каноническому пути byIno
// (deletePlaceholderCore/propagateDelete), индекс чистится с потомками
// (DeletePrefix); H1-dir: ENOENT каталога при ровно одном регистровом
// кандидате в родителе с совпавшим inode — Rmdir по нему (Rmdir-ветка
// resolveDeleteENOENT), WARN + маркер backend=deleted-case.
func TestBackendPathCaseDeleteDirCanonicalizes(t *testing.T) {
	t.Run("canonical-dir-byino", func(t *testing.T) {
		p, backend, store, _, idx, j, log := notifyJournalTestProvider(t)
		if err := idx.Put(8, "/Data/SubDir"); err != nil {
			t.Fatalf("idx.Put dir: %v", err)
		}
		// Потомок только в индексе (в backend его нет — каталог пуст, Rmdir
		// проходит): чистка удаления каталога обязана снять и его
		// (DeletePrefix).
		if err := idx.Put(10, "/Data/SubDir/Child.bin"); err != nil {
			t.Fatalf("idx.Put child: %v", err)
		}
		backend.mu.Lock()
		backend.dirs["/Data/SubDir"] = true
		backend.inodes["/Data/SubDir"] = 8
		backend.mu.Unlock()

		p.notifyDeletePath(filepath.Join(p.root, "dAtA", "sUBDIR"), 8, true, testConn, testTransfer, testRequest)

		if backend.rmdirs != 1 || backend.deletes != 0 {
			t.Fatalf("rmdirs/deletes = %d/%d, ожидается 1/0 (каталог — Rmdir)", backend.rmdirs, backend.deletes)
		}
		found := false
		for _, op := range log.snapshot() {
			if op == "rmdir:/Data/SubDir" {
				found = true
			}
			if strings.Contains(op, "rmdir:/data/subdir") {
				t.Errorf("удаление прошло по lower-пути задания: %q", op)
			}
		}
		if !found {
			t.Error("удаление каталога не по каноническому пути /Data/SubDir")
		}
		if _, ok := idx.Path(8); ok {
			t.Error("индекс каталога не почищен")
		}
		if _, ok := idx.Path(10); ok {
			t.Error("потомок каталога в индексе не почищен (DeletePrefix)")
		}
		if n := len(j.Ops()); n != 0 {
			t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
		}
		if n := store.deleteAckCount(); n != 1 || store.lastDeleteAck().status != cfapi.StatusSuccess {
			t.Errorf("ack = %d шт, статус %v", store.deleteAckCount(), store.lastDeleteAck().status)
		}
	})

	t.Run("h1-dir-rmdir-repair", func(t *testing.T) {
		p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
		if err := idx.Put(9, "/Data/StubDir"); err != nil {
			t.Fatalf("idx.Put: %v", err)
		}
		backend.mu.Lock()
		backend.dirs["/Data/STUBDIR"] = true // регистровый сдвиг: каталог жив под другим регистром
		backend.inodes["/Data/STUBDIR"] = 9
		backend.mu.Unlock()
		p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
			"/Data": {{Name: "STUBDIR", Inode: 9, IsDir: true}},
		}}
		hook := &logCapture{}
		logger.AddHook(hook)

		p.notifyDeletePath(filepath.Join(p.root, "data", "stubdir"), 9, true, testConn, testTransfer, testRequest)

		backend.mu.Lock()
		rmdirs, deletes, stillThere := backend.rmdirs, backend.deletes, backend.dirs["/Data/STUBDIR"]
		backend.mu.Unlock()
		if stillThere {
			t.Error("регистровый кандидат-каталог не удалён (H1-dir не сработал)")
		}
		if rmdirs != 2 || deletes != 0 {
			t.Errorf("rmdirs/deletes = %d/%d, ожидается 2/0 (промах + кандидат — оба Rmdir, не Delete)", rmdirs, deletes)
		}
		if n := hook.count("outcome=propagated backend=deleted-case"); n != 1 {
			t.Errorf("строк исхода с маркером deleted-case = %d, ожидается 1", n)
		}
		if n := hook.count("deleted-case removal FAILED"); n != 0 {
			t.Errorf("маркер отказа ремонта на успешном H1-dir: %d, ожидается 0", n)
		}
		if _, ok := idx.Path(9); ok {
			t.Error("индекс не почищен")
		}
		if n := store.deleteAckCount(); n != 1 || store.lastDeleteAck().status != cfapi.StatusSuccess {
			t.Errorf("ack = %d шт, статус %v", store.deleteAckCount(), store.lastDeleteAck().status)
		}
	})
}

// TestBackendPathCaseJournalByIno — T9: исполнение журнала по Ino —
// legacy-записи с lower-путями бьют в канонический регистр byIno; replay
// rename: old по Ino, new как записано (включая регистр).
func TestBackendPathCaseJournalByIno(t *testing.T) {
	p, backend, _, _, idx, _, log := notifyJournalTestProvider(t)

	// Delete: legacy lower-путь, запись известна — удаление по byIno.
	if err := idx.Put(8, "/Data/File.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/Data/File.bin"] = []byte("x")
	backend.inodes["/Data/File.bin"] = 8
	backend.mu.Unlock()
	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/data/file.bin", Ino: 8}); err != nil {
		t.Fatalf("executeDeleteOp: %v", err)
	}
	backend.mu.Lock()
	_, deleted := backend.files["/Data/File.bin"]
	backend.mu.Unlock()
	if deleted {
		t.Error("запись backend не удалена (путь не канонизирован по Ino)")
	}
	for _, op := range log.snapshot() {
		if strings.Contains(op, "delete:/data/file.bin") {
			t.Errorf("повтор удаления шёл по lower-пути журнала: %q", op)
		}
	}
	if _, ok := idx.Path(8); ok {
		t.Error("индекс не почищен")
	}

	// Rename: old по Ino, new — как записано (lower сохраняется).
	if err := idx.Put(12, "/Data/Old.Name.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/Data/Old.Name.bin"] = []byte("y")
	backend.inodes["/Data/Old.Name.bin"] = 12
	backend.mu.Unlock()
	if err := p.executeRenameOp(context.Background(), &JournalOp{Type: OpRename, Path: "/data/old.name.bin", NewPath: "/data/new.name.bin", Ino: 12}); err != nil {
		t.Fatalf("executeRenameOp: %v", err)
	}
	backend.mu.Lock()
	_, oldStill := backend.files["/Data/Old.Name.bin"]
	newData, newOK := backend.files["/data/new.name.bin"]
	backend.mu.Unlock()
	if oldStill || !newOK {
		t.Fatalf("rename по Ino не исполнен: old присутствует=%v, new присутствует=%v", oldStill, newOK)
	}
	if string(newData) != "y" {
		t.Error("контент записи потерян при replay rename")
	}
	if got, ok := idx.Path(12); !ok || got != "/data/new.name.bin" {
		t.Errorf("idx.Path(12) = (%q, %v), ожидается /data/new.name.bin (new как записано)", got, ok)
	}
}

// TestBackendPathCaseDeleteAbsentMarker — T10a: ENOENT известной записи при
// пустом родителе — идемпотентный успех с наблюдаемостью: маркер
// backend=absent в строке исхода + WARN с inode и путём; индекс чистится.
func TestBackendPathCaseDeleteAbsentMarker(t *testing.T) {
	p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
	if err := idx.Put(8, "/gone.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}} // родитель пуст
	hook := &logCapture{}
	logger.AddHook(hook)

	p.notifyDeletePath(filepath.Join(p.root, "gone.txt"), 8, false, testConn, testTransfer, testRequest)

	if backend.deletes != 1 {
		t.Fatalf("deletes = %d, ожидается 1", backend.deletes)
	}
	if n := hook.count("outcome=propagated backend=absent"); n != 1 {
		t.Errorf("строк исхода с маркером absent = %d, ожидается 1 (outcome=propagated сохранён)", n)
	}
	if n := hook.count("entry known to the index but missing in backend (ino=8)"); n != 1 {
		t.Errorf("WARN absent с inode = %d, ожидается 1", n)
	}
	if _, ok := idx.Path(8); ok {
		t.Error("индекс не почищен (идемпотентный успех)")
	}
	if n := store.deleteAckCount(); n != 1 || store.lastDeleteAck().status != cfapi.StatusSuccess {
		t.Errorf("ack = %d шт, статус %v", store.deleteAckCount(), store.lastDeleteAck().status)
	}
}

// TestBackendPathCaseDeletePresentNoMarker — T10b: штатное удаление
// существующей записи — без маркеров класса backend= (наблюдаемость только
// на аномальном пути).
func TestBackendPathCaseDeletePresentNoMarker(t *testing.T) {
	p, backend, _, _, idx, _, _ := notifyJournalTestProvider(t)
	if err := idx.Put(9, "/ok.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/ok.txt"] = []byte("x")
	backend.inodes["/ok.txt"] = 9
	backend.mu.Unlock()
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "ok.txt", Inode: 9}},
	}}
	hook := &logCapture{}
	logger.AddHook(hook)

	p.notifyDeletePath(filepath.Join(p.root, "ok.txt"), 9, false, testConn, testTransfer, testRequest)

	if backend.deletes != 1 {
		t.Fatalf("deletes = %d, ожидается 1", backend.deletes)
	}
	for _, marker := range []string{"backend=absent", "backend=deleted-case", "backend=ambiguous"} {
		if n := hook.count(marker); n != 0 {
			t.Errorf("маркер %s при наличии записи: %d, ожидается 0", marker, n)
		}
	}
	if _, ok := idx.Path(9); ok {
		t.Error("индекс не почищен")
	}
}

// TestBackendPathCaseDeleteCaseRepair — T10c (H1, deleted-case): ENOENT при
// единственном регистровом кандидате с совпавшим inode — удаление по нему,
// WARN + маркер backend=deleted-case.
func TestBackendPathCaseDeleteCaseRepair(t *testing.T) {
	p, backend, _, _, idx, _, _ := notifyJournalTestProvider(t)
	if err := idx.Put(8, "/gone.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/GONE.txt"] = []byte("x") // регистровый сдвиг: запись жива под другим регистром
	backend.inodes["/GONE.txt"] = 8
	backend.mu.Unlock()
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "GONE.txt", Inode: 8}},
	}}
	hook := &logCapture{}
	logger.AddHook(hook)

	p.notifyDeletePath(filepath.Join(p.root, "gone.txt"), 8, false, testConn, testTransfer, testRequest)

	backend.mu.Lock()
	_, stillThere := backend.files["/GONE.txt"]
	deletes := backend.deletes
	backend.mu.Unlock()
	if stillThere {
		t.Error("регистровый кандидат не удалён (H1 не сработал)")
	}
	if deletes != 2 {
		t.Errorf("deletes = %d, ожидается 2 (промах по claimed + удаление кандидата)", deletes)
	}
	if n := hook.count("outcome=propagated backend=deleted-case"); n != 1 {
		t.Errorf("строк исхода с маркером deleted-case = %d, ожидается 1", n)
	}
	if _, ok := idx.Path(8); ok {
		t.Error("индекс не почищен")
	}
}

// TestBackendPathCaseDeleteAmbiguous — T10d (H1, ambiguous): больше одного
// регистрового кандидата — НИЧЕГО не удаляется, WARN + маркер
// backend=ambiguous, идемпотентный успех (индекс чистится, ack успех).
func TestBackendPathCaseDeleteAmbiguous(t *testing.T) {
	p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
	if err := idx.Put(8, "/gone.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/GONE.txt"] = []byte("a")
	backend.inodes["/GONE.txt"] = 8
	backend.files["/gone.TXT"] = []byte("b")
	backend.inodes["/gone.TXT"] = 9
	backend.mu.Unlock()
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "GONE.txt", Inode: 8}, {Name: "gone.TXT", Inode: 9}},
	}}
	hook := &logCapture{}
	logger.AddHook(hook)

	p.notifyDeletePath(filepath.Join(p.root, "gone.txt"), 8, false, testConn, testTransfer, testRequest)

	backend.mu.Lock()
	_, first := backend.files["/GONE.txt"]
	_, second := backend.files["/gone.TXT"]
	deletes := backend.deletes
	backend.mu.Unlock()
	if !first || !second {
		t.Error("кандидаты удалены при неоднозначности (ничего удалять нельзя)")
	}
	if deletes != 1 {
		t.Errorf("deletes = %d, ожидается 1 (только исходный промах)", deletes)
	}
	if n := hook.count("outcome=propagated backend=ambiguous"); n != 1 {
		t.Errorf("строк исхода с маркером ambiguous = %d, ожидается 1", n)
	}
	if _, ok := idx.Path(8); ok {
		t.Error("индекс не почищен (идемпотентный успех)")
	}
	if n := store.deleteAckCount(); n != 1 || store.lastDeleteAck().status != cfapi.StatusSuccess {
		t.Errorf("ack = %d шт, статус %v", store.deleteAckCount(), store.lastDeleteAck().status)
	}
}

// TestBackendPathCaseJournalDeleteENOENT — T10e: replay-путь: ENOENT
// известной файловой записи — absent-наблюдаемость; каталоговый штатный
// ENOENT (IsDir — хвост отложенного удаления) — исполнено без WARN.
func TestBackendPathCaseJournalDeleteENOENT(t *testing.T) {
	p, _, _, _, idx, _, _ := notifyJournalTestProvider(t)
	if err := idx.Put(8, "/gone.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/gone.txt", Ino: 8}); err != nil {
		t.Fatalf("executeDeleteOp: %v", err)
	}
	if n := hook.count("backend=absent"); n == 0 {
		t.Error("нет absent-наблюдаемости на replay-ENOENT известной записи")
	}
	if _, ok := idx.Path(8); ok {
		t.Error("индекс не почищен")
	}

	// Штатный каталоговый ENOENT replay — Debug без WARN.
	if err := idx.Put(9, "/stubdir"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	quiet := &logCapture{}
	logger.AddHook(quiet)
	if err := p.executeDeleteOp(context.Background(), &JournalOp{Type: OpDelete, Path: "/stubdir", Ino: 9, IsDir: true}); err != nil {
		t.Fatalf("executeDeleteOp (dir): %v", err)
	}
	for _, marker := range []string{"backend=absent", "backend=deleted-case", "backend=ambiguous"} {
		if n := quiet.count(marker); n != 0 {
			t.Errorf("маркер %s на штатном каталоговом ENOENT: %d, ожидается 0", marker, n)
		}
	}
	if _, ok := idx.Path(9); ok {
		t.Error("индекс каталога не почищен")
	}
}

// TestIndexRepairRewritesLegacyLower — T11a: legacy-фикстура (lower byIno)
// приводится к регистру backend; byPath (lower-ключ) не трогается; маркер
// записан.
func TestIndexRepairRewritesLegacyLower(t *testing.T) {
	stateDir := t.TempDir()
	idx, err := NewIndex(stateDir)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(2, "/00production"); err != nil {
		t.Fatalf("idx.Put dir: %v", err)
	}
	if err := idx.Put(3, "/00production/data.bin"); err != nil {
		t.Fatalf("idx.Put file: %v", err)
	}
	if err := idx.Put(4, "/keep.txt"); err != nil {
		t.Fatalf("idx.Put keep: %v", err)
	}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {
			{Name: "00PRODUCTION", Inode: 2, IsDir: true},
			{Name: "keep.txt", Inode: 4, Size: 1},
		},
		"/00PRODUCTION": {{Name: "data.bin", Inode: 3, Size: 2}},
	}}

	n, err := RepairIndexCase(context.Background(), backend, idx, stateDir)
	if err != nil {
		t.Fatalf("RepairIndexCase: %v", err)
	}
	if n != 2 {
		t.Errorf("переписано %d записей, ожидается 2", n)
	}
	if got, ok := idx.Path(2); !ok || got != "/00PRODUCTION" {
		t.Errorf("idx.Path(2) = (%q, %v), ожидается /00PRODUCTION", got, ok)
	}
	if got, ok := idx.Path(3); !ok || got != "/00PRODUCTION/data.bin" {
		t.Errorf("idx.Path(3) = (%q, %v), ожидается /00PRODUCTION/data.bin", got, ok)
	}
	if got, ok := idx.Path(4); !ok || got != "/keep.txt" {
		t.Errorf("idx.Path(4) = (%q, %v), ожидается /keep.txt без перезаписи", got, ok)
	}
	if ino, ok := idx.LookupPath("/00production"); !ok || ino != 2 {
		t.Errorf("LookupPath lower = (%d, %v), ожидается (2, true) — byPath не тронут", ino, ok)
	}
	if _, err := os.Stat(IndexCaseRepairMarkerPath(stateDir)); err != nil {
		t.Errorf("маркер приведения не записан: %v", err)
	}
}

// TestIndexRepairMarkerSkipsSecondRun — T11b: второй старт с маркером —
// ноль листингов (бесплатный старт).
func TestIndexRepairMarkerSkipsSecondRun(t *testing.T) {
	stateDir := t.TempDir()
	idx, err := NewIndex(stateDir)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(2, "/old.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "Old.txt", Inode: 2}},
	}}
	if _, err := RepairIndexCase(context.Background(), backend, idx, stateDir); err != nil {
		t.Fatalf("первое приведение: %v", err)
	}
	calls := backend.listCalls()
	n, err := RepairIndexCase(context.Background(), backend, idx, stateDir)
	if err != nil {
		t.Fatalf("второе приведение: %v", err)
	}
	if n != 0 {
		t.Errorf("второе приведение переписало %d записей, ожидается 0", n)
	}
	if got := backend.listCalls(); got != calls {
		t.Errorf("листингов при втором старте = %d, ожидается %d (маркер пропускает обход)", got, calls)
	}
}

// TestIndexRepairFailureNoMarker — T11c: сбой листинга — ошибка БЕЗ маркера
// (повтор при следующем старте).
func TestIndexRepairFailureNoMarker(t *testing.T) {
	stateDir := t.TempDir()
	idx, err := NewIndex(stateDir)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(2, "/old.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend := &fakeBackend{
		dirs:    map[string][]BackendEntry{"/": {{Name: "Old.txt", Inode: 2}}},
		failNum: 1, // первый листинг (корень) отказывает
	}
	if _, err := RepairIndexCase(context.Background(), backend, idx, stateDir); err == nil {
		t.Fatal("сбой листинга не вернул ошибку")
	}
	if _, err := os.Stat(IndexCaseRepairMarkerPath(stateDir)); !os.IsNotExist(err) {
		t.Errorf("маркер записан при сбое (stat: %v), ожидается отсутствие", err)
	}
	if got, ok := idx.Path(2); !ok || got != "/old.txt" {
		t.Errorf("idx.Path(2) = (%q, %v), ожидается /old.txt (ничего не переписано)", got, ok)
	}
}

// TestIndexRepairIdentityMismatchAndForeignDir — T11d: запись с
// разошедшейся идентичностью (inode чужой) не переписывается; спуск — только
// в известные индексу каталоги (чужой каталог не листится вовсе).
func TestIndexRepairIdentityMismatchAndForeignDir(t *testing.T) {
	stateDir := t.TempDir()
	idx, err := NewIndex(stateDir)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if err := idx.Put(7, "/other.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {
			{Name: "OTHER.TXT", Inode: 8},        // имя занято ЧУЖИМ inode — перезапись испортила бы индекс
			{Name: "SUB", Inode: 9, IsDir: true}, // каталог не известен индексу — спуска быть не должно
		},
	}}
	if _, err := RepairIndexCase(context.Background(), backend, idx, stateDir); err != nil {
		t.Fatalf("RepairIndexCase: %v (спуск в чужой каталог дал бы ошибку листинга)", err)
	}
	if got, ok := idx.Path(7); !ok || got != "/other.txt" {
		t.Errorf("idx.Path(7) = (%q, %v), ожидается /other.txt без перезаписи (идентичность разошлась)", got, ok)
	}
}

// TestBackendPathCaseOutcomeLineCompose — компоновка строки исхода: базовое
// значение outcome=propagated сохраняется (grep-стабильность), маркер —
// суффикс; quiet — строка без изменений.
func TestBackendPathCaseOutcomeLineCompose(t *testing.T) {
	if got := string(outcomeLine(outcomePropagated, enoentAbsent)); got != "propagated backend=absent" {
		t.Errorf("outcomeLine(propagated, absent) = %q", got)
	}
	if got := string(outcomeLine(outcomePropagated, enoentDeletedCase)); got != "propagated backend=deleted-case" {
		t.Errorf("outcomeLine(propagated, deleted-case) = %q", got)
	}
	if got := string(outcomeLine(outcomePropagated, enoentAmbiguous)); got != "propagated backend=ambiguous" {
		t.Errorf("outcomeLine(propagated, ambiguous) = %q", got)
	}
	if got := string(outcomeLine(outcomePropagated, enoentQuiet)); got != "propagated" {
		t.Errorf("outcomeLine(propagated, quiet) = %q, ожидается без суффикса", got)
	}
	if enoentQuiet != 0 {
		t.Error("quiet — нулевое значение классификации (не нарушить нулевые структуры)")
	}
}
