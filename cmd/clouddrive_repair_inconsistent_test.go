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

// Поверхность подкоманды repair-inconsistent (change fix-cfapi-av-scan-stall,
// задача 7.3; образец — clouddrive_dehydrate_test.go): зарегистрирована на
// clouddrive ПОСЛЕ dehydrate, принимает META-URL PATH [--apply]
// [--keep-hydrated], action — cloudDriveRepairInconsistent; флаги
// --apply/--keep-hydrated — на родителе (parent-chain); грамматика
// строки-итога InconsistentResult.Line сверяется таблицей.
//
// mutate_test_job_number: 30
package cmd

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/juicedata/juicefs/pkg/cfprovider"
)

// TestClouddriveRepairInconsistentRegistered — спека «принимает META-URL и
// ровно один путь и ограничен корнем» (регистрация): подкоманда на
// clouddrive с ArgsUsage и action, флаги --apply и --keep-hydrated — на
// родителе (parent-chain, как --recursive у dehydrate).
func TestClouddriveRepairInconsistentRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	var sub *cli.Command
	dehydratePos, repairPos := -1, -1
	for i, c := range parent.Subcommands {
		switch c.Name {
		case "dehydrate":
			dehydratePos = i
		case "repair-inconsistent":
			sub = c
			repairPos = i
		}
	}
	if sub == nil {
		t.Fatal("repair-inconsistent subcommand not registered on clouddrive")
	}
	if sub.Action == nil {
		t.Fatal("repair-inconsistent must have an action")
	}
	if sub.ArgsUsage != "META-URL PATH [--apply] [--keep-hydrated]" {
		t.Errorf("repair-inconsistent ArgsUsage = %q, want %q", sub.ArgsUsage, "META-URL PATH [--apply] [--keep-hydrated]")
	}
	if sub.Usage == "" {
		t.Error("repair-inconsistent must have a usage line")
	}
	if dehydratePos < 0 || repairPos < dehydratePos {
		t.Errorf("repair-inconsistent must be registered after dehydrate (dehydrate=%d, repair-inconsistent=%d)", dehydratePos, repairPos)
	}
	// Флаги --apply/--keep-hydrated — на родителе (parent-chain).
	for _, flag := range []string{"apply", "keep-hydrated"} {
		found := false
		for _, f := range parent.Flags {
			for _, name := range f.Names() {
				if name == flag {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("parent clouddrive must carry --%s for repair-inconsistent", flag)
		}
	}
}

// TestClouddriveRepairInconsistentUsageArgs — спека «нет аргументов или
// больше двух»: setup(c, 2) печатает usage и завершает процесс с ненулевым
// кодом ДО обращений к файловой системе. setup уходит os.Exit/logger.Exit —
// проверка в подпроцессе (тот же тест-бинарник под переменной-шлюзом,
// стандартный приём go test для проверок os.Exit).
func TestClouddriveRepairInconsistentUsageArgs(t *testing.T) {
	const gate = "JUICEFS_TEST_REPAIR_INCONSISTENT_USAGE_ARGS"
	if mode := os.Getenv(gate); mode != "" {
		// Ветка подпроцесса: реальный cmdCloudDrive с подкомандой
		// repair-inconsistent; setup завершает процесс до тела команды.
		var argv []string
		switch mode {
		case "no_args":
			argv = []string{"juicefs", "clouddrive", "repair-inconsistent"}
		case "three_args":
			argv = []string{"juicefs", "clouddrive", "repair-inconsistent", "grpc://meta:9900", "path.bin", "extra"}
		default:
			return
		}
		app := &cli.App{Commands: []*cli.Command{cmdCloudDrive()}}
		_ = app.Run(argv) // сюда не доходим: setup завершает процесс
		return
	}
	cases := []struct {
		name    string
		env     string
		wantOut string
	}{
		{"no_args", "no_args", "requires at least 2 arguments"},
		{"three_args", "three_args", "accept at most 2 arguments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run", "^TestClouddriveRepairInconsistentUsageArgs$")
			cmd.Env = append(os.Environ(), gate+"="+tc.env)
			out, err := cmd.CombinedOutput()
			exitErr, ok := err.(*exec.ExitError)
			if !ok || exitErr.ExitCode() == 0 {
				t.Fatalf("подпроцесс %s: ожидается ненулевой код выхода, got err=%v out=%s", tc.env, err, out)
			}
			if !strings.Contains(string(out), "USAGE") || !strings.Contains(string(out), "repair-inconsistent") {
				t.Fatalf("usage не напечатан: %s", out)
			}
			if !strings.Contains(string(out), tc.wantOut) {
				t.Fatalf("вывод без %q: %s", tc.wantOut, out)
			}
		})
	}
}

// TestClouddriveRepairInconsistentExitCodes — спека «Коды выхода»: report,
// ok и skipped — код 0, error — код 1 (cloudDriveRepairExitCode — решение
// cloudDriveRepairInconsistent о коде по строке-итогу).
func TestClouddriveRepairInconsistentExitCodes(t *testing.T) {
	cases := []struct {
		name string
		res  cfprovider.InconsistentResult
		want int
	}{
		{"report", cfprovider.InconsistentResult{Verb: "report"}, 0},
		{"ok", cfprovider.InconsistentResult{Verb: "ok"}, 0},
		{"skipped", cfprovider.InconsistentResult{Verb: "skipped", Reason: "consistent"}, 0},
		{"error", cfprovider.InconsistentResult{Verb: "error", Code: "hash_mismatch"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cloudDriveRepairExitCode(tc.res); got != tc.want {
				t.Fatalf("код выхода для %q = %d, ожидается %d", tc.res.Verb, got, tc.want)
			}
		})
	}
}

// TestClouddriveRepairInconsistentLine — грамматика строки-итога команды
// (спека «repair-inconsistent выводит одну строку-итог»): префикс
// `[progress] repair-inconsistent: `, path — последний токен.
func TestClouddriveRepairInconsistentLine(t *testing.T) {
	cases := []struct {
		name string
		res  cfprovider.InconsistentResult
		want string
	}{
		{
			name: "report",
			res:  cfprovider.InconsistentResult{Verb: "report", Size: 1073741824, OnDisk: 0, Alloc: 1073741824},
			want: "[progress] repair-inconsistent: report size=1073741824 on_disk=0 alloc=1073741824 path=C:\\root\\zombie.bin",
		},
		{
			name: "ok",
			res:  cfprovider.InconsistentResult{Verb: "ok", Size: 1073741824, OnDisk: 0, Alloc: 0, HashVerified: true},
			want: "[progress] repair-inconsistent: ok size=1073741824 on_disk=0 alloc=0 sha256=verified path=C:\\root\\zombie.bin",
		},
		{
			name: "skipped",
			res:  cfprovider.InconsistentResult{Verb: "skipped", Reason: "consistent"},
			want: "[progress] repair-inconsistent: skipped reason=consistent path=C:\\root\\zombie.bin",
		},
		{
			name: "error hydrated",
			res:  cfprovider.InconsistentResult{Verb: "error", Code: "hash_mismatch", HashVerified: true},
			want: "[progress] repair-inconsistent: error code=hash_mismatch hydrated=true path=C:\\root\\zombie.bin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.res.Line(`C:\root\zombie.bin`); got != tc.want {
				t.Fatalf("строка = %q, ожидается %q", got, tc.want)
			}
		})
	}
}
