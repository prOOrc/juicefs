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

// Пул выгрузки (design.md D8/D9, задачи 5.2–5.5): локальные изменения
// (новые файлы и изменённые плейсхолдеры) передаются в backend после
// закрытия файла. Источники заданий два: очередь NOTIFY_FILE_CLOSE_COMPLETION
// диспетчера (плейсхолдер-операции) и watcher ReadDirectoryChangesW
// (watcher.go — основной детектор plain-файлов после живой трассировки 27.11,
// design.md U6). Оба сходятся в классификацию (задача 5.2): путь через
// fsPathOf, состояние через PlaceholderState — плейсхолдер in-sync и
// каталоги игнорируются, прочее ставится в коалисер. Коалисер объединяет
// задания по пути с задержкой 2 с (задача 5.4; часы injectable — тесты).
// Пул воркеров (по умолчанию 2) выгружает: локальный файл читается os.Open,
// содержимое пишется в backend через write-API pkg/fs порциями не больше
// BlockSize из format, Truncate доводит длину, Flush — атомарное
// подтверждение версии (write-back выключен, задача 5.5); ТОЛЬКО после
// успешного Flush локальный user-файл заменяется дегидратированным
// плейсхолдером (U18-α replace-after-upload): конверсия user-файла из
// подключённого serve-процесса отвергается фильтром (INVALID_REQUEST при
// population=ALWAYS_FULL, живой ретест 27.11), поэтому имя удаляется и
// пересоздаётся createEntry-примитивом walk (design.md D6.4 — на своих
// файлах конверсия доказана): identity = inode backend, DEHYDRATE|MARK_IN_SYNC
// (контент идентичен только что выгруженному backend-у; гидрация при
// доступе — пул этапа 3). Инвариант (design.md D8, уточнение U18-α):
// локальный user-файл не теряется ДО успешного Flush; после Flush он
// заменяется дегидратированным плейсхолдером. Изменённый плейсхолдер
// помечается in-sync (CfSetInSyncState; inSync=TrackNone при регистрации —
// состояние переключает провайдер).
//
// Распространение пользовательских операций (этап 6, задачи 6.1–6.2,
// design.md D5/D9): удаление, переименование и создание каталогов передаются
// в backend ТОЛЬКО для записей, известных провайдеру как плейсхолдеры
// (inode в индексе по FileID/пути); неизвестные и локальные plain-файлы
// пользователя — никогда; удаление sync root — никогда (однократный Warn).
// Источники: очереди NOTIFY_FILE_RENAMED/NOTIFY_FILE_DELETED диспетчера
// (файл/каталог по *_IS_DIRECTORY-флагам — thunk'и) и запасной механизм U9
// для точки «Создание каталога» (watcher подаёт dir-события в очереди
// Directory*). Индекс ведёт rename-семантику: пере-резолв inode через
// backend Stat нового пути, каталог — RenamePrefix потомков, удаление —
// надгробия журнала. Неуспешные операции (недоступный hub) — в журнал
// ops.journal (задача 6.3, journal.go): replayer повторяет с нарастающей
// паузой 1с→30с до успеха, в том числе после перезапуска serve.
//
// Отмена выгрузки при удалении локального файла (задача 6.5, design.md D9):
// REMOVED watcher'а → handleLocalRemoved — активной выгрузке ставится флаг
// отмены: до подтверждения Flush задание снимается (версии в backend нет);
// после подтверждения — в журнал ставится удаление по inode. Реальное окно
// удаления ограничено шарингом os.Open (без FILE_SHARE_DELETE удаление
// блокируется, пока провайдер читает) — флаг закрывает гонку доставки
// события и окна debounce/финализации; файл, исчезнувший до удаления на
// финализации, тоже даёт удаление по inode.
//
// Изоляция пулов (design.md D3): пул выгрузки НЕ обслуживает FETCH_DATA —
// тот приходит отдельному пулу гидратации; чтение локального
// файла-плейсхолдера с частичной гидрацией триггерит FETCH_DATA на фильтре,
// и его отвечает пул гидратации того же процесса — взаимной блокировки нет
// (запасной путь U7 — CfHydratePlaceholder из пула выгрузки — по D3
// разрешён, но для прототипа не нужен: recall-on-data-access фильтр
// выполняет сам).
//
// Write-back выключен (инвариант design.md): задание считается выполненным
// только после завершённого Flush. До Flush локальный файл только читается
// и не изменяется; отказ Flush оставляет плейсхолдер вне in-sync — задание
// повторится следующим close-уведомлением, журналом либо сверкой при старте
// (D9).
//
// U11 (задача 5.5): staging-файлы chunk store при падении процесса во время
// Flush остаются в CacheDir (pkg/chunk/staging); провайдер их не чистит —
// живая проба U11 решает, нужна ли очистка при старте; WriteJournalPath в
// обвязке serve не заполняется (cmd/clouddrive.go).
//
// cldapi.dll вызывается только через интерфейс ingestStore, write-API
// pkg/fs — через ingestBackend (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
)

// DefaultIngestWorkers — размер пула выгрузки по умолчанию (design.md D8).
const DefaultIngestWorkers = 2

// ingestDebounceDelay — задержка объединения заданий по пути (design.md D8
// шаг 2: 2 c — за это время индексатор и антивирус успевают переоткрыть
// файл; повторные закрытия не вызывают выгрузку).
const ingestDebounceDelay = 2 * time.Second

// ingestRemoveAttempts — ограничение повторов удаления локального файла
// после успешного Flush (U18-α replace-after-upload): пользователь мог
// переоткрыть файл (хендл без FILE_SHARE_DELETE — удаление невозможно).
// Попытки с нарастающей паузой ingestRetryDelay → ingestMaxRetryDelay;
// исчерпание — Warn «pending (file busy)», задание снимается: контент
// выгружен, повторит следующий close/рестарт.
const ingestRemoveAttempts = 5

// ingestOpenAttempts — бюджет вызовов открытия источника в рамках ОДНОЙ
// задачи (change cfapi-ingest-open-budget): занятый чужим процессом файл
// (PST, база) больше не держит воркер пула вечно — после третьего отказа
// задача завершается исходом errSourceBlocked, повтор — replayer'ом журнала
// с бэкоффом (ротации journal.go дают цикл 8×+пауза).
const ingestOpenAttempts = 3

// ingestBlockedCooldown — базовый TTL кулдауна пути после исхода «источник
// занят» (change cfapi-ingest-open-budget): до истечения повторные задачи
// пути не делают НИ ОДНОГО вызова открытия — воркер свободен немедленно.
const ingestBlockedCooldown = 30 * time.Second

// ingestBlockedCooldownMax — потолок TTL кулдауна (удвоение при каждом
// повторном исходе «занят» до этого предела).
const ingestBlockedCooldownMax = 5 * time.Minute

// Бюджеты зависших вызовов выгрузки и реестра (change
// cfapi-ingest-read-deadline; дефолты инъекционных полей провайдера):
//   - ingestOpenBudget — бюджет ОДНОГО вызова открытия источника
//     (ingestOpenLocal); занято обрабатывается прежними ретраями
//     (различение по факту возврата), зависло — исход errSourceStuck без
//     ретраев;
//   - ingestReadBudget — бюджет ОДНОЙ порции чтения источника (io.ReadFull
//     размером ingestBlockSize); суммарного бюджета на цикл нет — выгрузка
//     большого файла длится минутами;
//   - ingestFinalizeBudget — бюджет блокирующего вызова финализации
//     (SetInSync и цепочки recreateUploaded → createEntry → Convert);
//     тот же бюджет — у re-assert in-sync применителя после rename;
//   - ingestStuckTTL — предохранитель реестра зависших вызовов: запись
//     старше срока считается истёкшей при обращении (основное снятие —
//     поздний возврат в late);
//   - ingestStopWait — жёсткий потолок ожидания воркеров в Stop (две фазы:
//     чистое ожидание 3/4 + отмена контекстов вызовов и окно сброса 1/4).
const (
	ingestOpenBudget     = 5 * time.Second
	ingestReadBudget     = 30 * time.Second
	ingestFinalizeBudget = 30 * time.Second
	ingestStuckTTL       = 30 * time.Minute
	ingestStopWait       = 2 * time.Second
)

// errSourceBlocked — исход «источник занят»: бюджет попыток открытия
// исчерпан отказами совместного доступа (isSharingViolation). Транзиентный:
// запись журнала повторяется replayer'ом; снимается только успешной
// выгрузкой либо исчезновением файла.
var errSourceBlocked = errors.New("cfprovider: upload source blocked by another process")

// errSourceStuck — исход «вызов источника не вернулся за бюджет» (change
// cfapi-ingest-read-deadline): открытие/чтение/финализация зависли. Отдельный
// от errSourceBlocked сентинел: занято и зависло различаются в логах и
// счётчиках; последствия одинаковы — OpUpload остаётся в журнале, кулдаун
// пути активен. Транзиентный: replayer повторяет.
var errSourceStuck = errors.New("cfprovider: upload source stuck in a hung call")

// errSourceUnstable — исход «источник нестабилен, версия не подтверждается»
// (change fix-cfapi-replay-idempotency, задача 3.1/D1, инвариант I-1/I-8):
// проба «нет писателя» отказала до или после чтения либо размер/mtime
// источника изменились за время чтения. Truncate/Flush не вызываются —
// частичная версия не подтверждается; OpUpload остаётся в журнале (одна
// строка — идемпотентный append), кулдаун пути как у errSourceBlocked.
// Транзиентный: после закрытия дескриптора писателя выгрузку запускает
// watcher-событие либо replayer.
var errSourceUnstable = errors.New("cfprovider: upload source unstable; version not confirmed")

// ingestWriterProbe — точка подмены пробы «нет писателя» (change
// fix-cfapi-replay-idempotency, задача 3.1): прод — probeNoWriter (реальное
// открытие GENERIC_READ|FILE_SHARE_READ); тесты подменяют (отказ пробы до и
// после чтения). Тесты одного пакета идут последовательно — подмена с
// восстановлением через defer.
var ingestWriterProbe = probeNoWriter

// probeNoWriter — реальная проба «источник не открыт на запись» (design.md
// D1, инвариант I-8): CreateFile(GENERIC_READ, FILE_SHARE_READ,
// OPEN_EXISTING) с немедленным закрытием. Нарушение совместного доступа —
// кто-то держит файл открытым на запись (наша доля не даёт FILE_SHARE_WRITE):
// ошибка класса isSharingViolation. Открытие на чтение без совместного
// чтения (экзотика) — тот же класс исхода: отложенная выгрузка, не отказ.
func probeNoWriter(path string) error {
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p16, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return err
	}
	if err := windows.CloseHandle(h); err != nil {
		logger.Debugf("ingest %s: writer probe close handle: %v", path, err)
	}
	return nil
}

// ingestFile — открытый на запись файл backend: минимальная поверхность
// *fs.File, нужная выгрузке. Реальная реализация — *fs.File
// (fs.Create / fs.Open с vfs.MODE_MASK_W); подменная — в тестах.
type ingestFile interface {
	// Pwrite пишет b с offset (порция выгрузки).
	Pwrite(ctx meta.Context, b []byte, off int64) (int, syscall.Errno)
	// Truncate доводит длину записи до length (в т.ч. сжатие относительно
	// прежней версии backend).
	Truncate(ctx meta.Context, length uint64) syscall.Errno
	// Flush — атомарное подтверждение версии (design.md D9).
	Flush(ctx meta.Context) syscall.Errno
	// Close закрывает файл (вызов defer'ом).
	Close(ctx meta.Context) syscall.Errno
	// Inode — inode записи backend (identity плейсхолдера, U8/D8).
	Inode() meta.Ino
}

// Сверка write-API pkg/fs (задача 5.1, design.md D8 шаг 1): API полный —
// fs.Create (O_EXCL), fs.Open(vfs.MODE_MASK_W), File.Write/Pwrite,
// File.Truncate, File.Flush (wdata.Flush — ожидание коммитов m.Write всех
// срезов), File.Fsync, File.Close, File.Inode; новый метод не потребовался,
// pkg/fs не менялся. *fs.File обязан удовлетворять интерфейсу выгрузки —
// проверка на этапе компиляции.
var _ ingestFile = (*fs.File)(nil)

// ingestBackend — write-API pkg/fs: минимальная поверхность fs.FileSystem,
// нужная выгрузке (этап 5) и распространению пользовательских операций
// (этап 6: удаление/переименование/создание каталога). Реальная реализация —
// fsIngestBackend; подменная — в тестах (инвариант «Движок проверяется без
// CfAPI»).
type ingestBackend interface {
	// Create создаёт новую запись backend (O_EXCL; занятое имя — EEXIST).
	Create(ctx meta.Context, path string) (ingestFile, syscall.Errno)
	// OpenWrite открывает существующую запись backend на запись.
	OpenWrite(ctx meta.Context, path string) (ingestFile, syscall.Errno)
	// Rename переименовывает запись backend (этап 6: rename-семантика meta
	// сохраняет inode — индекс сверяется через Stat нового пути).
	Rename(ctx meta.Context, oldpath, newpath string) syscall.Errno
	// Delete удаляет файл backend (fs.Unlink).
	Delete(ctx meta.Context, path string) syscall.Errno
	// Rmdir удаляет пустой каталог backend.
	Rmdir(ctx meta.Context, path string) syscall.Errno
	// Mkdir создаёт каталог backend.
	Mkdir(ctx meta.Context, path string) syscall.Errno
	// Stat возвращает inode и тип записи backend (пере-резолв inode после
	// rename/mkdir — точки D5 этапа 6).
	Stat(ctx meta.Context, path string) (ino uint64, isDir bool, errno syscall.Errno)
}

// fsIngestBackend — ingestBackend на fs.FileSystem этапа 2 (WithData).
type fsIngestBackend struct {
	fsys *fs.FileSystem
}

func (b fsIngestBackend) Create(ctx meta.Context, path string) (ingestFile, syscall.Errno) {
	return b.fsys.Create(ctx, path, 0o644, 0)
}

func (b fsIngestBackend) OpenWrite(ctx meta.Context, path string) (ingestFile, syscall.Errno) {
	return b.fsys.Open(ctx, path, vfs.MODE_MASK_W)
}

func (b fsIngestBackend) Rename(ctx meta.Context, oldpath, newpath string) syscall.Errno {
	return b.fsys.Rename(ctx, oldpath, newpath, 0)
}

func (b fsIngestBackend) Delete(ctx meta.Context, path string) syscall.Errno {
	return b.fsys.Unlink(ctx, path)
}

func (b fsIngestBackend) Rmdir(ctx meta.Context, path string) syscall.Errno {
	return b.fsys.Rmdir(ctx, path)
}

func (b fsIngestBackend) Mkdir(ctx meta.Context, path string) syscall.Errno {
	return b.fsys.Mkdir(ctx, path, 0o755, 0)
}

func (b fsIngestBackend) Stat(ctx meta.Context, path string) (uint64, bool, syscall.Errno) {
	fi, errno := b.fsys.Stat(ctx, path)
	if errno != 0 {
		return 0, false, errno
	}
	return uint64(fi.Inode()), fi.IsDir(), 0
}

// ingestStore — CfAPI-операции плейсхолдеров write-пути (design.md D8/U8):
// классификация состояния, пометка in-sync изменённого плейсхолдера и
// ответы на blocked-уведомления (U19: ACK_DELETE/ACK_RENAME — без них rm/mv
// пользователя висят). Пересоздание нового файла — createEntry-примитив
// через placeholderStore (U18-α). Реальная реализация — osStore; подменная —
// в тестах.
type ingestStore interface {
	// StandardInfo — CF_PLACEHOLDER_STANDARD_INFO локальной записи
	// (CfGetPlaceholderInfo): честное состояние плейсхолдера после
	// convert-DEHYDRATE — фильтр чистит basic-атрибуты, и FileBasicInfo-
	// эвристика (CF_PLACEHOLDER_STATE) возвращает 0 для реального
	// плейсхолдера → повторные выгрузки того же контента (write
	// amplification, живой ретест 27.11). Ошибка запроса — у записи нет
	// плейсхолдерности (plain-файл).
	StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, error)
	// SetInSync — CfSetInSyncState(InSyncStateInSync) по пути.
	SetInSync(path string) error
	// SetInSyncState — CfSetInSyncState с явным состоянием (change
	// insync-size-mismatch-gate, E2): сброс залипшего in-sync гейтом
	// расхождения воркера (InSyncStateNotInSync) — тот же примитив
	// CfOpenFileWithOplock, состояние параметром (SetInSync — частный случай
	// с InSyncStateInSync; биндинг cfapi.SetInSyncStateByPath).
	SetInSyncState(path string, state uint32) error
	// PlaceholderFacts — факты плейсхолдера для коммита FETCH-гидрации и
	// приведения объявленного размера (change cfapi-fetch-hydration-
	// commitment): STANDARD-запрос (InSyncState/PinState) + объявленный
	// размер (логический размер из метаданных фильтра — os.Lstat, как в
	// StatOf). Ошибка — у записи нет плейсхолдерности либо запрос/стат не
	// удался: коммит/приведение остаются в ветке отказа (fetch-commit-failed),
	// передача/финализация не меняются.
	PlaceholderFacts(path string) (placeholderFacts, error)
	// AnswerDelete — ACK_DELETE на уведомление NOTIFY_DELETE (U19; каталоги
	// — тот же колбэк с флагом IS_DIRECTORY): ровно один ответ на уведомление,
	// любой исход обработки.
	AnswerDelete(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error
	// AnswerDehydrate — ACK_DEHYDRATE на уведомление NOTIFY_DEHYDRATE
	// (fix-cfapi-followups 29.11; blocked-style как DELETE/RENAME — без
	// ответа дегидратация вызывающего процесса висит навсегда).
	AnswerDehydrate(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error
	// AnswerRename — ACK_RENAME на уведомление NOTIFY_RENAME (U19).
	AnswerRename(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error
}

// localRemover — удаление локального пути на финализации выгрузки
// (U18-α replace-after-upload: имя освобождается для пересоздания
// createEntry-примитива). Реальная реализация — osRemover (os.Remove);
// подменная — в тестах (симуляция занятости и «пользователь пересоздал
// файл» между удалением и пересозданием).
type localRemover interface {
	Remove(path string) error
}

// placeholderFacts — что коммиту FETCH-гидрации нужно знать о плейсхолдере
// (change cfapi-fetch-hydration-commitment, design.md): Declared —
// объявленный размер S_p (логический размер плейсхолдера из метаданных
// фильтра; CF_PLACEHOLDER_STANDARD_INFO размера не несёт — чтение os.Lstat,
// как в StatOf), InSync — состояние CfSetInSyncState, Pinned — PinState
// (коммит/ремонт на pinned пропускаются — решение владельца Q9), Modified —
// ModifiedDataSize того же STANDARD-ответа (носитель подозрения
// «нетрекнутая локальная правка», change
// cfapi-offline-edit-startup-reconcile; коммиту не нужен — поле для
// диагностик/детекций на той же точке чтения).
type placeholderFacts struct {
	Declared int64
	InSync   bool
	Pinned   bool
	Modified int64
}

// placeholderFactsOf — факты плейсхолдера через точку подмены istore (та же,
// где объявлен SetInSyncState; реализация osStore — placeholders.go, тесты
// подменяют fakeIngestStore).
func (p *Provider) placeholderFactsOf(path string) (placeholderFacts, error) {
	return p.istore.PlaceholderFacts(path)
}

// osRemover — localRemover на os.Remove.
type osRemover struct{}

func (osRemover) Remove(path string) error { return os.Remove(path) }

// ingestTimer — таймер коалисера: минимальная поверхность time.Timer,
// подменяемая в тестах (канал срабатывания тестируемый).
type ingestTimer interface {
	Fired() <-chan time.Time
	Stop()
	Reset(d time.Duration)
}

// wallTimer — ingestTimer на time.Timer.
type wallTimer struct{ t *time.Timer }

func newWallTimer(d time.Duration) ingestTimer {
	return wallTimer{t: time.NewTimer(d)}
}

func (w wallTimer) Fired() <-chan time.Time { return w.t.C }

func (w wallTimer) Stop() { w.t.Stop() }

func (w wallTimer) Reset(d time.Duration) { w.t.Reset(d) }

// ingestClock — часы коалисера (задача 5.4: injectable для тестов):
// текущее время и таймеры. Реальная реализация — wallClock.
type ingestClock interface {
	Now() time.Time
	NewTimer(d time.Duration) ingestTimer
}

// wallClock — ingestClock на package time.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func (wallClock) NewTimer(d time.Duration) ingestTimer { return newWallTimer(d) }

// ingestOrigin — происхождение задачи выгрузки (change
// fix-cfapi-replay-idempotency, задача 2.1/D5): события закрытия/записи
// пользователя (originEvent — причинно позже зарегистрированной версии,
// гвард регресса не действует), сверка при старте и walk (originScan) и
// повтор журнала (originReplay) — непричинные задачи с гвардом регресса.
// Нулевое значение — originEvent: существующие точки создания задач
// (classifyNotifyClose, watcher) поведения не меняют.
type ingestOrigin int

const (
	originEvent ingestOrigin = iota
	originScan
	originReplay
)

// String — происхождение задачи для строк лога (гвард регресса).
func (o ingestOrigin) String() string {
	switch o {
	case originEvent:
		return "event"
	case originScan:
		return "scan"
	case originReplay:
		return "replay"
	default:
		return "unknown"
	}
}

// ingestTask — задание выгрузки: путь записи (стиль fs) и локальный путь.
type ingestTask struct {
	fsPath string       // "/a/b"
	local  string       // <root>\a\b
	key    string       // ключ коалисинга — fsPath в нижнем регистре (Windows-семантика)
	origin ingestOrigin // кто поставил задачу (D5: гвард регресса для непричинных)
	// receiptMtime — mtime источника подтверждённой версии из квитанции
	// Flushed-операции (ревью 1 MINOR 5/D5): точный якорь гварда регресса —
	// источник, НОВЕЕ подтверждённого не более чем на допуск, не считается
	// регрессом даже если время коммита записи ушло вперёд (коалесер +
	// выгрузка). Ноль — якоря нет (fallback: время коммита записи backend).
	receiptMtime time.Time
	// finalizeSingleRemove — задача финализирующего повтора (ревью 2
	// MINOR 1c): занятый при удалении файл — ОДНА попытка без ретраев
	// (replayer не держится 7,5 с, следующий проход повторит).
	finalizeSingleRemove bool
}

// uploadHandle — ручка активной выгрузки для отмены (задача 6.5, design.md
// D9 «Удаление локального файла с незавершённой выгрузкой»): watcher-событие
// REMOVED ставит флаг; runIngest проверяет его между порциями записи и сразу
// после подтверждённого Flush (версия уже в backend — журнал: удаление по
// inode).
type uploadHandle struct {
	cancel atomic.Bool
}

// uploadLockWaitWarn — порог ожидания per-path mutex для Warn (задача 1.5,
// design.md D5): ожидание дольше секунды — признак самоблокировки через
// неявную гидрацию (H1: FETCH к самому себе ждёт per-path mutex) либо
// затянувшейся выгрузки того же пути; только лог, поведение не меняется.
const uploadLockWaitWarn = 1 * time.Second

// uploadLocks — сериализация выгрузок одного пути: источников заданий два
// (watcher/NOTIFY и replayer журнала), параллельный runIngest одного пути
// писал бы двумя хендлами чересполосно в одну запись backend; второй запуск
// после первого переклассифицируется (in-sync — skip).
func (p *Provider) uploadPathLock(key string) func() {
	v, _ := p.uploadLocks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	waitStart := time.Now()
	mu.Lock()
	// Ожидание захвата (задача 1.5): Warn с ключом пути — единый
	// корреляционный ключ таймлайна.
	waited := time.Since(waitStart)
	if waited > uploadLockWaitWarn {
		logger.Warnf("ingest %s: per-path mutex waited %s (> %s); another upload of this path is running", key, waited.Truncate(time.Millisecond), uploadLockWaitWarn)
	}
	// Удержание (change cfapi-ingest-open-budget): замер от захвата до
	// снятия в defer-замыкании вызывающего; Warn при удержании дольше
	// порога — наблюдаемость съедания воркера затянувшейся выгрузкой
	// (ожидание и удержание — обе длительности в строке).
	acquired := time.Now()
	return func() {
		mu.Unlock()
		if held := time.Since(acquired); held > uploadLockWaitWarn {
			logger.Warnf("ingest %s: per-path mutex held %s (waited %s, > %s) [ingest_path_lock_hold]", key, held.Truncate(time.Millisecond), waited.Truncate(time.Millisecond), uploadLockWaitWarn)
		}
	}
}

// uploadPathTryLock — захват мьютекса пути БЕЗ ожидания (ревью 2 NIT 12):
// занято — nil (вызывающий делает паузу-проход, не блокируя единственного
// replayer на всю выгрузку воркера). un — снятие; nil — не захвачен.
func (p *Provider) uploadPathTryLock(key string) (un func()) {
	v, _ := p.uploadLocks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	if !mu.TryLock() {
		return nil
	}
	return func() { mu.Unlock() }
}

// trackUpload регистрирует активную выгрузку по ключу пути. Живая регистрация
// НЕ затирается (ревью 1 MINOR 6): вторая ожидающая задача (track до захвата
// мьютекса пути) не должна подменять хендл идущей выгрузки — иначе флаг
// отмены из handleLocalRemoved получил бы ожидающий, а не идущая.
func (p *Provider) trackUpload(key string, h *uploadHandle) {
	p.activeMu.Lock()
	if _, ok := p.activeUploads[key]; !ok {
		p.activeUploads[key] = h
	}
	p.activeMu.Unlock()
}

// untrackUpload снимает выгрузку с учёта (идентичность ручки: повторная
// выгрузка того же пути не удаляет чужую регистрацию).
func (p *Provider) untrackUpload(key string, h *uploadHandle) {
	p.activeMu.Lock()
	if p.activeUploads[key] == h {
		delete(p.activeUploads, key)
	}
	p.activeMu.Unlock()
}

// trackUploadOwner — перерегистрация ВЛАДЕЛЬЦА пути: задача, захватившая
// мьютекс пути и пишущая в backend, ОБЯЗАНА быть в activeUploads (ревью 2
// MINOR 5): REMOVED в любой момент её работы ставит флаг отмены (а не
// подменяет намерение на OpDelete), replayer видит выгрузку in-flight.
// Ожидающая задача, чей ранний trackUpload был no-op, регистрируется здесь.
func (p *Provider) trackUploadOwner(key string, h *uploadHandle) {
	p.activeMu.Lock()
	p.activeUploads[key] = h
	p.activeMu.Unlock()
}

// uploadPendingOrActive — по пути ожидает в журнале выгрузка (OpUpload) или
// идёт живая выгрузка (change fix-cfapi-replay-idempotency, задача 6.1/D7):
// доказательство незавершённой выгрузки для гварда walk (дегидратация при
// «backend новее» отложена до её завершения — данные, которых нет в backend,
// остаются на локали ровно в этом случае). rel — путь в стиле fs; сравнение
// регистра — как ключи журнала и activeUploads (lower, Windows-семантика).
func (p *Provider) uploadPendingOrActive(rel string) bool {
	if p.journal != nil && p.journal.HasPending(OpUpload, rel) {
		return true
	}
	p.activeMu.Lock()
	_, active := p.activeUploads[strings.ToLower(rel)]
	p.activeMu.Unlock()
	return active
}

// ingestBlockedEntry — запись кулдауна заблокированного источника (change
// cfapi-ingest-open-budget): срок (часы провайдера — injectable, тесты) и
// текущий TTL (удваивается от исхода к исходу до потолка).
type ingestBlockedEntry struct {
	until time.Time
	ttl   time.Duration
}

// Фазы зависших вызовов выгрузки (change cfapi-ingest-read-deadline) —
// часть композитного ключа реестра (образец — selfRenameKey ниже).
const (
	ingestPhaseOpen     = "open"
	ingestPhaseRead     = "read"
	ingestPhaseFinalize = "finalize"
)

// ingestPhasesAll — все фазы пути (гейт реестра: жива любая — перенос).
var ingestPhasesAll = [...]string{ingestPhaseOpen, ingestPhaseRead, ingestPhaseFinalize}

// ingestStuckEntry — запись реестра зависших вызовов (change
// cfapi-ingest-read-deadline): key — lower fsPath (в строке Warn [ingest_stop_cap]),
// phase — фаза (open/read/finalize), since — момент оставления вызова
// (часы провайдера; TTL 30м отсчитывается от него), byStop — причина
// оставления: true — отмена контекстов в Stop (фаза B), false — исчерпание
// бюджета.
type ingestStuckEntry struct {
	key    string
	phase  string
	since  time.Time
	byStop bool
}

// ingestStuckKey — композитный ключ реестра зависших вызовов:
// "lower(путь)\x00фаза".
func ingestStuckKey(key, phase string) string {
	return key + "\x00" + phase
}

// ingestStuckMark — зафиксировать оставленный вызов (change
// cfapi-ingest-read-deadline). Не более одной записи на ключ (путь, фаза):
// повторная отметка при живой записи ничего не меняет — «≤1» держится.
func (p *Provider) ingestStuckMark(key, phase string, byStop bool) {
	p.stuckMu.Lock()
	defer p.stuckMu.Unlock()
	k := ingestStuckKey(key, phase)
	if _, ok := p.stuck[k]; ok {
		return
	}
	p.stuck[k] = &ingestStuckEntry{key: key, phase: phase, since: p.clock.Now(), byStop: byStop}
}

// ingestStuckClear — снять запись реестра при позднем возврате вызова
// (основная очистка, в late); одна строка Info — след возврата syscall'а.
func (p *Provider) ingestStuckClear(key, phase string) {
	p.stuckMu.Lock()
	k := ingestStuckKey(key, phase)
	_, ok := p.stuck[k]
	if ok {
		delete(p.stuck, k)
	}
	p.stuckMu.Unlock()
	if ok {
		logger.Infof("ingest %s: stuck call returned; registry entry cleared (%s) [ingest_stuck_cleared]", key, phase)
	}
}

// ingestStuckLive — живые записи реестра по пути (любая фаза); истёкшие
// (старше ingestStuckTTL) снимаются лениво при обращении — предохранитель
// на случай бага очистки (паттерн selfEventSuppressed).
func (p *Provider) ingestStuckLive(key string) []ingestStuckEntry {
	p.stuckMu.Lock()
	defer p.stuckMu.Unlock()
	now := p.clock.Now()
	var live []ingestStuckEntry
	for _, phase := range ingestPhasesAll {
		k := ingestStuckKey(key, phase)
		e, ok := p.stuck[k]
		if !ok {
			continue
		}
		if now.Sub(e.since) >= ingestStuckTTL {
			delete(p.stuck, k)
			continue
		}
		live = append(live, *e)
	}
	return live
}

// ingestStuckGate — жива ли запись реестра любой фазы пути (гейт переноса
// задачи/применителя без обращения к файлу).
func (p *Provider) ingestStuckGate(key string) bool {
	return len(p.ingestStuckLive(key)) > 0
}

// ingestStuckSnapshot — снимок всех живых записей реестра (строка Warn
// [ingest_stop_cap]); истёкшие снимаются лениво, как в ingestStuckLive.
func (p *Provider) ingestStuckSnapshot() []ingestStuckEntry {
	p.stuckMu.Lock()
	defer p.stuckMu.Unlock()
	now := p.clock.Now()
	live := make([]ingestStuckEntry, 0, len(p.stuck))
	for k, e := range p.stuck {
		if now.Sub(e.since) >= ingestStuckTTL {
			delete(p.stuck, k)
			continue
		}
		live = append(live, *e)
	}
	return live
}

// stuckRegistryReason — причина переноса задачи по живой записи реестра
// (reason строки лога): фазы и причина оставления живых записей пути.
func stuckRegistryReason(live []ingestStuckEntry) error {
	parts := make([]string, 0, len(live))
	for _, e := range live {
		cause := "budget"
		if e.byStop {
			cause = "stop"
		}
		parts = append(parts, e.phase+" ("+cause+")")
	}
	return fmt.Errorf("stuck registry live (phases: %s)", strings.Join(parts, ", "))
}

// ingestBlockedActive — кулдаун пути не истёк (остаток — до срока).
// Истекшая запись НЕ удаляется: TTL нужен для удвоения при повторном исходе;
// снимается запись только успешным открытием источника (ingestBlockedReset).
func (p *Provider) ingestBlockedActive(key string) (time.Duration, bool) {
	p.blockedMu.Lock()
	defer p.blockedMu.Unlock()
	e, ok := p.blockedUntil[key]
	if !ok {
		return 0, false
	}
	now := p.clock.Now()
	if !now.Before(e.until) {
		return 0, false
	}
	return e.until.Sub(now), true
}

// ingestBlockedMark — фиксация исхода «источник занят» (change
// cfapi-ingest-open-budget). Первый исход — базовый TTL; повторный —
// удвоение до потолка. Исход с вызовами открытия (attempted — бюджет
// попыток исчерпан реальной пробой) переносит и СРОК кулдауна; исход-гейт
// (задача завершилась без единого вызова) — только TTL: срок, поставленный
// реальной пробой, должен истекать независимо от частоты холостых исходов,
// иначе replayer, повторяющий чаще TTL, отодвигал бы его бесконечно и
// источник не проверялся бы никогда. Возврат — (TTL, первый исход, вырос ли
// TTL): уровень строки лога вызывающего.
func (p *Provider) ingestBlockedMark(key string, attempted bool) (time.Duration, bool, bool) {
	p.blockedMu.Lock()
	defer p.blockedMu.Unlock()
	now := p.clock.Now()
	if e, ok := p.blockedUntil[key]; ok {
		ttl := e.ttl * 2
		if ttl > ingestBlockedCooldownMax {
			ttl = ingestBlockedCooldownMax
		}
		until := e.until
		if attempted {
			until = now.Add(ttl)
		}
		p.blockedUntil[key] = ingestBlockedEntry{until: until, ttl: ttl}
		return ttl, false, ttl > e.ttl
	}
	p.blockedUntil[key] = ingestBlockedEntry{until: now.Add(ingestBlockedCooldown), ttl: ingestBlockedCooldown}
	return ingestBlockedCooldown, true, false
}

// ingestBlockedMarkFixed — кулдаун пути с ФИКСИРОВАННЫМ базовым TTL
// (ревью 1 MINOR 11, I-8): исход реальной пробы «источник нестабилен»
// переносит срок на now+TTL, TTL не растёт — повторная проба файла с
// открытым писателем идёт каждые ~30 с, после закрытия дескриптора
// выгрузка — первым же повтором replayer'а. Возврат — (TTL, первый исход).
func (p *Provider) ingestBlockedMarkFixed(key string) (time.Duration, bool) {
	p.blockedMu.Lock()
	defer p.blockedMu.Unlock()
	now := p.clock.Now()
	if _, ok := p.blockedUntil[key]; ok {
		p.blockedUntil[key] = ingestBlockedEntry{until: now.Add(ingestBlockedCooldown), ttl: ingestBlockedCooldown}
		return ingestBlockedCooldown, false
	}
	p.blockedUntil[key] = ingestBlockedEntry{until: now.Add(ingestBlockedCooldown), ttl: ingestBlockedCooldown}
	return ingestBlockedCooldown, true
}

// ingestBlockedReset — сброс кулдауна первым успешным запуском по пути
// (успешное открытие источника); true — запись была (для строки лога).
func (p *Provider) ingestBlockedReset(key string) bool {
	p.blockedMu.Lock()
	defer p.blockedMu.Unlock()
	if _, ok := p.blockedUntil[key]; !ok {
		return false
	}
	delete(p.blockedUntil, key)
	return true
}

// blockedSourceOutcome — общий хвост исхода «источник занят» (change
// cfapi-ingest-open-budget): кулдаун пути (первый исход — базовый TTL,
// повторный — удвоение до потолка; attempted — исход с вызовами открытия),
// журнальная запись OpUpload (форма соседей-отказов backend; дедуп по
// Type+lower(пути) заменяет прежнюю запись — ack-гвард по ts повторов не
// снимает; запись НЕ сбрасывается — снятие только для исчезнувшего файла,
// executeUploadOp/permanentOpErrorf) и одна строка лога: Warn на первом
// исходе и каждом удвоении TTL, Debug — повторные исходы на потолке.
// attempts — число вызовов открытия исхода (0 — гейт кулдауна).
// Возврат — errSourceBlocked: транзиентный исход (replayer повторяет).
func (p *Provider) blockedSourceOutcome(task ingestTask, attempts int, reason error) error {
	ttl, first, grew := p.ingestBlockedMark(task.key, attempts > 0)
	msg := fmt.Sprintf("ingest %s: source blocked (attempts=%d, reason=%v); upload queued in journal, cooldown %s [ingest_source_blocked]", task.fsPath, attempts, reason, ttl.Truncate(time.Second))
	if first || grew {
		logger.Warn(msg)
	} else {
		logger.Debug(msg)
	}
	p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
	return errSourceBlocked
}

// unstableSourceOutcome — общий хвост исхода «источник нестабилен» (change
// fix-cfapi-replay-idempotency, задача 3.1, инварианты I-1/I-8): морфология
// blockedSourceOutcome — кулдаун пути (первый исход — базовый TTL, повторный
// — удвоение до потолка; attempted — исход с реальной пробой: гейт кулдауна
// идёт с attempts=0), журнальная запись OpUpload (идемпотентный append —
// файл с постоянно открытым дескриптором остаётся одной строкой, I-6) и
// одна строка лога с различимым маркером [ingest_source_unstable] и reason
// (writer|grew|mtime|stat — нормативные причины сценариев спеки). Возврат —
// errSourceUnstable: транзиентный исход (replayer повторяет).
func (p *Provider) unstableSourceOutcome(task ingestTask, attempts int, reason string, cause error) error {
	// Кулдаун БЕЗ удвоения (ревью 1 MINOR 11, I-8: «пауза цикла ≤ 30 с»):
	// после закрытия дескриптора писателя файл выгружается первым же
	// повтором replayer'а — рост TTL до 5 мин отодвигал бы пробу.
	ttl, first := p.ingestBlockedMarkFixed(task.key)
	msg := fmt.Sprintf("ingest %s: source unstable (attempts=%d, reason=%s, detail=%v); version not confirmed; upload queued in journal, cooldown %s [ingest_source_unstable]", task.fsPath, attempts, reason, cause, ttl.Truncate(time.Second))
	// Warn только на ПЕРВОМ исходе (design.md I-8: «Warn на первом исходе,
	// Debug на повторных») — файл с постоянно открытым дескриптором не
	// шумит в логе каждым повтором.
	if first {
		logger.Warn(msg)
	} else {
		logger.Debug(msg)
	}
	p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
	return errSourceUnstable
}

// stuckSourceOutcome — общий хвост исхода «вызов не вернулся за бюджет»
// (change cfapi-ingest-read-deadline): морфология blockedSourceOutcome —
// кулдаун пути (первый исход — базовый TTL, повторный — удвоение до потолка;
// attempted — исход с реальным вызовом: гейт реестра идёт с attempts=0,
// срок реальной пробы не переносится), журнальная запись OpUpload (дедуп по
// Type+lower(пути) заменяет прежнюю) и одна строка лога с различимым
// маркером [ingest_source_stuck]; reason несёт фазу stuck. Возврат —
// errSourceStuck: транзиентный исход (replayer повторяет).
func (p *Provider) stuckSourceOutcome(ctx context.Context, task ingestTask, attempts int, reason error) error {
	// Штатный останов во время исполнения (ревью 2 NIT 14): классификация
	// stuck сохраняется (спека read-budget), но ошибочные по смыслу строки
	// («бюджет превышен») и счётчик зависших гасятся.
	stopped := ctx.Err() != nil
	if !stopped {
		p.ingestStuckCnt.Add(1)
	}
	ttl, first, grew := p.ingestBlockedMark(task.key, attempts > 0)
	msg := fmt.Sprintf("ingest %s: source stuck (attempts=%d, reason=%v); upload queued in journal, cooldown %s [ingest_source_stuck]", task.fsPath, attempts, reason, ttl.Truncate(time.Second))
	if stopped {
		logger.Debugf("%s; stop observed", msg)
	} else if first || grew {
		logger.Warn(msg)
	} else {
		logger.Debug(msg)
	}
	p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
	return errSourceStuck
}

// handleLocalRemoved — событие REMOVED watcher'а (задача 6.5):
//   - выгрузка пути в полёте — флаг отмены: до Flush задание просто
//     снимается (версия не подтверждена); после Flush runIngest ставит в
//     журнал удаление по inode (design.md D9);
//   - активной выгрузки нет, но в журнале ждёт выгрузка этого пути
//     (задание снято занятостью файла или остановкой serve) — локальный
//     файл удалён, ожидающая выгрузка заменяется удалением: подтверждённая
//     версия подлежит удалению, отсутствие записи в backend исполняется
//     как ENOENT-успех.
//
// Собственные события финализации (replace-after-upload: remove+recreate,
// U18-α) отсекаются окном супрессии (markSelfEvent ставит его ДО remove).
func (p *Provider) handleLocalRemoved(localPath string) {
	fsPath := p.fsPathOf(localPath)
	if fsPath == "" || fsPath == "/" {
		return
	}
	key := strings.ToLower(fsPath)
	// Гейт реестра собственных мутаций ДО окна (change
	// fix-cfapi-self-event-identity 3.2, removal-таблица design.md): echo —
	// собственное эхо (в полёте / живой размещённый / счётчик / identity),
	// real — настоящее удаление пользователя в окне (окно не применяется,
	// класс R1), undecided — прежнее окно. REMOVED watcher'а идентичность
	// не несёт (X=0); живость — selfMutationAlive (Lstat только при живой
	// завершённой placed-записи, design.md D5).
	verdict, reason := p.selfMutationGate(fsPath, selfMutationRemoval, 0, p.selfMutationAlive(fsPath))
	switch verdict {
	case gateEcho:
		logger.Debugf("watcher %s: removed suppressed by self-mutation registry (reason=%s)", fsPath, reason)
		return
	case gateReal:
		// Настоящее удаление пользователя — обработка ниже без окна.
	default: // gateUndecided — фолбэк: окно по пути как раньше
		if suppressed, _ := p.selfEventSuppressed(key); suppressed {
			logger.Debugf("watcher %s: removed during recreate window (self event), ignored", fsPath)
			return
		}
	}
	p.activeMu.Lock()
	h, active := p.activeUploads[key]
	p.activeMu.Unlock()
	if active {
		h.cancel.Store(true)
		logger.Debugf("watcher %s: removed during upload; cancellation requested", fsPath)
		return
	}
	if p.readOnly || p.journal == nil {
		return
	}
	if p.journal.HasPending(OpUpload, fsPath) {
		// inode — из индекса, если запись известна (исполнение удаления
		// почистит индекс; не известна — 0, индекс не трогается, fix-1.4).
		var ino uint64
		if p.idx != nil {
			if found, ok := p.idx.LookupPath(fsPath); ok {
				ino = found
			}
		}
		if err := p.journal.ReplaceUploadWithDelete(fsPath, ino); err != nil {
			logger.Warnf("watcher %s: journal replace upload with delete: %v", fsPath, err)
		} else {
			logger.Debugf("watcher %s: removed with pending upload; delete queued instead", fsPath)
			// Операция выгрузки снята — эпизод ожидания финализации завершён
			// (ревью 2 NIT: иначе новая выгрузка пути получила бы 0 Warn).
			p.clearFinalizePendingWarn(key)
		}
	}
}

// journalAdd — nil-безопасная запись операции в журнал провайдера (журнал
// может отсутствовать: режим без каталога состояния, часть тестов). Квитанция
// подтверждённой выгрузки (Flushed) не затирается голой операцией: повторный
// исход той же задачи (занят/остановка) обязан сохранить признак Flushed —
// повтор по журналу остаётся финализирующим (change
// fix-cfapi-replay-idempotency, D3; несовпадение квитанции с источником
// разбирает финализирующий повтор / обычный путь).
func (p *Provider) journalAdd(op JournalOp) {
	if p.journal == nil {
		return
	}
	if cur, ok := p.journal.Pending(op.Type, op.Path); ok && cur.Flushed && !op.Flushed {
		logger.Debugf("journal %s %s: flushed receipt kept; bare op suppressed", op.Type, op.Path)
		return
	}
	if err := p.journal.Add(op); err != nil {
		logger.Warnf("journal %s %s: %v", op.Type, op.Path, err)
	}
}

// queueUpload ставит задание выгрузки в коалисер пула; пул ещё не поднят
// (верхний уровень до маркера) либо очередь полна — задание в журнал
// (replayer исполнит его с пулом; дедупликация по ключу). Происхождение
// задачи (task.origin) ЗАДАЁТ вызывающий (ревью 1 MINOR 4, D5): сверка
// (walk, reconcileDir, RunLocalScan) — originScan (гвард регресса
// действует), задачи от событий пользователя (классификатор закрытия,
// применитель событий) — originEvent (гвард не действует).
func (p *Provider) queueUpload(task ingestTask) {
	p.ingestMu.Lock()
	db := p.ingestDb
	p.ingestMu.Unlock()
	if db != nil {
		select {
		case db.reqs <- task:
			return
		default:
		}
	}
	p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
}

// ingestDebouncer — объединение заданий по пути (задача 5.4, design.md D8
// шаг 2): уведомления о закрытии одного пути сливаются, задание выходит в
// out через delay после ПОСЛЕДНЕГО уведомления (классический debounce —
// серия переоткрытий от индексатора/антивируса выгружается один раз).
// Один цикл владеет картой отложенных заданий и единственным таймером
// ближайшего дедлайна; часы clock — injectable (тесты).
type ingestDebouncer struct {
	reqs  chan ingestTask
	out   chan ingestTask
	delay time.Duration
	clock ingestClock

	// Счётчики диагностики (по образцу счётчиков Dispatcher) — прогресс
	// юнит-тестов коалисинга: received — обработанные уведомления, fired —
	// потреблённые срабатывания таймера.
	mu       sync.Mutex
	received int64
	fired    int64

	// pendingGauge — задания внутри коалисера (принято, ещё не выпущено в
	// out): окно очереди выгрузки для маркеров [progress] (change
	// add-progress-markers, ingestSnapshot). Мутируется только циклом run
	// (единственный владелец карт pending/tasks), читается атомарно.
	pendingGauge atomic.Int64
}

func newIngestDebouncer(delay time.Duration, clock ingestClock) *ingestDebouncer {
	return &ingestDebouncer{
		reqs:  make(chan ingestTask, 1024),
		out:   make(chan ingestTask),
		delay: delay,
		clock: clock,
	}
}

// submit ставит уведомление в коалисер; переполнение reqs блокирует
// маршрутизатор — естественная обратная связь в очередь диспетчера
// (CloseCompletion, ёмкость 4096) до коалисера.
func (db *ingestDebouncer) submit(task ingestTask) { db.reqs <- task }

// Received — число обработанных коалисером уведомлений (диагностика,
// синхронизация юнит-тестов задачи 5.4).
func (db *ingestDebouncer) Received() int64 {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.received
}

// FiredConsumed — число потреблённых срабатываний таймера (диагностика,
// синхронизация юнит-тестов задачи 5.4).
func (db *ingestDebouncer) FiredConsumed() int64 {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.fired
}

// Pending — задания внутри коалисера: принятые (включая backlog канала reqs),
// ещё не выпущенные в out (change add-progress-markers: окно очереди
// выгрузки для снапшота ingestSnapshot). Повторные уведомления того же пути
// сливаются в одно задание — датчик считает РАЗЛИЧНЫЕ пути, как и карты
// pending/tasks цикла run.
func (db *ingestDebouncer) Pending() int64 {
	return db.pendingGauge.Load()
}

// run — цикл коалисера. Выход — отмена ctx или закрытие stop: отложенные
// задания отбрасываются (после перезапуска плейсхолдеры вне in-sync ставит
// в очередь сверка при старте — design.md D9, задача 6.4).
func (db *ingestDebouncer) run(ctx context.Context, stop chan struct{}) {
	pending := make(map[string]time.Time) // key → дедлайн
	tasks := make(map[string]ingestTask)  // key → задание (последнее побеждает)
	var timer ingestTimer
	// reschedule переставляет таймер на ближайший дедлайн (или снимает,
	// когда отложенных заданий нет).
	reschedule := func() {
		if len(pending) == 0 {
			if timer != nil {
				timer.Stop()
				timer = nil
			}
			return
		}
		var earliest time.Time
		first := true
		for _, dl := range pending {
			if first || dl.Before(earliest) {
				earliest = dl
				first = false
			}
		}
		d := earliest.Sub(db.clock.Now())
		if d < 0 {
			d = 0
		}
		if timer == nil {
			timer = db.clock.NewTimer(d)
		} else {
			timer.Reset(d)
		}
	}
	for {
		var fire <-chan time.Time
		if timer != nil {
			fire = timer.Fired()
		}
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case task := <-db.reqs:
			// Повторное уведомление по тому же пути отодвигает дедлайн —
			// серия закрытий выгружается один раз, последней версией.
			// Датчик [progress]: инкремент только для НОВОГО ключа (повторные
			// уведомления знакомого пути перезаписывают tasks[key] без
			// инкремента — иначе гейдж утекал бы: +N на серию, −1 на выпуск).
			if _, known := pending[task.key]; !known {
				db.pendingGauge.Add(1)
			}
			pending[task.key] = db.clock.Now().Add(db.delay)
			tasks[task.key] = task
			db.mu.Lock()
			db.received++
			db.mu.Unlock()
			reschedule()
		case now := <-fire:
			db.mu.Lock()
			db.fired++
			db.mu.Unlock()
			// Дедлайн: выпустить все задания, чей срок наступил.
			for key, dl := range pending {
				if dl.After(now) {
					continue
				}
				select {
				case db.out <- tasks[key]:
					delete(pending, key)
					delete(tasks, key)
					// Задание покинуло окно коалисера (датчик [progress]).
					db.pendingGauge.Add(-1)
				case <-ctx.Done():
					return
				case <-stop:
					return
				}
			}
			reschedule()
		}
	}
}

// selfEventSuppressWindow — окно супрессии собственных событий watcher'а
// после replace-after-upload финализации (U18-α): remove+create+следовые
// close записи укладываются с запасом (живой ретест 27.11: петля
// «upload → recreate → plain → upload» каждые 2-3 c без супрессии).
const selfEventSuppressWindow = 10 * time.Second

// selfEventSuppressed — стоит ли окно супрессии собственных событий на ключ
// (lower fsPath); until — дедлайн (диагностика тестов). Истекшая запись
// удаляется лениво (при обращении) — карта не растёт сверх числа
// выгрузок в окне.
func (p *Provider) selfEventSuppressed(key string) (suppressed bool, until time.Time) {
	p.selfEventMu.Lock()
	defer p.selfEventMu.Unlock()
	until, ok := p.selfEventUntil[key]
	if !ok {
		return false, time.Time{}
	}
	if p.clock.Now().Before(until) {
		return true, until
	}
	delete(p.selfEventUntil, key)
	return false, until
}

// markSelfEvent ставит окно супрессии собственных событий на ключ
// (lower fsPath) от текущего времени часов провайдера (injectable — тесты).
func (p *Provider) markSelfEvent(key string) {
	p.selfEventMu.Lock()
	defer p.selfEventMu.Unlock()
	p.selfEventUntil[key] = p.clock.Now().Add(selfEventSuppressWindow)
}

// selfMutationRecord — запись реестра собственных мутаций (change
// fix-cfapi-self-event-identity, design.md): что мы сами сделали с путём
// в пределах окна самособытий. removedID — inode удалённого нашей мутацией
// объекта (0 — неизвестна: удаляли plain-файл пользователя, идентичность
// провайдера — inode backend); placedID — inode размещённого (0 —
// неизвестна); settled — мутация завершена (false — объявлена и в полёте);
// placed — после мутации по пути жив размещённый нами объект;
// removalPending — сколько эхо REMOVED ожидается (consume-once); until —
// срок жизни записи (TTL = selfEventSuppressWindow от объявления и
// повторно от завершения — сценарий «Окно после мутации»: запись обязана
// пережить перевставленное окно).
type selfMutationRecord struct {
	removedID      uint64
	placedID       uint64
	settled        bool
	placed         bool
	removalPending int
	until          time.Time
}

// selfMutationKind — вид сигнала для гейта реестра (вердиктные таблицы
// design.md: removal — сигналы удаления, close — классификация close).
type selfMutationKind int

const (
	selfMutationRemoval selfMutationKind = iota // REMOVED watcher / NOTIFY-delete / close-deleted
	selfMutationClose                           // close-completion (classifyNotifyClose, watcher-путь)
)

// selfMutationVerdict — вердикт гейта реестра собственных мутаций
// (design.md): echo — собственное эхо (причина супрессии в reason),
// real — чужой сигнал (обрабатывается как пользовательский, окно не
// применяется), undecided — решения нет (фолбэк — окно по пути как раньше),
// deferred — только close при завершённой записи и неизвестной
// идентичности: решение отложено до единственного STANDARD-запроса
// классификатора (selfMutationDeferredCloseSuppressed).
type selfMutationVerdict int

const (
	gateUndecided selfMutationVerdict = iota
	gateEcho
	gateReal
	gateDeferred
)

// Живость пути для removal-гейта (design.md D5): единственное исключение
// бюджета I/O — один os.Lstat, и только для removal-сигнала при живой
// завершённой записи с placed (selfMutationAlive).
const (
	aliveNo      int8 = 0  // путь отсутствует (not-exist)
	aliveYes     int8 = 1  // путь существует
	aliveUnknown int8 = -1 // живость недоказана (Lstat не требовался либо ошибка вне not-exist)
)

// markSelfMutation — объявить запись реестра собственных мутаций ДО
// syscall мутации (по образцу markSelfRename; change
// fix-cfapi-self-event-identity 2.2): removedID — идентичность удаляемого
// (0 — неизвестна), expectRemoved — сколько эхо REMOVED ожидается
// (watcher-REMOVED удаляемой записи). Повторное объявление живой записи
// (retry отложенной мутации, вложенные примитивы на том же пути —
// createEntry под replace) сливается: известный removedID не затирается
// нулём, счётчик ожидаемых эхо берётся максимумом (каждый remove в цепочке
// даёт своё эхо), мутация снова считается в полёте. Срок —
// selfEventSuppressWindow от объявления (те же часы, что markSelfEvent).
func (p *Provider) markSelfMutation(fsPath string, removedID uint64, expectRemoved int) {
	key := strings.ToLower(fsPath)
	p.selfEventMu.Lock()
	defer p.selfEventMu.Unlock()
	rec, ok := p.selfMutations[key]
	if ok && !p.clock.Now().Before(rec.until) {
		delete(p.selfMutations, key) // ленивое истечение
		ok = false
	}
	if !ok {
		rec = &selfMutationRecord{}
		p.selfMutations[key] = rec
	}
	if removedID != 0 {
		rec.removedID = removedID
	}
	if expectRemoved > rec.removalPending {
		rec.removalPending = expectRemoved
	}
	rec.settled = false
	rec.placed = false
	rec.until = p.clock.Now().Add(selfEventSuppressWindow)
}

// settleSelfMutation — завершить запись реестра ПОСЛЕ syscall мутации
// фактическим исходом (change fix-cfapi-self-event-identity 2.2): removed —
// мутация действительно удалила объект (false — не удаляла/отказ: счётчик
// эхо обнуляется — эхо не прийдёт); placedID — идентичность размещённого
// (0 — не размещён/неизвестна), placed — по пути жив размещённый нами
// объект. Записи без объявления (истекла/не было) — no-op: окно супрессии
// ведёт markSelfEvent, реестру завершать нечего. Срок перевставляется от
// завершения — запись обязана пережить окно, перевставленное rearm'ом
// применителя (сценарий спеки «Окно после мутации»).
func (p *Provider) settleSelfMutation(fsPath string, removed bool, placedID uint64, placed bool) {
	key := strings.ToLower(fsPath)
	p.selfEventMu.Lock()
	defer p.selfEventMu.Unlock()
	rec, ok := p.selfMutations[key]
	if !ok {
		return
	}
	if !p.clock.Now().Before(rec.until) {
		delete(p.selfMutations, key) // ленивое истечение
		return
	}
	rec.settled = true
	rec.placedID = placedID
	rec.placed = placed
	if !removed {
		rec.removalPending = 0
	}
	rec.until = p.clock.Now().Add(selfEventSuppressWindow)
}

// selfMutationGate — вердикт реестра собственных мутаций по сигналу
// (вердиктные таблицы design.md). removal — сигналы удаления (watcher
// REMOVED, NOTIFY-delete, close-deleted): в полёте — echo (для REMOVED
// счётчик −1); завершённая placed-запись — по живости пути (жив — echo,
// отсутствует — real, недоказана — undecided); завершённая без placed — по
// идентичности (X=0 — счётчик consume-once, иначе real; X=removedID — echo;
// X≠0 чужая — real; removedID неизвестна — undecided). close —
// классификация close watcher-пути: в полёте или совпадение X — undecided
// (окно до запроса, ноль I/O), чужая X — real (окно не применяется), X=0
// при завершённой записи — deferred (решение после единственного
// STANDARD-запроса). Записи нет/истекла — undecided: фолбэк — окно по
// пути как раньше (поведение при отсутствии записи байт-в-байт прежнее).
// reason — причина echo-супрессии для строки лога (identity/liveness/
// pending/counter); при undecided/real/deferred пуст.
func (p *Provider) selfMutationGate(fsPath string, kind selfMutationKind, fileID uint64, alive int8) (selfMutationVerdict, string) {
	key := strings.ToLower(fsPath)
	p.selfEventMu.Lock()
	defer p.selfEventMu.Unlock()
	rec, ok := p.selfMutations[key]
	if !ok {
		return gateUndecided, ""
	}
	if !p.clock.Now().Before(rec.until) {
		delete(p.selfMutations, key) // ленивое истечение
		return gateUndecided, ""
	}
	if kind == selfMutationClose {
		// Close-таблица: подавление сегодня только при fromWatcher; echo
		// таблица close не возвращает — совпадение X уходит окну (до запроса,
		// ноль I/O), чужая X — real.
		if !rec.settled {
			return gateUndecided, ""
		}
		if fileID != 0 {
			if fileID == rec.placedID || fileID == rec.removedID {
				return gateUndecided, ""
			}
			return gateReal, ""
		}
		return gateDeferred, ""
	}
	// Removal-таблица.
	if !rec.settled {
		if fileID == 0 && rec.removalPending > 0 {
			rec.removalPending--
		}
		return gateEcho, "pending"
	}
	if rec.placed {
		switch alive {
		case aliveYes:
			return gateEcho, "liveness" // размещённый нами объект жив — зомби/эхо
		case aliveNo:
			return gateReal, "" // R1: настоящее удаление размещённого в окне
		default:
			return gateUndecided, "" // живость недоказана (design D5) — окно
		}
	}
	if fileID == 0 {
		if rec.removalPending > 0 {
			rec.removalPending--
			return gateEcho, "counter"
		}
		return gateReal, ""
	}
	if rec.removedID == 0 {
		return gateUndecided, "" // нашу идентичность удалить нечем сверить — окно
	}
	if fileID == rec.removedID {
		return gateEcho, "identity"
	}
	return gateReal, ""
}

// selfMutationAlive — живость пути для removal-гейта (задача 3.2/3.3):
// os.Lstat выполняется ТОЛЬКО при живой завершённой записи с placed
// (единственное исключение бюджета I/O, design.md D5); во всех прочих
// случаях — aliveUnknown без обращения к диску. delete-pending —
// неоднозначность (имя снято, хендлы держат): aliveUnknown, решение уходит
// окну, удаление доедет по NOTIFY (design.md D5).
func (p *Provider) selfMutationAlive(fsPath string) int8 {
	key := strings.ToLower(fsPath)
	p.selfEventMu.Lock()
	rec, ok := p.selfMutations[key]
	if ok && !p.clock.Now().Before(rec.until) {
		delete(p.selfMutations, key)
		ok = false
	}
	need := ok && rec.settled && rec.placed
	p.selfEventMu.Unlock()
	if !need {
		return aliveUnknown
	}
	_, err := os.Lstat(localJoin(p.root, fsPath))
	if err == nil {
		return aliveYes
	}
	if errors.Is(err, windows.ERROR_DELETE_PENDING) {
		return aliveUnknown
	}
	if os.IsNotExist(err) {
		return aliveNo
	}
	return aliveUnknown
}

// selfMutationDeferredCloseSuppressed — отложенное решение close-гейта
// (close-таблица design.md: запись завершена, X=0) по факту единственного
// STANDARD-запроса классификатора: сентинел «не плейсхолдер» — real (plain-
// файл пользователя); identity известна и чужая — real; identity совпала
// или неизвестна — подавить (reason window/identity). Запись истекла к
// моменту решения — real: окно, перевставленное той же мутацией, истекло
// вместе с ней, подавлять нечем.
func (p *Provider) selfMutationDeferredCloseSuppressed(fsPath string, identity uint64, known bool) (bool, string) {
	key := strings.ToLower(fsPath)
	p.selfEventMu.Lock()
	rec, ok := p.selfMutations[key]
	if ok && !p.clock.Now().Before(rec.until) {
		delete(p.selfMutations, key)
		ok = false
	}
	p.selfEventMu.Unlock()
	if !ok || !rec.settled {
		return false, ""
	}
	if known {
		return false, ""
	}
	if identity != 0 {
		if identity == rec.placedID || identity == rec.removedID {
			return true, "identity"
		}
		return false, ""
	}
	return true, "window"
}

// selfMutationRecordOf — снимок записи реестра по пути (диагностика и
// тесты: факт объявления до syscall и завершения с фактическим исходом);
// истёкшая запись удаляется лениво, как в selfEventSuppressed.
func (p *Provider) selfMutationRecordOf(fsPath string) (selfMutationRecord, bool) {
	key := strings.ToLower(fsPath)
	p.selfEventMu.Lock()
	defer p.selfEventMu.Unlock()
	rec, ok := p.selfMutations[key]
	if !ok {
		return selfMutationRecord{}, false
	}
	if !p.clock.Now().Before(rec.until) {
		delete(p.selfMutations, key)
		return selfMutationRecord{}, false
	}
	return *rec, true
}

// selfRenameKey — ключ пары путей переноса в реестре применителя
// (fix-cfapi-events-echo-identity D2): "lower(old)\x00lower(new)".
func selfRenameKey(oldFsPath, newFsPath string) string {
	return strings.ToLower(oldFsPath) + "\x00" + strings.ToLower(newFsPath)
}

// markSelfRename — записать пару путей переноса, выполненного применителем
// событий: notifyRenamePaths опознаёт эхо по СОВПАДЕНИЮ ПАРЫ (окно супрессии
// по пути подавляло бы и mv пользователя тех же путей). Вызывается ДО
// os.Rename применителя (design.md D2) — запись пары закрывает гонку «эхо
// раньше переноса индекса». Срок — selfEventSuppressWindow, часы — те же,
// что у markSelfEvent (injectable — тесты).
func (p *Provider) markSelfRename(oldFsPath, newFsPath string) {
	p.selfRenameMu.Lock()
	defer p.selfRenameMu.Unlock()
	p.selfRenameUntil[selfRenameKey(oldFsPath, newFsPath)] = p.clock.Now().Add(selfEventSuppressWindow)
}

// selfRenameSuppressed — стоит ли запись о переносе применителя на пару
// путей (old, new); истекшая запись удаляется лениво (при обращении).
func (p *Provider) selfRenameSuppressed(oldFsPath, newFsPath string) bool {
	p.selfRenameMu.Lock()
	defer p.selfRenameMu.Unlock()
	key := selfRenameKey(oldFsPath, newFsPath)
	until, ok := p.selfRenameUntil[key]
	if !ok {
		return false
	}
	if p.clock.Now().Before(until) {
		return true
	}
	delete(p.selfRenameUntil, key)
	return false
}

// placeholderSyncState — честное состояние записи sync root через
// CF_PLACEHOLDER_STANDARD_INFO (CfGetPlaceholderInfo): isPlaceholder —
// у записи есть плейсхолдерность, inSync — она помечена синхронизированной,
// modified — ModifiedDataSize того же ответа (носитель подозрения
// «нетрекнутая локальная правка», change
// cfapi-offline-edit-startup-reconcile — гейт воркера перечитывает признак
// на исполнении).
// После convert-DEHYDRATE фильтр чистит basic-атрибуты — FileBasicInfo-
// эвристика (CF_PLACEHOLDER_STATE) возвращает 0 для РЕАЛЬНОГО плейсхолдера,
// что давало повторные выгрузки того же контента (write amplification,
// живой ретест 27.11); STANDARD-запрос работает и там. Отказ запроса —
// у записи нет плейсхолдерности (plain-файл, new file). Отказ из-за
// занятости (sharing violation — писатель держит запись) — повтор с
// нарастающей паузой до ingestMaxRetryDelay: писатель закроет запись.
// Дополнительно (change fix-cfapi-self-event-identity 1.2) прокидываются
// identity — InodeIdentity() того же ответа (0 — ответа нет/хвост короче
// 8 байт) и known — сентинел «не плейсхолдер» (определённый ответ
// ERROR_NOT_A_CLOUD_FILE): потребители арбитража собственных мутаций
// получают идентичность БЕЗ второго запроса istore.StandardInfo.
func (p *Provider) placeholderSyncState(ctx context.Context, local string) (isPlaceholder, inSync bool, modified int64, identity uint64, known bool, err error) {
	delay := p.ingestRetryDelay
	for attempt := 1; ; attempt++ {
		info, qerr := p.istore.StandardInfo(local)
		if qerr == nil {
			return true, info.InSyncState == cfapi.InSyncStateInSync, info.ModifiedDataSize, info.InodeIdentity(), false, nil
		}
		if cfapi.IsNotAPlaceholder(qerr) {
			// Определённый ответ «не плейсхолдер» — известный исход; поведение
			// прежнее (вызывающий трактовал отказ как plain и раньше), носитель
			// для арбитража — known.
			return false, false, 0, 0, true, qerr
		}
		if !isSharingViolation(qerr) {
			return false, false, 0, 0, false, qerr
		}
		if ctx.Err() != nil {
			return false, false, 0, 0, false, qerr
		}
		logger.Debugf("ingest %s: local record busy (attempt %d): %v; retrying in %s", local, attempt, qerr, delay)
		if !sleepCtx(ctx, p.stopChan(), delay) {
			return false, false, 0, 0, false, qerr
		}
		delay *= 2
		if delay > p.ingestMaxRetryDelay {
			delay = p.ingestMaxRetryDelay
		}
	}
}

// stateQueryTimeout — жёсткий потолок STANDARD-запроса (U19, живая
// трассировка 27.11): запрос по записи в pending-delete (rm в полёте до
// нашего ACK_DELETE) блокируется в CreateFile БЕСКОНЕЧНО и без потолка
// убивал горутину-роутер — все уведомления и выгрузка стояли навсегда.
const stateQueryTimeout = 3 * time.Second

// stateQueryLateResultWait — потолок ожидания позднего результата сборщиком
// (задача 1.4, design.md D4): зависший в CreateFile syscall'а запрос вернётся
// неизвестно когда; фоновая горутина ждёт до 30 c и логирует, если результат
// так и не пришёл.
const stateQueryLateResultWait = 30 * time.Second

// errStateQueryTimeout — STANDARD-запрос не уложился в потолок: состояние
// недоступно (pending-delete/зависший CreateFile) — классификация трактуется
// как plain → to-upload; runIngest снимет задание по несчитываемому
// локальному файлу, ack уйдёт, пользователь увидит результат своего rm.
var errStateQueryTimeout = errors.New("cfprovider: state query timed out")

// filterErrorClassOf — класс ошибки для таймлайна (задача 1.1): классы —
// SoT в pkg/cfapi, но пакет не видит провайдерского сентинела, поэтому
// errStateQueryTimeout маппится в timeout здесь, остальное —
// cfapi.ClassifyFilterError (sentinel'ы контекста, io.EOF, errno-таблица).
func filterErrorClassOf(err error) cfapi.FilterErrorClass {
	if errors.Is(err, errStateQueryTimeout) {
		return cfapi.FilterErrorTimeout
	}
	return cfapi.ClassifyFilterError(err)
}

// boundedSyncState — placeholderSyncState с потолком времени: запрос идёт в
// отдельной горутине (таймаут отменяет её retry-цикл; одиночный вызов,
// зависший в CreateFile syscall'а, вернуть нельзя — горутина освобождается
// при ближайшем возврате/отмене ctx, прототип это принимает). Таймаут —
// errStateQueryTimeout. identity/known — прокидка того же ответа (change
// fix-cfapi-self-event-identity 1.2, см. placeholderSyncState).
func (p *Provider) boundedSyncState(ctx context.Context, local string) (isPlaceholder, inSync bool, modified int64, identity uint64, known bool, err error) {
	timeout := p.stateQueryTimeout
	type stateResult struct {
		isPh, inSync bool
		modified     int64
		identity     uint64
		known        bool
		err          error
	}
	started := time.Now()
	ch := make(chan stateResult, 1)
	qctx, cancel := context.WithCancel(ctx)
	go func() {
		isPh, inSync, modified, identity, known, qerr := p.placeholderSyncState(qctx, local)
		ch <- stateResult{isPh: isPh, inSync: inSync, modified: modified, identity: identity, known: known, err: qerr}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		cancel()
		return r.isPh, r.inSync, r.modified, r.identity, r.known, r.err
	case <-timer.C:
		cancel()
		logger.Debugf("state query %s: timed out after %s; treating as plain file", local, timeout)
		// Поздний результат (задача 1.4, design.md D4): горутина запроса
		// освобождается при ближайшем возврате из syscall'а — до того её
		// результат в буфере канала (cap 1) терялся. Сборщик — чистая
		// фоновая горутина (роутер и воркеры пула не блокируются), он
		// ЕДИНСТВЕННЫЙ читатель канала после таймаута и ждёт не дольше
		// stateQueryLateResultWait; логирует реальную длительность
		// (от старта запроса до позднего результата) и сам результат.
		go func() {
			select {
			case r := <-ch:
				logger.Debugf("state query %s: late result after %s (isPlaceholder=%v, inSync=%v, err=%v, modified=%d)", local, time.Since(started).Truncate(time.Millisecond), r.isPh, r.inSync, r.err, r.modified)
			case <-time.After(stateQueryLateResultWait):
				logger.Debugf("state query %s: no late result within %s (still stuck in syscall)", local, stateQueryLateResultWait)
			}
		}()
		return false, false, 0, 0, false, errStateQueryTimeout
	case <-ctx.Done():
		cancel()
		return false, false, 0, 0, false, ctx.Err()
	}
}

// classifyNotifyClose — классификация NOTIFY_FILE_CLOSE_COMPLETION и
// watcher-событий (единая точка; задача 5.2, design.md D8 шаг 1): файл без
// плейсхолдера и плейсхолдер вне in-sync ставятся в очередь выгрузки;
// плейсхолдер in-sync БЕЗ признака нетрекнутой правки, каталоги и пути вне
// sync root игнорируются (сужение in-sync-skip — change
// cfapi-close-sign-post: признак ставит задачу и при in-sync).
// --read-only (спека «Режим без записи») игнорирует всё с однократным логом.
//
// fromWatcher различает источник: окно супрессии собственных событий
// (markSelfEvent, replace-after-upload) отсекает только события watcher —
// он видит remove+create самой финализации. Фильтр не шлёт CLOSE_COMPLETION
// на провайдерские CfCreatePlaceholders с MARK_IN_SYNC (запись создаётся
// уже in-sync, dirty-состояния нет), поэтому callback-путь — ВСЕГДА
// настоящая правка пользователя: супрессия здесь съедала бы реальные правки
// в 10-секундном окне после выгрузки (живой кейс 27.11, AgioDrive8: правка
// через 4с после replace не выгружалась до следующего события/рестарта).
//
// Исключение — СОБСТВЕННАЯ FETCH-гидрация (change
// cfapi-fetch-hydration-commitment): незакоммиченная запись регистра
// needsResize означает, что закрытие — конец чтения, гидрировавшего файл с
// расхождением размеров (S_p != S_b), и платформа могла откатить данные на
// диске к устаревшему размеру. Такой close классифицировался бы «правка
// пользователя → upload» и рождал эхо-выгрузку усечённого контента
// (R9: уничтожение обеих версий). До классификации коммит выполняет
// commitHydrationAfterClose: приведение плейсхолдера к версии backend без
// задачи выгрузки; отказ коммита (skip/fail) — обычная классификация,
// запись остаётся, страховкой работает гвард runIngest. Успех коммита
// классификацию не гасит при признаке нетрекнутой правки, прочитанном ДО
// коммита: same-size правка в ходе сессии гидрации доносится задачей
// (change cfapi-close-sign-post).
func (p *Provider) classifyNotifyClose(ctx context.Context, job *cfapi.NotifyFileCloseCompletionJob, fromWatcher bool) (ingestTask, bool) {
	if p.readOnly {
		p.readOnlyNotice()
		return ingestTask{}, false
	}
	// Путь backend канонизируется по индексу (change
	// fix-cfapi-backend-path-case): известная запись — verbatim byIno
	// (выгрузка изменённого плейсхолдера идёт в существующую запись backend),
	// новая — регистр локального имени как есть. Ключ задачи — явный lower.
	fsPath := p.backendPathOf(p.fsPathOf(job.Path))
	if fsPath == "" || fsPath == "/" {
		logger.Debugf("close completion %q: outside sync root, ignored", job.Path)
		return ingestTask{}, false
	}
	// Супрессия собственных событий (U18-α replace-after-upload): remove/
	// create записи финализацией — события watcher'а на САМОГО себя; в окне
	// отсутствия/пересоздания STANDARD-запрос отвечал «plain → upload» →
	// самоподдерживающаяся петля повторных выгрузок (живой ретест 27.11).
	// Решение первым принимает реестр собственных мутаций (change
	// fix-cfapi-self-event-identity 3.1, close-таблица design.md): чужая
	// идентичность при живой записи — настоящая правка пользователя, окно
	// не применяется; завершённая запись при неизвестной идентичности
	// (watcher-задания FileID не несут) — решение отложено до единственного
	// STANDARD-запроса ниже; записи нет или она в полёте — прежнее окно
	// (поведение без записи байт-в-байт прежнее).
	deferredClose := false
	if fromWatcher {
		verdict, reason := p.selfMutationGate(fsPath, selfMutationClose, job.FileID, aliveUnknown)
		switch verdict {
		case gateEcho:
			// Close-таблица echo не возвращает — защитный исход.
			logger.Debugf("watcher close %s: self event suppressed (registry reason=%s)", fsPath, reason)
			return ingestTask{}, false
		case gateReal:
			// Чужая идентичность — правка пользователя: окно не применяется.
		case gateDeferred:
			deferredClose = true // решение после STANDARD-запроса ниже
		default: // gateUndecided — фолбэк: окно по пути как раньше
			if suppressed, _ := p.selfEventSuppressed(strings.ToLower(fsPath)); suppressed {
				logger.Debugf("watcher close %s: self event suppressed (recreate window)", fsPath)
				return ingestTask{}, false
			}
		}
	}
	local := localJoin(p.root, fsPath)
	if fi, err := os.Stat(local); err == nil && fi.IsDir() {
		// Каталоги — этап 6 (создание/переименование/удаление каталогов,
		// design.md D5): close-completion каталогов выгрузке не подлежит.
		return ingestTask{}, false
	}
	// Коммит собственной FETCH-гидрации (change
	// cfapi-fetch-hydration-commitment) — до классификации «правка
	// пользователя»: успех — плейсхолдер приведён к версии backend, тот же
	// исход, что ветка «in sync → ignore» ниже; отказ — запись регистра
	// остаётся, страховкой работает гвард runIngest. Признак нетрекнутой
	// правки читается ДО коммита (change cfapi-close-sign-post): Update
	// коммита может изменить состояние плейсхолдера, а same-size правка
	// в ходе сессии гидрации не должна теряться независимо от того, что
	// Update делает с modified (P-c). Цена — один STANDARD-запрос на
	// редком Pending-пути. При commit=false ИЛИ признаке — провал к
	// классификации ниже, где правило одно.
	key := strings.ToLower(fsPath)
	if entry, pending := p.needsResize.Pending(key); pending {
		_, preInSync, preModified, _, _, preErr := p.boundedSyncState(ctx, local)
		preSuspect := preErr == nil && isUntrackedLocalEdit(preInSync, preModified)
		if p.commitHydrationAfterClose(ctx, fsPath, key, entry) && !preSuspect {
			logger.Debugf("close completion %s: own hydration committed -> ignore", fsPath)
			return ingestTask{}, false
		}
	}
	// Классификация по честному STANDARD-состоянию (см. boundedSyncState:
	// потолок времени — запрос по pending-delete блокируется навсегда, U19):
	// отказ запроса — plain-файл, новый файл пользователя → to-upload;
	// placeholder без in-sync — изменённый → to-upload. In-sync при
	// отсутствии признака нетрекнутой правки — выгружать нечего (создан
	// walk-ом/уже выгружен) → ignore; признак (modified того же
	// STANDARD-ответа, change cfapi-close-sign-post) ставит задачу и при
	// in-sync. Мутирующие исходы (Update/SetInSyncState, сравнение с
	// backend) здесь не выполняются — арбитраж только в воркере
	// (гейт расхождения + suspect-ветки runIngest, L2).
	isPlaceholder, inSync, modified, sigIdentity, sigKnown, err := p.boundedSyncState(ctx, local)
	if deferredClose {
		// Отложенное решение close-гейта (close-таблица design.md, change
		// fix-cfapi-self-event-identity 3.1): сентинел «не плейсхолдер» — real
		// (plain-файл пользователя); identity известна и чужая — real;
		// identity совпала или неизвестна — прежнее окно. Второго запроса нет:
		// identity/known — носители уже выполненного STANDARD-ответа.
		if suppressed, reason := p.selfMutationDeferredCloseSuppressed(fsPath, sigIdentity, sigKnown); suppressed {
			logger.Debugf("watcher close %s: self event suppressed (registry reason=%s)", fsPath, reason)
			return ingestTask{}, false
		}
		// real — правка пользователя: обычная классификация ниже.
	}
	if err != nil {
		// Таймаут запроса — состояние НЕдоступно (unknown), а не «не
		// плейсхолдер» (design B-(ii), change cfapi-ingest-sync-guard;
		// живой таймлайн 11.12: два STANDARD-таймаута по 3 c после
		// FETCH-гидрации классифицировали СВОЙ hydrated in-sync плейсхолдер
		// как plain → пере-выгрузка). Известная запись — ни задачи, ни
		// выгрузки (синхронный retry в роутере запрещён тестом
		// TestClassifyStateQueryTimeoutKeepsRouterAlive); неизвестная —
		// прежний фолбэк plain → upload (массовая выгрузка новых файлов при
		// congestion фильтра не голодает). Префикс «state query timed out» —
		// различимый от F-08.2 лог решения с путём (design «Пересечения»).
		if errors.Is(err, errStateQueryTimeout) {
			if _, known := p.knownPlaceholder(job.FileID, fsPath); known {
				logger.Warnf("close completion %s: state query timed out; known record; skip (no upload queued)", fsPath)
				return ingestTask{}, false
			}
			logger.Warnf("close completion %s: state query timed out; unknown record -> plain file -> upload", fsPath)
			return ingestTask{fsPath: fsPath, local: local, key: strings.ToLower(fsPath)}, true
		}
		// Definitive-отказ (не таймаут) — у записи нет плейсхолдерности
		// (plain-файл): основной путь новых файлов, семантика прежняя.
		// Класс ошибки — в лог (задача 1.1).
		logger.Debugf("close completion %s: no placeholder record (%v; class=%s) -> plain file -> upload", fsPath, err, filterErrorClassOf(err))
		return ingestTask{fsPath: fsPath, local: local, key: strings.ToLower(fsPath)}, true
	}
	if isPlaceholder && inSync && !isUntrackedLocalEdit(inSync, modified) {
		logger.Debugf("close completion %s: placeholder in sync -> ignore", fsPath)
		return ingestTask{}, false
	}
	if isPlaceholder {
		logger.Debugf("close completion %s: placeholder modified -> upload", fsPath)
	} else {
		logger.Debugf("close completion %s: plain file -> upload", fsPath)
	}
	return ingestTask{fsPath: fsPath, local: local, key: strings.ToLower(fsPath)}, true
}

// commitHydrationAfterClose — коммит собственной FETCH-гидрации на
// close-completion (change cfapi-fetch-hydration-commitment, design.md D1/D3):
// файл гидрировался на in-sync плейсхолдере с S_p != S_b; изменение
// объявленного размера до передачи данных невозможно (CfSetFileSizes
// отсутствует в SDK), а Update с Dehydrate нельзя выполнять при открытом
// хендле читателя — поэтому приведение выполняется здесь, после закрытия
// последнего хендла: UpdatePlaceholderByPath с метаданными СВЕЖЕЙ
// бэкенд-записи, задача выгрузки не создаётся.
//
// Флаги Update (D3): плейсхолдер остался in-sync — Dehydrate|VerifyInSync
// (как revalidatePlaceholder, events_apply.go: атомарная аттестация
// состояния — правку пользователя между FETCH и close не стирает, Q8);
// сигнатура отката (состояние не in-sync, размер на диске равен S_p из
// записи) — Dehydrate|MarkInSync (как adoption, placeholders.go:927-936).
// Pinned — пропуск коммита и ремонта, отказ остаётся (Q9): Update с
// DEHYDRATE на pinned платформа отклоняет. Возврат true — плейсхолдер
// приведён, запись регистра снята, close классифицируется «in sync →
// ignore»; false — запись остаётся, обычная классификация (страховка —
// гвард uploadSizeGuard в runIngest).
func (p *Provider) commitHydrationAfterClose(ctx context.Context, fsPath, key string, entry needsResizeEntry) bool {
	local := localJoin(p.root, fsPath)
	facts, err := p.placeholderFactsOf(local)
	if err != nil {
		logger.Warnf("close commit %s: placeholder facts: %v fetch-commit-failed point=close reason=placeholder", fsPath, err)
		return false
	}
	be, err := p.backendEntryStat(ctx, fsPath)
	if err != nil {
		logger.Warnf("close commit %s: backend entry: %v fetch-commit-failed point=close reason=backend", fsPath, err)
		return false
	}
	localFi, err := os.Lstat(local)
	if err != nil {
		logger.Warnf("close commit %s: lstat: %v fetch-commit-failed point=close reason=lstat", fsPath, err)
		return false
	}
	// Диагностика стенда (M5): состояние плейсхолдера и обеих версий в момент
	// решения — различает in-sync-ветку, откат до/после закрытия.
	logger.Infof("close commit %s: declared=%d insync=%v pinned=%v local=%d/%s backend=%d/%s fetch-commit-close",
		fsPath, facts.Declared, facts.InSync, facts.Pinned,
		localFi.Size(), localFi.ModTime().Format(time.RFC3339Nano),
		be.Size, time.Unix(be.MtimeSec, int64(be.MtimeNsec)).Format(time.RFC3339Nano))
	if facts.Pinned {
		logger.Infof("close commit %s: commit skipped (pinned) fetch-commit-skipped point=close reason=pinned", fsPath)
		return false
	}
	var updateFlags uint32
	mode := "force"
	switch {
	case facts.InSync:
		updateFlags = cfapi.UpdateFlagVerifyInSync
		mode = "verify"
	case localFi.Size() == entry.Declared:
		// Сигнатура отката: платформа вернула данные на диске к устаревшему
		// объявленному размеру — принудительный коммит версии backend
		// (правки пользователя нет: её размер был бы иным, R3).
		updateFlags = cfapi.UpdateFlagMarkInSync
	default:
		logger.Infof("close commit %s: commit skipped (no rollback signature: declared=%d on-disk=%d) fetch-commit-skipped point=close reason=no-signature", fsPath, entry.Declared, localFi.Size())
		return false
	}
	// Супрессия собственного события ДО Update (R7, как revalidatePlaceholder):
	// дегидратация/метаданные порождают события watcher'а на самого себя.
	p.markSelfEvent(key)
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.3): коммит гидрации — размещающая мутация (in-place Update,
	// identity не меняется — placedID = inode записи индекса).
	p.markSelfMutation(fsPath, 0, 0)
	if err := p.store.Update(local, makeFsMetadata(be), cfapi.UpdateFlagDehydrate|updateFlags); err != nil {
		p.settleSelfMutation(fsPath, false, 0, false)
		logger.Warnf("close commit %s: update placeholder: %v fetch-commit-failed point=close reason=update", fsPath, err)
		return false
	}
	p.needsResize.Commit(key)
	placedID := uint64(0)
	if p.idx != nil {
		if ino, ok := p.idx.LookupPath(fsPath); ok {
			placedID = ino
		}
	}
	p.settleSelfMutation(fsPath, false, placedID, true)
	logger.Infof("close commit %s: placeholder committed to backend version %d fetch-commit-ok point=close mode=%s", fsPath, be.Size, mode)
	return true
}

// uploadGuardDecision — решение гвара размера перед выгрузкой
// (change cfapi-fetch-hydration-commitment).
type uploadGuardDecision int

const (
	uploadProceed             uploadGuardDecision = iota // выгрузка как раньше
	uploadRefuseHydrationEcho                            // эхо откатанной FETCH-гидрации
)

// uploadSizeGuard — чистая функция решения гвара: отказ ТОЛЬКО по сигнатуре
// отката собственной гидрации — локальный файл меньше бэкенд-записи и
// совпадает с незакоммиченной записью регистра (L == S_p, B == S_b). Равные
// размеры и легитимные усечения без записи не блокируются (Q2/Q6); вердикт
// compareVersion сознательно не участвует (D4 — откат может обновить mtime).
func uploadSizeGuard(localSize, backendSize int64, pending needsResizeEntry, hasPending bool) uploadGuardDecision {
	if hasPending && localSize < backendSize && localSize == pending.Declared && backendSize == pending.Backend {
		return uploadRefuseHydrationEcho
	}
	return uploadProceed
}

// repairAfterGuardRefusal — ремонт плейсхолдера после отказа гвара
// (design.md D5): без него усечённый плейсхолдер остаётся на диске, и правка
// поверх него уйдёт на выгрузку после TTL. Флаги — Dehydrate|MarkInSync
// (сигнатура отката доказана гвардом, как в adoption placeholders.go:927-936);
// pinned — пропуск ремонта (Q9), запись остаётся, отказ гвара в силе. При
// успехе запись регистра снимается (fetch-commit-ok point=guard mode=force),
// при отказе — остаётся для повторной попытки (следующий close/задача).
func (p *Provider) repairAfterGuardRefusal(task ingestTask, be BackendEntry) {
	facts, err := p.placeholderFactsOf(task.local)
	switch {
	case err != nil:
		logger.Warnf("ingest %s: guard repair: placeholder facts: %v fetch-commit-failed point=guard reason=placeholder", task.fsPath, err)
		return
	case facts.Pinned:
		logger.Infof("ingest %s: guard repair skipped (pinned) fetch-commit-skipped point=guard reason=pinned", task.fsPath)
		return
	}
	// Супрессия собственного события ДО Update (R7, как в коммите на close):
	// дегидратация порождает события watcher'а на самого себя.
	p.markSelfEvent(task.key)
	// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
	// tasks 4.3): ремонт гварда — размещающая мутация (in-place Update).
	p.markSelfMutation(task.fsPath, 0, 0)
	if err := p.store.Update(task.local, makeFsMetadata(be), cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync); err != nil {
		p.settleSelfMutation(task.fsPath, false, 0, false)
		logger.Warnf("ingest %s: guard repair: update placeholder: %v fetch-commit-failed point=guard reason=update", task.fsPath, err)
		return
	}
	p.needsResize.Commit(task.key)
	placedID := uint64(0)
	if p.idx != nil {
		if ino, ok := p.idx.LookupPath(task.fsPath); ok {
			placedID = ino
		}
	}
	p.settleSelfMutation(task.fsPath, false, placedID, true)
	logger.Infof("ingest %s: placeholder repaired to backend version %d fetch-commit-ok point=guard mode=force", task.fsPath, be.Size)
}

// finalizeDeclaredSize — приведение объявленного размера плейсхолдера к
// размеру выгруженной версии (fix origin E12, change
// cfapi-fetch-hydration-commitment D9, спека «Приведение объявленного размера
// после выгрузки»): выгрузка, завершённая SetInSync БЕЗ пересоздания
// (placeholder-ветка finalizeIngest), оставляла declared устаревшим —
// плейсхолдер in-sync с declared != размеру backend при каждом чтении
// hydrate-ился с расхождением (FETCH-проба → регистр) и откатывался
// фильтром. Update с метаданными выгруженной версии и Dehydrate|VerifyInSync
// (VerifyInSync защищает правку пользователя — аттестация состояния
// фильтром, как в revalidatePlaceholder; MarkInSync здесь запрещён —
// в момент вызова in-sync только что установлен легитимно).
// Только добавочные шаги: declined declared актуален — как раньше; файл
// изменён после выгрузки / не in-sync — finalize-declared-stale (правка
// донесётся следующим close); отказ запроса/стата/Update —
// finalize-declared-failed, поведение как раньше.
func (p *Provider) finalizeDeclaredSize(task ingestTask, uploaded BackendEntry) {
	facts, err := p.placeholderFactsOf(task.local)
	if err != nil {
		logger.Warnf("ingest %s: finalize declared: placeholder facts: %v finalize-declared-failed", task.fsPath, err)
		return
	}
	if facts.Declared == uploaded.Size {
		return // объявленный размер актуален — поведение как раньше, Update нет
	}
	fi, err := os.Lstat(task.local)
	if err != nil {
		logger.Warnf("ingest %s: finalize declared: lstat: %v finalize-declared-failed", task.fsPath, err)
		return
	}
	if !facts.InSync || fi.Size() != uploaded.Size {
		// Файл изменён после выгрузки (либо платформа сняла in-sync):
		// приводить declared нельзя — правка донесётся следующим close.
		logger.Infof("ingest %s: declared=%d uploaded=%d on-disk=%d insync=%v finalize-declared-stale reason=changed", task.fsPath, facts.Declared, uploaded.Size, fi.Size(), facts.InSync)
		return
	}
	if err := p.store.Update(task.local, makeFsMetadata(uploaded), cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagVerifyInSync); err != nil {
		logger.Warnf("ingest %s: finalize declared: update placeholder: %v finalize-declared-failed", task.fsPath, err)
		return
	}
	logger.Infof("ingest %s: declared %d -> %d finalize-declared-fixed", task.fsPath, facts.Declared, uploaded.Size)
}

// ingestRouter — маршрутизатор NOTIFY-очередей диспетчера (design.md D5/D8):
// CloseCompletion — классификация выгрузки (этап 5); переименования и
// удаления (файлы и каталоги по *_IS_DIRECTORY-флагам) и создание каталогов
// (запасной механизм U9 — watcher) — распространение в backend ТОЛЬКО
// известных плейсхолдеров (этап 6, задачи 6.1–6.2). NOTIFY-задания не
// требуют ответа CfExecute — Complete не нужен.
func (p *Provider) ingestRouter(ctx context.Context, db *ingestDebouncer, d *cfapi.Dispatcher, stop chan struct{}) {
	// Опрос отброшенных заданий диспетчера (change fix-cfapi-write-meta-
	// create, задача 5.1): рост Dropped() — потерянные close-уведомления или
	// события (переполнение очередей) — компенсируется локальным сканом
	// (причина queue-overflow); одно предупреждение на приращение.
	poll := p.dropPollInterval
	if poll <= 0 {
		poll = defaultDropPollInterval
	}
	drops := time.NewTicker(poll)
	defer drops.Stop()
	var lastDropped int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-drops.C:
			if cur := d.Dropped(); cur > lastDropped {
				p.requestLocalRescan("queue-overflow")
				logger.Warnf("dispatcher dropped %d job(s) (total %d) [notify_dropped]", cur-lastDropped, cur)
			}
			lastDropped = d.Dropped()
		case job := <-d.CloseCompletion():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_FILE_CLOSE_COMPLETION: path=%q size=%d flags=%#x", job.Path, job.FileSize, job.Flags)
			// Флаг Deleted (rm файла с незавершённой выгрузкой, change
			// cfapi-close-completion-deleted): обработка удаления ДО
			// классификации — исчезнувшая запись классифицировалась
			// «plain → upload» и рождала зомби-задание «cannot find;
			// skipped», объект оставался в backend до сверки. Watcher-путь
			// в ветку не попадает: job собирается вручную с нулевым Flags
			// (watcher.go). true — файл жив, ниже обычная классификация.
			if job.Flags&cfapi.CallbackCloseCompletionFlagDeleted != 0 {
				if !p.handleCloseCompletionDeleted(job) {
					continue
				}
			}
			// Фильтр не шлёт CLOSE_COMPLETION на провайдерские
			// MARK_IN_SYNC-создания: callback-путь — всегда правка
			// пользователя, супрессия не применяется (fromWatcher=false).
			if task, ok := p.classifyNotifyClose(ctx, job, false); ok {
				db.submit(task)
			}
		case job := <-d.FileRenamed():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_FILE_RENAMED: %q -> %q", job.SourcePath, job.TargetPath)
			p.notifyRenamePaths(ctx, job.SourcePath, job.TargetPath, job.FileID, false, job.ConnectionKey, job.TransferKey, job.RequestKey)
		case job := <-d.FileDeleted():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_FILE_DELETED: path=%q", job.Path)
			p.notifyDeletePath(job.Path, job.FileID, false, job.ConnectionKey, job.TransferKey, job.RequestKey)
		case job := <-d.Dehydrate():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_DEHYDRATE: path=%q flags=%#x reason=%d", job.Path, job.Flags, job.Reason)
			p.notifyDehydrate(job)
		case job := <-d.DirectoryCreated():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_DIRECTORY_CREATED: path=%q", job.Path)
			p.notifyDirCreate(ctx, job.Path)
		case job := <-d.DirectoryRenamed():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_DIRECTORY_RENAMED: %q -> %q", job.SourcePath, job.TargetPath)
			p.notifyRenamePaths(ctx, job.SourcePath, job.TargetPath, 0, true, job.ConnectionKey, job.TransferKey, job.RequestKey)
		case job := <-d.DirectoryDeleted():
			if job == nil {
				continue
			}
			logger.Debugf("NOTIFY_DIRECTORY_DELETED: path=%q", job.Path)
			p.notifyDeletePath(job.Path, 0, true, job.ConnectionKey, job.TransferKey, job.RequestKey)
		}
	}
}

// handleCloseCompletionDeleted — ветка CLOSE_COMPLETION с флагом Deleted
// (CF_CALLBACK_CLOSE_COMPLETION_FLAG_DELETED 0x1, change
// cfapi-close-completion-deleted): rm файла с незавершённой выгрузкой не
// доставляет NOTIFY_DELETE — фильтр отвечает только CLOSE_COMPLETION с этим
// флагом; классификатор флаги не читал и ставил исчезнувшую запись в
// выгрузку («plain → upload») — зомби-задание «cannot find; skipped»
// (runIngest: отказ открытия), объект оставался в backend до сверки.
//
// Гейты (design D2): read-only — как notifyDeletePath (игнор с одним
// notice); вне sync root — игнор; файл жив — Warn и ОБЫЧНАЯ классификация
// (ложный флаг даёт максимум лишние delete/create в потоке событий, без
// потери данных); ошибка stat вне класса not-exist/delete-pending — выход
// без выгрузки и без удаления; файла НЕТ (не существует либо delete-pending
// — окно удаления, design D5: имя уже снято, хендлы ещё держат, os.Stat
// отвечает ERROR_DELETE_PENDING вместо not-exist) — снятие активной
// выгрузки (то же действие, что REMOVED watcher'а, без раннего выхода),
// замена ожидающей выгрузки журнала на OpDelete (ReplaceUploadWithDelete)
// и удаление известной записи. «Известна» = поиск в индексе (knownPlaceholder
// по FileID/пути) ИЛИ активная/ожидающая выгрузка пути — у незавершённой
// выгрузки нового файла записи в реестре плейсхолдеров нет (plain-файлы не
// индексируются). Неизвестная запись — ничего, НИКОГДА не «plain → upload».
//
// Удаление подтверждённой/частичной версии при выгрузке пути — через журнал
// формой «по inode» (как в runIngest после Flush): прямое propagateDelete
// здесь гоняло бы удаление с порциями записи активной выгрузки; replay
// чистит backend (ENOENT — исполнено, inode проверяется при replay).
// Известная запись БЕЗ выгрузки — тем же ядром, что NOTIFY_DELETE
// (deletePlaceholderCore, БЕЗ ACK — у CLOSE_COMPLETION нет ack-операции);
// отказ backend — повтор через журнал.
//
// Возврат true — колбэк подлежит обычной классификации classifyNotifyClose.
// Каталоги не обрабатываются: CF_CALLBACK_CLOSE_COMPLETION_FLAGS признака
// каталога не несёт (только Deleted), stat-гейт отсеивает каталоги так же,
// как классификатор; все прочие задания ветки обрабатываются как файлы.
// Одна строка следа на исход (задача 2.4): путь, FileID, результат stat,
// источник известности, решение.
func (p *Provider) handleCloseCompletionDeleted(job *cfapi.NotifyFileCloseCompletionJob) bool {
	if p.readOnly {
		p.readOnlyNotice()
		return false
	}
	// Путь backend канонизируется по индексу (change
	// fix-cfapi-backend-path-case): удаление известной записи идёт по
	// verbatim-пути из byIno, а не по регистру задания фильтра.
	fsPath := p.backendPathOf(p.fsPathOf(job.Path))
	if fsPath == "" || fsPath == "/" {
		logger.Debugf("close deleted %q: outside sync root, ignored", job.Path)
		return false
	}
	key := strings.ToLower(fsPath)
	local := localJoin(p.root, fsPath)
	fi, statErr := os.Stat(local)
	var statNote string
	switch {
	case statErr == nil && fi.IsDir():
		logger.Debugf("close deleted %s: directory close, ignored (no dir marker in job)", fsPath)
		return false
	case statErr == nil:
		// Файл жив: флаг ложный либо окно delete-pending не наступило —
		// удаление не распространяется и не журналируется (спека «Флаг
		// Deleted при живом файле»).
		logger.Warnf("close deleted %s: deleted flag set but the file is on disk (fileID=%d size=%d); normal classification", fsPath, job.FileID, job.FileSize)
		return true
	case os.IsNotExist(statErr):
		statNote = "missing"
	case errors.Is(statErr, windows.ERROR_DELETE_PENDING):
		// Окно delete-pending (design D5): тот же исход «файла нет»
		// (design D2 шаг 3 «not-exist, включая delete-pending»).
		statNote = "delete-pending"
	default:
		logger.Warnf("close deleted %s: stat: %v (fileID=%d); no upload and no delete", fsPath, statErr, job.FileID)
		return false
	}
	// Файла нет: выгрузка невозможна — иначе зомби-задание; снятие активной
	// выгрузки и ведение журнала ДО гейта известности (инварианты design D3
	// не зависят от того, известна ли запись индексу).
	p.activeMu.Lock()
	h, active := p.activeUploads[key]
	p.activeMu.Unlock()
	pending := p.journal != nil && p.journal.HasPending(OpUpload, fsPath)
	// inode — из индекса (по FileID либо пути); не известна — 0 (форма «по
	// inode»: replay проверит identity; 0 — по пути, индекс не трогается,
	// fix-1.4).
	ino, knownIdx := uint64(0), false
	if p.idx != nil {
		ino, knownIdx = p.knownPlaceholder(job.FileID, fsPath)
	}
	if active {
		// Отмена активной выгрузки — то же действие, что ветка REMOVED
		// (handleLocalRemoved), но БЕЗ раннего выхода: продолжаем журнал.
		h.cancel.Store(true)
	}
	if pending {
		// Ожидающая выгрузка заменяется удалением (nil «нечего заменять» —
		// не ошибка); путь/регистр — от заменённой операции.
		if err := p.journal.ReplaceUploadWithDelete(fsPath, ino); err != nil {
			logger.Warnf("close deleted %s: journal replace upload with delete: %v", fsPath, err)
		}
	}
	var known []string
	if active {
		known = append(known, "active-upload")
	}
	if pending {
		known = append(known, "pending-upload")
	}
	if knownIdx {
		known = append(known, "index")
	}
	switch {
	case active || pending:
		// Выгрузка пути была: удаление — через журнал (спека «Активная
		// выгрузка отменяется»: OpDelete ожидает в журнале; замену pending
		// уже поставила ReplaceUploadWithDelete).
		if p.journal == nil {
			// Журнала нет (нет каталога состояния): повторов не будет —
			// частичную запись backend снимает ядро сразу (ino может быть 0).
			coreStatus, outcome := p.deletePlaceholderCore(fsPath, ino, false, job.FileID)
			if coreStatus == cfapi.StatusSuccess {
				logger.Infof("close deleted %s: fileID=%d stat=%s known=%s -> upload canceled, delete outcome=%s (no journal, ino=%d)", fsPath, job.FileID, statNote, strings.Join(known, "+"), outcome, ino)
			} else {
				logger.Infof("close deleted %s: fileID=%d stat=%s known=%s -> upload canceled, delete failed (no journal, ino=%d)", fsPath, job.FileID, statNote, strings.Join(known, "+"), ino)
			}
			break
		}
		if active && !pending {
			p.journalAdd(JournalOp{Type: OpDelete, Path: fsPath, Ino: ino})
		}
		logger.Infof("close deleted %s: fileID=%d stat=%s known=%s -> upload canceled, delete queued (ino=%d)", fsPath, job.FileID, statNote, strings.Join(known, "+"), ino)
	case knownIdx:
		// Известная запись без выгрузки — та же логика, что NOTIFY_DELETE,
		// но БЕЗ ACK (ack-операции у CLOSE_COMPLETION нет); отказ backend —
		// повтор через журнал (rm пользователя здесь ретраить нечем).
		// Исход — фактический (design п. 6): «delete propagated» безусловно
		// лживо при подавлении (живой таймлайн 11.12); при отказе backend
		// исхода нет — факт в строке ошибки ядра.
		coreStatus, outcome := p.deletePlaceholderCore(fsPath, ino, false, job.FileID)
		if coreStatus != cfapi.StatusSuccess {
			p.journalAdd(JournalOp{Type: OpDelete, Path: fsPath, Ino: ino})
			logger.Infof("close deleted %s: fileID=%d stat=%s known=%s -> delete failed, journal queued (ino=%d)", fsPath, job.FileID, statNote, strings.Join(known, "+"), ino)
		} else {
			logger.Infof("close deleted %s: fileID=%d stat=%s known=%s -> delete outcome=%s (ino=%d)", fsPath, job.FileID, statNote, strings.Join(known, "+"), outcome, ino)
		}
	default:
		// Неизвестная запись — ничего (спека «Флаг Deleted на
		// неотслеживаемом отсутствующем пути»), никогда не «plain → upload».
		logger.Debugf("close deleted %s: fileID=%d stat=%s; entry unknown to the provider, nothing to upload or propagate", fsPath, job.FileID, statNote)
	}
	return false
}

// readOnlyNotice — однократный лог режима без записи для notify-операций
// (спека «Режим без записи»: локальные изменения не передаются в backend).
func (p *Provider) readOnlyNotice() {
	p.readOnlyOnce.Do(func() {
		logger.Info("read-only mode: local changes are not uploaded to the volume (--read-only)")
	})
}

// knownPlaceholder — известен ли провайдеру путь как плейсхолдер (задача
// 6.2, спека «Распространение удалений...»: передача только для записей,
// известных как плейсхолдеры): inode в индексе (по FileID уведомления либо
// по пути). Неизвестные записи и локальные plain-файлы пользователя в
// backend не передаются никогда.
func (p *Provider) knownPlaceholder(fileID uint64, fsPath string) (uint64, bool) {
	if fileID != 0 {
		if _, ok := p.idx.Path(fileID); ok {
			return fileID, true
		}
	}
	return p.idx.LookupPath(fsPath)
}

// statSource — минимальная поверхность открытого дескриптора выгрузки для
// гейта «не плейсхолдер» (change cfapi-not-a-cloud-file-known-skip): решение
// принимается на ТОМ ЖЕ дескрипторе, из которого шла бы выгрузка (design п. 1
// — классификатор роутера смотрит на другой дескриптор, две точки могли бы
// разойтись); *os.File удовлетворяет, тесты подменяют отказ Stat.
type statSource interface {
	Stat() (os.FileInfo, error)
}

// sameAsBackendEntry — дескриптор открытого файла совпадает с записью backend
// по размеру и mtime (секунды и наносекунды, строго, без допуска — допуск мог
// бы дать ложный skip для правки того же размера в пределах допуска).
// Каталог с обеих сторон — расхождение (выгрузке подлежат только файлы).
// Инод backend условием НЕ является (равенство инод на всех путях фактурой
// не подтверждено, design п. 3) — только логируется.
func sameAsBackendEntry(fi os.FileInfo, be BackendEntry) bool {
	if be.IsDir || fi.IsDir() {
		return false
	}
	mt := fi.ModTime()
	return fi.Size() == be.Size &&
		mt.Unix() == be.MtimeSec &&
		uint32(mt.Nanosecond()) == be.MtimeNsec
}

// backendEntryStat — запись backend по пути задачи для гейта: полный
// BackendEntry (размер, mtime с наносекундами) есть только у листера
// (BackendFS.List — ReaddirPlus), ibackend.Stat несёт только inode и тип.
// Записи нет — os.ErrNotExist («не найдено»); прочие ошибки — как есть.
func (p *Provider) backendEntryStat(ctx context.Context, fsPath string) (BackendEntry, error) {
	if p.backend == nil {
		return BackendEntry{}, errors.New("backend lister unavailable")
	}
	entries, err := p.backend.List(ctx, path.Dir(fsPath))
	if err != nil {
		return BackendEntry{}, err
	}
	base := path.Base(fsPath)
	for _, e := range entries {
		if e.Name == base {
			return e, nil
		}
	}
	return BackendEntry{}, os.ErrNotExist
}

// skipKnownUnchanged — гейт «не плейсхолдер + известен + неизменён» (change
// cfapi-not-a-cloud-file-known-skip, design п. 4): запрос состояния ответил
// ERROR_NOT_A_CLOUD_FILE, запись известна, а запись backend хранит размер и
// mtime, равные дескриптору открытого файла, — содержимое уже выгружено и не
// менялось; выгрузка вместе с финализацией и окном подавления self-event не
// нужна (зомби-гонка suppression-удалений 11.12). Любая ошибка stat'а любой
// стороны (включая «не найдено») — false: прежний путь plain → upload, гейт
// не имеет права превращать неопределённость в невыгруженные изменения.
// Одна строка на оценку ДО решения — обе стороны сравнения (ino, path,
// local_size, local_mtime, backend_size, backend_mtime RFC3339Nano,
// backend_ino) и один из трёх суффиксов: skip (no upload) / upload (plain;
// changed) / upload (plain; backend stat failed). ino — запись индекса (для
// строки гейта; FileID до задачи не доносится).
func (p *Provider) skipKnownUnchanged(ctx context.Context, f statSource, fsPath string, ino uint64) bool {
	fi, lerr := f.Stat()
	if lerr != nil {
		logger.Warnf("ingest %s: not-a-cloud-file gate: local stat: %v -> upload (plain; backend stat failed)", fsPath, lerr)
		return false
	}
	be, berr := p.backendEntryStat(ctx, fsPath)
	if berr != nil {
		logger.Warnf("ingest %s: not-a-cloud-file gate: backend stat: %v -> upload (plain; backend stat failed)", fsPath, berr)
		return false
	}
	skip := sameAsBackendEntry(fi, be)
	suffix := "-> upload (plain; changed)"
	if skip {
		suffix = "-> skip (no upload)"
	}
	logger.Infof("ingest %s: not-a-cloud-file gate: ino=%d path=%s local_size=%d local_mtime=%s backend_size=%d backend_mtime=%s backend_ino=%d %s",
		fsPath, ino, fsPath, fi.Size(), fi.ModTime().Format(time.RFC3339Nano),
		be.Size, time.Unix(be.MtimeSec, int64(be.MtimeNsec)).Format(time.RFC3339Nano), be.Inode, suffix)
	return skip
}

// insyncGate — исход верификации in-sync плейсхолдера в воркере. Прежний
// контракт (diverged/localSize/backendSize/err — change
// insync-size-mismatch-gate) расширен арбитражем подозрения (change
// cfapi-offline-edit-startup-reconcile): verdict — полный вердикт сверки и
// entry — запись backend для конфликтной копии (значимы при haveEntry),
// localMtime — локальное время модификации (имя копии, как у донора
// freshness.go). err — «нет доказательства» (stat/лист/каталог/запись
// отсутствует): diverged=false, вердикт недоказан.
type insyncGate struct {
	verdict     freshVerdict
	haveEntry   bool
	diverged    bool
	localSize   int64
	backendSize int64
	localMtime  time.Time
	entry       BackendEntry
	err         error
}

// verifyInsyncDivergence — верификация расхождения in-sync плейсхолдера
// перед пропуском задачи (change insync-size-mismatch-gate, design.md §3):
// локальные размер/mtime (StatOf — os.Lstat, логический размер плейсхолдера)
// против записи backend родительского каталога (backendEntryStat — свежий
// List БЕЗ кэша; частота редка по построению — вызов только на in-sync
// skip задач, поставленных walk-ом, memo намеренно не делается, риск R7)
// через готовый compareVersion (freshness.go). diverged — только
// freshLocalNewer: гейт повторяет решение walk на свежем List, строго
// консервативнее walk. Не-файл, ошибки stat/листа, запись отсутствует,
// запись-каталог — не diverged (err — причина для строки лога; nil при
// «верного вердикта нет»): гейт не имеет права превращать неопределённость
// в сброс состояния (spec «Нет доказательства»). Полный вердикт при
// haveEntry нужен арбитражу подозрения: backendNewer/ambiguous при
// признаке — конфликтная копия, equal при признаке — сброс + выгрузка.
func (p *Provider) verifyInsyncDivergence(ctx context.Context, task ingestTask) insyncGate {
	size, mtime, isDir, serr := osStore{}.StatOf(task.local)
	if serr != nil {
		return insyncGate{err: serr}
	}
	if isDir {
		return insyncGate{err: fmt.Errorf("%s is a directory", task.local)}
	}
	be, berr := p.backendEntryStat(ctx, task.fsPath)
	if berr != nil {
		return insyncGate{err: berr}
	}
	if be.IsDir {
		return insyncGate{err: fmt.Errorf("%s: backend entry is a directory", task.fsPath)}
	}
	v := insyncGate{
		haveEntry:   true,
		verdict:     compareVersion(size, mtime, be),
		localSize:   size,
		backendSize: be.Size,
		localMtime:  mtime,
		entry:       be,
	}
	v.diverged = v.verdict == freshLocalNewer
	return v
}

// backendHasEntry — существует ли запись backend по пути (проверка ложного
// ENOENT при rename: цель есть — запись валидна).
func (p *Provider) backendHasEntry(mctx meta.Context, fsPath string) bool {
	_, _, err := p.ibackend.Stat(mctx, fsPath)
	return err == 0
}

// deleteOpName — имя backend-операции удаления для следа трассировки.
func deleteOpName(isDir bool) string {
	if isDir {
		return "Rmdir"
	}
	return "Unlink"
}

// deleteENOKind — классификация ENOENT при удалении ИЗВЕСТНОЙ записи
// (change fix-cfapi-backend-path-case, задачи 3.1–3.2): absent — записи в
// backend нет совсем (фантом-детектор); deleted-case — найден ровно один
// регистровый вариант имени с совпавшим inode и удаление исполнено по нему
// (H1); ambiguous — кандидаты неоднозначны (больше одного или чужая
// идентичность), ничего не удалено; quiet — классификация не выполнялась
// (запись неизвестна, штатные каталоговые ENOENT replay, отказ листинга
// родителя, отказ удаления кандидата).
type deleteENOKind int

const (
	enoentQuiet       deleteENOKind = iota
	enoentAbsent                    // backend=absent
	enoentDeletedCase               // backend=deleted-case
	enoentAmbiguous                 // backend=ambiguous
)

// marker — маркер в строке исхода (grep-стабильность: значение
// outcome=propagated не меняется, маркер добавляется суффиксом); quiet — пустой.
func (k deleteENOKind) marker() string {
	switch k {
	case enoentAbsent:
		return "backend=absent"
	case enoentDeletedCase:
		return "backend=deleted-case"
	case enoentAmbiguous:
		return "backend=ambiguous"
	default:
		return ""
	}
}

// outcomeLine — строка исхода с маркером классификации ENOENT (change
// fix-cfapi-backend-path-case, задача 3.1): базовое значение исхода
// (outcome=propagated) сохраняется, маркер — суффикс той же строки.
func outcomeLine(base deleteOutcome, kind deleteENOKind) deleteOutcome {
	if m := kind.marker(); m != "" {
		return base + deleteOutcome(" "+m)
	}
	return base
}

// resolveDeleteENOENT — наблюдаемость и ремонт регистрового сдвига при
// ENOENT удаления известной записи (change fix-cfapi-backend-path-case,
// задачи 3.1–3.2; H1 включён решением владельца 13.12). Родительский
// каталог backend листится ОДИН раз (новый I/O — только аномальный путь,
// design.md Invariants): ровно один регистровый вариант имени с совпавшим
// inode — удаление по нему (backend=deleted-case, WARN); кандидатов нет —
// backend=absent + WARN (ino, путь); больше одного или чужой inode —
// backend=ambiguous + WARN, НИЧЕГО не удалять. Отказ листинга — quiet
// (идемпотентный ENOENT как раньше). Возврат — errno для вызывающего:
// 0 — запись удалена (по кандидату), ENOENT — записи нет (индекс чистит
// вызывающий), прочее — отказ удаления кандидата (транзиентный повтор).
func (p *Provider) resolveDeleteENOENT(mctx meta.Context, fsPath string, ino uint64, isDir bool) (deleteENOKind, syscall.Errno) {
	if p.backend == nil {
		return enoentQuiet, syscall.ENOENT
	}
	dir := path.Dir(fsPath)
	base := path.Base(fsPath)
	entries, err := p.backend.List(mctx, dir)
	if err != nil {
		logger.Debugf("delete %s: case-repair parent listing failed: %v (ino=%d)", fsPath, err, ino)
		return enoentQuiet, syscall.ENOENT
	}
	var candidates []BackendEntry
	for _, e := range entries {
		if strings.EqualFold(e.Name, base) {
			candidates = append(candidates, e)
		}
	}
	switch {
	case len(candidates) == 0:
		logger.Warnf("delete %s: backend=absent; entry known to the index but missing in backend (ino=%d)", fsPath, ino)
		return enoentAbsent, syscall.ENOENT
	case len(candidates) == 1 && candidates[0].Inode == ino:
		cand := fsJoin(dir, candidates[0].Name)
		var eno syscall.Errno
		if isDir || candidates[0].IsDir {
			eno = p.ibackend.Rmdir(mctx, cand)
		} else {
			eno = p.ibackend.Delete(mctx, cand)
		}
		if eno != 0 {
			// Отказ БЕЗ точного маркера успеха (grep-стабильность): мониторинг
			// фантомов ищет «backend=deleted-case» — неудачный ремонт не имеет
			// права матчить его (не исполнено — не deleted-case).
			logger.Warnf("delete %s: deleted-case removal FAILED via %s: errno=%d (ino=%d)", fsPath, cand, eno, ino)
			return enoentQuiet, eno
		}
		logger.Warnf("delete %s: backend=deleted-case; removed via %s (ino=%d)", fsPath, cand, ino)
		return enoentDeletedCase, 0
	default:
		logger.Warnf("delete %s: backend=ambiguous; %d case-variant entries in %s; nothing removed (ino=%d)", fsPath, len(candidates), dir, ino)
		return enoentAmbiguous, syscall.ENOENT
	}
}

// propagateDelete — удаление известного плейсхолдера в backend (задачи
// 6.1–6.2): fs.Unlink (файл) / fs.Rmdir (каталог); ENOENT — записи уже нет
// (исполнено), для известной записи — с классификацией и ремонтом
// регистрового сдвига (resolveDeleteENOENT). Успех — индекс чистится
// (каталог — с потомками). Второй возврат — классификация ENOENT для
// маркера в строке исхода (задача 3.1).
func (p *Provider) propagateDelete(mctx meta.Context, fsPath string, ino uint64, isDir bool) (syscall.Errno, deleteENOKind) {
	// Трассировка U19: backend-хоп до/после (fs.Unlink/Rmdir → meta).
	logger.Debugf("delete %s: backend %s...", fsPath, deleteOpName(isDir))
	var eno syscall.Errno
	if isDir {
		eno = p.ibackend.Rmdir(mctx, fsPath)
	} else {
		eno = p.ibackend.Delete(mctx, fsPath)
	}
	logger.Debugf("delete %s: backend done, errno=%v", fsPath, eno)
	kind := enoentQuiet
	if eno == syscall.ENOENT && ino != 0 {
		// ENOENT известной записи — классификация + H1 (change
		// fix-cfapi-backend-path-case 3.1/3.2); отказ удаления кандидата —
		// возвращается как обычная ошибка (транзиентный повтор).
		kind, eno = p.resolveDeleteENOENT(mctx, fsPath, ino, isDir)
	}
	if eno != 0 && eno != syscall.ENOENT {
		return eno, kind
	}
	if err := p.idx.Delete(ino); err != nil {
		logger.Warnf("delete %s: index: %v", fsPath, err)
	}
	if isDir {
		if _, err := p.idx.DeletePrefix(fsPath); err != nil {
			logger.Warnf("delete %s: index prefix: %v", fsPath, err)
		}
	}
	return 0, kind
}

// notifyDeletePath — NOTIFY_FILE_DELETED / NOTIFY_DIRECTORY_DELETED (задачи
// 6.1–6.2; U19, живая проба 27.11: удаление blocked-style — rm пользователя
// не завершается, пока провайдер не ответит ACK_DELETE; каталоги — тот же
// OS-колбэк с флагом *_IS_DIRECTORY, отдельной ack-операции для них нет).
// Известный плейсхолдер → удаление в backend; sync root — никогда
// (однократный Warn); неизвестное/локальное — игнор. ЛЮБОЙ исход завершается
// РОВНО ОДНИМ AnswerDelete (defer — инвариант): backend-успех (и ENOENT —
// записи уже нет) → StatusSuccess, локальное удаление завершается; отказ
// backend → код отказа — фильтр завершает rm ошибкой, локальная запись
// остаётся, состояние консистентно, повтор — rm пользователя после
// восстановления (спека «Удаление офлайн»: «после повтора» ls не содержит
// запись); ENOTEMPTY каталога — исключение (change cfapi-delete-dir-defer):
// ACK StatusSuccess с отложенным донесением через журнал; unknown/plain/
// sync-root/read-only — StatusSuccess (не блокировать
// пользователя; удаление plain-файла — локальное, backend не трогается).
// Тело удаления (гейты, супрессия, propagateDelete, errno-ветки) — общее
// с веткой CLOSE_COMPLETION флага Deleted: deletePlaceholderCore.
func (p *Provider) notifyDeletePath(localPath string, fileID uint64, isDir bool, conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey) {
	// Трассировка U19: вход задания и исход ack — по ним ретест отличает
	// «фильтр не вызвал callback», «задание не дошло до движка» и «hang
	// внутри обработки».
	logger.Debugf("notify delete: path=%q fileID=%d isDir=%v", localPath, fileID, isDir)
	status := cfapi.StatusSuccess
	defer func() {
		logger.Debugf("notify delete %q: handled; ACK_DELETE status=0x%x", localPath, status)
		if err := p.istore.AnswerDelete(conn, transferKey, requestKey, cfapi.OperationAckDeleteFlagNone, status); err != nil {
			logger.Warnf("ack delete %q: %v", localPath, err)
		}
	}()
	if p.readOnly {
		p.readOnlyNotice()
		return
	}
	if p.ibackend == nil || p.idx == nil {
		return // режим этапа 1 (без data path) — распространять нечем
	}
	// Путь backend канонизируется по индексу (change
	// fix-cfapi-backend-path-case): удаление известной записи — по
	// verbatim-пути из byIno (известность по LookupPath не зависит от
	// регистра — ключ lower).
	fsPath := p.backendPathOf(p.fsPathOf(localPath))
	if fsPath == "" {
		logger.Debugf("delete %q: outside sync root, ignored", localPath)
		return
	}
	ino, known := p.knownPlaceholder(fileID, fsPath)
	if !known {
		logger.Debugf("delete %s: not a known placeholder; ignored (local entries are never propagated)", fsPath)
		return
	}
	var outcome deleteOutcome
	status, outcome = p.deletePlaceholderCore(fsPath, ino, isDir, fileID)
	// Фактический исход (design п. 6): при отказе backend исхода нет —
	// факт только в строке ошибки ядра.
	if outcome != "" {
		logger.Infof("delete %s: outcome=%s", fsPath, outcome)
	}
}

// deleteOutcome — фактический исход распространения удаления (design п. 6,
// change cfapi-not-a-cloud-file-known-skip): значение поля outcome в строке
// лога завершённого удаления. Пустое — передача в backend завершилась
// ошибкой: факт — строка ошибки ядра, исход propagated/suppressed не
// записывается никогда.
type deleteOutcome string

const (
	outcomeNotApplicable  deleteOutcome = "not-applicable" // досрочный выход без подавления и без передачи (readOnly/этап-1/sync root)
	outcomeSuppressed     deleteOutcome = "suppressed"     // собственное событие применителя — в backend не передавалось
	outcomePropagated     deleteOutcome = "propagated"     // передано в backend, включая идемпотентный ENOENT
	outcomeDeleteDeferred deleteOutcome = "deferred"       // ENOTEMPTY каталога: в backend сейчас не передано, донесение через журнал (change cfapi-delete-dir-defer)
)

// deletePlaceholderCore — ядро распространения удаления ИЗВЕСТНОЙ записи в
// backend, общее для NOTIFY_DELETE / NOTIFY_DIRECTORY_DELETED
// (notifyDeletePath — статус идёт в ACK_DELETE defer'ом) и ветки
// CLOSE_COMPLETION с флагом Deleted (handleCloseCompletionDeleted —
// ack-операции у колбэка НЕТ, статус игнорируется; отказ backend повторит
// журнал, см. ветку). Гейты: read-only (спека «Режим без записи»), режим
// этапа 1 (без data path), sync root (никогда не удаляется, однократный
// Warn), эхо мутации применителя — первым решает реестр собственных
// мутаций (change fix-cfapi-self-event-identity 3.3, removal-таблица
// design.md: в полёте / живой размещённый / счётчик / identity — echo;
// чужая идентичность или отсутствие живого размещённого — real, окно не
// применяется; undecided — прежнее окно supress-фолбэком пути — записи в
// backend уже нет, индекс убран — или убирается — самой мутацией; без
// обращения к backend и без изменения индекса). sigFileID — идентичность
// сигнала удаления (FileID задания; 0 — неизвестна, каталоги и watcher-
// REMOVED её не несут) — НЕ резолв inode вызывающего. Гейт известности и
// резолв inode — на вызывающем (ветка Deleted знает «известность» шире
// индекса — активная/ожидающая выгрузка); ino == 0 допустим — чистка
// индекса no-op.
// Возврат — статус исхода для ACK NOTIFY_DELETE (неуспех — только отказ
// backend; повтор: у notify-пути rm пользователя, у close-ветки журнал; ENOTEMPTY
// каталога — исключение (change cfapi-delete-dir-defer): ACK StatusSuccess с
// отложенным донесением через журнал, исход outcomeDeleteDeferred) и
// фактический исход для строки лога вызывающего (design п. 6): строка
// «delete propagated» безусловно — лжива при подавлении (живой таймлайн
// 11.12), исход печатает вызывающий по фактическому выходу ядра.
func (p *Provider) deletePlaceholderCore(fsPath string, ino uint64, isDir bool, sigFileID uint64) (cfapi.NTStatus, deleteOutcome) {
	if p.readOnly {
		p.readOnlyNotice()
		return cfapi.StatusSuccess, outcomeNotApplicable
	}
	if p.ibackend == nil || p.idx == nil {
		return cfapi.StatusSuccess, outcomeNotApplicable // режим этапа 1 (без data path) — распространять нечем
	}
	if fsPath == "/" {
		// Инвариант design.md: удаление sync root никогда не передаётся в
		// backend — serve при следующем старте пересоздаёт каталог.
		p.syncRootWarnOnce.Do(func() {
			logger.Warnf("sync root %s deletion is never propagated to the backend", p.root)
		})
		return cfapi.StatusSuccess, outcomeNotApplicable
	}
	verdict, reason := p.selfMutationGate(fsPath, selfMutationRemoval, sigFileID, p.selfMutationAlive(fsPath))
	switch verdict {
	case gateEcho:
		logger.Debugf("delete %s: self event suppressed by registry (reason=%s)", fsPath, reason)
		return cfapi.StatusSuccess, outcomeSuppressed
	case gateReal:
		// Чужой сигнал при живой записи — настоящее удаление пользователя:
		// окно не применяется (removal-таблица design.md).
	default: // gateUndecided — фолбэк: окно по пути как раньше
		if suppressed, _ := p.selfEventSuppressed(strings.ToLower(fsPath)); suppressed {
			logger.Debugf("delete %s: self event suppressed (applier mutation window, reason=window)", fsPath)
			return cfapi.StatusSuccess, outcomeSuppressed
		}
	}
	mctx := meta.WrapWithCancel(context.Background(), uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	eno, enoKind := p.propagateDelete(mctx, fsPath, ino, isDir)
	switch {
	case eno == 0:
		logger.Debugf("delete %s: removed from backend", fsPath)
	case eno == syscall.ENOTEMPTY:
		// Отложенное удаление каталога (change cfapi-delete-dir-defer, форма
		// проверки — как в executeDeleteOp): backend-каталог непуст (удаления
		// детей в полёте, лаг меты, чужие записи). Локально каталог уже пуст —
		// rm пользователя завершаем успехом, донесение берёт на себя журнал:
		// запись «по inode» (идентичность) ДО ACK, индекс НЕ снимается (он
		// нужен decomposeDeleteDir для потомков и сверке). Replayer исполнит
		// через executeDeleteOp → decomposeDeleteDir (дети из индекса в
		// голову, родитель в хвост); дубликат от guard B дедуплицируется
		// ключом Type+lower(Path). ENOTEMPTY из backend доказывает
		// каталог-ность записи, поэтому в журнале IsDir:true независимо от
		// ветки вызова (файловая Delete-ветка ENOTEMPTY не встречает — ветка
		// безопасна и для неё: executeDeleteOp различает тип по EISDIR).
		if p.journal != nil && p.journal.HasPending(OpDelete, fsPath) {
			// Дубликат (guard B / прежний отказ поставили OpDelete раньше) —
			// запись уже ждёт, свежий ts не нужен (гвард Ack не сбрасывается).
			logger.Debugf("delete %s: directory not empty; delete already pending in journal", fsPath)
		} else {
			p.journalAdd(JournalOp{Type: OpDelete, Path: fsPath, Ino: ino, IsDir: true})
		}
		logger.Warnf("delete %s: backend directory not empty; removal deferred to journal (%d known children) [delete_dir_deferred]", fsPath, len(p.idx.PathsInDir(fsPath)))
		return cfapi.StatusSuccess, outcomeDeleteDeferred
	case permanentJournalErrno(eno):
		// fix-1.5 (data-safe): индекс НЕ снимать — запись остаётся и в
		// backend, и в индексе; notify-путь завершает rm ошибкой, состояние
		// консистентно. close-ветка повторит через журнал (replayer снимет
		// перманентно — повтор невозможен по определению).
		logger.Warnf("delete %s: %v (delete denied; entry kept in backend and index)", fsPath, eno)
		return cfapi.StatusFromErrno(eno), ""
	default:
		logger.Warnf("delete %s: %v (transient; retry via user rm, journal or next reconcile)", fsPath, eno)
		return cfapi.StatusFromErrno(eno), ""
	}
	// Идемпотентный исход: передано и исполнено (включая ENOENT — записи уже
	// нет). Маркер классификации ENOENT известной записи (backend=absent/
	// deleted-case/ambiguous) — суффикс строки исхода, значение
	// outcome=propagated не меняется (change fix-cfapi-backend-path-case 3.1).
	return cfapi.StatusSuccess, outcomeLine(outcomePropagated, enoKind)
}

// notifyDehydrate — NOTIFY_DEHYDRATE (fix-cfapi-followups 29.11, дефект
// «placeholder dehydrate виснет навсегда»): дегидратация blocked-style —
// фильтр блокирует вызывающий процесс CfDehydratePlaceholder до ACK_DEHYDRATE;
// до регистрации этого callback'а провайдер не отвечал никогда и CLI вис
// навсегда (расследование 29.11). Ответ: РОВНО ОДИН AnswerDehydrate
// (defer — инвариант) со StatusSuccess немедленно, без backend-действий НАД
// ЗАПИСЬЮ. ACK безусловен — никаких веток readOnly/ib==nil (в отличие от
// notifyDeletePath): фильтр дегидратацию выполняет сам, контент записи
// провайдеру трогать нечего даже в read-only (unpin не передаёт ничего в
// backend); StatusSuccess семантически правилен без проверок — контент записи
// гарантированно в backend к моменту, когда она могла стать in-sync
// (инвариант U18-α: Flush подтверждён до дегидратации/замены), а
// validate-политика не включается (DehydrationPolicy не задаётся) — терять
// нечего, отказ не нужен никогда. fsPathOf/индекс не нужны: никакой
// распространяемой операции уведомление не несёт. ЕДИНСТВЕННОЕ действие
// провайдера — сброс состояния агрегации файла (change
// fix-cfapi-readahead-stale-stream, design.md D5) ПОСЛЕ ACK (спека
// «Границы и сброс состояния агрегации»): закрытие кэш-хэндла и ожидание
// выхода фон-заполнения ответа фильтру не задерживают.
func (p *Provider) notifyDehydrate(job *cfapi.NotifyDehydrateJob) {
	// Трассировка U19: вход задания и исход ack — по ним ретест отличает
	// «фильтр не вызвал callback» от «hang внутри обработки».
	status := cfapi.StatusSuccess
	defer func() {
		logger.Debugf("notify dehydrate %q: handled; ACK_DEHYDRATE status=0x%x", job.Path, status)
		if err := p.istore.AnswerDehydrate(job.ConnectionKey, job.TransferKey, job.RequestKey, cfapi.OperationAckDehydrateFlagNone, status); err != nil {
			logger.Warnf("ack dehydrate %q: %v", job.Path, err)
		}
		// Сброс состояния агрегации файла при дегидратации (change
		// fix-cfapi-readahead-stale-stream, design.md D5) — ПОСЛЕ ACK:
		// сброс закрывает хэндл и ждёт выхода фона, ответ фильтру не ждёт.
		// Файл без состояния — no-op без записи.
		if p.fetchAgg != nil {
			p.fetchAgg.resetIno(job.FileID, aggResetDehydrate)
		}
	}()
	logger.Debugf("notify dehydrate %q: fileID=%d flags=%#x reason=%d", job.Path, job.FileID, job.Flags, job.Reason)
}

// propagateRename — переименование известного плейсхолдера в backend и
// проводка индекса: inode нового пути пере-резолвится через backend Stat
// нового пути (rename в meta сохраняет inode — сверяется); каталог — пути
// потомков (RenamePrefix). ENOENT старой записи — ошибка перманентная
// (запись снята другим клиентом/журналом), индекс чистится.
func (p *Provider) propagateRename(mctx meta.Context, oldFsPath, newFsPath string, ino uint64, isDir bool) syscall.Errno {
	// Трассировка U19: backend-хоп до/после (fs.Rename → meta.Rename).
	logger.Debugf("rename %s -> %s: backend Rename...", oldFsPath, newFsPath)
	eno := p.ibackend.Rename(mctx, oldFsPath, newFsPath)
	logger.Debugf("rename %s -> %s: backend done, errno=%v", oldFsPath, newFsPath, eno)
	if eno != 0 {
		return eno
	}
	if err := p.indexAfterBackendRename(mctx, oldFsPath, newFsPath, ino, isDir); err != nil {
		logger.Warnf("rename %s -> %s: index: %v", oldFsPath, newFsPath, err)
	}
	return 0
}

// notifyRenamePaths — NOTIFY_FILE_RENAMED / NOTIFY_DIRECTORY_RENAMED (задачи
// 6.1–6.2; U19: blocked-style — mv пользователя не завершается без
// ACK_RENAME; каталоги — тот же OS-колбэк с флагом *_IS_DIRECTORY).
// Известный плейсхолдер → переименование в backend, индекс — на новый путь
// (inode сохраняется/пере-резолвится); sync root и неизвестные записи — игнор
// (plain-файл пользователя по новому пути выгрузит классификация
// watcher-события RENAMED_NEW_NAME). ЛЮБОЙ исход — РОВНО ОДИН AnswerRename
// (defer), КРОМЕ эха переноса применителя: гейт selfRenameSuppressed
// (change cfapi-self-rename-ack) завершает уведомление БЕЗ ACK_RENAME —
// фильтр подтверждения эха не ждёт (факт DIR_MOVED: перенос проходит
// мгновенно), а CfExecute на нём заведомо невалиден (0x80070057,
// E_INVALIDARG — запрос фильтр уже не знает). Для остальных исходов:
// backend-успех и ложный ENOENT (гонка — цель уже существует,
// fix-1.8) → StatusSuccess; отказ backend → код отказа — фильтр завершает mv
// ошибкой, запись остаётся на старом имени (локально и в backend),
// состояние консистентно, повтор — mv пользователя после восстановления.
// Изменённый плейсхолдер вне in-sync ПОСЛЕ успешного переименования
// (модификация в окне коалисинга — задание по старому пути снимется)
// ставится в выгрузку по новому пути.
func (p *Provider) notifyRenamePaths(ctx context.Context, sourcePath, targetPath string, fileID uint64, isDir bool, conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey) {
	// Трассировка U19 — см. notifyDeletePath.
	logger.Debugf("notify rename: %q -> %q fileID=%d isDir=%v", sourcePath, targetPath, fileID, isDir)
	status := cfapi.StatusSuccess
	// ACK_RENAME эха переноса применителя не отправляется (change
	// cfapi-self-rename-ack): фильтр уведомление-эхо ни на что не ждёт
	// (факт DIR_MOVED), а CfExecute на нём заведомо невалиден — 0x80070057
	// (E_INVALIDARG) с Warn на каждый перенос применителя. ACK пользовательских
	// rename и всех прочих веток — без изменений.
	ackFilter := true
	defer func() {
		if !ackFilter {
			logger.Debugf("notify rename %q -> %q: handled; ACK_RENAME skipped (self rename)", sourcePath, targetPath)
			return
		}
		logger.Debugf("notify rename %q -> %q: handled; ACK_RENAME status=0x%x", sourcePath, targetPath, status)
		if err := p.istore.AnswerRename(conn, transferKey, requestKey, cfapi.OperationAckRenameFlagNone, status); err != nil {
			logger.Warnf("ack rename %q -> %q: %v", sourcePath, targetPath, err)
		}
	}()
	if p.readOnly {
		p.readOnlyNotice()
		return
	}
	if p.ibackend == nil || p.idx == nil {
		return
	}
	// Old — существующая запись: канонизация по индексу (change
	// fix-cfapi-backend-path-case). New — НОВОЕ имя: канонизация запрещена
	// (design.md D2): LookupPath(new) — это запись old по lower-ключу,
	// канонизация схлопнула бы case-only rename в no-op.
	oldFsPath := p.backendPathOf(p.fsPathOf(sourcePath))
	newFsPath := p.fsPathOf(targetPath)
	if oldFsPath == "" || newFsPath == "" {
		logger.Debugf("rename %q -> %q: outside sync root, ignored", sourcePath, targetPath)
		return
	}
	if oldFsPath == "/" || newFsPath == "/" {
		p.syncRootWarnOnce.Do(func() {
			logger.Warnf("sync root %s operations are never propagated to the backend", p.root)
		})
		return
	}
	if oldFsPath == newFsPath {
		return // no-op переименование (потерянная пара dir-событий)
	}
	// Эхо переноса применителя (fix-cfapi-events-echo-identity D2):
	// опознаётся по ПАРЕ путей, записанной применителем ДО os.Rename
	// (markSelfRename), — для файлов и каталогов одинаково. Окно супрессии
	// по пути (прежде — только для каталогов) подавляло бы и реальный mv
	// пользователя тех же путей: перенос в этом месте — собственный только
	// при точном совпадении пары (FR-RACE-005, design.md D5 риск 1: в гонке
	// «событие раньше переноса индекса» известный плейсхолдер передавался бы
	// в backend вторично — ENOENT снял бы запись индекса с НОВОГО пути).
	// Уведомление с иной парой (mv пользователя в любом окне) обрабатывается
	// как обычно; даже без совпадения пары повторный перенос безвреден
	// (ENOENT при существующей цели переносит индекс, fix-1.8).
	if p.selfRenameSuppressed(oldFsPath, newFsPath) {
		logger.Debugf("rename %s -> %s: self event suppressed (applier rename)", oldFsPath, newFsPath)
		ackFilter = false // эхо переноса — без ACK_RENAME (cfapi-self-rename-ack)
		return
	}
	ino, known := p.knownPlaceholder(fileID, oldFsPath)
	if !known {
		logger.Debugf("rename %s -> %s: not a known placeholder; ignored", oldFsPath, newFsPath)
		return
	}
	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	eno := p.propagateRename(mctx, oldFsPath, newFsPath, ino, isDir)
	switch {
	case eno == 0:
		logger.Debugf("rename %s -> %s: renamed in backend", oldFsPath, newFsPath)
	case eno == syscall.ENOENT && p.backendHasEntry(mctx, newFsPath):
		// Ложный ENOENT (гонка: переименование успел исполнить другой
		// источник/клиент) — цель существует: индекс переносим, валидную
		// запись не сносим (fix-1.8); исход для пользователя успешный.
		logger.Debugf("rename %s -> %s: ENOENT raced, target exists; keeping entry", oldFsPath, newFsPath)
		if err := p.indexAfterBackendRename(mctx, oldFsPath, newFsPath, ino, isDir); err != nil {
			logger.Warnf("rename %s -> %s: index: %v", oldFsPath, newFsPath, err)
		}
	case eno == syscall.ENOENT:
		logger.Warnf("rename %s -> %s: backend entry is gone; dropped", oldFsPath, newFsPath)
		if err := p.idx.Delete(ino); err != nil {
			logger.Warnf("rename %s: index: %v", oldFsPath, err)
		}
		if isDir {
			if _, err := p.idx.DeletePrefix(oldFsPath); err != nil {
				logger.Warnf("rename %s: index prefix: %v", oldFsPath, err)
			}
		}
		status = cfapi.StatusObjectNameNotFound
	case permanentJournalErrno(eno) || eno == syscall.ENOTEMPTY || eno == syscall.EEXIST:
		logger.Warnf("rename %s -> %s: %v (permanent; dropped)", oldFsPath, newFsPath, eno)
		status = cfapi.StatusFromErrno(eno)
	default:
		logger.Warnf("rename %s -> %s: %v; acknowledged with error (retry via user mv)", oldFsPath, newFsPath, eno)
		status = cfapi.StatusFromErrno(eno)
	}
	if eno != 0 || isDir {
		return // отказ — локальный mv будет откачен фильтром; каталоги не выгружаются
	}
	// Изменённый плейсхолдер, переименованный в окне коалисинга: задание по
	// старому пути снимется (файла нет) — выгрузка по новому пути
	// (callback-семантика: супрессия не применяется). Задача от события
	// пользователя — originEvent (ревью 1 MINOR 4/D5: гвард регресса
	// не действует).
	newLocal := localJoin(p.root, newFsPath)
	if info, err := p.istore.StandardInfo(newLocal); err == nil && info.InSyncState != cfapi.InSyncStateInSync {
		if task, ok := p.classifyNotifyClose(ctx, &cfapi.NotifyFileCloseCompletionJob{Path: targetPath}, false); ok {
			task.origin = originEvent
			p.queueUpload(task)
		}
	}
}

// propagateDirCreate — распространение создания каталога в backend (спека
// «Новый каталог»): Mkdir (EEXIST — запись уже есть, не ошибка), inode —
// через backend Stat, локальный каталог конвертируется в плейсхолдер
// (MARK_IN_SYNC — как в create-примитиве walk, design.md D6.4) и попадает
// в индекс.
func (p *Provider) propagateDirCreate(ctx context.Context, fsPath string) error {
	local := localJoin(p.root, fsPath)
	fi, err := os.Stat(local)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return permanentOpErrorf("%s is not a directory", local)
	}
	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	eno := p.ibackend.Mkdir(mctx, fsPath)
	if eno != 0 && eno != syscall.EEXIST {
		return eno
	}
	ino, _, serr := p.ibackend.Stat(mctx, fsPath)
	if serr != 0 {
		return serr
	}
	// Наш плейсхолдер уже на диске (гонка с walk: его конверсия могла
	// отстать от индекса) — усыновление без повторной конверсии.
	if exists, isPh, serr := p.store.StateOf(local); serr == nil && exists && isPh {
		if err := p.idx.Put(ino, fsPath); err != nil {
			logger.Warnf("mkdir %s: index: %v", fsPath, err)
		}
		return nil
	}
	if _, known := p.idx.Path(ino); known {
		// Конверсия — от walk (createEntry), inode уже его: не конвертируем
		// повторно (повторная конверсия плейсхолдера отвергается фильтром).
		if err := p.idx.Put(ino, fsPath); err != nil {
			logger.Warnf("mkdir %s: index: %v", fsPath, err)
		}
		return nil
	}
	identity := make([]byte, 8)
	binary.LittleEndian.PutUint64(identity, ino)
	if cerr := p.store.Convert(local, true, identity, cfapi.ConvertFlagMarkInSync); cerr != nil {
		return fmt.Errorf("convert %s: %w", fsPath, cerr)
	}
	if err := p.idx.Put(ino, fsPath); err != nil {
		logger.Warnf("mkdir %s: index: %v", fsPath, err)
	}
	return nil
}

// notifyDirCreate — создание каталога в sync root (задача 6.1, точка D5
// «Создание каталога»; источник — запасной механизм U9: watcher подаёт
// dir-события ADDED в очередь DirectoryCreated диспетчера): walk-созданные
// каталоги (индекс) и каталоги в повторе журнала — skip; новый каталог →
// backend Mkdir + convert + индекс; недоступный hub → журнал (replayer).
func (p *Provider) notifyDirCreate(ctx context.Context, localPath string) {
	// Трассировка U19 — см. notifyDeletePath (исходы логируются в ветках ниже).
	logger.Debugf("notify dir create: path=%q", localPath)
	if p.readOnly {
		p.readOnlyNotice()
		return
	}
	if p.ibackend == nil || p.idx == nil {
		return
	}
	fsPath := p.fsPathOf(localPath)
	if fsPath == "" || fsPath == "/" {
		logger.Debugf("dir create %q: outside sync root, ignored", localPath)
		return
	}
	if _, known := p.idx.LookupPath(fsPath); known {
		logger.Debugf("dir create %s: known placeholder (walk), skipped", fsPath)
		return
	}
	if p.journal != nil && p.journal.HasPending(OpMkdir, fsPath) {
		return // повтор уже ведёт replayer
	}
	err := p.propagateDirCreate(ctx, fsPath)
	switch {
	case err == nil:
		logger.Infof("ingest %s: directory created, in sync", fsPath)
	case errors.Is(err, os.ErrNotExist), isPermanentOpError(err):
		logger.Debugf("dir create %s: %v; dropped", fsPath, err)
	case permanentJournalErrno(errToErrno(err)):
		logger.Warnf("dir create %s: %v (permanent; dropped)", fsPath, err)
	default:
		logger.Warnf("dir create %s: %v; queued for retry", fsPath, err)
		p.journalAdd(JournalOp{Type: OpMkdir, Path: fsPath})
	}
}

// errToErrno — errno из цепочки ошибки (для классификации перманентности).
func errToErrno(err error) syscall.Errno {
	var eno syscall.Errno
	if errors.As(err, &eno) {
		return eno
	}
	return 0
}

// ingestWorker — воркер пула выгрузки: задание из коалисера → runIngest.
// Остановка — отмена ctx или закрытие stop (воркер дорабатывает текущий
// файл; недоведённые задания повторятся сверкой при старте — design.md D9).
func (p *Provider) ingestWorker(ctx context.Context, in <-chan ingestTask, stop chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case task := <-in:
			if task.fsPath == "" {
				continue
			}
			p.runIngest(ctx, task)
		}
	}
}

// runIngest выгружает один файл (design.md D8 шаги 3–5, D9): локальный файл
// открывается на чтение (не более ingestOpenAttempts попыток при отказе в
// совместном доступе — change cfapi-ingest-open-budget; кулдаун пути
// пропускает открытие целиком), содержимое пишется в backend порциями не
// больше BlockSize, Truncate доводит длину, Flush подтверждает версию
// атомарно; только после успешного Flush — финализация (finalizeIngest):
// заменой на плейсхолдер (U18-α) либо пометкой in-sync изменённого
// плейсхолдера.
//
// Неуспешные операции пишутся в журнал (задача 6.3, design.md D9): отказ
// записи/Truncate/Flush (недоступный hub — спека «Отложенные операции при
// недоступном hub»), занятость файла на replace-after-upload — повтор
// replayer'ом с нарастающей паузой, в том числе после перезапуска.
// Возврат ошибки — для replayer'а (журнала): nil — исполнено/исполнение
// не требуется; opPermanentError — снять с учёта; прочее — повторить.
// Воркеры пула результат игнорируют (повтор — следующий close/журнал).
//
// Отмена при удалении локального файла в окне выгрузки (задача 6.5): флаг
// uploadHandle проверяется между порциями (версия не подтверждена —
// задание просто снимается) и сразу после Flush (версия подтверждена,
// локальная запись удалена пользователем — журнал: удаление по inode).
func (p *Provider) runIngest(ctx context.Context, task ingestTask) error {
	// Датчик активной выгрузки (change add-progress-markers): инкремент/
	// декремент вокруг задания — единая точка для воркеров пула и replayer'а
	// журнала (оба источника сходятся здесь).
	p.progress.ingestActive.Add(1)
	defer p.progress.ingestActive.Add(-1)
	started := time.Now()
	// Регистрация активной выгрузки ДО захвата мьютекса пути (change
	// fix-cfapi-replay-idempotency, задача 2.1/D2): replayer видит идущую
	// выгрузку (errUploadInFlight), не блокируясь на мьютексе; снятие с
	// учёта — ПОСЛЕ освобождения мьютекса (defer-LIFO).
	h := &uploadHandle{}
	p.trackUpload(task.key, h)
	unlock := p.uploadPathLock(task.key)
	// Мы владеем путём — регистрация ОБЯЗАТЕЛЬНА (ревью 2 MINOR 5):
	// ожидающая задача, чей ранний trackUpload был no-op поверх живой
	// регистрации владельца, после захвата мьютекса становится владельцем;
	// REMOVED в любой момент её работы ставит флаг отмены, replayer видит
	// in-flight. Отмена при раннем выходе до захвата невозможна: untrack
	// сработает по идентичности (чужая регистрация не тронется).
	p.trackUploadOwner(task.key, h)
	defer p.untrackUpload(task.key, h)
	defer unlock()
	// Намерение выгрузки (change fix-cfapi-replay-idempotency, задача
	// 2.2/D2, инвариант I-2): write-ahead — OpUpload пути в журнале до
	// первого байта в backend; снимается (Ack снимка) на успехе финализации
	// и на всех выходах «ничего делать не надо», остаётся при любом отказе и
	// исходах stuck/blocked/unstable — оборванная выгрузка переживает
	// жёсткий останов и завершается replayer'ом. Гейты in-sync/known с этого
	// момента видят операцию (journalHolds применителя накрывает все идущие
	// выгрузки, I-5).
	var intent *JournalOp
	if p.journal != nil {
		in, ierr := p.journal.Intent(JournalOp{Type: OpUpload, Path: task.fsPath})
		if ierr != nil {
			logger.Warnf("ingest %s: journal intent: %v", task.fsPath, ierr)
		} else {
			intent = in
		}
	}
	// ackIntent — снятие намерения на выходах без задачи (см. Execution Flow 1
	// design.md); noopExit — та же точка с маркером journal_upload_noop для
	// повторов (задача завершилась без записи в backend по гейту или гварду).
	ackIntent := func() {
		if intent == nil {
			return
		}
		if aerr := p.journal.Ack(intent); aerr != nil {
			logger.Warnf("ingest %s: journal ack intent: %v", task.fsPath, aerr)
		}
	}
	noopExit := func(reason string) {
		if task.origin == originReplay {
			logger.Infof("journal upload %s: no-op (%s) [journal_upload_noop]", task.fsPath, reason)
		}
		ackIntent()
	}
	// Повторная классификация на момент обработки: за задержку коалисинга
	// состояние могло измениться (выгружено параллельным заданием, сверткой,
	// файл удалён/переименован пользователем) — тот же честный
	// STANDARD-запрос под потолком времени (см. boundedSyncState, U19).
	// modified — носитель подозрения из ТОГО ЖЕ ответа (change
	// cfapi-offline-edit-startup-reconcile: признак перечитывается на
	// исполнении, детекторы только ставят задачу).
	isPlaceholder, inSync, modified, _, _, serr := p.boundedSyncState(ctx, task.local)
	// Гейт «не плейсхолдер + известен + неизменён» (change
	// cfapi-not-a-cloud-file-known-skip): известность и inode записи для
	// решения и строки гейта. Известность — тем же способом, что у ветки
	// таймаута ниже (FileID до задачи не доносится — по пути); НЕизвестная
	// запись ведёт прежний plain → upload вообще без backend.Stat. Сама
	// сверка — после открытия дескриптора источника (gateKnown/gateIno):
	// решение принимается на том же дескрипторе, из которого шла бы
	// выгрузка.
	var gateIno uint64
	var gateKnown bool
	if serr != nil {
		if ctx.Err() != nil {
			// Остановка во время повтора занятой записи — задание снимается
			// (недоведённое повторится следующим событием/рестартом).
			return nil
		}
		if errors.Is(serr, errStateQueryTimeout) {
			// Таймаут — unknown, а не «не плейсхолдер» (design B-(ii),
			// change cfapi-ingest-sync-guard): вторая точка обработки
			// (живой таймлайн 11.12 — второй таймаут здесь). Известная
			// запись (FileID задания до задачи не доносится — только по
			// пути) — задание снимается БЕЗ записи в backend (спека
			// «Таймаут при повторной классификации воркера»); повтор —
			// следующий close правки. Неизвестная — прежний фолбэк
			// plain → upload + Warn. Префикс лога различим от F-08.2.
			if _, known := p.idx.LookupPath(task.fsPath); known {
				logger.Warnf("ingest %s: state query timed out on reclassification; known record; task dropped (no upload)", task.fsPath)
				noopExit("known-record-timeout")
				return nil
			}
			// Гейт stale_readopt (change fix-cfapi-stale-readopt): неизвестная
			// запись с атрибут-положительным источником — виртуализованный
			// плейсхолдер без локального контента. Фолбэк «выгрузка как новый
			// файл» залил бы пустышку поверх серверного контента (живой кейс
			// 18.12: pending-оп реплея на stale-плейсхолдере старой эры).
			// Проверка — дешёвый os.Stat без STANDARD-запроса: тот уже висел
			// (U19), повторного зависания быть не должно.
			if _, isPhAttr, aerr := p.store.StateOf(task.local); aerr == nil && isPhAttr {
				logger.Warnf("ingest %s: state query timed out on reclassification; stale dehydrated placeholder; upload forbidden [stale_readopt]", task.fsPath)
				noopExit("stale-readopt")
				return nil
			}
			logger.Warnf("ingest %s: state query timed out on reclassification; unknown record -> uploading as new file", task.fsPath)
			isPlaceholder, inSync, modified = false, false, 0
		} else {
			// Definitive-отказ запроса — у записи нет плейсхолдерности
			// (plain-файл): выгружаем как новый (семантика классификации).
			// Класс ошибки — в лог (задача 1.1).
			logger.Debugf("ingest %s: no placeholder record (%v; class=%s) -> uploading as new file", task.fsPath, serr, filterErrorClassOf(serr))
			isPlaceholder, inSync, modified = false, false, 0
			// Определённый ответ «не плейсхолдер» (ERROR_NOT_A_CLOUD_FILE) для
			// известной записи — кандидат на пропуск: фильтр мог отвязать файл
			// в suppression-гонке удаления при уже выгруженном содержимом.
			// Прочие definitive-отказы и неизвестные записи — прежний путь.
			if cfapi.IsNotAPlaceholder(serr) {
				gateIno, gateKnown = p.idx.LookupPath(task.fsPath)
			}
		}
	}
	if isPlaceholder && inSync {
		// Гейт расхождения (change insync-size-mismatch-gate, design.md §3):
		// in-sync по STANDARD-запросу не гарантирует совпадения с backend —
		// правка при живом оплока-держателе или при выключенном serve
		// оставляет флаг, а поставленная walk-ом выгрузка такого плейсхолдера
		// прежде гасла здесь (broken promise). Верификация свежим List:
		// не freshLocalNewer (в т.ч. устаревший листинг walk-а — бэкенд уже
		// равен локальной записи) — пропуск как прежде, состояние не тронуто.
		// Подозрение (признак перечитан выше с тем же STANDARD-ответа,
		// change cfapi-offline-edit-startup-reconcile) уводит исходы в
		// арбитраж: equal — сброс + выгрузка, backendNewer/ambiguous —
		// конфликтная копия без выгрузки исходного пути; modified=0 —
		// прежние ветки без мутаций (G8 цел).
		g := p.verifyInsyncDivergence(ctx, task)
		suspect := isUntrackedLocalEdit(inSync, modified)
		switch {
		case g.err != nil:
			// «no evidence» и ошибка сверки различимы в диагностике, но в
			// штатном пропуске причина не печатается (ревью P3: шум «<nil>»).
			// Подозрение при недоказанной сверке (stat/List/каталог,
			// ОТСУТСТВИЕ записи backend — backendEntryStat отвечает ошибкой):
			// исход арбитража требует вердикта (конфликтная копия строится от
			// записи, сброс+выгрузка — от равных версий); выгрузка без
			// вердикта могла бы затереть чужую версию — консервативный skip
			// с Warn-маркером (повтор — следующее событие/рестарт).
			if suspect {
				logger.Warnf("ingest %s: suspect state; gate error: %v; skipped [suspect_arbitrated] verdict=unknown outcome=skipped-no-evidence", task.fsPath, g.err)
				noopExit("suspect-no-evidence")
				return nil
			}
			logger.Debugf("ingest %s: already in sync, skipped (gate error: %v)", task.fsPath, g.err)
			noopExit("insync-gate-error")
			return nil
		case g.diverged:
			logger.Infof("ingest %s: in-sync placeholder diverged from backend; local=%d backend=%d [insync_size_mismatch_gate]", task.fsPath, g.localSize, g.backendSize)
			// Сброс залипшего in-sync под бюджетом (мы под uploadPathLock):
			// гард реестра зависших вызовов и Warn при неудаче — общий с
			// исходом «равные метаданные при локальной записи».
			p.resetInSyncGuarded(ctx, task)
			// Дальше задача идёт как not-in-sync: кулдаун → реестр stuck →
			// открытие → skipKnownUnchanged (бэкенд 6 vs локально 23 → mismatch →
			// выгрузка) → finalize → честный MarkInSync.
			inSync = false
		case suspect && g.haveEntry && g.verdict == freshEqual:
			// Равные метаданные при локальной записи (same-size-правка,
			// наследие до-D9): прежний skip оставлял бы файл в подозрении
			// навсегда, reset без выгрузки скрывал бы невыгруженную правку.
			// Сброс in-sync + выгрузка без потерь (запись hub равна локали
			// по размеру и времени; finalize сбрасывает modified) — спека
			// «Равные метаданные при локальной записи».
			if p.events != nil {
				p.events.incCounter(cntSuspectUpload)
			}
			logger.Infof("ingest %s: suspect with equal metadata; local=%d backend=%d [suspect_arbitrated] verdict=equal outcome=reset-upload", task.fsPath, g.localSize, g.backendSize)
			p.resetInSyncGuarded(ctx, task)
			inSync = false
		case suspect && g.haveEntry:
			// backendNewer/ambiguous при признаке (обе стороны правили):
			// конфликтная копия локального содержимого (донор freshness.go —
			// ветка out-of-sync backendNewer), затем плейсхолдер версии
			// бэкенда createEntry-примитивом; выгрузка исходного пути и сброс
			// in-sync не выполняются (спека «Свежий List подтверждает
			// backendNewer»). Повторная задача того же пути — плейсхолдер уже
			// версии бэкенда (equal, modified=0) — прежний skip: вторая
			// копия не создаётся (спека «Повторная задача»).
			if p.events == nil {
				// применителя нет (подписка выключена) — копию создать нечем:
				// прежний skip + Warn (повтор — следующее событие/рестарт;
				// выгрузка затёрла бы чужую версию — недопустимо)
				logger.Warnf("ingest %s: suspect, verdict=%s; events consumer disabled, conflict copy unavailable; skipped [suspect_arbitrated] verdict=%s outcome=skipped-noevents", task.fsPath, g.verdict, g.verdict)
				noopExit("suspect-noevents")
				return nil
			}
			parentRel, _ := splitEventPath(task.fsPath)
			if _, ok := p.events.makeConflictCopy(parentRel, task.fsPath, task.local, g.localMtime); !ok {
				logger.Warnf("ingest %s: conflict copy failed; skipped [suspect_arbitrated] verdict=%s outcome=conflict-copy-failed", task.fsPath, g.verdict)
				noopExit("conflict-copy-failed")
				return nil
			}
			if kind, cerr := createEntry(p, parentRel, g.entry); kind != resultCreated {
				// копия правок сохранена; записи плейсхолдера на пути нет,
				// индекс освобождается — рекреация следующим событием/walk
				// (имя свободно, inode вне индекса → to-create)
				if derr := p.idx.Delete(g.entry.Inode); derr != nil {
					logger.Warnf("ingest %s: index delete failed: %v", task.fsPath, derr)
				}
				logger.Warnf("ingest %s: placeholder recreate failed: %v; skipped [suspect_arbitrated] verdict=%s outcome=conflict-copy-failed", task.fsPath, g.verdict, cerr)
				noopExit("recreate-failed")
				return nil
			}
			p.events.incCounter(cntSuspectConflict)
			logger.Infof("ingest %s: untracked local edit preserved as conflict copy [suspect_arbitrated] verdict=%s outcome=conflict-copy", task.fsPath, g.verdict)
			noopExit("conflict-copy")
			return nil
		default:
			// не подозрение (modified=0) при равных/чужих/неопределённых
			// версиях — прежний пропуск без мутаций
			logger.Debugf("ingest %s: already in sync, skipped", task.fsPath)
			noopExit("insync-skip")
			return nil
		}
	}
	// Кулдаун заблокированного источника (change cfapi-ingest-open-budget,
	// после skip-гейта до mctx): недавний исход «занят» по пути — задача
	// завершается тем же исходом БЕЗ единого вызова открытия (воркер
	// свободен немедленно; повтор — replayer'ом). TTL удваивается, но СРОК
	// не переносится (см. ingestBlockedMark).
	if remain, blocked := p.ingestBlockedActive(task.key); blocked {
		return p.blockedSourceOutcome(task, 0, fmt.Errorf("cooldown active, %s left", remain.Truncate(time.Second)))
	}
	// Гейт реестра зависших вызовов (change cfapi-ingest-read-deadline,
	// design.md §3, сразу после гейта кулдауна, ДО открытия): живая запись
	// ЛЮБОЙ фазы пути — перенос задачи без обращения к файлу (ожидание
	// заняло бы воркер — то самое, что лечим); OpUpload остаётся в журнале,
	// кулдаун продлевается удвоением до потолка (Q5).
	if live := p.ingestStuckLive(task.key); len(live) > 0 {
		return p.stuckSourceOutcome(ctx, task, 0, stuckRegistryReason(live))
	}
	// cctx — контекст вызовов под бюджетом (change cfapi-ingest-read-deadline):
	// создаётся ОДИН раз на задачу и переиспользуется всеми фазами (открытие,
	// каждая порция чтения; не на каждый чанк); отмена — Stop (фаза B, через
	// stopCtx) либо ctx воркера.
	cctx, ccancel := p.boundedCtx(ctx)
	defer ccancel()
	src, fi, err := p.openLocalSharedRead(cctx, task.local, task.key)
	if err != nil {
		if errors.Is(err, errSourceStuck) {
			// Исход «зависло»: вызов открытия не вернулся за бюджет
			// (change cfapi-ingest-read-deadline) — журнал и кулдаун без
			// дальнейших попыток; проверка ДО ветки остановки: исход
			// stuck-by-stop несёт запись реестра и журнал.
			return p.stuckSourceOutcome(ctx, task, 1, err)
		}
		if ctx.Err() != nil {
			// Остановка во время паузы между попытками (задача 2.3):
			// задание снимается без исхода «занят» и без записи в журнал
			// (недоведённое повторится следующим событием/рестартом).
			return nil
		}
		if errors.Is(err, errSourceBlocked) {
			// Исход «источник занят»: бюджет попыток открытия исчерпан
			// (change cfapi-ingest-open-budget) — журнал и кулдаун, воркер
			// свободен; причина — последний отказ совместного доступа.
			cause := errors.Unwrap(err)
			if cause == nil {
				cause = err
			}
			return p.blockedSourceOutcome(task, ingestOpenAttempts, cause)
		}
		// Файл удалён до выгрузки (или нечитаем): задание отменяется —
		// задание не ставится в журнал (выгружать нечего); защита
		// подтверждённых версий — REMOVED/ReplaceUploadWithDelete (6.5).
		logger.Warnf("ingest %s: open local: %v; skipped", task.fsPath, err)
		// Файла нет — выгружать нечего; намерение снято (ревью 1 MINOR 7:
		// replayer снял бы операцию перманентно — same outcome напрямую).
		ackIntent()
		return permanentOpErrorf("local file %s is gone", task.fsPath)
	}
	// Первый успешный запуск по пути снимает кулдаун — ТОЛЬКО после
	// успешной ВТОРОЙ пробы «нет писателя» (ревью 2 MINOR 6): сброс после
	// одного лишь открытия стирал запись кулдауна до пробы, и каждый повтор
	// занятого файла снова считался «первым» (Warn unstable на каждом
	// повторе). Сброс переехал к квитанции полноты (после 3485 ниже).
	// Владение дескриптором — через ownedFile (change
	// cfapi-ingest-read-deadline, design.md §2a): после оставления порции
	// чтения (MarkAbandoned) deferred-страховка молчит — реальный дескриптор
	// закрывает оставленная горутина ровно один раз.
	srcOf := newOwnedFile(src)
	// Закрыть ДО финализации (defer-страховка — для ранних выходов): convert/
	// update плейсхолдера не должен видеть лишних открытых хендлов процесса
	// (живая диагностика этапа 5: файл оставался залоченным, пока serve жив).
	srcClosed := false
	defer func() {
		if !srcClosed {
			_ = srcOf.Close()
		}
	}()
	if fi.IsDir() {
		// Источник — каталог: выгружать нечего (ревью 2 NIT 10) —
		// намерение снято, иначе replayer снял бы его перманентным Warn.
		logger.Debugf("ingest %s: local path is a directory; skipped", task.fsPath)
		noopExit("directory-source")
		return nil
	}
	size := fi.Size()
	if h.cancel.Load() {
		// Удаление в окне коалисинга/повтора занятости (задача 6.5):
		// версия не подтверждена, backend-сессии ещё не было — снимаем
		// задание вместе с намерением (ревью 1 MINOR 7: выгружать нечего).
		logger.Debugf("ingest %s: canceled (local file removed), version not confirmed", task.fsPath)
		ackIntent()
		return nil
	}
	// Проба «нет писателя» до чтения (change fix-cfapi-replay-idempotency,
	// задачи 3.1/3.2, инвариант I-8): источник держат открытым на запись —
	// содержимое не читается и Create/OpenWrite не вызываются, выгрузка
	// откладывается до закрытия дескриптора (норма «после закрытия
	// последнего дескриптора»).
	if perr := ingestWriterProbe(task.local); perr != nil {
		return p.unstableSourceOutcome(task, 1, "writer", perr)
	}
	// Гвард размера перед выгрузкой (change cfapi-fetch-hydration-commitment,
	// design.md): эхо откатанной FETCH-гидрации — локальный файл усечён до
	// объявленного размера S_p, бэкенд несёт гидрированную версию S_b. Отказ
	// ТОЛЬКО по сигнатуре записи регистра needsResize (Q2/Q6 — узкий гвард,
	// D4: вердикт compareVersion не участвует — откат может обновить mtime);
	// без записи в регистре, при равных/больших размерах и при недоступной
	// backend-записи выгрузка идёт как раньше. До чтения тела и до
	// Create/OpenWrite ниже — бэкенд не трогается, усечённое тело не
	// выгружается. Запись регистра возможна только для путей FETCH-гидрации,
	// поэтому сверка List'ом делается лишь при живой записи (без записи —
	// ни одного обращения к backend).
	if pending, hasPending := p.needsResize.Pending(task.key); hasPending {
		be, beErr := p.backendEntryStat(ctx, task.fsPath)
		if beErr == nil && !be.IsDir && uploadSizeGuard(size, be.Size, pending, hasPending) == uploadRefuseHydrationEcho {
			// Свой хендл закрывается ДО ремонта (R5): Update с Dehydrate не
			// должен видеть открытых хендлов процесса.
			if err := srcOf.Close(); err != nil {
				logger.Debugf("ingest %s: close local before guard repair: %v", task.fsPath, err)
			}
			srcClosed = true
			logger.Infof("ingest %s: hydration echo refused: local=%d backend=%d declared=%d upload-guard-refused reason=hydration-echo", task.fsPath, size, be.Size, pending.Declared)
			p.repairAfterGuardRefusal(task, be)
			// Завершение задачи без повтора — по образцу отказа гейта in-sync
			// выше: задание в журнал не пишется (выгрузки не было, бэкенд не
			// тронут), повтор — следующий close/рестарт; намерение снято.
			noopExit("hydration-echo")
			return nil
		}
	}
	if gateKnown && p.skipKnownUnchanged(ctx, srcOf, task.fsPath, gateIno) {
		// Тот же выход, что у ветки «таймаут + известный файл» (design п. 1):
		// ни выгрузки, ни записи в индекс, ни createEntry/финализации, ни
		// окна подавления self-event. Запись остаётся в индексе: дубли-задачи
		// гейтятся, удаление файла пользователем остаётся известным.
		noopExit("known-unchanged")
		return nil
	}
	// Гвард регресса версии (change fix-cfapi-replay-idempotency, задача
	// 4.1/D5, инвариант I-4): НЕпричинная задача (повтор журнала, сверка) не
	// заменяет запись backend источником, который короче записи и не новее её
	// по mtime более чем на допуск сверки. Задачи от событий пользователя
	// (originEvent) работают как прежде — усечение файла пользователем
	// обязано уезжать. Ошибка или отсутствие записи backend — прежние
	// правила (задача продолжается).
	if task.origin != originEvent {
		be, beErr := p.backendEntryStat(ctx, task.fsPath)
		if beErr == nil && !be.IsDir {
			// Якорь mtime (ревью 1 MINOR 5/D5): для повтора с квитанцией —
			// mtime подтверждённого источника (точный); без квитанции —
			// время коммита записи (приближение: источник + коалесер +
			// выгрузка, окно ложного отказа ~ первые секунды после коммита).
			anchor := time.Unix(be.MtimeSec, int64(be.MtimeNsec))
			anchorKind := "commit"
			if !task.receiptMtime.IsZero() {
				anchor = task.receiptMtime
				anchorKind = "receipt"
			}
			if be.Size > size && !fi.ModTime().After(anchor.Add(freshMtimeSlack)) {
				logger.Warnf("ingest %s: version regression refused (origin=%s, anchor=%s): source size=%d mtime=%s vs backend size=%d mtime=%s upload-guard-refused reason=version-regression", task.fsPath, task.origin, anchorKind, size, fi.ModTime().Format(time.RFC3339Nano), be.Size, time.Unix(be.MtimeSec, int64(be.MtimeNsec)).Format(time.RFC3339Nano))
				noopExit("version-regression")
				return nil
			}
		}
	}

	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()

	// createdHere — запись создана этой задачей (Create, не OpenWrite):
	// отмена удалением до подтверждения ставит удаление по inode созданной
	// записи (change fix-cfapi-replay-idempotency, задача 2.4/D9 — иначе
	// пустая запись с зарегистрированным префиксом осталась бы «призраком»).
	createdHere := false
	f, errno := p.ibackend.Create(mctx, task.fsPath)
	if errno != 0 {
		if errno != syscall.EEXIST {
			logger.Warnf("ingest %s: create backend entry: %v; skipped", task.fsPath, errno)
			p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
			return errno
		}
		// Имя занято в backend (гонка с другим клиентом либо наш плейсхолдер
		// без индексной записи — утерянный журнал): содержимое пишется
		// поверх существующей записи; финализация — по локальному состоянию.
		if f, errno = p.ibackend.OpenWrite(mctx, task.fsPath); errno != 0 {
			logger.Warnf("ingest %s: open backend entry: %v; skipped", task.fsPath, errno)
			p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
			return errno
		}
	} else {
		createdHere = true
	}
	defer func() {
		if errno := f.Close(mctx); errno != 0 {
			logger.Warnf("ingest %s: close backend: %v", task.fsPath, errno)
		}
	}()

	buf := make([]byte, p.ingestBlockSize())
	var off int64
	for {
		if ctx.Err() != nil {
			// Остановка: версия не подтверждена — рестарт повторит выгрузку
			// (design.md D9 «Обрыв выгрузки»: backend не содержит частичной
			// версии; локальный файл не тронут).
			return nil
		}
		if h.cancel.Load() {
			// Удаление в окне выгрузки до Flush (задача 6.5): версия не
			// подтверждена. Запись, созданная этой задачей (Create вернул
			// успех), подлежит удалению по inode — иначе пустая запись с
			// зарегистрированным префиксом осталась бы «призраком» (change
			// fix-cfapi-replay-idempotency, задача 2.4/D9); исполнение
			// верифицирует identity (executeDeleteOp). Для записи,
			// существовавшей до задачи, ничего не ставится: удаление
			// известного плейсхолдера идёт штатным путём
			// NOTIFY_FILE_DELETED / CLOSE_COMPLETION с флагом Deleted
			// (handleCloseCompletionDeleted, задача 2.5 change
			// cfapi-close-completion-deleted).
			if createdHere {
				if derr := p.journal.ReplaceUploadWithDelete(task.fsPath, uint64(f.Inode())); derr != nil {
					logger.Warnf("ingest %s: journal replace upload with delete: %v", task.fsPath, derr)
				} else {
					logger.Infof("ingest %s: canceled (local file removed before flush); created entry queued for delete by inode %d", task.fsPath, uint64(f.Inode()))
					p.clearFinalizePendingWarn(task.key)
				}
				return nil
			}
			logger.Infof("ingest %s: canceled (local file removed before flush)", task.fsPath)
			// Запись существовала до задачи, ничего не создано, версия не
			// подтверждена — выгружать нечего: намерение снято (ревью 2
			// NIT 10; иначе replayer снял бы его Warn «permanent»).
			ackIntent()
			return nil
		}
		// Порция чтения под бюджетом (change cfapi-ingest-read-deadline,
		// design.md §2a): зависшая порция — исход errSourceStuck немедленно,
		// без ожидания следующих порций; порция не доезжает до Pwrite.
		// Таймаут обрабатывается ПЕРВЫМ (до h.cancel — новая задача пути
		// откладывается гейтом реестра, даже если старую сняли): порядок
		// select в callWithBudget это обеспечивает — сработавший timer.C
		// уже выбран до ctx.Done и до следующей итерации цикла.
		n, rerr := p.readLocalBounded(cctx, srcOf, task, buf)
		if errors.Is(rerr, errSourceStuck) {
			return p.stuckSourceOutcome(ctx, task, 1, rerr)
		}
		if n > 0 {
			if _, werrno := f.Pwrite(mctx, buf[:n], off); werrno != 0 {
				logger.Warnf("ingest %s: write backend: %v; skipped", task.fsPath, werrno)
				p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
				return werrno
			}
			off += int64(n)
		}
		if rerr == nil {
			continue
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		logger.Warnf("ingest %s: read local: %v; skipped", task.fsPath, rerr)
		// Отказ чтения источника — журнальная запись OpUpload, как у отказов
		// записи в backend (change cfapi-ingest-open-budget): голый rerr
		// для replayer'а транзиентный без записи — вечная ротация без
		// бэкоффа по операции (8 ротаций за цикл → skip → новый цикл).
		p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
		return rerr
	}
	// Снимок после чтения (design B-(i), change cfapi-ingest-sync-guard +
	// fix-cfapi-replay-idempotency задача 3.2): Stat по ОТКРЫТОМУ хендлу
	// сразу после последнего прочитанного байта — до Truncate/Flush. Один
	// снимок служит двум гвардиям: квитанции полноты (сверка size/mtime с
	// открытием, инвариант I-1) и сверки пути при финализации (os.Open
	// допускает параллельную запись — FILE_SHARE_WRITE; файл не
	// переоткрывается, новые режимы ожидания F-08.1 не создаются).
	fi2, snapErr := srcOf.Stat()
	if snapErr != nil {
		// Stat по открытому хендлу в штатных сценариях не отказывает; без
		// снимка квитанция полноты не доказана (I-1: подтверждение только
		// при равных size/mtime на открытии и после чтения) — исход
		// unstable, версия не подтверждается.
		return p.unstableSourceOutcome(task, 1, "stat", snapErr)
	}
	if h.cancel.Load() {
		// Удаление в окне выгрузки до подтверждения (задача 6.5): версия не
		// подтверждена; созданная задачей запись — удаление по inode
		// (задача 2.4/D9, см. ветку отмены в цикле чтения).
		if createdHere {
			if derr := p.journal.ReplaceUploadWithDelete(task.fsPath, uint64(f.Inode())); derr != nil {
				logger.Warnf("ingest %s: journal replace upload with delete: %v", task.fsPath, derr)
			} else {
				logger.Infof("ingest %s: canceled (local file removed before flush); created entry queued for delete by inode %d", task.fsPath, uint64(f.Inode()))
				p.clearFinalizePendingWarn(task.key)
			}
			return nil
		}
		logger.Infof("ingest %s: canceled (local file removed before flush)", task.fsPath)
		// См. ветку в цикле чтения: запись существовала до задачи —
		// намерение снято (ревью 2 NIT 10).
		ackIntent()
		return nil
	}
	// Квитанция полноты источника (change fix-cfapi-replay-idempotency,
	// задача 3.2, инвариант I-1): подтверждение версии только при
	// прочитанном ровно размере на открытии, равных size/mtime по
	// дескриптору до и после чтения и второй успешной пробе «нет писателя».
	// Иначе — закрыть backend-сессию без Truncate/Flush (defer): частичная
	// версия не подтверждается, операция остаётся в журнале.
	if fi2.Size() != size || !fi2.ModTime().Equal(fi.ModTime()) {
		reason := "grew"
		if fi2.Size() == size {
			reason = "mtime"
		}
		return p.unstableSourceOutcome(task, 1, reason, fmt.Errorf("size %d -> %d, mtime %v -> %v", size, fi2.Size(), fi.ModTime(), fi2.ModTime()))
	}
	if perr := ingestWriterProbe(task.local); perr != nil {
		return p.unstableSourceOutcome(task, 1, "writer", perr)
	}
	// Обе пробы прошли — источник полон и неподвижен: кулдаун снят (change
	// cfapi-ingest-open-budget; сброс ПОСЛЕ второй пробы — ревью 2 MINOR 6:
	// сброс после одного лишь открытия делал каждый повтор занятого файла
	// «первым» исходом — Warn unstable на каждом повторе).
	if p.ingestBlockedReset(task.key) {
		logger.Infof("ingest %s: source unblocked by stable source [ingest_source_unblocked]", task.fsPath)
	}
	// Truncate по числу ПРОЧИТАННЫХ байтов (change
	// fix-cfapi-replay-idempotency, задача 3.2: Truncate по размеру на
	// открытии оставлял бы в backend хвост при выросшем источнике; здесь
	// off == size — квитанция выше это доказала).
	if errno := f.Truncate(mctx, uint64(off)); errno != 0 {
		logger.Warnf("ingest %s: truncate backend to %d: %v; skipped", task.fsPath, off, errno)
		p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
		return errno
	}
	// Атомарная фиксация (design.md D9, спека «Видимость версии»): версия
	// файла видна в backend ровно после Flush; финализация ниже — только
	// при успехе (write-back выключен, задача 5.5).
	if errno := f.Flush(mctx); errno != 0 {
		logger.Warnf("ingest %s: flush: %v (version not confirmed; local file untouched)", task.fsPath, errno)
		p.journalAdd(JournalOp{Type: OpUpload, Path: task.fsPath})
		return errno
	}
	// Квитанция коммита (change fix-cfapi-replay-idempotency, задача 4.3/D3):
	// операция журнала получает размер и mtime источника подтверждённой
	// версии и признак Flushed — повтор (оборванная финализация) станет
	// финализирующим, без перезаписи байтов и перерегистрации слайсов (I-3).
	if p.journal != nil {
		if merr := p.journal.MarkFlushed(task.fsPath, off, fi.ModTime().UnixNano()); merr != nil {
			logger.Warnf("ingest %s: journal mark flushed: %v", task.fsPath, merr)
		}
	}
	// Версия подтверждена (flushed): далее удаление локальной записи — уже
	// не «отмена», а удаление подтверждённой версии (журнал по inode).
	if h.cancel.Load() {
		ino := uint64(f.Inode())
		logger.Infof("ingest %s: upload confirmed, local file deleted by user; delete queued by inode %d", task.fsPath, ino)
		p.journalAdd(JournalOp{Type: OpDelete, Path: task.fsPath, Ino: ino})
		ackIntent() // намерение исполнено — версия подтверждена, удаление отдельная операция
		return nil
	}
	// Локальный хендл закрывается ДО финализации: пересоздание начинается
	// с удаления файла (U18-α), а собственный хендл без FILE_SHARE_DELETE
	// сделал бы удаление невозможным (0x80070020); во время convert/update
	// у записи также не остаётся других открытых хендлов serve (диагноз
	// «файл залочен, пока serve жив»).
	if err := srcOf.Close(); err != nil {
		logger.Debugf("ingest %s: close local: %v", task.fsPath, err)
	}
	srcClosed = true
	completed, err := p.finalizeIngest(ctx, task, isPlaceholder, uint64(f.Inode()), off, fi.ModTime(), fi2)
	if err != nil {
		if errors.Is(err, errSourceStuck) {
			// Исход «зависло» на финализации (change
			// cfapi-ingest-read-deadline): задача-отказ — хвост (idx.Put,
			// счётчики, финальный лог) не выполнен внутри finalizeIngest;
			// журнал и кулдаун — как у прочих stuck-исходов; намерение с
			// квитанцией остаётся — повтор завершит финализацию по квитанции.
			return p.stuckSourceOutcome(ctx, task, 1, err)
		}
		return err
	}
	if completed {
		// Финализация доведена — намерение снято (I-2: после задачи операции
		// пути в журнале нет; рестарт нейтрален, инвариант I-7).
		ackIntent()
		logger.Debugf("ingest done: %s bytes=%d dur=%s", task.fsPath, off, time.Since(started).Truncate(time.Microsecond))
		return nil
	}
	// Финализация не доведена до конца (локальная запись изменена/заменена/
	// исчезла при финализации, занята при удалении либо пересоздание не
	// завершилось): квитанция коммита (MarkFlushed) уже в журнале — намерение
	// ОСТАЁТСЯ (решение оркестратора 2026-12-18 по ходу реализации; Execution
	// Flow 1: снятие — только успех финализации и выходы «ничего делать не
	// надо»). Повтора «при следующем close» может не быть (имени на диске
	// нет либо файл занят) — завершение за replayer'ом: финализирующий
	// повтор по квитанции (задача 4.3) не пишет данные, второй проход —
	// no-op (инварианты I-2, I-3).
	logger.Debugf("ingest %s: uploaded %d bytes; finalization incomplete; receipt kept in journal", task.fsPath, off)
	return nil
}

// finalizeIngest доводит локальную запись до конечного состояния (design.md
// D8 шаг 5) ПОСЛЕ подтверждённого Flush: изменённый плейсхолдер —
// CfSetInSyncState(InSyncStateInSync); новый user-файл — замена на
// дегидратированный плейсхолдер (U18-α replace-after-upload): локальное
// имя удаляется и пересоздаётся createEntry-примитивом walk (design.md
// D6.4) с identity = inode backend (U8) флагами MARK_IN_SYNC|DEHYDRATE —
// конверсия user-файла из подключённого serve-процесса отвергается
// фильтром (U18, INVALID_REQUEST при population=ALWAYS_FULL), а на своих
// файлах примитив работает; контент к этому моменту выгружен, гидрация
// при доступе — пул FETCH_DATA этапа 3. Отказ пересоздания — Warn,
// failed++, задание снимается: контент в backend не теряется, повторит
// следующий close/рестарт (восстановление удалённого файла данными
// невозможно — инвариант: файл не удаляется до успешного Flush).
// EEXIST при пересоздании (пользователь пересоздал файл между удалением
// и созданием) — переклассификация как в walk (classifyOccupied).
// Индекс актуализируется при изменении пути (D6.7).
//
// Гвардия in-sync (design B-(i), change cfapi-ingest-sync-guard): ПЕРЕД
// любым финализирующим действием путь сверяется со снимком конца чтения
// (snap — Stat открытого хендла в runIngest). Четыре исхода:
// не изменился — финализация как раньше; изменился / заменён другим
// файлом — ни SetInSync, ни markSelfEvent/removeUploadedLocal/recreate
// (в журнал не пишется: выгрузка в backend состоялась и валидна, правка
// донесётся следующим close через коалисер — открытый write-handle
// писателя даёт CLOSE_COMPLETION, задача остаётся за per-path mutex);
// исчез (not-exist, включая delete-pending) — журнал OpDelete «по inode»
// (страхующая половина фикса дефекта №1 — журнал закрывает случай, когда
// запись к моменту сигнала нигде не зарегистрирована). Стат-ошибка вне
// класса not-exist — состояние unverifiable: dirty сохраняется, без
// удаления. Гонки с собственной заменой нет: окно remove+recreate
// создаётся НИЖЕ гвардии (markSelfEvent ставится после неё), а per-path
// mutex сериализует выгрузки одного пути — os.Stat не может попасть в
// чужое окно своего же применителя.
//
// os.SameFile здесь надёжен потому, что снимок — Stat ОТКРЫТОГО хендла
// (srcOf.Stat в runIngest): identity зафиксирована в момент снимка, тогда
// как os.Stat по пути identity не несёт — она загружается лениво, при
// SameFile перечитывается ТЕКУЩЕЕ содержимое пути (Go os/stat_windows.go,
// GetFileAttributesEx-ветка + loadFileId), и парой path-stat'ов замену
// файла не детектировать вовсе. Снимок от os.Stat недопустим и в тестах.
//
// Возврат: (completed, err). completed — локальная запись доведена до
// конечного состояния (плейсхолдер in-sync либо пересозданный плейсхолдер):
// runIngest снимает намерение журнала только при completed (change
// fix-cfapi-replay-idempotency: при незавершённой финализации квитанция
// остаётся — повтор по журналу завершает замену финализирующим повтором).
// Ошибка — только исход stuck «зависло» (change cfapi-ingest-read-deadline):
// блокирующий вызов финализации (SetInSync либо цепочка recreateUploaded →
// createEntry → Convert) не вернулся за бюджет ingestFinalizeBudget;
// задача-отказ, хвост (idx.Put, счётчик успешных, финальный лог) не
// выполняется. Прочие отказы — как раньше: Warn и (false, nil).
func (p *Provider) finalizeIngest(ctx context.Context, task ingestTask, isPlaceholder bool, ino uint64, size int64, mtime time.Time, snap os.FileInfo) (bool, error) {
	if snap != nil {
		cur, gerr := os.Stat(task.local)
		switch {
		case gerr == nil && os.SameFile(snap, cur) && cur.Size() == snap.Size() && cur.ModTime().Equal(snap.ModTime()):
			// Не изменился с конца чтения — финализация как раньше.
		case gerr == nil && os.SameFile(snap, cur):
			logger.Warnf("ingest %s: local file changed during upload (size %d -> %d, mtime %v -> %v); keeping dirty, finalization skipped (next close re-uploads)", task.fsPath, snap.Size(), cur.Size(), snap.ModTime(), cur.ModTime())
			return false, nil
		case gerr == nil:
			// Заменён другим файлом (identity отличается; размер/mtime могут
			// совпасть) — не in sync, путь не пересоздаётся; преемник идёт
			// своими событиями.
			logger.Warnf("ingest %s: local file replaced during upload (identity changed); keeping dirty, finalization skipped", task.fsPath)
			return false, nil
		case os.IsNotExist(gerr):
			// Исчез до финализации (delete-pending входит: Windows-probe
			// change cfapi-close-completion-deleted — os.Stat отвечает
			// ERROR_FILE_NOT_FOUND, класс not-exist). Не in sync, путь не
			// пересоздаётся; подтверждённая версия подлежит удалению —
			// журнал формой «по inode» (канон runIngest после Flush:
			// executeDeleteOp верифицирует identity, ENOENT — исполнено).
			// Дубли с removeUploadedLocal-ENOENT нет: гвардия возвращается
			// раньше ветки replace-after-upload.
			logger.Infof("ingest %s: upload confirmed, local file gone before finalization; delete queued by inode %d", task.fsPath, ino)
			p.journalAdd(JournalOp{Type: OpDelete, Path: task.fsPath, Ino: ino})
			return false, nil
		default:
			// Стат-ошибка вне класса not-exist (доступ и т.п.) — состояние
			// файла неизвестно: ни in sync, ни удаления (файл может быть
			// жив); повтор — следующий close.
			logger.Warnf("ingest %s: stat local before finalization: %v; keeping dirty, finalization skipped", task.fsPath, gerr)
			return false, nil
		}
	}
	if isPlaceholder {
		if err := p.setInSyncBounded(ctx, task.key, task.local, task.fsPath); err != nil {
			if errors.Is(err, errSourceStuck) {
				// Зависло (change cfapi-ingest-read-deadline): задача-отказ,
				// хвост не выполняется; Warn с фазой уже записан в
				// setInSyncBounded.
				return false, err
			}
			logger.Warnf("ingest %s: mark in sync: %v (content uploaded; state pending)", task.fsPath, err)
			return false, nil
		}
		// Приведение объявленного размера (fix origin E12, change
		// cfapi-fetch-hydration-commitment D9): ветка без пересоздания
		// оставляла declared устаревшим — любое чтение клиента рождало
		// FETCH-гидрацию с расхождением (проба → регистр) и эхо-откат,
		// уничтожающий вылеченную версию. Шаг строго добавочный: отказ любого
		// пункта — только в лог (finalize-declared-*), исход финализации не
		// меняется.
		p.finalizeDeclaredSize(task, uploadedEntry(task, ino, size, mtime))
	} else {
		// U18-α replace-after-upload: удалить локальный файл и пересоздать
		// его createEntry-примитивом (тот же, что walk) — дегидратированный
		// плейсхолдер с размером/mtime локальной записи. Перед удалением —
		// окно супрессии собственных событий watcher'а (remove/create на
		// себя): без него classify в окне отсутствия/пересоздания отвечает
		// «plain → upload» — самоподдерживающаяся петля (живой ретест).
		// Окно истекает естественно; при отказе пересоздания остаётся до
		// истечения — следующий close решит честно.
		p.markSelfEvent(strings.ToLower(task.fsPath))
		// Реестр собственных мутаций (change fix-cfapi-self-event-identity,
		// tasks 4.3): replace-after-upload — удаляющая+размещающая мутация;
		// удаляли plain-файл пользователя (removedID неизвестна), одно эхо
		// REMOVED; завершение — фактическим исходом цепочки
		// remove+recreate (placedID = inode backend выгруженного).
		p.markSelfMutation(task.fsPath, 0, 1)
		if !p.removeUploadedLocal(ctx, task, ino, size, mtime) {
			// удаления не было (файл исчез/занят/остановка) — эхо не прийдёт;
			// финализация не завершена: квитанция остаётся в журнале,
			// повтор по журналу завершит замену (change
			// fix-cfapi-replay-idempotency, решение оркестратора 2026-12-18).
			p.settleSelfMutation(task.fsPath, false, 0, false)
			return false, nil
		}
		// Цепочка пересоздания под бюджетом финализации (change
		// cfapi-ingest-read-deadline, Q4): Convert — syscall той же природы,
		// но по фазе — финализация; 5с здесь опасны (ложный таймаут середины
		// цепочки оставил бы пользователя без локального файла до повтора).
		// Зависло — errSourceStuck: хендл закрывает сама цепочка (E4), late
		// только снимает запись реестра; idx и журнал цепочка не трогает.
		kind, rerr := p.recreateUploadedBounded(ctx, task, ino, size, mtime)
		switch kind {
		case resultCreated:
			// Пересоздан — индекс и финальная строка ниже (общий хвост);
			// запись реестра: удаление состоялось, по пути жив размещённый
			// нами плейсхолдер с идентичностью ino.
			p.settleSelfMutation(task.fsPath, true, ino, true)
		case resultExists:
			// Имя снова занято (пользователь пересоздал файл между
			// удалением и созданием): переклассификация как в walk
			// (design.md D6.4) — наш плейсхолдер восстанавливается в
			// индекс, не-плейсхолдер — конфликт (файл не трогается);
			// повторного создания нет. Контент выгружен. ПОЛНЫЙ entry
			// (size/mtime): усыновление гидратированного своего
			// плейсхолдера вызывает ensureDehydrated → Update с
			// метаданными записи — урезанный entry дегидратировал бы
			// в нулевой размер/эпоху.
			logger.Warnf("ingest %s: recreated name occupied after upload; reclassifying", task.fsPath)
			var examples []string
			classifyOccupied(p, &dirPopulation{dir: path.Dir(task.fsPath)}, uploadedEntry(task, ino, size, mtime), task.fsPath, task.local, false, &examples)
			// Удаление состоялось, размещение — нет (имя занято: наш
			// плейсхолдер усыновляется либо чужой файл остаётся).
			p.settleSelfMutation(task.fsPath, true, 0, false)
			return false, nil
		default:
			// Удаление состоялось, размещение не завершилось (зависло/отказ).
			p.settleSelfMutation(task.fsPath, true, 0, false)
			// Имени на диске нет — повтор «при следующем close» невозможен;
			// плейсхолдер восстанавливает точечная сверка каталога по листингу
			// hub (change fix-cfapi-write-meta-create, D4). Запрос ставится
			// для обоих исходов (отказ и errSourceStuck).
			p.requestDirReconcile(path.Dir(task.fsPath), "recreate-failed")
			if errors.Is(rerr, errSourceStuck) {
				// Зависло (change cfapi-ingest-read-deadline): задача-отказ,
				// счётчик отказов пересоздания не трогается (не его класс).
				return false, rerr
			}
			p.ingestFailed.Add(1)
			logger.Warnf("ingest %s: recreate placeholder: %v (content uploaded; placeholder restore queued)", task.fsPath, rerr)
			return false, nil
		}
	}
	if prev, ok := p.idx.Path(ino); !ok || prev != task.fsPath {
		if err := p.idx.Put(ino, task.fsPath); err != nil {
			logger.Warnf("ingest %s: index: %v", task.fsPath, err)
		}
	}
	// Финализация доведена до in-sync (change add-progress-markers): done и
	// выгруженные байты — контент подтверждён Flush выше; все отказные ветки
	// выше вернулись, не доходя сюда. failed — существующий p.ingestFailed.
	// Снятие метки «битый» свидетельством смены данных (change
	// fix-cfapi-fetch-fail-fast, design.md D9): выгруженная версия заменила
	// данные inode.
	p.noteUploadSynced(ino)
	p.progress.ingestDone.Add(1)
	p.progress.ingestBytes.Add(size)
	logger.Infof("ingest %s: uploaded %d bytes, in sync", task.fsPath, size)
	return true, nil
}

// removeUploadedLocal удаляет локальный файл после подтверждённого Flush
// (U18-α replace-after-upload). Занятость (пользователь переоткрыл файл —
// хендл без FILE_SHARE_DELETE) — повтор с нарастающей паузой
// ingestRetryDelay → ingestMaxRetryDelay, до ingestRemoveAttempts попыток;
// исчерпание — Warn, задание снимается, в журнал ставится выгрузка С
// КВИТАНЦИЕЙ (size/mtime источника подтверждённой версии: replayer сделает
// только финализацию, без перезаписи байтов — change
// fix-cfapi-replay-idempotency, D3; намерение задачи остаётся). Файл,
// исчезнувший до удаления (пользователь удалил подтверждённую
// версию, задача 6.5), — журнал: удаление по inode; пересоздавать нечего.
func (p *Provider) removeUploadedLocal(ctx context.Context, task ingestTask, ino uint64, size int64, mtime time.Time) bool {
	delay := p.ingestRetryDelay
	for attempt := 1; ; attempt++ {
		err := p.remover.Remove(task.local)
		if err == nil {
			return true
		}
		if os.IsNotExist(err) {
			logger.Debugf("ingest %s: local file already gone after upload (deleted by user); delete queued by inode %d", task.fsPath, ino)
			p.journalAdd(JournalOp{Type: OpDelete, Path: task.fsPath, Ino: ino})
			return false
		}
		// Финализирующий повтор (ревью 2 MINOR 1c): одна попытка — занятость
		// даёт errFinalizePending-паузу replayer'а (следующий проход
		// повторит), вместо 7,5 с ретраев внутри единственного replayer.
		if task.finalizeSingleRemove {
			if !isSharingViolation(err) && !os.IsNotExist(err) {
				logger.Debugf("ingest %s: finalize remove failed (single attempt): %v", task.fsPath, err)
			}
			p.warnFinalizePendingOnce(task.key, "remove-busy", err)
			p.journalAdd(flushedUploadOp(task.fsPath, size, mtime))
			return false
		}
		if attempt >= ingestRemoveAttempts || !isSharingViolation(err) {
			logger.Warnf("ingest %s: pending (file busy), content uploaded, will retry on next close/restart: %v", task.fsPath, err)
			p.journalAdd(flushedUploadOp(task.fsPath, size, mtime))
			return false
		}
		logger.Debugf("ingest %s: local file busy after upload (attempt %d): %v; retrying in %s", task.fsPath, attempt, err, delay)
		if !sleepCtx(ctx, p.stopChan(), delay) {
			logger.Infof("ingest %s: stopped while local file busy after upload (content in backend; will retry on next close/restart)", task.fsPath)
			p.journalAdd(flushedUploadOp(task.fsPath, size, mtime))
			return false
		}
		delay *= 2
		if delay > p.ingestMaxRetryDelay {
			delay = p.ingestMaxRetryDelay
		}
	}
}

// flushedUploadOp — форма журнальной записи выгрузки с квитанцией коммита
// (change fix-cfapi-replay-idempotency, D3): повтор такой операции
// финализирующий (без Create/OpenWrite/Pwrite/Truncate/Flush), пока
// источник и запись backend совпадают с квитанцией.
func flushedUploadOp(fsPath string, size int64, mtime time.Time) JournalOp {
	return JournalOp{Type: OpUpload, Path: fsPath, Size: size, SrcMtimeNs: mtime.UnixNano(), Flushed: true}
}

// recreateUploaded пересоздаёт выгруженный файл плейсхолдером
// createEntry-примитивом (U18-α; design.md D6.4): CREATE_NEW →
// SetEndOfFile(size) → SetFileTime(mtime локальной записи) →
// convert(MARK_IN_SYNC|DEHYDRATE). Размер и mtime — локальной записи
// (источник только что выгруженной версии); identity — inode backend.
func (p *Provider) recreateUploaded(task ingestTask, ino uint64, size int64, mtime time.Time) (placeholderResultKind, error) {
	return createEntry(p, path.Dir(task.fsPath), uploadedEntry(task, ino, size, mtime))
}

// recreateUploadedBounded — recreateUploaded под бюджетом финализации
// (change cfapi-ingest-read-deadline, Q4/design.md §2d): цепочка
// createEntry сама закрывает свои хендлы при любом исходе (idx и журнал она
// не трогает вовсе, E4), поэтому late только снимает запись реестра.
// Зависло — resultFailed с errSourceStuck в цепочке ошибки.
func (p *Provider) recreateUploadedBounded(ctx context.Context, task ingestTask, ino uint64, size int64, mtime time.Time) (placeholderResultKind, error) {
	cctx, cancel := p.boundedCtx(ctx)
	defer cancel()
	kind, err := callWithBudget(cctx, p.ingestFinalizeBudget, func() (placeholderResultKind, error) {
		return p.recreateUploaded(task, ino, size, mtime)
	}, func(kind placeholderResultKind, err error) {
		p.ingestStuckClear(task.key, ingestPhaseFinalize)
	})
	if lost, byStop := budgetLost(cctx, err); lost {
		p.ingestStuckMark(task.key, ingestPhaseFinalize, byStop)
		logger.Warnf("ingest %s: finalize budget %s exceeded on recreate; chain abandoned [ingest_source_stuck]", task.fsPath, p.ingestFinalizeBudget)
		return resultFailed, fmt.Errorf("recreate (phase finalize): %w", errSourceStuck)
	}
	return kind, err
}

// setInSyncBounded — пометка плейсхолдера in-sync под бюджетом финализации
// (change cfapi-ingest-read-deadline, design.md §2c): вызов
// CfOpenFileWithOplock внутри SetInSyncStateByPath — тот самый
// финализационный вес F-08.1; дескриптор открывает и закрывает сама
// SetInSyncStateByPath (E7), поэтому late только снимает запись реестра.
// Зависло — errSourceStuck с фазой; у применителя (rename, fix
// fix-cfapi-events-echo-identity D7) та же морфология: таймаут возвращается
// как ошибка установки in-sync по существующему пути ошибки applyFileRenamed.
// key — композитный ключ реестра (lower fsPath), logPath — путь для строки
// лога.
func (p *Provider) setInSyncBounded(ctx context.Context, key, local, logPath string) error {
	cctx, cancel := p.boundedCtx(ctx)
	defer cancel()
	_, err := callWithBudget(cctx, p.ingestFinalizeBudget, func() (struct{}, error) {
		return struct{}{}, p.istore.SetInSync(local)
	}, func(struct{}, error) {
		p.ingestStuckClear(key, ingestPhaseFinalize)
	})
	if lost, byStop := budgetLost(cctx, err); lost {
		p.ingestStuckMark(key, ingestPhaseFinalize, byStop)
		logger.Warnf("ingest %s: finalize budget %s exceeded on SetInSync; call abandoned [ingest_source_stuck]", logPath, p.ingestFinalizeBudget)
		return fmt.Errorf("set in-sync (phase finalize): %w", errSourceStuck)
	}
	return err
}

// setInSyncStateBounded — сброс залипшего in-sync гейтом расхождения
// (change insync-size-mismatch-gate, design.md §3): SetInSyncState по пути
// с InSyncStateNotInSync под бюджетом финализации — та же морфология
// callWithBudget, что setInSyncBounded (внутри CfOpenFileWithOplock;
// дескриптор открывает и закрывает сама SetInSyncStateByPath, E7).
// Отличия от setInSyncBounded: stuck-реестр для сброса НЕ ведётся — сброс
// вспомогательное действие, а не фаза выгрузки; запись реестра заняла бы
// путь против последующих задач (гейт реестра переносил бы их без
// обращения). Поэтому таймаут — просто ошибка вызывающему (Warn
// insync_reset_failed, задача продолжается), а late ничего не чистит
// (нечего — mark нет; вызов оставленной горутины закрыт ею самой).
func (p *Provider) setInSyncStateBounded(ctx context.Context, local string) error {
	cctx, cancel := p.boundedCtx(ctx)
	defer cancel()
	_, err := callWithBudget(cctx, p.ingestFinalizeBudget, func() (struct{}, error) {
		return struct{}{}, p.istore.SetInSyncState(local, cfapi.InSyncStateNotInSync)
	}, func(struct{}, error) {})
	if lost, _ := budgetLost(cctx, err); lost {
		return fmt.Errorf("reset in-sync (phase finalize): %w", err)
	}
	return err
}

// resetInSyncGuarded — сброс залипшего in-sync гейтом воркера (общий для
// исходов «путь выгрузки»: diverged и «равные метаданные при локальной
// записи», change cfapi-offline-edit-startup-reconcile). Сброс под бюджетом
// (мы под uploadPathLock); гард реестра зависших вызовов ПЕРЕД сбросом
// (R4, паттерн applyFileRenamed): поздний брошенный SetInSync поверх нашего
// NotInSync законсервировал бы расхождение (эффект применён фильтром, хотя
// late снял запись). Ошибка/таймаут сброса (живой держатель) — задача НЕ
// прерывается: продолжается по бюджетам выгрузки; запись stuck сбросом не
// ставится (реестр — для фаз выгрузки, занял бы путь против последующих
// задач).
func (p *Provider) resetInSyncGuarded(ctx context.Context, task ingestTask) {
	if p.ingestStuckGate(task.key) {
		logger.Warnf("ingest %s: in-sync reset skipped: stuck registry live [insync_reset_failed]", task.fsPath)
		return
	}
	if rerr := p.setInSyncStateBounded(ctx, task.local); rerr != nil {
		logger.Warnf("ingest %s: in-sync reset failed: %v [insync_reset_failed]", task.fsPath, rerr)
	}
}

// uploadedEntry — полная BackendEntry выгруженной записи (имя, inode,
// размер и mtime локальной записи): один источник для recreateUploaded и
// EEXIST-реклассификации — урезанный entry в classifyOccupied дегидратировал
// бы усыновлённый плейсхолдер в нулевой размер/эпоху (ensureDehydrated →
// Update(makeFsMetadata(e))).
func uploadedEntry(task ingestTask, ino uint64, size int64, mtime time.Time) BackendEntry {
	return BackendEntry{
		Name:      path.Base(task.fsPath),
		Inode:     ino,
		Size:      size,
		MtimeSec:  mtime.Unix(),
		MtimeNsec: uint32(mtime.Nanosecond()),
		IsDir:     false,
	}
}

// ingestOpenLocal — точка открытия источника выгрузки (os.Open в проде):
// переменная уровня пакета — подмена в тестах (счётчик вызовов бюджета
// попыток; тесты 2.1–2.4 change cfapi-ingest-open-budget). Тесты одного
// пакета идут последовательно — подмена с восстановлением через defer.
var ingestOpenLocal = os.Open

// openLocalSharedRead открывает локальный файл источника только на чтение.
//
// ФАКТ (Go): os.Open передаёт шаринг FILE_SHARE_READ|FILE_SHARE_WRITE —
// параллельная запись пользователем во время выгрузки НЕ исключена
// (design.md D8 шаг 3 предполагал FILE_SHARE_READ; содержимое при этом
// читается целостной версией: каждая выгрузка атомарна в backend — Flush,
// а новое закрытие файла ставит новое задание, последняя версия выгружается
// повторно). Отказ открытия (no-share-писатель или file mapping) — повтор с
// нарастающей паузой, НЕ БОЛЕЕ ingestOpenAttempts вызовов в рамках одной
// задачи (change cfapi-ingest-open-budget: занятый чужим процессом файл не
// держит воркер пула вечно) — после третьего отказа исход errSourceBlocked,
// повтор — replayer'ом журнала с бэкоффом. Выход по остановке/отмене ctx —
// прежний, без исхода «занят» (design.md D8 шаг 3).
//
// Каждый вызов открытия — под бюджетом ingestOpenBudget (change
// cfapi-ingest-read-deadline, design.md §2b): занято различается по факту
// возврата (ошибка до бюджета — ретраи, как раньше); зависло (нет возврата
// за бюджет) — errSourceStuck БЕЗ ретраев (ретраи при зависании
// бессмысленны и каждый дал бы ещё одну оставленную горутину, нарушая
// «≤1» в реестре). ctx — cctx задачи (boundedCtx), key — ключ реестра.
func (p *Provider) openLocalSharedRead(ctx context.Context, path, key string) (*os.File, os.FileInfo, error) {
	delay := p.ingestRetryDelay
	for attempt := 1; ; attempt++ {
		f, err := p.openLocalBounded(ctx, path, key)
		if errors.Is(err, errSourceStuck) {
			// Зависло (change cfapi-ingest-read-deadline): выход без
			// ретраев — ретраи при зависании бессмысленны и каждый дал бы
			// ещё одну оставленную горутину. Занято (ошибка до бюджета) —
			// ниже прежний цикл попыток.
			return nil, nil, err
		}
		if err == nil && f != nil {
			fi, ferr := f.Stat()
			if ferr == nil {
				return f, fi, nil
			}
			_ = f.Close()
			err = ferr
		}
		if !isSharingViolation(err) {
			return nil, nil, err
		}
		if attempt >= ingestOpenAttempts {
			// Бюджет попыток исчерпан (change cfapi-ingest-open-budget):
			// исход errSourceBlocked с последним отказом в обёртке.
			logger.Debugf("ingest %s: local file busy (attempt %d): %v; giving up (budget %d attempts)", path, attempt, err, ingestOpenAttempts)
			return nil, nil, fmt.Errorf("%w: %v", errSourceBlocked, err)
		}
		// stop может быть nil (тесты логики без Start): sleepCtx ждёт
		// реальное время; остановка провайдера доходит закрытием stop либо
		// отменой ctx (serve отменяет его при завершении).
		logger.Debugf("ingest %s: local file busy (attempt %d): %v; retrying in %s [ingest_source_open_retry]", path, attempt, err, delay)
		if !sleepCtx(ctx, p.stopChan(), delay) {
			return nil, nil, err
		}
		delay *= 2
		if delay > p.ingestMaxRetryDelay {
			delay = p.ingestMaxRetryDelay
		}
	}
}

// openLocalBounded — один вызов ingestOpenLocal под бюджетом
// ingestOpenBudget (change cfapi-ingest-read-deadline, design.md §2b).
// Зависло — запись реестра (path, open) и errSourceStuck в обёртке; поздний
// возврат: файл закрывается в late (CreateFile уже вернулся — CloseHandle
// безопасен), запись снимается.
func (p *Provider) openLocalBounded(ctx context.Context, path, key string) (*os.File, error) {
	f, err := callWithBudget(ctx, p.ingestOpenBudget, func() (*os.File, error) {
		return ingestOpenLocal(path)
	}, func(f *os.File, err error) {
		if err == nil {
			_ = f.Close()
		}
		p.ingestStuckClear(key, ingestPhaseOpen)
	})
	if lost, byStop := budgetLost(ctx, err); lost {
		p.ingestStuckMark(key, ingestPhaseOpen, byStop)
		if ctx.Err() != nil {
			logger.Debugf("ingest %s: open call abandoned; stop observed [ingest_source_stuck]", path)
		} else {
			logger.Warnf("ingest %s: open budget %s exceeded; call abandoned [ingest_source_stuck]", path, p.ingestOpenBudget)
		}
		return nil, fmt.Errorf("open %s (phase open): %w", path, errSourceStuck)
	}
	return f, err
}

// readLocalBounded — одна порция чтения источника (io.ReadFull размером
// ingestBlockSize) под бюджетом ingestReadBudget (change
// cfapi-ingest-read-deadline, design.md §2a). Зависло — дескриптор остаётся
// ЗА задачей (MarkAbandoned гасит deferred-страховку), реальное закрытие —
// в late оставленной горутины (CloseHandle поверх ждущего чтения сам
// виснет); запись реестра (path, read); возврат — errSourceStuck, порция не
// доезжает до Pwrite. Возобновление с места зависания не выполняется
// (Non-goal).
func (p *Provider) readLocalBounded(ctx context.Context, srcOf *ownedFile, task ingestTask, buf []byte) (int, error) {
	n, err := callWithBudget(ctx, p.ingestReadBudget, func() (int, error) {
		return io.ReadFull(srcOf.f, buf)
	}, func(n int, rerr error) {
		_ = srcOf.f.Close()
		p.ingestStuckClear(task.key, ingestPhaseRead)
	})
	if lost, byStop := budgetLost(ctx, err); lost {
		srcOf.MarkAbandoned()
		p.ingestStuckMark(task.key, ingestPhaseRead, byStop)
		// Отмена ctx во время чтения (ревью 2 NIT 14): строка «бюджет
		// превышен» при штатном останове — дезинформация, гасим в Debug.
		if ctx.Err() != nil {
			logger.Debugf("ingest %s: source read abandoned; stop observed [ingest_source_stuck]", task.fsPath)
		} else {
			logger.Warnf("ingest %s: read budget %s exceeded; source read abandoned [ingest_source_stuck]", task.fsPath, p.ingestReadBudget)
		}
		return 0, fmt.Errorf("read source (phase read): %w", errSourceStuck)
	}
	return n, err
}

// isSharingViolation — отказ совместного доступа при открытии локального
// файла: ERROR_SHARING_VIOLATION (no-share-писатель), ERROR_LOCK_VIOLATION
// (диапазонная блокировка), ERROR_USER_MAPPED_FILE (file mapping). Прочие
// ошибки (ENOENT, EACCES) — не повторяются.
func isSharingViolation(err error) bool {
	var eno syscall.Errno
	if errors.As(err, &eno) {
		switch eno {
		case windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION, windows.ERROR_USER_MAPPED_FILE:
			return true
		}
	}
	return false
}

// ingestBlockSize — порция записи backend (design.md D8 шаг 4: блоки,
// кратные BlockSize из format; Format.BlockSize — KiB): нулевой формат или
// отсутствие data path — дефолт 4 MiB.
func (p *Provider) ingestBlockSize() int {
	const defaultBlock = 4 << 20
	if p.fsys == nil {
		return defaultBlock
	}
	if format := p.fsys.Meta().GetFormat(); format.BlockSize > 0 {
		return format.BlockSize * 1024
	}
	return defaultBlock
}

// StartIngest запускает пул выгрузки (этап 5, design.md D8) — вызывается из
// serve после маркера готовности, вместе с StartWalk (design.md D6, такт 2).
// Повторный вызов, вызов на остановленном провайдере или без data path /
// реального диспетчера пул не создают: false.
func (p *Provider) StartIngest(ctx context.Context) bool {
	p.ingestMu.Lock()
	defer p.ingestMu.Unlock()
	if !p.running || p.ingestStarted {
		return false
	}
	d, ok := p.dispatch.(*cfapi.Dispatcher)
	if !ok || !p.hasDataPath() || p.ibackend == nil {
		// Режим этапа 1 (без data path) или заглушка-диспетчер — выгрузки нет.
		return false
	}
	p.ingestStarted = true
	p.startIngestPool(ctx, d)
	return true
}

// startIngestPool запускает маршрутизатор NOTIFY-очередей, коалисер, воркеров
// выгрузки (задачи 5.2–5.4), watcher (U6) и replayer журнала операций
// (задача 6.3). stop — снимок канала остановки (паттерн пулов: Stop закрывает
// канал и зануляет его под stopMu — захваченный закрытый канал читаем
// навсегда).
func (p *Provider) startIngestPool(ctx context.Context, d *cfapi.Dispatcher) {
	stop := p.stopChan()
	if stop == nil {
		return
	}
	db := newIngestDebouncer(p.ingestDelay, p.clock)
	p.ingestDbMu.Lock()
	p.ingestDb = db
	p.ingestDbMu.Unlock()
	logger.Debugf("ingest pool started: workers=%d delay=%s queue=%d",
		p.ingestWorkers, p.ingestDelay, d.QueueCapacity().CloseCompletion)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.ingestRouter(ctx, db, d, stop)
	}()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		db.run(ctx, stop)
	}()
	for i := 0; i < p.ingestWorkers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			p.ingestWorker(ctx, db.out, stop)
		}()
	}
	// Цикл reconciler'а (change fix-cfapi-write-meta-create, задача 3.4):
	// компенсирующий локальный rescan и точечные сверки каталогов — до
	// watcher'а, чтобы восстановление после его отказа сразу имело цикл.
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.runReconcileLoop(ctx, stop)
	}()
	// Watcher ReadDirectoryChangesW (design.md U6, живая трассировка 27.11):
	// основной детектор user-изменений (фильтр не доставляет
	// NOTIFY_FILE_CLOSE_COMPLETION для plain-файлов); NOTIFY-канал остаётся
	// для плейсхолдер-операций. Оба источника сходятся в один коалисер;
	// dir-события watcher подаёт в очереди Directory* диспетчера (запасной
	// механизм U9, задача 6.1), REMOVED — в отмену выгрузки (задача 6.5).
	p.startFileWatcher(ctx, db, d, stop)
	// Replayer журнала операций (задача 6.3): повтор невыполненных операций
	// с нарастающей паузой, в том числе накопленных до запуска.
	p.startJournalReplay(ctx, stop)
}

// noteUploadSynced — выгруженная версия заменила данные inode: метка
// «битый» снимается (change fix-cfapi-fetch-fail-fast, design.md D9).
func (p *Provider) noteUploadSynced(ino uint64) { p.clearBrokenMark(ino, "ingest") }
