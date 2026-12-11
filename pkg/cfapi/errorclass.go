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

package cfapi

import (
	"context"
	"errors"
	"io"
	"syscall"

	"golang.org/x/sys/windows"
)

// Классы ошибок фильтра/гидрации (change cfapi-filter-timeout-diagnostics,
// design.md D1): именованные классы для логов вместо сырых HRESULT/NTSTATUS/
// errno — erratic-поведение (таймауты фильтра, отмена гидрации) должно
// опознаваться в логе без ручного декодирования кодов. Поведения не меняет —
// только наблюдаемость.
//
// ВАЖНО (факт 16 explorer'а): семейства NTSTATUS-таймаутов в cfapi.h НЕТ —
// сверено по заголовку SDK (NuGet 10.0.26100.7175, как в consts.go) и по
// установленному на машине сборки SDK 10.0.26100.0: единственные «таймаутные»
// константы семейства — cancel-флаги CF_CALLBACK_CANCEL_FLAGS
// (CallbackCancelFlagIOTimeout 0x1 / CallbackCancelFlagIOAborted 0x2,
// consts.go). Дизайн D1 предполагал значения из заголовка — их там физически
// нет, поэтому классификатор построен на: (а) cancel-флагах, (б) sentinel'ах
// context.Canceled/DeadlineExceeded, (в) статусных классах status.go
// (StatusCloudFileRequestCanceled, StatusEndOfFile, StatusInternalError) и
// errno-таблице StatusFromErrno.

// FilterErrorClass — именованный класс ошибки фильтра/гидрации.
type FilterErrorClass int

const (
	FilterErrorNone         FilterErrorClass = iota // ошибки нет (nil, StatusSuccess)
	FilterErrorTimeout                              // таймаут (cancel-флаг IOTimeout, DeadlineExceeded, сентинел провайдера)
	FilterErrorCanceled                             // отмена (IOAborted, context.Canceled, запрос отменён фильтром)
	FilterErrorEndOfFile                            // конец данных (io.EOF, StatusEndOfFile — backend короче плейсхолдера)
	FilterErrorAccessDenied                         // доступ запрещён (EACCES/EPERM, StatusAccessDenied)
	FilterErrorNotFound                             // запись не найдена (ENOENT, StatusObjectNameNotFound)
	FilterErrorBusy                                 // запись занята (EBUSY, StatusSharingViolation/InUse)
	FilterErrorDiskFull                             // диск переполнен (ENOSPC, StatusDiskFull)
	FilterErrorNoResources                          // нехватка ресурсов (ENOMEM, StatusInsufficientResources)
	FilterErrorIODevice                             // ошибка устройства (EIO, StatusIODeviceError)
	FilterErrorInternal                             // внутренняя ошибка (нераспознанные ошибки/статусы — как fetchStatusOf)
	FilterErrorNotAPlaceholder                      // запись не плейсхолдер (ERROR_NOT_A_CLOUD_FILE 0x80070178 — определённый ответ STANDARD-запроса, IsNotAPlaceholder)
	FilterErrorStaleRequest                         // устаревший запрос фильтра (E_INVALIDARG 0x80070057 — ACK_RENAME на эхо переноса применителя, change cfapi-self-rename-ack)
)

// String — имя класса для логов.
func (c FilterErrorClass) String() string {
	switch c {
	case FilterErrorNone:
		return "none"
	case FilterErrorTimeout:
		return "timeout"
	case FilterErrorCanceled:
		return "canceled"
	case FilterErrorEndOfFile:
		return "eof"
	case FilterErrorAccessDenied:
		return "access_denied"
	case FilterErrorNotFound:
		return "not_found"
	case FilterErrorBusy:
		return "busy"
	case FilterErrorDiskFull:
		return "disk_full"
	case FilterErrorNoResources:
		return "no_resources"
	case FilterErrorIODevice:
		return "io_device"
	case FilterErrorInternal:
		return "internal"
	case FilterErrorNotAPlaceholder:
		return "not_a_placeholder"
	case FilterErrorStaleRequest:
		return "stale_request"
	default:
		return "unknown"
	}
}

// errStaleRequestCode — HRESULT_FROM_WIN32(ERROR_INVALID_PARAMETER)
// 0x80070057 (E_INVALIDARG): определённый ответ фильтра на заведомо
// устаревший запрос (change cfapi-self-rename-ack: ACK_RENAME на эхо
// переноса применителя — сам вызов больше не отправляется, класс оставлен
// диагностике прочих вхождений кода на живых стендах).
var errStaleRequestCode = hresultFromWin32(uint32(windows.ERROR_INVALID_PARAMETER))

// ClassifyFilterError — ошибка операции провайдера (чтение backend,
// STANDARD-запрос, вызов cldapi) → именованный класс. Порядок распознавания:
// sentinel'ы контекста (DeadlineExceeded — таймаут, Canceled — отмена),
// io.EOF, errno — через таблицу StatusFromErrno (её же использует
// fetchStatusOf при ответе TRANSFER_DATA), определённый ответ «не
// плейсхолдер» (ERROR_NOT_A_CLOUD_FILE — IsNotAPlaceholder), прочие
// HRESULT — по коду (0x80070057 — «устаревший запрос фильтра»), остальное —
// internal.
// Провайдерский сентинел errStateQueryTimeout (pkg/cfprovider) классифицируется
// как timeout обёрткой на стороне провайдера: классы — SoT здесь, а
// pkg/cfapi не импортирует провайдера.
func ClassifyFilterError(err error) FilterErrorClass {
	switch {
	case err == nil:
		return FilterErrorNone
	case errors.Is(err, context.DeadlineExceeded):
		return FilterErrorTimeout
	case errors.Is(err, context.Canceled):
		return FilterErrorCanceled
	case errors.Is(err, io.EOF):
		return FilterErrorEndOfFile
	}
	var eno syscall.Errno
	if errors.As(err, &eno) {
		return ClassifyFilterStatus(StatusFromErrno(eno))
	}
	// Определённый ответ «не плейсхолдер» (ERROR_NOT_A_CLOUD_FILE, change
	// cfapi-not-a-cloud-file-known-skip): отдельный класс вместо internal —
	// воркер выгрузки отличает его от неопределённых отказов запроса
	// (cfapi.IsNotAPlaceholder — тот же предикат, что у Cleanup; err
	// доходит до классификаторов не завёрнутым, но As-проверка терпит и
	// обёртку).
	if IsNotAPlaceholder(err) {
		return FilterErrorNotAPlaceholder
	}
	// Прочие HRESULT-ошибки (change cfapi-self-rename-ack): IsNotAPlaceholder
	// выше распознал только ERROR_NOT_A_CLOUD_FILE — код 0x80070057
	// (E_INVALIDARG: ACK_RENAME на эхо переноса применителя до его гварда)
	// — отдельный класс «устаревший запрос фильтра» (Debug у потребителя),
	// прочие коды — internal, как прежде.
	var hr *HRESULTError
	if errors.As(err, &hr) {
		if hr.Code == errStaleRequestCode {
			return FilterErrorStaleRequest
		}
		return FilterErrorInternal
	}
	return FilterErrorInternal
}

// ClassifyFilterStatus — NTSTATUS (ответ TRANSFER_DATA, CompletionStatus
// операций) → класс. Таблица зеркальна статусам status.go; нераспознанный
// статус — internal (тот же принцип, что default StatusFromErrno).
func ClassifyFilterStatus(s NTStatus) FilterErrorClass {
	switch s {
	case StatusSuccess:
		return FilterErrorNone
	case StatusCancelled, StatusCloudFileRequestAborted, StatusCloudFileRequestCanceled:
		return FilterErrorCanceled
	case StatusEndOfFile:
		return FilterErrorEndOfFile
	case StatusAccessDenied, StatusCloudFileAccessDenied:
		return FilterErrorAccessDenied
	case StatusObjectNameNotFound:
		return FilterErrorNotFound
	case StatusSharingViolation, StatusCloudFileInUse:
		return FilterErrorBusy
	case StatusDiskFull:
		return FilterErrorDiskFull
	case StatusInsufficientResources, StatusCloudFileInsufficientResources:
		return FilterErrorNoResources
	case StatusIODeviceError:
		return FilterErrorIODevice
	default:
		return FilterErrorInternal
	}
}

// ClassifyCancelFlags — CF_CALLBACK_CANCEL_FLAGS (consts.go) → класс отмены
// FETCH: IOTimeout — фильтр прервал запрос по своему таймауту, IOAborted —
// отмена читающего процесса. Отмена без распознанного флага — все равно
// отмена (сырые флаги логируются рядом с классом).
func ClassifyCancelFlags(flags uint32) FilterErrorClass {
	if flags&CallbackCancelFlagIOTimeout != 0 {
		return FilterErrorTimeout
	}
	return FilterErrorCanceled
}
