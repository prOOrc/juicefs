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

// Тест маршаллинга RESTART_HYDRATION (change add-explicit-self-hydration,
// задача T1): операция собирается чистой функцией
// newRestartHydrationOperation — CfExecute в юнитах не вызывается (инвариант
// «Движок проверяется без CfAPI»); layout самой ветки union'а
// (operationRestartHydrationParams) сверяется с эталонами layout_dump в
// layout_test.go (TestLayout: goldSizeofOpRestartHydration*), константы
// OperationTypeRestartHydration / OperationRestartHydrationFlag* — там же.
package cfapi

import (
	"bytes"
	"testing"
	"unsafe"
)

// TestRestartHydrationOperation — сборка операции RESTART_HYDRATION: тип 3,
// ParamSize — union целиком (как в AnswerFetchData/AnswerFetchPlaceholders),
// флаги транслируются как заданы, identity колбэка эхом копируется, буфера
// данных и FsMetadata нет (T0.1: параметры SDK 26100 не несят диапазонов).
func TestRestartHydrationOperation(t *testing.T) {
	identity := []byte{1, 2, 3, 4, 5, 6, 7, 8} // inode LE 8 байт — наш формат identity
	info, params := newRestartHydrationOperation(
		ConnectionKey{Internal: 42}, TransferKey(1000), RequestKey(2000), identity, OperationRestartHydrationFlagNone)

	if info.StructSize != uint32(unsafe.Sizeof(CFOperationInfo{})) {
		t.Errorf("StructSize = %d, ожидается sizeof(CFOperationInfo)", info.StructSize)
	}
	if info.Type != OperationTypeRestartHydration {
		t.Errorf("Type = %d, ожидается %d (RESTART_HYDRATION)", info.Type, OperationTypeRestartHydration)
	}
	if info.ConnectionKey.Internal != 42 || info.TransferKey != 1000 || info.RequestKey != 2000 {
		t.Errorf("ключи = (%d, %d, %d), ожидается (42, 1000, 2000)", info.ConnectionKey.Internal, info.TransferKey, info.RequestKey)
	}
	if params.ParamSize != uint32(unsafe.Sizeof(CFOperationParameters{})) {
		t.Errorf("ParamSize = %d, ожидается sizeof(CFOperationParameters) (union целиком)", params.ParamSize)
	}
	p := params.OperationRestartHydration()
	if p.Flags != OperationRestartHydrationFlagNone {
		t.Errorf("Flags = %#x, ожидается NONE", p.Flags)
	}
	if p.FsMetadata != nil {
		t.Error("FsMetadata задан — параметры рестарта метаданных не несут (T0.1)")
	}
	if p.FileIdentity == nil {
		t.Fatal("identity колбэка не эхом (FileIdentity nil при непустой копии)")
	}
	if p.FileIdentityLength != uint32(len(identity)) {
		t.Errorf("FileIdentityLength = %d, ожидается %d", p.FileIdentityLength, len(identity))
	}
	if !bytes.Equal(unsafe.Slice((*byte)(p.FileIdentity), len(identity)), identity) {
		t.Error("эхо identity не совпало с копией колбэка")
	}

	// Пустая identity — эхо без identity (поле опциональное, фильтр берёт
	// его с записи); прочие поля без изменений.
	_, empty := newRestartHydrationOperation(ConnectionKey{}, 0, 0, nil, OperationRestartHydrationFlagMarkInSync)
	ep := empty.OperationRestartHydration()
	if ep.FileIdentity != nil || ep.FileIdentityLength != 0 {
		t.Errorf("пустая identity: (%p, %d), ожидается (nil, 0)", ep.FileIdentity, ep.FileIdentityLength)
	}
	if ep.Flags != OperationRestartHydrationFlagMarkInSync {
		t.Errorf("Flags = %#x, ожидается MARK_IN_SYNC (трансляция как задано)", ep.Flags)
	}
}
