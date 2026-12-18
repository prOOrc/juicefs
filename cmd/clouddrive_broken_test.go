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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/juicedata/juicefs/pkg/cfprovider"
)

// mutate_test_job_number: 13

// brokenTestMark — метка «битый» с фиксированным временем (сверка строк вывода).
func brokenTestMark(ino uint64, path string) cfprovider.BrokenMark {
	return cfprovider.BrokenMark{
		Ino:    ino,
		Path:   path,
		Reason: cfprovider.BrokenReasonObjectMissing,
		Since:  time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC),
		Detail: "object missing",
	}
}

// TestClouddriveBrokenRegistered — подкоманда broken зарегистрирована с
// ArgsUsage [PATH] [--clear] и непустым action.
func TestClouddriveBrokenRegistered(t *testing.T) {
	cmd := cmdCloudDrive()
	for _, sub := range cmd.Subcommands {
		if sub.Name != "broken" {
			continue
		}
		if sub.ArgsUsage != "[PATH] [--clear]" {
			t.Fatalf("ArgsUsage = %q, want %q", sub.ArgsUsage, "[PATH] [--clear]")
		}
		if sub.Action == nil {
			t.Fatal("action подкоманды broken пуст")
		}
		return
	}
	t.Fatal("подкоманда broken не зарегистрирована")
}

// TestClouddriveBrokenFlagSurface — BoolFlag --clear объявлен на родителе.
func TestClouddriveBrokenFlagSurface(t *testing.T) {
	cmd := cmdCloudDrive()
	for _, f := range cmd.Flags {
		bf, ok := f.(*cli.BoolFlag)
		if !ok || bf.Name != "clear" {
			continue
		}
		if bf.Usage == "" {
			t.Fatal("флаг --clear без Usage")
		}
		return
	}
	t.Fatal("BoolFlag --clear не объявлен на родителе clouddrive")
}

// brokenTwoPathContext — контекст действия broken с двумя позиционными
// аргументами.
func brokenTwoPathContext(t *testing.T, root string) *cli.Context {
	t.Helper()
	var ctx *cli.Context
	app := &cli.App{
		Flags: cmdCloudDrive().Flags,
		Action: func(c *cli.Context) error {
			ctx = c
			return nil
		},
	}
	args := []string{"juicefs", "--root", root, "one", "two"}
	if err := app.Run(args); err != nil {
		t.Fatalf("build cli context: %v", err)
	}
	return ctx
}

// TestClouddriveBrokenRejectsTwoPaths — usage и ненулевой код, без обращений
// к файловой системе (каталог состояния не указан — и не нужен).
func TestClouddriveBrokenRejectsTwoPaths(t *testing.T) {
	ctx := brokenTwoPathContext(t, `C:\AgioTest\nonexistent-root`)
	out := captureStdout(t, func() {
		err := cloudDriveBroken(ctx)
		require.Error(t, err, "два PATH должны дать ненулевой код")
	})
	if !strings.Contains(out, "USAGE") || !strings.Contains(out, "at most 1") {
		t.Fatalf("usage не напечатан: %q", out)
	}
}

// TestClouddriveBrokenOutsideRoot — PATH вне корня: error code=outside_root,
// ненулевой код.
func TestClouddriveBrokenOutsideRoot(t *testing.T) {
	root := cloudDriveTestRoot("broken-root")
	var ctx *cli.Context
	app := &cli.App{
		Flags: cmdCloudDrive().Flags,
		Action: func(c *cli.Context) error {
			ctx = c
			return nil
		},
	}
	args := []string{"juicefs", "--root", root, `C:\AgioTest\elsewhere\file.bin`}
	if err := app.Run(args); err != nil {
		t.Fatalf("build cli context: %v", err)
	}
	out := captureStdout(t, func() {
		err := cloudDriveBroken(ctx)
		require.Error(t, err, "PATH вне корня должен дать ненулевой код")
	})
	if !strings.Contains(out, "error code=outside_root") || !strings.Contains(out, `path=C:\AgioTest\elsewhere\file.bin`) {
		t.Fatalf("маркер outside_root отсутствует: %q", out)
	}
}

// TestClouddriveBrokenReport — отчёт всех меток и одного пути (state-dir во
// временном каталоге, регистр PATH другой).
func TestClouddriveBrokenReport(t *testing.T) {
	stateDir := t.TempDir()
	reg, err := cfprovider.NewBrokenRegistry(stateDir)
	require.NoError(t, err)
	_, err = reg.Mark(brokenTestMark(2, "/b/Second.mov"))
	require.NoError(t, err)
	_, err = reg.Mark(brokenTestMark(1, "/a/First.mov"))
	require.NoError(t, err)
	require.NoError(t, reg.Close())

	root := cloudDriveTestRoot("broken-report")
	newCtx := func(args ...string) *cli.Context {
		var ctx *cli.Context
		app := &cli.App{
			Flags: cmdCloudDrive().Flags,
			Action: func(c *cli.Context) error {
				ctx = c
				return nil
			},
		}
		full := append([]string{"juicefs", "--root", root, "--state-dir", stateDir}, args...)
		require.NoError(t, app.Run(full))
		return ctx
	}

	// отчёт всех меток (в харнессе действие вызывается с args родителя —
	// без токена подкоманды)
	out := captureStdout(t, func() {
		require.NoError(t, cloudDriveBroken(newCtx()))
	})
	if !strings.Contains(out, "broken placeholders: 2") {
		t.Fatalf("заголовка нет: %q", out)
	}
	first := strings.Index(out, "inode 1 since 2026-12-18T10:00:00Z reason=chunks-missing path=/a/First.mov")
	second := strings.Index(out, "inode 2 since 2026-12-18T10:00:00Z reason=chunks-missing path=/b/Second.mov")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("строки меток не в порядке путей: %q", out)
	}

	// отчёт одного пути — регистр PATH другой
	out = captureStdout(t, func() {
		require.NoError(t, cloudDriveBroken(newCtx(root+`/A/FIRST.MOV`)))
	})
	if !strings.Contains(out, "broken=yes inode=1 since=2026-12-18T10:00:00Z reason=chunks-missing") {
		t.Fatalf("broken=yes отсутствует: %q", out)
	}

	// путь без метки
	out = captureStdout(t, func() {
		require.NoError(t, cloudDriveBroken(newCtx(root+`/clean.bin`)))
	})
	if !strings.Contains(out, "broken=no") {
		t.Fatalf("broken=no отсутствует: %q", out)
	}
}

// TestClouddriveBrokenClear — --clear снимает метку пути надгробием
// (проверяется LoadBrokenRegistry); повторный запуск — marks=0.
func TestClouddriveBrokenClear(t *testing.T) {
	stateDir := t.TempDir()
	reg, err := cfprovider.NewBrokenRegistry(stateDir)
	require.NoError(t, err)
	_, err = reg.Mark(brokenTestMark(5, "/clearme.mov"))
	require.NoError(t, err)
	require.NoError(t, reg.Close())

	root := cloudDriveTestRoot("broken-clear")
	newCtx := func(args ...string) *cli.Context {
		var ctx *cli.Context
		app := &cli.App{
			Flags: cmdCloudDrive().Flags,
			Action: func(c *cli.Context) error {
				ctx = c
				return nil
			},
		}
		full := append([]string{"juicefs", "--root", root, "--state-dir", stateDir}, args...)
		require.NoError(t, app.Run(full))
		return ctx
	}

	// --clear до позиционного аргумента: тестовый app без reorderOptions
	// (реальный CLI поднимает флаги родителя вверх — cmd/main.go)
	out := captureStdout(t, func() {
		require.NoError(t, cloudDriveBroken(newCtx("--clear", root+`/ClearMe.MOV`)))
	})
	// fs-путь вывода — как его задал вызывающий (регистр запрошенного пути)
	if !strings.Contains(out, "cleared path=/ClearMe.MOV marks=1") {
		t.Fatalf("cleared path=… marks=1 отсутствует: %q", out)
	}

	// надгробие в журнале: реестр на чтение метки не видит
	lreg, err := cfprovider.LoadBrokenRegistry(stateDir)
	require.NoError(t, err)
	defer lreg.Close()
	if _, ok := lreg.LookupIno(5); ok {
		t.Fatal("метка не снята --clear")
	}

	// повторный запуск — marks=0
	out = captureStdout(t, func() {
		require.NoError(t, cloudDriveBroken(newCtx("--clear", root+`/clearme.mov`)))
	})
	if !strings.Contains(out, "marks=0") {
		t.Fatalf("повторное снятие не marks=0: %q", out)
	}
}
