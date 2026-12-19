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

// Команда ремонта «рассогласованного плейсхолдера» (change
// fix-cfapi-av-scan-stall, design.md «Команда `clouddrive
// repair-inconsistent`»): «зомби» — остатки прерванных гидраций
// (STANDARD-запрос отвечает OnDiskDataSize == 0, а размер выделения
// показывает данные на диске; у здорового дегидратированного плейсхолдера
// выделение 0 — факт F27 proposal). ЧИСТАЯ функция RepairInconsistent над
// интерфейсом операций InconsistentOps (образец — Repair repair.go):
// классификация цели до изменения, доказательства версии backend ДО любой
// мутации (инвариант I7), затем — только с --apply — явная гидратация
// диапазонами HydrateChunk, сверка SHA-256 диска с `hash` backend и
// дегидратация тем же примитивом Dehydrate; ничего не отбрасывается до
// доказательства. Реализация операций — cloudDriveInconsistentOps в
// cmd/clouddrive.go.
package cfprovider

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// InconsistentAllocFloor — порог: дегидратированный по STANDARD-ответу
// плейсхолдер (OnDiskDataSize == 0) логического размера и размера выделения
// не меньше порога — рассогласован: фильтр считает данные отсутствующими,
// диск их держит. Здоровый дегидрированный плейсхолдер такого размера имеет
// выделение 0.
const InconsistentAllocFloor int64 = 64 << 10

// IsInconsistentPlaceholder — предикат класса «рассогласованный
// плейсхолдер»: size/onDisk/alloc — логический размер, OnDiskDataSize и
// размер выделения STANDARD-записи.
func IsInconsistentPlaceholder(size, onDisk, alloc int64) bool {
	return size >= InconsistentAllocFloor && onDisk == 0 && alloc >= InconsistentAllocFloor
}

// InconsistentOps — операции команды ремонта (точка подмены в тестах;
// реальные операции — cloudDriveInconsistentOps в cmd/clouddrive.go).
// Чтения (Lstat, StandardInfo, AllocSize, LookupIndex, BackendList) — до
// первой мутации; мутации (HydrateOpen/Range, Dehydrate) — только с --apply.
type InconsistentOps interface {
	// Lstat — атрибуты, логический размер и тип записи без открытия файла.
	Lstat(path string) (attrs uint32, size int64, isDir bool, err error)
	// StandardInfo — STANDARD-запрос по пути; определённое «не плейсхолдер»
	// даёт (nil, false, nil) (семантика cfapi.StandardInfoOfPath).
	StandardInfo(path string) (info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error)
	// AllocSize — размер выделения записи (FILE_STANDARD_INFO;
	// cfapi.FileAllocationSize).
	AllocSize(path string) (int64, error)
	// LookupIndex — inode и канонический путь (стиль fs) записи индекса;
	// ok == false — записи нет, err — индекс недоступен.
	LookupIndex(path string) (ino uint64, fsPath string, ok bool, err error)
	// BackendList — листинг каталога backend (совпадает с backendLister).
	BackendList(ctx context.Context, dir string) ([]BackendEntry, error)
	// HydrateOpen — открыть файл для гидратации всех его диапазонов одним
	// защищённым хендлом из ЭТОГО процесса (как HydrateOps.Open, change
	// fix-cfapi-cancel-key-aliasing; вне пула воркеров serve).
	HydrateOpen(path string) (HydrateFile, error)
	// BackendSHA256 — SHA-256 содержимого файла backend (`clouddrive hash`).
	BackendSHA256(ctx context.Context, fsPath string) (string, error)
	// LocalSHA256 — SHA-256 гидратированной локальной записи потоком.
	LocalSHA256(path string) (string, error)
	// Dehydrate — примитив дегидратации одной классифицированной цели.
	Dehydrate(ctx context.Context, target DehydrateTarget) DehydrateResult
}

// InconsistentRequest — цель ремонта (образец RepairRequest): Path —
// локальный путь файла, Root — граница sync root, Apply — выполнять ремонт
// (без него — только отчёт), KeepHydrated — после сверки не дегидрировать.
type InconsistentRequest struct {
	Path         string
	Root         string
	Apply        bool
	KeepHydrated bool
}

// InconsistentResult — итог ремонта (образец RepairResult): Verb —
// report|skipped|ok|error; Code — код отказа (у error), Reason — причина
// skipped; Size/OnDisk/Alloc — наблюдение цели; HashVerified — файл
// гидратирован (значение `hydrated=` строки-итога: гидратация выполнена и
// файл ею остался).
type InconsistentResult struct {
	Verb         string
	Code         string
	Reason       string
	Size         int64
	OnDisk       int64
	Alloc        int64
	HashVerified bool
}

// Коды отказов (design.md, закрытый перечень).
const (
	inconsistentCodeOutsideRoot    = "outside_root"
	inconsistentCodeNotFound       = "not_found"
	inconsistentCodeIsDirectory    = "is_directory"
	inconsistentCodeNotPlaceholder = "not_placeholder"
	inconsistentCodeNotInIndex     = "not_in_index"
	inconsistentCodeNotSynced      = "not_synced"
	inconsistentCodeBackendMis     = "backend_mismatch"
	inconsistentCodeHubUnavailable = "hub_unavailable"
	inconsistentCodeUnknown        = "unknown"
	inconsistentCodeHydrateFailed  = "hydrate_failed"
	inconsistentCodeVerifyFailed   = "verify_failed"
	inconsistentCodeHashMismatch   = "hash_mismatch"
	inconsistentCodeDehydrateFail  = "dehydrate_failed"
)

// RepairInconsistent — путь ремонта одной записи (design.md, порядок
// шагов): 1) граница корня и тип записи; 2) класс «рассогласованный» по
// STANDARD-запросу и размеру выделения; 3) identity из индекса; 4)
// синхронность и отсутствие правок; 5) запись backend — та же версия; 6)
// без --apply — отчёт без мутаций (инвариант I7); 7-11) с --apply —
// гидратация диапазонами HydrateChunk (файл одним защищённым хендлом,
// change fix-cfapi-cancel-key-aliasing), верификация OnDiskDataSize, сверка
// SHA-256 с backend, дегидратация примитивом (кроме --keep-hydrated) и
// проверка пост-состояния. Любой отказ после гидратации оставляет файл
// гидратированным (данные на диске — ничего не отброшено); записи backend
// не изменяются. ctx прерывает примитив дегидратации.
func RepairInconsistent(ctx context.Context, ops InconsistentOps, req InconsistentRequest) InconsistentResult {
	// 1. PATH строго внутри Root и запись-файл (repairPathInsideRoot — тот
	// же предикат, что repair/dehydrate).
	if !repairPathInsideRoot(req.Path, req.Root) {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeOutsideRoot}
	}
	attrs, size, isDir, err := ops.Lstat(req.Path)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: lstat: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeNotFound}
	}
	if isDir {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeIsDirectory}
	}
	// 2. Классификация ДО изменения: плейсхолдер, OnDiskDataSize == 0 и
	// выделение не меньше порога; вне класса — skipped reason=consistent.
	info, isPlaceholder, err := ops.StandardInfo(req.Path)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: standard info: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeUnknown}
	}
	if !isPlaceholder {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeNotPlaceholder}
	}
	if info == nil {
		// Нарушение контракта InconsistentOps ((nil, true, …) не предусмотрен
		// семантикой cfapi.StandardInfoOfPath): состояние не доказано.
		return InconsistentResult{Verb: "error", Code: inconsistentCodeUnknown}
	}
	onDisk := int64(info.OnDiskDataSize)
	alloc, err := ops.AllocSize(req.Path)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: allocation size: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeUnknown}
	}
	if !IsInconsistentPlaceholder(size, onDisk, alloc) {
		return InconsistentResult{Verb: "skipped", Reason: "consistent", Size: size, OnDisk: onDisk, Alloc: alloc}
	}
	// 3. Индекс (только чтение): запись и канонический путь — адрес в
	// backend; identity записи — та же инode (гейт #4 примитива).
	ino, fsPath, ok, err := ops.LookupIndex(req.Path)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: index lookup: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeUnknown}
	}
	if !ok {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeNotInIndex}
	}
	if identity := info.FileIdentityBytes(); len(identity) != 8 || binary.LittleEndian.Uint64(identity) != ino {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeUnknown}
	}
	// 4. Синхронность и отсутствие правок (гейт #5 примитива: isUntracked-
	// LocalEdit — нетрекнутая правка наперекор залипшему in-sync).
	inSync := info.InSyncState == cfapi.InSyncStateInSync
	if !inSync || isUntrackedLocalEdit(inSync, int64(info.ModifiedDataSize)) {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeNotSynced}
	}
	// 5. Запись backend — файл того же inode и размера (тот же гейт «версия
	// в backend», что у дегидратации плейсхолдера); листинг недоступен —
	// hub_unavailable.
	entries, err := ops.BackendList(ctx, dehydrateParentDir(fsPath))
	if err != nil {
		logger.Warnf("repair-inconsistent %s: backend list: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeHubUnavailable}
	}
	be, found := backendEntryOf(entries, fsBaseName(fsPath))
	if !found || be.IsDir || be.Inode != ino || be.Size != size {
		return InconsistentResult{Verb: "error", Code: inconsistentCodeBackendMis}
	}
	// 6. Без --apply — отчёт, ни одной мутации (спека «Отчёт без мутаций»).
	if !req.Apply {
		return InconsistentResult{Verb: "report", Size: size, OnDisk: onDisk, Alloc: alloc}
	}
	// 7. Явная гидратация диапазонами HydrateChunk по порядку (тот же
	// профиль, что `clouddrive hydrate`); файл — один защищённый хендл на
	// всю гидратацию, закрываемый ровно одним Close на любом выходе — сразу
	// после последнего диапазона или при отказе диапазона, но всегда ДО
	// последующих шагов: NONE-oplock-хендл гидратации в этом же процессе
	// сломал бы эксклюзивное CfOpenFileWithOplock гейта дегидратации (шаг 10;
	// 0x80070020, add-cfapi-dehydrate-primitive design.md D2); отказ
	// открытия или диапазона — hydrated= печатает фактически измеренное
	// состояние (ревью итерации 2, п. 8): при падении первого диапазона
	// данные на диске отсутствуют — true правомерен только по
	// STANDARD-ответу с полным объёмом.
	hf, err := ops.HydrateOpen(req.Path)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: hydrate open: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeHydrateFailed, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: hydrationMeasured(ops, req.Path, size)}
	}
	closed := false
	closeHandle := func() {
		if closed {
			return
		}
		closed = true
		if cerr := hf.Close(); cerr != nil {
			logger.Warnf("repair-inconsistent %s: hydrate close: %v", req.Path, cerr)
		}
	}
	defer closeHandle() // страховка: любой выход после открытия закрывает хендл
	for off := int64(0); off < size; off += HydrateChunk {
		length := HydrateChunk
		if rest := size - off; rest < length {
			length = rest
		}
		if err := hf.Range(off, length); err != nil {
			logger.Warnf("repair-inconsistent %s: hydrate [%d,%d): %v", req.Path, off, off+length, err)
			closeHandle()
			return InconsistentResult{Verb: "error", Code: inconsistentCodeHydrateFailed, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: hydrationMeasured(ops, req.Path, size)}
		}
	}
	closeHandle() // после последнего диапазона — до шагов 8–11 (дегидратация)
	// 8. Верификация гидратации: OnDiskDataSize == size (STANDARD-запрос).
	hydrated, isPh, err := ops.StandardInfo(req.Path)
	if err != nil || !isPh || hydrated == nil || int64(hydrated.OnDiskDataSize) != size {
		logger.Warnf("repair-inconsistent %s: hydration unverified (err=%v isPlaceholder=%t info=%v)", req.Path, err, isPh, hydrated != nil)
		// Гидратация не доказана — hydrated=false (ревью итерации 2, п. 8:
		// печатается фактически измеренное состояние; true здесь было бы
		// предположением). on_disk — показание неуспешного чтения, если оно
		// получено, иначе прежнее наблюдение.
		onDiskNow := onDisk
		if hydrated != nil {
			onDiskNow = int64(hydrated.OnDiskDataSize)
		}
		return InconsistentResult{Verb: "error", Code: inconsistentCodeVerifyFailed, Size: size, OnDisk: onDiskNow, Alloc: alloc, HashVerified: false}
	}
	// 9. Сверка содержимого: SHA-256 локальных данных == SHA-256 записи
	// backend (`clouddrive hash`); расхождение — файл остаётся
	// гидратированным (данные на диске — ничего не отброшено).
	backendSum, err := ops.BackendSHA256(ctx, fsPath)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: backend sha256: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeHubUnavailable, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: true}
	}
	localSum, err := ops.LocalSHA256(req.Path)
	if err != nil {
		logger.Warnf("repair-inconsistent %s: local sha256: %v", req.Path, err)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeUnknown, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: true}
	}
	if backendSum != localSum {
		logger.Warnf("repair-inconsistent %s: sha256 mismatch (local %s backend %s)", req.Path, localSum, backendSum)
		return InconsistentResult{Verb: "error", Code: inconsistentCodeHashMismatch, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: true}
	}
	// 10. Дегидратация тем же примитивом (D7: update-дегидратация
	// гидратированного in-sync плейсхолдера даёт alloc=0 — F26), кроме
	// --keep-hydrated; отказ — файл остаётся гидратированным и сверенным.
	if !req.KeepHydrated {
		res := ops.Dehydrate(ctx, DehydrateTarget{
			Path:   req.Path,
			FsPath: fsPath,
			Class:  DehydrateClassPlaceholder,
			Attrs:  attrs,
			Size:   size,
			Mtime:  time.Time{},
		})
		if res.Outcome != DehydrateOk {
			code := inconsistentCodeDehydrateFail
			logger.Warnf("repair-inconsistent %s: dehydrate: outcome=%v code=%s", req.Path, res.Outcome, res.Code)
			return InconsistentResult{Verb: "error", Code: code, Size: size, OnDisk: onDisk, Alloc: alloc, HashVerified: true}
		}
		// 11. Пост-состояние: OnDiskDataSize == 0 и выделение 0 (спека
		// «Пост-состояние не достигнуто»); иначе verify_failed. hydrated= и
		// on_disk — фактически измеренное состояние (ревью итерации 2,
		// п. 8): после успешной дегидратации данных на диске нет (false),
		// но при «недостигнутом» пост-состоянии с полным объёмом на диске —
		// true (файл и вправду остался гидратированным).
		post, isPh, err := ops.StandardInfo(req.Path)
		allocPost, aerr := ops.AllocSize(req.Path)
		onDiskPost := int64(0)
		if post != nil {
			onDiskPost = int64(post.OnDiskDataSize)
		}
		if err != nil || !isPh || post == nil || onDiskPost != 0 || aerr != nil || allocPost != 0 {
			logger.Warnf("repair-inconsistent %s: post-state unproven (err=%v isPlaceholder=%t on_disk=%d allocErr=%v alloc=%d)", req.Path, err, isPh, onDiskPost, aerr, allocPost)
			return InconsistentResult{
				Verb: "error", Code: inconsistentCodeVerifyFailed, Size: size,
				OnDisk: onDiskPost, Alloc: allocPost,
				HashVerified: err == nil && isPh && post != nil && onDiskPost == size,
			}
		}
		return InconsistentResult{Verb: "ok", Size: size, OnDisk: 0, Alloc: 0, HashVerified: true}
	}
	// --keep-hydrated: ok сразу после сверки, дегидратации не было; on_disk —
	// гидратированное состояние (верификация шага 8).
	return InconsistentResult{Verb: "ok", Size: size, OnDisk: int64(hydrated.OnDiskDataSize), Alloc: alloc, HashVerified: true}
}

// hydrationMeasured — фактическая гидратированность записи по STANDARD-ответу
// (ревью итерации 2, п. 8): данные на диске в полном объёме; отказ запроса
// или потеря плейсхолдера — «не гидратирован» (не доказано — true не
// печатается).
func hydrationMeasured(ops InconsistentOps, path string, size int64) bool {
	info, isPh, err := ops.StandardInfo(path)
	return err == nil && isPh && info != nil && int64(info.OnDiskDataSize) == size
}

// fsBaseName — имя записи пути в стиле fs (замена filepath.Base, который на
// Windows корректен и для "/"-путей).
func fsBaseName(fsPath string) string {
	if i := strings.LastIndexByte(fsPath, '/'); i >= 0 {
		return fsPath[i+1:]
	}
	return fsPath
}

// inconsistentMarker — префикс строки-итога команды (design.md).
const inconsistentMarker = "[progress] repair-inconsistent: "

// InconsistentFatal — строка фатальной ошибки команды (печатает cmd до
// RepairInconsistent: no_state_dir/state_dir_unavailable/hub_unavailable —
// fail-closed до первой мутации); грамматика строки-итога (`error code=
// hydrated=`) сохраняется.
func InconsistentFatal(code, path string) string {
	return fmt.Sprintf("%serror code=%s hydrated=false path=%s", inconsistentMarker, code, path)
}

// Line — итоговая строка ремонта (спека «repair-inconsistent выводит одну
// строку-итог»): ровно одна строка с префиксом `[progress] repair-
// inconsistent: `; path — всегда последний токен и занимает остаток строки
// (path=<...> без кавычек — остаток строки).
func (r InconsistentResult) Line(path string) string {
	switch r.Verb {
	case "ok":
		return fmt.Sprintf("%sok size=%d on_disk=%d alloc=%d sha256=verified path=%s", inconsistentMarker, r.Size, r.OnDisk, r.Alloc, path)
	case "report":
		return fmt.Sprintf("%sreport size=%d on_disk=%d alloc=%d path=%s", inconsistentMarker, r.Size, r.OnDisk, r.Alloc, path)
	case "skipped":
		return fmt.Sprintf("%sskipped reason=%s path=%s", inconsistentMarker, r.Reason, path)
	default:
		return fmt.Sprintf("%serror code=%s hydrated=%t path=%s", inconsistentMarker, r.Code, r.HashVerified, path)
	}
}
