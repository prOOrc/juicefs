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

// Тест строки `AV stall:` вывода `clouddrive status` (change
// fix-cfapi-av-scan-stall, задача 5.1): строка последняя, прежние строки
// без изменений; значение — cfprovider.AVScanStatusLine по каталогу
// состояния (captureStdout — образец clouddrive_windows_test.go).
//
// mutate_test_job_number: 31
package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/cfprovider"
)

// TestClouddriveStatusAVStallLine — спека «Состояние детектора AV-stall в
// status»: без файла состояния — `AV stall:   none`; с файлом состояния —
// счётчики и времена; строка печатается последней, прежние строки
// (Sync root/Registered/Directory) без изменений.
func TestClouddriveStatusAVStallLine(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()

	// Без файла состояния: `none`.
	ctx := cloudDriveTestContext(t, "--root", root, "--state-dir", stateDir)
	out := captureStdout(t, func() {
		if err := cloudDriveStatus(ctx); err != nil {
			t.Fatalf("cloudDriveStatus: %v", err)
		}
	})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) == 0 || lines[len(lines)-1] != "AV stall:   none" {
		t.Fatalf("последняя строка = %q, ожидается %q (весь вывод: %q)", lines[len(lines)-1], "AV stall:   none", out)
	}
	if !strings.Contains(out, "Sync root:  ") || !strings.Contains(out, "Directory:  ") {
		t.Fatalf("прежние строки вывода пропали: %q", out)
	}

	// Файл состояния с событиями: счётчики и времена последней строкой
	// (формат файла — одна JSON-строка, как пишет serve).
	ev := `{"events":3,"files":2,"first":"2026-12-19T04:30:00Z","last":"2026-12-19T05:20:00Z"}`
	if err := os.WriteFile(filepath.Join(stateDir, cfprovider.AVScanStateName), []byte(ev), 0o644); err != nil {
		t.Fatalf("write av-stall state: %v", err)
	}
	out = captureStdout(t, func() {
		if err := cloudDriveStatus(ctx); err != nil {
			t.Fatalf("cloudDriveStatus: %v", err)
		}
	})
	lines = strings.Split(strings.TrimRight(out, "\n"), "\n")
	want := "AV stall:   events=3 files=2 first=2026-12-19T04:30:00Z last=2026-12-19T05:20:00Z"
	if lines[len(lines)-1] != want {
		t.Fatalf("последняя строка = %q, ожидается %q", lines[len(lines)-1], want)
	}
	for _, prev := range []string{"Sync root:  ", "Registered: ", "Directory:  "} {
		if !strings.Contains(out, prev) {
			t.Fatalf("прежняя строка %q пропала после добавления AV stall", prev)
		}
	}
}
