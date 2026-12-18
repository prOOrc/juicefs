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

// Тесты ремонта деградировавшего плейсхолдера (change add-clouddrive-repair,
// задача 1.2; сценарии спеки specs/clouddrive-repair/spec.md): таблица
// классификации цели шага 2 без файловой системы (not_found / is_directory /
// skipped placeholder / not_degraded); поток ok — порядок вызовов, identity
// 8 байт LE, обезвоживающий набор флагов, постусловие; каждый отказ
// (outside_root, not_in_index, size_mismatch, convert_failed,
// verify_failed, pin_failed); open_timeout на истёкшем watchdog-ctx БЕЗ
// выхода из процесса (watchdog — в CLI-обвязке, решение design-ревью 16.12);
// грамматика итоговой строки, включая путь с пробелами. Файловая система и
// cldapi.dll не вызываются — RepairOps подменён.
package cfprovider

import (
	"context"
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// repairDegradedAttrs — атрибуты деградировавшей записи (proposal: 0x401020
// — ARCHIVE|OFFLINE|RECALL_ON_DATA_ACCESS, REPARSE_POINT сброшен).
var repairDegradedAttrs = uint32(windows.FILE_ATTRIBUTE_ARCHIVE | windows.FILE_ATTRIBUTE_OFFLINE | windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS)

// fakeRepairOps — подмена операций ремонта: тесты задают ответы каждого шага
// и читают записанные вызовы (порядок, аргументы).
type fakeRepairOps struct {
	attrs    uint32
	size     int64
	isDir    bool
	lstatErr error

	ino       uint64
	expected  int64
	lookupErr error

	convertErr error

	state      uint32
	onDisk     int64
	stateSize  int64
	stateErr   error
	pinErr     error
	pinEnabled bool

	calls       []string
	gotPath     string
	gotIdentity []byte
	gotFlags    uint32
}

func (f *fakeRepairOps) Lstat(path string) (uint32, int64, bool, error) {
	f.calls = append(f.calls, "lstat")
	if f.lstatErr != nil {
		return 0, 0, false, f.lstatErr
	}
	return f.attrs, f.size, f.isDir, nil
}

func (f *fakeRepairOps) Lookup(path string) (uint64, int64, error) {
	f.calls = append(f.calls, "lookup")
	if f.lookupErr != nil {
		return 0, 0, f.lookupErr
	}
	return f.ino, f.expected, nil
}

func (f *fakeRepairOps) Convert(path string, identity []byte, flags uint32) error {
	f.calls = append(f.calls, "convert")
	f.gotPath = path
	f.gotIdentity = append([]byte(nil), identity...)
	f.gotFlags = flags
	return f.convertErr
}

func (f *fakeRepairOps) State(path string) (uint32, int64, int64, error) {
	f.calls = append(f.calls, "state")
	if f.stateErr != nil {
		return 0, 0, 0, f.stateErr
	}
	return f.state, f.onDisk, f.stateSize, nil
}

func (f *fakeRepairOps) Pin(path string) error {
	f.calls = append(f.calls, "pin")
	return f.pinErr
}

// newRepairOps — деградировавший файл по умолчанию: атрибуты 0x401020,
// записи в индексе есть (expected=-1 — размер индексом не задан),
// постусловие после convert валидно.
func newRepairOps() *fakeRepairOps {
	return &fakeRepairOps{
		attrs:     repairDegradedAttrs,
		size:      100,
		ino:       42,
		expected:  -1,
		state:     cfapi.PlaceholderStatePlaceholder | cfapi.PlaceholderStateInSync,
		onDisk:    0,
		stateSize: 100,
	}
}

func TestRepairClassifyTarget(t *testing.T) {
	const root = `C:\agioroot`
	cases := []struct {
		name       string
		mutate     func(*fakeRepairOps)
		wantVerb   string
		wantCode   string
		wantReason string
	}{
		{"несуществующая цель — not_found", func(o *fakeRepairOps) { o.lstatErr = os.ErrNotExist }, "error", "not_found", ""},
		{"каталог — is_directory", func(o *fakeRepairOps) { o.isDir = true }, "error", "is_directory", ""},
		{"уже плейсхолдер (UNPINNED) — skipped placeholder, convert не вызывается", func(o *fakeRepairOps) {
			o.attrs = windows.FILE_ATTRIBUTE_ARCHIVE | fileAttrUnpinned
		}, "skipped", "", "placeholder"},
		{"уже плейсхолдер (PINNED) — skipped placeholder", func(o *fakeRepairOps) {
			o.attrs = windows.FILE_ATTRIBUTE_ARCHIVE | fileAttrPinned | windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS
		}, "skipped", "", "placeholder"},
		{"REPARSE_POINT в эффективном виде не является признаком — деградировавший", func(o *fakeRepairOps) {
			o.attrs = windows.FILE_ATTRIBUTE_ARCHIVE | windows.FILE_ATTRIBUTE_REPARSE_POINT | windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS
		}, "ok", "", ""},
		{"обычный файл без RECALL_ON_DATA_ACCESS — not_degraded", func(o *fakeRepairOps) {
			o.attrs = windows.FILE_ATTRIBUTE_ARCHIVE
		}, "error", "not_degraded", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ops := newRepairOps()
			c.mutate(ops)
			res := Repair(context.Background(), ops, RepairRequest{Path: root + `\docs\report.mov`, Root: root})
			if res.Verb != c.wantVerb || res.Code != c.wantCode || res.Reason != c.wantReason {
				t.Fatalf("итог = %+v, ожидается verb=%q code=%q reason=%q", res, c.wantVerb, c.wantCode, c.wantReason)
			}
			// Классификация ДО изменения: skipped/отказы шага 2 — convert не вызывался
			// (для ok-итога путь как раз доходит до convert).
			if c.wantVerb != "ok" {
				for _, call := range ops.calls {
					if call == "convert" {
						t.Fatalf("convert вызван, хотя классификация должна была остановить: %v", ops.calls)
					}
				}
			}
		})
	}
}

func TestRepairOutsideRoot(t *testing.T) {
	ops := newRepairOps()
	cases := []struct {
		name string
		path string
		root string
	}{
		{"путь вне корня", `C:\elsewhere\docs\report.mov`, `C:\agioroot`},
		{"сам корень — строго внутри не выполнено", `C:\agioroot`, `C:\agioroot`},
		{"выход через ..", `C:\agioroot\..\other\x.txt`, `C:\agioroot`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := Repair(context.Background(), ops, RepairRequest{Path: c.path, Root: c.root})
			if res.Verb != "error" || res.Code != "outside_root" {
				t.Fatalf("итог = %+v, ожидается error code=outside_root", res)
			}
			// Вне корня файловая система не трогается вовсе.
			if len(ops.calls) != 0 {
				t.Fatalf("операции вызывались вне корня: %v", ops.calls)
			}
		})
	}
	// Регистронезависимость (Windows): корень в другом регистре — внутри.
	res := Repair(context.Background(), ops, RepairRequest{Path: `C:\AGIOROOT\docs\x.txt`, Root: `C:\agioroot`})
	if res.Code == "outside_root" {
		t.Fatalf("регистр корня не должен влиять (Rel без учёта регистра), итог = %+v", res)
	}
}

func TestRepairOK(t *testing.T) {
	ops := newRepairOps()
	req := RepairRequest{Path: `C:\agioroot\docs\my file.mov`, Root: `C:\agioroot`, Pin: true}
	res := Repair(context.Background(), ops, req)
	if res.Verb != "ok" {
		t.Fatalf("итог = %+v, ожидается ok", res)
	}
	if res.SizeFile != 100 || res.OnDisk != 0 {
		t.Fatalf("ok без постусловия: size=%d on_disk=%d", res.SizeFile, res.OnDisk)
	}
	// Порядок вызовов: классификация → индекс → convert → состояние → pin.
	want := []string{"lstat", "lookup", "convert", "state", "pin"}
	if strings.Join(ops.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("порядок вызовов = %v, ожидается %v", ops.calls, want)
	}
	// Identity — 8 байт LE inode из индекса.
	if len(ops.gotIdentity) != 8 || binary.LittleEndian.Uint64(ops.gotIdentity) != 42 {
		t.Fatalf("identity = %v, ожидается 8 байт LE inode 42", ops.gotIdentity)
	}
	// Обезвоживающий набор флагов: DEHYDRATE|MARK_IN_SYNC.
	if ops.gotFlags != cfapi.ConvertFlagDehydrate|cfapi.ConvertFlagMarkInSync {
		t.Fatalf("флаги convert = 0x%08x, ожидается DEHYDRATE|MARK_IN_SYNC", ops.gotFlags)
	}
	if ops.gotPath != req.Path {
		t.Fatalf("convert получил путь %q, ожидается %q", ops.gotPath, req.Path)
	}
}

func TestRepairFailures(t *testing.T) {
	const root = `C:\agioroot`
	cases := []struct {
		name     string
		mutate   func(*fakeRepairOps)
		pin      bool
		wantCode string
	}{
		{"нет записи в индексе — not_in_index, convert не вызывался", func(o *fakeRepairOps) { o.lookupErr = context.Canceled }, false, "not_in_index"},
		{"размер не совпадает — size_mismatch с обоими размерами, convert не вызывался", func(o *fakeRepairOps) { o.expected = 555 }, false, "size_mismatch"},
		{"отказ преобразования — convert_failed", func(o *fakeRepairOps) { o.convertErr = context.DeadlineExceeded }, false, "convert_failed"},
		{"отказ постусловия: OnDiskDataSize > 0 — verify_failed", func(o *fakeRepairOps) { o.onDisk = 10 }, false, "verify_failed"},
		{"отказ постусловия: не плейсхолдер — verify_failed", func(o *fakeRepairOps) { o.state = 0 }, false, "verify_failed"},
		{"отказ постусловия: размер изменился — verify_failed", func(o *fakeRepairOps) { o.expected = 100; o.stateSize = 101 }, false, "verify_failed"},
		{"отказ запроса состояния — verify_failed", func(o *fakeRepairOps) { o.stateErr = context.Canceled }, false, "verify_failed"},
		{"отказ pin — pin_failed", func(o *fakeRepairOps) { o.pinErr = context.Canceled }, true, "pin_failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ops := newRepairOps()
			c.mutate(ops)
			res := Repair(context.Background(), ops, RepairRequest{Path: root + `\docs\x.mov`, Root: root, Pin: c.pin})
			if res.Verb != "error" || res.Code != c.wantCode {
				t.Fatalf("итог = %+v, ожидается error code=%s", res, c.wantCode)
			}
			if c.wantCode == "not_in_index" || c.wantCode == "size_mismatch" {
				for _, call := range ops.calls {
					if call == "convert" {
						t.Fatalf("convert вызван при %s: %v", c.wantCode, ops.calls)
					}
				}
			}
		})
	}
	// size_mismatch: оба размера в результате для строки.
	ops := newRepairOps()
	ops.expected = 555
	res := Repair(context.Background(), ops, RepairRequest{Path: root + `\docs\x.mov`, Root: root})
	if res.SizeIndex != 555 || res.SizeFile != 100 {
		t.Fatalf("size_mismatch без размеров: %+v", res)
	}
}

func TestRepairWatchdogContext(t *testing.T) {
	// Истёкший watchdog-ctx (CLI строит context.WithTimeout) — open_timeout
	// ДО преобразования: чистая логика без exit (застрявший syscall
	// прерывает только os.Exit CLI-обвязки).
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond) // гарантированный истёкший срок
	ops := newRepairOps()
	res := Repair(ctx, ops, RepairRequest{Path: `C:\agioroot\docs\x.mov`, Root: `C:\agioroot`})
	if res.Verb != "error" || res.Code != "open_timeout" {
		t.Fatalf("итог = %+v, ожидается error code=open_timeout", res)
	}
	for _, call := range ops.calls {
		if call == "convert" || call == "state" || call == "pin" {
			t.Fatalf("мутация после истечения watchdog: %v", ops.calls)
		}
	}
}

func TestRepairLineGrammar(t *testing.T) {
	cases := []struct {
		name string
		res  RepairResult
		path string
		want string
	}{
		{
			"ok",
			RepairResult{Verb: "ok", SizeFile: 123456, OnDisk: 0},
			`C:\agioroot\docs\a b.mov`,
			`[progress] repair: ok size=123456 on_disk=0 path=C:\agioroot\docs\a b.mov`,
		},
		{
			"skipped placeholder",
			RepairResult{Verb: "skipped", Reason: "placeholder"},
			`C:\agioroot\ok.txt`,
			`[progress] repair: skipped reason=placeholder path=C:\agioroot\ok.txt`,
		},
		{
			"error без размеров",
			RepairResult{Verb: "error", Code: "not_degraded"},
			`C:\agioroot\plain.txt`,
			`[progress] repair: error code=not_degraded path=C:\agioroot\plain.txt`,
		},
		{
			"error size_mismatch с обоими размерами",
			RepairResult{Verb: "error", Code: "size_mismatch", SizeIndex: 555, SizeFile: 100},
			`C:\agioroot\x.mov`,
			`[progress] repair: error code=size_mismatch size_index=555 size_file=100 path=C:\agioroot\x.mov`,
		},
		{
			"error open_timeout",
			RepairResult{Verb: "error", Code: "open_timeout"},
			`C:\agioroot\docs\hang mov.mov`,
			`[progress] repair: error code=open_timeout path=C:\agioroot\docs\hang mov.mov`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.res.Line(c.path); got != c.want {
				t.Fatalf("строка =\n%q\nожидается\n%q", got, c.want)
			}
		})
	}
}
