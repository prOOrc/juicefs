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

// Поверхность флагов команды clouddrive (change add-fetch-watchdog-timeout,
// задача 3.3): duration-флаг --fetch-watchdog-timeout зарегистрирован на
// родителе рядом с --hydration-workers, дефолт — DefaultFetchWatchdogTimeout
// (60 секунд). cmdCloudDrive достижима из package main — прецедент
// clouddrive_rm_test.go (TestClouddriveRmFlagSurface).
package cmd

import (
	"testing"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/juicedata/juicefs/pkg/cfprovider"
)

// TestFetchWatchdogTimeoutFlagRegistered — спека «Флаг зарегистрирован на
// родителе»: среди флагов команды clouddrive есть DurationFlag
// --fetch-watchdog-timeout со значением по умолчанию 60 секунд.
func TestFetchWatchdogTimeoutFlagRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	var flag cli.Flag
	for _, f := range parent.Flags {
		for _, name := range f.Names() {
			if name == "fetch-watchdog-timeout" {
				flag = f
			}
		}
	}
	if flag == nil {
		t.Fatal("flag --fetch-watchdog-timeout not registered on clouddrive")
	}
	df, ok := flag.(*cli.DurationFlag)
	if !ok {
		t.Fatalf("flag --fetch-watchdog-timeout is %T, want *cli.DurationFlag", flag)
	}
	if df.Value != cfprovider.DefaultFetchWatchdogTimeout {
		t.Errorf("flag default = %s, want DefaultFetchWatchdogTimeout (%s)", df.Value, cfprovider.DefaultFetchWatchdogTimeout)
	}
	if df.Value != 60*time.Second {
		t.Errorf("flag default = %s, want 1m0s", df.Value)
	}
	if df.Usage == "" {
		t.Error("flag must have a usage line (a unit is required: 15 without a unit parses as nanoseconds)")
	}
}

// TestClouddriveBlockSelfImplicitFlagRegistered — спека «Блокировка неявной
// само-гидрации управляется конфигурацией» (change
// add-explicit-self-hydration, задача T6): BoolFlag
// --block-self-implicit-hydration зарегистрирован на родителе clouddrive
// рядом с --hydration-workers, значение по умолчанию false (без флага —
// текущее поведение).
func TestClouddriveBlockSelfImplicitFlagRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	var flag cli.Flag
	for _, f := range parent.Flags {
		for _, name := range f.Names() {
			if name == "block-self-implicit-hydration" {
				flag = f
			}
		}
	}
	if flag == nil {
		t.Fatal("flag --block-self-implicit-hydration not registered on clouddrive")
	}
	bf, ok := flag.(*cli.BoolFlag)
	if !ok {
		t.Fatalf("flag --block-self-implicit-hydration is %T, want *cli.BoolFlag", flag)
	}
	if bf.Value {
		t.Error("flag default = true, want false (default OFF; switching the default to ON is a separate change after the stand gate)")
	}
	if bf.Usage == "" {
		t.Error("flag must have a usage line")
	}
}

// TestFetchFirstByteTimeoutFlagRegistered — спека «Флаг fetch-first-byte-
// timeout команды clouddrive»: среди флагов команды clouddrive есть
// DurationFlag --fetch-first-byte-timeout со значением по умолчанию 30
// секунд (change add-fetch-worker-release-antihang, задача 2.3). Новая
// функция в существующем файле — существующие функции не правятся.
func TestFetchFirstByteTimeoutFlagRegistered(t *testing.T) {
	parent := cmdCloudDrive()
	var flag cli.Flag
	for _, f := range parent.Flags {
		for _, name := range f.Names() {
			if name == "fetch-first-byte-timeout" {
				flag = f
			}
		}
	}
	if flag == nil {
		t.Fatal("flag --fetch-first-byte-timeout not registered on clouddrive")
	}
	df, ok := flag.(*cli.DurationFlag)
	if !ok {
		t.Fatalf("flag --fetch-first-byte-timeout is %T, want *cli.DurationFlag", flag)
	}
	if df.Value != cfprovider.DefaultFetchFirstByteTimeout {
		t.Errorf("flag default = %s, want DefaultFetchFirstByteTimeout (%s)", df.Value, cfprovider.DefaultFetchFirstByteTimeout)
	}
	if df.Value != 30*time.Second {
		t.Errorf("flag default = %s, want 30s", df.Value)
	}
	if df.Usage == "" {
		t.Error("flag must have a usage line (a unit is required: 15 without a unit parses as nanoseconds)")
	}
}
