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

// Реестр битых плейсхолдеров (change fix-cfapi-fetch-fail-fast, design.md
// D8/D9): append-only JSONL `broken.journal` в каталоге состояния, формат —
// как у placeholders.journal/ops.journal (одна JSON-строка на запись,
// обрезанный хвост пропускается с предупреждением). Два писателя (serve и
// CLI --clear) не конфликтуют: обе стороны только дописывают строки в
// режиме append, файл не уменьшается; serve подчитывает прирост файла
// (Sync/SyncIfDue). Метка ставится только по доказанному отсутствию объекта
// данных; снимается свидетельством смены данных (revalidate, выгрузка),
// командой CLI или очисткой сирот (Prune). Без TTL: битые файлы не
// перепроверяются сами.
package cfprovider

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// BrokenJournalName — файл журнала меток в каталоге состояния.
const BrokenJournalName = "broken.journal"

const (
	brokenDetailMax          = 160         // руны в Detail метки и err= записи FETCH_JOB
	brokenSyncInterval       = time.Second // SyncIfDue — не чаще
	brokenRefusalLogInterval = time.Minute // окно Warn мгновенных отказов на inode
)

// BrokenReasonObjectMissing — причина метки: объекты данных отсутствуют
// в object storage (доказанный ответ на чтение).
const BrokenReasonObjectMissing = "chunks-missing"

// ErrBrokenReadOnly — операция записи над реестром, открытым только на чтение.
var ErrBrokenReadOnly = errors.New("cfprovider: broken registry is open read-only")

// BrokenMark — метка «плейсхолдер бит»: inode, fs-путь, причина, время
// постановки и строка-деталь (объект, статус из причины отказа).
type BrokenMark struct {
	Ino    uint64    `json:"ino"`
	Path   string    `json:"path"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
	Detail string    `json:"detail,omitempty"`
}

// brokenRecord — строка журнала. Метка: Ino и Path непусты, Clear ложен.
// Надгробие: Ino непуст, Path пуст — снять метку inode; Ino == 0, Path непуст —
// снять метку пути; Clear — снять все метки.
type brokenRecord struct {
	BrokenMark
	Clear bool `json:"clear,omitempty"`
}

// brokenEntry — метка в памяти + окно Warn отказов (не персистится).
type brokenEntry struct {
	BrokenMark
	lastWarn time.Time
}

// BrokenRegistry — метки битых плейсхолдеров: карты в памяти (по inode и по
// пути) + append-журнал. Потокобезопасен.
type BrokenRegistry struct {
	mu        sync.Mutex
	jPath     string
	file      *os.File // nil — чтение (LoadBrokenRegistry) или память; иначе O_APPEND
	readOnly  bool     // true — LoadBrokenRegistry: методы записи отвергаются
	byIno     map[uint64]brokenEntry
	byPath    map[string]uint64 // lower(path) → ino
	readOff   int64             // применённая часть журнала
	lastSync  time.Time
	syncEvery time.Duration    // SyncIfDue — не чаще (тесты: 0)
	syncErr   error            // липкая ошибка чтения журнала: держит fail-closed между вызовами, пока чтение не удастся
	logEvery  time.Duration    // окно NoteRefusal (дефолт brokenRefusalLogInterval)
	now       func() time.Time // тесты подменяют
}

// BrokenJournalPath — путь журнала меток в каталоге состояния.
func BrokenJournalPath(stateDir string) string {
	return filepath.Join(stateDir, BrokenJournalName)
}

// newBrokenRegistryMemory — реестр в памяти, без файла (Provider.New):
// тесты без state-dir не проверяют nil.
func newBrokenRegistryMemory() *BrokenRegistry {
	return &BrokenRegistry{
		byIno:     make(map[uint64]brokenEntry),
		byPath:    make(map[string]uint64),
		syncEvery: brokenSyncInterval,
		logEvery:  brokenRefusalLogInterval,
		now:       time.Now,
	}
}

// NewBrokenRegistry открывает (создаёт) каталог состояния, загружает журнал
// меток и открывает его на append: serve и CLI --clear. Оборванный при крахе
// хвост закрывается '\n' и принимается применённым: последующие Sync не
// перечитывают и не логируют его повторно (SyncIfDue — на каждом FETCH_DATA),
// а первая запись не склеивается с огрызком.
func NewBrokenRegistry(stateDir string) (*BrokenRegistry, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("cfprovider: state directory is empty")
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("cfprovider: create state dir %s: %w", stateDir, err)
	}
	r := newBrokenRegistryMemory()
	r.jPath = BrokenJournalPath(stateDir)
	applied, truncated, err := r.applyJournal(0)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(r.jPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cfprovider: open broken journal %s: %w", r.jPath, err)
	}
	r.readOff = r.closeTruncatedTail(f, truncated, applied)
	r.file = f
	return r, nil
}

// closeTruncatedTail закрывает оборванный крахом хвост журнала '\n' и
// принимает его применённым; возвращает позицию применённой части для
// readOff. Решение — по флагу truncated из applyJournal, а не по размеру
// файла: готовая запись, дописанная другим процессом в окно между чтением
// журнала и этой проверкой, полна — её применит следующий Sync, тогда как
// решение по размеру добавило бы пустую строку и перескочило бы чужую
// запись (метка жила бы до рестарта). Ошибки Stat/Write не глотаются —
// Warn; при отказе записи позиция остаётся на applied (повтор на Sync).
func (r *BrokenRegistry) closeTruncatedTail(f *os.File, truncated bool, applied int64) int64 {
	if !truncated {
		return applied
	}
	fi, err := f.Stat()
	if err != nil {
		logger.Warnf("broken journal %s: stat after truncated tail: %v", r.jPath, err)
		return applied
	}
	if _, err := f.Write([]byte{'\n'}); err != nil {
		logger.Warnf("broken journal %s: close truncated tail: %v", r.jPath, err)
		return applied
	}
	return fi.Size() + 1
}

// LoadBrokenRegistry читает журнал меток без права записи: отчёты и
// подсистемы движка (дегидрация). Отсутствующий журнал — пустой реестр.
func LoadBrokenRegistry(stateDir string) (*BrokenRegistry, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("cfprovider: state directory is empty")
	}
	r := newBrokenRegistryMemory()
	r.readOnly = true
	r.jPath = BrokenJournalPath(stateDir)
	if _, err := os.Stat(r.jPath); os.IsNotExist(err) {
		return r, nil
	}
	applied, truncated, err := r.applyJournal(0)
	if err != nil {
		return nil, err
	}
	_ = truncated // read-only: хвост не закрываем, readOff — последняя полная строка
	r.readOff = applied
	return r, nil
}

// applyJournal дочитывает журнал с позиции from и применяет записи; возвращает
// позицию применённого хвоста и признак оборванной последней строки (обрезка
// пропускается с предупреждением). Обрезка/невалидная JSON — skip, не ошибка:
// журнал append-only, падение могло оборвать последнюю строку.
func (r *BrokenRegistry) applyJournal(from int64) (applied int64, truncated bool, err error) {
	f, err := os.Open(r.jPath)
	if err != nil {
		if os.IsNotExist(err) {
			return from, false, nil
		}
		return from, false, fmt.Errorf("cfprovider: open broken journal %s: %w", r.jPath, err)
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, false, fmt.Errorf("cfprovider: seek broken journal %s: %w", r.jPath, err)
	}
	reader := bufio.NewReader(f)
	applied = from
	line := 0
	for {
		raw, err := reader.ReadBytes('\n')
		if len(raw) == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return applied, truncated, fmt.Errorf("cfprovider: read broken journal %s: %w", r.jPath, err)
		}
		line++
		complete := err == nil
		trimmed := strings.TrimRight(string(raw), "\r\n")
		if trimmed == "" {
			if complete {
				applied += int64(len(raw))
				continue
			}
			truncated = true
			break
		}
		var rec brokenRecord
		mErr := json.Unmarshal([]byte(trimmed), &rec)
		if mErr != nil || !rec.valid() {
			if !complete {
				// хвост без '\n' мог быть оборван на середине записи
				logger.Warnf("broken journal %s: tail line %d is incomplete, skipping", r.jPath, line)
				truncated = true
				break
			}
			logger.Warnf("broken journal %s line %d is not a valid record, skipping: %v", r.jPath, line, mErr)
			applied += int64(len(raw))
			continue
		}
		if !complete {
			logger.Warnf("broken journal %s: tail line %d has no newline, skipping", r.jPath, line)
			truncated = true
			break
		}
		r.applyRecord(rec)
		applied += int64(len(raw))
	}
	return applied, truncated, nil
}

// valid — запись журнала имеет осмысленное содержимое.
func (rec *brokenRecord) valid() bool {
	if rec.Clear {
		return true
	}
	return rec.Ino != 0 && rec.Path != ""
}

// applyRecord применяет одну запись журнала к картам (без записи в файл).
func (r *BrokenRegistry) applyRecord(rec brokenRecord) {
	if rec.Clear {
		switch {
		case rec.Ino != 0:
			r.removeInoLocked(rec.Ino)
		case rec.Path != "":
			r.removePathLocked(rec.Path)
		default:
			r.byIno = make(map[uint64]brokenEntry)
			r.byPath = make(map[string]uint64)
		}
		return
	}
	// метка: уже стоящей метки не меняет — Since первой постановки сохраняется
	if _, ok := r.byIno[rec.Ino]; ok {
		return
	}
	r.byIno[rec.Ino] = brokenEntry{BrokenMark: rec.BrokenMark}
	r.byPath[strings.ToLower(rec.Path)] = rec.Ino
}

// removeInoLocked снимает метку inode из обеих карт (блокировка снаружи).
func (r *BrokenRegistry) removeInoLocked(ino uint64) {
	entry, ok := r.byIno[ino]
	if !ok {
		return
	}
	delete(r.byIno, ino)
	delete(r.byPath, strings.ToLower(entry.Path))
}

// removePathLocked снимает метку пути из обеих карт (блокировка снаружи).
func (r *BrokenRegistry) removePathLocked(path string) {
	ino, ok := r.byPath[strings.ToLower(path)]
	if !ok {
		return
	}
	delete(r.byPath, strings.ToLower(path))
	delete(r.byIno, ino)
}

// LookupIno возвращает метку inode.
func (r *BrokenRegistry) LookupIno(ino uint64) (BrokenMark, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.byIno[ino]
	if !ok {
		return BrokenMark{}, false
	}
	return entry.BrokenMark, true
}

// LookupPath возвращает метку по fs-пути (без учёта регистра).
func (r *BrokenRegistry) LookupPath(path string) (BrokenMark, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ino, ok := r.byPath[strings.ToLower(path)]
	if !ok {
		return BrokenMark{}, false
	}
	entry, ok := r.byIno[ino]
	if !ok {
		return BrokenMark{}, false
	}
	return entry.BrokenMark, true
}

// List возвращает все метки, отсортированные по Path.
func (r *BrokenRegistry) List() []BrokenMark {
	r.mu.Lock()
	defer r.mu.Unlock()
	marks := make([]BrokenMark, 0, len(r.byIno))
	for _, entry := range r.byIno {
		marks = append(marks, entry.BrokenMark)
	}
	sort.Slice(marks, func(i, j int) bool { return marks[i].Path < marks[j].Path })
	return marks
}

// Len — число меток.
func (r *BrokenRegistry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byIno)
}

// append записывает строку в журнал; ошибка возвращается вызывающему —
// состояние в памяти не откатывается (провайдер логирует «mark not persisted»).
func (r *BrokenRegistry) append(rec brokenRecord) error {
	if r.file == nil {
		return nil // реестр в памяти: журнала нет
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("cfprovider: encode broken record: %w", err)
	}
	if _, err := r.file.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("cfprovider: append broken journal %s: %w", r.jPath, err)
	}
	return nil
}

// Mark ставит метку: false — метка уже была (Since первой постановки
// сохраняется, строка в журнал не пишется). Отказ записи в журнал не снимает
// метку из памяти. Метка без inode или пути отвергается: загрузка отбрасывает
// такие строки как невалидные — писать их в журнал нельзя.
func (r *BrokenRegistry) Mark(m BrokenMark) (bool, error) {
	if r.readOnly {
		return false, ErrBrokenReadOnly
	}
	if m.Ino == 0 || m.Path == "" {
		return false, fmt.Errorf("cfprovider: invalid broken mark: ino and path are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byIno[m.Ino]; ok {
		return false, nil
	}
	if err := r.append(brokenRecord{BrokenMark: m}); err != nil {
		r.byIno[m.Ino] = brokenEntry{BrokenMark: m}
		r.byPath[strings.ToLower(m.Path)] = m.Ino
		return true, err
	}
	r.byIno[m.Ino] = brokenEntry{BrokenMark: m}
	r.byPath[strings.ToLower(m.Path)] = m.Ino
	return true, nil
}

// ClearIno снимает метку inode: false — метки не было (no-op без записи).
func (r *BrokenRegistry) ClearIno(ino uint64) (bool, error) {
	if r.readOnly {
		return false, ErrBrokenReadOnly
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byIno[ino]; !ok {
		return false, nil
	}
	if err := r.append(brokenRecord{BrokenMark: BrokenMark{Ino: ino}, Clear: true}); err != nil {
		r.removeInoLocked(ino)
		return true, err
	}
	r.removeInoLocked(ino)
	return true, nil
}

// ClearPath снимает метку пути (без учёта регистра): false — метки не было.
func (r *BrokenRegistry) ClearPath(path string) (bool, error) {
	if r.readOnly {
		return false, ErrBrokenReadOnly
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.byPath[strings.ToLower(path)]; !ok {
		return false, nil
	}
	if err := r.append(brokenRecord{BrokenMark: BrokenMark{Path: path}, Clear: true}); err != nil {
		r.removePathLocked(path)
		return true, err
	}
	r.removePathLocked(path)
	return true, nil
}

// Реализация стыка примитива дегидратации (dehydrate.go, design.md D13).
var _ dehydrateBlocker = (*BrokenRegistry)(nil)

// Blocked — реализация стыка dehydrateBlocker: цель с меткой не дегидрируется.
// fsPath — путь цели в стиле fs (DehydrateTarget.FsPath: классификация строит
// его через DehydrateFsPath(root, localPath)) и приходит с регистром как на
// диске — не канонический путь индекса, поэтому поиск строго регистронезависимый
// (LookupPath). nil-реестр — не blocked (ops без реестра не блокируют цели).
func (r *BrokenRegistry) Blocked(fsPath string) (reason string, blocked bool) {
	if r == nil {
		return "", false
	}
	if _, ok := r.LookupPath(fsPath); ok {
		return DehydrateCodePlaceholderBroken, true
	}
	return "", false
}

// ClearAll снимает все метки; возвращает число снятых.
func (r *BrokenRegistry) ClearAll() (int, error) {
	if r.readOnly {
		return 0, ErrBrokenReadOnly
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.byIno) == 0 {
		return 0, nil
	}
	n := len(r.byIno)
	if err := r.append(brokenRecord{Clear: true}); err != nil {
		r.byIno = make(map[uint64]brokenEntry)
		r.byPath = make(map[string]uint64)
		return n, err
	}
	r.byIno = make(map[uint64]brokenEntry)
	r.byPath = make(map[string]uint64)
	return n, nil
}

// Sync применяет прирост журнала (записи другого процесса — CLI --clear):
// чтение доступно и read-only реестрам — вызов идёт из Blocked на пути
// CLI-дегидратации (cmd/clouddrive.go, cloudDriveDehydrateOps.Blocked, там же
// SyncIfDue; design.md D8/D13). Размер больше applied — дочитать с applied;
// размер меньше — перечитать целиком; файл отсутствует — no-op. Ошибка Stat —
// no-op. Read-only реестр файл не изменяет: закрытие оборванного хвоста
// делает только реестр записи при открытии (closeTruncatedTail). Ошибка
// чтения запоминается (липкая syncErr): SyncIfDue возвращает её и между
// due-вызовами — fail-closed держится, пока чтение не удастся; успешное
// чтение прироста сбрасывает липкую ошибку.
func (r *BrokenRegistry) Sync() error {
	if r.jPath == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, err := os.Stat(r.jPath)
	if err != nil {
		return nil // файл мог быть снят сменой видения — не ошибка
	}
	from := r.readOff
	if fi.Size() < from {
		from = 0 // файл усечён/пересоздан — перечитать целиком
	}
	if fi.Size() == from {
		return nil
	}
	applied, _, err := r.applyJournal(from)
	if err != nil {
		r.stickySyncErr(err)
		return err
	}
	r.readOff = applied
	r.syncErr = nil // успешное чтение прироста — липкая ошибка сброшена
	return nil
}

// stickySyncErr запоминает ошибку чтения журнала (вызывается из Sync под
// r.mu): Warn один раз на эпизод — первая ошибка после успешного чтения,
// повторные — Debug, чтобы под длительной блокировкой журнала не было Warn
// на каждую цель.
func (r *BrokenRegistry) stickySyncErr(err error) {
	if r.syncErr == nil {
		logger.Warnf("broken journal %s: sync failed: %v", r.jPath, err)
	} else {
		logger.Debugf("broken journal %s: sync still failing: %v", r.jPath, err)
	}
	r.syncErr = err
}

// SyncIfDue — Sync не чаще syncEvery (подхват надгробий CLI на пути запроса
// файла: только при обращении к меткам, без фонового опроса; чтение — и для
// read-only реестров). Липкая ошибка чтения (syncErr) возвращается и между
// due-вызовами: fail-closed держится на каждом вызове, пока чтение не
// удастся; частота чтений serve не меняется (lastSync при ошибке не
// сбрасывается).
func (r *BrokenRegistry) SyncIfDue() error {
	if r.jPath == "" {
		return nil
	}
	r.mu.Lock()
	now := r.now()
	due := r.syncEvery == 0 || r.lastSync.IsZero() || now.Sub(r.lastSync) >= r.syncEvery
	if due {
		r.lastSync = now
	}
	sticky := r.syncErr
	r.mu.Unlock()
	if !due {
		return sticky
	}
	return r.Sync()
}

// Prune снимает метки, для которых alive(ino) ложен, надгробиями по inode
// (сироты: inode исчез из индекса). Возвращает число снятых.
func (r *BrokenRegistry) Prune(alive func(ino uint64) bool) (int, error) {
	if r.readOnly {
		return 0, ErrBrokenReadOnly
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var dead []uint64
	for ino := range r.byIno {
		if !alive(ino) {
			dead = append(dead, ino)
		}
	}
	sort.Slice(dead, func(i, j int) bool { return dead[i] < dead[j] })
	for _, ino := range dead {
		if err := r.append(brokenRecord{BrokenMark: BrokenMark{Ino: ino}, Clear: true}); err != nil {
			r.removeInoLocked(ino)
			continue
		}
		r.removeInoLocked(ino)
	}
	return len(dead), nil
}

// NoteRefusal —true, если мгновенный отказ inode логируется на Warn сейчас
// (окно logEvery на inode); записывает время окна. Прочие отказы — Debug.
func (r *BrokenRegistry) NoteRefusal(ino uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.byIno[ino]
	if !ok {
		return false
	}
	now := r.now()
	if !entry.lastWarn.IsZero() && now.Sub(entry.lastWarn) < r.logEvery {
		return false
	}
	entry.lastWarn = now
	r.byIno[ino] = entry
	return true
}

// Close закрывает журнал.
func (r *BrokenRegistry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	if err != nil {
		return fmt.Errorf("cfprovider: close broken journal %s: %w", r.jPath, err)
	}
	return nil
}

// clearBrokenMark — снятие метки свидетельством смены данных (обновление до
// серверной версии, успешная выгрузка); отказ журнала — только в лог.
func (p *Provider) clearBrokenMark(ino uint64, point string) {
	if p.broken == nil || ino == 0 {
		return
	}
	if _, err := p.broken.ClearIno(ino); err != nil {
		logger.Warnf("%s: clear broken mark (inode %d): %v", point, ino, err)
	}
}

// pruneBroken — снять метки, чей inode больше не в индексе (без обращений
// к meta). Вызывается при старте провайдера и при постановке новой метки.
func (p *Provider) pruneBroken() {
	if p.broken == nil || p.idx == nil {
		return
	}
	if n, err := p.broken.Prune(func(ino uint64) bool {
		_, ok := p.idx.Path(ino)
		return ok
	}); err != nil {
		logger.Warnf("broken registry prune: %v", err)
	} else if n > 0 {
		logger.Debugf("broken registry: pruned %d marks of unknown inodes", n)
	}
}
