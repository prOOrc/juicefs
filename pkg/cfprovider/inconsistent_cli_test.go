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

// Тесты команды ремонта «рассогласованного плейсхолдера» (change
// fix-cfapi-av-scan-stall, задача 7.2): предикат класса, отчёт без мутаций,
// порядок применения (гидратация диапазонами → верификация → SHA-256 →
// дегидратация → пост-состояние), keep-hydrated, таблица отказов
// (гидратация после отказа сохраняется, мутаций до доказательств нет) и
// грамматика четырёх строк-итогов. Логика — чистая функция над InconsistentOps
// с журналом вызовов; cldapi не вызывается.
//
// mutate_test_job_number: 29
package cfprovider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// zombieStandardInfo — STANDARD-ответ «зомби»: OnDiskDataSize == 0, in sync,
// без правок, identity — 8 байт LE inode (буфер с запасом за структурой —
// так же читает PlaceholderStandardInfoByHandle; смещение хвоста identity —
// Offsetof FileIdentity, а не Sizeof-1: после FileIdentity[1] в структуре
// есть выравнивающий паддинг).
func zombieStandardInfo(ino uint64, onDisk int64) *cfapi.CFPlaceholderStandardInfo {
	buf := make([]byte, unsafe.Sizeof(cfapi.CFPlaceholderStandardInfo{})+8)
	info := (*cfapi.CFPlaceholderStandardInfo)(unsafe.Pointer(&buf[0]))
	info.OnDiskDataSize = onDisk
	info.InSyncState = cfapi.InSyncStateInSync
	info.FileIdentityLength = 8
	var probe *cfapi.CFPlaceholderStandardInfo
	off := unsafe.Offsetof(probe.FileIdentity)
	binary.LittleEndian.PutUint64(buf[off:off+8], ino)
	return info
}

// fakeInconsistentOps — подменные операции с журналом вызовов (модель
// фильтра: успешная гидратация поднимает OnDiskDataSize до размера, успешная
// дегидратация возвращает OnDiskDataSize == 0 и выделение 0).
type fakeInconsistentOps struct {
	mu sync.Mutex

	root    string
	attrs   map[string]uint32
	sizes   map[string]int64
	isDir   map[string]bool
	lstatEr map[string]error

	standard map[string]*cfapi.CFPlaceholderStandardInfo
	noPh     map[string]bool
	stdEr    map[string]error

	allocs   map[string]int64
	allocEr  map[string]error
	inoIdx   map[string]uint64
	lookupEr error

	entries map[string][]BackendEntry
	listEr  map[string]error
	beSHA   map[string]string
	beSHAEr error
	loSHA   map[string]string
	loSHAEr error

	hydrateFailOff int64 // -1 — гидрация не падает
	dehydResult    DehydrateResult

	// Открытия/закрытия гидратации — счётчики отдельными полями (change
	// fix-cfapi-cancel-key-aliasing), в журнал record не пишутся.
	hydrateOpens   int
	hydrateCloses  int
	hydrateOpenErr error                       // не nil — HydrateOpen отвечает этой ошибкой
	hydratedFiles  []*fakeInconsistentOpenFile // открытые файлы в порядке вызовов HydrateOpen

	// seq-счётчик событий close/dehydrate (порядок закрытия хендла
	// гидратации относительно дегидратации; в record не пишется).
	seq              int64
	lastCloseSeq     int64
	lastDehydrateSeq int64

	// Модель платформы после «успешной» дегидратации (спека «Пост-состояние
	// не достигнуто»): -1 — значение по умолчанию модели (OnDiskDataSize 0,
	// выделение 0 — F26); не-нулевое — платформа не сняла пост-состояние.
	postDehydrateOnDisk int64
	postDehydrateAlloc  int64

	// stdErrFrom — номер STANDARD-вызова (с 1), с которого запрос отвечает
	// ошибкой (0 — никогда): отказ верификации гидратации при классификации
	// без ошибки (спека verify_failed шага 8).
	stdErrFrom int
	stdCalls   int

	journal []string
}

func newFakeInconsistentOps(root string) *fakeInconsistentOps {
	return &fakeInconsistentOps{
		root:                root,
		attrs:               map[string]uint32{},
		sizes:               map[string]int64{},
		isDir:               map[string]bool{},
		lstatEr:             map[string]error{},
		standard:            map[string]*cfapi.CFPlaceholderStandardInfo{},
		noPh:                map[string]bool{},
		stdEr:               map[string]error{},
		allocs:              map[string]int64{},
		allocEr:             map[string]error{},
		inoIdx:              map[string]uint64{},
		entries:             map[string][]BackendEntry{},
		listEr:              map[string]error{},
		beSHA:               map[string]string{},
		loSHA:               map[string]string{},
		hydrateFailOff:      -1,
		dehydResult:         DehydrateResult{Outcome: DehydrateOk},
		postDehydrateOnDisk: -1,
		postDehydrateAlloc:  -1,
	}
}

const fakeZombiePath = `C:\z\docs\zombie.bin`
const fakeZombieFsPath = "/docs/zombie.bin"

// seedZombie — «зомби» 2×HydrateChunk с выделением в размер файла.
func (f *fakeInconsistentOps) seedZombie(t *testing.T, size int64, ino uint64) {
	t.Helper()
	f.attrs[fakeZombiePath] = 0x20
	f.sizes[fakeZombiePath] = size
	f.standard[fakeZombiePath] = zombieStandardInfo(ino, 0)
	f.allocs[fakeZombiePath] = size
	f.inoIdx[fakeZombiePath] = ino
	f.entries["/docs"] = []BackendEntry{{Name: "zombie.bin", Inode: ino, Size: size}}
	f.beSHA[fakeZombieFsPath] = "be-sum"
	f.loSHA[fakeZombiePath] = "be-sum"
}

// record — дописать журнал вызовов; вызывается ТОЛЬКО под f.mu из операций
// (sync.Mutex нереентерабелен — блокировка здесь взаимно заблокировала бы
// вызывающую операцию).
func (f *fakeInconsistentOps) record(s string) {
	f.journal = append(f.journal, s)
}

// journalSnapshot — копия журнала (тесты читают после завершения прогона).
func (f *fakeInconsistentOps) journalSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.journal...)
}

func (f *fakeInconsistentOps) mutations() []string {
	var out []string
	for _, s := range f.journalSnapshot() {
		if strings.HasPrefix(s, "hydrate:") || strings.HasPrefix(s, "dehydrate:") {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakeInconsistentOps) Lstat(path string) (uint32, int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("lstat:" + path)
	if err := f.lstatEr[path]; err != nil {
		return 0, 0, false, err
	}
	return f.attrs[path], f.sizes[path], f.isDir[path], nil
}

func (f *fakeInconsistentOps) StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("standard:" + path)
	f.stdCalls++
	if f.stdErrFrom > 0 && f.stdCalls >= f.stdErrFrom {
		return nil, false, errors.New("standard info failed")
	}
	if err := f.stdEr[path]; err != nil {
		return nil, false, err
	}
	if f.noPh[path] {
		return nil, false, nil
	}
	return f.standard[path], true, nil
}

func (f *fakeInconsistentOps) AllocSize(path string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("alloc:" + path)
	if err := f.allocEr[path]; err != nil {
		return 0, err
	}
	return f.allocs[path], nil
}

func (f *fakeInconsistentOps) LookupIndex(path string) (uint64, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("index:" + path)
	if f.lookupEr != nil {
		return 0, "", false, f.lookupEr
	}
	ino, ok := f.inoIdx[path]
	if !ok {
		return 0, "", false, nil
	}
	return ino, fakeZombieFsPath, true, nil
}

func (f *fakeInconsistentOps) BackendList(ctx context.Context, dir string) ([]BackendEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("list:" + dir)
	if err := f.listEr[dir]; err != nil {
		return nil, err
	}
	return f.entries[dir], nil
}

// fakeInconsistentOpenFile — открытый для гидратации файл (HydrateFile):
// тело прежнего HydrateRange без изменений (журнал hydr:<path>:[off,end));
// закрытия — счётчиком, в record не пишутся.
type fakeInconsistentOpenFile struct {
	ops    *fakeInconsistentOps
	path   string
	closes int
}

func (f *fakeInconsistentOpenFile) Range(off, length int64) error {
	f.ops.mu.Lock()
	defer f.ops.mu.Unlock()
	f.ops.record(fmt.Sprintf("hydrate:%s:[%d,%d)", f.path, off, off+length))
	if f.ops.hydrateFailOff == off {
		return errors.New("CfHydratePlaceholder failed")
	}
	// Модель фильтра: гидратированный диапазон поднимает OnDiskDataSize.
	if info := f.ops.standard[f.path]; info != nil && info.OnDiskDataSize < f.ops.sizes[f.path] {
		onDisk := info.OnDiskDataSize + length
		if onDisk > f.ops.sizes[f.path] {
			onDisk = f.ops.sizes[f.path]
		}
		f.ops.standard[f.path] = zombieStandardInfo(f.ops.currentIno(f.path), onDisk)
	}
	return nil
}

func (f *fakeInconsistentOpenFile) Close() error {
	f.ops.mu.Lock()
	defer f.ops.mu.Unlock()
	f.closes++
	f.ops.hydrateCloses++
	f.ops.seq++
	f.ops.lastCloseSeq = f.ops.seq
	return nil
}

// HydrateOpen — выдача файлового объекта гидратации; hydrateOpens — счётчик
// вызовов (инкрементируется и при отказе), в record не пишется
// (существующие проверки порядка остаются зелёными).
func (f *fakeInconsistentOps) HydrateOpen(path string) (HydrateFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hydrateOpens++
	if f.hydrateOpenErr != nil {
		return nil, f.hydrateOpenErr
	}
	f.seq++
	file := &fakeInconsistentOpenFile{ops: f, path: path}
	f.hydratedFiles = append(f.hydratedFiles, file)
	return file, nil
}

// currentIno — inode из текущей identity (гидратация перезаписывает только
// OnDiskDataSize).
func (f *fakeInconsistentOps) currentIno(path string) uint64 {
	if info := f.standard[path]; info != nil {
		if b := info.FileIdentityBytes(); len(b) >= 8 {
			return binary.LittleEndian.Uint64(b)
		}
	}
	return f.inoIdx[path]
}

func (f *fakeInconsistentOps) BackendSHA256(ctx context.Context, fsPath string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("backendsha:" + fsPath)
	if f.beSHAEr != nil {
		return "", f.beSHAEr
	}
	return f.beSHA[fsPath], nil
}

func (f *fakeInconsistentOps) LocalSHA256(path string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("localsha:" + path)
	if f.loSHAEr != nil {
		return "", f.loSHAEr
	}
	return f.loSHA[path], nil
}

func (f *fakeInconsistentOps) Dehydrate(ctx context.Context, target DehydrateTarget) DehydrateResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.lastDehydrateSeq = f.seq
	f.record(fmt.Sprintf("dehydrate:%s class=%d size=%d", target.Path, target.Class, target.Size))
	if f.dehydResult.Outcome != DehydrateOk {
		return f.dehydResult
	}
	// Модель фильтра: update-дегидратация сбрасывает OnDiskDataSize и
	// выделение (F26); не-нулевые postDehydrate* — «пост-состояние не
	// достигнуто» (платформа не сняла выделение/объём).
	onDisk := int64(0)
	if f.postDehydrateOnDisk >= 0 {
		onDisk = f.postDehydrateOnDisk
	}
	f.standard[target.Path] = zombieStandardInfo(f.currentIno(target.Path), onDisk)
	if f.postDehydrateAlloc >= 0 {
		f.allocs[target.Path] = f.postDehydrateAlloc
	} else {
		f.allocs[target.Path] = 0
	}
	return DehydrateResult{Outcome: DehydrateOk, Size: target.Size}
}

// TestIsInconsistentPlaceholder — класс «рассогласованный плейсхолдер»:
// дегидратированный (onDisk == 0) размером и выделением не меньше порога —
// да; здоровый дегидратированный (alloc 0) — нет; гидратированный (onDisk > 0)
// — нет; малый файл — нет.
func TestIsInconsistentPlaceholder(t *testing.T) {
	floor := InconsistentAllocFloor
	cases := []struct {
		name              string
		size, onDisk, all int64
		want              bool
	}{
		{"zombie", 1 << 30, 0, 1 << 30, true},
		{"zombie_alloc_units", floor, 0, floor, true},
		{"healthy_dehydrated", 1 << 30, 0, 0, false},
		{"hydrated", 1 << 30, 1 << 30, 1 << 30, false},
		{"small_file", floor - 1, 0, floor - 1, false},
		{"size_below_floor", floor - 1, 0, 1 << 30, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsInconsistentPlaceholder(tc.size, tc.onDisk, tc.all); got != tc.want {
				t.Fatalf("IsInconsistentPlaceholder(%d,%d,%d) = %v, ожидается %v", tc.size, tc.onDisk, tc.all, got, tc.want)
			}
		})
	}
}

// TestRepairInconsistentReport — спека «Отчёт без мутаций»: без --apply
// только чтения (атрибуты, STANDARD, выделение, индекс, листинг backend) и
// строка report; ни одной мутации.
func TestRepairInconsistentReport(t *testing.T) {
	ops := newFakeInconsistentOps(`C:\z`)
	ops.seedZombie(t, 2*HydrateChunk, 42)
	req := InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`}
	res := RepairInconsistent(context.Background(), ops, req)
	if res.Verb != "report" {
		t.Fatalf("Verb = %q, ожидается report (Code=%q Reason=%q)", res.Verb, res.Code, res.Reason)
	}
	if res.Size != 2*HydrateChunk || res.OnDisk != 0 || res.Alloc != 2*HydrateChunk {
		t.Fatalf("наблюдение отчёта: %+v", res)
	}
	if m := ops.mutations(); len(m) != 0 {
		t.Fatalf("отчёт выполнил мутации: %v", m)
	}
	for _, s := range ops.journalSnapshot() {
		if !strings.HasPrefix(s, "lstat:") && !strings.HasPrefix(s, "standard:") &&
			!strings.HasPrefix(s, "alloc:") && !strings.HasPrefix(s, "index:") && !strings.HasPrefix(s, "list:") {
			t.Fatalf("в журнале отчёта неожиданная операция %q", s)
		}
	}
}

// TestRepairInconsistentApply — спека «Успешный ремонт»: порядок — гидратация
// диапазонами HydrateChunk по порядку → верификация OnDiskDataSize → равенство
// SHA-256 → Dehydrate → пост-состояние (alloc 0, OnDisk 0); строка ok.
func TestRepairInconsistentApply(t *testing.T) {
	ops := newFakeInconsistentOps(`C:\z`)
	size := 2 * HydrateChunk
	ops.seedZombie(t, size, 42)
	req := InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true}
	res := RepairInconsistent(context.Background(), ops, req)
	if res.Verb != "ok" || res.Code != "" {
		t.Fatalf("итог = %+v, ожидается ok", res)
	}
	if res.Size != size || res.OnDisk != 0 || res.Alloc != 0 || !res.HashVerified {
		t.Fatalf("пост-состояние результата: %+v", res)
	}
	// Порядок журнала: чтения, две гидрации по порядку, верификация
	// гидратации (standard), обе SHA, дегидратация, пост-состояние
	// (standard + alloc).
	want := []string{
		"lstat:", "standard:", "alloc:", "index:", "list:",
		fmt.Sprintf("hydrate:%s:[0,%d)", fakeZombiePath, HydrateChunk),
		fmt.Sprintf("hydrate:%s:[%d,%d)", fakeZombiePath, HydrateChunk, 2*HydrateChunk),
		"standard:", "backendsha:", "localsha:", "dehydrate:", "standard:", "alloc:",
	}
	js := ops.journalSnapshot()
	if len(js) != len(want) {
		t.Fatalf("журнал = %v, ожидается шаблон %v", js, want)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(js[i], prefix) {
			t.Fatalf("журнал[%d] = %q, ожидается префикс %q", i, js[i], prefix)
		}
	}
	// Пост-состояние фильтра: дегидратирован, выделение снято.
	if alloc := ops.allocs[fakeZombiePath]; alloc != 0 {
		t.Fatalf("выделение после ремонта = %d, ожидается 0", alloc)
	}
}

// TestRepairInconsistentKeepHydrated — спека «Оставить гидратированным»:
// с --apply --keep-hydrated дегидратация не вызывается, итог ok после сверки.
func TestRepairInconsistentKeepHydrated(t *testing.T) {
	ops := newFakeInconsistentOps(`C:\z`)
	size := HydrateChunk
	ops.seedZombie(t, size, 42)
	req := InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true, KeepHydrated: true}
	res := RepairInconsistent(context.Background(), ops, req)
	if res.Verb != "ok" || !res.HashVerified {
		t.Fatalf("итог = %+v, ожидается ok после сверки", res)
	}
	for _, s := range ops.journalSnapshot() {
		if strings.HasPrefix(s, "dehydrate:") {
			t.Fatalf("keep-hydrated вызвал дегидратацию: %v", ops.journalSnapshot())
		}
	}
	if res.OnDisk != size {
		t.Fatalf("on_disk итога = %d, ожидается %d (файл остался гидратированным)", res.OnDisk, size)
	}
}

// TestRepairInconsistentPostStateVerifyFailed — спека «Пост-состояние не
// достигнуто»: Dehydrate вернул ok, но платформа не сняла «зомби»-выделение
// (alloc > 0) либо OnDiskDataSize остался больше 0 — verify_failed (тест
// падает при удалении проверки пост-состояния); hydrated=/on_disk= —
// фактически измеренное состояние (ревью итерации 2, п. 8).
func TestRepairInconsistentPostStateVerifyFailed(t *testing.T) {
	size := HydrateChunk
	cases := []struct {
		name                string
		postOnDisk, postAll int64
		wantOnDisk          int64
		wantAlloc           int64
		wantHydrated        bool
	}{
		// Выделение не снято, данные дегидратированы: verify_failed,
		// hydrated=false (данных на диске нет — измеренное состояние).
		{"alloc_kept", -1, size, 0, size, false},
		// OnDiskDataSize не сброшен (данные остались на диске целиком):
		// verify_failed, hydrated=true — файл и вправду гидратирован.
		{"on_disk_kept", size, -1, size, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := newFakeInconsistentOps(`C:\z`)
			ops.seedZombie(t, size, 42)
			ops.postDehydrateOnDisk = tc.postOnDisk
			ops.postDehydrateAlloc = tc.postAll
			req := InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true}
			res := RepairInconsistent(context.Background(), ops, req)
			if res.Verb != "error" || res.Code != "verify_failed" {
				t.Fatalf("итог = %+v, ожидается error code=verify_failed (пост-состояние не достигнуто)", res)
			}
			if res.OnDisk != tc.wantOnDisk || res.Alloc != tc.wantAlloc {
				t.Fatalf("наблюдение on_disk=%d alloc=%d, ожидается %d/%d (измеренное пост-состояние)", res.OnDisk, res.Alloc, tc.wantOnDisk, tc.wantAlloc)
			}
			if res.HashVerified != tc.wantHydrated {
				t.Fatalf("hydrated=%t, ожидается %t (фактически измеренное состояние)", res.HashVerified, tc.wantHydrated)
			}
			dehyd := 0
			for _, s := range ops.mutations() {
				if strings.HasPrefix(s, "dehydrate:") {
					dehyd++
				}
			}
			if dehyd != 1 {
				t.Fatalf("вызовов дегидратации = %d, ожидается 1 (пост-проверка не ретраит)", dehyd)
			}
		})
	}
}

// TestRepairInconsistentRefuses — таблица отказов: outside_root, not_found,
// is_directory, not_placeholder, not_in_index, not_synced, backend_mismatch,
// hub_unavailable; skipped reason=consistent для здорового; hash_mismatch и
// dehydrate_failed оставляют файл гидратированным (дегидратация при
// hash_mismatch не вызывается).
func TestRepairInconsistentRefuses(t *testing.T) {
	size := HydrateChunk
	build := func(t *testing.T, mutate func(f *fakeInconsistentOps)) (*fakeInconsistentOps, InconsistentRequest) {
		t.Helper()
		ops := newFakeInconsistentOps(`C:\z`)
		ops.seedZombie(t, size, 42)
		mutate(ops)
		return ops, InconsistentRequest{Path: fakeZombiePath, Root: `C:\z`, Apply: true}
	}
	cases := []struct {
		name       string
		mutate     func(f *fakeInconsistentOps)
		req        func(req InconsistentRequest) InconsistentRequest
		wantCode   string
		wantReason string
		wantVerb   string
	}{
		{"outside_root", func(f *fakeInconsistentOps) {}, func(r InconsistentRequest) InconsistentRequest {
			r.Path = `C:\other\file.bin`
			return r
		}, "outside_root", "", "error"},
		{"not_found", func(f *fakeInconsistentOps) {
			f.lstatEr[fakeZombiePath] = errors.New("gone")
		}, nil, "not_found", "", "error"},
		{"is_directory", func(f *fakeInconsistentOps) {
			f.isDir[fakeZombiePath] = true
		}, nil, "is_directory", "", "error"},
		{"not_placeholder", func(f *fakeInconsistentOps) {
			f.noPh[fakeZombiePath] = true
		}, nil, "not_placeholder", "", "error"},
		{"not_in_index", func(f *fakeInconsistentOps) {
			delete(f.inoIdx, fakeZombiePath)
		}, nil, "not_in_index", "", "error"},
		{"not_synced", func(f *fakeInconsistentOps) {
			info := zombieStandardInfo(42, 0)
			info.InSyncState = cfapi.InSyncStateNotInSync
			f.standard[fakeZombiePath] = info
		}, nil, "not_synced", "", "error"},
		{"backend_mismatch_inode", func(f *fakeInconsistentOps) {
			f.entries["/docs"] = []BackendEntry{{Name: "zombie.bin", Inode: 43, Size: size}}
		}, nil, "backend_mismatch", "", "error"},
		{"backend_mismatch_size", func(f *fakeInconsistentOps) {
			f.entries["/docs"] = []BackendEntry{{Name: "zombie.bin", Inode: 42, Size: size - 1}}
		}, nil, "backend_mismatch", "", "error"},
		{"backend_mismatch_absent", func(f *fakeInconsistentOps) {
			f.entries["/docs"] = nil
		}, nil, "backend_mismatch", "", "error"},
		{"hub_unavailable", func(f *fakeInconsistentOps) {
			f.listEr["/docs"] = errors.New("hub down")
		}, nil, "hub_unavailable", "", "error"},
		{"healthy_consistent", func(f *fakeInconsistentOps) {
			f.allocs[fakeZombiePath] = 0
		}, func(r InconsistentRequest) InconsistentRequest {
			r.Apply = false
			return r
		}, "", "consistent", "skipped"},
		{"hash_mismatch", func(f *fakeInconsistentOps) {
			f.loSHA[fakeZombiePath] = "other-sum"
		}, nil, "hash_mismatch", "", "error"},
		{"dehydrate_failed", func(f *fakeInconsistentOps) {
			f.dehydResult = DehydrateResult{Outcome: DehydrateFailed, Code: DehydrateCodeUpdateFailed}
		}, nil, "dehydrate_failed", "", "error"},
		// Гидратация падает на первом диапазоне: hydrated= — измеренное
		// состояние (false; ревью итерации 2, п. 8), дегидратации нет.
		{"hydrate_failed_first_range", func(f *fakeInconsistentOps) {
			f.hydrateFailOff = 0
		}, nil, "hydrate_failed", "", "error"},
		// Верификация гидратации не доказана (STANDARD-запрос шага 8
		// отвечает ошибкой при успешных диапазонах): verify_failed,
		// hydrated=false (не доказано — true не печатается).
		{"hydration_unverified", func(f *fakeInconsistentOps) {
			f.stdErrFrom = 2
		}, nil, "verify_failed", "", "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops, req := build(t, tc.mutate)
			if tc.req != nil {
				req = tc.req(req)
			}
			res := RepairInconsistent(context.Background(), ops, req)
			if res.Verb != tc.wantVerb || res.Code != tc.wantCode || res.Reason != tc.wantReason {
				t.Fatalf("итог = %+v, ожидается verb=%q code=%q reason=%q", res, tc.wantVerb, tc.wantCode, tc.wantReason)
			}
			switch tc.wantCode {
			case "hash_mismatch":
				if !res.HashVerified {
					t.Fatal("hash_mismatch должен оставить файл гидратированным (hydrated=true)")
				}
				for _, s := range ops.mutations() {
					if strings.HasPrefix(s, "dehydrate:") {
						t.Fatalf("hash_mismatch вызвал дегидратацию: %v", ops.mutations())
					}
				}
			case "dehydrate_failed":
				if !res.HashVerified {
					t.Fatal("dehydrate_failed должен оставить файл гидратированным (hydrated=true)")
				}
			case "hydrate_failed", "verify_failed":
				// Гидратация не доказана: hydrated= — измеренное состояние
				// (false), дегидратация не вызывается (ревью итерации 2, п. 8).
				if res.HashVerified {
					t.Fatalf("код %q: гидратация не доказана, hydrated=true неверно", tc.wantCode)
				}
				for _, s := range ops.mutations() {
					if strings.HasPrefix(s, "dehydrate:") {
						t.Fatalf("код %q вызвал дегидратацию: %v", tc.wantCode, ops.mutations())
					}
				}
			case "hub_unavailable", "backend_mismatch", "not_synced", "not_in_index", "not_placeholder", "is_directory", "not_found", "outside_root":
				if res.HashVerified {
					t.Fatalf("код %q: гидрации быть не должно (hydrated=true)", tc.wantCode)
				}
				if m := ops.mutations(); len(m) != 0 {
					t.Fatalf("код %q: отказ выполнил мутации: %v", tc.wantCode, m)
				}
			}
		})
	}
}

// TestRepairInconsistentLine — грамматика четырёх строк-итогов: префикс
// `[progress] repair-inconsistent: `, path — последний токен.
func TestRepairInconsistentLine(t *testing.T) {
	cases := []struct {
		name string
		res  InconsistentResult
		want string
	}{
		{"ok", InconsistentResult{Verb: "ok", Size: 1048576, OnDisk: 0, Alloc: 0, HashVerified: true},
			"[progress] repair-inconsistent: ok size=1048576 on_disk=0 alloc=0 sha256=verified path=C:\\z\\f.bin"},
		{"report", InconsistentResult{Verb: "report", Size: 1048576, OnDisk: 0, Alloc: 1048576},
			"[progress] repair-inconsistent: report size=1048576 on_disk=0 alloc=1048576 path=C:\\z\\f.bin"},
		{"skipped", InconsistentResult{Verb: "skipped", Reason: "consistent"},
			"[progress] repair-inconsistent: skipped reason=consistent path=C:\\z\\f.bin"},
		{"error", InconsistentResult{Verb: "error", Code: "hash_mismatch", HashVerified: true},
			"[progress] repair-inconsistent: error code=hash_mismatch hydrated=true path=C:\\z\\f.bin"},
		{"error_fatal", InconsistentResult{Verb: "error", Code: "state_dir_unavailable"},
			"[progress] repair-inconsistent: error code=state_dir_unavailable hydrated=false path=C:\\z\\f.bin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.res.Line(`C:\z\f.bin`); got != tc.want {
				t.Fatalf("строка = %q, ожидается %q", got, tc.want)
			}
		})
	}
	if got, want := InconsistentFatal("no_state_dir", fakeZombiePath), "[progress] repair-inconsistent: error code=no_state_dir hydrated=false path="+fakeZombiePath; got != want {
		t.Fatalf("fatal = %q, ожидается %q", got, want)
	}
}
