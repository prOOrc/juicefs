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

// Тесты классификатора ошибок фильтра (change cfapi-filter-timeout-diagnostics,
// задача 1.1) — без cldapi.dll: sentinel'ы контекста, io.EOF, errno-таблица
// StatusFromErrno, статусы status.go, cancel-флаги consts.go.

package cfapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"
)

// TestClassifyFilterError — таблица ошибок → классы: nil, sentinel'ы
// контекста (в том числе в обёртке), io.EOF, errno и обёртки errno, прочее.
func TestClassifyFilterError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want FilterErrorClass
	}{
		{"nil", nil, FilterErrorNone},
		{"context canceled", context.Canceled, FilterErrorCanceled},
		{"context deadline exceeded", context.DeadlineExceeded, FilterErrorTimeout},
		{"wrapped deadline", fmt.Errorf("backend: %w", context.DeadlineExceeded), FilterErrorTimeout},
		{"wrapped canceled", fmt.Errorf("read: %w", context.Canceled), FilterErrorCanceled},
		{"io.EOF", io.EOF, FilterErrorEndOfFile},
		{"EACCES", syscall.EACCES, FilterErrorAccessDenied},
		{"EPERM", syscall.EPERM, FilterErrorAccessDenied},
		{"ENOENT", syscall.ENOENT, FilterErrorNotFound},
		{"EBUSY", syscall.EBUSY, FilterErrorBusy},
		{"ENOSPC", syscall.ENOSPC, FilterErrorDiskFull},
		{"ENOMEM", syscall.ENOMEM, FilterErrorNoResources},
		{"EINTR", syscall.EINTR, FilterErrorCanceled},
		{"EIO", syscall.EIO, FilterErrorIODevice},
		{"wrapped errno", fmt.Errorf("pread: %w", syscall.ENOENT), FilterErrorNotFound},
		{"unknown errno", syscall.EINVAL, FilterErrorInternal},
		{"plain error", errors.New("plain"), FilterErrorInternal},
		// Прочий HRESULT — по-прежнему internal (change
		// cfapi-not-a-cloud-file-known-skip: отдельный класс получил только
		// код ERROR_NOT_A_CLOUD_FILE 0x80070178).
		{"HRESULT sharing violation", &HRESULTError{Call: "CfGetPlaceholderInfo", Code: hresultFromWin32(0x20)}, FilterErrorInternal},
		// E1: определённый ответ «не плейсхолдер» (тот же код, что у
		// IsNotAPlaceholder — errNotAPlaceholderCode) — новый класс вместо
		// internal.
		{"HRESULT not a cloud file", &HRESULTError{Call: "CfGetPlaceholderInfo", Code: hresultFromWin32(0x178)}, FilterErrorNotAPlaceholder},
		// E2: тот же код через %w-обёртку — As-проверка предиката терпит
		// обёртку.
		{"wrapped not a cloud file", fmt.Errorf("standard: %w", &HRESULTError{Call: "CfGetPlaceholderInfo", Code: hresultFromWin32(0x178)}), FilterErrorNotAPlaceholder},
		// change cfapi-self-rename-ack: 0x80070057 (E_INVALIDARG) — новый
		// класс «устаревший запрос фильтра» вместо internal.
		{"HRESULT invalid parameter", &HRESULTError{Call: "CfExecute", Code: hresultFromWin32(0x57)}, FilterErrorStaleRequest},
		// Тот же код через %w-обёртку — As-проверка терпит обёртку.
		{"wrapped stale request", fmt.Errorf("ack rename: %w", &HRESULTError{Call: "CfExecute", Code: hresultFromWin32(0x57)}), FilterErrorStaleRequest},
	}
	for _, tc := range cases {
		if got := ClassifyFilterError(tc.err); got != tc.want {
			t.Errorf("%s: класс = %s, ожидается %s", tc.name, got, tc.want)
		}
	}
}

// TestClassifyFilterStatus — таблица статусов status.go → классы;
// нераспознанный NTSTATUS из диапазона Cloud Files — internal.
func TestClassifyFilterStatus(t *testing.T) {
	cases := []struct {
		name string
		s    NTStatus
		want FilterErrorClass
	}{
		{"success", StatusSuccess, FilterErrorNone},
		{"request canceled", StatusCloudFileRequestCanceled, FilterErrorCanceled},
		{"request aborted", StatusCloudFileRequestAborted, FilterErrorCanceled},
		{"cancelled", StatusCancelled, FilterErrorCanceled},
		{"end of file", StatusEndOfFile, FilterErrorEndOfFile},
		{"access denied", StatusAccessDenied, FilterErrorAccessDenied},
		{"cloud access denied", StatusCloudFileAccessDenied, FilterErrorAccessDenied},
		{"object name not found", StatusObjectNameNotFound, FilterErrorNotFound},
		{"sharing violation", StatusSharingViolation, FilterErrorBusy},
		{"cloud in use", StatusCloudFileInUse, FilterErrorBusy},
		{"disk full", StatusDiskFull, FilterErrorDiskFull},
		{"insufficient resources", StatusInsufficientResources, FilterErrorNoResources},
		{"cloud insufficient resources", StatusCloudFileInsufficientResources, FilterErrorNoResources},
		{"io device error", StatusIODeviceError, FilterErrorIODevice},
		{"internal error", StatusInternalError, FilterErrorInternal},
		{"network unavailable", StatusCloudFileNetworkUnavailable, FilterErrorInternal},
	}
	for _, tc := range cases {
		if got := ClassifyFilterStatus(tc.s); got != tc.want {
			t.Errorf("%s: класс = %s, ожидается %s", tc.name, got, tc.want)
		}
	}
}

// TestClassifyCancelFlags — cancel-флаги consts.go (факт 16: единственные
// «таймаутные» константы семейства в cfapi.h): IOTimeout — timeout,
// IOAborted и флагов нет — canceled.
func TestClassifyCancelFlags(t *testing.T) {
	if got := uint32(CallbackCancelFlagIOTimeout); got != 0x1 {
		t.Errorf("CallbackCancelFlagIOTimeout = 0x%x, ожидается 0x1 (consts.go, SDK 10.0.26100.7175)", got)
	}
	if got := uint32(CallbackCancelFlagIOAborted); got != 0x2 {
		t.Errorf("CallbackCancelFlagIOAborted = 0x%x, ожидается 0x2", got)
	}
	cases := []struct {
		name  string
		flags uint32
		want  FilterErrorClass
	}{
		{"none", CallbackCancelFlagNone, FilterErrorCanceled},
		{"io timeout", CallbackCancelFlagIOTimeout, FilterErrorTimeout},
		{"io aborted", CallbackCancelFlagIOAborted, FilterErrorCanceled},
		{"timeout wins", CallbackCancelFlagIOTimeout | CallbackCancelFlagIOAborted, FilterErrorTimeout},
		{"unknown bit", 0x4, FilterErrorCanceled},
	}
	for _, tc := range cases {
		if got := ClassifyCancelFlags(tc.flags); got != tc.want {
			t.Errorf("%s: класс = %s, ожидается %s", tc.name, got, tc.want)
		}
	}
}

// TestFilterErrorClassString — имена классов для логов; вне диапазона —
// unknown.
func TestFilterErrorClassString(t *testing.T) {
	cases := []struct {
		c    FilterErrorClass
		want string
	}{
		{FilterErrorNone, "none"},
		{FilterErrorTimeout, "timeout"},
		{FilterErrorCanceled, "canceled"},
		{FilterErrorEndOfFile, "eof"},
		{FilterErrorAccessDenied, "access_denied"},
		{FilterErrorNotFound, "not_found"},
		{FilterErrorBusy, "busy"},
		{FilterErrorDiskFull, "disk_full"},
		{FilterErrorNoResources, "no_resources"},
		{FilterErrorIODevice, "io_device"},
		{FilterErrorInternal, "internal"},
		{FilterErrorNotAPlaceholder, "not_a_placeholder"},
		{FilterErrorStaleRequest, "stale_request"},
		{FilterErrorClass(99), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.c.String(); got != tc.want {
			t.Errorf("String(%d) = %q, ожидается %q", int(tc.c), got, tc.want)
		}
	}
}
