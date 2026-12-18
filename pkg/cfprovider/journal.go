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

// Journal невыполненных операций backend (design.md D9, задачи 6.3/6.5):
// append-файл JSONL в каталоге состояния (тот же каталог, что у индекса —
// флаг --state-dir serve; файл ops.journal). Операция записи, не выполненная
// из-за недоступного hub (выгрузка, удаление, переименование, создание
// каталога), сохраняется и повторяется фоновой горутиной (replayer) с
// нарастающей паузой 1с→30с до успеха, в том числе после перезапуска serve.
// Успешно исполненная операция снимается с учёта методом Ack: файл
// переуплотняется (rewrite атомарной заменой через временный файл —
// обрыв между усечением и записью не теряет не исполненные операции).
//
// Формат строки (JSONL): {type, path, new_path, ino, is_dir, ts} — type
// upload|delete|rename|mkdir; path/NewPath — пути в стиле fs ("/a/b");
// ino — inode backend для удаления по inode (задача 6.5); ts — unix-nano
// добавления. Ключ операции = type:lower(path) — повторное задание того же
// типа по тому же пути заменяет прежнюю запись (дедупликация), порядок
// исполнения (order) сохраняется — вложенные mkdir исполняются родители
// раньше детей.
//
// Классификация повторов: транзиентные ошибки (сеть, EIO) повторяются
// бесконечно с нарастающей паузой (инвариант «повтор до успеха»);
// перманентные (EACCES/EPERM/EINVAL/ENOTDIR/EISDIR — операция не может
// выполниться никогда: например, удаление поверх локально пересозданного
// файла) снимаются с учёта одним Warn — бесконечный повтор невозможного
// заблокировал бы очередь журнала.
//
// cldapi.dll не вызывается: исполнение операций идёт через ingestBackend
// (pkg/fs) и placeholderStore — инвариант «Движок проверяется без CfAPI».
package cfprovider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
)

// Типы операций журнала (design.md D9: выгрузка, удаление, переименование;
// mkdir — создание каталога, задача 6.1).
const (
	OpUpload = "upload"
	OpDelete = "delete"
	OpRename = "rename"
	OpMkdir  = "mkdir"
)

// opsJournalName — файл журнала операций в каталоге состояния.
const opsJournalName = "ops.journal"

// journalCompactThreshold — порог дописанных строк между компакциями
// (change fix-cfapi-replay-idempotency, задача 1.3/D4): превышение —
// переуплотнение при завершении прохода replayer'а и при закрытии журнала.
const journalCompactThreshold = 1024

// Повторы rename журнала на Windows (финальное интеграционное ревью M1):
// атомарная замена (tmp+rename) отказывает с ERROR_SHARING_VIOLATION (32) /
// ERROR_ACCESS_DENIED (5), пока файл держит чужой хендл — читатель CLI
// дегидратации (LoadPendingOpPaths), антивирус. До journalRenameAttempts
// попыток с паузой journalRenameDelay (суммарный бюджет ~200 мс — окно
// скана файла читателем); окончательная неудача — прежнее поведение
// (reopen + ошибка наверх).
const (
	journalRenameAttempts = 10
	journalRenameDelay    = 20 * time.Millisecond
)

// errUploadInFlight — операция журнала не исполнена, потому что по пути
// идёт живая выгрузка (change fix-cfapi-replay-idempotency, задача 2.3):
// replayer обрабатывает его как паузу цикла (без Warn «moved to tail» и без
// счётчика ротаций — вторая задача выгрузки пути не запускается, операция
// остаётся в журнале до завершения текущей).
var errUploadInFlight = errors.New("cfprovider: upload of this path is in flight")

// errFinalizePending — квитанция Flushed-операции совпала с источником и
// записью backend, но финализация в этом проходе не доведена (файл занят при
// удалении, пересоздание не завершилось, таймаут STANDARD-запроса,
// транзиентный отказ backend Stat) — change fix-cfapi-replay-idempotency,
// ревью 1 MAJOR 1: проваливаться в обычный путь runIngest НЕЛЬЗЯ (I-3:
// перерегистрация подтверждённой версии), replayer паузирует цикл как с
// errUploadInFlight — операция остаётся, следующий проход повторит ТОЛЬКО
// финализацию (мотивирующий кейс D3: файл, который пользователь держит
// открытым, не перезаливается целиком каждый проход).
var errFinalizePending = errors.New("cfprovider: receipt matches; finalization pending")

// JournalOp — одна операция над backend, ожидающая исполнения. Path —
// путь записи в стиле fs; NewPath — цель переименования; Ino — inode
// backend (удаление по inode, задача 6.5); IsDir — тип записи для
// удаления (Unlink/Rmdir); Ts — unix-nano добавления. Size/SrcMtimeNs/
// Flushed — квитанция коммита выгрузки (change fix-cfapi-replay-idempotency,
// design.md D3): размер и mtime источника подтверждённой версии и признак
// подтверждения; строка без этих полей (omitempty) читается как операция
// без квитанции и исполняется прежним путём.
type JournalOp struct {
	Type       string `json:"type"`
	Path       string `json:"path"`
	NewPath    string `json:"new_path,omitempty"`
	Ino        uint64 `json:"ino,omitempty"`
	IsDir      bool   `json:"is_dir,omitempty"`
	Size       int64  `json:"size,omitempty"`
	SrcMtimeNs int64  `json:"src_mtime_ns,omitempty"`
	Flushed    bool   `json:"flushed,omitempty"`
	Ts         int64  `json:"ts"`
}

// Key — ключ дедупликации: тип + путь в нижнем регистре (Windows-семантика).
func (op JournalOp) Key() string {
	return op.Type + ":" + strings.ToLower(op.Path)
}

// sameJournalPayload — содержимое операций совпадает (все поля, кроме Ts:
// повторная запись того же ключа с тем же содержимым не дописывает строку,
// change fix-cfapi-replay-idempotency, задача 1.1/D4).
func sameJournalPayload(a, b JournalOp) bool {
	return a.Type == b.Type && a.Path == b.Path && a.NewPath == b.NewPath &&
		a.Ino == b.Ino && a.IsDir == b.IsDir &&
		a.Size == b.Size && a.SrcMtimeNs == b.SrcMtimeNs && a.Flushed == b.Flushed
}

// opPermanentError — перманентный отказ операции: повтор не изменит исход,
// операция снимается с учёта одним Warn (см. классификацию повторов выше).
type opPermanentError struct{ err error }

func (e *opPermanentError) Error() string { return e.err.Error() }

func (e *opPermanentError) Unwrap() error { return e.err }

func permanentOpErrorf(format string, args ...interface{}) error {
	return &opPermanentError{err: fmt.Errorf(format, args...)}
}

func isPermanentOpError(err error) bool {
	var p *opPermanentError
	return errors.As(err, &p)
}

// errNeedsDecompose — удаление непустого каталога (ENOTEMPTY): прямые
// потомки (по индексу) поставлены в очередь ПЕРЕД родителем, родитель
// перенесён в хвост (см. decomposeDeleteDir). Replayer не бэкофит и не
// снимает операцию — она исполнится после детей.
var errNeedsDecompose = errors.New("cfprovider: directory not empty; children enqueued before parent")

// Journal — журнал невыполненных операций: карты в памяти (дедупликация и
// порядок) + append-файл JSONL. Все методы потокобезопасны (Add — из любых
// источников: notify-обработчики, выгрузка, reconcile; Ack — из replayer'а).
// diskOps — последняя строка ключа, фактически записанная на диск
// (change fix-cfapi-replay-idempotency, задача 1.1: идемпотентный append —
// повторная запись того же ключа с тем же содержимым строку не добавляет);
// linesSinceCompact — дописанных строк с прошлой компакции (задача 1.3).
type Journal struct {
	mu                sync.Mutex
	path              string
	file              *os.File
	ops               map[string]*JournalOp
	diskOps           map[string]*JournalOp
	order             []string // ключи в порядке добавления (FIFO исполнения)
	wake              chan struct{}
	closed            bool  // Close(): appendLocked не переоткрывает файл после явного закрытия
	lastTs            int64 // монотонность ts (гвард Ack; wall-clock на Windows дискретен)
	linesSinceCompact int
}

// NewJournal открывает (создаёт) каталог состояния и журнал операций,
// загружает накопленные записи (перезапуск serve: отложенные операции
// исполняются после восстановления hub — спека «Отложенные операции при
// недоступном hub»). Файл с дублями (больше строк, чем различных ключей)
// компактируется ДО открытия дескриптора append (change
// fix-cfapi-replay-idempotency, задача 1.2/D4: 214 606 строк на 290 путей
// → 290 строк); отказ компакции — Warn, работа продолжается.
func NewJournal(stateDir string) (*Journal, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("cfprovider: state directory is empty")
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("cfprovider: create state dir %s: %w", stateDir, err)
	}
	jPath := filepath.Join(stateDir, opsJournalName)
	j := &Journal{
		path:    jPath,
		ops:     make(map[string]*JournalOp),
		diskOps: make(map[string]*JournalOp),
		wake:    make(chan struct{}, 1),
	}
	linesRead, err := j.load()
	if err != nil {
		return nil, err
	}
	if linesRead > len(j.ops) {
		if cerr := j.compactOnLoad(); cerr != nil {
			logger.Warnf("ops journal %s: compaction on load failed, continuing with duplicates: %v", jPath, cerr)
		} else {
			logger.Infof("ops journal %s compacted on load: %d lines -> %d operation(s) [journal_load_compact]", jPath, linesRead, len(j.ops))
		}
	}
	f, err := os.OpenFile(jPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cfprovider: open journal %s: %w", jPath, err)
	}
	j.file = f
	return j, nil
}

// load читает журнал: валидные JSONL-строки в карту с сохранением порядка,
// обрезанные/битые пропускаются с предупреждением (падение могло оборвать
// последнюю строку). Возвращает число ПРОЧИТАННЫХ строк (включая битые) —
// NewJournal компактирует файл, если строк больше, чем различных ключей.
func (j *Journal) load() (int, error) {
	f, err := os.Open(j.path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("cfprovider: open journal %s: %w", j.path, err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		var op JournalOp
		if err := json.Unmarshal(scanner.Bytes(), &op); err != nil {
			logger.Warnf("ops journal %s line %d is not valid JSON, skipping: %v", j.path, line, err)
			continue
		}
		if op.Type == "" || op.Path == "" {
			logger.Warnf("ops journal %s line %d has no type/path, skipping", j.path, line)
			continue
		}
		if op.Ts > j.lastTs {
			j.lastTs = op.Ts
		}
		key := op.Key()
		if _, ok := j.ops[key]; !ok {
			j.order = append(j.order, key)
		}
		j.ops[key] = &op
		cp := op
		j.diskOps[key] = &cp
	}
	if err := scanner.Err(); err != nil {
		return line, fmt.Errorf("cfprovider: scan journal %s: %w", j.path, err)
	}
	if len(j.ops) > 0 {
		logger.Infof("ops journal %s loaded: %d pending operation(s)", j.path, len(j.ops))
	}
	return line, nil
}

// bumpTsLocked — монотонный ts записи (mu держится вызывающим): wall-clock
// на Windows дискретен — две подряд записи могли получить одинаковый ts и
// обмануть гвард Ack.
func (j *Journal) bumpTsLocked() int64 {
	ts := time.Now().UnixNano()
	if ts <= j.lastTs {
		ts = j.lastTs + 1
	}
	j.lastTs = ts
	return ts
}

// Add сохраняет операцию: память (дедупликация по ключу) + append-строка.
// Ошибка append'а возвращается вызывающему (операция считается
// несохранённой — её повторит следующий close-уведомление/рестарт).
func (j *Journal) Add(op JournalOp) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	op.Ts = j.bumpTsLocked()
	key := op.Key()
	if _, ok := j.ops[key]; !ok {
		j.order = append(j.order, key)
	}
	j.ops[key] = &op
	if err := j.appendLocked(op); err != nil {
		return err
	}
	select {
	case j.wake <- struct{}{}:
	default:
	}
	return nil
}

// Intent — снимок операции-намерения (change fix-cfapi-replay-idempotency,
// задача 2.2/D2, write-ahead выгрузки): если операция ключа уже ожидает —
// возвращается её снимок БЕЗ записи (квитанция MarkFlushed не затирается);
// иначе операция добавляется (Add) и возвращается её снимок. Ошибка append'а
// возвращается вызывающему вместе с nil-снимком: операция в памяти есть и
// будет исполнена/снята replayer'ом, но Ack своего снимка задача не сделает.
func (j *Journal) Intent(op JournalOp) (*JournalOp, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := op.Key()
	if cur, ok := j.ops[key]; ok {
		cp := *cur
		return &cp, nil
	}
	op.Ts = j.bumpTsLocked()
	if _, ok := j.ops[key]; !ok {
		j.order = append(j.order, key)
	}
	j.ops[key] = &op
	if err := j.appendLocked(op); err != nil {
		return nil, err
	}
	select {
	case j.wake <- struct{}{}:
	default:
	}
	cp := op
	return &cp, nil
}

// Pending — снимок ожидающей операции типа opType по пути fsPath (гардам и
// финализирующему повтору: решения по содержимому операции — квитанция,
// inode — принимаются по зафиксированному снимку).
func (j *Journal) Pending(opType, fsPath string) (*JournalOp, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	op, ok := j.ops[opType+":"+strings.ToLower(fsPath)]
	if !ok {
		return nil, false
	}
	cp := *op
	return &cp, true
}

// MarkFlushed — квитанция коммита выгрузки (change
// fix-cfapi-replay-idempotency, задача 4.2/D3): содержимое ожидающей
// операции дополняется размером и mtime источника подтверждённой версии и
// признаком Flushed; Ts сохраняется (гвард Ack replayer'а не срабатывает —
// обновление своей операции под мьютексом пути не подмена), строка
// дописывается (содержимое изменилось — идемпотентный append её пишет).
// Операции нет — no-op (Ack успел раньше).
func (j *Journal) MarkFlushed(fsPath string, size, srcMtimeNs int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := OpUpload + ":" + strings.ToLower(fsPath)
	cur, ok := j.ops[key]
	if !ok {
		return nil
	}
	if cur.Flushed && cur.Size == size && cur.SrcMtimeNs == srcMtimeNs {
		return nil // квитанция уже записана (повтор MarkFlushed той же версии)
	}
	// Квитанция — сначала на диск (change fix-cfapi-write-meta-create,
	// NIT 16): при отказе append память восстанавливается — жёсткий останов
	// не оставляет квитанцию «в памяти без строки» (перезапуск прочитал бы
	// операцию без квитанции; исчезнувший источник снял бы подтверждённую
	// версию удалением по правилу D5).
	prevSize, prevMtime, prevFlushed := cur.Size, cur.SrcMtimeNs, cur.Flushed
	cur.Size = size
	cur.SrcMtimeNs = srcMtimeNs
	cur.Flushed = true
	if err := j.appendLocked(*cur); err != nil {
		cur.Size, cur.SrcMtimeNs, cur.Flushed = prevSize, prevMtime, prevFlushed
		return err
	}
	return nil
}

// LinesSinceCompact — число строк, дописанных с прошлой компакции
// (change fix-cfapi-replay-idempotency, задача 1.3: порог replayer'а).
func (j *Journal) LinesSinceCompact() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.linesSinceCompact
}

// CompactIfDirty переуплотняет журнал, если с прошлой компакции дописаны
// строки (change fix-cfapi-replay-idempotency, задача 1.3): порог
// replayer'а (runJournalReplay) и закрытие журнала (Close). Чистый журнал —
// no-op без переименований.
func (j *Journal) CompactIfDirty() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.compactIfDirtyLocked()
}

// compactIfDirtyLocked — тело CompactIfDirty (mu держится вызывающим;
// Close вызывает под своим мьютексом — sync.Mutex не реентерабелен).
func (j *Journal) compactIfDirtyLocked() error {
	if j.linesSinceCompact == 0 {
		return nil
	}
	return j.rewriteLocked()
}

// ReplaceUploadWithDelete заменяет ожидающую выгрузку пути удалением
// (задача 6.5: локальный файл удалён при незавершённой выгрузке без
// активного задания — подтверждённая версия (если есть) подлежит удалению;
// если версии нет, исполнение вернёт ENOENT и снимется как исполненное).
// Путь новой операции — путь заменённой (регистр сохранён); ino — inode из
// индекса, если запись известна (чистка индекса при исполнении; 0 —
// неизвестна, индекс не трогается).
func (j *Journal) ReplaceUploadWithDelete(fsPath string, ino uint64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	oldKey := OpUpload + ":" + strings.ToLower(fsPath)
	old, ok := j.ops[oldKey]
	if !ok {
		return nil // выгрузки не ожидалось — нечего заменять
	}
	delete(j.ops, oldKey)
	for i, k := range j.order {
		if k == oldKey {
			j.order = append(j.order[:i], j.order[i+1:]...)
			break
		}
	}
	op := JournalOp{Type: OpDelete, Path: old.Path, Ino: ino, Ts: j.bumpTsLocked()}
	key := op.Key()
	if _, ok := j.ops[key]; !ok {
		j.order = append(j.order, key)
	}
	j.ops[key] = &op
	if err := j.appendLocked(op); err != nil {
		return err
	}
	// Строка upload НЕ должна оставаться на диске рядом с OpDelete (ревью 1
	// NIT 12): после жёсткого останова resurrect-выгрузка исполнилась бы
	// рядом с удалением. Отказ rewrite — Warn: память консистентна, файл
	// уплотнится следующей компакцией/загрузкой.
	if rerr := j.rewriteLocked(); rerr != nil {
		logger.Warnf("ops journal %s: rewrite after replace %s: %v", j.path, key, rerr)
	}
	select {
	case j.wake <- struct{}{}:
	default:
	}
	return nil
}

// Ack снимает исполненную операцию с учёта. Гвард по ts: за время исполнения
// операция могла быть заменена новой записью того же ключа (повторный отказ
// runIngest обновляет ts) — снимается только та версия, что исполнялась
// (снапшот replayer'а); заменённая остаётся в очереди. Переуплотнение —
// rewrite атомарной заменой (tmp+rename): обрыв на любом шаге сохраняет
// либо прежнее, либо новое содержимое целиком. Windows: хендл append'а
// закрывается ДО переименования (открытый хендл блокирует rename); хендл
// чужого читателя — короткий ретрай renameJournal (финальное ревью M1).
func (j *Journal) Ack(op *JournalOp) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := op.Key()
	cur, ok := j.ops[key]
	if !ok {
		return nil
	}
	if cur.Ts != op.Ts {
		logger.Debugf("ops journal %s: %s was replaced mid-flight (ts %d -> %d); not acknowledged", j.path, key, op.Ts, cur.Ts)
		return nil
	}
	delete(j.ops, key)
	for i, k := range j.order {
		if k == key {
			j.order = append(j.order[:i], j.order[i+1:]...)
			break
		}
	}
	return j.rewriteLocked()
}

// PrependAll ставит операции в ГОЛОВУ очереди — деконпозиция удаления
// каталога: прямые потомки исполняются раньше родителя. Дубликат по ключу
// переносится в голову без повторной строки журнала (свежая запись — новая
// строка + wake).
func (j *Journal) PrependAll(ops []JournalOp) {
	j.mu.Lock()
	defer j.mu.Unlock()
	keys := make([]string, 0, len(ops))
	for _, op := range ops {
		op.Ts = j.bumpTsLocked()
		key := op.Key()
		for i, k := range j.order {
			if k == key {
				j.order = append(j.order[:i], j.order[i+1:]...)
				break
			}
		}
		if _, ok := j.ops[key]; !ok {
			if err := j.appendLocked(op); err != nil {
				logger.Warnf("ops journal %s: prepend %s: %v", j.path, key, err)
			}
		}
		j.ops[key] = &op
		keys = append(keys, key)
	}
	j.order = append(append([]string(nil), keys...), j.order...)
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// RotateToTail переносит операцию в хвост очереди (анти-livelock: неудавшийся
// оп не блокирует остальные — replayer продолжает со следующего). Порядок в
// файле не меняется: после перезапуска порядок восстанавливается из журнала
// и деконпозиция самовосстанавливается (родитель снова ENOTEMPTY → дети
// снова перед ним).
func (j *Journal) RotateToTail(key string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i, k := range j.order {
		if k == key {
			j.order = append(j.order[:i], j.order[i+1:]...)
			j.order = append(j.order, key)
			return
		}
	}
}

// appendLocked дописывает строку операции (mu держится вызывающим). Хендл
// отсутствует (отказ compaction) — попытка переоткрытия при следующей записи
// (fix-1.3); после явного Close записи не переоткрывают файл. Идемпотентность
// (change fix-cfapi-replay-idempotency, задача 1.1/D4): строка с тем же
// ключом и тем же содержимым (все поля, кроме Ts) уже на диске — дубль
// не пишется; фактически дописанная строка учитывается счётчиком
// linesSinceCompact.
func (j *Journal) appendLocked(op JournalOp) error {
	if j.closed {
		return nil // закрытый журнал (тесты логики) — только память
	}
	if j.file == nil {
		f, err := os.OpenFile(j.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("cfprovider: reopen journal %s: %w", j.path, err)
		}
		j.file = f
		logger.Infof("ops journal %s reopened after compaction failure", j.path)
	}
	key := op.Key()
	if prev, ok := j.diskOps[key]; ok && sameJournalPayload(*prev, op) {
		return nil // идентичная строка уже на диске — дубль не пишется
	}
	b, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("cfprovider: marshal journal op: %w", err)
	}
	if _, err := j.file.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("cfprovider: append journal %s: %w", j.path, err)
	}
	cp := op
	if j.diskOps == nil {
		j.diskOps = make(map[string]*JournalOp)
	}
	j.diskOps[key] = &cp
	j.linesSinceCompact++
	return nil
}

// marshalOpsLocked — содержимое файла: одна строка на ключ, порядок order
// (mu держится вызывающим).
func (j *Journal) marshalOpsLocked() (string, error) {
	var buf strings.Builder
	for _, key := range j.order {
		op, ok := j.ops[key]
		if !ok {
			continue
		}
		b, err := json.Marshal(*op)
		if err != nil {
			return "", fmt.Errorf("cfprovider: marshal journal op: %w", err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	return buf.String(), nil
}

// isWindowsSharingErr — отказ совместного доступа/прав на файле Windows:
// 32 (ERROR_SHARING_VIOLATION) и 5 (ERROR_ACCESS_DENIED) — транзиентные
// при чужих открытых хендлах (читатель журнала, антивирус); прочие коды —
// не повод для повтора.
func isWindowsSharingErr(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == windows.ERROR_SHARING_VIOLATION || errno == windows.ERROR_ACCESS_DENIED
}

// renameJournal — os.Rename с коротким ретраем на ошибки совместного
// доступа Windows (см. journalRenameAttempts): файл под хендлом читателя
// освобождается за миллисекунды, повтор доводит атомарную замену до
// успеха. Прочие ошибки и исчерпанный бюджет — отдаём наверх немедленно.
func renameJournal(oldpath, newpath string) error {
	var err error
	for attempt := 1; attempt <= journalRenameAttempts; attempt++ {
		if err = os.Rename(oldpath, newpath); err == nil {
			return nil
		}
		if !isWindowsSharingErr(err) {
			return err
		}
		if attempt < journalRenameAttempts {
			time.Sleep(journalRenameDelay)
		}
	}
	return err
}

// rebuildDiskOpsLocked — синхронизация diskOps с фактическим содержимым
// файла после успешной перезаписи (mu держится вызывающим); счётчик строк
// обнуляется.
func (j *Journal) rebuildDiskOpsLocked() {
	disk := make(map[string]*JournalOp, len(j.ops))
	for key, op := range j.ops {
		cp := *op
		disk[key] = &cp
	}
	j.diskOps = disk
	j.linesSinceCompact = 0
}

// rewriteLocked переуплотняет журнал (mu держится вызывающим). Хендл append'а
// закрывается до rename и открывается заново после: Windows не даёт
// переименовать файл с открытым хендлом. Отказ на любом шаге — попытка
// переоткрытия (append'ы продолжатся с места; порядок восстановится при
// следующей перезагрузке журнала); diskOps обновляется только после
// успешного rename (файл на диске уже новый — пропуск строк по устаревшему
// diskOps недопустим).
func (j *Journal) rewriteLocked() error {
	if j.file == nil {
		return nil
	}
	content, err := j.marshalOpsLocked()
	if err != nil {
		return err
	}
	if err := j.file.Close(); err != nil {
		logger.Warnf("close journal %s for compaction: %v", j.path, err)
	}
	j.file = nil
	reopen := func() {
		f, err := os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			logger.Warnf("reopen journal %s after failed compaction: %v (appendLocked will retry)", j.path, err)
			return
		}
		j.file = f
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		reopen()
		return fmt.Errorf("cfprovider: rewrite journal %s: %w", j.path, err)
	}
	if err := renameJournal(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		reopen()
		return fmt.Errorf("cfprovider: rename journal %s: %w", j.path, err)
	}
	j.rebuildDiskOpsLocked()
	f, err := os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("cfprovider: reopen journal %s: %w", j.path, err)
	}
	j.file = f
	return nil
}

// compactOnLoad — схлопывание дублей при загрузке (change
// fix-cfapi-replay-idempotency, задача 1.2/D4): одна строка на ключ (порядок
// order, содержимое — последняя строка ключа), tmp+rename ДО открытия
// дескриптора append. Вызывается из NewJournal до публикации журнала —
// горутин ещё нет, мьютекс не нужен.
func (j *Journal) compactOnLoad() error {
	content, err := j.marshalOpsLocked()
	if err != nil {
		return err
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return fmt.Errorf("cfprovider: rewrite journal %s: %w", j.path, err)
	}
	if err := renameJournal(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cfprovider: rename journal %s: %w", j.path, err)
	}
	j.rebuildDiskOpsLocked()
	return nil
}

// Ops — снимок ожидающих операций в порядке добавления (FIFO исполнения:
// вложенные mkdir — родители раньше детей). Возвращаются КОПИИ (ревью 1
// NIT 13): replayer читает поля снапшота вне мьютекса — живые указатели
// давали бы гонку с MarkFlushed/заменой записи.
func (j *Journal) Ops() []*JournalOp {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]*JournalOp, 0, len(j.order))
	for _, key := range j.order {
		if op, ok := j.ops[key]; ok {
			cp := *op
			out = append(out, &cp)
		}
	}
	return out
}

// Len — число ожидающих операций (диагностика/синхронизация тестов).
func (j *Journal) Len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.ops)
}

// Wake — канал сигналов о новых операциях (replayer ждёт пустой журнал).
func (j *Journal) Wake() <-chan struct{} {
	return j.wake
}

// HasPending — есть ли ожидающая операция типа opType по пути fsPath
// (гарды двойной постановки: notify-обработчик не дублирует операцию,
// которую уже ведёт replayer).
func (j *Journal) HasPending(opType, fsPath string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.ops[opType+":"+strings.ToLower(fsPath)]
	return ok
}

// HasDeleteFor — есть ли ожидающее удаление по inode (гард walk: запись hub,
// ожидающую удаления, повторное создание теряло бы — этап 6.4).
func (j *Journal) HasDeleteFor(ino uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if ino == 0 {
		return false
	}
	for _, op := range j.ops {
		if op.Type == OpDelete && op.Ino == ino {
			return true
		}
	}
	return false
}

// HasOpsFor — есть ли ЛЮБАЯ ожидающая операция журнала (любого типа) по
// пути rel (гард применителя событий: путь с незавершённой операцией
// backend откладывается до её исполнения — add-cfapi-events-consumer,
// design.md D3/D4/D11). Сравнение пути — в нижнем регистре, как ключи
// журнала (JournalOp.Key — Windows-семантика).
func (j *Journal) HasOpsFor(rel string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	low := strings.ToLower(rel)
	for _, op := range j.ops {
		if strings.ToLower(op.Path) == low {
			return true
		}
	}
	return false
}

// HasOpsUnder — есть ли ожидающая операция журнала на каталог prefix, сам
// этот путь или потомков (семантика префикса — как RenamePrefix/DeletePrefix
// индекса: каталог включён; гард применителя для DIR_DELETED/DIR_MOVED —
// design.md D3/D4). Сравнение в нижнем регистре; корень ("/") — любая
// операция считается под ним.
func (j *Journal) HasOpsUnder(prefix string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	low := strings.ToLower(strings.TrimSuffix(prefix, "/"))
	prefixLow := low + "/"
	for _, op := range j.ops {
		opLow := strings.ToLower(op.Path)
		if opLow == low || strings.HasPrefix(opLow, prefixLow) {
			return true
		}
	}
	return false
}

// Close закрывает журнал. Перед закрытием дескриптора журнал компактируется,
// если с прошлой компакции дописывались строки (change
// fix-cfapi-replay-idempotency, задача 1.3: на диске остаётся по одной
// строке на ожидающую операцию); отказ — Warn, закрытие продолжается.
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.closed = true
	if err := j.compactIfDirtyLocked(); err != nil {
		logger.Warnf("ops journal %s: compact on close: %v", j.path, err)
	}
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	j.file = nil
	return err
}

// journalRetryBase/journalRetryMax — нарастающая пауза повторов replayer'а
// (задача 6.3: 1с → 30с).
const (
	journalRetryBase = time.Second
	journalRetryMax  = 30 * time.Second
)

// sleepJournal ждёт d либо первой из отмен: ctx, закрытия stop, срабатывания
// таймера часов провайдера (injectable — тесты двигают fakeClock).
func (p *Provider) sleepJournal(ctx context.Context, stop chan struct{}, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return false
		case <-stop:
			return false
		default:
			return true
		}
	}
	timer := p.clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	case <-timer.Fired():
		return true
	}
}

// startJournalReplay запускает горутину повторов журнала (задача 6.3) —
// вызывается из startIngestPool после поднятия пулов: replayer исполняет
// операции тем же ingestBackend, что и выгрузка. journal == nil (режим без
// каталога состояния) — повтора нет.
func (p *Provider) startJournalReplay(ctx context.Context, stop chan struct{}) {
	if p.journal == nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.runJournalReplay(ctx, stop)
	}()
}

// journalMaxRotations — максимум переносов одной операции в хвост за цикл
// replayer'а (цикл = серия проходов до чистого прохода/бэкоф-паузы). После
// лимита — Warn, операция пропускается до конца цикла (остаётся в очереди —
// следующий цикл повторит): один сбойный оп не останавливает журнал.
const journalMaxRotations = 8

// runJournalReplay — цикл повторов: снимок очереди → исполнение по порядку;
// успех (или перманентный отказ) — Ack (гвард по ts: заменённая за время
// исполнения запись не снимается); транзиентный отказ — операция переносится
// В ХВОСТ очереди (FIFO-ротация: остальные операции исполняются, живелока
// «голова блокирует всех» нет), лимит ротаций на операцию за цикл — Warn и
// пропуск до конца цикла; после прохода с отказами — нарастающая пауза
// base→max. Деконпозиция (errNeedsDecompose) — без бэкофа: дети уже перед
// родителем. Пустой журнал — ожидание сигнала wake или остановки.
func (p *Provider) runJournalReplay(ctx context.Context, stop chan struct{}) {
	delay := p.journalRetryBase
	skip := make(map[string]bool)
	rotations := make(map[string]int)
	for {
		ops := p.journal.Ops()
		if len(ops) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case <-p.journal.Wake():
			}
			continue
		}
		passFailed := false
		inFlightOnly := true // только паузные исходы (задержка не удваивается, NIT 18)
		for _, op := range ops {
			if ctx.Err() != nil || stopClosed(stop) {
				return
			}
			if skip[op.Key()] {
				continue // лимит ротаций исчерпан — до конца цикла
			}
			err := p.executeJournalOp(ctx, op)
			switch {
			case err == nil:
				logger.Debugf("journal %s %s: executed", op.Type, op.Path)
				if ctx.Err() != nil || stopClosed(stop) {
					// Остановка в момент исполнения (ревью 1 MAJOR 2,
					// спека «Намерение выгрузки в журнале»: при остановке
					// serve операция остаётся): задача вернула nil из-за
					// отмены ctx — недоведённая операция НЕ снимается;
					// цикл завершится проверкой вверху.
					logger.Debugf("journal %s %s: stop observed; not acknowledged", op.Type, op.Path)
					continue
				}
				if aerr := p.journal.Ack(op); aerr != nil {
					logger.Warnf("journal ack %s %s: %v", op.Type, op.Path, aerr)
				}
			case isPermanentOpError(err):
				logger.Warnf("journal %s %s: %v (permanent; operation dropped)", op.Type, op.Path, err)
				if aerr := p.journal.Ack(op); aerr != nil {
					logger.Warnf("journal ack %s %s: %v", op.Type, op.Path, aerr)
				}
			case errors.Is(err, errNeedsDecompose):
				// Дети поставлены перед родителем, родитель в хвосте —
				// очередь продолжается без бэкофа и без снятия.
				inFlightOnly = false
			case errors.Is(err, errUploadInFlight):
				// По пути идёт живая выгрузка (change
				// fix-cfapi-replay-idempotency, задача 2.3): вторая задача
				// не запускается — пауза цикла без Warn «moved to tail» и
				// без счётчика ротаций; операция остаётся на месте до
				// завершения текущей задачи.
				passFailed = true
				logger.Debugf("journal %s %s: upload in flight; cycle paused", op.Type, op.Path)
			case errors.Is(err, errFinalizePending):
				// Квитанция совпала, финализация в этом проходе не доведена
				// (ревью 1 MAJOR 1): данные не перезаливаются (I-3) — операция
				// остаётся на месте (без ротации в хвост). Задержка УДВАИВАЕТСЯ
				// до потолка (ревью 2 MINOR 1a: без backoff занятый файл давал
				// бы проход каждую секунду бесконечно); Warn исхода — один на
				// операцию на сайте обнаружения (см. finalizeFlushedOp).
				passFailed = true
				inFlightOnly = false
				logger.Debugf("journal %s %s: finalization pending; cycle paused", op.Type, op.Path)
			default:
				passFailed = true
				inFlightOnly = false
				p.journal.RotateToTail(op.Key())
				rotations[op.Key()]++
				if rotations[op.Key()] >= journalMaxRotations {
					logger.Warnf("journal %s %s: %v; giving up for this cycle (%d rotations), continuing with the rest", op.Type, op.Path, err, journalMaxRotations)
					skip[op.Key()] = true
					continue
				}
				// Отмена во время исполнения классифицируется stuck
				// (read-budget) — Warn «moved to tail» при штатном останове
				// вводит в заблуждение (ревью 2 NIT 14): гасим в Debug.
				if ctx.Err() != nil || stopClosed(stop) {
					logger.Debugf("journal %s %s: %v; stop observed; retry deferred", op.Type, op.Path, err)
				} else {
					logger.Warnf("journal %s %s: %v; moved to tail; retrying", op.Type, op.Path, err)
				}
			}
		}
		// Порог строк между компакциями (change fix-cfapi-replay-idempotency,
		// задача 1.3/D4): превышение — переуплотнение после каждого прохода
		// (I-6: строк не больше, чем ожидающих операций, плюс порог).
		if p.journal.LinesSinceCompact() > journalCompactThreshold {
			if cerr := p.journal.CompactIfDirty(); cerr != nil {
				logger.Warnf("journal replay: compact: %v", cerr)
			}
		}
		if passFailed {
			if !p.sleepJournal(ctx, stop, delay) {
				return
			}
			// Паузные исходы (идущая выгрузка/недоведённая финализация) не
			// удваивают задержку — повтор сразу с базовой паузой (ревью 1
			// NIT 18: выгрузка завершится — операция исполнится на следующем
			// проходе без ожидания 30 с).
			if !inFlightOnly {
				delay *= 2
				if delay > p.journalRetryMax {
					delay = p.journalRetryMax
				}
			}
			continue
		}
		// Чистый проход — новый цикл: лимиты ротаций сбрасываются.
		delay = p.journalRetryBase
		skip = make(map[string]bool)
		rotations = make(map[string]int)
	}
}

// executeJournalOp исполняет одну операцию журнала. nil — исполнена
// (вызывающий Ack'ает); opPermanentError — снимается с учёта; прочее —
// транзиентное (повтор с паузой).
func (p *Provider) executeJournalOp(ctx context.Context, op *JournalOp) error {
	switch op.Type {
	case OpUpload:
		return p.executeUploadOp(ctx, op)
	case OpDelete:
		return p.executeDeleteOp(ctx, op)
	case OpRename:
		return p.executeRenameOp(ctx, op)
	case OpMkdir:
		return p.executeMkdirOp(ctx, op)
	default:
		return permanentOpErrorf("unknown op type %q", op.Type)
	}
}

// executeUploadOp — повтор выгрузки: тот же runIngest (классификация и
// финализация те же, originReplay — гвард регресса версии действует);
// неуспех внутри runIngest обновляет запись журнала (дедупликация по ключу).
// По пути идёт живая выгрузка — errUploadInFlight (задача 2.3: replayer
// паузирует цикл); проверка перенесена ДО источника (change
// fix-cfapi-write-meta-create: окно remove+recreate финализации — имя на
// диске временно отсутствует, намерение с квитанцией не снимается «local
// file is gone», пока задача пути ещё идёт). Операция с квитанцией (Flushed)
// и совпадающими метаданными источника/записи — финализирующий повтор:
// данные не пишутся, только финализация (change
// fix-cfapi-replay-idempotency, задача 4.3/D3). Локальный источник
// исчез БЕЗ квитанции — неподтверждённая выгрузка ценности не имеет:
// запись backend с этим именем удаляется отдельной операцией журнала
// (change fix-cfapi-write-meta-create, D5); с квитанцией — снятие без
// удаления, как прежде.
func (p *Provider) executeUploadOp(ctx context.Context, op *JournalOp) error {
	// Путь backend — канонизация по индексу (change
	// fix-cfapi-backend-path-case, таблица Execution Flow «Upload известного
	// → backendPathOf»): legacy-запись журнала с lower-путём известной
	// записи создала бы lower-двойника в backend; новая (неизвестная
	// индексу) — регистр записи в журнале verbatim. Ключ задачи — lower.
	snap := *op // стабильный снимок на проход (Ops() отдаёт копии — replay 2/2;
	// здесь — вторая защита от живых чтений): поля решения читаются из одной
	// копии (ревью финал NIT) и из живой копии Pending под j.mu ниже.
	fsPath := p.backendPathOf(snap.Path)
	local := localJoin(p.root, fsPath)
	key := strings.ToLower(fsPath)
	p.activeMu.Lock()
	_, inFlight := p.activeUploads[key]
	p.activeMu.Unlock()
	if inFlight {
		return errUploadInFlight // намерение принадлежит идущей задаче — в т.ч. при исчезнувшем источнике
	}
	if _, err := os.Stat(local); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		// Операция снята перманентно — эпизод ожидания финализации
		// завершён (replay 2/2, ревью 2 NIT: иначе новая операция пути
		// получила бы 0 Warn).
		p.clearFinalizePendingWarn(strings.ToLower(fsPath))
		// Живая операция перечитывается под j.mu (change fix-cfapi-write-
		// meta-create, ревью M2): снимок прохода мог уступить MarkFlushed
		// воркера (Flushed=false в снапшоте, true в актуальной записи) —
		// решение по квитанции принимается по живой записи, иначе
		// retireUnconfirmedUpload снял бы подтверждённую версию удалением.
		live, hasLive := p.journal.Pending(OpUpload, fsPath)
		flushed := snap.Flushed
		if hasLive {
			flushed = live.Flushed
		}
		if flushed {
			// Подтверждённая версия: удаление не ставится; имени на диске
			// нет — повтор «при следующем close» невозможен, плейсхолдер
			// подтверждённой выгрузки восстанавливает точечная сверка
			// каталога (не теряется при отказе листинга/рестарте).
			p.requestDirReconcile(path.Dir(fsPath), "recreate-failed")
			return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
		}
		return p.retireUnconfirmedUpload(ctx, fsPath)
	}
	if snap.Flushed {
		done, err := p.finalizeFlushedOp(ctx, &snap, fsPath, local)
		if done || err != nil {
			return err
		}
		// Квитанция не совпала с источником/записью — обычный путь ниже
		// (файл или запись изменились после подтверждения); якорь mtime
		// квитанции — для гварда регресса (ревью 1 MINOR 5).
		task := ingestTask{fsPath: fsPath, local: local, key: key, origin: originReplay}
		if snap.SrcMtimeNs != 0 { // якорь mtime — из снимка (не живой указатель, ревью финал)
			task.receiptMtime = time.Unix(0, snap.SrcMtimeNs)
		}
		return p.runIngest(ctx, task)
	}
	return p.runIngest(ctx, ingestTask{fsPath: fsPath, local: local, key: key, origin: originReplay})
}

// retireUnconfirmedUpload — источник операции без квитанции исчез (change
// fix-cfapi-write-meta-create, D5, design.md §7; правило сужено решением
// оркестратора по ревью): неподтверждённая выгрузка ценности не имеет,
// локальное намерение пользователя — удаление. Для пути, ИЗВЕСТНОГО
// индексу, заменой ставится удаление по ИНДЕКСНОМУ inode — запись hub с
// иным inode (создана другим клиентом) сохраняется гардом
// executeDeleteOp «another identity», как у живого пути handleLocalRemoved;
// путь вне индекса — ino=0, удаление по имени (остаточный риск принят, как
// у живого пути). Записи в hub нет — снятие (INFO); транзиентная ошибка
// листинга — операция остаётся (повтор replayer'ом); перманентная — снятие
// с предупреждением.
func (p *Provider) retireUnconfirmedUpload(ctx context.Context, fsPath string) error {
	if p.backend == nil {
		logger.Warnf("journal upload %s: source gone before confirmation; backend lister unavailable; upload dropped [journal_source_gone] reason=source_gone_listing_failed", fsPath)
		return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
	}
	// Инод — из индекса (гард живого пути handleLocalRemoved, задача 6.5):
	// inode собственного листинга делает проверку идентичности тавтологичной.
	var ino uint64
	if p.idx != nil {
		if found, ok := p.idx.LookupPath(fsPath); ok {
			ino = found
		}
	}
	be, err := p.backendEntryStat(ctx, fsPath)
	switch {
	case errors.Is(err, os.ErrNotExist) || (err == nil && be.IsDir):
		logger.Infof("journal upload %s: source gone before confirmation; no backend entry; upload dropped [journal_source_gone] reason=source_gone_no_entry", fsPath)
		return permanentOpErrorf("local file %s is gone; upload dropped", fsPath)
	case err != nil && classifyListError(err) == listPermanent:
		logger.Warnf("journal upload %s: source gone before confirmation; parent listing failed permanently (%v); upload dropped [journal_source_gone] reason=source_gone_listing_failed", fsPath, err)
		return permanentOpErrorf("local file %s is gone; parent listing: %v", fsPath, err)
	case err != nil:
		return err // транзиентный отказ листинга: операция остаётся, повтор replayer'ом
	}
	if rerr := p.journal.ReplaceUploadWithDelete(fsPath, ino); rerr != nil {
		return rerr
	}
	logger.Warnf("journal upload %s: source gone before confirmation; entry queued for delete by inode %d [journal_source_gone] reason=source_gone", fsPath, ino)
	return nil // Ack прежнего снимка — no-op: операция заменена
}

// finalizeFlushedOp — финализирующий повтор операции с квитанцией (change
// fix-cfapi-replay-idempotency, задача 4.3/D3, Execution Flow 2): размер
// записи backend, размер и mtime локального файла совпали с квитанцией —
// Create/OpenWrite/Pwrite/Truncate/Flush не вызываются, выполняется только
// финализация (инвариант I-3). Сериализация с воркером того же пути —
// uploadPathTryLock БЕЗ ожидания (ревью 2 NIT 12: remove+recreate не должен
// идти параллельно задаче воркера; мьютекс занят — пауза-проход
// errFinalizePending, единственный replayer не блокируется на всю выгрузку
// воркера). Итог:
//
//	(true, nil)               — финализация доведена (вызывающий Ack'ает);
//	(true, errFinalizePending) — квитанция совпала, а финализация в этом
//	проходе не доведена (файл занят, таймаут состояния, транзиентный Stat,
//	пересоздание не завершилось) — replayer паузирует цикл С УДВОЕНИЕМ
//	задержки до потолка (ревью 2 MINOR 1a), операция остаётся, следующий
//	проход повторит ТОЛЬКО финализацию; Warn исхода — один на операцию
//	(ревью 2 MINOR 1b), повторы — Debug; удаление занятого файла — ОДНА
//	попытка без ретраев (ревью 2 MINOR 1c: replayer не держится 7,5 с);
//	(true, err) — иной отказ финализации (replayer повторит);
//	(false, nil) — квитанция НЕ совпала (источник или запись изменились) —
//	обычный путь runIngest под гвардами источника.
func (p *Provider) finalizeFlushedOp(ctx context.Context, op *JournalOp, fsPath, local string) (bool, error) {
	key := strings.ToLower(fsPath)
	be, beErr := p.backendEntryStat(ctx, fsPath)
	if beErr != nil || be.IsDir || be.Size != op.Size {
		p.clearFinalizePendingWarn(key) // эпизод завершён — квитанция не совпала
		return false, nil
	}
	fi, lerr := os.Lstat(local)
	if lerr != nil || fi.Size() != op.Size || fi.ModTime().UnixNano() != op.SrcMtimeNs {
		p.clearFinalizePendingWarn(key)
		return false, nil
	}
	// Квитанция совпала: дальше — только финализация. Сериализация с
	// воркером пути БЕЗ ожидания (ревью 2 NIT 12): воркер, стартовавший
	// между проверкой in-flight и захватом, не должен держать единственного
	// replayer на всю выгрузку — занято: пауза, следующий проход повторит.
	if unlock := p.uploadPathTryLock(key); unlock != nil {
		defer unlock()
	} else {
		return true, errFinalizePending
	}
	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	ino, isDir, serr := p.ibackend.Stat(mctx, fsPath)
	if serr != 0 || isDir || ino == 0 {
		// Транзиентный отказ/недоказанная запись backend — повтор прохода;
		// обычный путь здесь перезаписал бы подтверждённую версию (I-3).
		p.warnFinalizePendingOnce(key, "backend-stat", serr)
		return true, errFinalizePending
	}
	isPlaceholder, _, _, _, _, qerr := p.boundedSyncState(ctx, local)
	if qerr != nil {
		if errors.Is(qerr, errStateQueryTimeout) {
			// Состояние не доказано (таймаут): обычный путь ушёл бы в гейт
			// known-record-timeout, который СНЯЛ бы операцию с квитанцией
			// (ревью 1 MAJOR 1) — повтор прохода вместо этого.
			p.warnFinalizePendingOnce(key, "state-timeout", qerr)
			return true, errFinalizePending
		}
		// Определённый ответ «не плейсхолдер» (plain-источник: финализация
		// оборвана до замены) — финализация replace-after-upload.
		isPlaceholder = false
	}
	task := ingestTask{fsPath: fsPath, local: local, key: key, origin: originReplay, finalizeSingleRemove: true}
	completed, err := p.finalizeIngest(ctx, task, isPlaceholder, ino, op.Size, time.Unix(0, op.SrcMtimeNs), fi)
	if err != nil {
		return true, err
	}
	// Маркер journal_upload_noop: Info — только когда финализация ДОведена
	// (ревью 2 NIT: текст «finalizing without upload» на каждом проходе
	// недоведённой замены обещал то, чего не было); недоведённая — Debug.
	if completed {
		logger.Infof("journal upload %s: flushed receipt matches; finalized without upload [journal_upload_noop]", fsPath)
		p.clearFinalizePendingWarn(key)
		return true, nil
	}
	logger.Debugf("journal upload %s: flushed receipt matches; finalization not completed yet [journal_upload_noop]", fsPath)
	// Замена не доведена (файл занят при удалении/пересоздание не
	// завершилось/изменился в окне): данные в backend подтверждены и
	// совпадают с квитанцией — перезаливать нельзя (I-3, ревью 1
	// MAJOR 1); транзиентная пауза, операция остаётся (Warn исхода
	// уже поднят на сайте обнаружения — remove-busy).
	return true, errFinalizePending
}

// warnFinalizePendingOnce — Warn исхода «финализация не доведена» ОДИН раз
// на операцию (ключ пути), повторы — Debug (ревью 2 MINOR 1b: занятый файл
// не должен давать Warn + Info каждый проход бесконечно). Состояние
// снимается, когда финализация доведена или квитанция перестала совпадать.
func (p *Provider) warnFinalizePendingOnce(key, reason string, cause error) {
	p.finalizeWarnMu.Lock()
	warned := p.finalizeWarned[key]
	p.finalizeWarned[key] = true
	p.finalizeWarnMu.Unlock()
	msg := fmt.Sprintf("journal upload %s: finalization pending (reason=%s, detail=%v); will retry [finalize_pending]", key, reason, cause)
	if warned {
		logger.Debug(msg)
	} else {
		logger.Warn(msg)
	}
}

// clearFinalizePendingWarn — конец эпизода ожидания финализации.
func (p *Provider) clearFinalizePendingWarn(key string) {
	p.finalizeWarnMu.Lock()
	delete(p.finalizeWarned, key)
	p.finalizeWarnMu.Unlock()
}

// permanentJournalErrno — errno перманентных отказов backend-операций:
// операция не может выполниться ни при каких повторах (права доступа, тип
// записи, занятость имени). ENOENT обрабатывается исполнителями отдельно
// (отсутствие записи = цель достигнута); ENOTEMPTY/EIO/сетевые — транзиентные.
// EXDEV — отказ платформы на операцию ЗА ПРЕДЕЛАМИ компании сессии
// (cross-company = другой «диск»; живой кейс 27.11: watcher-событие
// walk-созданного каталога чужой компании → mkdir → EXDEV → вечный retry);
// повтор невозможен по определению.
func permanentJournalErrno(eno syscall.Errno) bool {
	switch eno {
	case syscall.EACCES, syscall.EPERM, syscall.EINVAL, syscall.ENOTDIR, syscall.EISDIR, syscall.EXDEV:
		return true
	}
	if eno == syscall.Errno(5) { // ERROR_ACCESS_DENIED (OS-код)
		return true
	}
	return false
}

// executeDeleteOp — повтор удаления (спека «Удаление офлайн»): тип записи
// индексом не всегда известен (reconcile-очередь строится по IndexPathEntry
// без IsDir) — удаление начинается Unlink'ом, каталог определяется по отказу
// EISDIR (fallback Rmdir; fix-1.6). ENOTEMPTY (непустой каталог) — не
// транзиент и не перманент: деконпозиция — прямые потомки (по индексу)
// ставятся в очередь ПЕРЕД родителем, родитель переносится в хвост (fix-1.2:
// иначе живелок — replayer один, вся очередь ждала бы детей). Локальная
// запись появилась снова — снятие (локальное состояние истина); backend-
// записи нет (ENOENT) — исполнено. Удаление sync root недопустимо по
// построению (гард notifyDelete); здесь повторный гард — защита от
// испорченного журнала.
//
// Путь backend берётся по Ino записи из индекса (change
// fix-cfapi-backend-path-case, задача 2.1): legacy-записи журнала несут
// lower-пути (окно дефекта); backendPathOf канонизирует по lower-ключу
// (LookupPath) → byIno verbatim — удаление после one-shot приведения индекса
// бьёт в фактический регистр backend. Ino для классификации ENOENT (задача
// 3.1) резолвится тем же способом, если операция его не несёт.
func (p *Provider) executeDeleteOp(ctx context.Context, op *JournalOp) error {
	if op.Path == "/" || op.Path == "" {
		return permanentOpErrorf("sync root deletion is never propagated")
	}
	if _, err := os.Stat(localJoin(p.root, op.Path)); err == nil {
		return permanentOpErrorf("local entry %s exists again; delete dropped", op.Path)
	}
	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	delPath := p.backendPathOf(op.Path)
	delIno := op.Ino
	if delIno == 0 && p.idx != nil {
		if ino, ok := p.idx.LookupPath(delPath); ok {
			delIno = ino
		}
	}
	// Identity при повторе удаления (fix-cfapi-events-echo-identity D8):
	// операция несёт ненулевой inode — запись backend по пути с ИНЫМ
	// inode не удаляется: по пути уже другой файл (создан другим клиентом
	// или событием после локального удаления). Операция снимается как
	// исполненная (перманентно), устаревшая запись индекса — тоже. Гарт
	// общий для файлов и каталогов (IsDir=true отложенных удалений,
	// change cfapi-delete-dir-defer — Stat возвращает inode каталога) и
	// стоит ДО Delete/Rmdir и декомпозиции: decomposeDeleteDir не разбирает
	// чужой каталог. Ino == 0 или недоступный Stat — прежнее поведение по
	// пути. Гарт — по канонизированному пути (change
	// fix-cfapi-backend-path-case: Stat и Delete адресуют одну запись).
	if op.Ino != 0 {
		if bino, _, serr := p.ibackend.Stat(mctx, delPath); serr == 0 && bino != 0 && bino != op.Ino {
			logger.Warnf("journal delete %s: backend entry is inode %d, not %d; dropped", delPath, bino, op.Ino)
			if err := p.idx.Delete(op.Ino); err != nil {
				logger.Warnf("journal delete %s: index: %v", delPath, err)
			}
			// Устаревшая запись снята — метки её inode чистятся той же
			// прогонкой (см. prune после исполнения ниже).
			p.pruneBroken()
			return permanentOpErrorf("backend entry %s holds another identity", delPath)
		}
	}
	eno := p.ibackend.Delete(mctx, delPath)
	if eno == syscall.EISDIR {
		// Каталог — тип по отказу Unlink (fallback Rmdir).
		eno = p.ibackend.Rmdir(mctx, delPath)
	}
	switch {
	case eno == 0:
		// Исполнено.
	case eno == syscall.ENOENT && delIno != 0 && !op.IsDir:
		// ENOENT известной файловой записи — классификация + H1 (change
		// fix-cfapi-backend-path-case, задачи 3.1–3.2): регистровый кандидат
		// с совпавшим inode удаляется, absent/ambiguous — WARN-наблюдаемость.
		_, eno = p.resolveDeleteENOENT(mctx, delPath, delIno, false)
		if eno != 0 && eno != syscall.ENOENT {
			// Отказ удаления регистрового кандидата — классификация ниже
			// (транзиентный повтор replayer'ом).
			switch {
			case eno == syscall.ENOTEMPTY:
				return p.decomposeDeleteDir(op)
			case permanentJournalErrno(eno):
				return permanentOpErrorf("backend delete %s: %v", delPath, eno)
			default:
				return eno
			}
		}
	case eno == syscall.ENOENT:
		// Штатные ENOENT без WARN (задача 3.1, решение по месту): запись не
		// резолвится в индекс (ino неизвестен) и каталоговые исходы replay
		// (IsDir — хвост отложенного удаления: дети уже донесены, каталог
		// снят событиями/ранее) — исполнено, наблюдаемость не нужна.
		logger.Debugf("journal delete %s: backend entry absent (ino=%d)", delPath, delIno)
	case eno == syscall.ENOTEMPTY:
		return p.decomposeDeleteDir(op)
	case permanentJournalErrno(eno):
		return permanentOpErrorf("backend delete %s: %v", delPath, eno)
	default:
		return eno
	}
	if op.Ino != 0 {
		if err := p.idx.Delete(op.Ino); err != nil {
			logger.Warnf("journal delete %s: index: %v", delPath, err)
		}
	} else if delIno != 0 {
		// Legacy-операция без inode: delIno резолвился из индекса для
		// классификации ENOENT/H1 — по тому же ключу запись и чистится
		// (change fix-cfapi-backend-path-case, ревью P3: иначе byIno остался
		// бы до reconcile при уже удалённой записи backend).
		if err := p.idx.Delete(delIno); err != nil {
			logger.Warnf("journal delete %s: index: %v", delPath, err)
		}
	}
	if op.IsDir {
		if _, err := p.idx.DeletePrefix(delPath); err != nil {
			logger.Warnf("journal delete %s: index prefix: %v", delPath, err)
		}
	}
	// Метка «битый» по удалённой записи снимается вместе с записью индекса
	// (время жизни метки, финальное интеграционное ревью D13): иначе метка
	// переживает файл — пересоздание пути под другим inode отказывало бы
	// дегидратации placeholder_broken до рестарта serve, а status показывал
	// бы «chunks missing» по живому файлу. Тот же предикат, что при старте
	// (pruneBroken) и при постановке новой метки (markPlaceholderBroken).
	p.pruneBroken()
	return nil
}

// decomposeDeleteDir — ENOTEMPTY: прямые потомки каталога (по индексу)
// ставятся в ГОЛОВУ очереди (исполнятся раньше родителя), родитель
// переносится в хвост (анти-livelock). Вызывается из executeDeleteOp — после
// identity-гарта op.Ino (переиспользованный путь снимается ДО декомпозиции,
// change cfapi-delete-dir-defer). Известных потомков нет, а каталог
// непуст (чужие записи от другого клиента, U17) — декомпозировать нечего:
// перманентное снятие С ПЕРВОГО ПРОХОДА, без бюджета попыток (маркер
// delete_dir_foreign_left; fix-ре-чек: иначе errNeedsDecompose без
// счётчиков ротаций давал горячий цикл без бэкофа — replayer долбил backend
// каждый цикл, сбрасывая паузу прочих). Чужие записи не удаляются; запись
// сохраняется — консистентно с fix-1.5; пересечение с U15/U16 помечено.
// Порядок детей — детерминированный (по пути): PathsInDir читает карту.
func (p *Provider) decomposeDeleteDir(op *JournalOp) error {
	if p.journal == nil {
		return permanentOpErrorf("directory %s not empty and journal is unavailable", op.Path)
	}
	var children []JournalOp
	if p.idx != nil {
		for _, ie := range p.idx.PathsInDir(op.Path) {
			if p.journal.HasPending(OpDelete, ie.Path) {
				continue // уже в очереди — PrependAll перенесёт в голову
			}
			children = append(children, JournalOp{Type: OpDelete, Path: ie.Path, Ino: ie.Ino})
		}
	}
	if len(children) == 0 {
		// Чужие записи (change cfapi-delete-dir-defer): терминально с первого
		// прохода — перманентное снятие без бюджета попыток (повтор не
		// изменит исход: известные потомки были бы декомпозированы), записи
		// неизвестные индексу не удаляются; различимый маркер для поиска по
		// таймлайну.
		return permanentOpErrorf("directory %s not empty; no known children (foreign entries); delete dropped [delete_dir_foreign_left]", op.Path)
	}
	sort.Slice(children, func(i, k int) bool { return children[i].Path < children[k].Path })
	p.journal.PrependAll(children)
	p.journal.RotateToTail(op.Key())
	return errNeedsDecompose
}

// executeRenameOp — повтор переименования: успех — индекс переносится на
// новый путь с пере-резолвом inode через backend Stat нового пути (rename
// в meta сохраняет inode — рассинхрон всё равно сверяется, design.md D5
// точка «Переименование файла/каталога»); каталог — пути потомков
// (RenamePrefix). ENOENT старой записи — снять (индекс чистится); занятая
// цель (ENOTEMPTY/EEXIST) — перманентный отказ (цель создана другим
// клиентом — повтор не изменит исход).
func (p *Provider) executeRenameOp(ctx context.Context, op *JournalOp) error {
	if op.Path == "/" || op.NewPath == "" || op.Path == "" {
		return permanentOpErrorf("invalid rename op %s -> %s", op.Path, op.NewPath)
	}
	mctx := meta.WrapWithCancel(ctx, uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	defer mctx.Cancel()
	// Old — существующая запись: путь по Ino из индекса (change
	// fix-cfapi-backend-path-case, задача 2.1: legacy lower-пути бьёт в
	// канонический регистр backend). New — НОВОЕ имя: как записано,
	// канонизация запрещена (design.md D2 — case-only rename иначе no-op).
	oldPath := p.backendPathOf(op.Path)
	eno := p.ibackend.Rename(mctx, oldPath, op.NewPath)
	if eno != 0 {
		if eno == syscall.ENOENT {
			// Ложный ENOENT (гонка: переименование успел исполнить другой
			// источник или запись появилась на новом пути) — цель существует,
			// индекс переносится, операция исполнена (fix-1.8: не сносить
			// валидную запись).
			if _, _, serr := p.ibackend.Stat(mctx, op.NewPath); serr == 0 {
				logger.Debugf("journal rename %s -> %s: ENOENT raced, target exists; keeping entry", oldPath, op.NewPath)
				if err := p.indexAfterBackendRename(mctx, oldPath, op.NewPath, op.Ino, op.IsDir); err != nil {
					return err
				}
				return nil
			}
			if op.Ino != 0 {
				if err := p.idx.Delete(op.Ino); err != nil {
					logger.Warnf("journal rename %s: index: %v", oldPath, err)
				}
			}
			if op.IsDir {
				if _, err := p.idx.DeletePrefix(oldPath); err != nil {
					logger.Warnf("journal rename %s: index prefix: %v", oldPath, err)
				}
			}
			return permanentOpErrorf("backend entry %s is gone; rename dropped", oldPath)
		}
		if permanentJournalErrno(eno) || eno == syscall.ENOTEMPTY || eno == syscall.EEXIST {
			return permanentOpErrorf("backend rename %s -> %s: %v", oldPath, op.NewPath, eno)
		}
		return eno
	}
	if err := p.indexAfterBackendRename(mctx, oldPath, op.NewPath, op.Ino, op.IsDir); err != nil {
		return err
	}
	return nil
}

// indexAfterBackendRename — проводка индекса после успешного backend
// rename (notify-путь и повтор журнала): inode нового пути пере-резолвится
// через backend Stat (пере-резолв, design.md D5); каталог — пути потомков.
func (p *Provider) indexAfterBackendRename(mctx meta.Context, oldFsPath, newFsPath string, ino uint64, isDir bool) error {
	actual := ino
	if got, _, serr := p.ibackend.Stat(mctx, newFsPath); serr == 0 {
		actual = got
	} else {
		logger.Debugf("journal rename %s: stat %s: %v (keeping known inode)", oldFsPath, newFsPath, serr)
	}
	if actual != ino {
		if err := p.idx.Delete(ino); err != nil {
			logger.Warnf("journal rename %s: index: %v", oldFsPath, err)
		}
	}
	if err := p.idx.Put(actual, newFsPath); err != nil {
		logger.Warnf("journal rename %s: index: %v", newFsPath, err)
	}
	if isDir {
		if _, err := p.idx.RenamePrefix(oldFsPath, newFsPath); err != nil {
			logger.Warnf("journal rename %s: index prefix: %v", oldFsPath, err)
		}
	}
	return nil
}

// indexAfterBackendDirRename — перенос записей индекса каталога oldRel и
// его потомков на префикс newRel (применитель событий DIR_MOVED,
// add-cfapi-events-consumer design.md D3/D5, задача 4.1; образец —
// indexAfterBackendRename выше). Локальный os.Rename каталога не меняет
// inode записей, поэтому пере-резолва через backend Stat нет: переносится
// сам каталог (включая его запись — семантика RenamePrefix) и все потомки.
// Отказ переноса не прерывает применителя (Warn, как у образца): рассинхрон
// индекса исправит следующая сверка.
func (p *Provider) indexAfterBackendDirRename(oldRel, newRel string) error {
	if _, err := p.idx.RenamePrefix(oldRel, newRel); err != nil {
		logger.Warnf("dir rename %s: index prefix: %v", oldRel, err)
	}
	return nil
}

// executeMkdirOp — повтор создания каталога (спека «Новый каталог» при
// недоступном hub): локальный каталог исчез или стал файлом — снятие
// (созданный в backend каталог остаётся осиротевшим до сверки — прототип);
// mkdir поверх существующей записи (EEXIST) — не ошибка ( adopting);
// конверсия локального каталога в плейсхолдер — с повтором (отказ сразу
// после создания отвергается фильтром с 0x8007017c — опыт этапа 5).
func (p *Provider) executeMkdirOp(ctx context.Context, op *JournalOp) error {
	if op.Path == "/" || op.Path == "" {
		return permanentOpErrorf("invalid mkdir op %s", op.Path)
	}
	local := localJoin(p.root, op.Path)
	if fi, err := os.Stat(local); err != nil {
		if os.IsNotExist(err) {
			return permanentOpErrorf("local dir %s is gone; mkdir dropped", op.Path)
		}
		return err
	} else if !fi.IsDir() {
		return permanentOpErrorf("local %s is not a directory anymore; mkdir dropped", op.Path)
	}
	return p.propagateDirCreate(ctx, op.Path)
}
