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

// Тесты errno→NTSTATUS таблицы (change cfapi-delete-dir-defer, задача 2.1
// и прежние маппинги status.go) — без cldapi.dll.

package cfapi

import (
	"syscall"
	"testing"
)

// TestStatusFromErrno — таблица errno → NTSTATUS: все узнаваемые errno,
// включая ENOTEMPTY → STATUS_DIRECTORY_NOT_EMPTY (0xC0000101, а не
// STATUS_INTERNAL_ERROR), и default для прочих.
func TestStatusFromErrno(t *testing.T) {
	cases := []struct {
		name  string
		errno syscall.Errno
		want  NTStatus
	}{
		{"zero (default)", 0, StatusInternalError},
		{"EACCES", syscall.EACCES, StatusAccessDenied},
		{"EPERM", syscall.EPERM, StatusAccessDenied},
		{"ENOENT", syscall.ENOENT, StatusObjectNameNotFound},
		{"EBUSY", syscall.EBUSY, StatusSharingViolation},
		{"ENOTEMPTY", syscall.ENOTEMPTY, StatusDirectoryNotEmpty},
		{"ENOSPC", syscall.ENOSPC, StatusDiskFull},
		{"ENOMEM", syscall.ENOMEM, StatusInsufficientResources},
		{"EINTR", syscall.EINTR, StatusCancelled},
		{"EIO", syscall.EIO, StatusIODeviceError},
		{"unknown EINVAL", syscall.EINVAL, StatusInternalError},
		{"unknown EXDEV", syscall.EXDEV, StatusInternalError},
	}
	for _, tc := range cases {
		if got := StatusFromErrno(tc.errno); got != tc.want {
			t.Errorf("%s: StatusFromErrno = 0x%08x, ожидается 0x%08x", tc.name, uint32(got), uint32(tc.want))
		}
	}
	// Точечная сверка значения константы с ntstatus.h SDK (spec «Сопоставление
	// статуса для непустого каталога»).
	if got := uint32(StatusDirectoryNotEmpty); got != 0xC0000101 {
		t.Errorf("StatusDirectoryNotEmpty = 0x%08x, ожидается 0xC0000101", got)
	}
}
