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

// Тест флага подключения BlockSelfImplicitHydration (change
// add-explicit-self-hydration, дизайн C5, задача T6; якорь спеки — имя
// теста): флаг CfConnectSyncProvider 0x8 выставляется тогда и только тогда,
// когда WithBlockSelfImplicitHydration(true) (serve
// --block-self-implicit-hydration); дефолт OFF — прежнее поведение.
// Connect фиксируется fakeSyncRootAPI (без cldapi.dll).
package cfprovider

import (
	"context"
	"testing"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

func TestConnectFlagBlockSelfImplicit(t *testing.T) {
	// Флаг выключен (дефолт): connect-флаги НЕ содержат
	// BlockSelfImplicitHydration (спека «Флаг выключен»).
	api := &fakeSyncRootAPI{registered: true}
	p := New(t.TempDir(), "connect-vol", api, nil)
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start без флага: %v", err)
	}
	if api.connects != 1 {
		t.Fatalf("Connect вызван %d раз, ожидается 1", api.connects)
	}
	if api.lastFlags != cfapi.ConnectFlagRequireFullFilePath {
		t.Errorf("connect-флаги = %#x, ожидается только RequireFullFilePath", api.lastFlags)
	}
	if api.lastFlags&cfapi.ConnectFlagBlockSelfImplicitHydration != 0 {
		t.Errorf("connect-флаги содержат BlockSelfImplicitHydration без --block-self-implicit-hydration: %#x", api.lastFlags)
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Флаг включён: connect-флаги содержат BlockSelfImplicitHydration
	// (спека «Флаг включён»).
	apiOn := &fakeSyncRootAPI{registered: true}
	pOn := New(t.TempDir(), "connect-vol-on", apiOn, nil).WithBlockSelfImplicitHydration(true)
	if err := pOn.Start(context.Background()); err != nil {
		t.Fatalf("Start с флагом: %v", err)
	}
	want := cfapi.ConnectFlagRequireFullFilePath | cfapi.ConnectFlagBlockSelfImplicitHydration
	if apiOn.lastFlags != want {
		t.Errorf("connect-флаги = %#x, ожидается %#x (RequireFullFilePath|BlockSelfImplicitHydration)", apiOn.lastFlags, want)
	}
	if err := pOn.Stop(); err != nil {
		t.Fatalf("Stop с флагом: %v", err)
	}
}
