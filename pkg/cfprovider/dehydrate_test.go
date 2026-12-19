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

// Тесты примитива дегидратации на фейковых DehydrateOps (change
// add-cfapi-dehydrate-primitive, задачи 2.4 и 3.2-3.6; контракты спеки
// domain-cfapi-provider): отказ без мутаций при недоказанной синхронности,
// перечитывание состояния на эксклюзивном хендле и busy-бюджет, порядок
// обновления плейсхолдера, снятие pin после гейтов, конвертация
// деградировавшей записи, верификация эффекта по пост-опросу, отсутствие
// delete/rename-вызовов, грамматика фатальной строки, чтение журнала
// операций. FakeDehydrateOps переиспользуется dehydrate_cli_test.go.
//
// mutate_test_job_number: 4
package cfprovider

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// Атрибуты для фейков: обычный файл, reparse-запись, деградировавший
// (RECALL|OFFLINE без pin-битов), плейсхолдер в эффективном представлении
// (RECALL|UNPINNED — REPARSE_POINT фильтр стрипует, комментарий Repair).
var (
	fakeAttrPlain    = uint32(0x20)
	fakeAttrReparse  = uint32(windows.FILE_ATTRIBUTE_REPARSE_POINT)
	fakeAttrDegraded = uint32(windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS | 0x1000)
	fakeAttrHydrated = uint32(windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS | fileAttrUnpinned)
	// fakeSharingHR — HRESULT_FROM_WIN32(ERROR_SHARING_VIOLATION); значение
	// не представимо в int32 константой — считается в рантайме из uint32.
	fakeSharingWin32 = uint32(0x80070020)
	fakeSharingHR    = cfapi.HRESULT(int32(fakeSharingWin32))
	// fakeUnreadableHR — HRESULT_FROM_WIN32(0x8007017C,
	// ERROR_CLOUD_FILE_INVALID_REQUEST): нечитаемое состояние плейсхолдера
	// сразу после update (факт 3 стенда 19.12.2026, design.md D3 change
	// fix-cfapi-dehydrate-lazy-open).
	fakeUnreadableWin32 = uint32(0x8007017C)
	fakeUnreadableHR    = cfapi.HRESULT(int32(fakeUnreadableWin32))
	testMtime           = time.Unix(1700000000, 123456789)
)

// dehydrateStdInfo — STANDARD-запись с хвостом identity в одном буфере
// (модель ответа CfGetPlaceholderInfo: структура и хвост — одна память, как
// stdInfoWithIdentity в pkg/cfapi; собственное имя — у существующих
// fakeStdInfo/fakeStdInfoWithIdentity другая поверхность: без длины
// identity и ModifiedDataSize).
func dehydrateStdInfo(identity []byte, pinState, inSyncState uint32, onDisk, modified int64) *cfapi.CFPlaceholderStandardInfo {
	buf := make([]byte, unsafe.Sizeof(cfapi.CFPlaceholderStandardInfo{})+uintptr(len(identity)))
	info := (*cfapi.CFPlaceholderStandardInfo)(unsafe.Pointer(&buf[0]))
	info.FileIdentityLength = uint32(len(identity))
	if len(identity) > 0 {
		tail := unsafe.Slice(&info.FileIdentity[0], len(identity))
		copy(tail, identity)
	}
	info.PinState = pinState
	info.InSyncState = inSyncState
	info.OnDiskDataSize = onDisk
	info.ModifiedDataSize = modified
	return info
}

// fakeInoIdentity — identity 8 байт LE inode.
func fakeInoIdentity(ino uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, ino)
	return b
}

// fakeDehydrateFile — модель записи для fakeDehydrateOps: наблюдение
// (атрибуты/размер/mtime/тип), STANDARD-ответ по пути (ph == nil — не
// плейсхолдер, phErr — жёсткая ошибка запроса) и снимок на гейт-хендле
// (snap == nil — тот же ph; snapErr — ошибка снимка).
type fakeDehydrateFile struct {
	attrs          uint32
	size           int64
	mtime          time.Time
	isDir          bool
	ph             *cfapi.CFPlaceholderStandardInfo
	phErr          error
	snap           *cfapi.CFPlaceholderStandardInfo
	snapErr        error
	updateErr      error                            // отказ обновления ЭТОЙ записи (глобальный — ops.updateErr)
	postConvert    *cfapi.CFPlaceholderStandardInfo // состояние после успешной конвертации
	forceNilInfo   bool                             // нарушение контракта StandardInfo: (nil, true, nil)
	forceNilSnap   bool                             // нарушение контракта Snapshot: (nil, nil)
	postUpdateNil  bool                             // после успешного update STANDARD по пути — (nil, true, nil)
	postConvertNil bool                             // после успешной конвертации STANDARD — (nil, true, nil)
	// Ручки пост-опроса (design.md D3 change fix-cfapi-dehydrate-lazy-open):
	// применяются StandardInfo ПОСЛЕ успешного update этой записи.
	postUnreadableReads        int  // столько пост-чтений отвечают ошибкой нечитаемости
	postUnreadableForever      bool // все пост-чтения нечитаемы
	postUnreadableAfterUpdates int  // номер update, с которого все пост-чтения нечитаемы (0 — выключено, 1 — с первого)
	postNotInSync              bool // после update запись дегидрирована, но не in sync
	postDirty                  bool // после update запись гидратирована с ModifiedDataSize > 0
	postNotPlaceholder         bool // после update by-path чтение отвечает «не плейсхолдер»
}

// fakeDehydrateOps — подменный DehydrateOps: записи в карте, индекс и
// pending в картах, листинг backend в карте, журнал вызовов (ТОЛЬКО
// операции файловой системы/фильтра — HasPendingOp читает карту в памяти
// и в журнал не попадает), счётчик хендлов гейта, поведение открытия
// (busyLeft попыток sharing violation, openHardErr — иная ошибка).
type fakeDehydrateOps struct {
	mu            sync.Mutex
	files         map[string]*fakeDehydrateFile
	index         map[string]uint64 // локальный путь → inode (нет — not_in_index)
	indexPaths    map[uint64]string // inode → канонический путь (стиль fs)
	realIndex     *Index            // реальный read-only индекс (TestRunDehydrateStateDirUntouched); приоритет перед index
	fsRoot        string            // корень дерева для пересчёта пути в стиль fs (с realIndex)
	pending       map[string]bool   // lower(fsPath) → true
	backend       map[string][]BackendEntry
	backendErr    map[string]error
	journal       []string
	gateSeq       int
	updateGates   []int          // хендлы, на которых выполнялся update
	updateCounts  map[string]int // успешных update по пути (ручки пост-опроса)
	postReads     map[string]int // by-path STANDARD-чтений после последнего успешного update
	unpins        []string
	converts      []string
	convertFlags  []uint32
	convertIdent  []byte
	busyLeft      int
	openHardErr   error
	unpinErr      error
	updateErr     error
	convertErr    error
	noEffect      bool // update успешен, состояние не меняется (но-оп платформы)
	hangPath      string
	hangCh        chan struct{}
	onSnapshot    func(path string) // хук снимка (отмена ctx)
	onPostRead    func()            // хук by-path чтения ПОСЛЕ успешного update (отмена прогона/истечение бюджета цели на границе опроса и повтора); вызывается синхронно под мьютексом фейка — замыкания не должны обращаться к ops
	onBackendList func(dir string)  // хук листинга backend (дрейф записи во время листинга)
}

func newFakeDehydrateOps() *fakeDehydrateOps {
	return &fakeDehydrateOps{
		files:        map[string]*fakeDehydrateFile{},
		index:        map[string]uint64{},
		indexPaths:   map[uint64]string{},
		pending:      map[string]bool{},
		backend:      map[string][]BackendEntry{},
		backendErr:   map[string]error{},
		updateCounts: map[string]int{},
		postReads:    map[string]int{},
		hangCh:       make(chan struct{}),
	}
}

func (f *fakeDehydrateOps) addFile(path string, e fakeDehydrateFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = &e
}

func (f *fakeDehydrateOps) Lstat(path string) (uint32, int64, time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal = append(f.journal, "lstat "+path)
	e, ok := f.files[path]
	if !ok {
		return 0, 0, time.Time{}, false, os.ErrNotExist
	}
	return e.attrs, e.size, e.mtime, e.isDir, nil
}

func (f *fakeDehydrateOps) StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal = append(f.journal, "standard_info "+path)
	e, ok := f.files[path]
	if !ok {
		return nil, false, os.ErrNotExist
	}
	if e.phErr != nil {
		return nil, false, e.phErr
	}
	if e.forceNilInfo {
		// Нарушение контракта DehydrateOps — модель защитной проверки
		// примитива (isPlaceholder == true при info == nil).
		return nil, true, nil
	}
	if n := f.updateCounts[path]; n > 0 && e.ph != nil {
		// Ручки пост-опроса (design.md D3 change fix-cfapi-dehydrate-lazy-open):
		// by-path STANDARD-чтения после успешного update этой записи.
		f.postReads[path]++
		if hook := f.onPostRead; hook != nil {
			hook()
		}
		id := append([]byte(nil), e.ph.FileIdentityBytes()...)
		switch {
		case e.postUnreadableAfterUpdates >= 1 && n >= e.postUnreadableAfterUpdates,
			e.postUnreadableForever,
			e.postUnreadableReads > 0 && f.postReads[path] <= e.postUnreadableReads:
			return nil, false, &cfapi.HRESULTError{Call: "CfGetPlaceholderInfo", Code: fakeUnreadableHR}
		case e.postNotInSync:
			// Дегидрирована (OnDiskDataSize == 0), но не in sync.
			return dehydrateStdInfo(id, e.ph.PinState, cfapi.InSyncStateNotInSync, 0, 0), true, nil
		case e.postDirty:
			// Гидратирована (данные на диске) с нетрекнутой правкой.
			return dehydrateStdInfo(id, e.ph.PinState, cfapi.InSyncStateInSync, e.size, 10), true, nil
		case e.postNotPlaceholder:
			return nil, false, nil
		}
	}
	if e.ph == nil {
		return nil, false, nil
	}
	return e.ph, true, nil
}

func (f *fakeDehydrateOps) LookupIndex(path string) (uint64, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal = append(f.journal, "lookup_index "+path)
	if f.realIndex != nil {
		fsPath := DehydrateFsPath(f.fsRoot, path)
		ino, ok := f.realIndex.LookupPath(fsPath)
		if !ok {
			return 0, "", false, nil
		}
		canonical, _ := f.realIndex.Path(ino)
		return ino, canonical, true, nil
	}
	ino, ok := f.index[path]
	if !ok {
		return 0, "", false, nil
	}
	return ino, f.indexPaths[ino], true, nil
}

func (f *fakeDehydrateOps) HasPendingOp(fsPath string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.pending[strings.ToLower(fsPath)]
	return ok
}

func (f *fakeDehydrateOps) BackendList(ctx context.Context, dir string) ([]BackendEntry, error) {
	f.mu.Lock()
	f.journal = append(f.journal, "backend_list "+dir)
	hook := f.onBackendList
	f.mu.Unlock()
	if hook != nil {
		hook(dir) // дрейф записи во время листинга (модель TOCTOU-окна)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.backendErr[dir]; err != nil {
		return nil, err
	}
	return append([]BackendEntry(nil), f.backend[dir]...), nil
}

func (f *fakeDehydrateOps) OpenGate(path string) (DehydrateGate, error) {
	f.mu.Lock()
	f.journal = append(f.journal, "open_gate "+path)
	if f.openHardErr != nil {
		err := f.openHardErr
		f.mu.Unlock()
		return nil, err
	}
	if f.busyLeft > 0 {
		f.busyLeft--
		f.mu.Unlock()
		return nil, &cfapi.HRESULTError{Call: "CfOpenFileWithOplock", Code: fakeSharingHR}
	}
	f.gateSeq++
	g := &fakeDehydrateGate{ops: f, path: path, handle: f.gateSeq}
	f.mu.Unlock()
	return g, nil
}

func (f *fakeDehydrateOps) Convert(path string, identity []byte, flags uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal = append(f.journal, fmt.Sprintf("convert %s flags=0x%x", path, flags))
	f.converts = append(f.converts, path)
	f.convertFlags = append(f.convertFlags, flags)
	f.convertIdent = append([]byte(nil), identity...)
	if f.convertErr != nil {
		return f.convertErr
	}
	if e := f.files[path]; e != nil {
		switch {
		case e.postConvertNil:
			// Дрейф пост-снимка: STANDARD по пути после конвертации —
			// (nil, true, nil).
			e.ph = nil
			e.forceNilInfo = true
		case e.postConvert != nil:
			e.ph = e.postConvert
		default:
			e.ph = dehydrateStdInfo(identity, cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 0, 0)
		}
	}
	return nil
}

// calls — снимок журнала вызовов.
func (f *fakeDehydrateOps) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.journal...)
}

// verbs — глаголы журнала в порядке вызовов.
func (f *fakeDehydrateOps) verbs() []string {
	calls := f.calls()
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		if i := strings.IndexByte(c, ' '); i >= 0 {
			out = append(out, c[:i])
		}
	}
	return out
}

// mutationPaths — пути мутационных вызовов (открытие/снимок/снятие pin/
// обновление/конвертация) в порядке вызовов; путь — токен между глаголом и
// необязательным хвостом полей (convert … flags=0x…).
func (f *fakeDehydrateOps) mutationPaths() []string {
	var out []string
	for _, c := range f.calls() {
		i := strings.IndexByte(c, ' ')
		if i < 0 {
			continue
		}
		verb, rest := c[:i], c[i+1:]
		switch verb {
		case "open_gate", "snapshot", "unpin", "update":
			out = append(out, rest)
		case "convert":
			if j := strings.LastIndex(rest, " flags="); j >= 0 {
				rest = rest[:j]
			}
			out = append(out, rest)
		}
	}
	return out
}

func (f *fakeDehydrateOps) countVerbs(verb string) int {
	n := 0
	for _, v := range f.verbs() {
		if v == verb {
			n++
		}
	}
	return n
}

// verbsAfterLastClose — глаголы журнала после последнего close (пост-опрос
// по пути после обновления; проверка бюджета опроса design.md D3/D6).
func (f *fakeDehydrateOps) verbsAfterLastClose() []string {
	verbs := f.verbs()
	for i := len(verbs) - 1; i >= 0; i-- {
		if verbs[i] == "close" {
			return verbs[i+1:]
		}
	}
	return nil
}

// fakeDehydrateGate — подменный DehydrateGate: снимок берётся из записи,
// unpin/update пишутся в журнал; успешный update переводит запись в
// дегидратированное состояние (in-sync, OnDiskDataSize == 0) — если
// noEffect не выставлен (но-оп платформы №2).
type fakeDehydrateGate struct {
	ops    *fakeDehydrateOps
	path   string
	handle int
}

func (g *fakeDehydrateGate) Snapshot() (*cfapi.CFPlaceholderStandardInfo, error) {
	g.ops.mu.Lock()
	g.ops.journal = append(g.ops.journal, "snapshot "+g.path)
	e := g.ops.files[g.path]
	hook := g.ops.onSnapshot
	hang := g.ops.hangPath == g.path
	hangCh := g.ops.hangCh
	g.ops.mu.Unlock()
	if hook != nil {
		hook(g.path)
	}
	if hang {
		<-hangCh // вызов не возвращается (застрявший syscall фильтра)
	}
	g.ops.mu.Lock()
	defer g.ops.mu.Unlock()
	if e == nil {
		return nil, os.ErrNotExist
	}
	if e.snapErr != nil {
		return nil, e.snapErr
	}
	if e.forceNilSnap {
		// Нарушение контракта DehydrateGate — модель защитной проверки
		// примитива (nil без ошибки).
		return nil, nil
	}
	if e.snap != nil {
		return e.snap, nil
	}
	return e.ph, nil
}

func (g *fakeDehydrateGate) SetUnpinned() error {
	g.ops.mu.Lock()
	defer g.ops.mu.Unlock()
	g.ops.journal = append(g.ops.journal, "unpin "+g.path)
	g.ops.unpins = append(g.ops.unpins, g.path)
	return g.ops.unpinErr
}

func (g *fakeDehydrateGate) UpdateDehydrate() error {
	g.ops.mu.Lock()
	defer g.ops.mu.Unlock()
	g.ops.journal = append(g.ops.journal, "update "+g.path)
	g.ops.updateGates = append(g.ops.updateGates, g.handle)
	if err := g.ops.updateErr; err != nil {
		return err
	}
	if e := g.ops.files[g.path]; e != nil && e.updateErr != nil {
		return e.updateErr
	}
	// Успешный update: окно пост-опроса этой записи открывается заново
	// (design.md D3 — ручки применяются к чтениям после КАЖДОГО update).
	g.ops.updateCounts[g.path]++
	g.ops.postReads[g.path] = 0
	if !g.ops.noEffect {
		if e := g.ops.files[g.path]; e != nil && e.ph != nil {
			if e.postUpdateNil {
				// Дрейф пост-снимка: STANDARD по пути после update —
				// (nil, true, nil); снимок гейта (e.snap) остаётся валидным.
				e.ph = nil
				e.forceNilInfo = true
			} else {
				// Дегидратация: данные отброшены, запись in-sync (identity та же).
				id := append([]byte(nil), e.ph.FileIdentityBytes()...)
				e.ph = dehydrateStdInfo(id, e.ph.PinState, cfapi.InSyncStateInSync, 0, 0)
			}
		}
	}
	return nil
}

func (g *fakeDehydrateGate) Close() {
	g.ops.mu.Lock()
	defer g.ops.mu.Unlock()
	g.ops.journal = append(g.ops.journal, "close "+g.path)
}

// hydratedPh — STANDARD-ответ гидратированного in-sync плейсхолдера с
// identity inode (класс P, гейты проходят).
func hydratedPh(ino uint64, pinState uint32) *cfapi.CFPlaceholderStandardInfo {
	return dehydrateStdInfo(fakeInoIdentity(ino), pinState, cfapi.InSyncStateInSync, 100, 0)
}

// newPFake — фейк с одной записью класса P: гидратированный in-sync
// плейсхолдер /t/a.bin, известный индексу (inode 42).
func newPFake() (*fakeDehydrateOps, string) {
	ops := newFakeDehydrateOps()
	const path = `C:\t\a.bin`
	ops.addFile(path, fakeDehydrateFile{attrs: fakeAttrHydrated, size: 100, mtime: testMtime, ph: hydratedPh(42, cfapi.PinStateUnpinned)})
	ops.index[path] = 42
	ops.indexPaths[42] = "/t/a.bin"
	return ops, path
}

// newGFake — фейк с одной записью класса G: деградировавший plain-with-holes
// /t/a.bin, известный индексу (inode 42), равный записи backend строго.
func newGFake() (*fakeDehydrateOps, string) {
	ops := newFakeDehydrateOps()
	const path = `C:\t\a.bin`
	ops.addFile(path, fakeDehydrateFile{attrs: fakeAttrDegraded, size: 100, mtime: testMtime})
	ops.index[path] = 42
	ops.indexPaths[42] = "/t/a.bin"
	ops.backend["/t"] = []BackendEntry{{Name: "a.bin", Inode: 42, Size: 100, MtimeSec: testMtime.Unix(), MtimeNsec: uint32(testMtime.Nanosecond())}}
	return ops, path
}

func pTarget(path string) DehydrateTarget {
	return DehydrateTarget{Path: path, FsPath: "/t/a.bin", Class: DehydrateClassPlaceholder, Attrs: fakeAttrHydrated, Size: 100, Mtime: testMtime}
}

func gTarget(path string) DehydrateTarget {
	return DehydrateTarget{Path: path, FsPath: "/t/a.bin", Class: DehydrateClassDegraded, Attrs: fakeAttrDegraded, Size: 100, Mtime: testMtime}
}

// TestLoadPendingOpPaths — задача 2.4: файла нет — пустой набор и файл не
// создан; оборванная последняя строка пропускается; ключи в нижнем
// регистре; строки с квитанцией (Flushed) тоже ожидающие; содержимое файла
// не изменено (чтение — openOpsJournalShared, только чтение, I5).
func TestLoadPendingOpPaths(t *testing.T) {
	dir := t.TempDir()
	pending, err := LoadPendingOpPaths(dir)
	if err != nil {
		t.Fatalf("LoadPendingOpPaths без файла: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("набор без файла не пуст: %v", pending)
	}
	if _, serr := os.Stat(filepath.Join(dir, opsJournalName)); !os.IsNotExist(serr) {
		t.Fatalf("файл журнала создан чтением: %v", serr)
	}

	content := `{"type":"upload","path":"/Docs/Big.psd","ts":1}
{"type":"delete","path":"/Tmp/x","ts":2}
{"type":"upload","path":"/Docs/Flushed.psd","size":10,"src_mtime_ns":17,"flushed":true,"ts":3}
{"type":"upload","path":"/Partial`
	jPath := filepath.Join(dir, opsJournalName)
	if werr := os.WriteFile(jPath, []byte(content), 0o644); werr != nil {
		t.Fatalf("WriteFile: %v", werr)
	}
	before, rerr := os.ReadFile(jPath)
	if rerr != nil {
		t.Fatalf("ReadFile: %v", rerr)
	}
	pending, err = LoadPendingOpPaths(dir)
	if err != nil {
		t.Fatalf("LoadPendingOpPaths: %v", err)
	}
	if !pending["/docs/big.psd"] {
		t.Errorf("ключ /docs/big.psd в нижнем регистре отсутствует: %v", pending)
	}
	if !pending["/tmp/x"] {
		t.Errorf("ключ /tmp/x отсутствует: %v", pending)
	}
	// Строка с квитанцией (Flushed) — тоже ожидающая операция (финализация
	// не доведена; отфильтрованная метка скрыла бы путь от блокировок).
	if !pending["/docs/flushed.psd"] {
		t.Errorf("ключ /docs/flushed.psd (Flushed) отсутствует: %v", pending)
	}
	if len(pending) != 3 {
		t.Errorf("набор = %v, ожидается 3 ключа (обрыв пропущен)", pending)
	}
	after, rerr := os.ReadFile(jPath)
	if rerr != nil {
		t.Fatalf("ReadFile после: %v", rerr)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("содержимое файла изменено чтением:\n%q\n%q", before, after)
	}
}

// TestDehydrateRefusesWithoutMutation — задача 3.2, спека «отказывает без
// мутаций при недоказанной синхронности»: таблица отказов — в каждом случае
// SetUnpinned/UpdateDehydrate/Convert не вызывались.
func TestDehydrateRefusesWithoutMutation(t *testing.T) {
	cases := []struct {
		name string
		mk   func() (*fakeDehydrateOps, string, DehydrateTarget)
		want DehydrateResult
	}{
		{
			name: "not_synced_not_in_sync",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].snap = dehydrateStdInfo(fakeInoIdentity(42), cfapi.PinStateUnpinned, cfapi.InSyncStateNotInSync, 100, 0)
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotSynced, Size: 100},
		},
		{
			name: "not_synced_modified",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].snap = dehydrateStdInfo(fakeInoIdentity(42), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 100, 10)
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotSynced, Size: 100},
		},
		{
			name: "not_synced_pending_op",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.pending["/t/a.bin"] = true
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotSynced, Size: 100},
		},
		{
			name: "unknown_identity_not_8_bytes",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].snap = dehydrateStdInfo([]byte{1, 2, 3, 4}, cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 100, 0)
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100},
		},
		{
			name: "unknown_identity_not_ino",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].snap = dehydrateStdInfo(fakeInoIdentity(7), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 100, 0)
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100},
		},
		{
			name: "unknown_snapshot_error",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].snapErr = errFake("fake: snapshot failed")
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100},
		},
		{
			name: "unknown_snapshot_nil",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].forceNilSnap = true // нарушение контракта гейта: (nil, nil)
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100},
		},
		{
			name: "unknown_standard_error",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].phErr = errFake("fake: access denied")
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100},
		},
		{
			name: "unknown_placeholder_info_nil",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				ops.files[path].forceNilInfo = true // (nil, true, nil) — нарушение контракта ops
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100},
		},
		{
			name: "not_in_index",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				delete(ops.index, path)
				return ops, path, pTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotInIndex, Size: 100},
		},
		{
			name: "backend_mismatch_missing_entry",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newGFake()
				ops.backend["/t"] = nil
				return ops, path, gTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeBackendMismatch, Size: 100},
		},
		{
			name: "backend_mismatch_size",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newGFake()
				ops.backend["/t"] = []BackendEntry{{Name: "a.bin", Inode: 42, Size: 99, MtimeSec: testMtime.Unix(), MtimeNsec: uint32(testMtime.Nanosecond())}}
				return ops, path, gTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeBackendMismatch, Size: 100},
		},
		{
			name: "backend_mismatch_mtime_nano",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newGFake()
				ops.backend["/t"] = []BackendEntry{{Name: "a.bin", Inode: 42, Size: 100, MtimeSec: testMtime.Unix(), MtimeNsec: uint32(testMtime.Nanosecond()) + 1}}
				return ops, path, gTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeBackendMismatch, Size: 100},
		},
		{
			name: "hub_unavailable",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newGFake()
				ops.backendErr["/t"] = errFake("fake: hub down")
				return ops, path, gTarget(path)
			},
			want: DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeHubUnavailable, Size: 100},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ops, path, target := c.mk()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			got := Dehydrate(ctx, ops, target)
			if got != c.want {
				t.Fatalf("Dehydrate = %+v, ожидается %+v", got, c.want)
			}
			if n := len(ops.unpins); n != 0 {
				t.Errorf("SetUnpinned вызывался %d раз (отказ без мутаций)", n)
			}
			if n := ops.countVerbs("update"); n != 0 {
				t.Errorf("UpdateDehydrate вызывался %d раз (отказ без мутаций)", n)
			}
			if n := len(ops.converts); n != 0 {
				t.Errorf("Convert вызывался %d раз (отказ без мутаций)", n)
			}
			_ = path
		})
	}
}

// TestDehydrateGateRechecksState — задача 3.3, спека «перечитывает состояние
// на эксклюзивном хендле»: по пути Modified == 0, на гейт-хендле > 0 →
// not_synced без мутаций (решающие значения — чтение на хендле).
func TestDehydrateGateRechecksState(t *testing.T) {
	ops, path := newPFake()
	ops.files[path].snap = dehydrateStdInfo(fakeInoIdentity(42), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 100, 5)
	got := Dehydrate(context.Background(), ops, pTarget(path))
	want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotSynced, Size: 100}
	if got != want {
		t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
	}
	if n := ops.countVerbs("snapshot"); n != 1 {
		t.Errorf("снимков на гейт-хендле = %d, ожидается 1 (перечитывание состояния)", n)
	}
	if n := len(ops.unpins); n != 0 {
		t.Errorf("SetUnpinned вызывался %d раз", n)
	}
	if n := ops.countVerbs("update"); n != 0 {
		t.Errorf("UpdateDehydrate вызывался %d раз", n)
	}
}

// TestDehydrateBusyBudget — задача 3.3, спека «перечитывает состояние на
// эксклюзивном хендле»: исчерпание бюджета занятости → busy без мутаций;
// занятость, снявшаяся на последней попытке, → ok; иная ошибка открытия →
// open_failed с одной попыткой. Бюджет design.md D2 фиксируют
// экспортированные константы (10 попыток x 3 с ≈ 27 с на файл); логика
// бюджета проверяется на подменных значениях (мгновенная пауза, сжатый
// бюджет — как Stall в DehydrateOptions) — тот же цикл, те же исходы.
func TestDehydrateBusyBudget(t *testing.T) {
	// Сам бюджет — константы, не переменные: документируем design.md D2.
	if DehydrateGateAttempts != 10 {
		t.Fatalf("DehydrateGateAttempts = %d, ожидается 10 (design.md D2)", DehydrateGateAttempts)
	}
	if DehydrateGateDelay != 3*time.Second {
		t.Fatalf("DehydrateGateDelay = %s, ожидается 3s (design.md D2)", DehydrateGateDelay)
	}
	// Дефолты подменяемых переменных — сами константы: мутант с урезанными
	// дефолтами (например 5 x 1s) обязан падать здесь.
	if dehydrateGateAttempts != DehydrateGateAttempts || dehydrateGateDelay != DehydrateGateDelay {
		t.Fatalf("дефолты busy-бюджета = %d x %s, ожидаются константы %d x %s",
			dehydrateGateAttempts, dehydrateGateDelay, DehydrateGateAttempts, DehydrateGateDelay)
	}
	const attempts = 4
	prevAttempts, prevDelay := dehydrateGateAttempts, dehydrateGateDelay
	dehydrateGateAttempts, dehydrateGateDelay = attempts, time.Millisecond
	defer func() {
		dehydrateGateAttempts, dehydrateGateDelay = prevAttempts, prevDelay
	}()

	t.Run("busy_after_all_sharing_violations", func(t *testing.T) {
		ops, path := newPFake()
		ops.busyLeft = attempts
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeBusy, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("open_gate"); n != attempts {
			t.Errorf("открытий гейта = %d, ожидается %d", n, attempts)
		}
		if n := ops.countVerbs("update"); n != 0 {
			t.Errorf("UpdateDehydrate вызывался %d раз (busy без мутаций)", n)
		}
	})
	t.Run("recovered_on_last_attempt", func(t *testing.T) {
		ops, path := newPFake()
		ops.busyLeft = attempts - 1
		got := Dehydrate(context.Background(), ops, pTarget(path))
		if got.Outcome != DehydrateOk {
			t.Fatalf("Dehydrate = %+v, ожидается ok", got)
		}
		if n := ops.countVerbs("open_gate"); n != attempts {
			t.Errorf("открытий гейта = %d, ожидается %d", n, attempts)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
	})
	t.Run("other_open_error_no_retry", func(t *testing.T) {
		ops, path := newPFake()
		ops.openHardErr = errFake("fake: access denied")
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeOpenFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1 (иная ошибка без повтора)", n)
		}
	})
}

// TestDehydratePlaceholderUpdate — задача 3.4, спека «дегидратирует
// плейсхолдер обновлением»: порядок lstat → standard → lookup → open gate →
// snapshot → update → close → standard; ровно один UpdateDehydrate (флаги
// DEHYDRATE|MARK_IN_SYNC фиксирует реальный gate в cmd — интерфейс гейта их
// не параметризует, design.md D3); Convert не вызывался; ошибка update →
// update_failed без повтора.
func TestDehydratePlaceholderUpdate(t *testing.T) {
	ops, path := newPFake()
	got := Dehydrate(context.Background(), ops, pTarget(path))
	if got.Outcome != DehydrateOk {
		t.Fatalf("Dehydrate = %+v, ожидается ok", got)
	}
	wantOrder := []string{"lstat", "standard_info", "lookup_index", "open_gate", "snapshot", "update", "close", "standard_info"}
	gotOrder := ops.verbs()
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("порядок вызовов = %v, ожидается %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("вызов %d = %s, ожидается %s (весь порядок: %v)", i, gotOrder[i], wantOrder[i], gotOrder)
		}
	}
	if n := ops.countVerbs("update"); n != 1 {
		t.Errorf("обновлений = %d, ожидается ровно 1", n)
	}
	if n := len(ops.converts); n != 0 {
		t.Errorf("Convert вызывался %d раз (плейсхолдер обновляется, не конвертируется)", n)
	}

	// Отказ обновления — update_failed без повтора.
	ops2, path2 := newPFake()
	ops2.updateErr = errFake("fake: update refused")
	got2 := Dehydrate(context.Background(), ops2, pTarget(path2))
	want2 := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUpdateFailed, Size: 100}
	if got2 != want2 {
		t.Fatalf("Dehydrate с отказом update = %+v, ожидается %+v", got2, want2)
	}
	if n := ops2.countVerbs("update"); n != 1 {
		t.Errorf("обновлений = %d, ожидается 1 (без повтора)", n)
	}
}

// TestDehydrateUnpinAfterGates — задача 3.4, спека «снимает pin после
// гейтов»: pinned — порядок snapshot → unpin → update без re-pin; pinned с
// правкой — not_synced и unpin не вызывался; отказ unpin — unpin_failed без
// update.
func TestDehydrateUnpinAfterGates(t *testing.T) {
	t.Run("pinned_unpin_then_update", func(t *testing.T) {
		ops, path := newPFake()
		ops.files[path].snap = hydratedPh(42, cfapi.PinStatePinned)
		got := Dehydrate(context.Background(), ops, pTarget(path))
		if got.Outcome != DehydrateOk {
			t.Fatalf("Dehydrate = %+v, ожидается ok", got)
		}
		wantOrder := []string{"lstat", "standard_info", "lookup_index", "open_gate", "snapshot", "unpin", "update", "close", "standard_info"}
		gotOrder := ops.verbs()
		if len(gotOrder) != len(wantOrder) {
			t.Fatalf("порядок вызовов = %v, ожидается %v", gotOrder, wantOrder)
		}
		for i := range wantOrder {
			if gotOrder[i] != wantOrder[i] {
				t.Fatalf("вызов %d = %s, ожидается %s (весь порядок: %v)", i, gotOrder[i], wantOrder[i], gotOrder)
			}
		}
		if n := len(ops.unpins); n != 1 {
			t.Errorf("снятий pin = %d, ожидается 1 (re-pin не выполняется)", n)
		}
	})
	t.Run("pinned_with_edits_refused", func(t *testing.T) {
		ops, path := newPFake()
		ops.files[path].snap = dehydrateStdInfo(fakeInoIdentity(42), cfapi.PinStatePinned, cfapi.InSyncStateInSync, 100, 7)
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotSynced, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.unpins); n != 0 {
			t.Errorf("SetUnpinned вызывался %d раз (правка — отказ до снятия pin)", n)
		}
		if n := ops.countVerbs("update"); n != 0 {
			t.Errorf("UpdateDehydrate вызывался %d раз", n)
		}
	})
	t.Run("unpin_failure_no_update", func(t *testing.T) {
		ops, path := newPFake()
		ops.files[path].snap = hydratedPh(42, cfapi.PinStatePinned)
		ops.unpinErr = errFake("fake: pin refused")
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnpinFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 0 {
			t.Errorf("UpdateDehydrate вызывался %d раз (после отказа unpin)", n)
		}
	})
}

// TestDehydrateDegradedConvert — задача 3.5, спека «восстанавливает
// деградировавшую запись конвертацией»: degraded + индекс + строгое
// равенство → Convert с identity 8 байт LE = inode индекса и флагами
// DEHYDRATE|MARK_IN_SYNC, гейт не открывался; цель изменилась после
// классификации → unknown; обычный файл → skip not_placeholder; отказ
// конвертации → convert_failed; постусловие не выполнено → verify_failed.
func TestDehydrateDegradedConvert(t *testing.T) {
	t.Run("ok_convert_with_index_identity", func(t *testing.T) {
		ops, path := newGFake()
		got := Dehydrate(context.Background(), ops, gTarget(path))
		if got.Outcome != DehydrateOk {
			t.Fatalf("Dehydrate = %+v, ожидается ok", got)
		}
		if n := ops.countVerbs("open_gate"); n != 0 {
			t.Errorf("гейт открывался %d раз (класс G без гейт-хендла, design.md D7)", n)
		}
		if n := len(ops.converts); n != 1 {
			t.Fatalf("конвертаций = %d, ожидается 1", n)
		}
		if ops.convertFlags[0] != cfapi.ConvertFlagDehydrate|cfapi.ConvertFlagMarkInSync {
			t.Errorf("флаги конвертации = 0x%x, ожидается DEHYDRATE|MARK_IN_SYNC (0x%x)",
				ops.convertFlags[0], cfapi.ConvertFlagDehydrate|cfapi.ConvertFlagMarkInSync)
		}
		if len(ops.convertIdent) != 8 || binary.LittleEndian.Uint64(ops.convertIdent) != 42 {
			t.Errorf("identity = %v, ожидается 8 байт LE inode 42", ops.convertIdent)
		}
	})
	t.Run("changed_after_classify_unknown", func(t *testing.T) {
		ops, path := newGFake()
		target := gTarget(path)
		target.Mtime = testMtime.Add(time.Second) // наблюдение классификации устарело
		got := Dehydrate(context.Background(), ops, target)
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.converts); n != 0 {
			t.Errorf("Convert вызывался %d раз (запись изменилась — отказ)", n)
		}
	})
	t.Run("plain_file_skipped", func(t *testing.T) {
		ops, path := newGFake()
		ops.files[path].attrs = fakeAttrPlain // не деградировавший
		target := gTarget(path)
		target.Attrs = fakeAttrPlain
		got := Dehydrate(context.Background(), ops, target)
		want := DehydrateResult{Outcome: DehydrateSkipNotPlaceholder, Code: DehydrateCodeNotPlaceholder, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.converts); n != 0 {
			t.Errorf("Convert вызывался %d раз (обычный файл не цель)", n)
		}
		if n := ops.countVerbs("backend_list"); n != 0 {
			t.Errorf("листинг backend вызывался %d раз (обычный файл — отказ до листинга)", n)
		}
	})
	t.Run("convert_failure", func(t *testing.T) {
		ops, path := newGFake()
		ops.convertErr = errFake("fake: convert refused")
		got := Dehydrate(context.Background(), ops, gTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeConvertFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.converts); n != 1 {
			t.Errorf("конвертаций = %d, ожидается 1 (без повтора)", n)
		}
	})
	t.Run("changed_during_backend_list", func(t *testing.T) {
		// Повторный Lstat перед Convert сужает окно TOCTOU: запись изменилась
		// во время листинга backend (хук) — отказ unknown, конвертации нет.
		ops, path := newGFake()
		ops.onBackendList = func(dir string) {
			ops.mu.Lock()
			ops.files[path].mtime = testMtime.Add(time.Second)
			ops.mu.Unlock()
		}
		got := Dehydrate(context.Background(), ops, gTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.converts); n != 0 {
			t.Errorf("Convert вызывался %d раз (запись изменилась во время листинга)", n)
		}
	})
	t.Run("postcondition_info_nil", func(t *testing.T) {
		// Нарушение контракта пост-снимка конвертации ((nil, true, nil) по
		// пути): постусловие не доказано — verify_failed.
		ops, path := newGFake()
		ops.files[path].postConvertNil = true
		got := Dehydrate(context.Background(), ops, gTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.converts); n != 1 {
			t.Errorf("конвертаций = %d, ожидается 1", n)
		}
	})
	t.Run("postcondition_not_met", func(t *testing.T) {
		ops, path := newGFake()
		ops.files[path].postConvert = dehydrateStdInfo(fakeInoIdentity(42), cfapi.PinStateUnpinned, cfapi.InSyncStateInSync, 50, 0)
		got := Dehydrate(context.Background(), ops, gTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := len(ops.converts); n != 1 {
			t.Errorf("конвертаций = %d, ожидается 1 (без повтора)", n)
		}
	})
}

// TestDehydrateVerifiesEffect — спека «верифицирует эффект после мутации»
// (дельта change fix-cfapi-dehydrate-lazy-open): пост-опрос по пути — ok по
// дегидрированному состоянию; нечитаемое состояние — verify_failed без
// повторного update; дегидрированная-не-in-sync, не-плейсхолдер —
// verify_failed; правка после update — not_synced; устойчиво гидратированная
// без правок — единственный повтор на новом хендле, затем no_effect.
// Бюджет опроса подменный (4 чтения x 1 мс, settle 2) — без реальных пауз.
func TestDehydrateVerifiesEffect(t *testing.T) {
	prevAttempts, prevDelay, prevSettle := dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle
	dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle = 4, time.Millisecond, 2
	defer func() {
		dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle = prevAttempts, prevDelay, prevSettle
	}()

	t.Run("ok_after_post_snapshot", func(t *testing.T) {
		ops, path := newPFake()
		got := Dehydrate(context.Background(), ops, pTarget(path))
		if got.Outcome != DehydrateOk {
			t.Fatalf("Dehydrate = %+v, ожидается ok (пост-снимок показал отброс)", got)
		}
	})
	t.Run("post_snapshot_unreadable_is_verify_failed_single_update", func(t *testing.T) {
		// Нечитаемое состояние после update (форма (nil, true, nil)) не
		// доказывает ok и НЕ получает повторного update: verify_failed, ровно
		// один update, гейт после close не открывался, опрос исчерпал бюджет
		// (сценарий «Постснимок нечитаем»).
		ops, path := newPFake()
		ops.files[path].postUpdateNil = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1 (нечитаемое состояние без повтора)", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1 (повторного открытия нет)", n)
		}
		after := ops.verbsAfterLastClose()
		if len(after) != 4 {
			t.Fatalf("чтений после close = %d, ожидается 4 (весь пост-опрос: %v)", len(after), after)
		}
		for i, v := range after {
			if v != "standard_info" {
				t.Fatalf("вызов %d после close = %s, ожидается standard_info (%v)", i, v, after)
			}
		}
	})
	t.Run("unreadable_then_dehydrated_is_ok", func(t *testing.T) {
		// Нечитаемое окно сменилось дегидрированным состоянием: ok, update
		// один, гейт не открывался повторно (сценарий «Нечитаемое состояние
		// сменилось дегидрированным»).
		ops, path := newPFake()
		ops.files[path].postUnreadableReads = 3
		got := Dehydrate(context.Background(), ops, pTarget(path))
		if got.Outcome != DehydrateOk {
			t.Fatalf("Dehydrate = %+v, ожидается ok (4-е чтение — дегидрированное)", got)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1", n)
		}
		if n := len(ops.verbsAfterLastClose()); n != 4 {
			t.Errorf("чтений после close = %d, ожидается 4 (3 нечитаемых + ok на 4-м)", n)
		}
	})
	t.Run("unreadable_forever_is_verify_failed_single_update", func(t *testing.T) {
		// Нечитаемо навсегда: исчерпание бюджета опроса — verify_failed,
		// ровно один update и ровно DehydrateVerifyAttempts чтений (сценарий
		// «Бюджет опроса»).
		ops, path := newPFake()
		ops.files[path].postUnreadableForever = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1", n)
		}
		after := ops.verbsAfterLastClose()
		if len(after) != 4 {
			t.Fatalf("чтений после close = %d, ожидается 4 (%v)", len(after), after)
		}
	})
	t.Run("dehydrated_not_in_sync_is_verify_failed_single_update", func(t *testing.T) {
		// Дегидрирована, но не in sync: verify_failed без повтора (сценарий
		// «Запись дегидрирована, но не in sync»).
		ops, path := newPFake()
		ops.files[path].postNotInSync = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1", n)
		}
	})
	t.Run("not_placeholder_after_update_is_verify_failed_single_update", func(t *testing.T) {
		// Запись перестала быть плейсхолдером: verify_failed без повтора
		// (сценарий «Запись перестала быть плейсхолдером»).
		ops, path := newPFake()
		ops.files[path].postNotPlaceholder = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1", n)
		}
	})
	t.Run("dirty_after_update_is_not_synced_without_retry", func(t *testing.T) {
		// Правка после обновления (OnDiskDataSize > 0, ModifiedDataSize > 0):
		// not_synced без повтора — повторный гейт был бы отказан тем же кодом
		// (сценарий «Правка после обновления»).
		ops, path := newPFake()
		ops.files[path].postDirty = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNotSynced, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1", n)
		}
	})
	t.Run("no_effect_after_two_updates", func(t *testing.T) {
		ops, path := newPFake()
		ops.noEffect = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNoEffect, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 2 {
			t.Fatalf("обновлений = %d, ожидается ровно 2 (один повтор на новом хендле)", n)
		}
		if len(ops.updateGates) != 2 || ops.updateGates[0] == ops.updateGates[1] {
			t.Errorf("обновления на хендлах %v, ожидается два разных хендла", ops.updateGates)
		}
		if n := len(ops.converts); n != 0 {
			t.Errorf("Convert вызывался %d раз (но-оп без recreate)", n)
		}
		// Повтор — с полным прохождением гейтов: между вторым open_gate и
		// вторым update в журнале есть snapshot (сценарий «Успех без эффекта»).
		verbs := ops.verbs()
		lastGate := -1
		for i, v := range verbs {
			if v == "open_gate" {
				lastGate = i
			}
		}
		sawSnapshot, sawUpdate := false, false
		for _, v := range verbs[lastGate+1:] {
			switch v {
			case "snapshot":
				sawSnapshot = true
			case "update":
				sawUpdate = true
			}
		}
		if !sawSnapshot || !sawUpdate {
			t.Fatalf("между вторым open_gate и вторым update нет snapshot (журнал: %v)", verbs)
		}
	})
}

// TestDehydratePostVerifyBudget — спека «Стартовые значения опроса» и
// «Бюджет опроса» (дельта change fix-cfapi-dehydrate-lazy-open, design.md
// D5/D6): константы бюджетов, их согласованность (бюджет цели не обрезает
// первую попытку и меньше предела отсутствия прогресса) и логика исчерпания
// на подменных значениях.
func TestDehydratePostVerifyBudget(t *testing.T) {
	// Стартовые значения — константы design.md D6.
	if DehydrateVerifyAttempts != 20 {
		t.Fatalf("DehydrateVerifyAttempts = %d, ожидается 20 (design.md D6)", DehydrateVerifyAttempts)
	}
	if DehydrateVerifyDelay != time.Second {
		t.Fatalf("DehydrateVerifyDelay = %s, ожидается 1s (design.md D6)", DehydrateVerifyDelay)
	}
	if DehydrateVerifySettle != 3 {
		t.Fatalf("DehydrateVerifySettle = %d, ожидается 3 (design.md D6)", DehydrateVerifySettle)
	}
	if DehydrateTargetTimeout != 50*time.Second {
		t.Fatalf("DehydrateTargetTimeout = %s, ожидается 50s (design.md D6)", DehydrateTargetTimeout)
	}
	// Дефолты подменяемых переменных — сами константы.
	if dehydrateVerifyAttempts != DehydrateVerifyAttempts || dehydrateVerifyDelay != DehydrateVerifyDelay ||
		dehydrateVerifySettle != DehydrateVerifySettle || dehydrateTargetTimeout != DehydrateTargetTimeout {
		t.Fatalf("дефолты бюджетов опроса/цели расходятся с константами: %d x %s settle %d, цель %s",
			dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle, dehydrateTargetTimeout)
	}
	// Арифметика design.md D5: бюджет цели меньше предела отсутствия
	// прогресса и больше предельного ожидания первой попытки (busy-бюджет
	// гейта + бюджет опроса) — первая попытка бюджетом не обрезается.
	if DehydrateTargetTimeout >= DehydrateStallTimeout {
		t.Fatalf("DehydrateTargetTimeout = %s, ожидается < DehydrateStallTimeout %s", DehydrateTargetTimeout, DehydrateStallTimeout)
	}
	firstTry := time.Duration(DehydrateGateAttempts-1)*DehydrateGateDelay +
		time.Duration(DehydrateVerifyAttempts-1)*DehydrateVerifyDelay
	if DehydrateTargetTimeout <= firstTry {
		t.Fatalf("DehydrateTargetTimeout = %s, ожидается > первой попытки %s (design.md D5)", DehydrateTargetTimeout, firstTry)
	}

	const attempts = 4
	prevAttempts, prevDelay := dehydrateVerifyAttempts, dehydrateVerifyDelay
	dehydrateVerifyAttempts, dehydrateVerifyDelay = attempts, time.Millisecond
	defer func() {
		dehydrateVerifyAttempts, dehydrateVerifyDelay = prevAttempts, prevDelay
	}()

	t.Run("unreadable_forever_exhausts_poll", func(t *testing.T) {
		// Нечитаемо навсегда: ровно DehydrateVerifyAttempts чтений после
		// close, ровно один update, гейт не открывался повторно (сценарий
		// «Бюджет опроса»).
		ops, path := newPFake()
		ops.files[path].postUnreadableForever = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1", n)
		}
		if n := ops.countVerbs("open_gate"); n != 1 {
			t.Errorf("открытий гейта = %d, ожидается 1 (повторного открытия нет)", n)
		}
		after := ops.verbsAfterLastClose()
		if len(after) != attempts {
			t.Fatalf("чтений после close = %d, ожидается %d (%v)", len(after), attempts, after)
		}
		for i, v := range after {
			if v != "standard_info" {
				t.Fatalf("вызов %d после close = %s, ожидается standard_info (%v)", i, v, after)
			}
		}
	})
	t.Run("retry_after_settle_reads", func(t *testing.T) {
		// noEffect с settle 2: повтор после ровно двух «чистых» чтений —
		// порядок журнала update, close, standard_info, standard_info,
		// open_gate (опрос завершился settle, затем повторное открытие гейта).
		prevSettle := dehydrateVerifySettle
		dehydrateVerifySettle = 2
		defer func() {
			dehydrateVerifySettle = prevSettle
		}()
		ops, path := newPFake()
		ops.noEffect = true
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNoEffect, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		seq := []string{"update", "close", "standard_info", "standard_info", "open_gate"}
		verbs := ops.verbs()
		for i := 0; i+len(seq) <= len(verbs); i++ {
			match := true
			for j, want := range seq {
				if verbs[i+j] != want {
					match = false
					break
				}
			}
			if match {
				return
			}
		}
		t.Fatalf("порядок %v не содержит последовательность %v (settle-опрос перед повтором)", verbs, seq)
	})
}

// TestDehydrateTargetDeadline — спека «Примитив дегидратации ограничивает
// ожидание одной цели» (дельта change fix-cfapi-dehydrate-lazy-open,
// design.md D5): истечение DehydrateTargetTimeout в занятости повторного
// открытия — busy, в опросе после повтора — verify_failed; отмена ctx
// прогона в паузе опроса — unknown; к моменту повтора (спека «Повтор
// обновления не выпускается без бюджета») — отмена ctx → unknown, истёкший
// бюджет цели → no_effect, обновление ровно одно.
func TestDehydrateTargetDeadline(t *testing.T) {
	// Бюджеты гейта/опроса — миллисекунды (мгновенная пауза, большой запас
	// попыток): исход решает только бюджет цели.
	prevGateAttempts, prevGateDelay := dehydrateGateAttempts, dehydrateGateDelay
	dehydrateGateAttempts, dehydrateGateDelay = 1000, time.Millisecond
	prevAttempts, prevDelay, prevSettle := dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle
	dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle = 1000, time.Millisecond, 3
	prevTarget := dehydrateTargetTimeout
	defer func() {
		dehydrateGateAttempts, dehydrateGateDelay = prevGateAttempts, prevGateDelay
		dehydrateVerifyAttempts, dehydrateVerifyDelay, dehydrateVerifySettle = prevAttempts, prevDelay, prevSettle
		dehydrateTargetTimeout = prevTarget
	}()

	t.Run("busy_on_retry_when_budget_expires", func(t *testing.T) {
		// Повторное открытие гейта занято дольше бюджета цели: busy, ровно
		// один update, открытий не меньше двух, тест укладывается в 2 с
		// (сценарий «Занятость на повторном открытии»).
		dehydrateTargetTimeout = 30 * time.Millisecond
		ops, path := newPFake()
		ops.noEffect = true
		// Занятость со второго открытия: хук снимка первой попытки включает
		// занятость на весь остаток бюджета.
		ops.onSnapshot = func(p string) {
			ops.mu.Lock()
			ops.busyLeft = 1000
			ops.mu.Unlock()
		}
		start := time.Now()
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeBusy, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1 (повтор не дошёл до update)", n)
		}
		if n := ops.countVerbs("open_gate"); n < 2 {
			t.Errorf("открытий гейта = %d, ожидается не меньше 2 (первое + занятое повторное)", n)
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Errorf("тест длился %s, ожидается < 2s (бюджет цели 30 мс, не busy-бюджет гейта)", elapsed)
		}
	})
	t.Run("verify_failed_when_budget_expires_in_retry_poll", func(t *testing.T) {
		// Повторное обновление выполнено, опрос после него не дал результата
		// до истечения бюджета цели: verify_failed, ровно два update
		// (сценарий «Бюджет цели истёк в опросе после повтора»).
		dehydrateTargetTimeout = 30 * time.Millisecond
		ops, path := newPFake()
		ops.noEffect = true
		ops.files[path].postUnreadableAfterUpdates = 2
		start := time.Now()
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeVerifyFailed, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 2 {
			t.Errorf("обновлений = %d, ожидается 2 (первое + повтор)", n)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Errorf("тест длился %s, ожидается < 500ms (бюджет цели 30 мс игнорируется)", elapsed)
		}
	})
	t.Run("run_cancel_between_poll_and_retry_is_unknown", func(t *testing.T) {
		// Отмена прогона на границе опроса и повтора (последнее settle-чтение
		// завершило опрос одновременно с отменой): исход повторного обновления
		// не доказан — unknown, повторного update нет.
		dehydrateTargetTimeout = time.Second
		ops, path := newPFake()
		ops.noEffect = true
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		ops.onPostRead = func() {
			calls++
			if calls == dehydrateVerifySettle {
				cancel() // settle-опрос завершён — граница перед повтором
			}
		}
		got := Dehydrate(ctx, ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1 (повтора нет)", n)
		}
	})
	t.Run("budget_expired_between_poll_and_retry_returns_no_effect", func(t *testing.T) {
		// Бюджет цели истёк на границе опроса и повтора (последнее
		// settle-чтение растянуто за истечение): no_effect уже доказан
		// settle-чтениями — повторного update нет.
		dehydrateTargetTimeout = 30 * time.Millisecond
		ops, path := newPFake()
		ops.noEffect = true
		calls := 0
		ops.onPostRead = func() {
			calls++
			if calls == dehydrateVerifySettle {
				time.Sleep(50 * time.Millisecond) // истечение бюджета внутри последнего settle-чтения
			}
		}
		start := time.Now()
		got := Dehydrate(context.Background(), ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeNoEffect, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1 (повтор без бюджета цели не начинается)", n)
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Errorf("тест длился %s, ожидается < 2s", elapsed)
		}
	})
	t.Run("run_cancel_in_poll_is_unknown", func(t *testing.T) {
		// Отмена ctx прогона в паузе опроса после обновления: unknown,
		// повторного обновления нет (сценарий «Отмена прогона в опросе»).
		dehydrateTargetTimeout = time.Second // бюджет цели не играет: отменяется ctx прогона
		ops, path := newPFake()
		ops.files[path].postUnreadableForever = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		got := Dehydrate(ctx, ops, pTarget(path))
		want := DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUnknown, Size: 100}
		if got != want {
			t.Fatalf("Dehydrate = %+v, ожидается %+v", got, want)
		}
		if n := ops.countVerbs("update"); n != 1 {
			t.Errorf("обновлений = %d, ожидается 1 (отмена без повтора)", n)
		}
	})
}

// TestDehydrateNoDeleteRenameCalls — задача 3.6, спека «не удаляет и не
// переименовывает записи»: журнал вызовов ops для ok и для отказов содержит
// только чтение атрибутов, STANDARD-запрос, поиск в индексе, листинг
// backend, открытие/снимок/закрытие хендла, снятие pin, обновление и
// конвертацию; в каталоге цели есть соседняя запись, и пути мутаций —
// только путь цели (сценарий «Соседние записи»).
func TestDehydrateNoDeleteRenameCalls(t *testing.T) {
	allowed := map[string]bool{
		"lstat": true, "standard_info": true, "lookup_index": true, "backend_list": true,
		"open_gate": true, "snapshot": true, "unpin": true, "update": true, "convert": true, "close": true,
	}
	// addNeighbor — соседняя запись в том же каталоге цели (сценарий
	// «Соседние записи»): мутации по её пути — нарушение.
	addNeighbor := func(ops *fakeDehydrateOps) string {
		neighbor := `C:\t\b.bin`
		ops.addFile(neighbor, fakeDehydrateFile{attrs: fakeAttrPlain, size: 55, mtime: testMtime})
		return neighbor
	}
	run := []struct {
		name string
		mk   func() (*fakeDehydrateOps, string, DehydrateTarget)
	}{
		{
			name: "ok_placeholder",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				addNeighbor(ops)
				return ops, path, pTarget(path)
			},
		},
		{
			name: "refused_not_synced",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newPFake()
				addNeighbor(ops)
				ops.files[path].snap = dehydrateStdInfo(fakeInoIdentity(42), cfapi.PinStateUnpinned, cfapi.InSyncStateNotInSync, 100, 0)
				return ops, path, pTarget(path)
			},
		},
		{
			name: "ok_degraded_convert",
			mk: func() (*fakeDehydrateOps, string, DehydrateTarget) {
				ops, path := newGFake()
				addNeighbor(ops)
				return ops, path, gTarget(path)
			},
		},
	}
	for _, c := range run {
		t.Run(c.name, func(t *testing.T) {
			ops, path, target := c.mk()
			Dehydrate(context.Background(), ops, target)
			for _, v := range ops.verbs() {
				if !allowed[v] {
					t.Fatalf("журнал содержит запрещённый вызов %q (весь журнал: %v)", v, ops.calls())
				}
			}
			for _, p := range ops.mutationPaths() {
				if p != path {
					t.Errorf("мутация по чужому пути %q (цель %q; журнал: %v)", p, path, ops.calls())
				}
			}
		})
	}
}

// TestDehydrateFatalLine — задача 3.6: строки
// `error code=<no_state_dir|state_dir_unavailable|hub_unavailable> path=<…>`
// в грамматике `dehydrate-tree` (path — последний ключ, остаток строки).
func TestDehydrateFatalLine(t *testing.T) {
	const p = `C:\root\dir with space\f.bin`
	for _, code := range []string{"no_state_dir", "state_dir_unavailable", "hub_unavailable"} {
		want := dehydrateTreeMarker + "error code=" + code + " path=" + p
		if got := DehydrateFatal(code, p); got != want {
			t.Errorf("DehydrateFatal(%s) = %q, ожидается %q", code, got, want)
		}
	}
	line := DehydrateFatal("hub_unavailable", p)
	if !strings.HasSuffix(line, "path="+p) {
		t.Errorf("path= не последний ключ строки: %q", line)
	}
	if strings.Contains(line, "[progress] hydrate-tree:") || strings.Contains(line, "[progress] hydrate: ") {
		t.Errorf("префикс пересёкся с семейством hydrate: %q", line)
	}
}
