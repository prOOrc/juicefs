//go:build !windows
// +build !windows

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

// Тесты unix-символов cmd (parseUIDGID живёт в mount_unix.go, !windows):
// в нетегированном mount_test.go они ломали компиляцию/vet на Windows
// (fix-cfapi-followups A6, попутный пре-существенный фикс). Сюда же помещены
// STS-тесты mount из update-sts-proxy-path-request (v2-адаптация,
// cherry-pick 41ba385cd): cmdMount кросс-платформенный, а объединённый файл
// остаётся невидимым Windows-хосту — кросс-вет GOOS=linux vet.
package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMountFlags_NoCompanyIDFlag (drive-sts-client, update-sts-proxy-path-
// request): the mount command must not offer a --company-id flag — the STS
// request is addressed by the mount root (--subdir) and the company is derived
// server-side; a client that still passes --company-id gets an unknown flag.
// The reencrypt/enable-encryption/render-mount commands keep their own
// --company-id (AAD FEK crypto) and are not covered here.
func TestMountFlags_NoCompanyIDFlag(t *testing.T) {
	cmd := cmdMount()
	var names []string
	for _, f := range cmd.Flags {
		names = append(names, f.Names()...)
	}
	require.NotContains(t, names, "company-id", "the mount command must not declare --company-id")
	require.Contains(t, names, "sts-enabled", "the STS surface itself must stay on the mount command")
	require.Contains(t, names, "subdir", "--subdir must remain available (the STS request address)")
}

func TestParseUIDGID(t *testing.T) {
	tests := []struct {
		input       string
		defaultUid  uint32
		defaultGid  uint32
		expectedUid uint32
		expectedGid uint32
	}{
		{"1000:1000", 65534, 65534, 1000, 1000},
		{"1000:", 65534, 65534, 1000, 65534},
		{":1000", 65534, 65534, 65534, 1000},
		{"", 65534, 65534, 65534, 65534},
		{"0:1000", 65534, 65534, 65534, 1000},
		{"1000:0", 65534, 65534, 1000, 65534},
	}

	for _, tt := range tests {
		uid, gid := parseUIDGID(tt.input, tt.defaultUid, tt.defaultGid)
		if uid != tt.expectedUid || gid != tt.expectedGid {
			t.Errorf("parseUIDGID(%q) = (%d, %d), want (%d, %d)", tt.input, uid, gid, tt.expectedUid, tt.expectedGid)
		}
	}
}

func TestMountFlags_NoCompanyIDFlag(t *testing.T) {
	cmd := cmdMount()
	var names []string
	for _, f := range cmd.Flags {
		names = append(names, f.Names()...)
	}
	require.NotContains(t, names, "company-id", "the mount command must not declare --company-id")
	require.Contains(t, names, "sts-enabled", "the STS surface itself must stay on the mount command")
	require.Contains(t, names, "subdir", "--subdir must remain available (the STS request address)")
}
