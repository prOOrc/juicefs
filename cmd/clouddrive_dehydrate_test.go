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

// Поверхность подкоманды dehydrate (change add-cfapi-dehydrate-primitive,
// задача 5.2; образец — clouddrive_hydrate_test.go): зарегистрирована на
// clouddrive после hydrate, принимает META-URL PATH [--recursive], action —
// cloudDriveDehydrate. cmdCloudDrive достижима из package main — прецедент
// clouddrive_hydrate_test.go / clouddrive_rm_test.go.
//
// mutate_test_job_number: 15
package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// TestClouddriveDehydrateRegistered — спека «dehydrate принимает META-URL и
// ровно один путь и ограничен корнем» (регистрация): подкоманда на
// clouddrive с ArgsUsage и action, флаг --recursive — на родителе
// (parent-chain, как --pin/--recursive у hydrate).
func TestClouddriveDehydrateRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	var sub *cli.Command
	hydratePos, dehydratePos := -1, -1
	for i, c := range parent.Subcommands {
		switch c.Name {
		case "hydrate":
			hydratePos = i
		case "dehydrate":
			sub = c
			dehydratePos = i
		}
	}
	if sub == nil {
		t.Fatal("dehydrate subcommand not registered on clouddrive")
	}
	if sub.Action == nil {
		t.Fatal("dehydrate must have an action")
	}
	if sub.ArgsUsage != "META-URL PATH [--recursive]" {
		t.Errorf("dehydrate ArgsUsage = %q, want %q", sub.ArgsUsage, "META-URL PATH [--recursive]")
	}
	if sub.Usage == "" {
		t.Error("dehydrate must have a usage line")
	}
	if hydratePos < 0 || dehydratePos < hydratePos {
		t.Errorf("dehydrate must be registered after hydrate (hydrate=%d, dehydrate=%d)", hydratePos, dehydratePos)
	}
	// Флаг --recursive — на родителе (parent-chain, как у hydrate).
	hasRecursive := false
	for _, f := range parent.Flags {
		for _, name := range f.Names() {
			if name == "recursive" {
				hasRecursive = true
			}
		}
	}
	if !hasRecursive {
		t.Fatal("parent clouddrive must carry --recursive for dehydrate")
	}
}

// TestClouddriveDehydrateGateSnapshotUsesQueryHandle — спека «Состояние
// читается запросным хендлом» (change fix-cfapi-dehydrate-lazy-open,
// design.md D1/D2): Snapshot читает состояние цели ПО ПУТИ запросным
// хендлом, а не на хендле гейта. Недействительный хендл гейта не должен
// мешать чтению, а обычный файл (не плейсхолдер) отвечает определённым
// ERROR_NOT_A_CLOUD_FILE: чтение на хендле гейта дало бы E_HANDLE.
func TestClouddriveDehydrateGateSnapshotUsesQueryHandle(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "plain.bin")
	if err := os.WriteFile(plain, []byte("data"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	gate := &cloudDriveDehydrateGate{h: syscall.InvalidHandle, path: plain}
	if _, err := gate.Snapshot(); !cfapi.IsNotAPlaceholder(err) {
		t.Fatalf("Snapshot по обычному файлу = %v, ожидается ERROR_NOT_A_CLOUD_FILE (запрос по пути цели, не по хендлу гейта)", err)
	}
}

// TestClouddriveDehydrateGateClosedWithCfCloseHandle — спека «Закрытие
// гейта» (change fix-cfapi-av-scan-stall): хендл гейта закрывается
// CfCloseHandle ровно один раз, windows.CloseHandle к значению гейта не
// применяется (ProtectedHandle — F25); отказ CfCloseHandle — Warn с путём
// цели, исход цели Close не меняет (он и не возвращает результата).
func TestClouddriveDehydrateGateClosedWithCfCloseHandle(t *testing.T) {
	prev := cloudDriveCfCloseHandle
	t.Cleanup(func() { cloudDriveCfCloseHandle = prev })

	const gateHandle syscall.Handle = 0x1234
	calls := 0
	var closed syscall.Handle
	cloudDriveCfCloseHandle = func(h syscall.Handle) error {
		calls++
		closed = h
		return nil
	}
	gate := &cloudDriveDehydrateGate{h: gateHandle, path: `C:\root\target.bin`}
	gate.Close()
	if calls != 1 {
		t.Fatalf("вызовов CfCloseHandle = %d, ожидается ровно 1", calls)
	}
	if closed != gateHandle {
		t.Fatalf("закрыт хендл %#x, ожидается %#x (значение CfOpenFileWithOplock)", closed, gateHandle)
	}
	if gate.h != 0 {
		t.Fatalf("хендл гейта не обнулён после Close: %#x", gate.h)
	}
	// Повторный Close по обнулённому гейту — no-op (второго вызова нет).
	gate.Close()
	if calls != 1 {
		t.Fatalf("повторный Close вызвал CfCloseHandle ещё раз (вызовов %d), ожидается 1", calls)
	}

	// Отказ CfCloseHandle — Warn с путём цели, без паники и без второго вызова.
	hook := &metricsLabelsLogCapture{}
	prevHooks, prevLevel := logger.Hooks, logger.Level
	logger.AddHook(hook)
	logger.SetLevel(logrus.WarnLevel)
	t.Cleanup(func() {
		logger.Hooks = prevHooks
		logger.SetLevel(prevLevel)
	})
	cloudDriveCfCloseHandle = func(h syscall.Handle) error {
		calls++
		return fmt.Errorf("HRESULT 0x80070006")
	}
	gate2 := &cloudDriveDehydrateGate{h: gateHandle, path: `C:\root\target2.bin`}
	gate2.Close()
	if calls != 2 {
		t.Fatalf("вызовов CfCloseHandle = %d, ожидается 2 (успех + отказ)", calls)
	}
	if !hook.contains("CfCloseHandle(dehydrate gate C:\\root\\target2.bin)") {
		t.Fatalf("отказ CfCloseHandle не залогирован Warn с путём цели: %v", hook.messages)
	}
	if gate2.h != 0 {
		t.Fatalf("хендл второго гейта не обнулён: %#x", gate2.h)
	}
}
