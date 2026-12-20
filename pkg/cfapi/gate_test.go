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

// Тесты гейта дегидратации (change add-cfapi-dehydrate-primitive, задача
// 1.3): предикат занятости IsSharingOrInUse — только
// ERROR_SHARING_VIOLATION/ERROR_CLOUD_FILE_IN_USE в HRESULTError-форме
// (в том числе завёрнутые %w), прочие ошибки и nil — false.
//
// mutate_test_job_number: 1
package cfapi

import (
	"fmt"
	"syscall"
	"testing"
)

// TestIsSharingOrInUse — занятость цели: sharing violation (0x80070020) и
// cloud file in use (0x80070187) — true (завёрнутые %w тоже); nil,
// ERROR_NOT_A_CLOUD_FILE (0x80070178), E_INVALIDARG (0x80070057) и голый
// syscall.Errno(32) — false (спека «перечитывает состояние на эксклюзивном
// хендле»: повтор получают только занятости в форме HRESULT).
func TestIsSharingOrInUse(t *testing.T) {
	sharing := &HRESULTError{Call: "CfOpenFileWithOplock", Code: hresultFromWin32(0x20)}
	inUse := &HRESULTError{Call: "CfOpenFileWithOplock", Code: hresultFromWin32(0x187)}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"sharing_violation", sharing, true},
		{"cloud_file_in_use", inUse, true},
		{"sharing_wrapped", fmt.Errorf("open gate: %w", sharing), true},
		{"in_use_wrapped", fmt.Errorf("open gate: %w", inUse), true},
		{"not_a_placeholder", &HRESULTError{Call: "CfGetPlaceholderInfo", Code: hresultFromWin32(0x178)}, false},
		{"invalid_arg", &HRESULTError{Call: "CfOpenFileWithOplock", Code: hresultFromWin32(0x57)}, false},
		{"plain_errno32", syscall.Errno(32), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsSharingOrInUse(c.err); got != c.want {
				t.Fatalf("IsSharingOrInUse(%v) = %v, ожидается %v", c.err, got, c.want)
			}
		})
	}
}
