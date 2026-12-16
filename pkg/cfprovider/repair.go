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

// Ремонт деградировавшего плейсхолдера (change add-clouddrive-repair,
// спека specs/clouddrive-repair/spec.md): при смерти/рестарте провайдера в
// момент негидрированного транзита плейсхолдер деградирует в обычный файл
// с дырами (атрибуты RECALL_ON_DATA_ACCESS|OFFLINE без REPARSE_POINT) —
// такие файлы не открываются, read-intent открытия висят в фильтре
// (спайк 16.12: CfOpenFileWithOplock и CreateFile GENERIC_READ висят,
// проходит только FILE_READ_ATTRIBUTES). Repair — ЧИСТАЯ функция над
// интерфейсом операций RepairOps (design.md): классификация цели до
// изменения, identity (8 байт LE inode) и ожидаемый размер — из индекса
// движка, обезвоживающее преобразование (локальные данные цели
// ОТБРАСЫВАЮТСЯ — какие участки деградировавшего файла целы, а какие
// порваны транзитом, определить нельзя), проверка постусловия
// (плейсхолдер, OnDiskDataSize == 0), опциональный pin. Watchdog пути
// изменения — в CLI-обвязке (cmd): Repair принимает готовый
// context.WithTimeout(RepairWatchdogTimeout) и на истёкшем сроке возвращает
// open_timeout НЕ выходя из процесса; застрявший в фильтре syscall
// прерывает только os.Exit вызывающего процесса (спека «путь изменения
// ограничен по времени») — это позволяет repair_test.go покрывать чистую
// логику без exit. Ничего кроме цели не изменяется; регистрация sync root
// не затрагивается (non-goals).
package cfprovider

import (
	"context"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// RepairWatchdogTimeout — срок watchdog'а всего пути изменения (спека
// «путь изменения ограничен по времени»): CLI строит
// context.WithTimeout на этот срок; по истечении процесс печатает
// error code=open_timeout и завершается (os.Exit убивает застрявший
// системный вызов; консьюмер-апп дополнительно убивает child через 60 c).
const RepairWatchdogTimeout = 30 * time.Second

// FILE_ATTRIBUTE_PINNED/UNPINNED (cfapi.h, 0x80000/0x100000) — CFAPI-биты,
// которых нет в x/sys/windows; используются классификацией (в эффективном
// представлении фильтра REPARSE_POINT не виден — см. шаг 2 Repair).
const (
	fileAttrPinned   = 0x00080000
	fileAttrUnpinned = 0x00100000
)

// repairConvertFlags — обезвоживающий набор CF_CONVERT_FLAGS ремонта
// (design.md «Почему обезвоживающее преобразование»): DEHYDRATE|MARK_IN_SYNC
// — базовый кандидат; рабочий набор фиксирует задача-скачок 0.3 (на
// воспроизведённом корпусе после сброса состояния фильтра ребутом).
// Обезвоживание обязательно: обычное преобразование считает данные на диске
// валидными — дыры стали бы валидными нулями, и гидрация их пропустила бы.
const repairConvertFlags = cfapi.ConvertFlagDehydrate | cfapi.ConvertFlagMarkInSync

// Коды отказов итоговой строки (proposal: грамматика контракта апп↔движок).
const (
	repairCodeOutsideRoot  = "outside_root"
	repairCodeNotFound     = "not_found"
	repairCodeIsDirectory  = "is_directory"
	repairCodeNotDegraded  = "not_degraded"
	repairCodeNotInIndex   = "not_in_index"
	repairCodeSizeMismatch = "size_mismatch"
	repairCodeOpenTimeout  = "open_timeout"
	repairCodeConvert      = "convert_failed"
	repairCodeVerify       = "verify_failed"
	repairCodePin          = "pin_failed"
)

// repairReasonPlaceholder — reason skipped-итога: цель уже плейсхолдер
// (REPARSE_POINT), ремонт не нужен.
const repairReasonPlaceholder = "placeholder"

// RepairOps — операции ремонта, подменяемые в тестах (design.md: логика —
// чистая функция над интерфейсом; CLI собирает реальные операции).
type RepairOps interface {
	// Lstat — атрибуты/размер/тип цели без открытия файла (os.Lstat:
	// Sys() как *syscall.Win32FileAttributeData — FILE_READ_ATTRIBUTES
	// проходит на деградировавшем файле, спайк 16.12).
	Lstat(path string) (attrs uint32, size int64, isDir bool, err error)
	// Lookup — inode и ожидаемый размер из индекса движка (тот же lookup,
	// что `status PATH`: IndexPathJournal + NewIndex + Index.LookupPath).
	// Отсутствие записи/недоступный индекс — ошибка (→ not_in_index).
	// expectedSize < 0 — «размер индексом не задан»: индекс движка хранит
	// только пары inode→путь, поэтому production-ops возвращает -1 и
	// размерные проверки (size_mismatch/verify по size_index) не
	// выполняются; контракт остаётся полным — покрытие фейковыми ops.
	Lookup(path string) (inode uint64, expectedSize int64, err error)
	// Convert — CfConvertToPlaceholder по пути (ConvertToPlaceholderByPath;
	// открывает хендл GENERIC_READ|GENERIC_WRITE — на деградировавшем файле
	// может висеть в фильтре, поэтому под watchdog).
	Convert(path string, identity []byte, flags uint32) error
	// State — постусловие: CF_PLACEHOLDER_STATE, OnDiskDataSize и
	// логический размер (PlaceholderStateByPath +
	// PlaceholderStandardInfoByPath + os.Lstat).
	State(path string) (state uint32, onDisk int64, size int64, err error)
	// Pin — SetPinStateByPath(PINNED) для --pin.
	Pin(path string) error
}

// RepairRequest — цель ремонта: Path — локальный путь файла (апп передаёт
// абсолютный путь под RootPath; относительный CLI разрешает от Root),
// Root — граница sync root, Pin — закрепить после успешного ремонта.
type RepairRequest struct {
	Path string
	Root string
	Pin  bool
}

// RepairResult — итог ремонта (design.md): Verb — ok|skipped|error;
// Code — код отказа (у error), Reason — причина skipped; размеры — для
// size_mismatch (оба) и ok (SizeFile — логический размер, OnDisk —
// OnDiskDataSize).
type RepairResult struct {
	Verb      string
	Code      string
	Reason    string
	SizeIndex int64
	SizeFile  int64
	OnDisk    int64
}

// Repair — путь ремонта (design.md, порядок): 1) граница корня; 2)
// классификация цели по Lstat без открытия файла; 3) identity/размер из
// индекса; 4) обезвоживающее преобразование; 5) постусловие; 6) pin по
// --pin. ctx — watchdog CLI (RepairWatchdogTimeout): перед каждой операцией,
// открывающей файл в фильтре (Convert/State/Pin), проверяется срок; истёкший
// ctx даёт итог open_timeout без вызова операции (сам застрявший syscall
// прерывает только выход процесса — см. заголовок файла). Любой отказ —
// итог error с кодом; ни один шаг, кроме Convert/Pin, цель не изменяет;
// pin при отказе не откатывает преобразование.
func Repair(ctx context.Context, ops RepairOps, req RepairRequest) RepairResult {
	// 1. PATH строго внутри Root (filepath-нормализация,
	// регистронезависимо на Windows — Rel сравнивает компоненты без
	// учёта регистра).
	if !repairPathInsideRoot(req.Path, req.Root) {
		return RepairResult{Verb: "error", Code: repairCodeOutsideRoot}
	}
	// 2. Классификация цели ДО изменения (спека «repair классифицирует
	// цель до изменения»): не существует / каталог / уже плейсхолдер /
	// не деградировавший. Классификация — по pin-битам, НЕ по REPARSE_POINT:
	// в эффективном представлении фильтра (GetFileAttributesEx/os.Lstat/
	// FindFirstFile) REPARSE_POINT и OFFLINE НЕ ВИДНЫ — живьём 16.12 все три
	// API дают «каталог минус 0x400/0x1000» (здоровый плейсхолдер 0x500420
	// каталога виден как 0x100020). Движковые плейсхолдеры несут UNPINNED/
	// PINNED в любом состоянии гидратации; деградация plain-with-holes эти
	// биты стирает (наблюдение 0x401020 каталога), поэтому RECALL без
	// pin-битов = деградировавший.
	attrs, size, isDir, err := ops.Lstat(req.Path)
	if err != nil {
		logger.Warnf("repair %s: lstat: %v", req.Path, err)
		return RepairResult{Verb: "error", Code: repairCodeNotFound}
	}
	if isDir {
		return RepairResult{Verb: "error", Code: repairCodeIsDirectory}
	}
	if attrs&(fileAttrPinned|fileAttrUnpinned) != 0 {
		return RepairResult{Verb: "skipped", Reason: repairReasonPlaceholder}
	}
	if attrs&windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS == 0 {
		return RepairResult{Verb: "error", Code: repairCodeNotDegraded}
	}
	// 3. Identity из индекса движка (8 байт LE inode — тот же формат, что
	// makeCreateInfo); несовпадение фактического размера с ожидаемым —
	// отказ ДО преобразования.
	ino, expectedSize, err := ops.Lookup(req.Path)
	if err != nil {
		logger.Warnf("repair %s: index lookup: %v", req.Path, err)
		return RepairResult{Verb: "error", Code: repairCodeNotInIndex}
	}
	if expectedSize >= 0 && expectedSize != size {
		return RepairResult{Verb: "error", Code: repairCodeSizeMismatch, SizeIndex: expectedSize, SizeFile: size}
	}
	// 4. Обезвоживающее преобразование под watchdog (открытие хендла
	// GENERIC_READ|GENERIC_WRITE на деградировавшем файле может висеть —
	// спайк 16.12; истёкший ctx — open_timeout без вызова).
	if err := ctx.Err(); err != nil {
		logger.Warnf("repair %s: watchdog expired before convert: %v", req.Path, err)
		return RepairResult{Verb: "error", Code: repairCodeOpenTimeout}
	}
	identity := make([]byte, 8)
	binary.LittleEndian.PutUint64(identity, ino)
	if err := ops.Convert(req.Path, identity, repairConvertFlags); err != nil {
		logger.Warnf("repair %s: convert: %v", req.Path, err)
		return RepairResult{Verb: "error", Code: repairCodeConvert}
	}
	// 5. Постусловие (спека «результат ok выдаётся только после проверки
	// постусловия»): плейсхолдер, логический размер равен ожидаемому из
	// индекса (когда задан), OnDiskDataSize == 0.
	if err := ctx.Err(); err != nil {
		logger.Warnf("repair %s: watchdog expired before verify: %v", req.Path, err)
		return RepairResult{Verb: "error", Code: repairCodeOpenTimeout}
	}
	state, onDisk, newSize, err := ops.State(req.Path)
	if err != nil {
		logger.Warnf("repair %s: state: %v", req.Path, err)
		return RepairResult{Verb: "error", Code: repairCodeVerify}
	}
	if state&cfapi.PlaceholderStatePlaceholder == 0 ||
		(expectedSize >= 0 && newSize != expectedSize) ||
		onDisk != 0 {
		logger.Warnf("repair %s: postcondition failed: state=0x%08x size=%d expected=%d on_disk=%d", req.Path, state, newSize, expectedSize, onDisk)
		return RepairResult{Verb: "error", Code: repairCodeVerify}
	}
	res := RepairResult{Verb: "ok", SizeFile: newSize, OnDisk: onDisk}
	// 6. --pin: PINNED только отремонтированного файла; ошибка —
	// pin_failed, преобразование не откатывается.
	if req.Pin {
		if err := ctx.Err(); err != nil {
			logger.Warnf("repair %s: watchdog expired before pin: %v", req.Path, err)
			return RepairResult{Verb: "error", Code: repairCodeOpenTimeout}
		}
		if err := ops.Pin(req.Path); err != nil {
			logger.Warnf("repair %s: pin: %v", req.Path, err)
			return RepairResult{Verb: "error", Code: repairCodePin}
		}
	}
	return res
}

// repairPathInsideRoot — path лежит СТРОГО внутри root (path == root —
// вне): filepath-нормализация обоих путей, Rel — регистронезависимо на
// Windows; выход на другой том — ошибка Rel (вне корня).
func repairPathInsideRoot(path, root string) bool {
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, pathAbs)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// Line — итоговая строка ремонта (спека «итоговая строка»): ровно одна
// строка с префиксом `[progress] repair: `; path — всегда последний токен
// до конца строки и занимает остаток строки, включая пробелы
// (path=<...> без кавычек — остаток строки). size_index/size_file — только
// у size_mismatch.
func (r RepairResult) Line(path string) string {
	switch r.Verb {
	case "ok":
		return fmt.Sprintf("[progress] repair: ok size=%d on_disk=%d path=%s", r.SizeFile, r.OnDisk, path)
	case "skipped":
		return fmt.Sprintf("[progress] repair: skipped reason=%s path=%s", r.Reason, path)
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "[progress] repair: error code=%s", r.Code)
		if r.Code == repairCodeSizeMismatch {
			fmt.Fprintf(&b, " size_index=%d size_file=%d", r.SizeIndex, r.SizeFile)
		}
		fmt.Fprintf(&b, " path=%s", path)
		return b.String()
	}
}
