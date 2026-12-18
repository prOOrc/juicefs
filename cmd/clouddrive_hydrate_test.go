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

// Поверхность подкоманды hydrate (change add-fetch-worker-release-antihang,
// задача 6.4): зарегистрирована на clouddrive после repair, принимает
// PATH [--recursive], action — cloudDriveHydrate. cmdCloudDrive достижима
// из package main — прецедент clouddrive_rm_test.go / clouddrive_flag_test.go.
package cmd

import (
	"testing"

	"github.com/urfave/cli/v2"
)

// TestClouddriveHydrateRegistered — спека «hydrate принимает ровно один путь
// и ограничен корнем» (регистрация) и «Изоляция пула гидратации» (CLI-процесс
// выполняет гидрацию сам): подкоманда на clouddrive с ArgsUsage и action.
func TestClouddriveHydrateRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	var sub *cli.Command
	for _, c := range parent.Subcommands {
		if c.Name == "hydrate" {
			sub = c
		}
	}
	if sub == nil {
		t.Fatal("hydrate subcommand not registered on clouddrive")
	}
	if sub.Action == nil {
		t.Fatal("hydrate must have an action")
	}
	if sub.ArgsUsage != "PATH [--recursive]" {
		t.Errorf("hydrate ArgsUsage = %q, want %q", sub.ArgsUsage, "PATH [--recursive]")
	}
	if sub.Usage == "" {
		t.Error("hydrate must have a usage line")
	}
	// Флаг --recursive — на родителе (parent-chain, как --pin у repair).
	hasRecursive := false
	for _, f := range parent.Flags {
		for _, name := range f.Names() {
			if name == "recursive" {
				hasRecursive = true
			}
		}
	}
	if !hasRecursive {
		t.Fatal("parent clouddrive must carry --recursive for hydrate")
	}
}
