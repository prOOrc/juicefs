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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfprovider"

	"github.com/urfave/cli/v2"
)

// mutate_test_job_number: 17
func TestClouddriveDehydrateBlockedByBrokenRegistry(t *testing.T) {
	stateDir := t.TempDir()
	root := t.TempDir()

	// serve-реестр ставит метку /dir/file.bin, журнал закрыт
	w, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	mark := cfprovider.BrokenMark{Ino: 42, Path: "/dir/file.bin", Reason: cfprovider.BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := w.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// CLI-процесс дегидратации: реестр только на чтение
	reg, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	defer reg.Close()
	ops := cloudDriveDehydrateOps{root: root, broken: reg}

	local := filepath.Join(root, "dir", "FILE.bin") // регистр как на диске
	fsPath := cfprovider.DehydrateFsPath(root, local)
	// read-only реестр CLI: вызов Blocked (первый — due, lastSync нулевой)
	// не меняет broken.journal ни байтом
	jPath := cfprovider.BrokenJournalPath(stateDir)
	jBefore, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatalf("read broken journal: %v", err)
	}
	if reason, blocked := ops.Blocked(fsPath); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("ops.Blocked(%q) = (%q, %v), want (placeholder_broken, true)", fsPath, reason, blocked)
	}
	jAfter, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatalf("reread broken journal: %v", err)
	}
	if !bytes.Equal(jBefore, jAfter) {
		t.Fatalf("ops.Blocked изменил broken.journal:\n%q\n%q", jBefore, jAfter)
	}

	// примитив отказывает блокером ДО гейтов: idx и backend не заданы —
	// гейты недостижимы, единственный возможный исход — отказ блокера
	res := cfprovider.Dehydrate(context.Background(), ops, cfprovider.DehydrateTarget{
		Path:   local,
		FsPath: fsPath,
		Class:  cfprovider.DehydrateClassPlaceholder,
		Size:   100,
	})
	if res.Outcome != cfprovider.DehydrateFailed || res.Code != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("Dehydrate = {%v %q}, want failed/placeholder_broken", res.Outcome, res.Code)
	}

	// снятие метки вторым (записывающим) реестром: живой read-only реестр
	// подхватывает надгробие через Sync — цель больше не блокируется
	w2, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(2): %v", err)
	}
	if cleared, err := w2.ClearPath("/dir/file.bin"); err != nil || !cleared {
		t.Fatalf("ClearPath = %v, %v", cleared, err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}
	if err := reg.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, blocked := reg.Blocked(fsPath); blocked {
		t.Fatal("метка не снята после надгробия и Sync")
	}
	res2 := cfprovider.Dehydrate(context.Background(), ops, cfprovider.DehydrateTarget{
		Path:   local,
		FsPath: fsPath,
		Class:  cfprovider.DehydrateClassPlaceholder,
		Size:   100,
	})
	if res2.Code == cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("код после снятия метки = %q, не должен быть placeholder_broken", res2.Code)
	}

	// метка, дописанная другим процессом ПОСЛЕ первого вызова Blocked: видна
	// при следующем due-вызове (brokenSyncInterval = time.Second — пауза до
	// истечения интервала; подхват делает SyncIfDue внутри ops.Blocked)
	w3, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry(3): %v", err)
	}
	late := cfprovider.BrokenMark{Ino: 43, Path: "/dir/late.bin", Reason: cfprovider.BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := w3.Mark(late); err != nil {
		t.Fatalf("Mark(3): %v", err)
	}
	if err := w3.Close(); err != nil {
		t.Fatalf("Close(3): %v", err)
	}
	lateFsPath := cfprovider.DehydrateFsPath(root, filepath.Join(root, "dir", "LATE.bin"))
	time.Sleep(1100 * time.Millisecond) // brokenSyncInterval + запас
	if reason, blocked := ops.Blocked(lateFsPath); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("ops.Blocked(%q) = (%q, %v), want blocked — свежая метка не подхвачена SyncIfDue", lateFsPath, reason, blocked)
	}

	// ops без реестра — не blocked
	plain := cloudDriveDehydrateOps{root: root}
	if _, blocked := plain.Blocked(lateFsPath); blocked {
		t.Fatal("ops без broken не должен блокировать")
	}
}

// TestClouddriveDehydrateStateDirUnavailableFailClosed — fail-closed: ошибка
// чтения broken.journal (файл — каталог) при доступном индексе даёт
// error code=state_dir_unavailable с кодом 1, не трогает каталог состояния
// (ни одной мутации — снимок листинга до/после) и логирует Warn о загрузке
// реестра (hook logrus — образец metricsLabelsLogCapture).
func TestClouddriveDehydrateStateDirUnavailableFailClosed(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	// валидный (пустой) журнал индекса: ветка OpenIndexReadOnly проходит —
	// до fail-closed доходит именно загрузка реестра, а не индекса
	if err := os.WriteFile(cfprovider.IndexPathJournal(stateDir), nil, 0o644); err != nil {
		t.Fatalf("write index journal: %v", err)
	}
	// сломанный журнал меток: путь broken.journal занят каталогом —
	// LoadBrokenRegistry не может его прочитать
	if err := os.MkdirAll(filepath.Join(stateDir, "broken.journal"), 0o755); err != nil {
		t.Fatalf("mkdir broken.journal: %v", err)
	}

	// Warn «load broken registry» ловится хуком logrus
	hook := &metricsLabelsLogCapture{}
	prevHooks, prevLevel := logger.Hooks, logger.Level
	logger.AddHook(hook)
	logger.SetLevel(logrus.WarnLevel)
	t.Cleanup(func() {
		logger.Hooks = prevHooks
		logger.SetLevel(prevLevel)
	})

	// снимок листинга state-dir (имя, размер, mtime) до и после вызова:
	// fail-closed не должен трогать ни один файл
	stateSnapshot := func() map[string]string {
		t.Helper()
		entries, err := os.ReadDir(stateDir)
		if err != nil {
			t.Fatalf("readdir state-dir: %v", err)
		}
		m := make(map[string]string, len(entries))
		for _, e := range entries {
			info, err := e.Info()
			if err != nil {
				t.Fatalf("stat %s: %v", e.Name(), err)
			}
			m[e.Name()] = fmt.Sprintf("dir=%t size=%d mtime=%v", e.IsDir(), info.Size(), info.ModTime())
		}
		return m
	}
	before := stateSnapshot()

	var ctx *cli.Context
	app := &cli.App{
		Flags: cmdCloudDrive().Flags,
		Action: func(c *cli.Context) error {
			ctx = c
			return nil
		},
	}
	args := []string{"juicefs", "--root", root, "--state-dir", stateDir, "grpc://meta:9900", filepath.Join(root, "f.bin")}
	if err := app.Run(args); err != nil {
		t.Fatalf("build cli context: %v", err)
	}

	out := captureStdout(t, func() {
		err := cloudDriveDehydrate(ctx)
		if err == nil {
			t.Error("fail-closed: код выхода должен быть ненулевым")
		}
	})
	if !strings.Contains(out, "error code=state_dir_unavailable") {
		t.Fatalf("маркер state_dir_unavailable отсутствует: %q", out)
	}
	if after := stateSnapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("fail-closed изменил state-dir:\n%v\n%v", before, after)
	}
	if !hook.contains("load broken registry") {
		t.Fatalf("Warn «load broken registry» не пойман: %v", hook.messages)
	}
}

// TestClouddriveDehydrateBlockedSyncFailureFailClosed — ошибка SyncIfDue в
// Blocked блокирует цель: состояние реестра не доказано — fail-closed с кодом
// placeholder_broken. Ошибка чтения журнала — диапазонная блокировка файла
// (LockFileEx): Stat проходит, чтение прироста падает (каталог на пути
// broken.journal для этого непригоден — нулевой размер сводит Sync к no-op по
// проверке size == readOff). Липкая ошибка держит fail-closed между
// due-вызовами: подряд несколько целей блокируются без ожидания, пока чтение
// не удастся.
func TestClouddriveDehydrateBlockedSyncFailureFailClosed(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	w, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	mark := cfprovider.BrokenMark{Ino: 44, Path: "/dir/gone.bin", Reason: cfprovider.BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := w.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reg, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	defer reg.Close()
	ops := cloudDriveDehydrateOps{root: root, broken: reg}

	// другой процесс дописывает метку (в журнале, но ещё не в памяти
	// read-only реестра): прирост больше readOff — Sync обязан его дочитать
	jPath := cfprovider.BrokenJournalPath(stateDir)
	next := cfprovider.BrokenMark{Ino: 45, Path: "/dir/two.bin", Reason: cfprovider.BrokenReasonObjectMissing, Since: time.Now()}
	line, err := json.Marshal(next)
	if err != nil {
		t.Fatalf("marshal mark: %v", err)
	}
	aw, err := os.OpenFile(jPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open journal for append: %v", err)
	}
	if _, err := aw.Write(append(line, '\n')); err != nil {
		t.Fatalf("append mark: %v", err)
	}
	if err := aw.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}

	// диапазонная блокировка файла: Stat возможен, чтение прироста — нет
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(jPath),
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("create lock handle: %v", err)
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 0, 1, &ol); err != nil {
		t.Fatalf("lock journal: %v", err)
	}

	// подряд три вызова под блокировкой БЕЗ ожидания: fail-closed держится
	// между due (липкая ошибка) — в том числе для пути с меткой, которая уже
	// в журнале, но ещё не в памяти
	unmarked := cfprovider.DehydrateFsPath(root, filepath.Join(root, "dir", "other.bin"))
	marked := cfprovider.DehydrateFsPath(root, filepath.Join(root, "dir", "two.bin"))
	unmarked2 := cfprovider.DehydrateFsPath(root, filepath.Join(root, "dir", "third.bin"))
	if reason, blocked := ops.Blocked(unmarked); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("вызов 1 (немаркированная, due, ошибка Sync) = (%q, %v), want blocked", reason, blocked)
	}
	if reason, blocked := ops.Blocked(marked); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("вызов 2 (метка в журнале, не в памяти, между due) = (%q, %v) — липкая ошибка не держится между due", reason, blocked)
	}
	if reason, blocked := ops.Blocked(unmarked2); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("вызов 3 (немаркированная, между due) = (%q, %v) — липкая ошибка не держится между due", reason, blocked)
	}

	// снятие блокировки: следующий due-вызов дочитывает журнал — липкая
	// ошибка сброшена, немаркированная не блокируется, метка из журнала видна
	if err := windows.UnlockFileEx(h, 0, 0, 1, &ol); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("close lock handle: %v", err)
	}
	time.Sleep(1100 * time.Millisecond) // brokenSyncInterval + запас
	if _, blocked := ops.Blocked(unmarked); blocked {
		t.Fatal("после успешного Sync немаркированная цель заблокирована — липкая ошибка не сброшена")
	}
	if reason, blocked := ops.Blocked(marked); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("метка, дописанная в журнал, не видна после успешного Sync: (%q, %v)", reason, blocked)
	}
}

// TestClouddriveDehydrateBlockedStaleInodeNotBlocking — сверка по inode в
// CLI-блокере (время жизни метки, финальное интеграционное ревью D13):
// реестр помечает /dir/file.bin (ino 42), индекс знает путь с ДРУГИМ inode
// (файл удалён и создан заново, ino 43) — метка устарела, цель НЕ
// блокируется (serve снимет её prune'ом); совпадающий inode блокирует;
// индекс nil — прежнее поведение: метка пути блокирует (nil-безопасность).
func TestClouddriveDehydrateBlockedStaleInodeNotBlocking(t *testing.T) {
	stateDir := t.TempDir()
	root := t.TempDir()
	w, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("NewBrokenRegistry: %v", err)
	}
	mark := cfprovider.BrokenMark{Ino: 42, Path: "/dir/file.bin", Reason: cfprovider.BrokenReasonObjectMissing, Since: time.Now()}
	if _, err := w.Mark(mark); err != nil {
		t.Fatalf("Mark: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reg, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		t.Fatalf("LoadBrokenRegistry: %v", err)
	}
	defer reg.Close()

	idx, err := cfprovider.NewIndex(stateDir)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	defer idx.Close()
	if err := idx.Put(43, "/dir/file.bin"); err != nil {
		t.Fatalf("Put(43): %v", err)
	}

	fsPath := cfprovider.DehydrateFsPath(root, filepath.Join(root, "dir", "FILE.bin"))
	ops := cloudDriveDehydrateOps{root: root, idx: idx, broken: reg}
	if _, blocked := ops.Blocked(fsPath); blocked {
		t.Fatal("метка чужого inode (42 vs 43) не должна блокировать цель")
	}

	// совпадающий inode — блокирует
	if err := idx.Delete(43); err != nil {
		t.Fatalf("Delete(43): %v", err)
	}
	if err := idx.Put(42, "/dir/file.bin"); err != nil {
		t.Fatalf("Put(42): %v", err)
	}
	if reason, blocked := ops.Blocked(fsPath); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("ops.Blocked с совпадающим inode = (%q, %v), want (placeholder_broken, true)", reason, blocked)
	}

	// индекс nil — прежнее поведение: метка пути блокирует (nil-безопасность)
	plain := cloudDriveDehydrateOps{root: root, broken: reg}
	if reason, blocked := plain.Blocked(fsPath); !blocked || reason != cfprovider.DehydrateCodePlaceholderBroken {
		t.Fatalf("ops без idx = (%q, %v), want (placeholder_broken, true)", reason, blocked)
	}
}
