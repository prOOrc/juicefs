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

package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	"unsafe"

	"github.com/urfave/cli/v2"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/cfprovider"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/version"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/juicedata/juicefs/pkg/win"
)

// Константы регистрации AgioDrive (design.md D4). id провайдера в имени
// ключа Explorer — строка, аккаунт — Agio (дефолт --account-id, задача 9.6:
// ключ теперь на маунт — AgioDrive!<SID>!<accountId>, устранение
// P-MULTIROOT — один ключ на все корни). GUID провайдера — постоянный
// идентификатор CfAPI-регистрации. Ветка реестра — HKCU (проба U1; HKLM —
// только если проба покажет необходимость).
const (
	cloudDriveDisplayName  = "AgioDrive"
	cloudDriveProviderID   = "AgioDrive"
	cloudDriveAccountID    = "Agio"
	cloudDriveProviderGUID = "{3F7A2C5D-8E41-4B6A-9C2D-5A7E1F0B8C4D}"
)

// syncRootManagerKeyPath — корневая ветка Explorer. Переменная (не const):
// тесты (clouddrive_windows_test.go) подменяют её временным подключом
// `Software\Agio\clouddrive-test\<uuid>` и восстанавливают в t.Cleanup —
// реальные ключи AgioDrive!* тестами не затрагиваются.
var syncRootManagerKeyPath = `Software\Microsoft\Windows\CurrentVersion\Explorer\SyncRootManager`

// Значения shell-ключа сверх минимальной тройки (change
// fix-sync-root-shell-registration, проба A 30.11): без Version и
// IconOverlays Explorer не рисует системные облачные оверлеи (форма из
// UWP-пути StorageProviderSyncRootInfo.Register; в Win32-доке не описана).
const (
	shellRegistrationVersion uint32 = 2
	shellIconOverlays               = "PlaceholdersOnly"
)

func cmdCloudDrive() *cli.Command {
	// Флаги объявлены на родителе (как в quota/tier): reorderOptions
	// валидирует опции против флагов верхнеуровневой команды, значения
	// действия подкоманд читают через parent-chain urfave/cli.
	return &cli.Command{
		Name:            "clouddrive",
		Category:        "SERVICE",
		Usage:           "Manage the AgioDrive Windows Cloud Files sync root",
		HideHelpCommand: true,
		Flags: append([]cli.Flag{
			&cli.StringFlag{
				Name:  "root",
				Value: defaultCloudDriveRoot(),
				Usage: "sync root directory (must be on an NTFS volume)",
			},
			&cli.StringFlag{
				Name:  "volume-name",
				Usage: "volume name for readiness logging (default: name from the volume format)",
			},
			&cli.StringFlag{
				Name:  "state-dir",
				Usage: "provider state directory (default: %LOCALAPPDATA%\\AgioDrive\\<volume>)",
			},
			&cli.StringFlag{
				// Идентификатор аккаунта в имени ключа Explorer (задача 9.6,
				// design.md D8.2 Тема 3): ключ на маунт —
				// AgioDrive!<SID>!<accountId> (раньше один AgioDrive!<SID>!Agio
				// на все корни — register последнего затирал UserSyncRoots
				// предыдущих, unregister сносил ключ целиком). Дефолт Agio —
				// прежнее поведение полностью сохраняется.
				Name:  "account-id",
				Value: cloudDriveAccountID,
				Usage: "for register: account id in the Explorer sync root key name AgioDrive!<SID>!<account-id> (allowed: A-Z a-z 0-9 . _ -, max 64)",
			},
			&cli.StringFlag{
				// Ресурс иконки sync root (register, задача 9.6): строка вида
				// "<путь>,<индекс>". Дефолт — прежнее поведение: exe движка, 0.
				Name:  "icon-resource",
				Usage: `for register: icon resource of the sync root as "<path>,<index>" (default: this executable,0)`,
			},
			&cli.StringFlag{
				// chroot тома (fix-cfapi-followups A6, семантика mount
				// --subdir: cmd/mount.go:355 + Chroot :803): корень тома для
				// serve/ls/hash — каталог --subdir (V3-приложение передаёт
				// companies/<code>: в sync root попадает каталог компании, а
				// не весь том). До chroot движок создаёт working_dir из
				// STS-кредов (ensureCompanyWorkingDir — он объёмно-
				// относителен); отказ chroot (authz deny, ENOTDIR) завершает
				// команду fail-closed, подмены маунтом всего тома нет
				// (спека add-mount-company-subdir).
				Name:  "subdir",
				Usage: "volume directory to chroot to (serve/ls/hash paths become relative to it)",
			},
			&cli.IntFlag{
				// Политика гидрации (register, CF_HYDRATION_POLICY primary).
				// Дефолт — Progressive + StreamingAllowed (design.md D4,
				// гидрация on-demand). Modifier StreamingAllowed описан в
				// header для progressive-гидрации — при прочих primary
				// ставится ModifierNone. ALWAYS_FULL (3) — столбец
				// эмпирической матрицы проб 27.11: провайдерский
				// CfCreatePlaceholders отвергается фильтром с
				// ERROR_CLOUD_FILE_INVALID_REQUEST (0x8007017C) — register
				// выводит Warn.
				Name:  "hydration-policy",
				Value: int(cfapi.HydrationPolicyProgressive),
				Usage: "CF_HYDRATION_POLICY primary for register (advanced; 0 = partial, 1 = progressive + streaming allowed (default), 2 = full, 3 = always full — placeholder creation rejected by the filter)",
			},
			&cli.IntFlag{
				// Дефолт — пивот 27.11 (design.md D3/D6): ALWAYS_FULL (3) —
				// namespace строится полным walk провайдера, платформа
				// завершает пользовательский create сама, FETCH не
				// вызывается (эксперименты 1–6, U2/U14: FETCH-режимы не
				// дают фильтру завершённого namespace). PARTIAL (0) и FULL
				// (2) — FETCH-режимы для диагностики: register выводит Warn
				// о неполном namespace. Перерегистрация (register повторно)
				// обновляет политику.
				Name:  "population-policy",
				Value: int(cfapi.PopulationPolicyAlwaysFull),
				Usage: "CF_POPULATION_POLICY for register (advanced; 3 = always full — default: provider walks the whole volume, user-creates completed by the platform; 0 = provider-defined namespace; 2 = on-demand population — FETCH modes, incomplete namespace)",
			},
			&cli.IntFlag{
				// Advanced-флаг эмпирической матрицы проб (register): маска
				// CF_PLACEHOLDER_MANAGEMENT_POLICY (0..7). 0x0 = DEFAULT —
				// «провайдер делает всё», user-creates запрещены (проба
				// 27.11: ERROR_CANT_RESOLVE_FILENAME 1921/0x80070781);
				// биты: 0x1 CREATE, 0x2 CONVERT, 0x4 UPDATE unrestricted —
				// write-путь В3 требует 0x7 (по умолчанию).
				// Перерегистрация (register повторно) обновляет политику.
				Name:  "management-policy",
				Value: int(cfapi.PlaceholderManagementPolicyCreateUnrestricted | cfapi.PlaceholderManagementPolicyConvertToUnrestricted | cfapi.PlaceholderManagementPolicyUpdateUnrestricted),
				Usage: "CF_PLACEHOLDER_MANAGEMENT_POLICY mask for register (advanced; bit 0x1 = user-creates allowed, 0x2 = convert-to-placeholder allowed, 0x4 = placeholder edits allowed; 0 = provider does all, user-creates rejected)",
			},
			&cli.IntFlag{
				// Пул гидратации (serve, design.md D7/D11 — задача 3.5, замер
				// M2 при N=1/8/64 параллельных FETCH_DATA): число воркеров
				// очереди FETCH_DATA; буферы TRANSFER_DATA — VirtualAlloc по
				// 4 MiB порций, один буфер на задание.
				Name:  "hydration-workers",
				Value: cfprovider.DefaultFetchWorkers,
				Usage: "number of hydration workers for serve (FETCH_DATA pool size; parallel reads beyond the pool wait in the queue)",
			},
			&cli.DurationFlag{
				// Сторожевой интервал fetch-задания (serve, change
				// add-fetch-watchdog-timeout, design.md D3/D7): с change
				// add-fetch-worker-release-antihang (design.md D1/D11) —
				// предел отсутствия прогресса после первой передачи фильтру,
				// по истечении джоба оставляется (abandon). На родителе —
				// как все флаги команды (reorderOptions/parent-chain),
				// значение читает serve-экшен. Единица обязательна (D7):
				// «15» парсится как 15 наносекунд.
				Name:  "fetch-watchdog-timeout",
				Value: cfprovider.DefaultFetchWatchdogTimeout,
				Usage: "no-progress timeout for a single FETCH_DATA hydration job in serve after the first transfer to the filter; a job without progress within this limit is abandoned and answers request-canceled (a unit is REQUIRED, e.g. 15m or 90s — a bare 15 means 15 nanoseconds)",
			},
			&cli.DurationFlag{
				// Дедлайн первого байта fetch-задания (serve, change
				// add-fetch-worker-release-antihang, design.md D1, задача
				// 2.2): время с момента старта read-фазы до первого события
				// прогресса (возврат Pread с данными); по истечении джоба
				// оставляется тем же механизмом abandon. На родителе — как
				// все флаги команды; значение читает serve-экшен. Единица
				// обязательна: «15» парсится как 15 наносекунд.
				Name:  "fetch-first-byte-timeout",
				Value: cfprovider.DefaultFetchFirstByteTimeout,
				Usage: "first-byte deadline for a single FETCH_DATA hydration job in serve: time from the start of the read phase to the first read progress; a job without progress within this limit is abandoned and answers request-canceled (a unit is REQUIRED, e.g. 45s or 2m — a bare 15 means 15 nanoseconds)",
			},
			&cli.BoolFlag{
				// Агрегация мелких FETCH_DATA (serve, change
				// add-fetch-aggregator, design.md D8): пер-файловые окна 4 МиБ
				// с read-ahead — 4КБ-джобы непрогретых плейсхолдеров
				// отвечаются из буфера вместо полного цикла open+probe+ACK
				// на каждую (cldflt 26300 дробит самочтение до ~12 КиБ/с).
				// По умолчанию выключена — прежний монолит без изменений
				// (приёмка A/B на одном билде OFF/ON; перевод дефолта в ON —
				// отдельное решение владельца после цифр стенда). На родителе —
				// как все флаги команды (reorderOptions/parent-chain).
				// Deployment-билд владельца 15.12: Value true — см. coord
				// 2026-12-15-2205 (A/B цифры), флаг --fetch-aggregate=false
				// остаётся откатом без пересборки.
				Name:  "fetch-aggregate",
				Usage: "for serve: aggregate small FETCH_DATA jobs into per-file 4 MiB windows with read-ahead (deployment default on; --fetch-aggregate=false reverts)",
				Value: true,
			},
			&cli.IntFlag{
				// Глобальный лимит окон агрегации (serve, change
				// add-fetch-aggregator, design.md D5): 8 × 4 МиБ = 32 МиБ
				// памяти на буферы; минимум 4. С вытеснением LRU и TTL 60 с.
				Name:  "fetch-agg-windows",
				Value: cfprovider.DefaultFetchAggWindows,
				Usage: "global limit of fetch aggregation windows in serve (each window buffers 4 MiB of RAM; minimum 4; evicted LRU when exceeded)",
			},
			&cli.BoolFlag{
				// Полосы приоритетов FETCH_DATA (serve, change add-fetch-
				// priority-lanes, design.md D1–D8): планировщик HIGH/LOW
				// между очередью диспетчера и воркерами — интерактивное
				// чтение не стоит за фоновыми батчами гидрации (гиганты
				// движка уступают между порциями; aging против голодания
				// LOW; пауза LOW-полосы файлом <state-dir>\hydration-paused
				// — управление из аппа, Change B add-hydration-queue-
				// control). По умолчанию включены (GO владельца 16.12 —
				// приоритизация очереди и управление ею); --fetch-lanes=false
				// возвращает прежний FIFO без изменений конфигурации.
				Name:  "fetch-lanes",
				Usage: "for serve: dispatch FETCH_DATA through HIGH/LOW priority lanes (interactive first, engine giants yield between portions, low-lane pause via the hydration-paused file in the state dir; --fetch-lanes=false reverts to plain FIFO)",
				Value: true,
			},
			&cli.BoolFlag{
				// Guard неявной само-гидрации (serve, change
				// add-explicit-self-hydration, design.md C5): CF_CONNECT_FLAG_
				// BLOCK_SELF_IMPLICIT_HYDRATION (0x8) — фильтр блокирует
				// НЕЯВНУЮ гидратацию плейсхолдеров чтениями самого провайдера
				// (явная CfHydratePlaceholder потока гидратации не
				// затрагивается). По умолчанию выключен — прежнее поведение;
				// перевод дефолта в ON — отдельный change после стенд-гейта.
				// На родителе — как все флаги команды
				// (reorderOptions/parent-chain), значение читает serve-экшен.
				Name:  "block-self-implicit-hydration",
				Usage: "for serve: ask the filter to block implicit self-hydration of placeholders by provider reads (CF_CONNECT_FLAG_BLOCK_SELF_IMPLICIT_HYDRATION); the engine's explicit CfHydratePlaceholder is not affected (default off)",
			},
			&cli.BoolFlag{
				// Режим без записи (serve, спека «Режим без записи», задача
				// 5.6): close-уведомления игнорируются — локальные изменения
				// не передаются в backend; файлы остаются на диске без
				// изменений. Гидрация, walk и pin не меняются.
				Name:  "read-only",
				Usage: "for serve: do not upload local changes to the volume (notifications of file closes are ignored)",
			},
			&cli.BoolFlag{
				// Подписка на события backend (serve, change add-cfapi-events-
				// consumer, design.md D13/D20): живые обновления namespace из
				// серверного стрима WatchEvents — правки с других машин
				// подтягиваются без рестарта; полные обходы остаются только
				// на старте/сверках по расписанию подписчика. Выключенный
				// флаг — прежний старт-обход, поведение не меняется.
				Name:  "events-subscription",
				Usage: "for serve: subscribe to backend change events (WatchEvents) and apply them live (namespace updates without restart)",
			},
			&cli.BoolFlag{
				// pin/unpin (задача 4.1) и hydrate (задача 6.4): CF_SET_PIN_
				// FLAG_RECURSE — состояние pin на всё поддерево каталога;
				// hydrate --recursive — гидрация всех файлов поддерева.
				// На родителе (как все флаги этой команды): reorderOptions
				// в cmd/main.go валидирует опции против флагов
				// верхнеуровневой команды, значение читается действием
				// подкоманды через parent-chain.
				Name:  "recursive",
				Usage: "for pin/unpin: apply the pin state to the whole directory subtree (CF_SET_PIN_FLAG_RECURSE; recursive pin hydrates the subtree as FETCH_DATA batches to the running serve); for hydrate: hydrate every file of the subtree (a directory without --recursive is rejected with is_directory_without_recursive)",
			},
			&cli.BoolFlag{
				// cleanup (задача 4.4, fix-cfapi-followups A4): уровни
				// применения; repair-inconsistent (change fix-cfapi-av-scan-
				// stall): выполнить ремонт «зомби» (без флага — только отчёт).
				// На родителе — как все флаги команды
				// (reorderOptions/parent-chain); значения читает действие
				// подкоманды cleanup/repair-inconsistent.
				Name:  "apply",
				Usage: "for cleanup: mutate — revert orphaned placeholders to plain files (default is a dry-run report without mutations); for repair-inconsistent: repair the inconsistent placeholder (default is a dry-run report)",
			},
			&cli.BoolFlag{
				// repair-inconsistent (change fix-cfapi-av-scan-stall): после
				// успешной сверки SHA-256 файл НЕ дегидрируется. На родителе —
				// как --apply: reorderOptions/parent-chain.
				Name:  "keep-hydrated",
				Usage: "for repair-inconsistent (with --apply): keep the file hydrated after the SHA-256 check instead of dehydrating it back",
			},
			&cli.BoolFlag{
				Name:  "delete-files",
				Usage: "for cleanup (with --apply): additionally remove only verified-reverted entries and empty reverted directories (no recursive removal)",
			},
			&cli.BoolFlag{
				Name: "unregister",
				// Path-scoping как у unregister (задача 9.6): только ключи
				// данного корня.
				Usage: "for cleanup (with --apply): additionally unregister the sync root and clean only the Explorer registry keys pointing to this sync root before reverting",
			},
			&cli.BoolFlag{
				// repair (change add-clouddrive-repair): закрепить
				// отремонтированный файл (PINNED) после успешного
				// преобразования. На родителе — как все флаги команды
				// (reorderOptions/parent-chain); значение читает действие
				// подкоманды repair.
				Name:  "pin",
				Usage: "for repair: pin the file after successful repair (subsequent hydration requires a running `clouddrive serve`)",
			},
			&cli.BoolFlag{
				// broken (change fix-cfapi-fetch-fail-fast): снять метки
				// «битый» — все или заданного PATH. На родителе — как --pin:
				// reorderOptions в cmd/main.go валидирует опции против
				// флагов верхнеуровневой команды, значение читается через
				// parent-chain действием подкоманды broken.
				Name:  "clear",
				Usage: "for broken: clear the broken-placeholder marks (all marks, or the mark of the given PATH)",
			},
		}, nodeSTSFlags()...),
		Description: `
Manage a Windows Cloud Files API (CfAPI) sync root backed by a JuiceFS volume.

Examples:
# Register %USERPROFILE%\AgioDrive as the sync root (must be on an NTFS volume)
$ juicefs clouddrive register

# Show registration state of the sync root
$ juicefs clouddrive status

# Serve the sync root (single instance, Ctrl+C to stop)
$ juicefs clouddrive serve grpc://meta-proxy:9900?tls=1 --subdir companies/<code>

# Serve with short-lived STS credentials via the meta proxy (encrypted volumes
# only; the STS request is addressed by the mount path from --subdir)
$ juicefs clouddrive serve grpc://meta-proxy:9900?tls=1 --sts-enabled --subdir companies/<code>

# List a backend directory (same entries Explorer shows under the sync root; relative to --subdir when set)
$ juicefs clouddrive ls grpc://meta-proxy:9900?tls=1 /docs

# SHA-256 of a backend file (relative to --subdir when set)
$ juicefs clouddrive hash grpc://meta-proxy:9900?tls=1 /docs/report.pdf

# Delete a backend file or an empty directory (exact-case match; no recursion;
# each PATH is processed independently, rc=0 only if every PATH was removed)
$ juicefs clouddrive rm grpc://meta-proxy:9900?tls=1 /docs/tmp-dir /docs/old.txt

# Pin a placeholder (downloads its content; requires a running serve)
$ juicefs clouddrive pin docs/report.pdf

# Pin a directory subtree recursively (FETCH_DATA batches to the running serve)
$ juicefs clouddrive pin --recursive docs

# Unpin (the filter dehydrates the placeholder and frees disk space)
$ juicefs clouddrive unpin docs/report.pdf

# Unregister the sync root
$ juicefs clouddrive unregister

# Report orphaned placeholders in the sync root (dry-run, no mutations)
$ juicefs clouddrive cleanup`,
		Subcommands: []*cli.Command{
			{
				Name: "register",
				// Миграция legacy (задача 9.6): чужой ключ с тем же путём
				// корня удаляется до записи своего — видимый в help
				// побочный эффект register.
				Usage:  "Register the sync root with the Cloud Files API (legacy Explorer keys pointing to this root migrate to the --account-id key)",
				Action: cloudDriveRegister,
			},
			{
				Name: "unregister",
				// Снос строго по пути (задача 9.6): только ключи, чей
				// UserSyncRoots указывает на данный корень.
				Usage:  "Unregister the sync root and remove only the Explorer registry keys pointing to this sync root (keys of other roots are kept)",
				Action: cloudDriveUnregister,
			},
			{
				Name:      "status",
				ArgsUsage: "[PATH] [META-URL]",
				Usage:     "Show sync root registration state; with PATH — placeholder state of the entry (placeholder/in-sync/plain); with META-URL — for a plain file, the scan decision against the hub listing (Hub: line)",
				Action:    cloudDriveStatus,
			},
			{
				Name:      "serve",
				ArgsUsage: "META-URL",
				Usage:     "Serve the sync root as the Cloud Files API provider (Ctrl+C to stop)",
				Action:    cloudDriveServe,
			},
			{
				Name:      "ls",
				ArgsUsage: "META-URL PATH",
				Usage:     "List a backend directory (path relative to the volume root, or to --subdir when set)",
				Action:    cloudDriveLs,
			},
			{
				Name:      "hash",
				ArgsUsage: "META-URL PATH",
				Usage:     "Print SHA-256 of a backend file (hex; path relative to --subdir when set)",
				Action:    cloudDriveHash,
			},
			{
				Name:      "rm",
				ArgsUsage: "META-URL PATH [PATH...]",
				Usage:     "Delete a backend file or an empty directory (exact-case name match, no recursion; paths relative to --subdir when set)",
				Action:    cloudDriveRm,
			},
			{
				Name:      "pin",
				ArgsUsage: "PATH",
				Usage:     "Pin a file or directory in the sync root: the filter hydrates its content via FETCH_DATA to a running serve (requires running serve for hydration)",
				Action:    cloudDrivePin,
			},
			{
				Name:      "unpin",
				ArgsUsage: "PATH",
				Usage:     "Unpin a file or directory in the sync root: the filter dehydrates the placeholder and frees its disk space (works without serve)",
				Action:    cloudDriveUnpin,
			},
			{
				Name:   "cleanup",
				Usage:  "Analyze orphaned placeholders in the sync root (dry-run report by default; refuse mutations behind --apply levels)",
				Action: cloudDriveCleanup,
			},
			{
				Name:      "repair",
				ArgsUsage: "PATH [--pin]",
				// Флаг --pin объявлен на родителе (как --recursive/--apply):
				// reorderOptions в cmd/main.go валидирует опции против
				// флагов верхнеуровневой команды, значение читается через
				// parent-chain.
				Usage:  "Repair one degraded file under the sync root (placeholder degraded to a plain file with holes after provider death): converts it back to a dehydrated placeholder using the engine index identity; local data of the target are discarded and the file is downloaded anew on next hydration",
				Action: cloudDriveRepair,
			},
			{
				Name:      "hydrate",
				ArgsUsage: "PATH [--recursive]",
				// Флаг --recursive объявлен на родителе (как --pin):
				// reorderOptions в cmd/main.go валидирует опции против
				// флагов верхнеуровневой команды, значение читается через
				// parent-chain.
				Usage:  "Hydrate a file or a whole directory subtree of the sync root by 8 MiB ranges with progress markers (explicit CfHydratePlaceholder from this CLI process, outside the serve worker pool; works while serve is running; classification skips already-hydrated files and non-placeholders; batch executor for the app's recursive pin hydration)",
				Action: cloudDriveHydrate,
			},
			{
				Name:      "broken",
				ArgsUsage: "[PATH] [--clear]",
				// Флаг --clear объявлен на родителе (как --pin/--recursive).
				// Отчёт не меняет каталог состояния и всегда завершается
				// кодом 0 (в том числе для битой записи) — broken PATH
				// используется как предпроверка перед --clear (capability
				// clouddrive-broken).
				Usage:  "Report placeholders marked broken (data objects proven missing in the object storage; the engine answers hydration instantly) and clear the marks with --clear (works without serve)",
				Action: cloudDriveBroken,
			},
			{
				Name:      "dehydrate",
				ArgsUsage: "META-URL PATH [--recursive]",
				// Флаг --recursive объявлен на родителе (как --pin):
				// reorderOptions в cmd/main.go валидирует опции против
				// флагов верхнеуровневой команды, значение читается через
				// parent-chain.
				Usage:  "Dehydrate a file or a whole directory subtree of the sync root with progress markers (safety gates prove the backend holds the full version before any mutation: filter attestation on an exclusive handle for placeholders, strict backend entry equality for degraded records; refuses fail-closed without mutations; reads the engine state directory read-only; batch executor for the app's dehydrate)",
				Action: cloudDriveDehydrate,
			},
			{
				Name:      "repair-inconsistent",
				ArgsUsage: "META-URL PATH [--apply] [--keep-hydrated]",
				// Флаги --apply/--keep-hydrated объявлены на родителе (как
				// --recursive у dehydrate): reorderOptions в cmd/main.go
				// валидирует опции против флагов верхнеуровневой команды,
				// значения читаются через parent-chain.
				Usage:  "Report an inconsistent placeholder ('zombie': the STANDARD query answers OnDiskDataSize == 0 while the disk allocation shows data left by an interrupted hydration; healthy dehydrated placeholders have zero allocation) and repair it with --apply: explicit hydration by 8 MiB ranges, SHA-256 check against `clouddrive hash` of the backend entry, then the dehydrate primitive (nothing is discarded before the proof; failures after hydration leave the file hydrated)",
				Action: cloudDriveRepairInconsistent,
			},
		},
	}
}

// defaultCloudDriveRoot — корень по умолчанию: %USERPROFILE%\AgioDrive
// (proposal.md D-2).
func defaultCloudDriveRoot() string {
	return filepath.Join(os.Getenv("USERPROFILE"), "AgioDrive")
}

// cloudDriveRequireNTFS — предпроверка тома до Cf-операций (общий хелпер
// register/serve/cleanup, fix-cfapi-followups A4): cldflt.sys работает
// только на NTFS.
func cloudDriveRequireNTFS(root string) error {
	fsName, err := fileSystemOf(root)
	if err != nil {
		return fmt.Errorf("cannot determine the file system of %s: %w", root, err)
	}
	if fsName != "NTFS" {
		return fmt.Errorf("sync root %s is on %s; the Cloud Files API requires NTFS", root, fsName)
	}
	return nil
}

// cloudDriveRegister — спека «Регистрация sync root»: предпроверка NTFS,
// CfRegisterSyncRoot, ключ реестра Explorer. Повторный запуск обновляет
// регистрацию без дублей.
func cloudDriveRegister(c *cli.Context) error {
	setup(c, 0)
	root := c.String("root")
	// Санитизация accountId до любых Cf-операций и обращений к томам
	// (задача 9.6, defense-in-depth design.md D8.2 Тема 3): мусорный
	// --account-id — ошибка, не молчащая чистка.
	accountID := c.String("account-id")
	if err := validateCloudDriveAccountID(accountID); err != nil {
		return fmt.Errorf("invalid --account-id: %w", err)
	}

	if err := cloudDriveRequireNTFS(root); err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return fmt.Errorf("cannot create sync root directory %s: %w", root, err)
	}

	providerID, err := windows.GUIDFromString(cloudDriveProviderGUID)
	if err != nil {
		return fmt.Errorf("provider GUID %s: %w", cloudDriveProviderGUID, err)
	}
	// Идентичность sync root/файла при регистрации не задаётся: плейсхолдеры
	// получают свою (inode, design.md D6) при создании, начиная с этапа 2.
	registration, err := cfapi.NewSyncRegistration(cloudDriveDisplayName, version.Version(), nil, nil, providerID)
	if err != nil {
		return fmt.Errorf("sync registration: %w", err)
	}
	// Политика управления плейсхолдерами (cfapi.h:206-211,
	// CF_PLACEHOLDER_MANAGEMENT_POLICY). По умолчанию все три
	// unrestricted-бита (маска 0x7) — write-путь В3: CREATE (новые файлы
	// пользователя), CONVERT (конверсия full-файла в плейсхолдер после
	// выгрузки), UPDATE (правки содержимого плейсхолдеров). Живая проба
	// 27.11: DEFAULT (0x0, «провайдер делает всё») → любой create в sync
	// root отклоняется фильтром с ERROR_CANT_RESOLVE_FILENAME (Win32 1921 /
	// HRESULT 0x80070781).
	management := c.Int("management-policy")
	if management < 0 || management > 7 {
		return fmt.Errorf("invalid --management-policy %d (supported: mask 0..7 — CREATE|CONVERT|UPDATE unrestricted)", management)
	}
	// Политика наполнения (population). Дефолт — ALWAYS_FULL (3), пивот
	// 27.11 (design.md D3/D6): namespace строится полным фоновым walk
	// провайдера; платформа завершает пользовательский create сама, FETCH
	// не вызывается (эксперименты 1–6, U2/U14). PARTIAL (0) и FULL (2) —
	// FETCH-режимы для диагностики: независимо от содержимого FETCH-ответов
	// фильтр не получает завершённого namespace для user-create; register
	// предупреждает о неполном namespace.
	population := c.Int("population-policy")
	if population < 0 || population > 3 {
		// Числовой диапазон ДО приведения к uint16: большие значения иначе
		// усекаются молча (например, int64(65539) → uint16(3) = ALWAYS_FULL).
		return fmt.Errorf("invalid --population-policy %d (supported: 0, 2, 3)", population)
	}
	switch uint16(population) {
	case cfapi.PopulationPolicyPartial, cfapi.PopulationPolicyFull, cfapi.PopulationPolicyAlwaysFull:
	default:
		return fmt.Errorf("invalid --population-policy %d (supported: 0, 2, 3)", population)
	}
	if population != int(cfapi.PopulationPolicyAlwaysFull) {
		logger.Warnf("FETCH-режим: namespace неполный, пользовательский create не гарантируется (--population-policy %d)", population)
	}
	// Политика гидрации (cfapi.h CF_HYDRATION_POLICY). Modifier
	// StreamingAllowed описан в header для progressive-гидрации — при прочих
	// primary ставится ModifierNone (связки «не-progressive + streaming» в
	// header нет). ALWAYS_FULL (3): плейсхолдер обязан создаваться полностью
	// гидратированным — провайдерский CfCreatePlaceholders отвергается
	// фильтром с ERROR_CLOUD_FILE_INVALID_REQUEST (0x8007017C), проба
	// матрицы 27.11.
	hydration := c.Int("hydration-policy")
	if hydration < 0 || hydration > 3 {
		// Числовой диапазон ДО приведения к uint16 — усечение молча
		// пропустило бы значение (например, int64(65536) → uint16(0)).
		return fmt.Errorf("invalid --hydration-policy %d (supported: 0, 1, 2, 3)", hydration)
	}
	switch uint16(hydration) {
	case cfapi.HydrationPolicyPartial, cfapi.HydrationPolicyProgressive, cfapi.HydrationPolicyFull, cfapi.HydrationPolicyAlwaysFull:
	default:
		return fmt.Errorf("invalid --hydration-policy %d (supported: 0, 1, 2, 3)", hydration)
	}
	hydrationModifier := cfapi.HydrationPolicyModifierNone
	if uint16(hydration) == cfapi.HydrationPolicyProgressive {
		hydrationModifier = cfapi.HydrationPolicyModifierStreamingAllowed
	}
	if uint16(hydration) == cfapi.HydrationPolicyAlwaysFull {
		logger.Warnf("ALWAYS_FULL: CfCreatePlaceholders будет отвергнут фильтром (MS-дока)")
	}
	// Остальные политики прототипа (design.md D4): атрибутный in-sync-
	// трекинг выключен; гидрация и наполнение — из флагов выше.
	policies := cfapi.NewSyncPolicies(
		cfapi.CFHydrationPolicy{Primary: uint16(hydration), Modifier: hydrationModifier},
		cfapi.CFPopulationPolicy{Primary: uint16(population), Modifier: cfapi.PopulationPolicyModifierNone},
		cfapi.InSyncPolicyTrackNone,
		cfapi.HardlinkPolicyNone,
		uint32(management),
	)
	if err := cfapi.CfRegisterSyncRoot(root, registration, policies, cfapi.RegisterFlagNone); err != nil {
		// Повторная регистрация (спека «Повторная регистрация»): корень уже
		// зарегистрирован — обновляем описание без дублей записей.
		logger.Debugf("direct register of %s failed (%v), retrying with CF_REGISTER_FLAG_UPDATE", root, err)
		if err := cfapi.CfRegisterSyncRoot(root, registration, policies, cfapi.RegisterFlagUpdate); err != nil {
			return fmt.Errorf("CfRegisterSyncRoot(%s): %w", root, err)
		}
	}

	sid, err := currentUserSIDStr()
	if err != nil {
		return fmt.Errorf("current user SID: %w", err)
	}
	// Отказ записи shell-ключа не фатален (design.md D4): CfConnectSyncRoot
	// от ключа не зависит, монтирование важнее оверлеев. Register успешен,
	// если CfRegisterSyncRoot прошёл; WARN печатается в stdout и попадает
	// в журнал приложения (pkg/v3/mounts.go при вызовах Add/Connect).
	if err := writeSyncRootRegistry(root, sid, accountID, c.String("icon-resource")); err != nil {
		fmt.Printf("WARN shell registration: %v\n", err)
	}
	logger.Infof("sync root %s registered (account %s)", root, accountID)
	return nil
}

// cloudDriveUnregister — спека «Отмена регистрации»: CfUnregisterSyncRoot
// и удаление ключа реестра.
func cloudDriveUnregister(c *cli.Context) error {
	setup(c, 0)
	root := c.String("root")

	if err := cloudDriveUnregisterSyncRoot(root); err != nil {
		return err
	}
	logger.Infof("sync root %s unregistered", root)
	return nil
}

// cloudDriveUnregisterSyncRoot — общий хелпер снятия регистрации
// (fix-cfapi-followups A4): CfUnregisterSyncRoot и чистка ключей реестра
// Explorer, чей UserSyncRoots указывает на данный корень (задача 9.6:
// ключи других корней не трогаются — раньше сносилось дерево единственного
// ключа AgioDrive!<SID>!Agio целиком). Используется командой unregister и
// движком cleanup (уровень --unregister). Корень мог быть не
// зарегистрирован: отказ CfUnregisterSyncRoot — Warn, не ошибка; подходящих
// ключей реестра нет — чистить нечего.
func cloudDriveUnregisterSyncRoot(root string) error {
	if err := cfapi.CfUnregisterSyncRoot(root); err != nil {
		logger.Warnf("CfUnregisterSyncRoot(%s): %v; cleaning up registry key anyway", root, err)
	}
	sid, err := currentUserSIDStr()
	if err != nil {
		return fmt.Errorf("current user SID: %w", err)
	}
	if err := deleteSyncRootRegistry(root, sid); err != nil {
		return fmt.Errorf("cannot delete Explorer registry key: %w", err)
	}
	return nil
}

// cloudDriveCleanup — cleanup осиротевших плейсхолдеров (fix-cfapi-followups
// A4): движок pkg/cfprovider.RunCleanup — dry-run по умолчанию (отчёт без
// мутаций в stdout), --apply — revert плейсхолдеров, --apply --delete-files —
// + удаление подтверждённо-reverted и пустых reverted-каталогов, --apply
// --delete-files --unregister — + снятие регистрации и чистка реестра
// Explorer. Каталог состояния (--state-dir/--volume-name) исключается из
// обхода. Ненулевой код выхода — отказ предусловий или любая неудача apply.
func cloudDriveCleanup(c *cli.Context) error {
	setup(c, 0)
	root := c.String("root")
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	_, err := cfprovider.RunCleanup(cfprovider.NewCleanupDeps(cloudDriveUnregisterSyncRoot), cfprovider.CleanupOptions{
		Root:        root,
		Apply:       c.Bool("apply"),
		DeleteFiles: c.Bool("delete-files"),
		Unregister:  c.Bool("unregister"),
		StateDir:    stateDir,
		Out:         os.Stdout,
	})
	// Отчёт напечатан движком; ошибка уходит в CLI (ненулевой код выхода).
	return err
}

// cloudDriveStatus — спека «Первая регистрация»: зарегистрирован/не
// зарегистрирован (ключ реестра), путь корня, существование каталога.
func cloudDriveStatus(c *cli.Context) error {
	setup(c, 0)
	root := c.String("root")

	// `status <путь>` (задача 5.7, сценарии «Новый файл»/«Изменённый
	// плейсхолдер»): состояние записи sync root — плейсхолдер и in-sync.
	if arg := strings.TrimSpace(c.Args().Get(0)); arg != "" {
		return cloudDriveStatusPath(c, root, arg)
	}

	// Детект регистрации по пути среди ключей провайдера данного SID
	// (задача 9.6): раньше сверялся один фиксированный ключ
	// AgioDrive!<SID>!Agio — при маунтах с разными account-id статус чужого
	// корня был неверным. Матчится любой AgioDrive!<SID>!<accountId>, чей
	// UserSyncRoots\<SID> указывает на данный корень.
	registered := "no"
	var keyPaths []string
	if sid, err := currentUserSIDStr(); err == nil {
		matched, merr := syncRootKeysForRoot(root, sid)
		if merr != nil {
			logger.Warnf("enumerate Explorer sync root keys: %v", merr)
		}
		if len(matched) > 0 {
			registered = "yes"
			keyPaths = matched
		}
	}

	// Фактические политики зарегистрированного sync root — readback
	// CfGetSyncRootInfoByPath(CF_SYNC_ROOT_INFO_STANDARD): фильтр хранит то,
	// что записал register (матрица проб: сверка hydration/population после
	// перерегистрации). mgmt фильтр не отдаёт: класса POLICIES в CfAPI нет
	// (эталонный header, CF_SYNC_ROOT_INFO_CLASS: BASIC/STANDARD/PROVIDER) —
	// фактическое значение видно только поведением фильтра. Печатается в
	// общем порядке вывода ниже (после Registry).
	policiesLine := ""
	if registered == "yes" {
		var info cfapi.CFSyncRootStandardInfo
		buf := make([]byte, unsafe.Sizeof(info)+4<<10) // запас под SyncRootIdentity
		var returned uint32
		if err := cfapi.CfGetSyncRootInfoByPath(root, cfapi.SyncRootInfoStandard, buf, &returned); err == nil {
			si := (*cfapi.CFSyncRootStandardInfo)(unsafe.Pointer(&buf[0]))
			policiesLine = fmt.Sprintf("hydration=%d+%d population=%d inSync=0x%08x hardlink=0x%08x mgmt=n/a",
				si.HydrationPolicy.Primary, si.HydrationPolicy.Modifier, si.PopulationPolicy.Primary, si.InSyncPolicy, si.HardLinkPolicy)
		} else {
			policiesLine = fmt.Sprintf("unavailable (%v)", err)
		}
	}
	directory := "missing"
	if info, err := os.Stat(root); err == nil {
		if info.IsDir() {
			directory = "present"
		} else {
			directory = "not a directory"
		}
	}

	fmt.Printf("Sync root:  %s\n", root)
	fmt.Printf("Registered: %s\n", registered)
	for _, kp := range keyPaths {
		fmt.Printf("Registry:   HKCU\\%s\n", kp)
	}
	if policiesLine != "" {
		fmt.Printf("Policies:   %s\n", policiesLine)
	}
	fmt.Printf("Directory:  %s\n", directory)
	// Детектор AV-stall (change fix-cfapi-av-scan-stall): последняя строка
	// `status` без аргументов — счётчики детектора из файла состояния
	// av-stall.txt; каталог состояния разрешается как в cloudDriveStatusPath.
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	fmt.Printf("AV stall:   %s\n", cfprovider.AVScanStatusLine(stateDir))
	return nil
}

// cloudDriveStatusPath — `status <путь>` (задача 5.7, спека «Выгрузка новых
// и изменённых файлов»): CF_PLACEHOLDER_STATE локальной записи sync root
// (cfapi.PlaceholderStateByPath) — плейсхолдер и in-sync; путь в стиле
// индекса ("/a/b") и inode из журнала каталога состояния.
func cloudDriveStatusPath(c *cli.Context, root, arg string) error {
	path, err := cloudDriveResolveLocalPath(root, arg)
	if err != nil {
		return err
	}
	state, err := cfapi.PlaceholderStateByPath(path)
	if err != nil {
		return fmt.Errorf("placeholder state of %s: %w (the path must exist inside the sync root)", path, err)
	}
	// Путь в стиле индекса плейсхолдеров (журнал inode → путь, design.md D6).
	indexPath := "/"
	if rel, rerr := filepath.Rel(root, path); rerr == nil && rel != "." {
		indexPath = "/" + filepath.ToSlash(rel)
	}
	indexLine := "n/a (pass --state-dir or --volume-name to look up)"
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	if stateDir != "" {
		if _, err := os.Stat(cfprovider.IndexPathJournal(stateDir)); err == nil {
			if idx, ierr := cfprovider.NewIndex(stateDir); ierr == nil {
				if ino, ok := idx.LookupPath(indexPath); ok {
					indexLine = fmt.Sprintf("inode %d", ino)
				} else {
					indexLine = "not found"
				}
				_ = idx.Close()
			} else {
				indexLine = fmt.Sprintf("unavailable (%v)", ierr)
			}
		} else {
			indexLine = "no journal"
		}
	}
	var parts []string
	var hubLine string
	if state&cfapi.PlaceholderStatePlaceholder != 0 {
		parts = append(parts, "placeholder")
		if state&cfapi.PlaceholderStateInSync != 0 {
			parts = append(parts, "in-sync")
		} else {
			parts = append(parts, "modified (not in-sync)")
		}
		if state&cfapi.PlaceholderStatePartial != 0 {
			parts = append(parts, "partial")
		}
	} else {
		// state=0 НЕ означает «не плейсхолдер»: фильтр чистит спец-атрибуты
		// у полностью синхронизированных записей (живой ретест этапа 5).
		// Уточняем через CF_PLACEHOLDER_STANDARD_INFO (OnDiskDataSize) и
		// логическую длину: интерпретация ответа — общий хелпер pkg/cfapi
		// (fix-cfapi-followups A1, вывод команды не меняется). Ошибка
		// запроса (STANDARD требует плейсхолдер-хендл, plain-файл вне sync
		// root) — честная причина, ошибка глотается.
		if fi, ferr := os.Stat(path); ferr == nil {
			if info, ierr := cfapi.PlaceholderStandardInfoByPath(path, fi.IsDir()); ierr == nil {
				inSync, hydration := cfapi.StandardStateDescriptions(fi.Size(), info)
				parts = append(parts, "placeholder, "+hydration+" ("+inSync+")")
			} else if cfapi.IsNotAPlaceholder(ierr) {
				// Локальная запись без плейсхолдера (plain-файл пользователя,
				// change fix-cfapi-write-meta-create, design.md §6): State
				// plain; строка `Hub:` — решение скана по правилу «Скан не
				// выгружает plain-файл с именем в hub» (без META-URL —
				// not checked).
				parts = append(parts, "plain")
				hubLine = cloudDrivePlainHubLine(c, indexPath, fi)
			} else {
				// Ошибка запроса не глотается молча (задача 5.8): у
				// плейсхолдера запрос STANDARD обязан проходить — честная
				// причина (sharing/права/исчезновение файла) вместо
				// вводящего в заблуждение «not a placeholder».
				parts = append(parts, "placeholder state query failed ("+ierr.Error()+")")
			}
		} else {
			parts = append(parts, "not a placeholder")
		}
	}
	if state&cfapi.PlaceholderStateSyncRoot != 0 {
		parts = append(parts, "sync-root")
	}
	fmt.Printf("Path:       %s\n", path)
	fmt.Printf("Index path: %s\n", indexPath)
	fmt.Printf("Index:      %s\n", indexLine)
	fmt.Printf("State:      %s (0x%08x)\n", strings.Join(parts, ", "), state)
	// Хвост вывода (Broken + Hub) — чистый форматтер (финальное интеграционное
	// ревью: тесты стыков, мутанты хвоста status).
	for _, line := range cloudDriveStatusTail(cfprovider.BrokenStatusLine(stateDir, indexPath), hubLine) {
		fmt.Printf("%s\n", line)
	}
	return nil
}

// cloudDriveStatusTail — хвост вывода `status <путь>`: строка Broken
// (change fix-cfapi-fetch-fail-fast, design.md D11 — состояние метки «битый»
// записи из журнала broken.journal) и строка Hub (plain-файл sync root,
// change fix-cfapi-write-meta-create design.md §6 — пустая строка Hub не
// печатается). Чистая функция — таблица грамматики тестируется напрямую.
func cloudDriveStatusTail(brokenLine, hubLine string) []string {
	tail := []string{fmt.Sprintf("Broken:     %s", brokenLine)}
	if hubLine != "" {
		tail = append(tail, fmt.Sprintf("Hub:        %s", hubLine))
	}
	return tail
}

// cloudDrivePlainHubLine — строка `Hub:` для plain-файла sync root (change
// fix-cfapi-write-meta-create, design.md §6): второй аргумент META-URL не
// задан — сравнение с hub не выполнялось (команда остаётся чисто
// локальной); задан — data path собирается одной попыткой (как ls/hash,
// withCloudDriveStack), листинг родительского каталога записи, поиск имени
// без учёта регистра и решение cfprovider.PlainHubStatus (compareVersion —
// только описание соотношения версий).
func cloudDrivePlainHubLine(c *cli.Context, indexPath string, fi os.FileInfo) string {
	size, mtime := fi.Size(), fi.ModTime()
	metaURI := c.Args().Get(1)
	if metaURI == "" {
		return "not checked (pass META-URL as the second argument to compare the name with the hub)"
	}
	stack, err := buildCloudDriveStack(metaURI, stsNodeOptionsFrom(c), c.String("subdir"), cliStackOptions())
	if err != nil {
		return cfprovider.PlainHubStatus(size, mtime, fi.IsDir(), false, cfprovider.BackendEntry{}, err)
	}
	defer stack.Close()
	entries, err := cfprovider.NewBackendFS(stack.fsys).List(context.Background(), path.Dir(indexPath))
	if err != nil {
		return cfprovider.PlainHubStatus(size, mtime, fi.IsDir(), false, cfprovider.BackendEntry{}, err)
	}
	name := path.Base(indexPath)
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return cfprovider.PlainHubStatus(size, mtime, fi.IsDir(), true, e, nil)
		}
	}
	return cfprovider.PlainHubStatus(size, mtime, fi.IsDir(), false, cfprovider.BackendEntry{}, nil)
}

// cloudDriveRepairOps — реальные RepairOps для CLI (change
// add-clouddrive-repair, design.md): атрибуты и размер цели — os.Lstat
// (Sys() как *syscall.Win32FileAttributeData, как в osStore.StateOf;
// FILE_READ_ATTRIBUTES проходит на деградировавшем файле — спайк 16.12);
// identity — индекс движка в каталоге состояния (тот же lookup, что
// `status PATH`: IndexPathJournal + NewIndex + Index.LookupPath, путь в
// стиле индекса "/a/b"); преобразование/постусловие/pin — cfapi ByPath-
// обёртки (CfSetPinState/CfConvertToPlaceholder допустимы из любого
// процесса с доступом к записи — изоляция design.md D3 ограничивает только
// пул воркеров провайдера).
type cloudDriveRepairOps struct {
	root     string
	stateDir string
}

// Lstat — атрибуты/размер/тип цели БЕЗ открытия файла: GetFileAttributesEx
// возвращает on-disk представление каталога. os.Lstat здесь НЕ годится: он
// открывает хендл, и cldflt виртуализирует флаги на открытом представлении —
// живьём (16.12) здоровый плейсхолдер каталог видит 0x500420
// (RECALL|UNPINNED|REPARSE_POINT), а os.Lstat — 0x100020 (REPARSE_POINT и
// RECALL стрипованы), классификация бы сломалась.
func (o cloudDriveRepairOps) Lstat(path string) (uint32, int64, bool, error) {
	var fd windows.Win32FileAttributeData
	if err := windows.GetFileAttributesEx(windows.StringToUTF16Ptr(path),
		windows.GetFileExInfoStandard, (*byte)(unsafe.Pointer(&fd))); err != nil {
		return 0, 0, false, err
	}
	attrs := fd.FileAttributes
	return attrs,
		int64(fd.FileSizeHigh)<<32 | int64(fd.FileSizeLow),
		attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		nil
}

// Lookup — inode записи по пути в стиле индекса; ожидаемый размер — «не
// задан» (-1): журнал индекса движка (placeholders.journal) хранит только
// пары inode→путь, размера в индексе нет — размерные проверки
// size_mismatch/verify в production не выполняются (контракт RepairOps
// полон, покрытие — repair_test.go; отклонение от design.md «ожидаемый
// размер — из индекса» зафиксировано в отчёте change'а).
func (o cloudDriveRepairOps) Lookup(path string) (uint64, int64, error) {
	if o.stateDir == "" {
		return 0, 0, errors.New("state directory is not set (pass --state-dir or --volume-name); identity source unavailable")
	}
	journal := cfprovider.IndexPathJournal(o.stateDir)
	if _, err := os.Stat(journal); err != nil {
		return 0, 0, fmt.Errorf("index journal %s: %w", journal, err)
	}
	idx, err := cfprovider.NewIndex(o.stateDir)
	if err != nil {
		return 0, 0, fmt.Errorf("open index %s: %w", o.stateDir, err)
	}
	defer func() {
		_ = idx.Close()
	}()
	// Путь в стиле индекса плейсхолдеров ("/a/b"), как в cloudDriveStatusPath.
	indexPath := "/"
	if rel, rerr := filepath.Rel(o.root, path); rerr == nil && rel != "." {
		indexPath = "/" + filepath.ToSlash(rel)
	}
	ino, ok := idx.LookupPath(indexPath)
	if !ok {
		return 0, 0, fmt.Errorf("no index record for %s", indexPath)
	}
	return ino, -1, nil
}

// Convert — CfConvertToPlaceholder по пути (isDir=false: каталоги
// отклонены классификацией).
func (o cloudDriveRepairOps) Convert(path string, identity []byte, flags uint32) error {
	return cfapi.ConvertToPlaceholderByPath(path, false, identity, flags)
}

// State — CF_PLACEHOLDER_STATE, OnDiskDataSize и логический размер
// (os.Lstat — метаданные фильтра, тот же источник, что osStore.PlaceholderFacts).
func (o cloudDriveRepairOps) State(path string) (uint32, int64, int64, error) {
	state, err := cfapi.PlaceholderStateByPath(path)
	if err != nil {
		return 0, 0, 0, err
	}
	info, err := cfapi.PlaceholderStandardInfoByPath(path, false)
	if err != nil {
		return 0, 0, 0, err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, 0, err
	}
	return state, info.OnDiskDataSize, fi.Size(), nil
}

// Pin — CfSetPinState(PINNED) по пути (только отремонтированный файл,
// без рекурсии).
func (o cloudDriveRepairOps) Pin(path string) error {
	return cfapi.SetPinStateByPath(path, cfapi.PinStatePinned, cfapi.SetPinFlagNone)
}

// cloudDriveRepair — подкоманда `repair PATH [--pin]` (change
// add-clouddrive-repair): ремонт ОДНОГО деградировавшего файла под sync
// root. Контракт апп↔движок — короткоживущий дочерний процесс: stdout —
// ровно одна итоговая строка `[progress] repair: …` (path — последний
// токен, остаток строки, включая пробелы; печатается аргумент PATH
// посимвольно), диагностика — stderr; коды выхода: ok/skipped — 0,
// error — 1. Watchdog всего пути изменения (RepairWatchdogTimeout): Repair
// выполняется в горутине с context.WithTimeout; по истечении срока —
// строка error code=open_timeout и os.Exit(1) немедленно (выход из
// процесса прерывает застрявший в фильтре системный вызов — спайк 16.12;
// funcs горутины убить нельзя, выход процесса намеренный, консьюмер-апп
// дополнительно убивает child через 60 c). Регистрация sync root не
// затрагивается; кроме цели не изменяется ничего.
func cloudDriveRepair(c *cli.Context) error {
	// Ровно один PATH (спека «repair принимает ровно один путь»): usage и
	// ненулевой код до любых обращений к файловой системе.
	setup(c, 1)
	root := c.String("root")
	arg := c.Args().Get(0)
	// PATH — локальный путь файла под корнем (апп передаёт абсолютный путь
	// под RootPath; относительный — от --root, как у pin). Вне корня НЕ
	// отказ здесь: итоговую классификацию outside_root делает Repair.
	path := arg
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	// Каталог состояния: индекс движка — источник identity (inode);
	// как в cloudDriveStatusPath, --volume-name задаёт дефолт.
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	ops := cloudDriveRepairOps{root: root, stateDir: stateDir}
	req := cfprovider.RepairRequest{Path: path, Root: root, Pin: c.Bool("pin")}

	// Watchdog: Repair — чистая логика с ctx; exit — только здесь.
	ctx, cancel := context.WithTimeout(context.Background(), cfprovider.RepairWatchdogTimeout)
	defer cancel()
	done := make(chan cfprovider.RepairResult, 1)
	go func() {
		done <- cfprovider.Repair(ctx, ops, req)
	}()
	var res cfprovider.RepairResult
	select {
	case res = <-done:
	default:
		select {
		case res = <-done:
		case <-ctx.Done():
			// Результат мог успеть в самый момент истечения срока —
			// не теряем его, иначе ок ложный open_timeout.
			select {
			case res = <-done:
			default:
				res = cfprovider.RepairResult{Verb: "error", Code: "open_timeout"}
			}
		}
	}
	fmt.Println(res.Line(arg))
	if res.Verb == "ok" || res.Verb == "skipped" {
		return nil
	}
	return cli.Exit("", 1)
}

// cloudDriveHydrateOps — реальные HydrateOps подкоманды `clouddrive hydrate`
// (change add-fetch-worker-release-antihang, design.md D10, задача 6.4):
// атрибуты/размер цели — GetFileAttributesEx БЕЗ открытия файла (тот же
// источник, что cloudDriveRepairOps.Lstat: os.Lstat на плейсхолдере
// открывает хендл и блокируется на локе фильтра); OnDiskDataSize —
// STANDARD-запрос (не плейсхолдер — ошибка, классификация даёт skip
// not_placeholder); файл — cfapi.OpenHydrateHandle из ЭТОГО CLI-процесса:
// один защищённый хендл на всю гидратацию файла (изоляция пула гидратации:
// вне воркеров serve; change fix-cfapi-cancel-key-aliasing).
type cloudDriveHydrateOps struct{}

// Lstat — атрибуты/размер/тип записи БЕЗ открытия файла (GetFileAttributesEx;
// комментарий cloudDriveRepairOps.Lstat — почему не os.Lstat).
func (o cloudDriveHydrateOps) Lstat(path string) (uint32, int64, bool, error) {
	var fd windows.Win32FileAttributeData
	if err := windows.GetFileAttributesEx(windows.StringToUTF16Ptr(path),
		windows.GetFileExInfoStandard, (*byte)(unsafe.Pointer(&fd))); err != nil {
		return 0, 0, false, err
	}
	attrs := fd.FileAttributes
	return attrs,
		int64(fd.FileSizeHigh)<<32 | int64(fd.FileSizeLow),
		attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		nil
}

// OnDisk — OnDiskDataSize плейсхолдера (STANDARD-запрос). Определённое «не
// плейсхолдер» (cfapi.IsNotAPlaceholder, ERROR_NOT_A_CLOUD_FILE) —
// сентинел cfprovider.ErrNotAPlaceholder (RunHydrate даёт skip
// not_placeholder); прочие ошибки (доступ/сбой) — как есть (RunHydrate
// даёт state=failed и код 1 — ревью MINOR 8, без маскировки).
func (o cloudDriveHydrateOps) OnDisk(path string) (int64, error) {
	info, err := cfapi.PlaceholderStandardInfoByPath(path, false)
	if err != nil {
		if cfapi.IsNotAPlaceholder(err) {
			return 0, cfprovider.ErrNotAPlaceholder
		}
		return 0, err
	}
	return int64(info.OnDiskDataSize), nil
}

// Open — открыть файл одним защищённым хендлом для гидратации всех его
// диапазонов (cfapi.OpenHydrateHandle; без serve — CLI-процесс). При ошибке
// возвращается именно nil-интерфейс (typed-nil (*HydrateHandle) в
// HydrateFile был бы != nil).
func (o cloudDriveHydrateOps) Open(path string) (cfprovider.HydrateFile, error) {
	h, err := cfapi.OpenHydrateHandle(path)
	if err != nil {
		return nil, err
	}
	return h, nil
}

// cloudDriveHydrate — подкоманда `hydrate PATH [--recursive]` (change
// add-fetch-worker-release-antihang, design.md D10, задача 6.4): пакетная
// гидрация файла или поддерева диапазонами по 8 МиБ с маркерами прогресса
// `[progress] hydrate-tree:` в stdout (грамматика — контракт приложения,
// change аппа add-recursive-pin-hydrate-dehydrate). Образец —
// cloudDriveRepair: setup(c, 1) (usage и ненулевой код при ином числе
// аргументов — до любых обращений к файловой системе), путь относительно
// --root (как у pin), классификация/границы/маркеры/предел отсутствия
// прогресса — в cfprovider.RunHydrate; код выхода RunHydrate — код
// выхода команды (0 — все файлы ok/skipped). CfHydratePlaceholder
// выполняется из этого CLI-процесса — вне пула воркеров serve.
func cloudDriveHydrate(c *cli.Context) error {
	// Ровно один PATH (спека «hydrate принимает ровно один путь»).
	setup(c, 1)
	root := c.String("root")
	arg := c.Args().Get(0)
	// PATH — файл или каталог под корнем (апп передаёт абсолютный путь под
	// RootPath; относительный — от --root, как у pin). Вне корня НЕ отказ
	// здесь: итоговую классификацию outside_root делает RunHydrate
	// (маркер error code=outside_root — контракт приложения).
	path := arg
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	ops := cloudDriveHydrateOps{}
	opt := cfprovider.HydrateOptions{
		Path:      path,
		Root:      root,
		Recursive: c.Bool("recursive"),
		Out:       os.Stdout,
	}
	code := cfprovider.RunHydrate(context.Background(), ops, opt)
	if code != 0 {
		return cli.Exit("", code)
	}
	return nil
}

// cloudDriveBroken — подкоманда broken (change fix-cfapi-fetch-fail-fast,
// design.md D11): отчёт меток «битый» без изменения состояния; --clear снимает
// метки надгробиями (подахватывается работающим serve через SyncIfDue).
// Логика — в pkg/cfprovider (RunBrokenReport/RunBrokenClear/BrokenStatusLine),
// здесь — тонкая обвязка по образцу status/repair/hydrate.
func cloudDriveBroken(c *cli.Context) error {
	// Не более одного PATH (capability clouddrive-broken): usage и ненулевой
	// код, без обращений к файловой системе (собственная проверка вместо
	// setup0 — чтобы действие было тестируемо без os.Exit).
	if c.Args().Len() > 1 {
		fmt.Printf("ERROR: This command accept at most 1 arguments but got %+v\n", c.Args().Slice())
		fmt.Printf("USAGE:\n   juicefs %s [command options] %s\n", c.Command.Name, c.Command.ArgsUsage)
		return cli.Exit("", 1)
	}
	setup0(c, 0, 1)
	root := c.String("root")
	arg := c.Args().Get(0)
	// Каталог состояния: журнал меток — как у status/repair, --volume-name
	// задаёт дефолт.
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	indexPath := ""
	if arg != "" {
		// PATH — локальный путь файла под корнем (относительный — от --root).
		// Вне корня — error code=outside_root и ненулевой код.
		path, err := cloudDriveResolveLocalPath(root, arg)
		if err != nil {
			fmt.Printf("error code=outside_root path=%s\n", arg)
			return cli.Exit("", 1)
		}
		// Fs-путь — в стиле индекса плейсхолдеров, как в cloudDriveStatusPath.
		indexPath = "/"
		if rel, rerr := filepath.Rel(root, path); rerr == nil && rel != "." {
			indexPath = "/" + filepath.ToSlash(rel)
		}
	}
	// Подсчёт меток — через реестр только на чтение (отсутствующий журнал
	// означает ноль меток, файл не создаётся).
	lreg, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		fmt.Printf("error code=state_dir\n")
		return cli.Exit("", 1)
	}
	marks := lreg.Len() // Close — после последнего использования lreg (отчёт ниже)
	if c.Bool("clear") {
		// Снятие (design D11): при нуле меток — итог marks=0 без открытия
		// журнала на append; надгробия дописываются реестром на append.
		if marks == 0 {
			if indexPath == "" {
				fmt.Printf("cleared all marks=0\n")
			} else {
				fmt.Printf("cleared path=%s marks=0\n", indexPath)
			}
			return nil
		}
		reg, err := cfprovider.NewBrokenRegistry(stateDir)
		if err != nil {
			fmt.Printf("error code=state_dir\n")
			return cli.Exit("", 1)
		}
		defer func() {
			if cerr := reg.Close(); cerr != nil {
				logger.Warnf("close broken registry: %v", cerr)
			}
		}()
		code, err := cfprovider.RunBrokenClear(reg, indexPath, os.Stdout)
		if err != nil {
			fmt.Printf("error code=state_dir\n")
			return cli.Exit("", 1)
		}
		if code != 0 {
			return cli.Exit("", code)
		}
		return nil
	}
	// Отчёт — только чтение.
	code, err := cfprovider.RunBrokenReport(lreg, indexPath, os.Stdout)
	if cerr := lreg.Close(); cerr != nil {
		logger.Warnf("close broken registry: %v", cerr)
	}
	if err != nil {
		fmt.Printf("error code=state_dir\n")
		return cli.Exit("", 1)
	}
	if code != 0 {
		return cli.Exit("", code)
	}
	return nil
}

// errInconsistentRepairFailed — маркер: RepairInconsistent напечатал строку
// error (код выхода команды 1, образец — errDehydrateRunFinished).
var errInconsistentRepairFailed = errors.New("repair-inconsistent finished with error")

// errDehydrateRunFinished — маркер: RunDehydrate завершил прогон и напечатал
// свои строки (включая итог); код выхода зафиксирован. Отличает нормальный
// ненулевой исход прогона от отказа сборки стека (hub_unavailable).
var errDehydrateRunFinished = errors.New("dehydrate run finished")

// cloudDriveDehydrateOps — реальные DehydrateOps подкоманды `clouddrive
// dehydrate` (change add-cfapi-dehydrate-primitive, design.md Integration
// Points): атрибуты/размер/mtime — GetFileAttributesEx БЕЗ открытия файла
// (тот же источник, что cloudDriveRepairOps.Lstat; FILE_READ_ATTRIBUTES
// проходит и на деградировавшей записи); STANDARD-запросы —
// cfapi.StandardInfoOfPath (определённое «не плейсхолдер» — (nil,false,nil));
// индекс и журнал операций движка — read-only (OpenIndexReadOnly /
// LoadPendingOpPaths, инвариант I5); листинг backend — тот же стек, что
// ls/hash (NewBackendFS); гейт — cfapi.OpenDehydrateGate
// (EXCLUSIVE|WRITE_ACCESS, design.md D2), путь цели передаётся гейту —
// Snapshot читает состояние отдельным запросным хендлом по пути под oplock
// гейта (change fix-cfapi-dehydrate-lazy-open, design.md D1: на хендле
// гейта — только мутации и закрытие); конвертация деградировавших —
// ConvertToPlaceholderByPath (как Repair, design.md D7).
type cloudDriveDehydrateOps struct {
	root    string
	idx     *cfprovider.Index          // OpenIndexReadOnly — только чтение
	pending map[string]bool            // LoadPendingOpPaths — только чтение
	backend *cfprovider.BackendFS      // cfprovider.NewBackendFS(stack.fsys)
	broken  *cfprovider.BrokenRegistry // LoadBrokenRegistry — только чтение (стык fix-cfapi-fetch-fail-fast, D13)
}

// Blocked — стык dehydrateBlocker: помеченная цель не дегидрируется
// (cloud-слайсы отсутствуют, локальная копия может быть единственной).
// Перед проверкой реестр подчитывает прирост журнала (SyncIfDue): метки и
// снятия, сделанные живым serve по ходу прогона, видны блокеру; липкая
// ошибка чтения держит fail-closed между due-вызовами. Ошибка чтения журнала
// блокирует цель: состояние цели не доказано, ни одна мутация недопустима
// (Debug с путём цели — Warn об эпизоде ошибки пишет сам реестр, один раз).
//
// Сверка по inode (время жизни метки, финальное интеграционное ревью D13):
// метка по пути с ИНЫМ inode, чем у текущей записи индекса (файл удалён и
// создан заново — LookupPath реестра возвращает inode метки,
// o.idx.LookupPath — текущий), устарела — цель НЕ блокируется; serve снимет
// метку prune'ом после удаления/следующей метки. Индекс nil или записи нет —
// прежнее поведение (метка пути блокирует: устаревание не доказано).
func (o cloudDriveDehydrateOps) Blocked(fsPath string) (reason string, blocked bool) {
	if o.broken != nil { // SyncIfDue на nil-реестре не вызывается (метод разыменовал бы приёмник)
		if err := o.broken.SyncIfDue(); err != nil {
			logger.Debugf("sync broken registry before dehydrate %s: %v", fsPath, err)
			return cfprovider.DehydrateCodePlaceholderBroken, true
		}
	}
	reason, blocked = o.broken.Blocked(fsPath) // метод nil-безопасен: ops без реестра — не blocked
	if !blocked || o.idx == nil {
		return reason, blocked
	}
	mark, ok := o.broken.LookupPath(fsPath)
	if !ok {
		return reason, blocked
	}
	if cur, ok := o.idx.LookupPath(fsPath); ok && cur != mark.Ino {
		logger.Debugf("dehydrate %s: broken mark is inode %d, index holds %d; stale mark does not block", fsPath, mark.Ino, cur)
		return "", false
	}
	return reason, blocked
}

// Lstat — атрибуты/размер/mtime/тип записи БЕЗ открытия файла
// (GetFileAttributesEx; комментарий cloudDriveRepairOps.Lstat — почему не
// os.Lstat; mtime — из LastWriteTime для строгого сравнения с backend).
func (o cloudDriveDehydrateOps) Lstat(path string) (uint32, int64, time.Time, bool, error) {
	var fd windows.Win32FileAttributeData
	if err := windows.GetFileAttributesEx(windows.StringToUTF16Ptr(path),
		windows.GetFileExInfoStandard, (*byte)(unsafe.Pointer(&fd))); err != nil {
		return 0, 0, time.Time{}, false, err
	}
	attrs := fd.FileAttributes
	return attrs,
		int64(fd.FileSizeHigh)<<32 | int64(fd.FileSizeLow),
		time.Unix(0, fd.LastWriteTime.Nanoseconds()),
		attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		nil
}

// StandardInfo — CF_PLACEHOLDER_STANDARD_INFO по пути с определённым
// ответом «не плейсхолдер» (cfapi.StandardInfoOfPath).
func (o cloudDriveDehydrateOps) StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	return cfapi.StandardInfoOfPath(path)
}

// LookupIndex — inode и канонический путь (стиль fs) записи индекса (тот же
// lookup, что `status PATH` и cloudDriveRepairOps.Lookup; пересчёт пути —
// общий cfprovider.DehydrateFsPath); ok == false — записи нет, err — индекс
// недоступен.
func (o cloudDriveDehydrateOps) LookupIndex(path string) (uint64, string, bool, error) {
	if o.idx == nil {
		return 0, "", false, errors.New("state directory is not set (pass --state-dir or --volume-name); identity source unavailable")
	}
	indexPath := cfprovider.DehydrateFsPath(o.root, path)
	ino, ok := o.idx.LookupPath(indexPath)
	if !ok {
		return 0, "", false, nil
	}
	fsPath, ok := o.idx.Path(ino)
	if !ok {
		return 0, "", false, nil
	}
	return ino, fsPath, true, nil
}

// HasPendingOp — ожидающая операция по пути в журнале (in-memory карта из
// LoadPendingOpPaths; файловых операций не порождает).
func (o cloudDriveDehydrateOps) HasPendingOp(fsPath string) bool {
	_, ok := o.pending[strings.ToLower(fsPath)]
	return ok
}

// BackendList — листинг каталога backend (тот же стек, что ls/hash).
func (o cloudDriveDehydrateOps) BackendList(ctx context.Context, dir string) ([]cfprovider.BackendEntry, error) {
	return o.backend.List(ctx, dir)
}

// OpenGate — эксклюзивный oplock-хендл цели (cfapi.OpenDehydrateGate,
// EXCLUSIVE|WRITE_ACCESS — design.md D2); путь цели сохраняется в гейте —
// Snapshot читает состояние запросным хендлом по пути (design.md D1).
func (o cloudDriveDehydrateOps) OpenGate(path string) (cfprovider.DehydrateGate, error) {
	h, err := cfapi.OpenDehydrateGate(path)
	if err != nil {
		return nil, err
	}
	return &cloudDriveDehydrateGate{h: h, path: path}, nil
}

// Convert — CfConvertToPlaceholder по пути (isDir=false: каталоги отклонены
// классификацией; как cloudDriveRepairOps.Convert).
func (o cloudDriveDehydrateOps) Convert(path string, identity []byte, flags uint32) error {
	return cfapi.ConvertToPlaceholderByPath(path, false, identity, flags)
}

// cloudDriveCfCloseHandle — закрытие защищённого хендла гейта (точка
// подмены в тестах, образец — placeholderQueryCreateFile в pkg/cfapi:
// тесты фиксируют ровно один вызов CfCloseHandle; в проде переменная не
// переопределяется, поведение совпадает с прямым cfapi.CfCloseHandle).
// Результата у закрытия нет — CfCloseHandle объявлен STDAPI_(VOID)
// (change fix-cfapi-cancel-key-aliasing, design.md D12).
var cloudDriveCfCloseHandle = cfapi.CfCloseHandle // func(syscall.Handle)

// cloudDriveDehydrateGate — DehydrateGate над хендлом cfapi.OpenDehydrateGate
// (design.md D1/D2 change fix-cfapi-dehydrate-lazy-open): хендл гейта —
// только для SetUnpinned, UpdateDehydrate и закрытия CfCloseHandle
// (ProtectedHandle — kernel CloseHandle к нему неприменим: ERROR_INVALID_
// HANDLE, факт F25 change fix-cfapi-av-scan-stall);
// состояние цели Snapshot читает отдельным запросным хендлом по path, пока
// держится oplock гейта (защита от гонки — эксклюзивный oplock, не хендл).
type cloudDriveDehydrateGate struct {
	h    syscall.Handle
	path string
}

// Snapshot — STANDARD-запрос состояния цели запросным хендлом по пути
// (режим placeholderQueryOpenMode — FILE_READ_ATTRIBUTES, полный совместный
// доступ, без data-доступа и гидрационной семантики). «Не плейсхолдер»
// приходит ошибкой ERROR_NOT_A_CLOUD_FILE — примитив отказывает unknown.
func (g *cloudDriveDehydrateGate) Snapshot() (*cfapi.CFPlaceholderStandardInfo, error) {
	return cfapi.PlaceholderStandardInfoByPath(g.path, false)
}

// SetUnpinned — CfSetPinState(UNPINNED) на хендле гейта (без рекурсии —
// только цель).
func (g *cloudDriveDehydrateGate) SetUnpinned() error {
	return cfapi.CfSetPinState(g.h, cfapi.PinStateUnpinned, cfapi.SetPinFlagNone, 0)
}

// UpdateDehydrate — CfUpdatePlaceholder с флагами DEHYDRATE|MARK_IN_SYNC
// (design.md D3: единственная комбинация, доказанная на стенде из чужого
// процесса; MARK_IN_SYNC не «присваивает» синхронность — гейты уже доказали).
func (g *cloudDriveDehydrateGate) UpdateDehydrate() error {
	return cfapi.UpdatePlaceholderDehydrate(g.h, cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync)
}

// Close — закрыть хендл гейта CfCloseHandle ровно один раз (windows.
// CloseHandle к значению CfOpenFileWithOplock не применяется — спека
// «Закрытие без результата» change fix-cfapi-cancel-key-aliasing): у
// закрытия нет результата, исход цели определён операцией, а не закрытием;
// повторный вызов — no-op.
func (g *cloudDriveDehydrateGate) Close() {
	if g.h == 0 {
		return
	}
	cloudDriveCfCloseHandle(g.h)
	g.h = 0
}

// cloudDriveDehydrate — подкоманда `dehydrate META-URL PATH [--recursive]`
// (change add-cfapi-dehydrate-primitive, design.md D8): пакетная дегидратация
// файла или поддерева sync root с маркерами `[progress] dehydrate-tree:` в
// stdout (грамматика — контракт приложения). Образец — cloudDriveHydrate/
// cloudDriveRepair: setup(c, 2) (usage и ненулевой код при ином числе
// аргументов — до любых обращений к файловой системе), PATH относительно
// --root. Состояние движка — read-only (индекс + журнал операций); стек
// hub — как у ls/hash, ОДНА попытка до первой мутации (fail-closed):
// недоступный hub — error code=hub_unavailable, причина в stderr, ни одна
// цель не мутируется. Код выхода RunDehydrate — код выхода команды.
func cloudDriveDehydrate(c *cli.Context) error {
	// Ровно два аргумента: META-URL и PATH (спека «принимает META-URL и
	// ровно один путь и ограничен корнем»).
	setup(c, 2)
	root := c.String("root")
	arg := c.Args().Get(1)
	// PATH — файл или каталог под корнем (апп передаёт абсолютный путь под
	// RootPath; относительный — от --root, как у pin/hydrate). Вне корня НЕ
	// отказ здесь: итоговую классификацию outside_root делает RunDehydrate
	// (маркер error code=outside_root — контракт приложения).
	path := arg
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	// Каталог состояния: индекс и журнал операций движка — источники
	// read-only (инвариант I5); --volume-name задаёт дефолт, как у serve.
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	if stateDir == "" {
		fmt.Println(cfprovider.DehydrateFatal("no_state_dir", path))
		return cli.Exit("", 1)
	}
	idx, err := cfprovider.OpenIndexReadOnly(stateDir)
	if err != nil {
		logger.Warnf("open index %s read-only: %v", stateDir, err)
		fmt.Println(cfprovider.DehydrateFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	defer func() {
		_ = idx.Close()
	}()
	// Реестр битых плейсхолдеров (change fix-cfapi-fetch-fail-fast, D13):
	// только чтение; ошибка чтения — fail-closed (состояние целей не
	// доказано — ни одна цель не мутируется).
	broken, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		logger.Warnf("load broken registry %s read-only: %v", stateDir, err)
		fmt.Println(cfprovider.DehydrateFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	defer func() {
		if cerr := broken.Close(); cerr != nil {
			logger.Warnf("close broken registry: %v", cerr)
		}
	}()
	pending, err := cfprovider.LoadPendingOpPaths(stateDir)
	if err != nil {
		logger.Warnf("load pending ops from %s: %v", stateDir, err)
		fmt.Println(cfprovider.DehydrateFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	// Стек как у ls/hash (design.md D8): одна попытка, до первой мутации.
	var exitCode int
	stackErr := withCloudDriveStack(c, func(stack *cloudDriveStack) error {
		ops := cloudDriveDehydrateOps{root: root, idx: idx, pending: pending, backend: cfprovider.NewBackendFS(stack.fsys), broken: broken}
		opt := cfprovider.DehydrateOptions{
			Path:      path,
			Root:      root,
			Recursive: c.Bool("recursive"),
			Out:       os.Stdout,
		}
		exitCode = cfprovider.RunDehydrate(context.Background(), ops, opt)
		if exitCode != 0 {
			return errDehydrateRunFinished
		}
		return nil
	})
	if stackErr != nil {
		if errors.Is(stackErr, errDehydrateRunFinished) {
			// Прогон завершён, строки исходов напечатаны: код — по числу
			// неудач (спека «dehydrate завершается с кодом по числу неудач»).
			return cli.Exit("", exitCode)
		}
		// hub недоступен (design.md D8): причина — в stderr, ни одна цель
		// не мутируется.
		fmt.Fprintln(os.Stderr, stackErr)
		fmt.Println(cfprovider.DehydrateFatal("hub_unavailable", path))
		return cli.Exit("", 1)
	}
	return nil
}

// cloudDriveInconsistentOps — реальные InconsistentOps подкоманды
// `repair-inconsistent` (change fix-cfapi-av-scan-stall, задача 7.3):
// атрибуты цели — GetFileAttributesEx БЕЗ открытия файла (тот же источник,
// что cloudDriveHydrateOps.Lstat); STANDARD-запрос, индекс и журнал
// операций, листинг backend и блокер битых плейсхолдеров — общая
// cloudDriveDehydrateOps (read-only состояние движка, инвариант I5);
// выделение — cfapi.FileAllocationSize; файл для гидратации —
// cfapi.OpenHydrateHandle из ЭТОГО CLI-процесса (один защищённый хендл на
// всю гидратацию файла, вне пула воркеров serve; change
// fix-cfapi-cancel-key-aliasing); SHA-256 backend —
// cloudDriveBackendSHA256 (вынос тела `clouddrive hash`), SHA-256 локальной
// гидратированной записи — потоковое чтение файла; дегидратация — примитив
// cfprovider.Dehydrate над той же cloudDriveDehydrateOps (блокер меток
// «битый» действует и здесь).
type cloudDriveInconsistentOps struct {
	cloudDriveDehydrateOps
	fsys *fs.FileSystem // SHA-256 backend
}

// AllocSize — размер выделения записи (FILE_STANDARD_INFO; класс «зомби»).
func (o cloudDriveInconsistentOps) AllocSize(path string) (int64, error) {
	return cfapi.FileAllocationSize(path)
}

// Lstat — атрибуты/размер/тип записи БЕЗ открытия файла (сигнатура
// InconsistentOps — без mtime, в отличие от cloudDriveDehydrateOps.Lstat).
func (o cloudDriveInconsistentOps) Lstat(path string) (uint32, int64, bool, error) {
	var fd windows.Win32FileAttributeData
	if err := windows.GetFileAttributesEx(windows.StringToUTF16Ptr(path),
		windows.GetFileExInfoStandard, (*byte)(unsafe.Pointer(&fd))); err != nil {
		return 0, 0, false, err
	}
	attrs := fd.FileAttributes
	return attrs,
		int64(fd.FileSizeHigh)<<32 | int64(fd.FileSizeLow),
		attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0,
		nil
}

// HydrateOpen — открыть файл одним защищённым хендлом для гидратации всех
// его диапазонов из этого CLI-процесса (изоляция пула гидратации, как у
// `clouddrive hydrate`); при ошибке — nil-интерфейс (не typed-nil).
func (o cloudDriveInconsistentOps) HydrateOpen(path string) (cfprovider.HydrateFile, error) {
	h, err := cfapi.OpenHydrateHandle(path)
	if err != nil {
		return nil, err
	}
	return h, nil
}

// BackendSHA256 — SHA-256 содержимого файла backend (`clouddrive hash`).
func (o cloudDriveInconsistentOps) BackendSHA256(ctx context.Context, fsPath string) (string, error) {
	return cloudDriveBackendSHA256(o.fsys, fsPath)
}

// LocalSHA256 — SHA-256 гидратированной локальной записи потоком (файл на
// диске после явной гидратации; os.ReadFile без гидрации не нужен — диапазоны
// уже гидратированы).
func (o cloudDriveInconsistentOps) LocalSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			logger.Warnf("close %s: %v", path, cerr)
		}
	}()
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}

// Dehydrate — примитив дегидратации той же cloudDriveDehydrateOps (гейты
// безопасности и блокер битых плейсхолдеров — как у `clouddrive dehydrate`).
func (o cloudDriveInconsistentOps) Dehydrate(ctx context.Context, target cfprovider.DehydrateTarget) cfprovider.DehydrateResult {
	return cfprovider.Dehydrate(ctx, o.cloudDriveDehydrateOps, target)
}

// cloudDriveRepairExitCode — код выхода подкоманды по итогу ремонта (спека
// «Коды выхода» change fix-cfapi-av-scan-stall): report/ok/skipped — 0,
// error — 1.
func cloudDriveRepairExitCode(res cfprovider.InconsistentResult) int {
	if res.Verb == "error" {
		return 1
	}
	return 0
}

// cloudDriveRepairInconsistent — подкоманда `repair-inconsistent META-URL
// PATH [--apply] [--keep-hydrated]` (change fix-cfapi-av-scan-stall,
// design.md D6/D7): отчёт о «рассогласованном плейсхолдере» («зомби»:
// STANDARD-запрос отвечает OnDiskDataSize == 0, размер выделения показывает
// данные на диске — остаток прерванной гидрации) и ремонт с --apply:
// явная гидратация, сверка SHA-256 с backend, дегидратация примитивом.
// По умолчанию только отчёт, ни одной мутации (инвариант I7). stdout —
// ровно одна строка `[progress] repair-inconsistent: …` (path — последний
// токен), коды выхода: report/ok/skipped — 0, error — 1. Отказы после
// гидратации оставляют файл гидратированным — данные не отбрасываются до
// доказательства. Состояние движка — read-only (как у dehydrate); стек hub
// — одна попытка до первой мутации (fail-closed).
func cloudDriveRepairInconsistent(c *cli.Context) error {
	// Ровно два аргумента: META-URL и PATH (спека «принимает META-URL и
	// ровно один путь и ограничен корнем»).
	setup(c, 2)
	root := c.String("root")
	arg := c.Args().Get(1)
	path := arg
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	// Каталог состояния: индекс/журнал операций/реестр меток — read-only
	// (инвариант I5/I8); --volume-name задаёт дефолт, как у dehydrate.
	stateDir := c.String("state-dir")
	if stateDir == "" && c.String("volume-name") != "" {
		stateDir = cfprovider.DefaultStateDir(c.String("volume-name"))
	}
	if stateDir == "" {
		fmt.Println(cfprovider.InconsistentFatal("no_state_dir", path))
		return cli.Exit("", 1)
	}
	idx, err := cfprovider.OpenIndexReadOnly(stateDir)
	if err != nil {
		logger.Warnf("open index %s read-only: %v", stateDir, err)
		fmt.Println(cfprovider.InconsistentFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	defer func() {
		_ = idx.Close()
	}()
	// Реестр битых плейсхолдеров — только чтение (D13; блокер примитива).
	broken, err := cfprovider.LoadBrokenRegistry(stateDir)
	if err != nil {
		logger.Warnf("load broken registry %s read-only: %v", stateDir, err)
		fmt.Println(cfprovider.InconsistentFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	defer func() {
		if cerr := broken.Close(); cerr != nil {
			logger.Warnf("close broken registry: %v", cerr)
		}
	}()
	pending, err := cfprovider.LoadPendingOpPaths(stateDir)
	if err != nil {
		logger.Warnf("load pending ops from %s: %v", stateDir, err)
		fmt.Println(cfprovider.InconsistentFatal("state_dir_unavailable", path))
		return cli.Exit("", 1)
	}
	// Стек как у ls/hash/dehydrate (одна попытка, до первой мутации).
	stackErr := withCloudDriveStack(c, func(stack *cloudDriveStack) error {
		ops := cloudDriveInconsistentOps{
			cloudDriveDehydrateOps: cloudDriveDehydrateOps{root: root, idx: idx, pending: pending, backend: cfprovider.NewBackendFS(stack.fsys), broken: broken},
			fsys:                   stack.fsys,
		}
		req := cfprovider.InconsistentRequest{
			Path:         path,
			Root:         root,
			Apply:        c.Bool("apply"),
			KeepHydrated: c.Bool("keep-hydrated"),
		}
		res := cfprovider.RepairInconsistent(context.Background(), ops, req)
		// path= во всех строках одного вида — разрешённый абсолютный путь
		// (как в fatal-строках выше и как у dehydrate; ревью итерации 2,
		// п. 8).
		fmt.Println(res.Line(path))
		if cloudDriveRepairExitCode(res) != 0 {
			return errInconsistentRepairFailed
		}
		return nil
	})
	if stackErr != nil {
		if errors.Is(stackErr, errInconsistentRepairFailed) {
			// Строка-итог напечатана; код выхода 1 (спека «Коды выхода»).
			return cli.Exit("", 1)
		}
		// hub недоступен: причина в stderr, ни одной мутации.
		fmt.Fprintln(os.Stderr, stackErr)
		fmt.Println(cfprovider.InconsistentFatal("hub_unavailable", path))
		return cli.Exit("", 1)
	}
	return nil
}

// cloudDriveServe — единственный процесс провайдера на sync root (спека
// «Второй экземпляр»): data path поверх meta+chunk (design.md Integration
// Points), CfConnectSyncRoot с таблицей callback'ов, наполнение верхнего
// уровня и маркер готовности (задачи 2.3, 2.5 — внутри провайдера),
// CfDisconnectSyncRoot при завершении.
func cloudDriveServe(c *cli.Context) error {
	setup(c, 1)
	root := c.String("root")
	metaURI := c.Args().Get(0)
	if metaURI == "" {
		return errors.New("serve requires META-URL, e.g. grpc://host:9900?tls=1")
	}

	// Предпроверка тома до проверки регистрации и до mutex/connect:
	// cldflt.sys работает только на NTFS (proposal, таблица рисков).
	if err := cloudDriveRequireNTFS(root); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Data path: недоступный hub не завершает serve (спека «Hub
	// недоступен») — попытки с нарастающей паузой до успеха или Ctrl+C.
	// Состояние «нужен вход» объявляется приложению маркером (design D9):
	// объявитель печатает строку по фронту, успешное приобретение токена
	// перевооружает вывод.
	announce := &loginRequiredAnnouncer{out: func(line string) { logger.Info(line) }}
	stack, err := connectWithRetry(ctx, metaURI, stsNodeOptionsFrom(c), c.String("subdir"), announce.handle)
	if err != nil {
		return err
	}
	defer stack.Close()

	volume := c.String("volume-name")
	if volume == "" {
		volume = stack.format.Name
	}

	// Индекс плейсхолдеров (inode → путь) и журнал невыполненных операций
	// backend (этап 6, design.md D9) — в каталоге состояния
	// (design.md D6, proposal D-8).
	stateDir := c.String("state-dir")
	if stateDir == "" {
		stateDir = cfprovider.DefaultStateDir(volume)
	}
	// Миграция видения (fix-cfapi-followups A6.2): state-dir переживает
	// смену --subdir (апгрейд whole-volume → subdir-маунт живьём), а индекс
	// и журнал хранят пути старого видения — populate вечно пропускает
	// создание (inode известен под старым путём), reconcile ставит удаления
	// несуществующих путей; вложенные записи не очищаются никогда. Сброс —
	// единственная консистентная миграция (подробности в stateview.go).
	reset, err := cfprovider.ResetStateIfViewChanged(stateDir, c.String("subdir"))
	if err != nil {
		return fmt.Errorf("provider state view check: %w", err)
	}
	if reset {
		logger.Warnf("provider state reset: volume view changed (subdir %q); the index/journal of the previous view cannot be reconciled, namespaces will be repopulated", c.String("subdir"))
	}
	idx, err := cfprovider.NewIndex(stateDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := idx.Close(); err != nil {
			logger.Warnf("close index journal: %v", err)
		}
	}()

	// One-shot приведение регистра индекса к регистру backend (change
	// fix-cfapi-backend-path-case, задача 4.1): полевые state-dir'ы несут
	// byIno с lower-путями (окно дефекта fsPathOf) — до journal replay,
	// сверки и наблюдателей (design.md D5, слот строго после NewIndex).
	// Один листинг на известный каталог, однократно (маркер
	// index-case-repair.done в state-dir). Сбой/офлайн — ERROR без маркера,
	// повтор при следующем старте; serve не блокируется.
	if repaired, err := cfprovider.RepairIndexCase(ctx, cfprovider.NewBackendFS(stack.fsys), idx, stateDir); err != nil {
		logger.Errorf("index case repair: %v (repaired=%d; will retry on next start)", repaired, err)
	}

	journal, err := cfprovider.NewJournal(stateDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := journal.Close(); err != nil {
			logger.Warnf("close ops journal: %v", err)
		}
	}()

	// Реестр битых плейсхолдеров (change fix-cfapi-fetch-fail-fast,
	// design.md D12): broken.journal в каталоге состояния — метки переживают
	// рестарт; CLI broken --clear дописывает надгробия в тот же журнал,
	// провайдер подхватывает их SyncIfDue.
	broken, err := cfprovider.NewBrokenRegistry(stateDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := broken.Close(); err != nil {
			logger.Warnf("close broken registry: %v", err)
		}
	}()

	// Реальный диспетчер очередей: заглушка-логгер (dispatch=nil) не
	// обслуживает FETCH_PLACEHOLDERS — перечисление каталогов детьми
	// повисло бы до таймаута фильтра. Пул гидратации — --hydration-workers
	// (этап 3, замер M2); --fetch-lanes включает полосы приоритетов
	// (change add-fetch-priority-lanes, дефолт ON: sentinel паузы LOW-полосы
	// — <state-dir>\hydration-paused, design.md D5 — тем же способом, каким
	// state-dir доступен serve); --read-only отключает выгрузку локальных
	// изменений и распространение операций в backend (задача 5.6);
	// --block-self-implicit-hydration включает guard неявной само-гидрации
	// (change add-explicit-self-hydration, дизайн C5, дефолт OFF).
	provider := cfprovider.New(root, volume, nil, cfapi.NewDispatcher(cfapi.DefaultQueueOptions())).WithData(stack.fsys, idx).WithJournal(journal).WithBrokenRegistry(broken).WithNeedsResizeFile(cfprovider.NeedsResizeJournalPath(stateDir)).WithAVScanStateFile(filepath.Join(stateDir, cfprovider.AVScanStateName)).WithFetchWorkers(c.Int("hydration-workers")).WithFetchWatchdogTimeout(c.Duration("fetch-watchdog-timeout")).WithFetchFirstByteTimeout(c.Duration("fetch-first-byte-timeout")).WithFetchAggregate(c.Bool("fetch-aggregate")).WithFetchAggWindows(c.Int("fetch-agg-windows")).WithFetchLanes(c.Bool("fetch-lanes"), filepath.Join(stateDir, cfprovider.HydrationPausedFilename)).WithReadOnly(c.Bool("read-only")).WithBlockSelfImplicitHydration(c.Bool("block-self-implicit-hydration"))

	// Подписка на события hub (change add-cfapi-events-consumer, design.md
	// D13): до provider.Start — провайдер должен знать о подписке до старта.
	// Отсутствие у движка стрима WatchEvents — программная ошибка
	// конфигурации: команда завершается ошибкой ДО старта провайдера (канал
	// событий не пишет ни слова, на которое реагирует супервизор, ни
	// экстренного выхода из процесса — design.md D7/D21
	// супервизор-невмешательство). Метрики канала (design.md D19): реестра
	// прометея в cmd нет — InitEventsMetrics не вызывается (nil-реестр →
	// no-op по умолчанию).
	var events *cfprovider.Events
	if c.Bool("events-subscription") {
		streamer, ok := stack.metaCli.(cfprovider.EventsMeta)
		if !ok {
			return errors.New("--events-subscription requires an engine with the WatchEvents stream (grpc meta proxy)")
		}
		// Хук обхода (design.md D13): подписка просит локальную часть сверки
		// (листинг hub не нужен) или полный обход — обе точки входа
		// реентерабельны и не требуют Stop.
		walkHook := func(ctx context.Context, need cfprovider.WalkNeed, reason cfprovider.WalkReason) error {
			if need == cfprovider.NeedLocalScan {
				return provider.RunLocalScan(ctx)
			}
			return provider.RunWalk(ctx)
		}
		provider.WithEvents(streamer, cfprovider.DefaultEventsConfig(), cfprovider.EventsHooks{Walk: walkHook})
		events = provider.Events()
	}
	if err := provider.Start(ctx); err != nil {
		return err
	}
	logger.Infof("serving sync root %s (volume %s); press Ctrl+C to stop", root, volume)

	// Такт 2 (design.md D6): фоновый walk hub и пул выгрузки (design.md D8,
	// задачи 5.2–5.4) — старт строго после маркера готовности (такт 1
	// заселил верхний уровень), goroutine с ctx serve (signal.NotifyContext:
	// Ctrl+C отменяет). Остановка: cancel → воркеры дорабатывают текущие
	// задания, журнал сброшен → `walk cancelled:` — provider.Stop
	// дожидается через wg (walk.go). Полнота namespace — строка
	// `walk complete:` (design.md D6.2), прогресс — `walk:`.
	poolStarted := make(chan struct{})
	go func() {
		defer close(poolStarted)
		if !provider.WaitReady(ctx) {
			return
		}
		provider.StartIngest(ctx)
		if events == nil {
			provider.StartWalk(ctx) // без подписки — прежний PoC-путь (design.md D13)
			return
		}
		// Подписка сама решает, какой обход нужен (старт/сверка/пик-часы),
		// и вызывает Walk-хук; Run блокируется до отмены ctx serve.
		_ = events.Run(ctx)
	}()
	defer func() {
		<-poolStarted // Stop дождался пулов; сигнальная горутина вышла
	}()

	<-ctx.Done()
	if events != nil {
		// Курсор фиксируется и применитель завершается до Release
		// (design.md D7/D13: Shutdown строго до provider.Stop).
		events.Shutdown(5 * time.Second)
	}
	logger.Info("shutting down: disconnecting sync root and releasing the instance mutex")
	return provider.Stop()
}

// cloudDriveStack — data path провайдера (design.md Integration Points,
// gc-паттерн cmd/gc.go и STS-выбор mount): meta.NewClient → Load(true) →
// getDefaultChunkConf → NewReloadableStorage (STS — общий startNodeSTS) →
// chunk.NewCachedStore → fs.NewFileSystem. WriteJournalPath не заполняется:
// очистка staging после падения — проба U11 (design.md Open Questions,
// задача 5.5).
type cloudDriveStack struct {
	format    *meta.Format
	metaCli   meta.Meta
	blob      object.ObjectStorage
	store     chunk.ChunkStore
	fsys      *fs.FileSystem
	refresher *stsRefresher // nil без --sts-enabled
}

// warnIgnoredCompanyID — legacy-совместимость serve (change clouddrive-sts-
// mount-root, D3): заданный --company-id игнорируется с warning — сборка STS
// адресуется путём маунта (--subdir), компанию платформа резолвит серверно.
// Флаг не удаляется: argv действующего приложения остаётся валидным до его
// релиза (парный app change engine-argv-sts-mount-root).
func warnIgnoredCompanyID(opts *stsNodeOptions) {
	if opts != nil && opts.companyID != "" {
		logger.Warn("--company-id is ignored on clouddrive serve; the company is derived from --subdir")
	}
}

// cloudDriveLoginRequiredMarker — маркер serve о состоянии «нужен вход»
// (design D9): семейство `[progress] <kind>: key=value`, уровень INFO, одна
// строка; приложение разбирает его в экран «требуется вход» (парный change).
const cloudDriveLoginRequiredMarker = "[progress] auth: state=login_required"

// cloudDriveStackOptions — как стек hub аутентифицируется (design D5, D9):
// политика интерактивного входа и hook состояния входа.
type cloudDriveStackOptions struct {
	InteractivePolicy oidc.InteractivePolicy
	OnLoginRequired   func(loginRequired bool) // nil — без hook
}

// serveStackOptions — стек serve: вход разрешён, пока процесс не получил
// первый токен; hook — объявитель маркера (design D9).
func serveStackOptions(onLoginRequired func(bool)) cloudDriveStackOptions {
	return cloudDriveStackOptions{InteractivePolicy: oidc.InteractiveUntilFirstToken, OnLoginRequired: onLoginRequired}
}

// cliStackOptions — стек hub-команд CLI (ls/hash/rm/dehydrate и строка `Hub:`
// в status): непригодный кэш даёт быстрый отказ без интерактивного входа
// (design D9, flow Ж).
func cliStackOptions() cloudDriveStackOptions {
	return cloudDriveStackOptions{InteractivePolicy: oidc.InteractiveOnlyWithoutCache}
}

// loginRequiredAnnouncer печатает маркер по фронту: один раз на переход в
// состояние «нужен вход»; успешное приобретение токена перевооружает
// объявление (design D9).
type loginRequiredAnnouncer struct {
	mu            sync.Mutex
	loginRequired bool
	out           func(line string) // logger.Info в serve; перехват в тестах
}

func (a *loginRequiredAnnouncer) handle(loginRequired bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if loginRequired == a.loginRequired {
		return
	}
	a.loginRequired = loginRequired
	if loginRequired {
		a.out(cloudDriveLoginRequiredMarker)
	}
}

// loginRequiredError возвращает явный текст «нужен вход», когда последняя
// ошибка менеджера токена — ErrLoginRequired; иначе — исходную ошибку
// (design D9): errno-слои pkg/fs/pkg/vfs превращают Unauthenticated в EACCES
// и теряют причину.
func loginRequiredError(err, authErr error) error {
	if errors.Is(authErr, oidc.ErrLoginRequired) {
		return authErr
	}
	return err
}

// buildCloudDriveStack собирает data path. Последовательность и обработка
// ошибок повторяют mount: каждый отказ закрывает уже созданные ресурсы.
func buildCloudDriveStack(metaURI string, sts *stsNodeOptions, subdir string, opt cloudDriveStackOptions) (*cloudDriveStack, error) {
	metaConf := meta.DefaultConf()
	// chroot (--subdir): как в mount (cmd/mount.go:355) — meta-конфиг несёт
	// subdir для authz-интерцептора (pkg/meta/authz_interceptor.go) и
	// fast-path проверок fs (pkg/fs/fs.go), сам remap делает Chroot ниже.
	metaConf.Subdir = subdir
	metaCli := meta.NewClient(metaURI, metaConf)
	// Политика интерактивного входа и hook состояния — до первого RPC стека
	// (design D9): Load уже несёт withAuth.
	if gm, ok := metaCli.(interface {
		SetOIDCInteractivePolicy(oidc.InteractivePolicy)
		SetOnOIDCLoginRequired(func(bool))
	}); ok {
		gm.SetOIDCInteractivePolicy(opt.InteractivePolicy)
		gm.SetOnOIDCLoginRequired(opt.OnLoginRequired)
	}
	format, err := metaCli.Load(true)
	if err != nil {
		_ = metaCli.Shutdown()
		return nil, fmt.Errorf("load volume format: %w", err)
	}
	chunkConf := getDefaultChunkConf(format)
	vfsConf := &vfs.Config{
		Meta: metaConf,
		// Format — стартовый снимок (актуальный отдаёт Meta.GetFormat).
		Format:   *format,
		Security: &vfs.SecurityConfig{},
		Version:  version.Version(),
		Chunk:    chunkConf,
		Pid:      os.Getpid(),
		PPid:     os.Getppid(),
		UMask:    0xFFFF,
	}
	// Состояние connectivity hub — как в mount (журнал отложенных записей
	// включается провайдером на этапах 5+).
	if gm, ok := metaCli.(interface{ HubState() meta.HubState }); ok {
		vfsConf.HubState = gm.HubState
	}

	blob, err := NewReloadableStorage(format, metaCli, nil)
	if err != nil {
		_ = metaCli.Shutdown()
		return nil, fmt.Errorf("object storage: %w", err)
	}
	logger.Infof("Data use %s", blob)

	// STS-креды — пользовательский путь (как в mount, cmd/mount.go:743-793):
	// короткоживущие креды через StsProxyService самой meta-связи, identity
	// выводится прокси из OIDC-сессии (ADR-003, решение В2). Render-node путь
	// (KeyManager + IAM-токен узла) остаётся только у render-mount: узлу
	// рендер-фермы он нужен, workstation-клиенту — нет.
	var refresher *stsRefresher
	if sts != nil {
		if !format.EncryptionEnabled {
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, errors.New("--sts-enabled requires an encrypted volume")
		}
		// Legacy-совместимость (change clouddrive-sts-mount-root, D3): флаг
		// --company-id остаётся зарегистрированным на serve (nodeSTSFlags
		// общий с render-веткой enable_encryption/reencrypt/KEK), значение
		// игнорируется — компания адресуется путём маунта (--subdir) и
		// резолвится серверно (update-sts-credentials-path-resolved-company).
		warnIgnoredCompanyID(sts)
		// Адрес STS-запроса — общий с mount хелпер (update-sts-proxy-path-
		// request): пустой --subdir — fail-fast с его текстом до старта
		// сессии, иначе нормализованный абсолютный путь — единственный
		// адрес запроса.
		mountRoot, err := stsMountRoot(subdir)
		if err != nil {
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, err
		}
		if !strings.HasPrefix(metaURI, "grpc://") {
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, errors.New("--sts-enabled requires a meta proxy (grpc) endpoint")
		}
		stsProxy, ok := metaCli.(interface {
			StsProxyClient() pb.StsProxyServiceClient
		})
		if !ok {
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, errors.New("--sts-enabled requires a meta proxy (grpc) endpoint")
		}
		holder, ok := blob.(*storageHolder)
		if !ok {
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, errors.New("sts: storage is not reloadable")
		}
		provider := &platformSTSProvider{
			stsProxy:  stsProxy.StsProxyClient(),
			mountRoot: mountRoot,
		}
		// Маргон опроса привязан к meta-связи (design configure-sts-refresh-ttl
		// D4); не-gRPC клиенты держат дефолт.
		margin := meta.DefaultSTSRefreshMargin
		if g, ok := metaCli.(interface {
			STSRefreshMargin() float64
		}); ok {
			margin = g.STSRefreshMargin()
		}
		refresher = newSTSRefresher(provider, holder, margin)
		if err := refresher.Start(context.Background()); err != nil {
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, fmt.Errorf("sts: %w", err)
		}
		// Self-provision (implement-company-dir-self-provision): платформа
		// доставляет working_dir компании в первом ответе — best-effort,
		// отказ/отсутствие только Warn (как в mount).
		ensureCompanyWorkingDir(metaCli, provider.WorkingDir())
	}

	// chroot (--subdir, fix-cfapi-followups A6): семантика mount
	// (cmd/mount.go:803) — корневой inode мапится на --subdir. Строго ПОСЛЕ
	// ensureCompanyWorkingDir (working_dir объёмно-относителен: после chroot
	// корень — уже каталог --subdir) и до NewSession/NewCachedStore.
	// Fail-closed: отказ (authz deny, ENOTDIR) — ошибка; подмены маунтом
	// всего тома нет (спека add-mount-company-subdir).
	if metaConf.Subdir != "" {
		if st := metaCli.Chroot(meta.Background(), metaConf.Subdir); st != 0 {
			if refresher != nil {
				refresher.Stop()
			}
			object.Shutdown(blob)
			_ = metaCli.Shutdown()
			return nil, fmt.Errorf("chroot %s: %v", metaConf.Subdir, st)
		}
	}

	store := chunk.NewCachedStore(blob, *chunkConf, nil)
	registerMetaMsg(metaCli, store, chunkConf)
	if err := metaCli.NewSession(true); err != nil {
		if refresher != nil {
			refresher.Stop()
		}
		object.Shutdown(blob)
		_ = metaCli.Shutdown()
		return nil, fmt.Errorf("new session: %w", err)
	}
	metaCli.OnReload(func(fmt *meta.Format) error {
		store.UpdateLimit(fmt.UploadLimit, fmt.DownloadLimit)
		return nil
	})
	fsys, err := fs.NewFileSystem(vfsConf, metaCli, store, nil)
	if err != nil {
		if refresher != nil {
			refresher.Stop()
		}
		_ = metaCli.CloseSession()
		object.Shutdown(blob)
		_ = metaCli.Shutdown()
		return nil, fmt.Errorf("create filesystem: %w", err)
	}
	logger.Infof("JuiceFS version %s", version.Version())
	return &cloudDriveStack{
		format:    format,
		metaCli:   metaCli,
		blob:      blob,
		store:     store,
		fsys:      fsys,
		refresher: refresher,
	}, nil
}

// Close освобождает ресурсы стека в обратном порядке создания: refresher до
// сессии meta — как в mount.
func (s *cloudDriveStack) Close() {
	if s == nil {
		return
	}
	if s.fsys != nil {
		if err := s.fsys.Close(); err != nil {
			logger.Warnf("close filesystem: %v", err)
		}
	}
	if s.refresher != nil {
		s.refresher.Stop()
	}
	if err := s.metaCli.CloseSession(); err != nil {
		logger.Warnf("close session: %v", err)
	}
	object.Shutdown(s.blob)
	if err := s.metaCli.Shutdown(); err != nil {
		logger.Debugf("meta shutdown: %v", err)
	}
}

// connectLoginRequiredWarnInterval — минимальная пауза между Warn о неудачных
// попытках подключения, пока причина — «нужен вход» (design D11).
const connectLoginRequiredWarnInterval = 10 * time.Minute

// connectWarnPolicy решает, записывать ли неудачную попытку подключения
// уровнем Warn. Причина «нужен вход»: Warn один раз на переход в состояние и
// далее не чаще одного раза в interval; иная причина — Warn на каждой
// попытке (прежнее поведение) (design D11).
type connectWarnPolicy struct {
	interval          time.Duration
	now               func() time.Time
	loginRequired     bool
	lastLoginRequired time.Time
}

func newConnectWarnPolicy() connectWarnPolicy {
	return connectWarnPolicy{interval: connectLoginRequiredWarnInterval, now: time.Now}
}

// note возвращает true, если неудачную попытку нужно записать уровнем Warn.
func (p *connectWarnPolicy) note(loginRequired bool) bool {
	if !loginRequired {
		p.loginRequired = false
		return true
	}
	if !p.loginRequired || p.now().Sub(p.lastLoginRequired) >= p.interval {
		p.loginRequired = true
		p.lastLoginRequired = p.now()
		return true
	}
	return false
}

// connectWithRetry собирает data path, повторяя попытки с нарастающей
// паузой (2 c → 30 c): недоступный hub не завершает serve (спека «Hub
// недоступен»), из цикла выходят только успехом или отменой ctx (Ctrl+C).
// В состоянии «нужен вход» интерактивный вход не повторяется (шлюз design
// D5), Warn о попытках пишется не чаще раза в 10 минут (design D11), маркер
// готовности не печатается.
func connectWithRetry(ctx context.Context, metaURI string, sts *stsNodeOptions, subdir string, onLoginRequired func(bool)) (*cloudDriveStack, error) {
	const maxDelay = 30 * time.Second
	delay := 2 * time.Second
	warnPolicy := newConnectWarnPolicy()
	for attempt := 1; ; attempt++ {
		stack, err := buildCloudDriveStack(metaURI, sts, subdir, serveStackOptions(onLoginRequired))
		if err == nil {
			if attempt > 1 {
				logger.Infof("volume %s connected after %d attempts", stack.format.Name, attempt)
			}
			return stack, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Формат Warn-строки прежний: по ней ищут причину отказа в логе стенда.
		if warnPolicy.note(meta.IsLoginRequired(err)) {
			logger.Warnf("connecting to the volume (attempt %d): %v; retrying in %s", attempt, err, delay)
		} else {
			logger.Debugf("connecting to the volume (attempt %d): %v; retrying in %s", attempt, err, delay)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// withCloudDriveStack — общий каркас ls/hash: разбор META-URL, сборка
// data path (одна попытка — команды короткоживущие), гарантированное
// освобождение; причина «нужен вход» восстанавливается после errno-слоёв по
// последней ошибке менеджера токена (design D9).
func withCloudDriveStack(c *cli.Context, fn func(*cloudDriveStack) error) error {
	metaURI := c.Args().Get(0)
	if metaURI == "" {
		return errors.New("META-URL is required, e.g. grpc://host:9900?tls=1")
	}
	stack, err := buildCloudDriveStack(metaURI, stsNodeOptionsFrom(c), c.String("subdir"), cliStackOptions())
	if err != nil {
		return err
	}
	defer stack.Close()
	if err := fn(stack); err != nil {
		if errors.Is(err, errDehydrateRunFinished) {
			// Прогон dehydrate завершён и напечатал строки исходов: код — по
			// числу неудач; подмена сентинела «нужен вход» добавляла бы лишнюю
			// строку hub_unavailable и код 1 вместо exitCode.
			return err
		}
		var authErr error
		if gm, ok := stack.metaCli.(interface{ OIDCAuthError() error }); ok {
			authErr = gm.OIDCAuthError()
		}
		return loginRequiredError(err, authErr)
	}
	return nil
}

// normalizeFsPath приводит путь аргумента к стилю fs: разделитель "/",
// ведущий "/", без хвостового "/" (кроме корня).
func normalizeFsPath(p string) string {
	p = strings.TrimSpace(filepath.ToSlash(p))
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	if p == "" {
		return "/"
	}
	return p
}

// cloudDriveLs — задача 2.6: печать записей каталога backend (name/size/
// type/mime) через fs.FileSystem; путь — относительно корня тома, а при
// заданном --subdir — относительно каталога chroot (совпадает с содержимым
// sync root).
func cloudDriveLs(c *cli.Context) error {
	setup(c, 2)
	return withCloudDriveStack(c, func(stack *cloudDriveStack) error {
		p := normalizeFsPath(c.Args().Get(1))
		entries, err := cfprovider.NewBackendFS(stack.fsys).List(context.Background(), p)
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 1, 4, 2, ' ', 0)
		fmt.Fprintf(w, "NAME\tSIZE\tTYPE\tMIME\n")
		for _, e := range entries {
			typ, mimeType := "file", "-"
			if e.IsDir {
				typ, mimeType = "dir", "-"
			} else if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(e.Name))); t != "" {
				mimeType = t
			} else {
				mimeType = "application/octet-stream"
			}
			fmt.Fprintf(w, "%s\t%d\t%s\t%s\n", e.Name, e.Size, typ, mimeType)
		}
		return w.Flush()
	})
}

// cloudDriveHash — задача 2.6: SHA-256 содержимого файла backend, читается
// порциями через fs.Open/Pread; вывод — hex (сценарий «Содержимое совпадает
// с backend» сврявается с sha256sum файла в sync root).
func cloudDriveHash(c *cli.Context) error {
	setup(c, 2)
	return withCloudDriveStack(c, func(stack *cloudDriveStack) error {
		p := normalizeFsPath(c.Args().Get(1))
		sum, err := cloudDriveBackendSHA256(stack.fsys, p)
		if err != nil {
			return err
		}
		fmt.Printf("%s  %s\n", sum, p)
		return nil
	})
}

// cloudDriveBackendSHA256 — SHA-256 содержимого файла backend (вынос тела
// cloudDriveHash, change fix-cfapi-av-scan-stall, задача 7.3): читается
// порциями через fs.Open/Pread; hex. Пользователи — `clouddrive hash` и
// сверка содержимого команды repair-inconsistent (BackendSHA256).
func cloudDriveBackendSHA256(fsys *fs.FileSystem, p string) (string, error) {
	// Контекст meta — как в BackendFS.List и pkg/fs/http.go (uid/gid
	// процесса, не root): права доступа backend применяются честно.
	mctx := meta.WrapWithCancel(context.Background(), uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	// MODE_MASK_R (не 0): fs.open пропускает meta-Open при нулевых флагах —
	// на зашифрованном томе без него Open-ответ не несёт FEK и Pread падает
	// EIO (живой кейс 27.11).
	f, errno := fsys.Open(mctx, p, vfs.MODE_MASK_R)
	if errno != 0 {
		return "", fmt.Errorf("open %s: %v", p, errno)
	}
	defer func() {
		if errno := f.Close(mctx); errno != 0 {
			logger.Warnf("close %s: %v", p, errno)
		}
	}()
	digest := sha256.New()
	buf := make([]byte, 4<<20)
	var off int64
	for {
		n, err := f.Pread(mctx, buf, off)
		if n > 0 {
			digest.Write(buf[:n])
			off += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", fmt.Errorf("read %s: %v", p, err)
		}
		if n == 0 {
			break
		}
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}

// clouddriveRmResult — исход одного PATH верба rm (design.md Code contract):
// Path — нормализованный путь как напечатан; Errno — 0 = удалено, иначе errno
// отказа (EINVAL = «неверный путь», lookup для него не выполнялся — design D4).
type clouddriveRmResult struct {
	Path  string
	Errno syscall.Errno
}

// parseClouddriveRmArgs — валидация аргументов rm до сборки стека: META-URL и
// хотя бы один PATH (design Execution Flow 2). Повторы PATH не схлопываются
// (design D7).
func parseClouddriveRmArgs(args []string) (string, []string, error) {
	if len(args) == 0 || args[0] == "" {
		return "", nil, errors.New("META-URL is required, e.g. grpc://host:9900?tls=1")
	}
	paths := args[1:]
	if len(paths) == 0 {
		return "", nil, errors.New("at least one PATH is required: juicefs clouddrive rm META-URL PATH [PATH...]")
	}
	return args[0], paths, nil
}

// clouddriveRmValidatePath — rejection до lookup и нормализации (design D4):
// путь с сегментом ".." или обозначающий корень ("/", ".", пустой аргумент,
// формы из одних "."-сегментов) — EINVAL; лексическое сворачивание ".." у
// корня реанкорило бы путь внутрь subdir (normalizeFsPath НЕ делает Clean).
func clouddriveRmValidatePath(p string) syscall.Errno {
	trimmed := strings.TrimSpace(filepath.ToSlash(p))
	realSegments := 0
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return syscall.EINVAL
		}
		if seg != "" && seg != "." {
			realSegments++
		}
	}
	if realSegments == 0 {
		return syscall.EINVAL
	}
	return 0
}

// clouddriveRmPaths — per-path обработка в порядке аргументов (design
// Execution Flow 5, инвариант I5): «неверный путь» — rejection без lookup;
// иначе normalizeFsPath и один fs.Delete (файл — Unlink, директория — Rmdir
// только пустой; design D1). Отказ записывается, цикл продолжается.
func clouddriveRmPaths(ctx meta.Context, fsys *fs.FileSystem, paths []string) []clouddriveRmResult {
	results := make([]clouddriveRmResult, 0, len(paths))
	for _, p := range paths {
		display := normalizeFsPath(p)
		if errno := clouddriveRmValidatePath(p); errno != 0 {
			results = append(results, clouddriveRmResult{Path: display, Errno: errno})
			continue
		}
		results = append(results, clouddriveRmResult{
			Path:  display,
			Errno: fsys.Delete(ctx, display),
		})
	}
	return results
}

// clouddriveRmExitCode — 0 только когда удалён каждый PATH, иначе 1
// (design D3; CLI-консистентность с Deletion ENOENT Observability).
func clouddriveRmExitCode(results []clouddriveRmResult) int {
	for _, res := range results {
		if res.Errno != 0 {
			return 1
		}
	}
	return 0
}

// clouddriveRmReason — причина отказа для строки stderr. Имена errno:
// на Windows syscall.Errno.Error() отдаёт текст Win32, а операторские
// ожидания (tasks секция 6) оперируют ENOENT/ENOTEMPTY.
func clouddriveRmReason(errno syscall.Errno) string {
	switch errno {
	case syscall.ENOENT:
		return "ENOENT"
	case syscall.ENOTEMPTY:
		return "ENOTEMPTY"
	case syscall.EACCES:
		return "EACCES"
	case syscall.EPERM:
		return "EPERM"
	case syscall.EISDIR:
		return "EISDIR"
	case syscall.ENOTDIR:
		return "ENOTDIR"
	case syscall.EINVAL:
		return "invalid path"
	case syscall.EIO:
		return "EIO"
	default:
		return errno.Error()
	}
}

// cloudDriveRm — верб rm (change add-clouddrive-rm): точнорегистровое
// удаление файла или ПУСТОЙ директории на мета-уровне тем же стеком, что
// ls/hash, без маунта и без доступа к данным объектов. Без рекурсии (I3),
// без trash-оверрайда (I4), per-path независимость (I5), ENOENT видим (I6).
func cloudDriveRm(c *cli.Context) error {
	// Минимум META-URL + один PATH, максимум не ограничен (per-path список);
	// отказ количества — usage-ошибка setup0 (rc=1) до сборки стека.
	setup0(c, 2, 0)
	_, paths, err := parseClouddriveRmArgs(c.Args().Slice())
	if err != nil {
		return cli.Exit(fmt.Sprintf("ERROR: %s", err), 1)
	}
	return withCloudDriveStack(c, func(stack *cloudDriveStack) error {
		// Контекст meta — как в hash: uid/gid процесса, права доступа
		// backend применяются честно (design.md, Execution Flow 4).
		mctx := meta.WrapWithCancel(context.Background(), uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
		defer mctx.Cancel()
		results := clouddriveRmPaths(mctx, stack.fsys, paths)
		removed := 0
		for _, res := range results {
			if res.Errno == 0 {
				fmt.Printf("%s: removed\n", res.Path)
				removed++
			} else {
				fmt.Fprintf(os.Stderr, "%s: %s\n", res.Path, clouddriveRmReason(res.Errno))
			}
		}
		summary := fmt.Sprintf("%d of %d removed", removed, len(results))
		if clouddriveRmExitCode(results) == 0 {
			fmt.Println(summary)
			return nil
		}
		fmt.Fprintln(os.Stderr, summary)
		return cli.Exit("", 1)
	})
}

// cloudDrivePin — задача 4.1, спека «Pin и unpin»: CfSetPinState(Pinned)
// по локальной записи sync root. Сам pin-state фильтр хранит персистентно
// (переживает перезапуск провайдера); гидрация приходит FETCH_DATA к живому
// соединению — сценарий «Pin файла и чтение без провайдера» требует
// работающий serve на момент скачивания (после kill serve pinned-файл
// читается целиком из локальных данных).
func cloudDrivePin(c *cli.Context) error {
	return cloudDriveSetPinState(c, cfapi.PinStatePinned, "pin")
}

// cloudDriveUnpin — спека «Unpin»: CfSetPinState(Unpinned); фильтр
// дешидратирует плейсхолдер — занятый объём возвращается, запись остаётся
// в каталоге. Callback NOTIFY_DEHYDRATE зарегистрирован с fix-cfapi-followups
// 29.11 (дефект «placeholder dehydrate виснет навсегда»: уведомление
// blocked-style, без ACK_DEHYDRATE от провайдера unpin висит навсегда);
// этот CLI-процесс ответа не ждёт — ACK шлёт serve-процесс провайдера.
func cloudDriveUnpin(c *cli.Context) error {
	return cloudDriveSetPinState(c, cfapi.PinStateUnpinned, "unpin")
}

// cloudDriveSetPinState — общий каркас pin/unpin: локальный путь под корнем
// sync root, флаг --recursive → CF_SET_PIN_FLAG_RECURSE, SetPinStateByPath.
// Выполняется в CLI-процессе (не в serve): изоляция пулов design.md D3
// не затрагивается — она ограничивает только воркеров провайдера (воркер
// гидратации не должен сам вызывать CfSetPinState/CfHydratePlaceholder).
func cloudDriveSetPinState(c *cli.Context, pinState uint32, verb string) error {
	setup(c, 1)
	path, err := cloudDriveLocalPath(c)
	if err != nil {
		return err
	}
	pinFlags := uint32(cfapi.SetPinFlagNone)
	if c.Bool("recursive") {
		pinFlags = cfapi.SetPinFlagRecurse
	}
	// Предпроверка существования: без неё CfOpenFileWithOplock даёт голый
	// HRESULT 0x80070002 без указания, что путь разрешился ВНУТРЬ другого
	// корня (--root по умолчанию %USERPROFILE%\AgioDrive, а serve работал
	// на другом корне — живой кейс 27.11).
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("%s %s: file does not exist under sync root %s (resolved path %s; pass --root matching the running serve)", verb, path, c.String("root"), path)
	}
	if err := cfapi.SetPinStateByPath(path, pinState, pinFlags); err != nil {
		return fmt.Errorf("%s %s: %w (the path must be a placeholder inside the sync root; hydration requires a running `clouddrive serve`)", verb, path, err)
	}
	if pinFlags != cfapi.SetPinFlagNone && pinState == cfapi.PinStatePinned {
		// Проба U5: рекурсивный pin каталога фильтр выполняет сам —
		// FETCH_DATA приходит в serve пачкой на все файлы поддерева;
		// очередь обслуживает пул гидратации (--hydration-workers).
		logger.Infof("recursive pin %s issued: hydration arrives as FETCH_DATA batches to the running serve", path)
	} else {
		logger.Infof("%s %s (pin state %d)", verb, path, pinState)
	}
	return nil
}

// cloudDriveLocalPath разрешает аргумент pin/unpin в локальный путь
// (плейсхолдер под корнем sync root): относительный — относительно --root
// (ls/hash берут путь backend-тома, pin/unpin — локальную запись),
// полный — принимается, если лежит под корнем.
func cloudDriveLocalPath(c *cli.Context) (string, error) {
	return cloudDriveResolveLocalPath(c.String("root"), c.Args().Get(0))
}

// cloudDriveResolveLocalPath разрешает путь записи sync root: относительный
// — относительно root, полный — принимается, если лежит под корнем.
func cloudDriveResolveLocalPath(root, p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("PATH is required, e.g. docs/report.pdf (relative to the sync root) or the full local path")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve sync root %s: %w", root, err)
	}
	pAbs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", p, err)
	}
	// Rel сравнивает компоненты пути без учёта регистра на Windows;
	// `..` означает выход за пределы корня.
	rel, err := filepath.Rel(rootAbs, pAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %s is outside the sync root %s", p, root)
	}
	return pAbs, nil
}

// currentUserSIDStr — SID текущего пользователя (строкой), элемент имени
// ключа SyncRootManager `<providerId>!<SID>!<accountId>` (design.md D4).
func currentUserSIDStr() (string, error) {
	sid, err := win.GetCurrentUserSID()
	if err != nil {
		return "", err
	}
	return sid.String(), nil
}

// cloudDriveSyncRootKeyName — имя подключа SyncRootManager для sync root
// пользователя и аккаунта: `<providerId>!<SID>!<accountId>` (задача 9.6,
// design.md D8.2 Тема 3: ключ на маунт — устранение P-MULTIROOT).
func cloudDriveSyncRootKeyName(sid, accountID string) string {
	return cloudDriveProviderID + `!` + sid + `!` + accountID
}

// syncRootRegistryPath — путь ключа Explorer для sync root пользователя
// и аккаунта.
func syncRootRegistryPath(sid, accountID string) string {
	return syncRootManagerKeyPath + `\` + cloudDriveSyncRootKeyName(sid, accountID)
}

// validateCloudDriveAccountID — санитизация accountId на движке
// (defense-in-depth, задача 9.6, design.md D8.2 Тема 3): допустимы
// [A-Za-z0-9._-], до 64 символов. Недопустимый id — ошибка, не молчащая
// чистка: в имени ключа реестра недопустимы в первую очередь `!` (делит
// providerId/SID/accountId) и `\` (делит путь ключа).
func validateCloudDriveAccountID(accountID string) error {
	if accountID == "" {
		return errors.New("account id is empty")
	}
	if len(accountID) > 64 {
		return fmt.Errorf("account id is longer than 64 characters")
	}
	for _, r := range accountID {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return fmt.Errorf("account id contains unsupported character %q (allowed: A-Z a-z 0-9 . _ -)", string(r))
		}
	}
	return nil
}

// cloudDrivePathsEqual — сравнение путей sync root по существу Windows:
// без учёта регистра, с нормализацией разделителей и хвостовых сепараторов.
func cloudDrivePathsEqual(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	na := filepath.ToSlash(filepath.Clean(strings.TrimSpace(a)))
	nb := filepath.ToSlash(filepath.Clean(strings.TrimSpace(b)))
	return strings.EqualFold(na, nb)
}

// listCloudDriveSyncRootKeys — ключи провайдера данного SID в ветке
// SyncRootManager: accountId → путь ключа. Разбор строго `providerId!SID!
// accountId` (три части, провайдер и SID совпадают, accountId санитизирован):
// ключи чужого формата и чужие SID — не наши, пропускаются без изменений.
func listCloudDriveSyncRootKeys(sid string) (map[string]string, error) {
	keys := make(map[string]string)
	base, err := registry.OpenKey(registry.CURRENT_USER, syncRootManagerKeyPath, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return keys, nil
		}
		return nil, fmt.Errorf("open HKCU\\%s: %w", syncRootManagerKeyPath, err)
	}
	subkeys, err := base.ReadSubKeyNames(-1)
	base.Close()
	if err != nil {
		return nil, fmt.Errorf("enumerate HKCU\\%s: %w", syncRootManagerKeyPath, err)
	}
	for _, sk := range subkeys {
		parts := strings.Split(sk, "!")
		if len(parts) != 3 || parts[0] != cloudDriveProviderID || parts[1] != sid {
			continue
		}
		if err := validateCloudDriveAccountID(parts[2]); err != nil {
			continue
		}
		keys[parts[2]] = syncRootManagerKeyPath + `\` + sk
	}
	return keys, nil
}

// readSyncRootRegistryPath — значение UserSyncRoots\<SID> ключа (путь
// корня, пишется register'ом). Отсутствующий подключ или значение —
// пустая строка, не ошибка (такой ключ пути не задаёт).
func readSyncRootRegistryPath(keyPath, sid string) (string, error) {
	userRoots, err := registry.OpenKey(registry.CURRENT_USER, keyPath+`\UserSyncRoots`, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("open HKCU\\%s\\UserSyncRoots: %w", keyPath, err)
	}
	defer userRoots.Close()
	root, _, err := userRoots.GetStringValue(sid)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read UserSyncRoots\\%s of HKCU\\%s: %w", sid, keyPath, err)
	}
	return root, nil
}

// syncRootKeysForRoot — ключи провайдера данного SID, чей
// UserSyncRoots\<SID> указывает на данный корень (детект регистрации по
// пути, задача 9.6). Список отсортирован — детерминированный вывод status.
func syncRootKeysForRoot(root, sid string) ([]string, error) {
	keys, err := listCloudDriveSyncRootKeys(sid)
	if err != nil {
		return nil, err
	}
	var matched []string
	for _, keyPath := range keys {
		regRoot, err := readSyncRootRegistryPath(keyPath, sid)
		if err != nil {
			return nil, err
		}
		if cloudDrivePathsEqual(regRoot, root) {
			matched = append(matched, keyPath)
		}
	}
	sort.Strings(matched)
	return matched, nil
}

// migrateSyncRootRegistry — автоматическая миграция legacy-ключей (задача
// 9.6, design.md D8.2 Тема 3): среди ключей `AgioDrive!<SID>!<accountId>`
// данного SID с ЧУЖИМ accountId удаляются те, чей UserSyncRoots\<SID>
// указывает на ТОТ ЖЕ путь корня (рукописный `...!Agio` на тот же корень
// при первом register с новым id — иначе два ключа на один путь: у legacy
// свой IconResource и путь, shell-интеграция двоится). Свои ключи (тот же
// accountId) и ключи других путей не трогаются.
func migrateSyncRootRegistry(root, sid, accountID string) error {
	keys, err := listCloudDriveSyncRootKeys(sid)
	if err != nil {
		return err
	}
	for id, keyPath := range keys {
		if id == accountID {
			continue
		}
		regRoot, err := readSyncRootRegistryPath(keyPath, sid)
		if err != nil {
			return err
		}
		if !cloudDrivePathsEqual(regRoot, root) {
			continue
		}
		if err := registryDeleteTree(registry.CURRENT_USER, keyPath); err != nil {
			return fmt.Errorf("delete legacy sync root key HKCU\\%s: %w", keyPath, err)
		}
		logger.Infof("migrated legacy sync root key HKCU\\%s: account %s now owns %s", keyPath, accountID, root)
	}
	return nil
}

// writeSyncRootRegistry создаёт ключ реестра Explorer: DisplayName,
// IconResource и UserSyncRoots\<SID> = путь корня (задача 9.6: ключ
// AgioDrive!<SID>!<accountId> на маунт), плюс Version (DWORD 2) и
// IconOverlays (SZ PlaceholdersOnly) — без них Explorer не рисует
// системные облачные оверлеи (change fix-sync-root-shell-registration,
// проба A 30.11). Запись идемпотентна: повторный register перезаписывает
// те же значения. Перед записью — миграция legacy-ключей с тем же путём
// (migrateSyncRootRegistry). Пустой iconResource — прежний дефолт
// `<exe движка>,0`.
func writeSyncRootRegistry(root, sid, accountID, iconResource string) error {
	if err := migrateSyncRootRegistry(root, sid, accountID); err != nil {
		return err
	}
	keyPath := syncRootRegistryPath(sid, accountID)
	key, _, err := registry.CreateKey(registry.CURRENT_USER, keyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("create key HKCU\\%s: %w", keyPath, err)
	}
	defer key.Close()
	if err := key.SetStringValue("DisplayName", cloudDriveDisplayName); err != nil {
		return fmt.Errorf("set DisplayName: %w", err)
	}
	if iconResource == "" {
		exe, err := os.Executable()
		if err != nil {
			exe = ""
		}
		iconResource = exe + ",0"
	}
	if err := key.SetExpandStringValue("IconResource", iconResource); err != nil {
		return fmt.Errorf("set IconResource: %w", err)
	}
	userRoots, _, err := registry.CreateKey(registry.CURRENT_USER, keyPath+`\UserSyncRoots`, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("create UserSyncRoots: %w", err)
	}
	defer userRoots.Close()
	if err := userRoots.SetStringValue(sid, root); err != nil {
		return fmt.Errorf("set UserSyncRoots\\%s: %w", sid, err)
	}
	if err := key.SetDWordValue("Version", shellRegistrationVersion); err != nil {
		return fmt.Errorf("set Version: %w", err)
	}
	if err := key.SetStringValue("IconOverlays", shellIconOverlays); err != nil {
		return fmt.Errorf("set IconOverlays: %w", err)
	}
	return nil
}

// deleteSyncRootRegistry удаляет только ключи провайдера, чей
// UserSyncRoots\<SID> указывает на данный корень (задача 9.6): ключи
// других корней не трогаются. Отсутствие ключей — успех.
func deleteSyncRootRegistry(root, sid string) error {
	matched, err := syncRootKeysForRoot(root, sid)
	if err != nil {
		return err
	}
	for _, keyPath := range matched {
		if err := registryDeleteTree(registry.CURRENT_USER, keyPath); err != nil {
			return fmt.Errorf("delete sync root key HKCU\\%s: %w", keyPath, err)
		}
	}
	return nil
}

// registryDeleteTree удаляет ключ реестра рекурсивно: registry.DeleteKey
// удаляет только пустые ключи.
func registryDeleteTree(k registry.Key, path string) error {
	key, err := registry.OpenKey(k, path, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	subkeys, err := key.ReadSubKeyNames(-1)
	key.Close()
	if err != nil {
		return err
	}
	for _, sk := range subkeys {
		if err := registryDeleteTree(k, path+`\`+sk); err != nil {
			return err
		}
	}
	return registry.DeleteKey(k, path)
}

// fileSystemOf возвращает имя файловой системы тома, содержащего путь
// (GetVolumeInformation по корню тома).
func fileSystemOf(path string) (string, error) {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return "", fmt.Errorf("path %s has no volume", path)
	}
	volU16, err := windows.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return "", err
	}
	var fsName [windows.MAX_PATH + 1]uint16
	if err := windows.GetVolumeInformation(volU16, nil, 0, nil, nil, nil, &fsName[0], uint32(len(fsName))); err != nil {
		return "", err
	}
	return windows.UTF16ToString(fsName[:]), nil
}
