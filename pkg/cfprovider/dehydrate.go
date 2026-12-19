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

// Примитив дегидратации (change add-cfapi-dehydrate-primitive,
// design.md D1): ЧИСТАЯ функция над интерфейсом операций DehydrateOps —
// логика проверяется на фейках без cldapi.dll (инвариант «Движок
// проверяется без CfAPI»); реальная реализация операций —
// cloudDriveDehydrateOps в cmd/clouddrive.go. Поток: классификация цели →
// гейты безопасности ДО любой мутации («недоказанное состояние = отказ»,
// инвариант I1) → одно из двух действий (обновление плейсхолдера класс P
// или конвертация деградировавшей записи класс G) → верификация эффекта
// по пост-опросу ПО ПУТИ (change fix-cfapi-dehydrate-lazy-open, design.md
// D3: ≤ DehydrateVerifyAttempts чтений с паузой; инвариант I6: ok только
// при in sync и OnDiskDataSize == 0; повторный update — только по
// устойчиво читаемому «гидратирована, in sync, без правок»). Ни удаления,
// ни переименования, ни создания записей (I3 — в DehydrateOps нет таких
// методов); CfDehydratePlaceholder, CfRevertPlaceholder,
// CfCreatePlaceholders, CfHydratePlaceholder не вызываются (I4 — см.
// pkg/cfapi/gate.go). Состояние движка читается из CLI-процесса только
// операциями чтения (I5): индекс — OpenIndexReadOnly, журнал операций —
// LoadPendingOpPaths через os.Open; Journal не инстанцируется (NewJournal
// создаёт каталог и append-хендл).
package cfprovider

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// Бюджет открытия журнала операций читателем (финальное интеграционное
// ревью M1): ошибки совместного доступа Windows (32/5) — файл кратко держит
// писатель (компакция Ack: tmp+rename) либо антивирус — повтор до
// opsJournalOpenAttempts с паузой opsJournalOpenDelay; настоящий отказ
// (нет файла, права, недоступный диск) — ошибка сразу (fail-closed).
const (
	opsJournalOpenAttempts = 3
	opsJournalOpenDelay    = 20 * time.Millisecond
)

// Бюджеты примитива (design.md D10): дефолт исполнителей и предел
// отсутствия прогресса — CLI (dehydrate_cli.go); busy-бюджет открытия
// гейта — бюджет приложения (E2E 30.11: после гидрации exclusive-открытие
// занято до минут); повторов обновления — один (но-оп платформы №2:
// update вернул S_OK без отброса — повтор на новом хендле, design.md D6).
const (
	// DefaultDehydrateParallel — исполнителей целей по умолчанию (как у hydrate).
	DefaultDehydrateParallel = 2
	// DehydrateStallTimeout — предел отсутствия прогресса прогона (у hydrate
	// 2 мин из-за передачи данных; здесь вызовы локальные плюс busy-бюджет 27 с).
	DehydrateStallTimeout = 60 * time.Second
	// DehydrateGateAttempts — повторов открытия эксклюзивного гейта при занятости.
	DehydrateGateAttempts = 10
	// DehydrateGateDelay — пауза между попытками открытия гейта (10 x 3 с ≈ 27 с).
	DehydrateGateDelay = 3 * time.Second
	// DehydrateUpdateAttempts — попыток обновления: успех без эффекта — один
	// повтор на новом хендле, и ТОЛЬКО по устойчиво читаемому «гидратирована,
	// in sync, без правок» (settle, design.md D4 change
	// fix-cfapi-dehydrate-lazy-open); любой иной неуспех пост-опроса —
	// отказ без повторного открытия гейта.
	DehydrateUpdateAttempts = 2
	// DehydrateVerifyAttempts — чтений состояния по пути в пост-опросе после
	// обновления (design.md D3/D6 change fix-cfapi-dehydrate-lazy-open:
	// нечитаемое окно после update — 0x8007017C, занятость — калибруется
	// гейтом S2).
	DehydrateVerifyAttempts = 20
	// DehydrateVerifyDelay — пауза между чтениями пост-опроса (≈19 с ожидания
	// на попытку; в сумме с busy-бюджетом гейта первая попытка бюджетом цели
	// не обрезается: 27 с + 19 с < 50 с, design.md D5).
	DehydrateVerifyDelay = 1 * time.Second
	// DehydrateVerifySettle — чтений подряд «гидратирована, in sync, без
	// правок», после которых допустим единственный повтор обновления на
	// новом хендле (design.md D4).
	DehydrateVerifySettle = 3
	// DehydrateTargetTimeout — бюджет всех пауз одной цели-плейсхолдера
	// (ретраи открытия гейта, паузы пост-опроса) от начала её обработки
	// (design.md D5): больше предельного ожидания первой попытки
	// (27 с + 19 с), меньше DehydrateStallTimeout (60 с) — легитимно медленная
	// цель не даёт ложного error code=stall.
	DehydrateTargetTimeout = 50 * time.Second
)

// Коды исходов примитива (design.md D9, закрытые перечни): skip — запись не
// является целью (код выхода не портит), failed — цель есть запись движка,
// но безопасность не доказана или платформа не выполнила (код выхода 1).
const (
	// skip-причины.
	DehydrateCodeAlreadyDehydrated = "already_dehydrated"
	DehydrateCodeNotPlaceholder    = "not_placeholder"
	DehydrateCodeNotUploaded       = "not_uploaded"
	// failed-коды.
	DehydrateCodeNotInIndex      = "not_in_index"
	DehydrateCodeNotSynced       = "not_synced"
	DehydrateCodeBackendMismatch = "backend_mismatch"
	DehydrateCodeHubUnavailable  = "hub_unavailable"
	DehydrateCodeUnknown         = "unknown"
	DehydrateCodeBusy            = "busy"
	DehydrateCodeOpenFailed      = "open_failed"
	DehydrateCodeUnpinFailed     = "unpin_failed"
	DehydrateCodeUpdateFailed    = "update_failed"
	DehydrateCodeNoEffect        = "no_effect"
	DehydrateCodeConvertFailed   = "convert_failed"
	DehydrateCodeVerifyFailed    = "verify_failed"
	// placeholder_broken — цель с меткой «битый» в broken.journal (стык
	// change fix-cfapi-fetch-fail-fast, design.md D13): облачные слайсы
	// отсутствуют, локальная копия может быть единственной.
	DehydrateCodePlaceholderBroken = "placeholder_broken"
)

// DehydrateClass — класс цели (design.md, таблица A): доказательство полной
// версии в backend строится по-разному.
type DehydrateClass int

const (
	// DehydrateClassPlaceholder — настоящий плейсхолдер (класс P):
	// аттестация фильтра на эксклюзивном хендле (in sync,
	// ModifiedDataSize == 0, identity — inode индекса), сетевого
	// round-trip на файл нет (design.md D4).
	DehydrateClassPlaceholder DehydrateClass = iota
	// DehydrateClassDegraded — деградировавшая запись (класс G):
	// строгое равенство размера и mtime с записью backend (листинг
	// родительского каталога, design.md D4).
	DehydrateClassDegraded
)

// DehydrateOutcome — класс исхода одной цели (design.md D1).
type DehydrateOutcome int

const (
	// DehydrateOk — мутация выполнена, пост-опрос подтвердил эффект.
	DehydrateOk DehydrateOutcome = iota
	// DehydrateSkipDehydrated — данных на диске уже нет (или не было).
	DehydrateSkipDehydrated
	// DehydrateSkipNotPlaceholder — обычный файл / чужая reparse-запись.
	DehydrateSkipNotPlaceholder
	// DehydrateSkipNotUploaded — выгрузка ожидает hub (класс N-выгрузка).
	DehydrateSkipNotUploaded
	// DehydrateFailed — отказ: безопасность не доказана или платформа не
	// выполнила (Code — причина из перечня failed-кодов).
	DehydrateFailed
)

// DehydrateTarget — цель из классификации (design.md D1): путь, класс и
// наблюдение по пути (атрибуты, размер, mtime). FsPath — путь записи в
// стиле fs, производимый классификацией от корня; inode и канонический путь
// записи индекса примитив перечитывает сам через DehydrateOps.LookupIndex —
// авторитетно состояние на момент мутации (гейт #4 design.md B).
type DehydrateTarget struct {
	Path   string         // локальный путь цели
	FsPath string         // путь записи в стиле fs ("/a/b") — адрес в backend/журнале
	Class  DehydrateClass // класс (placeholder | degraded)
	Attrs  uint32         // атрибуты наблюдения классификации
	Size   int64          // логический размер
	Mtime  time.Time      // время модификации наблюдения
}

// DehydrateResult — исход примитива для одной цели (design.md D1): Outcome,
// Code — причина отказа/пропуска, Size — логический размер цели.
type DehydrateResult struct {
	Outcome DehydrateOutcome
	Code    string
	Size    int64
}

// DehydrateOps — операции примитива дегидратации (точка подмены в тестах;
// design.md D1; реальная реализация — cloudDriveDehydrateOps в
// cmd/clouddrive.go).
type DehydrateOps interface {
	// Lstat — атрибуты (GetFileAttributesEx), логический размер, mtime и тип
	// записи без открытия файла (FILE_READ_ATTRIBUTES проходит и на
	// деградировавшей записи — design.md D7).
	Lstat(path string) (attrs uint32, size int64, mtime time.Time, isDir bool, err error)
	// StandardInfo — STANDARD-запрос по пути; определённое «не плейсхолдер»
	// даёт (nil, false, nil) (семантика cfapi.StandardInfoOfPath).
	StandardInfo(path string) (info *cfapi.CFPlaceholderStandardInfo, isPlaceholder bool, err error)
	// LookupIndex — inode и канонический путь (стиль fs) записи индекса;
	// ok == false — записи нет, err — индекс недоступен.
	LookupIndex(path string) (ino uint64, fsPath string, ok bool, err error)
	// HasPendingOp — журнал операций содержит неисполненную операцию по пути.
	// In-memory-чтение: операций файловой системы не порождает.
	HasPendingOp(fsPath string) bool
	// BackendList — листинг каталога backend (совпадает с backendLister:
	// реализация — cfprovider.NewBackendFS).
	BackendList(ctx context.Context, dir string) ([]BackendEntry, error)
	// OpenGate — эксклюзивный oplock-хендл цели (EXCLUSIVE|WRITE_ACCESS,
	// design.md D2).
	OpenGate(path string) (DehydrateGate, error)
	// Convert — CfConvertToPlaceholder по пути (файлы; как RepairOps.Convert).
	Convert(path string, identity []byte, flags uint32) error
}

// DehydrateGate — диапазон жизни одного открытия цели (design.md D1 change
// fix-cfapi-dehydrate-lazy-open): пока держится oplock гейта, читается
// состояние цели и выполняются снятие pin и обновление; на хендле гейта —
// только мутации и закрытие CfCloseHandle (ProtectedHandle, change
// fix-cfapi-av-scan-stall).
type DehydrateGate interface {
	// Snapshot — STANDARD-запрос состояния цели ПОД oplock гейта: отдельным
	// запросным хендлом (FILE_READ_ATTRIBUTES, полный совместный доступ),
	// не хендлом гейта (change fix-cfapi-dehydrate-lazy-open, design.md D1).
	Snapshot() (*cfapi.CFPlaceholderStandardInfo, error)
	// SetUnpinned — CfSetPinState(UNPINNED) на хендле гейта.
	SetUnpinned() error
	// UpdateDehydrate — CfUpdatePlaceholder(DEHYDRATE|MARK_IN_SYNC) на хендле.
	UpdateDehydrate() error
	// Close — закрыть хендл (мутация в перечне I1).
	Close()
}

// dehydrateBlocker — необязательный стык: источник запрета дегидратации по
// пути (persistent-маркер битого плейсхолдера, design.md D11). Реализация:
// реестр битых плейсхолдеров (broken.go); код причины —
// DehydrateCodePlaceholderBroken.
type dehydrateBlocker interface {
	Blocked(fsPath string) (reason string, blocked bool)
}

// degradedAttrs — признак деградации тот же, что в Repair (repair.go:179-184):
// RECALL_ON_DATA_ACCESS без pin-битов (деградация стирает pin-биты; в
// эффективном представлении фильтра REPARSE_POINT не виден — комментарий
// Repair). fileAttrPinned/fileAttrUnpinned объявлены в repair.go.
func degradedAttrs(attrs uint32) bool {
	return attrs&windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS != 0 &&
		attrs&(fileAttrPinned|fileAttrUnpinned) == 0
}

// sameVersionStrict — строгое равенство версии записи backend (размер,
// секунды и наносекунды mtime), как sameAsBackendEntry (ingest.go:2008);
// консервативнее допуска freshMtimeSlack (design.md D4).
func sameVersionStrict(size int64, mtime time.Time, be BackendEntry) bool {
	return !be.IsDir && size == be.Size &&
		mtime.Unix() == be.MtimeSec && uint32(mtime.Nanosecond()) == be.MtimeNsec
}

// DehydrateFsPath — путь записи в стиле fs ("/a/b") по локальному пути под
// корнем sync root (тот же пересчёт, что cloudDriveRepairOps.Lookup и
// cloudDriveStatusPath; единая точка для примитива и CLI-обвязки cmd).
func DehydrateFsPath(root, localPath string) string {
	rel, err := filepath.Rel(root, localPath)
	if err != nil || rel == "." {
		return "/"
	}
	return "/" + filepath.ToSlash(rel)
}

// dehydrateIdentity — провайдерская идентичность записи: 8 байт LE inode
// (тот же формат, что makeCreateInfo/Repair).
func dehydrateIdentity(ino uint64) []byte {
	identity := make([]byte, 8)
	binary.LittleEndian.PutUint64(identity, ino)
	return identity
}

// dehydrateParentDir — родительский каталог пути в стиле fs для листинга
// backend (корень записи верхнего уровня — "/").
func dehydrateParentDir(fsPath string) string {
	dir := filepath.ToSlash(filepath.Dir(fsPath))
	if dir == "." {
		return "/"
	}
	return dir
}

// openOpsJournalShared — хендл чтения журнала операций с ПОЛНЫМ совместным
// доступом (READ|WRITE|DELETE) через windows.CreateFile (финальное ревью
// M1): os.Open не даёт FILE_SHARE_DELETE, и rename компакции писателя под
// таким хендлом отказывает («Access is denied»). Отсутствует файл —
// (nil, fs.ErrNotExist) — LoadPendingOpPaths отвечает пустым набором.
// Отказы 32/5 — до opsJournalOpenAttempts попыток с паузой; прочие —
// ошибка сразу.
func openOpsJournalShared(path string) (*os.File, error) {
	var err error
	for attempt := 1; attempt <= opsJournalOpenAttempts; attempt++ {
		var h windows.Handle
		h, err = windows.CreateFile(windows.StringToUTF16Ptr(path),
			windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			return os.NewFile(uintptr(h), path), nil
		}
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil, fs.ErrNotExist
		}
		if !isWindowsSharingErr(err) {
			return nil, err
		}
		if attempt < opsJournalOpenAttempts {
			time.Sleep(opsJournalOpenDelay)
		}
	}
	return nil, err
}

// LoadPendingOpPaths читает журнал операций ops.journal каталога состояния
// ТОЛЬКО НА ЧТЕНИЕ (design.md B): без создания файла и без append-хендла —
// openOpsJournalShared (FILE_SHARE_DELETE: компакция писателя — rename —
// проходит под открытым read-хендлом; короткий ретрай на 32/5, финальное
// ревью M1), разбор JournalOp (формат journal.go:83-90), ключ —
// строки.ToLower(op.Path) (Windows-семантика). Отсутствует файл — пустой
// набор, nil; оборванная последняя строка пропускается (та же терпимость,
// что Journal.load, journal.go:161-200 — падение могло оборвать запись).
// Journal не инстанцируется.
func LoadPendingOpPaths(stateDir string) (map[string]bool, error) {
	path := filepath.Join(stateDir, opsJournalName)
	f, err := openOpsJournalShared(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, nil
		}
		return nil, fmt.Errorf("cfprovider: open ops journal %s: %w", path, err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	pending := make(map[string]bool)
	for scanner.Scan() {
		line++
		var op JournalOp
		if err := json.Unmarshal(scanner.Bytes(), &op); err != nil {
			logger.Warnf("ops journal %s line %d is not valid JSON, skipping: %v", path, line, err)
			continue
		}
		if op.Type == "" || op.Path == "" {
			logger.Warnf("ops journal %s line %d has no type/path, skipping", path, line)
			continue
		}
		pending[strings.ToLower(op.Path)] = true
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("cfprovider: scan ops journal %s: %w", path, err)
	}
	return pending, nil
}

// dehydrateRefused — итог отказа цели (design.md D9: любой недоказанный
// исход — отказ с явной причиной, инвариант I10).
func dehydrateRefused(target DehydrateTarget, code string) DehydrateResult {
	return DehydrateResult{Outcome: DehydrateFailed, Code: code, Size: target.Size}
}

// dehydrateSkipOutcome — класс исхода по skip-причине.
func dehydrateSkipOutcome(reason string) DehydrateOutcome {
	switch reason {
	case DehydrateCodeAlreadyDehydrated:
		return DehydrateSkipDehydrated
	case DehydrateCodeNotUploaded:
		return DehydrateSkipNotUploaded
	default:
		return DehydrateSkipNotPlaceholder
	}
}

// dehydrateClassifyFile — классификация одной записи при обходе (design.md,
// таблица A): по наблюдению Lstat и STANDARD-запросу решается, является ли
// запись целью, и каким классом. Непустая skip-причина — запись не является
// целью; err — жёсткая ошибка чтения состояния (не определённого «не
// плейсхолдер») — исход unknown. path — локальный путь (STANDARD-запрос),
// fsPath — путь записи в стиле fs (проверка журнала операций для
// plain-записей).
func dehydrateClassifyFile(ops DehydrateOps, path, fsPath string, attrs uint32, size int64) (DehydrateClass, string, error) {
	// Символьная ссылка / чужая reparse-запись: REPARSE_POINT без
	// RECALL_ON_DATA_ACCESS — не плейсхолдер и не деградировавшая; ответ
	// определённый, STANDARD-запрос не нужен (design.md, таблица A).
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 && attrs&windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS == 0 {
		return 0, DehydrateCodeNotPlaceholder, nil
	}
	info, isPlaceholder, err := ops.StandardInfo(path)
	if err != nil {
		return 0, "", err
	}
	if isPlaceholder && info == nil {
		// Нарушение контракта DehydrateOps ((nil, true, …) не предусмотрен
		// семантикой cfapi.StandardInfoOfPath): состояние не прочитано —
		// защитная проверка вместо разыменования nil.
		return 0, "", fmt.Errorf("cfprovider: StandardInfo(%s) reported placeholder without info", path)
	}
	if isPlaceholder {
		// Уже дегидратирован: данных на диске нет или логический размер 0 —
		// отбрасывать нечего (design.md, таблица A).
		if size == 0 || info.OnDiskDataSize == 0 {
			return 0, DehydrateCodeAlreadyDehydrated, nil
		}
		return DehydrateClassPlaceholder, "", nil
	}
	// Порядок проверок plain-записей (design.md, таблица A): ожидающая
	// выгрузка → признак деградации → индекс (индекс проверяет примитив).
	if ops.HasPendingOp(fsPath) {
		return 0, DehydrateCodeNotUploaded, nil
	}
	if degradedAttrs(attrs) {
		return DehydrateClassDegraded, "", nil
	}
	return 0, DehydrateCodeNotPlaceholder, nil
}

// Dehydrate — примитив дегидратации для одной классифицированной цели
// (design.md, Execution Flow): гейты безопасности до любой мутации (I1),
// затем действие (обновление плейсхолдера класс P / конвертация
// деградировавшей записи класс G), затем верификация эффекта по пост-опросу
// по пути (I6). ctx прерывает busy-паузу открытия гейта и паузы пост-опроса;
// отменённый ctx — отказ unknown (исполнитель прогона не печатает строку
// отменённой цели). Ожидания цели-плейсхолдера ограничены
// DehydrateTargetTimeout (I10, design.md D5 change
// fix-cfapi-dehydrate-lazy-open).
func Dehydrate(ctx context.Context, ops DehydrateOps, target DehydrateTarget) DehydrateResult {
	// D13 — стык маркера «битого» плейсхолдера (change fix-cfapi-fetch-fail-fast):
	// до гейтов и любых операций цели; реализация стыка — реестр битых
	// плейсхолдеров (broken.go), код причины — DehydrateCodePlaceholderBroken.
	if blocker, ok := ops.(dehydrateBlocker); ok {
		if reason, blocked := blocker.Blocked(target.FsPath); blocked {
			return DehydrateResult{Outcome: DehydrateFailed, Code: reason, Size: target.Size}
		}
	}
	switch target.Class {
	case DehydrateClassPlaceholder:
		return dehydratePlaceholder(ctx, ops, target)
	case DehydrateClassDegraded:
		return dehydrateDegraded(ctx, ops, target)
	default:
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
}

// dehydratePlaceholder — класс P (design.md, Execution Flow change
// fix-cfapi-dehydrate-lazy-open D4): по пути — запись-файл-плейсхолдер,
// известная индексу (гейты #2-#4 — дешевле повторов гейта); на эксклюзивном
// хендле — перечитанное состояние (гейты #5-#7), затем unpin при
// необходимости и обновление; верификация — пост-опрос по пути
// (verifyDehydrated, design.md D3). Повтор — только по устойчиво читаемому
// «гидратирована, in sync, без правок» (settle), один, на новом хендле, с
// полным прохождением гейтов; любой иной неуспех опроса — отказ БЕЗ
// повторного открытия гейта (нечитаемое состояние и уже дегидрированная
// запись повторное эксклюзивное открытие с WRITE_ACCESS не получают).
// Все паузы цели (ретраи открытия гейта, паузы опроса) ограничены
// dehydrateTargetTimeout от начала обработки (design.md D5).
func dehydratePlaceholder(ctx context.Context, ops DehydrateOps, target DehydrateTarget) DehydrateResult {
	// Гейты по пути (design.md B #2-#3): запись — файл, плейсхолдерность.
	if _, _, _, isDir, err := ops.Lstat(target.Path); err != nil || isDir {
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	info, isPlaceholder, err := ops.StandardInfo(target.Path)
	if err != nil {
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	if isPlaceholder && info == nil {
		// Нарушение контракта DehydrateOps (см. dehydrateClassifyFile):
		// состояние не доказано — отказ unknown вместо разыменования nil.
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	if !isPlaceholder {
		return DehydrateResult{Outcome: dehydrateSkipOutcome(DehydrateCodeNotPlaceholder), Code: DehydrateCodeNotPlaceholder, Size: target.Size}
	}
	if target.Size == 0 || info.OnDiskDataSize == 0 {
		return DehydrateResult{Outcome: dehydrateSkipOutcome(DehydrateCodeAlreadyDehydrated), Code: DehydrateCodeAlreadyDehydrated, Size: target.Size}
	}
	// Гейт #4: запись известна индексу — inode источник сверки identity,
	// канонический путь — адрес в журнале операций.
	ino, fsPath, ok, err := ops.LookupIndex(target.Path)
	if err != nil {
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	if !ok {
		return dehydrateRefused(target, DehydrateCodeNotInIndex)
	}
	// Бюджет пауз цели (design.md D5): больше предельного ожидания первой
	// попытки (busy-бюджет гейта + опрос), меньше DehydrateStallTimeout —
	// легитимно медленная цель не даёт ложного error code=stall.
	tctx, cancel := context.WithTimeout(ctx, dehydrateTargetTimeout)
	defer cancel()
	for attempt := 1; attempt <= DehydrateUpdateAttempts; attempt++ {
		gate, code, gerr := openDehydrateGateWithRetry(ctx, tctx, ops, target.Path)
		if gerr != nil {
			// ctx отменён в паузе busy-бюджета (tctx наследует ctx).
			return dehydrateRefused(target, DehydrateCodeUnknown)
		}
		if code != "" {
			// busy (в том числе по истечении бюджета цели) | open_failed.
			return dehydrateRefused(target, code)
		}
		refusal, updated := dehydrateGatePhase(ops, gate, target, ino, fsPath)
		gate.Close() // CfCloseHandle — ProtectedHandle (change fix-cfapi-av-scan-stall)
		if !updated {
			return refusal
		}
		verify := verifyDehydrated(ctx, tctx, ops, target) // design.md D3
		if !verify.retry || attempt == DehydrateUpdateAttempts {
			return verify.result
		}
		if ctx.Err() != nil {
			// Прогон отменён между опросом и повтором (settle-чтение могло
			// завершить опрос одновременно с отменой): исход повторного
			// обновления не доказан — unknown (исполнитель прогона не
			// печатает строку отменённой цели).
			return dehydrateRefused(target, DehydrateCodeUnknown)
		}
		if tctx.Err() != nil {
			// Бюджет цели истёк к моменту повтора (settle-опрос завершился
			// одновременно с истечением): no_effect уже доказан чтениями —
			// повтор на новом хендле не начинается.
			return verify.result
		}
		// Но-оп платформы №2 (update вернул успех без отброса — settle-опрос
		// доказал): единственный повтор на новом хендле, с полным прохождением
		// гейтов (dehydrateGatePhase перечитывает состояние).
		logger.Debugf("dehydrate %s: update without effect; single retry on a new handle", target.Path)
	}
	return dehydrateRefused(target, DehydrateCodeNoEffect)
}

// dehydrateVerify — итог пост-опроса: result — исход цели, retry — опрос
// устойчиво показал «плейсхолдер in sync без правок, данные на диске», то
// есть обновление не дало эффекта и допустим один повтор на новом хендле
// (result на этот случай — no_effect для последней попытки).
type dehydrateVerify struct {
	result DehydrateResult
	retry  bool
}

// verifyDehydrated — пост-опрос состояния цели по пути после обновления
// (design.md D3 change fix-cfapi-dehydrate-lazy-open): ok — плейсхолдер
// in sync с OnDiskDataSize == 0 (I6); нечитаемое состояние (ошибка чтения,
// в том числе 0x8007017C, (nil, true, nil)), запись-не-плейсхолдер и
// дегидрированная-не-in-sync повторного update НЕ получают — verify_failed;
// правка после обновления — not_synced без повтора; dehydrateVerifySettle
// чтений подряд «гидратирована, in sync, без правок» — retry; исчерпание
// чтений или бюджета цели без settle — verify_failed (диагностика D7 —
// Warn с числом чтений и последней ошибкой); отмена ctx прогона в паузе —
// unknown.
func verifyDehydrated(ctx, tctx context.Context, ops DehydrateOps, target DehydrateTarget) dehydrateVerify {
	verifyFailed := dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeVerifyFailed)}
	clean, unreadable, reads := 0, 0, 0
	var lastErr error
	exhausted := false
	for !exhausted {
		info, isPh, err := ops.StandardInfo(target.Path)
		reads++
		switch {
		case err != nil || (isPh && info == nil):
			// Нечитаемое состояние (ошибка чтения или нарушение контракта
			// ops): опрос продолжается до бюджета — эффект может проявиться
			// с задержкой (нечитаемое окно после update, факт 3 стенда).
			unreadable++
			clean = 0
			lastErr = err
			if err == nil {
				lastErr = fmt.Errorf("cfprovider: StandardInfo(%s) reported placeholder without info", target.Path)
			}
		case !isPh:
			// Определённое «не плейсхолдер» после обновления: эффект не
			// доказан, повторное открытие гейта недопустимо.
			return verifyFailed
		case info.OnDiskDataSize == 0:
			if info.InSyncState != cfapi.InSyncStateInSync {
				return verifyFailed
			}
			if unreadable > 0 {
				logger.Debugf("dehydrate %s: state readable after %d unreadable read(s)", target.Path, unreadable)
			}
			return dehydrateVerify{result: DehydrateResult{Outcome: DehydrateOk, Size: target.Size}}
		case info.InSyncState != cfapi.InSyncStateInSync || info.ModifiedDataSize > 0:
			// Правка после обновления: тот же смысл, что у гейта #5 — цель
			// изменилась после мутации; отказ без открытия гейта.
			return dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeNotSynced)}
		default:
			// Гидратирована, in sync, без правок — кандидат на но-оп:
			// settle-счётчик устойчивого «без эффекта».
			clean++
		}
		if clean >= dehydrateVerifySettle {
			return dehydrateVerify{retry: true, result: dehydrateRefused(target, DehydrateCodeNoEffect)}
		}
		if reads >= dehydrateVerifyAttempts {
			exhausted = true
			continue
		}
		timer := time.NewTimer(dehydrateVerifyDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeUnknown)}
		case <-tctx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return dehydrateVerify{result: dehydrateRefused(target, DehydrateCodeUnknown)}
			}
			exhausted = true // бюджет цели истёк в опросе — как исчерпание опроса
		case <-timer.C:
		}
	}
	logger.Warnf("dehydrate %s: effect unproven after %d read(s) (%d unreadable): %v", target.Path, reads, unreadable, lastErr)
	return verifyFailed
}

// dehydrateGatePhase — гейты и действие на одном хендле гейта (design.md,
// Execution Flow класс P): снимок состояния ПОД oplock гейта — запросным
// хендлом по пути (design.md B #5, D1 change fix-cfapi-dehydrate-lazy-open),
// identity/in-sync/ожидающая операция, unpin для PINNED, обновление.
// Возврат updated=true — обновление выполнено (вызывающий закрывает гейт и
// верифицирует); иначе — итог отказа.
func dehydrateGatePhase(ops DehydrateOps, gate DehydrateGate, target DehydrateTarget, ino uint64, fsPath string) (DehydrateResult, bool) {
	snap, err := gate.Snapshot()
	if err != nil {
		return dehydrateRefused(target, DehydrateCodeUnknown), false
	}
	if snap == nil {
		// Нарушение контракта DehydrateGate (nil без ошибки) — состояние не
		// прочитано: отказ вместо разыменования nil.
		return dehydrateRefused(target, DehydrateCodeUnknown), false
	}
	// Гейт #4: identity — 8 байт LE inode записи индекса (design.md,
	// таблица A; сценарий «Идентичность не доказана»).
	identity := snap.FileIdentityBytes()
	if len(identity) != 8 || binary.LittleEndian.Uint64(identity) != ino {
		return dehydrateRefused(target, DehydrateCodeUnknown), false
	}
	// Гейт #5: in sync и ModifiedDataSize == 0 (isUntrackedLocalEdit,
	// freshness.go — нетрекнутая правка наперекор залипшему in-sync).
	inSync := snap.InSyncState == cfapi.InSyncStateInSync
	if !inSync || isUntrackedLocalEdit(inSync, snap.ModifiedDataSize) {
		return dehydrateRefused(target, DehydrateCodeNotSynced), false
	}
	// Гейт #6: нет ожидающей операции по пути (журнал операций, только чтение).
	if ops.HasPendingOp(fsPath) {
		return dehydrateRefused(target, DehydrateCodeNotSynced), false
	}
	// Снятие pin — только PINNED и только после гейтов на этом хендле
	// (спека «снимает pin после гейтов»); re-pin после дегидратации не
	// выполняется.
	if snap.PinState == cfapi.PinStatePinned {
		if err := gate.SetUnpinned(); err != nil {
			return dehydrateRefused(target, DehydrateCodeUnpinFailed), false
		}
	}
	// Обновление без метаданных и диапазонов (design.md D3); отказ —
	// update_failed без повторного вызова (спека «дегидратирует обновлением»).
	if err := gate.UpdateDehydrate(); err != nil {
		return dehydrateRefused(target, DehydrateCodeUpdateFailed), false
	}
	return DehydrateResult{}, true
}

// dehydrateDegraded — класс G (design.md, Execution Flow): без гейт-хендла
// (D7 — на деградировавшей записи CfOpenFileWithOplock висит): повторный
// Lstat против наблюдения классификации (гейт #9), строгое равенство с
// записью backend (гейт #8), затем конвертация с identity из индекса и
// верификация постусловия.
func dehydrateDegraded(ctx context.Context, ops DehydrateOps, target DehydrateTarget) DehydrateResult {
	// Гейт #9: запись не изменилась с классификации (атрибуты, размер, mtime).
	attrs, size, mtime, isDir, err := ops.Lstat(target.Path)
	if err != nil || isDir || attrs != target.Attrs || size != target.Size || !mtime.Equal(target.Mtime) {
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	// Признак деградации обязателен: обычный файл — не цель примитива
	// (сценарий «Обычный файл»).
	if !degradedAttrs(attrs) {
		return DehydrateResult{Outcome: dehydrateSkipOutcome(DehydrateCodeNotPlaceholder), Code: DehydrateCodeNotPlaceholder, Size: target.Size}
	}
	// Гейт #4: запись известна индексу (inode — источник identity).
	ino, fsPath, ok, err := ops.LookupIndex(target.Path)
	if err != nil {
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	if !ok {
		return dehydrateRefused(target, DehydrateCodeNotInIndex)
	}
	// Гейт #8: backend хранит ту же версию (листинг родительского каталога,
	// строгое равенство размера и mtime — design.md D4). Иное — отказ:
	// hub недоступен / запись расходится.
	entries, err := ops.BackendList(ctx, dehydrateParentDir(fsPath))
	if err != nil {
		return dehydrateRefused(target, DehydrateCodeHubUnavailable)
	}
	be, found := backendEntryOf(entries, filepath.Base(fsPath))
	if !found || !sameVersionStrict(size, mtime, *be) {
		return dehydrateRefused(target, DehydrateCodeBackendMismatch)
	}
	// Повторная проверка наблюдения непосредственно перед мутацией: листинг
	// backend — сетевой round-trip, за это время запись могла измениться;
	// окно TOCTOU сужается до конвертации (гейт #9 design.md B).
	if attrs2, size2, mtime2, isDir2, lerr := ops.Lstat(target.Path); lerr != nil || isDir2 ||
		attrs2 != target.Attrs || size2 != target.Size || !mtime2.Equal(target.Mtime) {
		return dehydrateRefused(target, DehydrateCodeUnknown)
	}
	// Конвертация с identity 8 байт LE inode индекса и флагами
	// DEHYDRATE|MARK_IN_SYNC (спека «восстанавливает деградировавшую запись
	// конвертацией»); отказ — convert_failed без повтора.
	if err := ops.Convert(target.Path, dehydrateIdentity(ino), cfapi.ConvertFlagDehydrate|cfapi.ConvertFlagMarkInSync); err != nil {
		return dehydrateRefused(target, DehydrateCodeConvertFailed)
	}
	// Верификация (design.md C): плейсхолдер in sync с OnDiskDataSize == 0,
	// допусловия конвертации: identity равна inode индекса, логический
	// размер тот же.
	post, isPh, err := ops.StandardInfo(target.Path)
	// post == nil при isPh — нарушение контракта ops: постусловие не доказано.
	if err != nil || !isPh || post == nil || post.InSyncState != cfapi.InSyncStateInSync || post.OnDiskDataSize != 0 {
		return dehydrateRefused(target, DehydrateCodeVerifyFailed)
	}
	if identity := post.FileIdentityBytes(); len(identity) != 8 || binary.LittleEndian.Uint64(identity) != ino {
		return dehydrateRefused(target, DehydrateCodeVerifyFailed)
	}
	if _, newSize, _, newIsDir, lerr := ops.Lstat(target.Path); lerr != nil || newIsDir || newSize != target.Size {
		return dehydrateRefused(target, DehydrateCodeVerifyFailed)
	}
	return DehydrateResult{Outcome: DehydrateOk, Size: target.Size}
}

// backendEntryOf — запись каталога backend по имени (без учёта регистра —
// Windows-семантика имен).
func backendEntryOf(entries []BackendEntry, name string) (*BackendEntry, bool) {
	for i := range entries {
		if strings.EqualFold(entries[i].Name, name) {
			return &entries[i], true
		}
	}
	return nil, false
}

// Параметры бюджетов ожиданий: значения по умолчанию — экспортированные
// константы (busy-бюджет гейта — DehydrateGateAttempts/DehydrateGateDelay,
// design.md D2; пост-опрос и бюджет цели — DehydrateVerifyAttempts/
// DehydrateVerifyDelay/DehydrateVerifySettle/DehydrateTargetTimeout,
// design.md D3/D5/D6 change fix-cfapi-dehydrate-lazy-open); переменные —
// точка подмены в тестах (мгновенная пауза, сжатый бюджет), чтобы логика
// бюджетов проверялась без реальных пауз. Беспараллельные тесты меняют их
// до запуска примитива и восстанавливают.
var (
	dehydrateGateAttempts   = DehydrateGateAttempts
	dehydrateGateDelay      = DehydrateGateDelay
	dehydrateVerifyAttempts = DehydrateVerifyAttempts
	dehydrateVerifyDelay    = DehydrateVerifyDelay
	dehydrateVerifySettle   = DehydrateVerifySettle
	dehydrateTargetTimeout  = DehydrateTargetTimeout
)

// openDehydrateGateWithRetry — открытие эксклюзивного гейта с busy-бюджетом
// (design.md D2) И бюджетом цели tctx (design.md D5 change
// fix-cfapi-dehydrate-lazy-open): sharing violation / cloud file in use —
// повтор до dehydrateGateAttempts (дефолт DehydrateGateAttempts) с паузой
// dehydrateGateDelay (дефолт DehydrateGateDelay); истечение tctx в
// занятости — busy; отмена ctx прогона — ctx.Err(); иная ошибка —
// open_failed без повтора; исчерпанный busy-бюджет — busy.
func openDehydrateGateWithRetry(ctx, tctx context.Context, ops DehydrateOps, path string) (DehydrateGate, string, error) {
	for attempt := 1; ; attempt++ {
		gate, err := ops.OpenGate(path)
		if err == nil {
			return gate, "", nil
		}
		if !cfapi.IsSharingOrInUse(err) {
			return nil, DehydrateCodeOpenFailed, nil
		}
		if attempt >= dehydrateGateAttempts {
			return nil, DehydrateCodeBusy, nil
		}
		timer := time.NewTimer(dehydrateGateDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "", ctx.Err()
		case <-tctx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return nil, "", ctx.Err() // отмена прогона: tctx наследует ctx
			}
			return nil, DehydrateCodeBusy, nil // бюджет цели истёк в занятости
		case <-timer.C:
		}
	}
}
