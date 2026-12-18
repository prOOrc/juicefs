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

// Тесты пула выгрузки (задачи 5.2–5.4): классификация close-уведомлений,
// выгрузка нового файла с заменой на дегидратированный плейсхолдер после
// подтверждённого Flush (U18-α replace-after-upload — конверсия user-файла
// из подключённого serve-процесса отвергается фильтром), изменённый
// плейсхолдер (SetInSync после Flush), пропуск in-sync, отказ Flush без
// финализации (write-back выключен), коалисинг по пути с injectable часами,
// повтор при отказе в совместном доступе, занятость файла при удалении на
// финализации, отказ/гонка пересоздания, сквозной прогон очереди диспетчера.
// cldapi.dll не вызывается — ingestStore, ingestBackend, placeholderStore и
// remover подменные (инвариант «Движок проверяется без CfAPI»).
package cfprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
	"github.com/juicedata/juicefs/pkg/meta"
)

// opLog — общий журнал вызовов backend/store: порядок операций выгрузки
// (create/write/truncate/flush → convert или insync).
type opLog struct {
	mu  sync.Mutex
	ops []string
}

func (l *opLog) add(op string) {
	l.mu.Lock()
	l.ops = append(l.ops, op)
	l.mu.Unlock()
}

func (l *opLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ops...)
}

func (l *opLog) kinds() []string {
	ops := l.snapshot()
	kinds := make([]string, len(ops))
	for i, op := range ops {
		kinds[i] = strings.SplitN(op, ":", 2)[0]
	}
	return kinds
}

// fakeIngestBackend — подменный ingestBackend: записи в памяти; существующие
// записи (карта files) Create отвечает EEXIST — проверка OpenWrite-ветки.
// Каталоги — карта dirs (этап 6: mkdir/rmdir/rename каталогов). Ошибки
// deleteErr/renameErr/mkdirErr — симуляция недоступного hub (журнал/replay);
// flushGate/writeGate — блокировки для тестов отмены выгрузки (6.5).
type fakeIngestBackend struct {
	mu        sync.Mutex
	log       *opLog
	files     map[string][]byte // существующие записи backend
	dirs      map[string]bool   // существующие каталоги backend
	inodes    map[string]uint64 // inode записи backend по пути
	nextIno   uint64
	flushErr  syscall.Errno // ошибка Flush созданных/открытых файлов
	writeErr  syscall.Errno // ошибка Pwrite (отказ записи порции, change fix-cfapi-write-meta-create: терминальный исход)
	deleteErr syscall.Errno // ошибка Delete/Rmdir (недоступный hub)
	// deleteErrPaths — отказ Delete по конкретным путям (симуляция частичного
	// сбоя — ротация replayer'а, fix-1.2).
	deleteErrPaths map[string]syscall.Errno
	renameErr      syscall.Errno // ошибка Rename
	mkdirErr       syscall.Errno // ошибка Mkdir
	creates        int
	opens          int
	deletes        int
	rmdirs         int
	mkdirs         int
	renames        int
	flushGate      chan struct{} // Flush блокируется до закрытия канала (6.5)
	writeGate      chan struct{} // первая Pwrite блокируется до закрытия канала
}

// createsCount — синхронизированное чтение счётчика Create (горутина
// воркера инкрементирует, тест читает — ревью финал M2, -race).
func (b *fakeIngestBackend) createsCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.creates
}

func newFakeIngestBackend(log *opLog) *fakeIngestBackend {
	return &fakeIngestBackend{log: log, files: map[string][]byte{}, dirs: map[string]bool{}, inodes: map[string]uint64{}, nextIno: 100}
}

func (b *fakeIngestBackend) Create(ctx meta.Context, path string) (ingestFile, syscall.Errno) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.creates++
	if _, ok := b.files[path]; ok {
		return nil, syscall.EEXIST
	}
	b.nextIno++
	b.files[path] = nil
	b.inodes[path] = b.nextIno
	b.log.add("create:" + path)
	return &fakeIngestFile{b: b, path: path, ino: b.nextIno, flushErr: b.flushErr, writeErr: b.writeErr}, 0
}

func (b *fakeIngestBackend) OpenWrite(ctx meta.Context, path string) (ingestFile, syscall.Errno) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.files[path]; !ok {
		return nil, syscall.ENOENT
	}
	b.opens++
	b.log.add("open:" + path)
	return &fakeIngestFile{b: b, path: path, ino: b.inodes[path], flushErr: b.flushErr, writeErr: b.writeErr}, 0
}

func (b *fakeIngestBackend) Rename(ctx meta.Context, oldpath, newpath string) syscall.Errno {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.renames++
	if b.renameErr != 0 {
		return b.renameErr
	}
	data, ok := b.files[oldpath]
	if !ok {
		if !b.dirs[oldpath] {
			return syscall.ENOENT
		}
		delete(b.dirs, oldpath)
		b.dirs[newpath] = true
		ino := b.inodes[oldpath]
		delete(b.inodes, oldpath)
		b.inodes[newpath] = ino
		b.log.add("rename:" + oldpath + "->" + newpath)
		return 0
	}
	delete(b.files, oldpath)
	b.files[newpath] = data
	ino := b.inodes[oldpath]
	delete(b.inodes, oldpath)
	b.inodes[newpath] = ino
	b.log.add("rename:" + oldpath + "->" + newpath)
	return 0
}

func (b *fakeIngestBackend) Delete(ctx meta.Context, path string) syscall.Errno {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deletes++
	if eno, ok := b.deleteErrPaths[path]; ok {
		return eno
	}
	if b.deleteErr != 0 {
		return b.deleteErr
	}
	if _, ok := b.files[path]; ok {
		delete(b.files, path)
		delete(b.inodes, path)
		b.log.add("delete:" + path)
		return 0
	}
	if b.dirs[path] {
		// Модель fs.Delete (Delete0): каталог — Rmdir; непустой — ENOTEMPTY
		// (деконпозиция executeDeleteOp, fix-1.2).
		for other := range b.dirs {
			if other != path && strings.HasPrefix(other, path+"/") {
				return syscall.ENOTEMPTY
			}
		}
		for other := range b.files {
			if strings.HasPrefix(other, path+"/") {
				return syscall.ENOTEMPTY
			}
		}
		delete(b.dirs, path)
		delete(b.inodes, path)
		b.log.add("rmdir:" + path)
		return 0
	}
	return syscall.ENOENT
}

func (b *fakeIngestBackend) Rmdir(ctx meta.Context, path string) syscall.Errno {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rmdirs++
	if b.deleteErr != 0 {
		return b.deleteErr
	}
	if !b.dirs[path] {
		return syscall.ENOENT
	}
	// Модель fs.Rmdir: непустой каталог — ENOTEMPTY (отложенное удаление
	// live-пути, change cfapi-delete-dir-defer) — та же семантика, что у
	// Delete ниже.
	for other := range b.dirs {
		if other != path && strings.HasPrefix(other, path+"/") {
			return syscall.ENOTEMPTY
		}
	}
	for other := range b.files {
		if strings.HasPrefix(other, path+"/") {
			return syscall.ENOTEMPTY
		}
	}
	delete(b.dirs, path)
	delete(b.inodes, path)
	b.log.add("rmdir:" + path)
	return 0
}

func (b *fakeIngestBackend) Mkdir(ctx meta.Context, path string) syscall.Errno {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mkdirs++
	if b.mkdirErr != 0 {
		return b.mkdirErr
	}
	if b.dirs[path] {
		return syscall.EEXIST
	}
	if _, ok := b.files[path]; ok {
		return syscall.EEXIST
	}
	b.nextIno++
	b.dirs[path] = true
	b.inodes[path] = b.nextIno
	b.log.add("mkdir:" + path)
	return 0
}

func (b *fakeIngestBackend) Stat(ctx meta.Context, path string) (uint64, bool, syscall.Errno) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.files[path]; ok {
		return b.inodes[path], false, 0
	}
	if b.dirs[path] {
		return b.inodes[path], true, 0
	}
	return 0, false, syscall.ENOENT
}

func (b *fakeIngestBackend) content(path string) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.files[path]...)
}

func (b *fakeIngestBackend) hasDir(path string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dirs[path]
}

func (b *fakeIngestBackend) inodeOf(path string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.inodes[path]
}

// fakeIngestFile — подменный открытый файл backend: данные пишутся в память
// сразу, Flush/Close фиксируются в журнале, Flush — с настраиваемой ошибкой;
// flushGate/writeGate backend'а — блокировки тестов отмены (6.5).
type fakeIngestFile struct {
	b        *fakeIngestBackend
	path     string
	ino      uint64
	flushErr syscall.Errno
	writeErr syscall.Errno // отказ Pwrite (change fix-cfapi-write-meta-create: терминальный исход «отказ записи»)
}

func (f *fakeIngestFile) Pwrite(ctx meta.Context, b []byte, off int64) (int, syscall.Errno) {
	f.b.mu.Lock()
	gate := f.b.writeGate
	f.b.mu.Unlock()
	if gate != nil {
		f.b.log.add("write-entered:" + f.path) // маркер входа в блокирующую запись
		<-gate
	}
	if f.writeErr != 0 {
		return 0, f.writeErr // отказ записи порции (порция не доезжает до данных)
	}
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	data := f.b.files[f.path]
	end := int(off) + len(b)
	if end > len(data) {
		grown := make([]byte, end)
		copy(grown, data)
		data = grown
	}
	copy(data[off:], b)
	f.b.files[f.path] = data
	f.b.log.add(fmt.Sprintf("write:%s:%d:%d", f.path, off, len(b)))
	return len(b), 0
}

func (f *fakeIngestFile) Truncate(ctx meta.Context, length uint64) syscall.Errno {
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	data := f.b.files[f.path]
	if int64(length) <= int64(len(data)) {
		data = data[:length]
	} else {
		grown := make([]byte, length)
		copy(grown, data)
		data = grown
	}
	f.b.files[f.path] = data
	f.b.log.add(fmt.Sprintf("truncate:%s:%d", f.path, length))
	return 0
}

func (f *fakeIngestFile) Flush(ctx meta.Context) syscall.Errno {
	f.b.mu.Lock()
	gate := f.b.flushGate
	f.b.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	f.b.log.add("flush:" + f.path)
	return f.flushErr
}

func (f *fakeIngestFile) Close(ctx meta.Context) syscall.Errno {
	f.b.mu.Lock()
	defer f.b.mu.Unlock()
	f.b.log.add("close:" + f.path)
	return 0
}

func (f *fakeIngestFile) Inode() meta.Ino { return meta.Ino(f.ino) }

// fakeIngestStore — подменный ingestStore: STANDARD-состояния путей в карте
// (запись без entry — plain-файл, запрос отвечает ошибкой — модель фильтра),
// SetInSync фиксируется (успех переводит состояние в placeholder|in-sync —
// модель фильтра). Ответы на blocked-уведомления (U19) — ackDelete/ackRename
// фиксируются (ровно один на job, статус).
type fakeIngestStore struct {
	mu          sync.Mutex
	log         *opLog
	states      map[string]uint32
	standard    map[string]*cfapi.CFPlaceholderStandardInfo
	standardErr error
	// standardCalls — счётчик STANDARD-запросов (change
	// fix-cfapi-self-event-identity 1.3: на сигнал close ровно один —
	// identity сигнала извлекается из уже выполняемого ответа).
	standardCalls int
	// standardGate/standardGatePath — симуляция блокирующего STANDARD-запроса
	// (pending-delete, U19): StandardInfo блокируется на gate для пути
	// standardGatePath (пустой — для всех), пока тест не закроет канал.
	standardGate     chan struct{}
	standardGatePath string
	// setSyncGate — симуляция блокирующего SetInSync (change
	// cfapi-ingest-read-deadline: CfOpenFileWithOplock ждёт разрыва чужого
	// оплока): вызов блокируется, пока тест не закроет канал; вход в вызов
	// фиксируется строкой insync-entered (выполнение — insync:, без «-»).
	setSyncGate chan struct{}
	setSyncErr  error
	setSyncs    []string
	// setSyncStateGate/setSyncStateErr — симуляция блокирующего/отказного
	// СБРОСА in-sync (change insync-size-mismatch-gate: тот же
	// CfOpenFileWithOplock под бюджетом финализации); вход фиксируется
	// строкой insync-state-entered (выполнение — insync-state:).
	setSyncStateGate chan struct{}
	setSyncStateErr  error
	setSyncStates    []fakeSyncState
	// facts/factsErr/factsCalls — модель PlaceholderFacts (change
	// cfapi-fetch-hydration-commitment): факты плейсхолдера для коммита
	// FETCH-гидрации и приведения объявленного размера; отсутствие записи —
	// «не плейсхолдер» (модель фильтра), factsErr — явный отказ запроса.
	// SetInSync/SetInSyncState правят InSync факта (модель фильтра).
	facts         map[string]placeholderFacts
	factsErr      error
	factsCalls    int
	deleteAcks    []fakeAck
	renameAcks    []fakeAck
	dehydrateAcks []fakeAck
}

// fakeSyncState — фиксация сброса in-sync (change
// insync-size-mismatch-gate): путь и выставленное состояние.
type fakeSyncState struct {
	path  string
	state uint32
}

// fakeAck — фиксация ответа на blocked-уведомление (U19).
type fakeAck struct {
	conn        cfapi.ConnectionKey
	transferKey cfapi.TransferKey
	requestKey  cfapi.RequestKey
	status      cfapi.NTStatus
}

func newFakeIngestStore(log *opLog) *fakeIngestStore {
	return &fakeIngestStore{log: log, states: map[string]uint32{}, standard: map[string]*cfapi.CFPlaceholderStandardInfo{}}
}

func (s *fakeIngestStore) StandardInfo(path string) (*cfapi.CFPlaceholderStandardInfo, error) {
	s.mu.Lock()
	gate, gatePath := s.standardGate, s.standardGatePath
	s.mu.Unlock()
	if gate != nil && (gatePath == "" || gatePath == path) {
		<-gate // pending-delete: CreateFile блокируется (U19)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.standardCalls++
	if s.standardErr != nil {
		return nil, s.standardErr
	}
	if info, ok := s.standard[path]; ok {
		return info, nil
	}
	// Нет записи — у пути нет плейсхолдерности (plain-файл).
	return nil, errFake("fake: not a cloud file")
}

// setStandard помечает путь плейсхолдером с заданным CF_IN_SYNC_STATE.
func (s *fakeIngestStore) setStandard(path string, inSync uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.standard[path] = &cfapi.CFPlaceholderStandardInfo{InSyncState: inSync}
}

// setModified — носитель подозрения «нетрекнутая локальная правка» (change
// cfapi-offline-edit-startup-reconcile, задача 4.1): ModifiedDataSize
// STANDARD-записи пути (грязные байты с последней синхронизации). Запись
// должна существовать (setStandard) — гейт-фикстура подозрения:
// setStandard(InSync) + setModified(>0). Отсутствие записи — Fatal (тихий
// no-op давал бы «подозрение без носителя» и немые падения дальних проверок).
func (s *fakeIngestStore) setModified(t *testing.T, path string, n int64) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.standard[path]
	if !ok {
		t.Fatalf("setModified %s: STANDARD-записи нет (сначала setStandard)", path)
	}
	info.ModifiedDataSize = n
}

func (s *fakeIngestStore) SetInSync(path string) error {
	s.mu.Lock()
	gate := s.setSyncGate
	s.mu.Unlock()
	if gate != nil {
		s.log.add("insync-entered:" + path) // вход в блокирующий вызов
		<-gate                              // CfOpenFileWithOplock ждёт разрыва чужого оплока
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.add("insync:" + path)
	if s.setSyncErr != nil {
		return s.setSyncErr
	}
	s.setSyncs = append(s.setSyncs, path)
	s.states[path] |= cfapi.PlaceholderStatePlaceholder | cfapi.PlaceholderStateInSync
	// Модель фильтра: факт пути тоже становится in-sync (PlaceholderFacts).
	if f, ok := s.facts[path]; ok {
		f.InSync = true
		s.facts[path] = f
	}
	return nil
}

// SetInSyncState — CfSetInSyncState с явным состоянием (change
// insync-size-mismatch-gate): успех фиксируется (NotInSync чистит
// in-sync-бит — модель фильтра), блокировка/отказ — только лог входа
// (модель CfOpenFileWithOplock под чужим оплока-держателем).
func (s *fakeIngestStore) SetInSyncState(path string, state uint32) error {
	s.mu.Lock()
	gate := s.setSyncStateGate
	s.mu.Unlock()
	if gate != nil {
		s.log.add("insync-state-entered:" + path)
		<-gate // CfOpenFileWithOplock ждёт разрыва чужого оплока
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.add(fmt.Sprintf("insync-state:%s:%d", path, state))
	if s.setSyncStateErr != nil {
		return s.setSyncStateErr
	}
	s.setSyncStates = append(s.setSyncStates, fakeSyncState{path: path, state: state})
	s.states[path] &^= cfapi.PlaceholderStateInSync
	// Модель фильтра: факт пути теряет in-sync (PlaceholderFacts).
	if f, ok := s.facts[path]; ok {
		f.InSync = false
		s.facts[path] = f
	}
	return nil
}

// setSyncStateCalls — снимок фиксаций сброса in-sync (change
// insync-size-mismatch-gate: ровно один сброс с InSyncStateNotInSync на
// доказанное расхождение).
func (s *fakeIngestStore) setSyncStateCalls() []fakeSyncState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeSyncState(nil), s.setSyncStates...)
}

// setFacts задаёт факты плейсхолдера пути (модель PlaceholderFacts,
// change cfapi-fetch-hydration-commitment): объявленный размер, in-sync,
// pinned. Отсутствие записи PlaceholderFacts отвечает «не плейсхолдер».
func (s *fakeIngestStore) setFacts(path string, f placeholderFacts) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.facts == nil {
		s.facts = map[string]placeholderFacts{}
	}
	s.facts[path] = f
}

// PlaceholderFacts — факты плейсхолдера (change cfapi-fetch-hydration-
// commitment): запись из карты; нет записи — «не плейсхолдер» (модель
// фильтра), factsErr — явный отказ запроса (ветка fetch-commit-failed).
func (s *fakeIngestStore) PlaceholderFacts(path string) (placeholderFacts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.factsCalls++
	if s.factsErr != nil {
		return placeholderFacts{}, s.factsErr
	}
	if f, ok := s.facts[path]; ok {
		return f, nil
	}
	return placeholderFacts{}, errFake("fake: not a cloud file")
}

func (s *fakeIngestStore) AnswerDelete(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteAcks = append(s.deleteAcks, fakeAck{conn: conn, transferKey: transferKey, requestKey: requestKey, status: status})
	return nil
}

func (s *fakeIngestStore) AnswerRename(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renameAcks = append(s.renameAcks, fakeAck{conn: conn, transferKey: transferKey, requestKey: requestKey, status: status})
	return nil
}

func (s *fakeIngestStore) AnswerDehydrate(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dehydrateAcks = append(s.dehydrateAcks, fakeAck{conn: conn, transferKey: transferKey, requestKey: requestKey, status: status})
	return nil
}

// deleteAckCount/lastDeleteAck/renameAckCount/lastRenameAck/
// dehydrateAckCount/lastDehydrateAck — синхронизация тестов (ровно один ack
// на job, статус исхода).
func (s *fakeIngestStore) deleteAckCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.deleteAcks)
}

func (s *fakeIngestStore) lastDeleteAck() fakeAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deleteAcks[len(s.deleteAcks)-1]
}

func (s *fakeIngestStore) renameAckCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.renameAcks)
}

func (s *fakeIngestStore) lastRenameAck() fakeAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renameAcks[len(s.renameAcks)-1]
}

func (s *fakeIngestStore) dehydrateAckCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dehydrateAcks)
}

func (s *fakeIngestStore) lastDehydrateAck() fakeAck {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dehydrateAcks[len(s.dehydrateAcks)-1]
}

func (s *fakeIngestStore) stateOf(path string) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states[path]
}

func (s *fakeIngestStore) setState(path string, state uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[path] = state
}

// fakeClock — injectable часы коалисера (задача 5.4): время двигает тест,
// таймеры делят общий канал срабатывания.
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	fireC chan time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now, fireC: make(chan time.Time, 16)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) ingestTimer { return fakeTimer{c: c.fireC} }

// advance двигает время и посылает срабатывание таймера (буфер 16 —
// последовательные advance'ы теста не переполняют).
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	ts := c.now
	c.mu.Unlock()
	select {
	case c.fireC <- ts:
	default:
	}
}

// fakeTimer — ingestTimer под контролем теста.
type fakeTimer struct{ c chan time.Time }

func (t fakeTimer) Fired() <-chan time.Time { return t.c }

func (t fakeTimer) Stop() {}

func (t fakeTimer) Reset(time.Duration) {}

// newIngestTestProvider — провайдер с подменными store/backend и короткими
// задержками (коалисинг 5 мс, retry 1 мс): Start не вызывается. Финализация
// U18-α (пересоздание) идёт через p.store (placeholderStore —
// createEntry-примитив walk на реальном диске); fstore — общая подмена
// store, remover — osRemover (реальное os.Remove).
func newIngestTestProvider(t *testing.T) (*Provider, *fakeIngestBackend, *fakeIngestStore, *fakeStore, *Index, *opLog) {
	t.Helper()
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	log := &opLog{}
	store := newFakeIngestStore(log)
	backend := newFakeIngestBackend(log)
	p := New(t.TempDir(), "ingest-vol", &fakeSyncRootAPI{registered: true}, nil)
	p.idx = idx
	p.istore = store
	p.ibackend = backend
	p.store = &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}, standard: map[string]*cfapi.CFPlaceholderStandardInfo{}}
	p.ingestDelay = 5 * time.Millisecond
	p.ingestRetryDelay = time.Millisecond
	p.ingestMaxRetryDelay = 4 * time.Millisecond
	p.ingestWorkers = 1
	return p, backend, store, p.store.(*fakeStore), idx, log
}

// recreatingRemover — localRemover, который после успешного удаления
// мгновенно создаёт обычный файл по тому же пути (детерминированная
// симуляция гонки «пользователь пересоздал файл» между удалением и
// пересозданием, U18-α: EEXIST-ветка recreateUploaded).
type recreatingRemover struct {
	inner   localRemover
	path    string
	content []byte
}

func (r recreatingRemover) Remove(p string) error {
	if err := r.inner.Remove(p); err != nil {
		return err
	}
	if strings.EqualFold(p, r.path) {
		return os.WriteFile(p, r.content, 0o644)
	}
	return nil
}

// stampedRecreatingRemover — recreatingRemover, который при удалении
// подтверждает identity плейсхолдера в модели фильтра (fix-cfapi-followups
// A1: к моменту EEXIST-классификации STANDARD-запрос обязан доказать
// идентичность — inode записи уже назначен Create'ом выгрузки).
type stampedRecreatingRemover struct {
	inner recreatingRemover
	store *fakeStore
	path  string
	ino   func() uint64
}

func (r stampedRecreatingRemover) Remove(p string) error {
	if err := r.inner.Remove(p); err != nil {
		return err
	}
	if strings.EqualFold(p, r.path) {
		info := fakeStdInfoWithIdentity(r.ino())
		if prev, ok := r.store.standard[r.path]; ok && prev != nil {
			info.OnDiskDataSize = prev.OnDiskDataSize // гидратированность модели сохраняется
		}
		r.store.standard[r.path] = info
	}
	return nil
}

// recvTask ждёт задание из канала коалисера (воркеры асинхронны).
func recvTask(t *testing.T, ch <-chan ingestTask) ingestTask {
	t.Helper()
	select {
	case task := <-ch:
		return task
	case <-time.After(3 * time.Second):
		t.Fatal("коалисер не выдал задание за 3 c")
		return ingestTask{}
	}
}

// assertNoTask — в канале коалисера нет задания (слишком ранний выпуск).
func assertNoTask(t *testing.T, ch <-chan ingestTask) {
	t.Helper()
	select {
	case task := <-ch:
		t.Fatalf("коалисер выдал лишнее задание %+v", task)
	case <-time.After(150 * time.Millisecond):
	}
}

// TestIngestNewFileRecreatedAsPlaceholder — спека «Новый файл» + U18-α
// replace-after-upload: содержимое выгружено в backend байт-в-байт, Flush
// подтверждает версию, ПОСЛЕ него локальный файл удалён и пересоздан
// createEntry-примитивом walk (тот же, что в walk — конверсия user-файла
// из подключённого serve фильтр отвергает, U18): конверсия флагами
// MARK_IN_SYNC|DEHYDRATE с identity = inode backend, размер и mtime —
// локальной записи, индекс получил соответствие inode → путь, содержимое
// на диске заменено (дегидратирован по замыслу — контент в backend).
func TestIngestNewFileRecreatedAsPlaceholder(t *testing.T) {
	p, backend, _, fstore, idx, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "new.txt")
	data := patternBytes(5000)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mt, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat local: %v", err)
	}
	mtime0 := mt.ModTime()

	p.runIngest(context.Background(), ingestTask{fsPath: "/new.txt", local: local, key: "/new.txt"})

	if got := backend.content("/new.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend не совпало с локальным (%d vs %d байт)", len(got), len(data))
	}
	// Порядок операций backend: create → write… → truncate → flush → close
	// (defer); конверсия пересоздания фиксируется в fstore, не в opLog.
	kinds := log.kinds()
	if len(kinds) == 0 || kinds[0] != "create" || kinds[len(kinds)-1] != "close" {
		t.Fatalf("порядок операций %v, ожидается create…close", kinds)
	}
	if kinds[len(kinds)-2] != "flush" {
		t.Fatalf("замена выполнена до Flush: %v (write-back выключен — финализация только после Flush)", kinds)
	}
	for _, k := range kinds {
		if k == "insync" || k == "open" {
			t.Fatalf("лишняя операция %q для нового файла: %v", k, kinds)
		}
	}
	// Порции: 5000 байт одной записью (блок по умолчанию 4 MiB).
	writes := 0
	for _, k := range kinds {
		if k == "write" {
			writes++
		}
	}
	if writes != 1 {
		t.Errorf("записей = %d, ожидается 1 (5000 байт < BlockSize)", writes)
	}
	// Пересоздание: ровно одна конверсия — флаги MARK_IN_SYNC|DEHYDRATE,
	// identity — inode backend.
	ino := backend.inodeOf("/new.txt")
	converts := fstore.convertCalls()
	if len(converts) != 1 {
		t.Fatalf("конверсий = %d, ожидается 1", len(converts))
	}
	if converts[0].flags != cfapi.ConvertFlagMarkInSync|cfapi.ConvertFlagDehydrate {
		t.Errorf("флаги конверсии = 0x%x, ожидается MARK_IN_SYNC|DEHYDRATE (0x%x)", converts[0].flags, cfapi.ConvertFlagMarkInSync|cfapi.ConvertFlagDehydrate)
	}
	if converts[0].ino != ino {
		t.Errorf("identity конверсии = %d, ожидается inode backend %d", converts[0].ino, ino)
	}
	if converts[0].path != local {
		t.Errorf("путь конверсии = %q, ожидается %q", converts[0].path, local)
	}
	if got, ok := idx.Path(ino); !ok || got != "/new.txt" {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается /new.txt", ino, got, ok)
	}
	// Локальная запись заменена плейсхолдер-структурой: размер выгруженной
	// версии (SetEndOfFile), mtime локальной записи сохранён (SetFileTime).
	fi, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat recreated: %v", err)
	}
	if fi.Size() != int64(len(data)) {
		t.Errorf("размер пересозданной записи = %d, ожидается %d", fi.Size(), len(data))
	}
	if fi.ModTime().Unix() != mtime0.Unix() {
		t.Errorf("mtime пересозданной записи = %v, ожидается %v", fi.ModTime(), mtime0)
	}
	// Дегидратирован по замыслу: содержимое на диске не хранится
	// (SetEndOfFile — достоверные нули; контент — в backend, гидрация при
	// доступе — пул FETCH_DATA).
	if got, rerr := os.ReadFile(local); rerr != nil || !bytes.Equal(got, make([]byte, len(data))) {
		t.Errorf("пересозданная запись не дегидратирована: %d байт данных на диске, err=%v", len(got), rerr)
	}
	// Модель фильтра: путь стал плейсхолдером.
	if !fstore.local[local] {
		t.Error("пересозданный путь не отмечен плейсхолдером в модели store")
	}
}

// TestIngestModifiedPlaceholder — спека «Изменённый плейсхолдер»: запись
// backend открыта на запись (Create → EEXIST → OpenWrite), сжатие локальной
// версией доведено Truncate'ом, Flush подтверждает, SetInSync после Flush,
// пересоздания нет (файл уже плейсхолдер), локальная запись не тронута.
func TestIngestModifiedPlaceholder(t *testing.T) {
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "doc.txt")
	data := []byte("short")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.files["/doc.txt"] = []byte("very old content")
	backend.inodes["/doc.txt"] = 42
	backend.mu.Unlock()
	store.setStandard(local, cfapi.InSyncStateNotInSync) // плейсхолдер вне in-sync

	p.runIngest(context.Background(), ingestTask{fsPath: "/doc.txt", local: local, key: "/doc.txt"})

	if got := backend.content("/doc.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend = %q, ожидается %q", got, data)
	}
	kinds := log.kinds()
	// Create отклонён EEXIST (без записи в журнале операций) → open.
	if backend.creates != 1 {
		t.Errorf("попыток Create = %d, ожидается 1", backend.creates)
	}
	if len(kinds) == 0 || kinds[0] != "open" || kinds[len(kinds)-1] != "close" {
		t.Fatalf("порядок операций %v, ожидается open…close", kinds)
	}
	if kinds[len(kinds)-2] != "insync" {
		t.Fatalf("последняя операция перед close = %s, ожидается insync: %v", kinds[len(kinds)-2], kinds)
	}
	if kinds[len(kinds)-3] != "flush" {
		t.Fatalf("SetInSync выполнен до Flush: %v", kinds)
	}
	foundTruncate := false
	for _, op := range log.snapshot() {
		if op == "truncate:/doc.txt:5" {
			foundTruncate = true
		}
	}
	if !foundTruncate {
		t.Errorf("Truncate(%d) не зафиксирован: %v (сжатие должно быть доведено)", len(data), log.snapshot())
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("пересоздание выполнено для существующего плейсхолдера: %d конверсий", n)
	}
	if len(store.setSyncs) != 1 || store.setSyncs[0] != local {
		t.Errorf("SetInSync = %v, ожидается [%s]", store.setSyncs, local)
	}
	if got, ok := idx.Path(42); !ok || got != "/doc.txt" {
		t.Errorf("idx.Path(42) = (%q, %v), ожидается /doc.txt", got, ok)
	}
	// Локальная запись не тронута (SetInSync-ветка без замены).
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, data) {
		t.Errorf("локальный файл изменён: %v", err)
	}
}

// TestIngestInSyncSkipped — плейсхолдер in-sync (создан walk-ом или уже
// выгружен) не выгружается повторно: backend не затрагивается.
func TestIngestInSyncSkipped(t *testing.T) {
	p, backend, store, _, _, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "synced.txt")
	if err := os.WriteFile(local, []byte("data"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateInSync)

	p.runIngest(context.Background(), ingestTask{fsPath: "/synced.txt", local: local, key: "/synced.txt"})

	if n := len(log.snapshot()); n != 0 {
		t.Errorf("операций backend = %d, ожидается 0: %v", n, log.snapshot())
	}
	backend.mu.Lock()
	creates := backend.creates
	backend.mu.Unlock()
	if creates != 0 {
		t.Errorf("попыток Create = %d, ожидается 0", creates)
	}
}

// TestIngestMissingLocalSkipped — файл удалён до выгрузки: задание
// отменяется без операций backend (сценарий «Удаление локального файла до
// выгрузки»; удаление подтверждённой версии — этап 6).
func TestIngestMissingLocalSkipped(t *testing.T) {
	p, backend, _, _, _, log := newIngestTestProvider(t)

	p.runIngest(context.Background(), ingestTask{fsPath: "/gone.txt", local: filepath.Join(p.root, "gone.txt"), key: "/gone.txt"})

	if n := len(log.snapshot()); n != 0 {
		t.Errorf("операций backend = %d, ожидается 0: %v", n, log.snapshot())
	}
	backend.mu.Lock()
	creates := backend.creates
	backend.mu.Unlock()
	if creates != 0 {
		t.Errorf("попыток Create = %d, ожидается 0", creates)
	}
}

// TestIngestFlushFailureNoFinalize — write-back выключен (инвариант,
// design.md D9): отказ Flush не финализирует плейсхолдер (ни замены, ни
// SetInSync), индекс не получает запись, локальный файл не изменён и не
// удалён (инвариант U18-α: файл не теряется ДО успешного Flush).
func TestIngestFlushFailureNoFinalize(t *testing.T) {
	p, backend, store, _, idx, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "fail.txt")
	data := patternBytes(100)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.flushErr = syscall.EIO
	backend.mu.Unlock()

	p.runIngest(context.Background(), ingestTask{fsPath: "/fail.txt", local: local, key: "/fail.txt"})

	kinds := log.kinds()
	foundFlush := false
	for _, k := range kinds {
		if k == "flush" {
			foundFlush = true
		}
		if k == "convert" || k == "insync" {
			t.Fatalf("финализация после неудачного Flush: %v", kinds)
		}
	}
	if !foundFlush {
		t.Errorf("Flush не выполнялся: %v", kinds)
	}
	if got, ok := idx.Path(backend.inodeOf("/fail.txt")); ok {
		t.Errorf("индекс получил запись при неудачном Flush: %q", got)
	}
	if st := store.stateOf(local); st != 0 {
		t.Errorf("состояние локального пути = 0x%x, ожидается 0 (вне in-sync — задание повторится)", st)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, data) {
		t.Errorf("локальный файл изменён: %v", err)
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("локальный файл отсутствует после отказавшего Flush: %v", err)
	}
}

// TestIngestExistingBackendAdoptsLocalPlainFile — имя занято в backend
// (гонка с другим клиентом), локальный файл обычный: содержимое пишется
// поверх существующей записи, после Flush локальный файл заменён
// дегидратированным плейсхолдером (U18-α), identity — inode существующей
// записи.
func TestIngestExistingBackendAdoptsLocalPlainFile(t *testing.T) {
	p, backend, _, fstore, idx, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "race.txt")
	data := []byte("mine now")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.files["/race.txt"] = []byte("theirs")
	backend.inodes["/race.txt"] = 77
	backend.mu.Unlock()

	p.runIngest(context.Background(), ingestTask{fsPath: "/race.txt", local: local, key: "/race.txt"})

	if got := backend.content("/race.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend = %q, ожидается %q", got, data)
	}
	if len(fstore.convertCalls()) != 1 || fstore.convertCalls()[0].ino != 77 {
		t.Fatalf("конверсия = %+v, ожидается convert с identity 77", fstore.convertCalls())
	}
	if flags := fstore.convertCalls()[0].flags; flags != cfapi.ConvertFlagMarkInSync|cfapi.ConvertFlagDehydrate {
		t.Errorf("флаги конверсии = 0x%x, ожидается MARK_IN_SYNC|DEHYDRATE", flags)
	}
	if got, ok := idx.Path(77); !ok || got != "/race.txt" {
		t.Errorf("idx.Path(77) = (%q, %v), ожидается /race.txt", got, ok)
	}
	kinds := log.kinds()
	if len(kinds) < 2 || kinds[0] != "open" || kinds[len(kinds)-1] != "close" {
		t.Errorf("порядок операций %v, ожидается open…close", kinds)
	}
	// Замена: локальная запись — плейсхолдер-структура (размер версии).
	if fi, err := os.Stat(local); err != nil || fi.Size() != int64(len(data)) {
		t.Errorf("пересозданная запись: size=%d err=%v, ожидается %d", fi.Size(), err, len(data))
	}
}

// TestIngestClassifyCloseRouting — классификация close-уведомлений
// (задача 5.2): plain-файл и изменённый плейсхолдер ставятся в очередь,
// in-sync/каталоги/вне корня — игнорируются; путь NormalizedPath без буквы
// диска распознаётся (fsPathOf, живая проба U2). Состояние — честный
// CF_PLACEHOLDER_STANDARD_INFO (после convert-DEHYDRATE FileBasicInfo-
// эвристика возвращает 0 для реального плейсхолдера — живой ретест 27.11).
func TestIngestClassifyCloseRouting(t *testing.T) {
	p, _, store, _, _, _ := newIngestTestProvider(t)

	plain := filepath.Join(p.root, "plain.txt")
	if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Нет STANDARD-записи — у файла нет плейсхолдерности (plain-файл,
	// живой ретест 27.11: FileBasicInfo-эвристика после convert-DEHYDRATE
	// ненадёжна — классификация отвечает CfGetPlaceholderInfo): новый файл
	// → to-upload.
	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: p.root + `\plain.txt`, FileSize: 1}, false)
	if !ok || task.fsPath != "/plain.txt" || task.local != plain || task.key != "/plain.txt" {
		t.Fatalf("plain файл (state=0) не поставлен в очередь: ok=%v task=%+v", ok, task)
	}

	// NormalizedPath без буквы диска (только хвост от корня тома).
	noVol := `\` + strings.TrimPrefix(strings.ToLower(filepath.Clean(p.root)), strings.ToLower(filepath.VolumeName(p.root)))
	modified := filepath.Join(p.root, "modified.txt")
	if err := os.WriteFile(modified, []byte("y"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setStandard(modified, cfapi.InSyncStateNotInSync)
	task, ok = p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: noVol + `\modified.txt`}, false)
	if !ok || task.fsPath != "/modified.txt" {
		t.Fatalf("путь без диска не распознан: ok=%v task=%+v (normalized=%q)", ok, task, noVol+`\modified.txt`)
	}

	// Каталог игнорируется (создание каталогов — этап 6, design.md D5).
	dir := filepath.Join(p.root, "subdir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: dir}, false); ok {
		t.Error("каталог поставлен в очередь выгрузки")
	}

	// Корень игнорируется.
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: p.root}, false); ok {
		t.Error("корень sync root поставлен в очередь")
	}

	// Вне sync root игнорируется.
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: `C:\elsewhere\other.txt`}, false); ok {
		t.Error("путь вне sync root поставлен в очередь")
	}

	// Плейсхолдер in-sync игнорируется (design.md D8 шаг 1).
	synced := filepath.Join(p.root, "synced.txt")
	if err := os.WriteFile(synced, []byte("z"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setStandard(synced, cfapi.InSyncStateInSync)
	for i := 0; i < 3; i++ {
		// Повторные close-completion по пересозданной записи (живой ретест
		// 27.11): placeholder+in-sync → ignore, 0 повторных PUT.
		if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: synced}, false); ok {
			t.Error("in-sync плейсхолдер поставлен в очередь (повторный PUT)")
		}
	}
}

// TestIngestClassifyQueryErrorAsPlain — DEFINITIVE-отказ STANDARD-запроса
// (не sharing violation — те повторяются в placeholderSyncState; не таймаут —
// тот с change cfapi-ingest-sync-guard разобран как «unknown»: см.
// TestClassifyTimeoutUnknownFallsBackToPlain / TestClassifyTimeoutKnownSkipsUpload)
// трактуется как plain-файл → to-upload (живая семантика фикса U6-эвристики;
// design B-(ii): основной путь новых файлов, семантика не менялась).
func TestIngestClassifyQueryErrorAsPlain(t *testing.T) {
	p, backend, store, _, _, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "qerr.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.mu.Lock()
	store.standardErr = errFake("fake: cldapi недоступна")
	store.mu.Unlock()
	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false)
	if !ok || task.fsPath != "/qerr.txt" {
		t.Fatalf("отказ STANDARD-запроса не поставил plain-файл в очередь: ok=%v task=%+v", ok, task)
	}
	if backend.creates != 0 {
		t.Errorf("классификация не должна трогать backend: creates=%d", backend.creates)
	}
}

// TestIngestReadOnlyIgnoresClose — спека «Режим без записи» (задача 5.6):
// --read-only игнорирует все close-уведомления.
func TestIngestReadOnlyIgnoresClose(t *testing.T) {
	p, backend, _, _, _, log := newIngestTestProvider(t)
	p.readOnly = true
	local := filepath.Join(p.root, "ro.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false); ok {
			t.Fatal("read-only поставил задание в очередь")
		}
	}
	if n := len(log.snapshot()); n != 0 {
		t.Errorf("операций backend = %d, ожидается 0", n)
	}
	if backend.creates != 0 {
		t.Errorf("попыток Create = %d, ожидается 0", backend.creates)
	}
}

// TestIngestCoalescing — задача 5.4: уведомления одного пути сливаются,
// задание выходит через delay после последнего уведомления (debounce —
// повторное уведомление отодвигает дедлайн); разные пути выходят отдельно.
func TestIngestCoalescing(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	db := newIngestDebouncer(2*time.Second, clock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		db.run(ctx, stop)
	}()
	defer func() {
		close(stop)
		<-done
	}()

	// Три уведомления одного пути — одно задание после 2 c. Синхронизация
	// по счётчикам коалисера: submit'ы гарантированно обработаны до
	// advance (дедлайн = момент обработки + delay), fire — до проверок.
	a := ingestTask{fsPath: "/a.txt", local: "a", key: "/a.txt"}
	db.submit(a)
	db.submit(a)
	db.submit(a)
	waitFor(t, func() bool { return db.Received() == 3 })
	clock.advance(time.Second)
	waitFor(t, func() bool { return db.FiredConsumed() == 1 })
	assertNoTask(t, db.out) // дедлайн (2 c от последнего уведомления) не наступил
	clock.advance(time.Second)
	waitFor(t, func() bool { return db.FiredConsumed() == 2 })
	if got := recvTask(t, db.out); got.fsPath != "/a.txt" {
		t.Fatalf("задание = %+v, ожидается /a.txt", got)
	}
	assertNoTask(t, db.out) // три уведомления слились в одно

	// Debounce: повторное уведомление отодвигает дедлайн (2 c от него).
	b := ingestTask{fsPath: "/b.txt", local: "b", key: "/b.txt"}
	db.submit(b)
	waitFor(t, func() bool { return db.Received() == 4 }) // t=0, дедлайн 2 c
	clock.advance(1500 * time.Millisecond)                // t=1.5 c — не вышел
	waitFor(t, func() bool { return db.FiredConsumed() == 3 })
	db.submit(b) // обработается ПОСЛЕ fire(1.5 c) — дедлайн 3.5 c
	waitFor(t, func() bool { return db.Received() == 5 })
	clock.advance(600 * time.Millisecond) // t=2.1 c — прежний дедлайн прошёл бы
	waitFor(t, func() bool { return db.FiredConsumed() == 4 })
	assertNoTask(t, db.out)
	clock.advance(1400 * time.Millisecond) // t=3.5 c — отодвинутый дедлайн
	waitFor(t, func() bool { return db.FiredConsumed() == 5 })
	if got := recvTask(t, db.out); got.fsPath != "/b.txt" {
		t.Fatalf("задание = %+v, ожидается /b.txt", got)
	}

	// Разные пути выходят отдельными заданиями.
	db.submit(ingestTask{fsPath: "/c1.txt", local: "c1", key: "/c1.txt"})
	db.submit(ingestTask{fsPath: "/c2.txt", local: "c2", key: "/c2.txt"})
	waitFor(t, func() bool { return db.Received() == 7 })
	clock.advance(2 * time.Second)
	waitFor(t, func() bool { return db.FiredConsumed() == 6 })
	first := recvTask(t, db.out)
	second := recvTask(t, db.out)
	if first.fsPath == second.fsPath {
		t.Fatalf("разные пути слились: %+v и %+v", first, second)
	}
}

// TestDebouncerKeepsSameNameInDifferentDirs — спека «Ключ задания
// выгрузки», сценарий «Одноимённые записи не схлопываются»: задания с
// ключами /a/doc.txt и /b/doc.txt (одноимённые записи разных каталогов,
// поставленные до истечения delay) выходят в out ОБА — коалесер
// объединяет только задания одной и той же записи.
func TestDebouncerKeepsSameNameInDifferentDirs(t *testing.T) {
	clock := newFakeClock(time.Unix(0, 0))
	db := newIngestDebouncer(2*time.Second, clock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		db.run(ctx, stop)
	}()
	defer func() {
		close(stop)
		<-done
	}()

	db.submit(ingestTask{fsPath: "/a/doc.txt", local: "a", key: "/a/doc.txt"})
	db.submit(ingestTask{fsPath: "/b/doc.txt", local: "b", key: "/b/doc.txt"})
	waitFor(t, func() bool { return db.Received() == 2 })
	clock.advance(2 * time.Second)
	waitFor(t, func() bool { return db.FiredConsumed() == 1 })
	first := recvTask(t, db.out)
	second := recvTask(t, db.out)
	keys := []string{first.key, second.key}
	sort.Strings(keys)
	if keys[0] != "/a/doc.txt" || keys[1] != "/b/doc.txt" {
		t.Fatalf("ключи заданий = %v, ожидается [/a/doc.txt /b/doc.txt]", keys)
	}
	assertNoTask(t, db.out) // оба задания различны — третьего нет
}

// stubIngestOpen подменяет точку открытия источника (ingestOpenLocal) на f
// со счётчиком вызовов (бюджет попыток, change cfapi-ingest-open-budget):
// тесты пакета идут последовательно — восстановление через defer.
func stubIngestOpen(f func(name string) (*os.File, error)) (*atomic.Int64, func()) {
	var opens atomic.Int64
	prev := ingestOpenLocal
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		return f(name)
	}
	return &opens, func() { ingestOpenLocal = prev }
}

// sharingOpenErr — синтетический отказ совместного доступа os.Open (класс
// реального exclusive-хендла: isSharingViolation → true).
func sharingOpenErr(name string) error {
	return &os.PathError{Op: "open", Path: name, Err: windows.ERROR_SHARING_VIOLATION}
}

// blockedEntryOf — запись кулдауна пути (ключ — lower fsPath) для проверок
// тестов (change cfapi-ingest-open-budget).
func blockedEntryOf(p *Provider, key string) (ingestBlockedEntry, bool) {
	p.blockedMu.Lock()
	defer p.blockedMu.Unlock()
	e, ok := p.blockedUntil[key]
	return e, ok
}

// TestIngestSharingViolationRetries — design.md D8 шаг 3 + change
// cfapi-ingest-open-budget (тест 2.6): отказ открытия локального файла в
// совместном доступе повторяется в рамках бюджета попыток; освобождение
// файла во время паузы — вторая попытка открывает источник, выгрузка
// завершается (исход errSourceBlocked не возвращается — это же сценарий
// теста 2.2 «Освобождение на второй попытке»).
func TestIngestSharingViolationRetries(t *testing.T) {
	p, backend, _, _, _, _ := newIngestTestProvider(t)
	// Пауза между попытками длиннее окна теста: освобождение хендла успевает
	// до второй попытки (с тестовыми 1 мс бюджет исчерпался бы раньше).
	p.ingestRetryDelay = 150 * time.Millisecond
	p.ingestMaxRetryDelay = time.Second
	local := filepath.Join(p.root, "busy.txt")
	data := []byte("eventual upload")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	opens, restoreOpen := stubIngestOpen(os.Open)
	defer restoreOpen()
	// Чужой exclusive-хендл (share mode 0): os.Open получает
	// ERROR_SHARING_VIOLATION.
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Skipf("не удалось взять exclusive-хендл (окружение): %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/busy.txt", local: local, key: "/busy.txt"})
	}()
	time.Sleep(50 * time.Millisecond)
	if got := backend.content("/busy.txt"); len(got) != 0 {
		_ = windows.CloseHandle(h)
		t.Fatalf("выгрузка выполнена при занятом файле: %d байт", len(got))
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("close exclusive handle: %v", err)
	}
	waitFor(t, func() bool { return bytes.Equal(backend.content("/busy.txt"), data) })
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (освобождение на второй попытке)", err)
	}
	if n := opens.Load(); n != 2 {
		t.Errorf("вызовов открытия = %d, ожидается 2 (первый отказ, второй успешен)", n)
	}
}

// TestIngestSourceBlockedBudgetExhausted — change cfapi-ingest-open-budget,
// тест 2.1 (спека «Источник монопольно занят другим процессом»): хендл
// занят всю задачу — ровно ingestOpenAttempts вызовов открытия, исход
// errSourceBlocked, задача завершается (суммарное ожидание много меньше
// потолка сценария 3.5 c), воркер освобождён — следующая задача другого
// пути исполняется; отказ открытия — журнальная запись OpUpload и кулдаун
// пути с базовым TTL.
func TestIngestSourceBlockedBudgetExhausted(t *testing.T) {
	p, backend, _, _, _, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "locked.txt")
	data := []byte("held by another process")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	opens, restoreOpen := stubIngestOpen(os.Open)
	defer restoreOpen()
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Skipf("не удалось взять exclusive-хендл (окружение): %v", err)
	}
	defer func() {
		if err := windows.CloseHandle(h); err != nil {
			t.Errorf("close exclusive handle: %v", err)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/locked.txt", local: local, key: "/locked.txt"})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errSourceBlocked) {
			t.Fatalf("runIngest = %v, ожидается errSourceBlocked", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("задача не завершилась после исчерпания бюджета (воркер занят)")
	}
	if elapsed := time.Since(started); elapsed > 3500*time.Millisecond {
		t.Errorf("задача заняла %s, потолок сценария 3.5 c", elapsed)
	}
	if n := opens.Load(); n != ingestOpenAttempts {
		t.Errorf("вызовов открытия = %d, ожидается ровно %d", n, ingestOpenAttempts)
	}
	if got := backend.content("/locked.txt"); len(got) != 0 {
		t.Errorf("выгрузка выполнена при занятом файле: %d байт", len(got))
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != "/locked.txt" {
		t.Fatalf("журнал = %+v, ожидается upload /locked.txt", ops)
	}
	e, ok := blockedEntryOf(p, "/locked.txt")
	if !ok {
		t.Fatal("кулдаун пути не поставлен после исхода «занят»")
	}
	if e.ttl != ingestBlockedCooldown {
		t.Errorf("TTL кулдауна = %s, ожидается базовый %s", e.ttl, ingestBlockedCooldown)
	}
	// Воркер освобождён: следующая задача другого пути исполняется.
	other := filepath.Join(p.root, "free.txt")
	free := []byte("next task")
	if err := os.WriteFile(other, free, 0o644); err != nil {
		t.Fatalf("write other: %v", err)
	}
	if err := p.runIngest(ctx, ingestTask{fsPath: "/free.txt", local: other, key: "/free.txt"}); err != nil {
		t.Fatalf("runIngest free: %v", err)
	}
	if got := backend.content("/free.txt"); !bytes.Equal(got, free) {
		t.Errorf("следующая задача не исполнена: %d байт", len(got))
	}
}

// TestIngestOpenBudgetReleaseSecondAttempt — change cfapi-ingest-open-budget,
// тест 2.2 (спека «Освобождение на второй попытке», детерминированная
// подмена вместо реального хендла): первый вызов открытия вернул нарушение
// совместного доступа, второй успешен — источник открыт, исход
// errSourceBlocked не возвращается, выгрузка in-sync, кулдауна нет.
func TestIngestOpenBudgetReleaseSecondAttempt(t *testing.T) {
	p, backend, _, _, _, _, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "releases.txt")
	data := []byte("released for second attempt")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	var opens atomic.Int64
	prev := ingestOpenLocal
	ingestOpenLocal = func(name string) (*os.File, error) {
		if opens.Add(1) == 1 {
			return nil, sharingOpenErr(name)
		}
		return os.Open(name)
	}
	defer func() { ingestOpenLocal = prev }()

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/releases.txt", local: local, key: "/releases.txt"}); err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (errSourceBlocked нет)", err)
	}
	if n := opens.Load(); n != 2 {
		t.Errorf("вызовов открытия = %d, ожидается 2", n)
	}
	if got := backend.content("/releases.txt"); !bytes.Equal(got, data) {
		t.Errorf("выгрузка не завершилась: %d байт", len(got))
	}
	if _, blocked := blockedEntryOf(p, "/releases.txt"); blocked {
		t.Error("кулдаун поставлен при успешном открытии со второй попытки")
	}
}

// TestIngestOpenBudgetCancelDuringPause — change cfapi-ingest-open-budget,
// тест 2.3 (спека «Отмена во время паузы»): отмена ctx между попытками —
// выход без последующих попыток, без записи в журнал и без кулдауна.
func TestIngestOpenBudgetCancelDuringPause(t *testing.T) {
	p, backend, _, _, _, j, _ := notifyJournalTestProvider(t)
	// Пауза между попытками длиннее окна теста: отмена гарантированно
	// попадает в sleepCtx, а не после неё.
	p.ingestRetryDelay = 500 * time.Millisecond
	p.ingestMaxRetryDelay = time.Second
	local := filepath.Join(p.root, "canceled.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	var opens atomic.Int64
	prev := ingestOpenLocal
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		return nil, sharingOpenErr(name)
	}
	defer func() { ingestOpenLocal = prev }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/canceled.txt", local: local, key: "/canceled.txt"})
	}()
	waitFor(t, func() bool { return opens.Load() == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (отмена — не ошибка)", err)
	}
	if n := opens.Load(); n != 1 {
		t.Errorf("вызовов открытия = %d, ожидается 1 (после отмены попыток нет)", n)
	}
	// Намерение выгрузки остаётся в журнале (change fix-cfapi-replay-idempotency,
	// спека «Намерение выгрузки в журнале»: при отказе задачи и при остановке
	// операция остаётся) — недоведённая выгрузка завершится replayer'ом или
	// следующим close.
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != "/canceled.txt" {
		t.Errorf("журнал = %+v, ожидается ровно upload /canceled.txt (намерение)", ops)
	}
	if _, blocked := blockedEntryOf(p, "/canceled.txt"); blocked {
		t.Error("кулдаун поставлен при отменённой задаче")
	}
	if got := backend.content("/canceled.txt"); len(got) != 0 {
		t.Errorf("выгрузка выполнена: %d байт", len(got))
	}
}

// TestIngestBlockedCooldownGateAndReset — change cfapi-ingest-open-budget,
// тест 2.4 (спеки «Повторная задача в период кулдауна» и «Сброс кулдауна»):
// повторная задача после «занят» — НОЛЬ вызовов открытия, немедленный
// исход; TTL удваивается, срок не переносится; после истечения (фейковые
// часы — паттерн boundedSyncState-тестов) и успеха кулдаун снят.
func TestIngestBlockedCooldownGateAndReset(t *testing.T) {
	p, backend, _, _, _, _, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	local := filepath.Join(p.root, "cooldown.txt")
	data := []byte("cooldown subject")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	var opens atomic.Int64
	var failOpen atomic.Bool
	failOpen.Store(true)
	prev := ingestOpenLocal
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		if failOpen.Load() {
			return nil, sharingOpenErr(name)
		}
		return os.Open(name)
	}
	defer func() { ingestOpenLocal = prev }()
	task := ingestTask{fsPath: "/cooldown.txt", local: local, key: "/cooldown.txt"}

	// Первый исход: бюджет исчерпан (3 вызова), кулдаун с базовым TTL от
	// текущего момента часов.
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceBlocked) {
		t.Fatalf("runIngest = %v, ожидается errSourceBlocked", err)
	}
	if n := opens.Load(); n != ingestOpenAttempts {
		t.Fatalf("вызовов открытия = %d, ожидается %d", n, ingestOpenAttempts)
	}
	e, ok := blockedEntryOf(p, "/cooldown.txt")
	if !ok || e.ttl != ingestBlockedCooldown {
		t.Fatalf("запись кулдауна = (ttl=%s, ok=%v), ожидается TTL %s", e.ttl, ok, ingestBlockedCooldown)
	}
	firstUntil := e.until

	// Повторная задача в период кулдауна: НОЛЬ вызовов, немедленный исход,
	// TTL удвоен, СРОК не перенесён (иначе replayer, повторяющий чаще TTL,
	// отодвигал бы его бесконечно).
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceBlocked) {
		t.Fatalf("повторный runIngest = %v, ожидается errSourceBlocked (гейт кулдауна)", err)
	}
	if n := opens.Load(); n != ingestOpenAttempts {
		t.Errorf("вызовов открытия после гейта = %d, ожидается %d (нуль новых)", n, ingestOpenAttempts)
	}
	e, ok = blockedEntryOf(p, "/cooldown.txt")
	if !ok || e.ttl != 2*ingestBlockedCooldown {
		t.Errorf("TTL после гейта = %s (ok=%v), ожидается удвоение %s", e.ttl, ok, 2*ingestBlockedCooldown)
	}
	if !e.until.Equal(firstUntil) {
		t.Errorf("срок кулдауна перенесён гейтом: %v -> %v (ожидается без переноса)", firstUntil, e.until)
	}

	// Истечение по фейковым часам + успешное открытие: выгрузка in-sync,
	// кулдаун снят.
	failOpen.Store(false)
	clock.advance(ingestBlockedCooldown + time.Second)
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest после истечения = %v, ожидается nil", err)
	}
	if got := backend.content("/cooldown.txt"); !bytes.Equal(got, data) {
		t.Errorf("выгрузка после истечения не выполнена: %d байт", len(got))
	}
	if _, blocked := blockedEntryOf(p, "/cooldown.txt"); blocked {
		t.Error("кулдаун не снят успешным запуском")
	}
}

// TestIngestBlockedJournalRetainedCooldownDoubles — change
// cfapi-ingest-open-budget, тест 2.5 (спеки «Ошибка чтения источника» и
// «Занятый источник не расходует лимит») + change fix-cfapi-replay-idempotency
// (задача 3.1, инвариант I-8): write-only хендл писателя перехватывается
// ПРОБОЙ «нет писателя» (раньше — отказом чтения) — исход unstable, OpUpload
// в журнале, кулдаун пути; N повторов «занят» запись не сбрасывают
// (идемпотентный append — дедуп), кулдаун удваивается при каждом исходе.
func TestIngestBlockedJournalRetainedCooldownDoubles(t *testing.T) {
	p, _, _, _, _, j, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	local := filepath.Join(p.root, "retained.txt")
	if err := os.WriteFile(local, []byte("read failure subject"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	task := ingestTask{fsPath: "/retained.txt", local: local, key: "/retained.txt"}

	// 1) Писатель держит хендл (write-only, share READ|WRITE): os.Open
	// проходит (share даёт чтение), но проба «нет писателя» отказывает —
	// исход unstable ДО чтения содержимого (I-8: файл, открытый на запись,
	// не выгружается до закрытия дескриптора).
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Skipf("не удалось взять write-only хендл (окружение): %v", err)
	}
	// Хендл закрывается defer-страховкой при раннем Skip/Fatal.
	defer func() { _ = windows.CloseHandle(h) }()
	var opens atomic.Int64
	prev := ingestOpenLocal
	defer func() { ingestOpenLocal = prev }()
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		return os.NewFile(uintptr(h), name), nil
	}
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceUnstable) {
		t.Fatalf("runIngest = %v, ожидается errSourceUnstable (проба писателя)", err)
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpUpload || ops[0].Path != "/retained.txt" {
		t.Fatalf("журнал после отказа пробы = %+v, ожидается upload /retained.txt", ops)
	}
	e, ok := blockedEntryOf(p, "/retained.txt")
	if !ok || e.ttl != ingestBlockedCooldown {
		t.Fatalf("TTL кулдауна после пробы = %s (ok=%v), ожидается базовый %s", e.ttl, ok, ingestBlockedCooldown)
	}

	// 2) Повторы «занят»: кулдаун сбрасывается (иначе гейт перехватил бы
	// задачу без вызовов), открытие исчерпывает бюджет — исход blocked,
	// запись в журнале не сбрасывается, TTL снова базовый.
	p.ingestBlockedReset(task.key)
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		return nil, sharingOpenErr(name)
	}
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceBlocked) {
		t.Fatalf("runIngest = %v, ожидается errSourceBlocked", err)
	}
	if n := opens.Load(); n != 4 { // 1 (отказ пробы) + 3 (бюджет)
		t.Errorf("вызовов открытия = %d, ожидается 4", n)
	}
	if n := len(j.Ops()); n != 1 {
		t.Fatalf("журнал после «занят» = %d записей, ожидается 1 (дедуп)", n)
	}
	e, ok = blockedEntryOf(p, "/retained.txt")
	if !ok || e.ttl != ingestBlockedCooldown {
		t.Fatalf("TTL кулдауна = %s (ok=%v), ожидается базовый %s", e.ttl, ok, ingestBlockedCooldown)
	}
	// Второй исход — гейт кулдауна: ноль вызовов, TTL удвоен, запись на
	// месте после N исходов «занят».
	if err := p.runIngest(context.Background(), task); !errors.Is(err, errSourceBlocked) {
		t.Fatalf("повторный runIngest = %v, ожидается errSourceBlocked", err)
	}
	if n := opens.Load(); n != 4 {
		t.Errorf("гейт кулдауна сделал вызовов открытия: +%d, ожидается 0", n-4)
	}
	if n := len(j.Ops()); n != 1 {
		t.Errorf("журнал после 2 исходов «занят» = %d записей, ожидается 1 (не сброшена)", n)
	}
	e, ok = blockedEntryOf(p, "/retained.txt")
	if !ok || e.ttl != 2*ingestBlockedCooldown {
		t.Errorf("TTL кулдауна = %s (ok=%v), ожидается удвоение %s", e.ttl, ok, 2*ingestBlockedCooldown)
	}
}

// TestIngestPoolEndToEnd — сквозной прогон: close-уведомление из очереди
// диспетчера → маршрутизатор → коалисер → воркер → backend + замена на
// плейсхолдер (U18-α); остановка (закрытие stop) завершает все горутины
// пула.
func TestIngestPoolEndToEnd(t *testing.T) {
	p, backend, store, _, idx, _ := newIngestTestProvider(t)
	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())
	p.dispatch = d
	local := filepath.Join(p.root, "pool.txt")
	data := patternBytes(1000)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Снимок канала остановки как в Start (без DLL): startIngestPool требует
	// p.stop (в проде его создаёт Start).
	p.stopMu.Lock()
	p.stop = make(chan struct{})
	p.stopMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.startIngestPool(ctx, d)

	if err := d.OnNotifyFileCloseCompletion(&cfapi.NotifyFileCloseCompletionJob{Path: p.root + `\pool.txt`, FileSize: int64(len(data))}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	waitFor(t, func() bool { return bytes.Equal(backend.content("/pool.txt"), data) })
	// Замена (U18-α): плейсхолдер пересоздан, индекс получил запись.
	waitFor(t, func() bool {
		got, ok := idx.Path(backend.inodeOf("/pool.txt"))
		return ok && got == "/pool.txt"
	})
	// Пересоздание порождает события watcher'а; на живом фильтре
	// плейсхолдер in-sync игнорируется классификатором — та же модель
	// в подменном store (иначе цикл повторных выгрузок идентичного
	// контента до конца теста).
	store.setStandard(local, cfapi.InSyncStateInSync)

	// Остановка: горутины пула завершаются (wg пуст).
	p.stopMu.Lock()
	close(p.stop)
	p.stop = nil
	p.stopMu.Unlock()
	p.wg.Wait()
}

// TestIngestRemoveBusyRetriesAfterUpload — U18-α: пользователь переоткрыл
// файл (чужой хендл без FILE_SHARE_DELETE) сразу после выгрузки: удаление
// невозможно — повтор с нарастающей паузой до ограничения попыток, задание
// снимается с Warn «pending (file busy)»; контент выгружен, локальный файл
// НЕ удалён. Освобождение файла и следующий close завершают замену.
func TestIngestRemoveBusyRetriesAfterUpload(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "busy.txt")
	data := []byte("uploaded content")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Чужой хендл: чтение разрешено (выгрузка пройдёт), DELETE — нет
	// (os.Remove получит sharing violation).
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Skipf("не удалось взять читающий хендл без DELETE-share (окружение): %v", err)
	}
	hook := &logCapture{}
	logger.AddHook(hook)
	task := ingestTask{fsPath: "/busy.txt", local: local, key: "/busy.txt"}

	p.runIngest(context.Background(), task)
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("close holder handle: %v", err)
	}

	// Контент выгружен (Flush подтверждён), файл не удалён, пересоздания
	// не было, задание снято (Warn; занятость — не отказ пересоздания).
	if got := backend.content("/busy.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend = %q, ожидается %q", got, data)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("локальный файл изменён/удалён при занятости: %v", err)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("пересоздание выполнено при занятом файле: %d конверсий", n)
	}
	if n := hook.count("pending (file busy), content uploaded, will retry on next close/restart"); n != 1 {
		t.Errorf("строк Warn «pending (file busy)»: %d, ожидается 1", n)
	}
	if p.ingestFailed.Load() != 0 {
		t.Errorf("failed = %d, ожидается 0 (занятость — не отказ пересоздания)", p.ingestFailed.Load())
	}
	if _, ok := idx.Path(backend.inodeOf("/busy.txt")); ok {
		t.Error("индекс получил запись при занятом файле")
	}

	// Следующий close (файл свободен) — замена завершается.
	p.runIngest(context.Background(), task)
	converts := fstore.convertCalls()
	if len(converts) != 1 {
		t.Fatalf("после освобождения файла конверсий = %d, ожидается 1", len(converts))
	}
	if flags := converts[0].flags; flags != cfapi.ConvertFlagMarkInSync|cfapi.ConvertFlagDehydrate {
		t.Errorf("флаги конверсии = 0x%x, ожидается MARK_IN_SYNC|DEHYDRATE", flags)
	}
	if got, ok := idx.Path(backend.inodeOf("/busy.txt")); !ok || got != "/busy.txt" {
		t.Errorf("idx.Path = (%q, %v), ожидается /busy.txt", got, ok)
	}
}

// TestIngestRecreateFailureKeepsBackend — отказ пересоздания (U18-α):
// createEntry откатывает созданную запись (ни старого файла, ни
// неконвертированной записи — восстановление без данных невозможно),
// failed++, Warn; контент выгружен в backend — не теряется; имени на диске
// нет, повтор «при следующем close» невозможен — плейсхолдер восстанавливает
// точечная сверка каталога (change fix-cfapi-write-meta-create, D4);
// индекс не получил запись.
func TestIngestRecreateFailureKeepsBackend(t *testing.T) {
	p, backend, _, _, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "recreate-fail.txt")
	data := patternBytes(64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	p.store = &convertFailStore{
		fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}},
		failPaths: map[string]error{local: errFake("fake: convert failed")},
	}
	hook := &logCapture{}
	logger.AddHook(hook)

	p.runIngest(context.Background(), ingestTask{fsPath: "/recreate-fail.txt", local: local, key: "/recreate-fail.txt"})

	// Контент в backend (fake-состояние) — ничего не потеряно.
	if got := backend.content("/recreate-fail.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend не совпало с локальным (контент должен быть выгружен)")
	}
	// failed++ и Warn.
	if p.ingestFailed.Load() != 1 {
		t.Errorf("failed = %d, ожидается 1 (отказ пересоздания)", p.ingestFailed.Load())
	}
	if n := hook.count("recreate placeholder"); n != 1 {
		t.Errorf("строк Warn о пересоздании: %d, ожидается 1", n)
	}
	// Откат createEntry: ни старого файла, ни неконвертированной записи.
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("сбойная запись не удалена: stat err = %v", err)
	}
	if _, ok := idx.Path(backend.inodeOf("/recreate-fail.txt")); ok {
		t.Error("индекс получил запись при отказе пересоздания")
	}
}

// TestIngestRecreateExistsConflict — EEXIST при пересоздании (U18-α:
// пользователь пересоздал обычный файл между удалением и созданием):
// переклассификация как в walk — конфликт; файл пользователя не тронут,
// индекс не получил запись, повторной конверсии не было, контент выгружен.
func TestIngestRecreateExistsConflict(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "clash.txt")
	data := []byte("uploaded content")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// После успешного удаления путь мгновенно занят пересозданным файлом
	// пользователя (детерминированная симуляция гонки «между remove и
	// create» — подмена remover'а); модель фильтра: обычный файл.
	p.remover = recreatingRemover{inner: osRemover{}, path: local, content: []byte("user remade")}
	fstore.localReal[local] = true

	p.runIngest(context.Background(), ingestTask{fsPath: "/clash.txt", local: local, key: "/clash.txt"})

	if got := backend.content("/clash.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend не совпало с локальным")
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, []byte("user remade")) {
		t.Errorf("файл пользователя изменён: %q, %v", got, err)
	}
	if _, ok := idx.Path(backend.inodeOf("/clash.txt")); ok {
		t.Error("конфликт попал в индекс")
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("EEXIST-ветка конвертировала запись: %d вызовов", n)
	}
}

// TestIngestRecreateExistsAdoptsOwnPlaceholder — EEXIST при пересоздании на
// СВОЁМ плейсхолдере (гонка с параллельным walk, U18-α): переклассификация
// как в walk восстанавливает запись в индекс без конверсии и дегидратации.
func TestIngestRecreateExistsAdoptsOwnPlaceholder(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "adopt.txt")
	data := []byte("uploaded content")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	p.remover = stampedRecreatingRemover{
		inner: recreatingRemover{inner: osRemover{}, path: local, content: []byte("user remade")},
		store: fstore,
		path:  local,
		ino:   func() uint64 { return backend.inodeOf("/adopt.txt") },
	}
	// Модель фильтра: путь уже наш плейсхолдер (создан параллельным walk),
	// дегидратированный (OnDiskDataSize 0 — дефолт подменного store);
	// identity пути подтверждается STANDARD-запросом классификации
	// (fix-cfapi-followups A1).
	fstore.local[local] = true

	p.runIngest(context.Background(), ingestTask{fsPath: "/adopt.txt", local: local, key: "/adopt.txt"})

	ino := backend.inodeOf("/adopt.txt")
	if got, ok := idx.Path(ino); !ok || got != "/adopt.txt" {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается /adopt.txt (переклассифицирован в existing)", ino, got, ok)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("переклассификация сконвертировала запись: %d вызовов", n)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("переклассификация дегидратировала запись: %d вызовов", n)
	}
	if got := backend.content("/adopt.txt"); !bytes.Equal(got, data) {
		t.Errorf("содержимое backend не совпало с локальным")
	}
}

// TestIngestSelfEventSuppression — супрессия собственных событий watcher'а
// (U18-α replace-after-upload, живой ретест 27.11: remove+create
// финализацией классифицировались «plain → upload» — петля повторных
// выгрузок). Событие в окне (10 c от финализации) — ignore, backend не
// тронут; после истечения окна — честная классификация по STANDARD
// (fake: нет записи → plain → to-upload). Часы injectable.
func TestIngestSelfEventSuppression(t *testing.T) {
	p, backend, _, _, _, _ := newIngestTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	local := filepath.Join(p.root, "self.txt")
	data := patternBytes(100)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}

	// Полный цикл выгрузки с replace-after-upload: финализация ставит окно
	// супрессии на путь.
	p.runIngest(context.Background(), ingestTask{fsPath: "/self.txt", local: local, key: "/self.txt"})

	job := &cfapi.NotifyFileCloseCompletionJob{Path: local}
	// Собственные события recreate (в окне, путь watcher'а) — ignore,
	// 0 повторных PUT.
	for i := 0; i < 3; i++ {
		if _, ok := p.classifyNotifyClose(context.Background(), job, true); ok {
			t.Fatal("собственное событие в окне супрессии поставлено в очередь (петля повторных выгрузок)")
		}
	}
	if n := backend.creates; n != 1 {
		t.Errorf("попыток Create = %d, ожидается 1 (исходная выгрузка; дубликатов нет)", n)
	}
	// Callback-путь (NOTIFY_FILE_CLOSE_COMPLETION) в окне НЕ супрессится:
	// фильтр не шлёт close-completion на провайдерские MARK_IN_SYNC-создания,
	// поэтому здесь всегда настоящая правка пользователя (фикс 27.11 —
	// правка в 10-секундном окне не выпадала из выгрузки).
	if _, ok := p.classifyNotifyClose(context.Background(), job, false); !ok {
		t.Fatal("callback-путь супрессился в окне — правка пользователя терялась до следующего события")
	}

	// После истечения окна — честная классификация: решение по STANDARD
	// (в подмене нет записи → plain → to-upload; на живом фильтре
	// пересозданный плейсхолдер ответил бы in-sync → ignore).
	clock.advance(selfEventSuppressWindow + time.Second)
	if _, ok := p.classifyNotifyClose(context.Background(), job, true); !ok {
		t.Fatal("после истечения окна классификация не вернула честное решение")
	}
}

// TestIngestRecreateExistsAdoptsHydratedHonestMetadata — ревью этапа 5
// (мажор 2): EEXIST-усыновление СВОЕГО ГИДРАТИРОВАННОГО плейсхолдера
// (OnDiskDataSize > 0) вызывает ensureDehydrated → Update с ПОЛНЫМИ
// метаданными записи — size/mtime локальной версии на момент выгрузки
// (урезанный entry дегидратировал бы в нулевой размер/эпоху).
func TestIngestRecreateExistsAdoptsHydratedHonestMetadata(t *testing.T) {
	p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "adopt-hydrated.txt")
	data := []byte("uploaded content")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	fi, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat local: %v", err)
	}
	modTime := fi.ModTime()
	p.remover = stampedRecreatingRemover{
		inner: recreatingRemover{inner: osRemover{}, path: local, content: []byte("user remade")},
		store: fstore,
		path:  local,
		ino:   func() uint64 { return backend.inodeOf("/adopt-hydrated.txt") },
	}
	// Модель фильтра: путь уже наш плейсхолдер, ГИДРАТИРОВАННЫЙ
	// (OnDiskDataSize > 0) — ensureDehydrated обязан дегидратировать
	// повторным Update с честными метаданными; identity пути подтверждается
	// STANDARD-запросом классификации (fix-cfapi-followups A1); StatOf
	// подтверждает равные версии выгруженной записи (свежесть equal —
	// дегидратация допустима, fix-cfapi-followups A2).
	fstore.local[local] = true
	fstore.standard[local] = &cfapi.CFPlaceholderStandardInfo{OnDiskDataSize: 12345}
	fstore.stats = map[string]fakeStat{local: {size: int64(len(data)), mtime: modTime}}

	p.runIngest(context.Background(), ingestTask{fsPath: "/adopt-hydrated.txt", local: local, key: "/adopt-hydrated.txt"})

	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1 (дегидратация усыновлённого)", len(updates))
	}
	u := updates[0]
	if u.path != local {
		t.Errorf("Update path = %q, ожидается %q", u.path, local)
	}
	if u.size != int64(len(data)) {
		t.Errorf("Update size = %d, ожидается %d (честный размер локальной версии)", u.size, len(data))
	}
	ft := windows.NsecToFiletime(modTime.Unix()*1e9 + int64(uint32(modTime.Nanosecond())))
	wantLastWrite := int64(ft.HighDateTime)<<32 | int64(ft.LowDateTime)
	if u.lastWriteTime != wantLastWrite {
		t.Errorf("Update LastWriteTime = %d, ожидается %d (честный mtime локальной версии)", u.lastWriteTime, wantLastWrite)
	}
	if u.flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync {
		t.Errorf("Update flags = 0x%x, ожидается DEHYDRATE|MARK_IN_SYNC", u.flags)
	}
	ino := backend.inodeOf("/adopt-hydrated.txt")
	if got, ok := idx.Path(ino); !ok || got != "/adopt-hydrated.txt" {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается /adopt-hydrated.txt (усыновлён)", ino, got, ok)
	}
}

// --- Этап 6: распространение операций (задачи 6.1–6.2), отмена выгрузки
// --- (задача 6.5), журнал (задача 6.3).

// Тестовые ключи blocked-уведомлений (U19): обработчик обязана ответить
// ровно один раз — факт и статус фиксирует fakeIngestStore.
var (
	testConn     = cfapi.ConnectionKey{Internal: 7}
	testTransfer = cfapi.TransferKey(8)
	testRequest  = cfapi.RequestKey(9)
)

// notifyJournalTestProvider — провайдер этапа 6 с журналом (без replayer —
// исполнение операций вызывается синхронно из теста).
func notifyJournalTestProvider(t *testing.T) (*Provider, *fakeIngestBackend, *fakeIngestStore, *fakeStore, *Index, *Journal, *opLog) {
	t.Helper()
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.journal = j
	return p, backend, store, fstore, idx, j, log
}

// TestNotifyDeleteKnownPlaceholder — удаление известного плейсхолдера
// доходит до backend (спека «Удаление плейсхолдера»), индекс чистится,
// ровно один ACK_DELETE со статусом успеха (U19: без него rm висит).
func TestNotifyDeleteKnownPlaceholder(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	if err := idx.Put(42, "/del.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/del.txt"] = []byte("x")
	backend.inodes["/del.txt"] = 42
	backend.mu.Unlock()

	p.notifyDeletePath(filepath.Join(p.root, "del.txt"), 42, false, testConn, testTransfer, testRequest)

	if backend.deletes != 1 {
		t.Fatalf("deletes = %d, ожидается 1", backend.deletes)
	}
	if len(backend.content("/del.txt")) != 0 {
		t.Error("backend-запись не удалена")
	}
	if _, ok := idx.Path(42); ok {
		t.Error("индекс не почищен")
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (исполнено сразу)", j.Ops())
	}
	// РОВНО ОДИН ack на job со статусом успеха и ключами уведомления (U19).
	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	ack := store.lastDeleteAck()
	if ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
	if ack.conn != testConn || ack.transferKey != testTransfer || ack.requestKey != testRequest {
		t.Errorf("ack ключи = %+v, ожидаются тестовые", ack)
	}
}

// TestNotifyDeleteUnknownIgnored — неизвестная запись (локальный plain-файл
// пользователя, инвариант задачи 6.2) в backend не передаётся никогда.
func TestNotifyDeleteUnknownIgnored(t *testing.T) {
	p, backend, store, _, _, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "plain-user.txt")
	if err := os.WriteFile(local, []byte("user data"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}

	p.notifyDeletePath(local, 0, false, testConn, testTransfer, testRequest)

	if backend.deletes != 0 {
		t.Errorf("deletes = %d, ожидается 0 (неизвестная запись)", backend.deletes)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
	if _, err := os.Stat(local); err != nil {
		t.Errorf("локальный файл пользователя затронут: %v", err)
	}
	// Неизвестное (plain) — ack Success: локальное удаление не блокируется.
	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess (не блокировать пользователя)", ack.status)
	}
}

// TestNotifyDeleteSyncRootNever — инвариант (спека «Удаление sync root»):
// удаление sync root НИКОГДА не передаётся в backend; Warn однократный.
func TestNotifyDeleteSyncRootNever(t *testing.T) {
	p, backend, store, _, _, j, _ := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	if err := p.idx.Put(1, "/"); err != nil {
		t.Fatalf("idx.Put корня: %v", err)
	}
	backend.mu.Lock()
	backend.dirs["/"] = true
	backend.inodes["/"] = 1
	backend.mu.Unlock()

	for i := 0; i < 3; i++ {
		p.notifyDeletePath(p.root, 1, i == 2, testConn, testTransfer, testRequest) // и как файл, и как каталог
	}
	if backend.deletes != 0 || backend.rmdirs != 0 {
		t.Errorf("backend затронут: deletes=%d rmdirs=%d, ожидается 0/0", backend.deletes, backend.rmdirs)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
	if n := hook.count("never propagated to the backend"); n != 1 {
		t.Errorf("строк Warn «never propagated»: %d, ожидается 1 (однократный)", n)
	}
	// Каждый вызов — ровно один ack Success (rm корня не блокируется).
	if n := store.deleteAckCount(); n != 3 {
		t.Errorf("ack'ов = %d, ожидается 3 (по одному на уведомление)", n)
	}
	if ack := store.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestNotifyDeleteOfflineAcksError — U19 (blocked-style) + спека «Удаление
// офлайн»: hub недоступен — ack с кодом отказа (rm пользователя завершается
// ошибкой, локальная запись ОСТАЁТСЯ — состояние консистентно), backend и
// индекс не тронуты, журнала нет (повтор — rm пользователя после
// восстановления; «после повтора» ls не содержит запись).
func TestNotifyDeleteOfflineAcksError(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	if err := idx.Put(43, "/off.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/off.txt"] = []byte("x")
	backend.inodes["/off.txt"] = 43
	backend.deleteErr = syscall.EIO // hub недоступен
	backend.mu.Unlock()

	p.notifyDeletePath(filepath.Join(p.root, "off.txt"), 43, false, testConn, testTransfer, testRequest)

	// Ровно один ack с кодом отказа (EIO → StatusIODeviceError); ключи job
	// доставлены без изменений.
	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	ack := store.lastDeleteAck()
	if ack.status != cfapi.StatusFromErrno(syscall.EIO) {
		t.Errorf("ack status = 0x%x, ожидается StatusFromErrno(EIO) 0x%x", ack.status, cfapi.StatusFromErrno(syscall.EIO))
	}
	if ack.conn != testConn || ack.transferKey != testTransfer || ack.requestKey != testRequest {
		t.Errorf("ack ключи = %+v, ожидаются тестовые", ack)
	}
	// Backend и индекс не тронуты (rm не удался — расхождения нет).
	if len(backend.content("/off.txt")) == 0 {
		t.Error("backend-запись удалена при недоступном hub")
	}
	if _, ok := idx.Path(43); !ok {
		t.Error("индекс потерял запись")
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пуст (локальный rm не удался — распространять нечего)", j.Ops())
	}
}

// TestNotifyDehydrateAcksSuccessOnce — NOTIFY_DEHYDRATE (fix-cfapi-followups
// 29.11, дефект «placeholder dehydrate виснет навсегда»): обработка
// тривиальна — ровно один ACK_DEHYDRATE StatusSuccess с ключами уведомления;
// backend/индекс/журнал не тронуты (дегидратацию фильтр выполняет сам,
// контент в backend к моменту in-sync — терять нечего).
func TestNotifyDehydrateAcksSuccessOnce(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	if err := idx.Put(50, "/deh.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/deh.txt"] = []byte("backend copy")
	backend.inodes["/deh.txt"] = 50
	backend.mu.Unlock()

	p.notifyDehydrate(&cfapi.NotifyDehydrateJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		Flags:         cfapi.CallbackDehydrateFlagNone,
		Reason:        cfapi.CallbackDehydrationReasonUserManual,
		Path:          filepath.Join(p.root, "deh.txt"),
		FileID:        50,
	})

	// РОВНО ОДИН ack со статусом успеха и ключами уведомления.
	if n := store.dehydrateAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	ack := store.lastDehydrateAck()
	if ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
	if ack.conn != testConn || ack.transferKey != testTransfer || ack.requestKey != testRequest {
		t.Errorf("ack ключи = %+v, ожидаются тестовые", ack)
	}
	// Backend и индекс не тронуты (уведомление не несёт распространяемой
	// операции).
	if backend.deletes != 0 || backend.rmdirs != 0 {
		t.Errorf("backend затронут: deletes=%d rmdirs=%d, ожидается 0/0", backend.deletes, backend.rmdirs)
	}
	if len(backend.content("/deh.txt")) == 0 {
		t.Error("backend-запись пропала")
	}
	if _, ok := idx.Path(50); !ok {
		t.Error("индекс потерял запись")
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пуст", j.Ops())
	}
}

// TestNotifyDehydrateReadOnlyStillAcks — ACK безусловен (в отличие от
// delete/rename ветки readOnly нет): в --read-only дегидратацию фильтр
// выполняет сам, но ответ обязателен — иначе unpin пользователя висит
// навсегда (дефект 29.11).
func TestNotifyDehydrateReadOnlyStillAcks(t *testing.T) {
	p, _, store, _, _, _, _ := notifyJournalTestProvider(t)
	p.readOnly = true

	p.notifyDehydrate(&cfapi.NotifyDehydrateJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		Path:          filepath.Join(p.root, "ro.txt"),
	})

	if n := store.dehydrateAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1 (ACK безусловен)", n)
	}
	if ack := store.lastDehydrateAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestNotifyRenameKnownPlaceholder — спека «Переименование»: известный
// плейсхолдер переименовывается в backend, индекс переносится на новый путь
// (inode сохраняется, пере-резолв через backend Stat), журнал пуст.
func TestNotifyRenameKnownPlaceholder(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	data := []byte("renamed content")
	if err := idx.Put(9, "/old.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/old.txt"] = data
	backend.inodes["/old.txt"] = 9
	backend.mu.Unlock()
	store.setStandard(filepath.Join(p.root, "new.txt"), cfapi.InSyncStateInSync)

	p.notifyRenamePaths(context.Background(), filepath.Join(p.root, "old.txt"), filepath.Join(p.root, "new.txt"), 9, false, testConn, testTransfer, testRequest)

	if backend.renames != 1 {
		t.Fatalf("renames = %d, ожидается 1", backend.renames)
	}
	if got := backend.content("/new.txt"); string(got) != string(data) {
		t.Errorf("содержимое /new.txt = %q, ожидается %q", got, data)
	}
	if len(backend.content("/old.txt")) != 0 {
		t.Error("старая запись backend не переехала")
	}
	if got, ok := idx.Path(9); !ok || got != "/new.txt" {
		t.Errorf("idx.Path(9) = (%q, %v), ожидается /new.txt (inode сохранён)", got, ok)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
	// РОВНО ОДИН ACK_RENAME со статусом успеха (U19: без него mv висит).
	if n := store.renameAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastRenameAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestNotifyRenameUnknownIgnored — переименование не-плейсхолдера в backend
// не передаётся (задача 6.2); ack Success — локальный mv не блокируется.
func TestNotifyRenameUnknownIgnored(t *testing.T) {
	p, backend, store, _, _, j, _ := notifyJournalTestProvider(t)
	if err := os.WriteFile(filepath.Join(p.root, "u1.txt"), []byte("a"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(p.root, "u2.txt"), []byte("a"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	p.notifyRenamePaths(context.Background(), filepath.Join(p.root, "u1.txt"), filepath.Join(p.root, "u2.txt"), 0, false, testConn, testTransfer, testRequest)

	if backend.renames != 0 {
		t.Errorf("renames = %d, ожидается 0", backend.renames)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
	if n := store.renameAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastRenameAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestNotifyRenameOfflineAcksError — U19 (blocked-style): hub недоступен —
// ack с кодом отказа (mv пользователя завершается ошибкой, запись остаётся
// на старом имени локально и в backend — состояние консистентно), журнал
// пуст (повтор — mv пользователя после восстановления).
func TestNotifyRenameOfflineAcksError(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	if err := idx.Put(11, "/r1.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.files["/r1.txt"] = []byte("x")
	backend.inodes["/r1.txt"] = 11
	backend.renameErr = syscall.EIO
	backend.mu.Unlock()

	p.notifyRenamePaths(context.Background(), filepath.Join(p.root, "r1.txt"), filepath.Join(p.root, "r2.txt"), 11, false, testConn, testTransfer, testRequest)

	if n := store.renameAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastRenameAck(); ack.status != cfapi.StatusFromErrno(syscall.EIO) {
		t.Errorf("ack status = 0x%x, ожидается StatusFromErrno(EIO)", ack.status)
	}
	// Backend и индекс не тронуты (mv не удался).
	if len(backend.content("/r1.txt")) == 0 || len(backend.content("/r2.txt")) != 0 {
		t.Error("backend-запись переименована при недоступном hub")
	}
	if got, ok := idx.Path(11); !ok || got != "/r1.txt" {
		t.Errorf("idx.Path(11) = (%q, %v), ожидается /r1.txt", got, ok)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пуст (локальный mv не удался)", j.Ops())
	}
}

// TestNotifyDirCreate — спека «Новый каталог»: пользовательский каталог
// создаётся в backend (Mkdir), конвертируется в плейсхолдер (MARK_IN_SYNC),
// попадает в индекс.
func TestNotifyDirCreate(t *testing.T) {
	p, backend, _, fstore, idx, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "brand-new")
	if err := os.Mkdir(local, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	p.notifyDirCreate(context.Background(), local)

	if backend.mkdirs != 1 {
		t.Fatalf("mkdirs = %d, ожидается 1", backend.mkdirs)
	}
	if !backend.hasDir("/brand-new") {
		t.Error("каталог не создан в backend")
	}
	converts := fstore.convertCalls()
	if len(converts) != 1 || !converts[0].isDir || converts[0].flags != cfapi.ConvertFlagMarkInSync {
		t.Fatalf("конверсии = %+v, ожидается конверсия каталога MARK_IN_SYNC", converts)
	}
	ino, _, _ := backend.Stat(noopCtx(), "/brand-new")
	if got, ok := idx.Path(ino); !ok || got != "/brand-new" {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается /brand-new", ino, got, ok)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
}

// TestNotifyDirCreateKnownSkip — каталог, уже известный индексу (создан
// walk-ом), повторно не создаётся и не конвертируется.
func TestNotifyDirCreateKnownSkip(t *testing.T) {
	p, backend, _, fstore, _, j, _ := notifyJournalTestProvider(t)
	if err := p.idx.Put(77, "/walkdir"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	local := filepath.Join(p.root, "walkdir")
	if err := os.Mkdir(local, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	p.notifyDirCreate(context.Background(), local)

	if backend.mkdirs != 0 {
		t.Errorf("mkdirs = %d, ожидается 0 (известный плейсхолдер)", backend.mkdirs)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий = %d, ожидается 0", n)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
}

// TestNotifyDirCreateOfflineJournals — hub недоступен: mkdir в журнале;
// исполнение создаёт каталог в backend и доводит локальный до плейсхолдера.
func TestNotifyDirCreateOfflineJournals(t *testing.T) {
	p, backend, _, fstore, idx, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "offline-dir")
	if err := os.Mkdir(local, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	backend.mu.Lock()
	backend.mkdirErr = syscall.EIO
	backend.mu.Unlock()

	p.notifyDirCreate(context.Background(), local)

	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpMkdir || ops[0].Path != "/offline-dir" {
		t.Fatalf("журнал = %+v, ожидается mkdir /offline-dir", ops)
	}
	backend.mu.Lock()
	backend.mkdirErr = 0
	backend.mu.Unlock()
	if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
		t.Fatalf("executeJournalOp: %v", err)
	}
	if !backend.hasDir("/offline-dir") {
		t.Error("каталог не создан в backend после восстановления")
	}
	if n := len(fstore.convertCalls()); n != 1 || !fstore.convertCalls()[0].isDir {
		t.Errorf("конверсии = %+v, ожидается одна конверсия каталога", fstore.convertCalls())
	}
	ino, _, _ := backend.Stat(noopCtx(), "/offline-dir")
	if _, ok := idx.Path(ino); !ok {
		t.Error("каталог не попал в индекс")
	}
}

// TestNotifyDirDelete — удаление каталога-плейсхолдера: Rmdir в backend,
// индекс чистится с потомками (DeletePrefix).
func TestNotifyDirDelete(t *testing.T) {
	p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
	if err := idx.Put(5, "/gone-dir"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := idx.Put(6, "/gone-dir/inner.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.dirs["/gone-dir"] = true
	backend.inodes["/gone-dir"] = 5
	backend.mu.Unlock()

	p.notifyDeletePath(filepath.Join(p.root, "gone-dir"), 0, true, testConn, testTransfer, testRequest)

	if backend.rmdirs != 1 {
		t.Fatalf("rmdirs = %d, ожидается 1", backend.rmdirs)
	}
	if backend.hasDir("/gone-dir") {
		t.Error("каталог backend не удалён")
	}
	if _, ok := idx.Path(5); ok {
		t.Error("индекс каталога не почищен")
	}
	if _, ok := idx.Path(6); ok {
		t.Error("потомок каталога не снят с индекса (DeletePrefix)")
	}
	// Каталог идёт через тот же ACK_DELETE (NOTIFY_DELETE + IS_DIRECTORY).
	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// --- change cfapi-delete-dir-defer: отложенное удаление каталога ---

// journalAtAckStore — fakeIngestStore с проверкой порядка «журнал до ACK»
// (тест 2.2): на момент AnswerDelete отложенная операция уже обязана ждать
// в журнале.
type journalAtAckStore struct {
	*fakeIngestStore
	journal      *Journal
	fsPath       string
	pendingAtAck bool
}

func (s *journalAtAckStore) AnswerDelete(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, flags uint32, status cfapi.NTStatus) error {
	if s.journal.HasPending(OpDelete, s.fsPath) {
		s.pendingAtAck = true
	}
	return s.fakeIngestStore.AnswerDelete(conn, transferKey, requestKey, flags, status)
}

// TestNotifyDirNotEmptyDefersToJournal — тест 2.2 (спека «В backend остались
// записи»): rm известного каталога, backend-каталог непуст (ENOTEMPTY) —
// OpDelete «по inode» в журнале ДО ACK, ACK_DELETE StatusSuccess (rm
// завершается), запись каталога остаётся в индексе, маркер
// delete_dir_deferred с числом известных детей.
func TestNotifyDirNotEmptyDefersToJournal(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	if err := idx.Put(70, "/defer"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := idx.Put(71, "/defer/kid.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.dirs["/defer"] = true
	backend.inodes["/defer"] = 70
	backend.files["/defer/kid.txt"] = []byte("x") // backend-остаток — ENOTEMPTY
	backend.inodes["/defer/kid.txt"] = 71
	backend.mu.Unlock()
	ackStore := &journalAtAckStore{fakeIngestStore: store, journal: j, fsPath: "/defer"}
	p.istore = ackStore

	p.notifyDeletePath(filepath.Join(p.root, "defer"), 70, true, testConn, testTransfer, testRequest)

	// OpDelete «по inode» в журнале ДО ACK (форма close-ветки), IsDir:true.
	ops := j.Ops()
	if len(ops) != 1 {
		t.Fatalf("журнал = %+v, ожидается одна запись", journalOpPaths(ops))
	}
	if ops[0].Type != OpDelete || ops[0].Path != "/defer" || ops[0].Ino != 70 || !ops[0].IsDir {
		t.Fatalf("op = %+v, ожидается delete /defer ino=70 isDir=true", *ops[0])
	}
	if !ackStore.pendingAtAck {
		t.Error("ACK ушёл раньше записи в журнал")
	}
	// ACK StatusSuccess: rm пользователя завершается, донесение — журнал.
	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
	// Запись каталога осталась в индексе (нужна decomposeDeleteDir).
	if got, ok := idx.LookupPath("/defer"); !ok || got != 70 {
		t.Errorf("idx.LookupPath(/defer) = (%d, %v), ожидается (70, true)", got, ok)
	}
	if got, ok := idx.LookupPath("/defer/kid.txt"); !ok || got != 71 {
		t.Errorf("idx.LookupPath потомка = (%d, %v), ожидается (71, true)", got, ok)
	}
	// Маркер deferred с числом известных детей (один прямой ребёнок).
	if n := hook.count("delete_dir_deferred"); n != 1 {
		t.Errorf("маркеров delete_dir_deferred = %d, ожидается 1", n)
	}
	if n := hook.count("(1 known children)"); n != 1 {
		t.Errorf("маркер без числа известных детей: %v", hook.messages)
	}
	// Backend не тронут отложенной веткой (родитель и ребёнок на месте).
	if !backend.hasDir("/defer") || len(backend.content("/defer/kid.txt")) == 0 {
		t.Error("backend изменён отложенной веткой")
	}
}

// TestNotifyDirDeleteAckRulesUnchanged — тест 2.3: пустой каталог (успех
// Rmdir) и чужие ошибки backend — ACK по прежним правилам; отложенной ветки
// нет, журнал не пишется.
func TestNotifyDirDeleteAckRulesUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deleteErr syscall.Errno
		wantAck   cfapi.NTStatus
	}{
		{"success", 0, cfapi.StatusSuccess},
		{"EACCES", syscall.EACCES, cfapi.StatusAccessDenied},
		{"EIO", syscall.EIO, cfapi.StatusFromErrno(syscall.EIO)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
			hook := &logCapture{}
			logger.AddHook(hook)
			if err := idx.Put(80, "/plain-dir"); err != nil {
				t.Fatalf("idx.Put: %v", err)
			}
			backend.mu.Lock()
			backend.dirs["/plain-dir"] = true
			backend.inodes["/plain-dir"] = 80
			backend.deleteErr = tc.deleteErr
			backend.mu.Unlock()

			p.notifyDeletePath(filepath.Join(p.root, "plain-dir"), 80, true, testConn, testTransfer, testRequest)

			if n := store.deleteAckCount(); n != 1 {
				t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
			}
			if ack := store.lastDeleteAck(); ack.status != tc.wantAck {
				t.Errorf("ack status = 0x%x, ожидается 0x%x", ack.status, tc.wantAck)
			}
			if n := len(j.Ops()); n != 0 {
				t.Errorf("журнал = %+v, ожидается пуст (ветка не отложенная)", journalOpPaths(j.Ops()))
			}
			if n := hook.count("delete_dir_deferred"); n != 0 {
				t.Errorf("маркер deferred при %s — ветка сработала ошибочно", tc.name)
			}
			if tc.deleteErr == 0 {
				if backend.hasDir("/plain-dir") {
					t.Error("каталог backend не удалён при успехе")
				}
				if _, ok := idx.Path(80); ok {
					t.Error("индекс не почищен при успехе")
				}
			} else {
				if !backend.hasDir("/plain-dir") {
					t.Errorf("%s: каталог backend удалён при отказе", tc.name)
				}
				if _, ok := idx.Path(80); !ok {
					t.Errorf("%s: индекс потерял запись при отказе", tc.name)
				}
			}
		})
	}
}

// TestNotifyDirDeferredDuplicateOpIdempotent — тест 2.7 (design п. 4):
// дубликаты OpDelete после live-ветки идемпотентны. Повторный rm-notify при
// ждущей записи — HasPending-гард не сбрасывает ts (запись та же); guard B
// (finalizeIngest vanished) ставит OpDelete тем же ключом — дедуп
// Type+lower(Path) схлопывает в одну запись; исполнение одно — родитель
// удаляется ровно один раз.
func TestNotifyDirDeferredDuplicateOpIdempotent(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	ctx := context.Background()
	if err := idx.Put(90, "/dup"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := idx.Put(91, "/dup/kid.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	backend.mu.Lock()
	backend.dirs["/dup"] = true
	backend.inodes["/dup"] = 90
	backend.files["/dup/kid.txt"] = []byte("x")
	backend.inodes["/dup/kid.txt"] = 91
	backend.mu.Unlock()

	// Live-ветка: отложенная запись (ts1, IsDir:true).
	p.notifyDeletePath(filepath.Join(p.root, "dup"), 90, true, testConn, testTransfer, testRequest)
	first := j.Ops()
	if len(first) != 1 || first[0].Ino != 90 || !first[0].IsDir {
		t.Fatalf("журнал после live-ветки = %+v, ожидается одна запись /dup", journalOpPaths(first))
	}
	ts1 := first[0].Ts

	// Повторный rm-notify при ждущей записи: HasPending — запись НЕ заменяется
	// (ts сохранён).
	p.notifyDeletePath(filepath.Join(p.root, "dup"), 90, true, testConn, testTransfer, testRequest)
	again := j.Ops()
	if len(again) != 1 || again[0].Ts != ts1 {
		t.Fatalf("повторный notify сбросил запись: %+v (ts %d -> %d)", journalOpPaths(again), ts1, again[0].Ts)
	}

	// Guard B (форма finalizeIngest vanished): OpDelete по тому же пути —
	// дедуп ключом, одна запись (свежий ts заменяет — гвард Ack её снимет).
	p.journalAdd(JournalOp{Type: OpDelete, Path: "/dup", Ino: 90})
	dup := j.Ops()
	if len(dup) != 1 {
		t.Fatalf("журнал после guard B = %+v, ожидается одна запись (дедуп)", journalOpPaths(dup))
	}

	// Одно исполнение: декомпозиция — ребёнок, затем родитель; журнальная
	// операция исполняется ровно один раз (live-попытки двух notify выше
	// не считаются).
	if err := p.executeJournalOp(ctx, dup[0]); !errors.Is(err, errNeedsDecompose) {
		t.Fatalf("executeJournalOp = %v, ожидается errNeedsDecompose", err)
	}
	logBefore := len(backend.log.snapshot())
	for _, op := range j.Ops() {
		if err := p.executeJournalOp(ctx, op); err != nil {
			t.Fatalf("executeJournalOp(%s %s): %v", op.Type, op.Path, err)
		}
		if err := j.Ack(op); err != nil {
			t.Fatalf("Ack(%s): %v", op.Key(), err)
		}
	}
	if j.Len() != 0 {
		t.Errorf("журнал = %+v, ожидается пуст", journalOpPaths(j.Ops()))
	}
	if backend.hasDir("/dup") || len(backend.content("/dup/kid.txt")) != 0 {
		t.Error("backend не дочищен после исполнения")
	}
	removed := 0
	for _, e := range backend.log.snapshot()[logBefore:] {
		if e == "rmdir:/dup" {
			removed++
		}
	}
	if removed != 1 {
		t.Errorf("журнальных удалений родителя = %d, ожидается 1 (одно исполнение)", removed)
	}
}

// TestNotifyDirRename — переименование каталога-плейсхолдера: backend
// rename, пути потомков в индексе переносит RenamePrefix.
func TestNotifyDirRename(t *testing.T) {
	p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
	backend.mu.Lock()
	backend.dirs["/odir"] = true
	backend.inodes["/odir"] = 5
	backend.mu.Unlock()
	if err := idx.Put(5, "/odir"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	if err := idx.Put(6, "/odir/kid.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	p.notifyRenamePaths(context.Background(), filepath.Join(p.root, "odir"), filepath.Join(p.root, "ndir"), 0, true, testConn, testTransfer, testRequest)

	if backend.renames != 1 {
		t.Fatalf("renames = %d, ожидается 1", backend.renames)
	}
	if !backend.hasDir("/ndir") || backend.hasDir("/odir") {
		t.Error("каталог backend не переименован")
	}
	if got, ok := idx.Path(5); !ok || got != "/ndir" {
		t.Errorf("idx.Path(5) = (%q, %v), ожидается /ndir", got, ok)
	}
	if got, ok := idx.Path(6); !ok || got != "/ndir/kid.txt" {
		t.Errorf("idx.Path(6) = (%q, %v), ожидается /ndir/kid.txt", got, ok)
	}
	// Каталог-rename идёт через тот же ACK_RENAME (NOTIFY_RENAME + IS_DIRECTORY).
	if n := store.renameAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается ровно 1", n)
	}
	if ack := store.lastRenameAck(); ack.status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
	}
}

// TestUploadCanceledAfterFlushJournalsDelete — задача 6.5 (design.md D9
// «Удаление локального файла с незавершённой выгрузкой»): REMOVED в окне
// выгрузки ПОСЛЕ подтверждённого Flush — версия уже в backend, в журнал
// ставится удаление по inode; исполнение оставляет backend без файла.
func TestUploadCanceledAfterFlushJournalsDelete(t *testing.T) {
	p, backend, _, fstore, _, j, log := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "cancel.txt")
	data := patternBytes(200)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Flush блокируется до команды теста — окно «версия подтверждается».
	gate := make(chan struct{})
	backend.mu.Lock()
	backend.flushGate = gate
	backend.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/cancel.txt", local: local, key: "/cancel.txt"})
	}()
	waitFor(t, func() bool { return containsKind(log, "truncate") }) // до Flush дошёл

	// Пользователь удаляет файл в окне выгрузки → REMOVED. Реальное окно
	// удаления — до открытия/после закрытия read-хендла (os.Open не несёт
	// FILE_SHARE_DELETE — само удаление блокируется до закрытия; событие
	// REMOVED доходит до handleLocalRemoved асинхронно в любом случае), в
	// тесте — прямая подача события.
	p.handleLocalRemoved(local)

	// Выгрузка завершается (Flush подтверждает версию).
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	// Финализации не было (файл удалён), журнал: удаление по inode.
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий = %d, ожидается 0 (финализация отменена)", n)
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/cancel.txt" {
		t.Fatalf("журнал = %+v, ожидается delete /cancel.txt", ops)
	}
	if ops[0].Ino == 0 || ops[0].Ino != backend.inodeOf("/cancel.txt") {
		t.Errorf("op.Ino = %d, ожидается inode backend %d", ops[0].Ino, backend.inodeOf("/cancel.txt"))
	}
	// Локальная запись удалена (read-хендл закрыт — теперь удаление возможно);
	// исполнение очереди: backend без файла (DoD «backend без файла»).
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local после выгрузки: %v", err)
	}
	if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
		t.Fatalf("executeJournalOp: %v", err)
	}
	if len(backend.content("/cancel.txt")) != 0 {
		t.Error("backend не очищен от подтверждённой версии удалённого файла")
	}
}

// containsKind — проверка наличия вида операции в журнале вызовов.
func containsKind(l *opLog, kind string) bool {
	for _, k := range l.kinds() {
		if k == kind {
			return true
		}
	}
	return false
}

// containsOp — проверка наличия ПОЛНОЙ строки операции (с аргументами):
// маркеры вида write-entered:<path> видом не различаются (ревью 2 MINOR 2).
func containsOp(l *opLog, op string) bool {
	for _, k := range l.snapshot() {
		if k == op {
			return true
		}
	}
	return false
}

// noopCtx — meta.Context для подменного backend (им не используется).
func noopCtx() meta.Context {
	return meta.WrapWithCancel(context.Background(), uint32(os.Getpid()), 0, nil)
}

// TestCancelBeforeFlushQueuesDeleteForCreatedEntry — REMOVED в окне выгрузки ДО подтверждения
// Flush (блокировка первой записи, порции по 16 байт): версия не
// подтверждена — задания выгрузки пути в журнале нет; запись, СОЗДАННАЯ
// этой задачей (Create вернул успех), ставится на удаление по inode —
// иначе пустая запись с зарегистрированным префиксом осталась бы «призраком»
// (change fix-cfapi-replay-idempotency, задача 2.4/D9). Удаление существовавшей
// до задачи версии донесёт NOTIFY_FILE_DELETED (плейсхолдер).
func TestCancelBeforeFlushQueuesDeleteForCreatedEntry(t *testing.T) {
	p, backend, _, fstore, _, j, log := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "precancel.txt")
	if err := os.WriteFile(local, patternBytes(64), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	wg := make(chan struct{})
	backend.mu.Lock()
	backend.writeGate = wg
	backend.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/precancel.txt", local: local, key: "/precancel.txt"})
	}()
	waitFor(t, func() bool { return containsKind(log, "create") })

	// Пользователь удаляет файл в окне записи → REMOVED → отмена (событие
	// подаётся напрямую — см. комментарий в TestUploadCanceledAfterFlushJournalsDelete).
	p.handleLocalRemoved(local)
	close(wg)
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil (отмена — не ошибка)", err)
	}
	// Запись создана этой задачей — журнал: удаление по inode созданной
	// записи; операции OpUpload пути нет.
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/precancel.txt" {
		t.Fatalf("журнал = %+v, ожидается один delete /precancel.txt", ops)
	}
	if ops[0].Ino == 0 || ops[0].Ino != backend.inodeOf("/precancel.txt") {
		t.Errorf("op.Ino = %d, ожидается inode созданной записи %d", ops[0].Ino, backend.inodeOf("/precancel.txt"))
	}
	if containsKind(log, "flush") || containsKind(log, "truncate") {
		t.Errorf("подтверждение версии при отмене: %v", log.kinds())
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("конверсий = %d, ожидается 0", n)
	}
	// Повтор удаления: запись с тем же inode удаляется из backend,
	// индекс чистится; операция снимается (Ack — в replayer'е, здесь вручную).
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local: %v", err)
	}
	if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
		t.Fatalf("executeJournalOp(delete): %v", err)
	}
	if err := j.Ack(ops[0]); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := backend.content("/precancel.txt"); len(got) != 0 {
		t.Error("созданная запись не удалена повтором удаления по inode")
	}
	if len(j.Ops()) != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
}

// TestRemovedReplacesPendingUploadWithDelete — задача 6.5: REMOVED при
// ожидающей в журнале выгрузке БЕЗ активного задания (снятое занятостью/
// остановкой) — выгрузка заменяется удалением; исполнение очищает backend
// (ENOENT — исполнено).
func TestRemovedReplacesPendingUploadWithDelete(t *testing.T) {
	p, backend, _, _, _, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "busy2.txt")
	if err := os.WriteFile(local, []byte("confirmed"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/busy2.txt"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	backend.mu.Lock()
	backend.files["/busy2.txt"] = []byte("confirmed")
	backend.inodes["/busy2.txt"] = 21
	backend.mu.Unlock()
	// Запись известна индексу — inode попадает в замену (fix-1.4).
	if err := p.idx.Put(21, "/busy2.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	// Файл удалён, активной выгрузки нет — выгрузка меняется на удаление.
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local: %v", err)
	}
	p.handleLocalRemoved(local)

	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/busy2.txt" {
		t.Fatalf("журнал = %+v, ожидается delete /busy2.txt", ops)
	}
	if ops[0].Ino != 21 {
		t.Errorf("op.Ino = %d, ожидается 21 (inode из индекса, fix-1.4)", ops[0].Ino)
	}
	if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
		t.Fatalf("executeJournalOp: %v", err)
	}
	if len(backend.content("/busy2.txt")) != 0 {
		t.Error("подтверждённая версия удалённого файла не вычищена")
	}
}

// TestRemovedOwnEventSuppressed — собственное событие финализации
// (replace-after-upload) не отменяет выгрузку: в окне супрессии REMOVED
// игнорируется, журнал пуст.
func TestRemovedOwnEventSuppressed(t *testing.T) {
	p, _, _, _, _, j, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	local := filepath.Join(p.root, "own.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	p.markSelfEvent("/own.txt")

	p.handleLocalRemoved(local)

	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (собственное событие)", j.Ops())
	}
}

// ---------------------------------------------------------------------------
// Реестр собственных мутаций (change fix-cfapi-self-event-identity):
// юниты гейта на fakeClock (tasks 2.3) и R1-тест (tasks 3.5) — вердиктные
// таблицы design.md.
// ---------------------------------------------------------------------------

// newGateTestProvider — провайдер с fakeClock для юнитов гейта реестра.
func newGateTestProvider(t *testing.T) (*Provider, *fakeClock) {
	t.Helper()
	p, _, _, _, _, _ := newIngestTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock
	return p, clock
}

// TestSelfMutationGate_EchoSuppressedByIdentity — removal-таблица: запись
// завершена, не placed, идентичность сигнала совпала с removedID — echo
// (супрессия по identity; NOTIFY_DELETE несёт FileID удалённого).
func TestSelfMutationGate_EchoSuppressedByIdentity(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/a.txt", 7, 1)
	p.settleSelfMutation("/a.txt", true, 0, false)

	verdict, reason := p.selfMutationGate("/a.txt", selfMutationRemoval, 7, aliveUnknown)
	if verdict != gateEcho || reason != "identity" {
		t.Fatalf("verdict=%v reason=%q, ожидается echo/identity", verdict, reason)
	}
}

// TestSelfMutationGate_RealDeletionOfPlacedProcessed — removal-таблица:
// запись завершена с placed, пути нет (os.Lstat живости — selfMutationAlive)
// — real: настоящее удаление размещённого объекта в окне обрабатывается
// (класс R1), окно не применяется.
func TestSelfMutationGate_RealDeletionOfPlacedProcessed(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/b.txt", 0, 1)
	p.settleSelfMutation("/b.txt", true, 9, true)
	p.markSelfEvent("/b.txt") // окно активно — гейт обязан его обойти
	if suppressed, _ := p.selfEventSuppressed("/b.txt"); !suppressed {
		t.Fatal("окно супрессии не активно (препарируемый сценарий)")
	}
	if alive := p.selfMutationAlive("/b.txt"); alive != aliveNo {
		t.Fatalf("alive = %d, ожидается aliveNo (файла нет на диске)", alive)
	}

	verdict, reason := p.selfMutationGate("/b.txt", selfMutationRemoval, 0, p.selfMutationAlive("/b.txt"))
	if verdict != gateReal || reason != "" {
		t.Fatalf("verdict=%v reason=%q, ожидается real", verdict, reason)
	}
}

// TestSelfMutationGate_ForeignDeleteNotSuppressed — removal-таблица:
// запись завершена, не placed, идентичность сигнала чужая — real даже при
// активном окне (спека «Delete signal with foreign identity is not
// suppressed»).
func TestSelfMutationGate_ForeignDeleteNotSuppressed(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/c.txt", 7, 1)
	p.settleSelfMutation("/c.txt", true, 0, false)
	p.markSelfEvent("/c.txt")

	verdict, _ := p.selfMutationGate("/c.txt", selfMutationRemoval, 99, aliveUnknown)
	if verdict != gateReal {
		t.Fatalf("verdict=%v, ожидается real (чужой FileID)", verdict)
	}
}

// TestSelfMutationGate_ZombieDeleteSuppressedWhileAlive — removal-таблица:
// запись завершена с placed, объект жив (zombie-сигнал 11.12) — echo по
// liveness.
func TestSelfMutationGate_ZombieDeleteSuppressedWhileAlive(t *testing.T) {
	p, _ := newGateTestProvider(t)
	local := filepath.Join(p.root, "z.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	p.markSelfMutation("/z.txt", 0, 1)
	p.settleSelfMutation("/z.txt", true, 9, true)
	if alive := p.selfMutationAlive("/z.txt"); alive != aliveYes {
		t.Fatalf("alive = %d, ожидается aliveYes (файл жив)", alive)
	}

	verdict, reason := p.selfMutationGate("/z.txt", selfMutationRemoval, 0, p.selfMutationAlive("/z.txt"))
	if verdict != gateEcho || reason != "liveness" {
		t.Fatalf("verdict=%v reason=%q, ожидается echo/liveness", verdict, reason)
	}
}

// TestSelfMutationGate_RemovedEchoConsumedOnce — счётчик эхо REMOVED
// consume-once (design.md D6, спека «Watcher REMOVED echo is consumed
// once»): первый X=0-сигнал после собственного удаления подавляется
// счётчиком, второй — real.
func TestSelfMutationGate_RemovedEchoConsumedOnce(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/e.txt", 5, 1)
	p.settleSelfMutation("/e.txt", true, 0, false)

	verdict, reason := p.selfMutationGate("/e.txt", selfMutationRemoval, 0, aliveUnknown)
	if verdict != gateEcho || reason != "counter" {
		t.Fatalf("verdict=%v reason=%q, ожидается echo/counter (первое эхо)", verdict, reason)
	}
	verdict, _ = p.selfMutationGate("/e.txt", selfMutationRemoval, 0, aliveUnknown)
	if verdict != gateReal {
		t.Fatalf("verdict=%v, ожидается real (счётчик исчерпан consume-once)", verdict)
	}
}

// TestSelfMutationGate_NoRecordFallsBackToWindow — записи нет (окно ставится
// markSelfEvent'ом прежними тестами/потоками) — undecided: решение уходит
// окну по пути, поведение байт-в-байт прежнее (спека «No record falls back
// to path window»).
func TestSelfMutationGate_NoRecordFallsBackToWindow(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfEvent("/d.txt")
	if suppressed, _ := p.selfEventSuppressed("/d.txt"); !suppressed {
		t.Fatal("окно супрессии не активно (препарируемый сценарий)")
	}

	verdict, reason := p.selfMutationGate("/d.txt", selfMutationRemoval, 0, aliveUnknown)
	if verdict != gateUndecided || reason != "" {
		t.Fatalf("verdict=%v reason=%q, ожидается undecided (без записи)", verdict, reason)
	}
	verdict, _ = p.selfMutationGate("/d.txt", selfMutationClose, 0, aliveUnknown)
	if verdict != gateUndecided {
		t.Fatalf("close: verdict=%v, ожидается undecided (без записи)", verdict)
	}
}

// TestSelfMutationGate_UnknownIdentityFallsBackToWindow — removal-таблица:
// запись завершена, не placed, removedID неизвестен (0), сигнал несёт
// идентичность — undecided: сверить нечем, решение уходит окну (спека
// «Unknown identity falls back to path window»).
func TestSelfMutationGate_UnknownIdentityFallsBackToWindow(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/u.txt", 0, 1) // удаляли plain-файл — идентичность неизвестна
	p.settleSelfMutation("/u.txt", true, 0, false)
	p.markSelfEvent("/u.txt")

	verdict, _ := p.selfMutationGate("/u.txt", selfMutationRemoval, 42, aliveUnknown)
	if verdict != gateUndecided {
		t.Fatalf("verdict=%v, ожидается undecided (removedID неизвестен)", verdict)
	}
}

// TestSelfMutationGate_RecordExpiresWithWindow — TTL записи равен окну
// самособытий (спека «Record expires with window»): после окна записи нет и
// сигнал по пути обрабатывается (undecided, окна тоже нет).
func TestSelfMutationGate_RecordExpiresWithWindow(t *testing.T) {
	p, clock := newGateTestProvider(t)
	p.markSelfMutation("/r.txt", 7, 1)
	p.settleSelfMutation("/r.txt", true, 0, false)
	p.markSelfEvent("/r.txt")

	clock.advance(selfEventSuppressWindow + time.Second)
	if _, ok := p.selfMutationRecordOf("/r.txt"); ok {
		t.Fatal("запись реестра пережила окно")
	}
	if suppressed, _ := p.selfEventSuppressed("/r.txt"); suppressed {
		t.Fatal("окно супрессии пережило свой срок")
	}
	verdict, _ := p.selfMutationGate("/r.txt", selfMutationRemoval, 0, aliveUnknown)
	if verdict != gateUndecided {
		t.Fatalf("verdict=%v, ожидается undecided после истечения", verdict)
	}
}

// TestSelfMutationGate_InFlightSuppressesDeletes — removal-таблица: запись
// объявлена, не завершена — echo (reason=pending), эхо REMOVED consume-once
// уменьшает счётчик (спека «Mutation in flight suppresses delete signals»).
func TestSelfMutationGate_InFlightSuppressesDeletes(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/f.txt", 7, 1)

	verdict, reason := p.selfMutationGate("/f.txt", selfMutationRemoval, 0, aliveUnknown)
	if verdict != gateEcho || reason != "pending" {
		t.Fatalf("verdict=%v reason=%q, ожидается echo/pending (в полёте)", verdict, reason)
	}
	rec, ok := p.selfMutationRecordOf("/f.txt")
	if !ok || rec.settled {
		t.Fatalf("запись = (%+v, %v), ожидается живая в полёте", rec, ok)
	}
	if rec.removalPending != 0 {
		t.Errorf("removalPending = %d, ожидается 0 (эхо израсходовано)", rec.removalPending)
	}
	// Идентичный эхо-сигнал с FileID тоже подавляется в полёте (гонка
	// доставки NOTIFY_DELETE mid-mutation).
	if verdict, _ := p.selfMutationGate("/f.txt", selfMutationRemoval, 7, aliveUnknown); verdict != gateEcho {
		t.Fatalf("verdict=%v, ожидается echo для идентичного эха в полёте", verdict)
	}
}

// TestSelfMutationGate_CloseForeignIdentityBypassesWindow — close-таблица:
// запись завершена, сигнал close с чужой идентичностью — real до запроса,
// окно не применяется (спека «Close signal with foreign identity bypasses
// window»); совпавшая — undecided (окно до запроса, ноль I/O).
func TestSelfMutationGate_CloseForeignIdentityBypassesWindow(t *testing.T) {
	p, _ := newGateTestProvider(t)
	p.markSelfMutation("/h.txt", 7, 1)
	p.settleSelfMutation("/h.txt", true, 11, true)
	p.markSelfEvent("/h.txt")
	if suppressed, _ := p.selfEventSuppressed("/h.txt"); !suppressed {
		t.Fatal("окно супрессии не активно (препарируемый сценарий)")
	}

	verdict, _ := p.selfMutationGate("/h.txt", selfMutationClose, 99, aliveUnknown)
	if verdict != gateReal {
		t.Fatalf("close: verdict=%v, ожидается real (чужая идентичность)", verdict)
	}
	verdict, _ = p.selfMutationGate("/h.txt", selfMutationClose, 11, aliveUnknown)
	if verdict != gateUndecided {
		t.Fatalf("close: verdict=%v, ожидается undecided (совпадение — окно до запроса)", verdict)
	}
	// В полёте — окно как сейчас, до запроса.
	p.markSelfMutation("/h2.txt", 0, 0)
	if verdict, _ := p.selfMutationGate("/h2.txt", selfMutationClose, 99, aliveUnknown); verdict != gateUndecided {
		t.Fatalf("close: verdict=%v, ожидается undecided (в полёте)", verdict)
	}
}

// TestSelfMutationGate_SingleStandardRequest — Identity Source (tasks 1.3,
// спека «Identity uses the single STANDARD request»): на сигнал close при
// живой завершённой записи — ровно один STANDARD-запрос, ноль обращений к
// backend; отложенное решение гейта: identity совпала — подавить,
// сентинел «не плейсхолдер» и чужая identity — real.
func TestSelfMutationGate_SingleStandardRequest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity uint64 // identity STANDARD-ответа (0 — без хвоста)
		notPh    bool   // сентинел «не плейсхолдер»
		wantTask bool   // true — real (правка пользователя), false — подавлено
	}{
		{"identity-match-suppressed", 11, false, false},
		{"sentinel-plain-real", 0, true, true},
		{"foreign-identity-real", 55, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, _, _, _ := newIngestTestProvider(t)
			clock := newFakeClock(time.Unix(0, 0))
			p.clock = clock
			local := filepath.Join(p.root, "s.txt")
			if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			store.mu.Lock()
			if tc.notPh {
				// Модель фильтра: CfGetPlaceholderInfo отвечает
				// ERROR_NOT_A_CLOUD_FILE (определённый ответ «не плейсхолдер»).
				store.standardErr = &cfapi.HRESULTError{Call: "CfGetPlaceholderInfo", Code: errNotAPlaceholderHRESULT}
			} else {
				store.standard[local] = fakeStdInfoWithIdentity(tc.identity)
			}
			store.mu.Unlock()
			// Завершённая запись replace-after-upload: размещён объект с
			// идентичностью 11 (placedID), окно активно.
			p.markSelfMutation("/s.txt", 0, 1)
			p.settleSelfMutation("/s.txt", true, 11, true)
			p.markSelfEvent("/s.txt")
			backend.mu.Lock()
			before := backend.creates + backend.opens + backend.deletes + backend.rmdirs + backend.mkdirs + backend.renames
			backend.mu.Unlock()

			job := &cfapi.NotifyFileCloseCompletionJob{Path: local} // watcher: FileID=0
			_, ok := p.classifyNotifyClose(context.Background(), job, true)

			if ok != tc.wantTask {
				t.Fatalf("задача = %v, ожидается %v (real — правка пользователя)", ok, tc.wantTask)
			}
			if n := store.standardCalls; n != 1 {
				t.Fatalf("STANDARD-запросов = %d, ожидается ровно 1", n)
			}
			backend.mu.Lock()
			after := backend.creates + backend.opens + backend.deletes + backend.rmdirs + backend.mkdirs + backend.renames
			backend.mu.Unlock()
			if after != before {
				t.Errorf("обращений к backend = %d, ожидается 0", after-before)
			}
		})
	}
}

// TestUserDeleteOfPlacedObjectWithinWindowPropagates — R1 (change
// fix-cfapi-self-event-identity 3.5, спека «Real deletion of placed object
// inside window is processed»): replace-after-upload разместил объект
// (реальная финализация runIngest: remove+recreate), окно активно,
// пользователь удаляет файл в окне — NOTIFY_DELETE доходит до backend
// (deletes=1), индекс почищен (раньше окно глотало сигнал, удаление
// доезжало только через reconciliation-walk ≤24 ч — зомби-гонка 11.12).
func TestUserDeleteOfPlacedObjectWithinWindowPropagates(t *testing.T) {
	p, backend, _, fstore, idx, _, _ := notifyJournalTestProvider(t)
	clock := newFakeClock(time.Unix(0, 0))
	p.clock = clock

	const name = "u1.txt"
	gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
	placedIno, ok := idx.LookupPath("/" + name)
	if !ok {
		t.Fatal("запись индекса потеряна после replace-after-upload")
	}
	rec, ok := p.selfMutationRecordOf("/" + name)
	if !ok || !rec.settled || !rec.placed || rec.placedID != placedIno {
		t.Fatalf("запись реестра = (%+v, %v), ожидается завершённая placed с placedID=%d", rec, ok, placedIno)
	}
	// Окно активно (заряжено финализацией) — сигнал приходит В окне.
	if suppressed, _ := p.selfEventSuppressed("/" + name); !suppressed {
		t.Fatal("окна супрессии нет после replace-after-upload (препарируемый сценарий)")
	}

	// Пользователь удаляет размещённый объект в окне; фильтр доставляет
	// NOTIFY_DELETE с FileID размещённого.
	if err := os.Remove(filepath.Join(p.root, name)); err != nil {
		t.Fatalf("rm: %v", err)
	}
	p.notifyDeletePath(filepath.Join(p.root, name), placedIno, false, testConn, testTransfer, testRequest)

	if backend.deletes != 1 {
		t.Fatalf("deletes = %d, ожидается 1 (настоящее удаление доезжает в окне)", backend.deletes)
	}
	if _, ok := idx.Path(placedIno); ok {
		t.Error("индекс не почищен удалением пользователя")
	}
}

// --- CLOSE_COMPLETION с флагом Deleted (change cfapi-close-completion-
// --- deleted): ветка ingestRouter до классификации.

// closeDeletedJob — задание CLOSE_COMPLETION с флагом Deleted для имени
// внутри sync root (те же поля, что строит thunk
// notifyFileCloseCompletionCallback; FileID — как в задании).
func closeDeletedJob(p *Provider, name string, fileID uint64) *cfapi.NotifyFileCloseCompletionJob {
	return &cfapi.NotifyFileCloseCompletionJob{
		ConnectionKey: testConn,
		TransferKey:   testTransfer,
		RequestKey:    testRequest,
		Flags:         cfapi.CallbackCloseCompletionFlagDeleted,
		Path:          filepath.Join(p.root, name),
		FileID:        fileID,
	}
}

// TestCloseDeletedRoutingMatrix — задача 1.1: матрица роутинга Deleted ×
// {запись известна (индекс), неизвестна} × {файл отсутствует, существует,
// ошибка stat вне класса not-exist}. Известная запись с отсутствующим
// файлом — удаление ядром (backend чистится, индекс снят); живой файл —
// обычная классификация (задание выгрузки, спека «Флаг Deleted при живом
// файле»); ошибка stat — ни выгрузки, ни удаления; неизвестная запись —
// ничего и НИКОГДА не «plain → upload» (журнал без OpUpload).
func TestCloseDeletedRoutingMatrix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		known    bool
		mode     string // missing | exists | staterror
		wantTask bool   // true — колбэк уходит в обычную классификацию
		wantDel  int    // вызовов backend Delete
	}{
		{"known-missing", true, "missing", false, 1},
		{"known-exists", true, "exists", true, 0},
		{"known-staterror", true, "staterror", false, 0},
		{"unknown-missing", false, "missing", false, 0},
		{"unknown-exists", false, "exists", true, 0},
		{"unknown-staterror", false, "staterror", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
			const ino = uint64(42)
			name := "f.txt"
			if tc.known {
				if err := idx.Put(ino, "/f.txt"); err != nil {
					t.Fatalf("idx.Put: %v", err)
				}
			}
			switch tc.mode {
			case "exists":
				if err := os.WriteFile(filepath.Join(p.root, name), []byte("alive"), 0o644); err != nil {
					t.Fatalf("write local: %v", err)
				}
			case "staterror":
				// Недопустимое в Windows имя: os.Stat отвечает
				// ERROR_INVALID_NAME (123) — вне класса not-exist и
				// delete-pending (файл на диске создать нельзя).
				name = "bad<name.txt"
			}
			job := closeDeletedJob(p, name, ino)

			if proceed := p.handleCloseCompletionDeleted(job); proceed != tc.wantTask {
				t.Fatalf("ветка вернула «обычная классификация» = %v, ожидается %v", proceed, tc.wantTask)
			}
			if backend.deletes != tc.wantDel {
				t.Errorf("backend deletes = %d, ожидается %d", backend.deletes, tc.wantDel)
			}
			if n := len(j.Ops()); n != 0 {
				t.Errorf("журнал = %+v, ожидается пусто (выгрузки в полёте нет)", j.Ops())
			}
			if p.journal.HasPending(OpUpload, "/"+name) {
				t.Error("журнал получил OpUpload (зомби-задание «plain → upload»)")
			}
			if tc.wantTask {
				// Обычная классификация того же задания ставит выгрузку
				// (зеркало TestIngestClassifyCloseRouting: plain-файл).
				task, ok := p.classifyNotifyClose(context.Background(), job, false)
				if !ok || task.fsPath != "/"+name {
					t.Errorf("классификация живого файла не поставила выгрузку: ok=%v task=%+v", ok, task)
				}
			} else if tc.known && tc.mode == "missing" {
				if _, ok := idx.Path(ino); ok {
					t.Error("индекс не почищен ядром удаления")
				}
			}
		})
	}
}

// TestCloseDeletedUploadInFlight — задача 1.2: CLOSE_COMPLETION Deleted при
// активной выгрузке (ручка зарегистрирована, как в runIngest; файл уже
// отсутствует — rm пользователя при повторе занятости/перед открытием) —
// отмена выгрузки и OpDelete в журнале (форма «по inode»: ino=0 — записи в
// индексе нет), без SetInSync и пересоздания; повторные сигналы (REMOVED и
// повторный колбэк) идемпотентны — OpUpload не появляется, OpDelete не
// дублируется.
func TestCloseDeletedUploadInFlight(t *testing.T) {
	p, backend, store, _, _, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "inflight.txt")
	h := &uploadHandle{}
	p.trackUpload("/inflight.txt", h)

	if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "inflight.txt", 0)); proceed {
		t.Fatal("ветка Deleted вернула обычную классификацию для отсутствующего файла")
	}
	if !h.cancel.Load() {
		t.Error("флаг отмены активной выгрузки не выставлен")
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/inflight.txt" {
		t.Fatalf("журнал = %+v, ожидается ровно delete /inflight.txt", ops)
	}
	if ops[0].Ino != 0 {
		t.Errorf("op.Ino = %d, ожидается 0 (запись не в индексе — индекс не трогается)", ops[0].Ino)
	}
	if backend.creates != 0 || backend.deletes != 0 {
		t.Errorf("backend затронут: creates=%d deletes=%d, ожидается 0/0 (удаление — через журнал)", backend.creates, backend.deletes)
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync при отмене: %d, ожидается 0", n)
	}
	// Идемпотентность: REMOVED после колбэка и повторный колбэк.
	p.handleLocalRemoved(local)
	if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "inflight.txt", 0)); proceed {
		t.Fatal("повторный колбэк вернул обычную классификацию")
	}
	ops = j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/inflight.txt" {
		t.Fatalf("журнал после повторов = %+v, ожидается тот же delete /inflight.txt", ops)
	}
	// Частичная версия в backend (если Create успел) вычищается replay'ем
	// (ENOENT при пустом backend — исполнено, journal_test.go:303).
	if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
		t.Fatalf("executeJournalOp: %v", err)
	}
}

// TestCloseDeletedReplacesPendingUpload — задача 1.2: ожидающая в журнале
// выгрузка (задание снято занятостью/остановкой) заменяется OpDelete;
// REMOVED до и после колбэка OpUpload не оставляет; известная запись несёт
// inode в замене (fix-1.4), replay чистит backend.
func TestCloseDeletedReplacesPendingUpload(t *testing.T) {
	for _, order := range []string{"removed-first", "callback-first"} {
		t.Run(order, func(t *testing.T) {
			p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
			local := filepath.Join(p.root, "busy3.txt")
			if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			if err := j.Add(JournalOp{Type: OpUpload, Path: "/busy3.txt"}); err != nil {
				t.Fatalf("Add: %v", err)
			}
			backend.mu.Lock()
			backend.files["/busy3.txt"] = []byte("confirmed")
			backend.inodes["/busy3.txt"] = 22
			backend.mu.Unlock()
			if err := idx.Put(22, "/busy3.txt"); err != nil {
				t.Fatalf("idx.Put: %v", err)
			}
			// rm пользователя; сигналы в любом порядке (design D5:
			// недетерминизм порядка REMOVED/колбэка — оба пути идемпотентны).
			if err := os.Remove(local); err != nil {
				t.Fatalf("remove local: %v", err)
			}
			if order == "removed-first" {
				p.handleLocalRemoved(local)
			}
			if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "busy3.txt", 22)); proceed {
				t.Fatal("ветка Deleted вернула обычную классификацию")
			}
			if order != "removed-first" {
				p.handleLocalRemoved(local)
			}
			ops := j.Ops()
			if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/busy3.txt" {
				t.Fatalf("журнал = %+v, ожидается ровно delete /busy3.txt", ops)
			}
			if ops[0].Ino != 22 {
				t.Errorf("op.Ino = %d, ожидается 22 (inode из индекса, fix-1.4)", ops[0].Ino)
			}
			if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
				t.Fatalf("executeJournalOp: %v", err)
			}
			if len(backend.content("/busy3.txt")) != 0 {
				t.Error("подтверждённая версия не вычищена replay'ем")
			}
		})
	}
}

// TestCloseDeletedSelfEventSuppressed — паритет с NOTIFY_DELETE (задача
// 1.3): удаление известной записи в окне супрессии собственных событий
// применителя (эхо replace-after-upload) не доходит до backend и не
// журналируется — как в notifyDeletePath.
func TestCloseDeletedSelfEventSuppressed(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	if err := idx.Put(33, "/echo.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	p.markSelfEvent("/echo.txt")

	if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "echo.txt", 33)); proceed {
		t.Fatal("ветка Deleted вернула обычную классификацию")
	}
	if backend.deletes != 0 {
		t.Errorf("backend deletes = %d, ожидается 0 (супрессия эха)", backend.deletes)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (исход успех — журнал не нужен)", j.Ops())
	}
	if _, ok := idx.Path(33); !ok {
		t.Error("индекс потерял запись (супрессия должна выйти до propagateDelete)")
	}
}

// TestCloseDeletedReadOnly — паритет read-only (зеркало
// TestIngestReadOnlyIgnoresClose и гейта notifyDeletePath): ветка ничего не
// делает — ни отмены выгрузки, ни удаления, ни журнала.
func TestCloseDeletedReadOnly(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	p.readOnly = true
	if err := idx.Put(44, "/ro.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	h := &uploadHandle{}
	p.trackUpload("/ro.txt", h)

	if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "ro.txt", 44)); proceed {
		t.Fatal("read-only вернул обычную классификацию")
	}
	if h.cancel.Load() {
		t.Error("read-only отменил активную выгрузку (гейт должен выйти раньше)")
	}
	if backend.deletes != 0 || backend.creates != 0 {
		t.Errorf("backend затронут: deletes=%d creates=%d, ожидается 0/0", backend.deletes, backend.creates)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
}

// TestCloseDeletedOffline — паритет offline (зеркало
// TestNotifyDeleteOfflineAcksError): ibackend недоступен — известная запись
// не удаляется (ядро выходит по гейту этапа 1), журнал пуст (у close-ветки
// ACK-отказа нет; повтор — reconcile/следующий сигнал после восстановления).
func TestCloseDeletedOffline(t *testing.T) {
	p, _, _, _, idx, j, _ := notifyJournalTestProvider(t)
	p.ibackend = nil // hub недоступен
	if err := idx.Put(45, "/off.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "off.txt", 45)); proceed {
		t.Fatal("ветка Deleted вернула обычную классификацию")
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (как в notifyDeletePath offline)", j.Ops())
	}
	if _, ok := idx.Path(45); !ok {
		t.Error("индекс потерял запись (гейт offline должен выйти до propagateDelete)")
	}
}

// TestCloseDeletedRouterFlagsZeroSkipsBranch — задача 1.4: watcher собирает
// job вручную с нулевым Flags/FileID (watcher.go) — ветка Deleted не
// задействуется: существующая классификация (:906) и отмена выгрузки
// (:1383) работают без правок. Роутер прогоняется с реальным диспетчером и
// коалисером: Flags=0 по живому файлу ставит выгрузку, флаг Deleted на
// известном отсутствующем пути удаляет ядром и в коалисер ничего не ставит.
func TestCloseDeletedRouterFlagsZeroSkipsBranch(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "wplain.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(7, "/wknown.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())
	clock := newFakeClock(time.Unix(0, 0))
	db := newIngestDebouncer(2*time.Second, clock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	routerDone := make(chan struct{})
	dbDone := make(chan struct{})
	go func() {
		defer close(routerDone)
		p.ingestRouter(ctx, db, d, stop)
	}()
	go func() {
		defer close(dbDone)
		db.run(ctx, stop)
	}()
	defer func() {
		close(stop)
		<-routerDone
		<-dbDone
	}()

	// Watcher-style job (Flags=0, как watcher.go): классификация — выгрузка.
	_ = d.OnNotifyFileCloseCompletion(&cfapi.NotifyFileCloseCompletionJob{Path: local})
	// Callback-путь с флагом Deleted на известном отсутствующем пути — ветка.
	_ = d.OnNotifyFileCloseCompletion(closeDeletedJob(p, "wknown.txt", 7))

	// Ветка отработала (индекс чистится ядром) и НЕ ставила заданий.
	waitFor(t, func() bool {
		_, ok := idx.Path(7)
		return !ok
	})
	waitFor(t, func() bool { return db.Received() == 1 }) // только Flags=0
	select {
	case task := <-db.out:
		t.Errorf("ветка Deleted поставила задание в коалисер: %+v", task)
	default:
	}
	if backend.deletes != 1 {
		t.Errorf("backend deletes = %d, ожидается 1 (ветка Deleted удалила известную запись)", backend.deletes)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (исполнено сразу)", j.Ops())
	}

	// Flags=0 вышел из коалисера обычным порядком (классификация не сломана).
	clock.advance(2 * time.Second)
	waitFor(t, func() bool { return db.FiredConsumed() == 1 })
	select {
	case task := <-db.out:
		if task.fsPath != "/wplain.txt" {
			t.Errorf("задание из коалисера = %+v, ожидается /wplain.txt", task)
		}
	default:
		t.Error("Flags=0 не поставил задание выгрузки (классификация сломана)")
	}
}

// TestCloseDeletedStatDeletePendingProbe — задача 1.5 (Windows-probe):
// что отвечает os.Stat файлу в окне delete-pending (чужой хендл держится с
// FILE_SHARE_DELETE, имя уже удалено пользователем). Результат на стенде
// (Windows 10.0.26300, os.Stat через GetFileAttributesEx): ERROR_FILE_NOT_FOUND
// — класс not-exist, гейт «not-exist, включая delete-pending» (design D2 шаг
// 3) срабатывает без специального случая, а гипотеза B design D5 («файл
// жив» до исчезновения имени) не подтверждается — FileID-сверка не нужна.
// ERROR_DELETE_PENDING (303) через os.Stat не воспроизводится; проверка 303
// в handleCloseCompletionDeleted остаётся страховкой для CreateFile-путей
// и других сборок Windows.
func TestCloseDeletedStatDeletePendingProbe(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "pending.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(local), windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove открытого файла (FILE_SHARE_DELETE): %v", err)
	}
	_, statErr := os.Stat(local)
	switch {
	case statErr == nil:
		// Гипотеза B design D5: ветка считает файл живым — зафиксировать
		// и вернуться к FileID-сверке (design D5).
		t.Fatal("os.Stat delete-pending файла ответил успех — гейт ветки не сработает (см. design D5)")
	case os.IsNotExist(statErr):
		// Наблюдаемое на стенде: имя уже не видно — гейт работает напрямую.
		t.Logf("os.Stat delete-pending = not-exist (%v) — гейт работает без специального случая", statErr)
	default:
		// Прочий класс (например 303): гейт «включая delete-pending»
		// покрывает через errors.Is(ERROR_DELETE_PENDING) в ветке.
		t.Logf("os.Stat delete-pending = %v (не not-exist) — гейт опирается на проверку ERROR_DELETE_PENDING", statErr)
	}
}

// TestNotifyRenameFalseENOENTKeepsEntry — fix-1.8: ENOENT при rename при
// существующей цели — гонка (переименование уже исполнено другим источником);
// валидная запись не сносится, индекс переносится на новый путь.
func TestNotifyRenameFalseENOENTKeepsEntry(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	// «Переименование уже исполнено» другим источником: старой записи нет,
	// новая есть с тем же inode, backend rename отвечает ENOENT.
	backend.mu.Lock()
	backend.files["/done.txt"] = []byte("x")
	backend.inodes["/done.txt"] = 12
	backend.renameErr = syscall.ENOENT
	backend.mu.Unlock()
	if err := idx.Put(12, "/src.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	p.notifyRenamePaths(context.Background(), filepath.Join(p.root, "src.txt"), filepath.Join(p.root, "done.txt"), 12, false, testConn, testTransfer, testRequest)

	if got, ok := idx.Path(12); !ok || got != "/done.txt" {
		t.Fatalf("idx.Path(12) = (%q, %v), ожидается /done.txt (запись сохранена)", got, ok)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (исполнено)", j.Ops())
	}
}

// TestClassifyStateQueryTimeoutKeepsRouterAlive — U19 (живая трассировка
// 27.11): STANDARD-запрос по записи в pending-delete блокируется в
// CreateFile навсегда и без потолка убивал горутину-роутер (все уведомления
// и выгрузка стояли). Классификация с блокированным STANDARD по таймауту
// возвращает plain → to-upload, РОУТЕР ПРОДОЛЖАЕТ: следующий job
// обрабатывается (второй файл выходит из коалисера).
func TestClassifyStateQueryTimeoutKeepsRouterAlive(t *testing.T) {
	p, _, store, _, _, _ := newIngestTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	stuck := filepath.Join(p.root, "stuck.txt")
	if err := os.WriteFile(stuck, []byte("x"), 0o644); err != nil {
		t.Fatalf("write stuck: %v", err)
	}
	next := filepath.Join(p.root, "next.txt")
	if err := os.WriteFile(next, []byte("y"), 0o644); err != nil {
		t.Fatalf("write next: %v", err)
	}
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = stuck // блокируется ТОЛЬКО pending-delete путь
	store.mu.Unlock()
	defer close(gate) // освободить горутину запроса (леак прототипа — по возврату из syscall)

	// Роутер + коалисер: два close-уведомления, оба должны дойти до out.
	d := cfapi.NewDispatcher(cfapi.DefaultQueueOptions())
	db := newIngestDebouncer(5*time.Millisecond, wallClock{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	routerDone := make(chan struct{})
	go func() {
		defer close(routerDone)
		p.ingestRouter(ctx, db, d, stop)
	}()
	dbDone := make(chan struct{})
	go func() {
		defer close(dbDone)
		db.run(ctx, stop)
	}()
	defer func() {
		close(stop)
		<-routerDone
		<-dbDone
	}()

	if err := d.OnNotifyFileCloseCompletion(&cfapi.NotifyFileCloseCompletionJob{Path: stuck}); err != nil {
		t.Fatalf("enqueue stuck: %v", err)
	}
	// Первый job: STANDARD блокирован → таймаут 50мс → plain → to-upload.
	task := recvTask(t, db.out)
	if task.fsPath != "/stuck.txt" {
		t.Fatalf("задание = %+v, ожидается /stuck.txt (таймаут → plain → upload)", task)
	}
	// РОУТЕР ЖИВ: следующий job (обычный plain-файл) обрабатывается.
	if err := d.OnNotifyFileCloseCompletion(&cfapi.NotifyFileCloseCompletionJob{Path: next}); err != nil {
		t.Fatalf("enqueue next: %v", err)
	}
	task = recvTask(t, db.out)
	if task.fsPath != "/next.txt" {
		t.Fatalf("второе задание = %+v, ожидается /next.txt (роутер не должен быть мёртв)", task)
	}
}

// --- change cfapi-ingest-sync-guard: гвардия финализации (design B-(i)) ---
// --- и таймаут state-query как явный «unknown» (design B-(ii)).          ---

// TestFinalizeGuardOutcomes — задача 1.1, прямая матрица исходов гвардии
// финализации на finalizeIngest (design B-(i)): не изменился / заменён другим
// файлом (тот же размер и mtime — различает только identity) / исчез, в обеих
// ветках финализации (SetInSync и replace-after-upload). Клетка «не изменён»
// на полном пути runIngest покрыта TestIngestModifiedPlaceholder /
// TestIngestNewFileRecreatedAsPlaceholder, «изменён» — flushGate-инжекциями
// ниже (TestFinalizeGuardChangedDuringUpload /
// TestFinalizeGuardChangedPlaceholderKeepsDirty).
func TestFinalizeGuardOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          string // unchanged | replaced | vanished
		isPlaceholder bool   // true — ветка SetInSync, false — replace-after-upload
		wantInSync    int    // вызовов SetInSync
		wantConverts  int    // конверсий recreate (U18-α)
	}{
		{"unchanged-placeholder", "unchanged", true, 1, 0},
		{"replaced-placeholder", "replaced", true, 0, 0},
		{"vanished-placeholder", "vanished", true, 0, 0},
		{"replaced-newfile", "replaced", false, 0, 0},
		{"vanished-newfile", "vanished", false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, fstore, idx, j, _ := notifyJournalTestProvider(t)
			local := filepath.Join(p.root, "guard.txt")
			data := patternBytes(100)
			if err := os.WriteFile(local, data, 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			// Снимок — Stat ОТКРЫТОГО хендла (как в runIngest): os.SameFile
			// надёжен только для пары «handle-stat против path-stat» —
			// os.Stat по пути identity не несёт (ленивая загрузка) и при
			// SameFile перечитывает ТЕКУЩЕЕ содержимое пути, поэтому парой
			// path-stat'ов замену файла не детектировать (Go
			// os/stat_windows.go, GetFileAttributesEx-ветка + loadFileId).
			src, err := os.Open(local)
			if err != nil {
				t.Fatalf("open local: %v", err)
			}
			snap, err := src.Stat()
			_ = src.Close()
			if err != nil {
				t.Fatalf("stat local: %v", err)
			}
			const ino = uint64(123)
			backend.mu.Lock()
			backend.files["/guard.txt"] = data
			backend.inodes["/guard.txt"] = ino
			backend.mu.Unlock()
			switch tc.mode {
			case "unchanged":
				// Файл на месте — состояние конца чтения не менялось.
			case "replaced":
				// Замена файлом с ТЕМ ЖЕ размером и mtime — исход обязан
				// различить только identity. Преемник создаётся РЯДОМ и
				// переносится rename'ом: его MFT-запись существовала
				// одновременно с исходной, fileID гарантированно другой
				// (remove+create не детерминировано — NTFS может отдать
				// новому файлу освободившуюся запись).
				repl := local + ".repl"
				if err := os.WriteFile(repl, data, 0o644); err != nil {
					t.Fatalf("write replacement: %v", err)
				}
				if err := os.Chtimes(repl, snap.ModTime(), snap.ModTime()); err != nil {
					t.Fatalf("chtimes: %v", err)
				}
				if err := os.Remove(local); err != nil {
					t.Fatalf("remove: %v", err)
				}
				if err := os.Rename(repl, local); err != nil {
					t.Fatalf("rename: %v", err)
				}
			case "vanished":
				if err := os.Remove(local); err != nil {
					t.Fatalf("remove: %v", err)
				}
			}
			p.finalizeIngest(context.Background(), ingestTask{fsPath: "/guard.txt", local: local, key: "/guard.txt"}, tc.isPlaceholder, ino, int64(len(data)), snap.ModTime(), snap)

			if n := len(store.setSyncs); n != tc.wantInSync {
				t.Errorf("SetInSync = %d, ожидается %d", n, tc.wantInSync)
			}
			if n := len(fstore.convertCalls()); n != tc.wantConverts {
				t.Errorf("конверсий recreate = %d, ожидается %d", n, tc.wantConverts)
			}
			ops := j.Ops()
			switch tc.mode {
			case "vanished":
				// Исчез: удаление подтверждённой версии ожидает в журнале
				// формой «по inode» (спека «Файл удалён во время выгрузки»);
				// replay чистит backend, ENOENT — исполнено.
				if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/guard.txt" || ops[0].Ino != ino {
					t.Fatalf("журнал = %+v, ожидается ровно delete /guard.txt (ino=%d)", ops, ino)
				}
				if err := p.executeJournalOp(context.Background(), ops[0]); err != nil {
					t.Fatalf("executeJournalOp: %v", err)
				}
				if len(backend.content("/guard.txt")) != 0 {
					t.Error("подтверждённая версия не вычищена replay'ем")
				}
			default:
				if n := len(ops); n != 0 {
					t.Errorf("журнал = %+v, ожидается пусто (исход %s не журналируется)", ops, tc.mode)
				}
			}
			if tc.mode == "unchanged" && tc.isPlaceholder {
				if got, ok := idx.Path(ino); !ok || got != "/guard.txt" {
					t.Errorf("idx.Path(%d) = (%q, %v), ожидается /guard.txt (финализация как раньше)", ino, got, ok)
				}
			}
		})
	}
}

// TestFinalizeGuardChangedDuringUpload — задача 1.1, клетка «изменён при
// выгрузке» на полном пути runIngest: os.Open читает с FILE_SHARE_WRITE,
// поэтому правка инжектируется между снимком конца чтения и финализацией —
// Flush блокируется backend-гейтом (снимок снят до Truncate/Flush, факт
// Truncate в журнале backend синхронизирует тест), файл мутируется, Flush
// отпускается. Гвардия: ни замены локального файла, ни записи в индекс и
// журнал; выгрузка №2 по следующему close правки доносит новый контент и
// доводит запись до плейсхолдера in-sync (конечный автомат).
func TestFinalizeGuardChangedDuringUpload(t *testing.T) {
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "changed.txt")
	data := patternBytes(100)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	task := ingestTask{fsPath: "/changed.txt", local: local, key: "/changed.txt"}

	gate := make(chan struct{})
	backend.mu.Lock()
	backend.flushGate = gate
	backend.mu.Unlock()
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.runIngest(context.Background(), task)
	}()
	waitFor(t, func() bool {
		for _, op := range log.snapshot() {
			if op == fmt.Sprintf("truncate:/changed.txt:%d", len(data)) {
				return true
			}
		}
		return false
	})
	edited := []byte("user edit")
	if err := os.WriteFile(local, edited, 0o644); err != nil {
		t.Fatalf("edit local: %v", err)
	}
	close(gate) // Flush завершается — финализация попадает в гвардию
	if err := <-errCh; err != nil {
		t.Fatalf("runIngest #1: %v", err)
	}
	if got := backend.content("/changed.txt"); !bytes.Equal(got, data) {
		t.Fatalf("содержимое backend = %d байт, ожидается исходная версия (%d)", len(got), len(data))
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync при изменённом файле: %d, ожидается 0", n)
	}
	if n := len(fstore.convertCalls()); n != 0 {
		t.Errorf("замена выполнена при изменённом файле: %d конверсий", n)
	}
	if _, ok := idx.Path(backend.inodeOf("/changed.txt")); ok {
		t.Error("индекс получил запись при изменённом файле")
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, edited) {
		t.Errorf("локальная правка не сохранена: %v", err)
	}

	// Выгрузка №2 (конечный автомат): следующее закрытие правки — новый
	// контент в backend, запись доведена до плейсхолдера in-sync.
	backend.mu.Lock()
	backend.flushGate = nil
	backend.mu.Unlock()
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest #2: %v", err)
	}
	if got := backend.content("/changed.txt"); !bytes.Equal(got, edited) {
		t.Errorf("правка не донесена при выгрузке №2: %d байт", len(backend.content("/changed.txt")))
	}
	converts := fstore.convertCalls()
	if len(converts) != 1 || converts[0].flags != cfapi.ConvertFlagMarkInSync|cfapi.ConvertFlagDehydrate {
		t.Errorf("конверсии = %+v, ожидается одна MARK_IN_SYNC|DEHYDRATE (in sync)", converts)
	}
}

// TestFinalizeGuardChangedPlaceholderKeepsDirty — клетка «изменён» для
// изменённого плейсхолдера (ветка SetInSync): in-sync не ставится (спека
// «Файл изменён во время выгрузки»), локальная правка сохраняется; выгрузка
// №2 подтверждает новый контент и ставит in sync.
func TestFinalizeGuardChangedPlaceholderKeepsDirty(t *testing.T) {
	p, backend, store, _, _, log := newIngestTestProvider(t)
	local := filepath.Join(p.root, "doc2.txt")
	data := patternBytes(80)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateNotInSync) // изменённый плейсхолдер
	task := ingestTask{fsPath: "/doc2.txt", local: local, key: "/doc2.txt"}

	gate := make(chan struct{})
	backend.mu.Lock()
	backend.flushGate = gate
	backend.mu.Unlock()
	errCh := make(chan error, 1)
	go func() {
		errCh <- p.runIngest(context.Background(), task)
	}()
	waitFor(t, func() bool {
		for _, op := range log.snapshot() {
			if op == fmt.Sprintf("truncate:/doc2.txt:%d", len(data)) {
				return true
			}
		}
		return false
	})
	edited := []byte("second edit")
	if err := os.WriteFile(local, edited, 0o644); err != nil {
		t.Fatalf("edit local: %v", err)
	}
	close(gate)
	if err := <-errCh; err != nil {
		t.Fatalf("runIngest #1: %v", err)
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync при изменённом файле: %d, ожидается 0 (гвардия)", n)
	}
	if st := store.stateOf(local); st&cfapi.PlaceholderStateInSync != 0 {
		t.Errorf("состояние записи in-sync (0x%x), ожидается вне in-sync", st)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, edited) {
		t.Errorf("локальная правка не сохранена: %v", err)
	}

	// Выгрузка №2: следующий close правки — новый контент, in sync.
	backend.mu.Lock()
	backend.flushGate = nil
	backend.mu.Unlock()
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest #2: %v", err)
	}
	if got := backend.content("/doc2.txt"); !bytes.Equal(got, edited) {
		t.Errorf("правка не донесена при выгрузке №2: %d байт", len(backend.content("/doc2.txt")))
	}
	if n := len(store.setSyncs); n != 1 || store.setSyncs[0] != local {
		t.Errorf("SetInSync = %v, ожидается [%s] (in sync после выгрузки №2)", store.setSyncs, local)
	}
}

// TestClassifyTimeoutKnownSkipsUpload — design B-(ii): таймаут STANDARD-
// запроса в роутере для ИЗВЕСТНОЙ записи — ни задачи, ни выгрузки (живой
// таймлайн 11.12: hydrated in-sync плейсхолдер классифицировался «plain →
// upload» и пере-выгружался). Синхронного retry нет — роутер возвращается
// сразу (TestClassifyStateQueryTimeoutKeepsRouterAlive).
func TestClassifyTimeoutKnownSkipsUpload(t *testing.T) {
	p, backend, store, _, idx, _ := newIngestTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	local := filepath.Join(p.root, "known-t.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(7, "/known-t.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateInSync) // hydrated in-sync — как в таймлайне 11.12
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = local
	store.mu.Unlock()
	defer close(gate)

	if task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false); ok {
		t.Fatalf("таймаут известной записи создал задание %+v", task)
	}
	if backend.creates != 0 {
		t.Errorf("backend затронут: creates=%d, ожидается 0", backend.creates)
	}
}

// TestClassifyTimeoutUnknownFallsBackToPlain — design B-(ii): таймаут для
// НЕИЗВЕСТНОЙ записи — прежний фолбэк plain → upload + Warn (массовая
// выгрузка новых файлов при congestion фильтра не голодает); классификация
// backend не трогает.
func TestClassifyTimeoutUnknownFallsBackToPlain(t *testing.T) {
	p, backend, store, _, _, _ := newIngestTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	local := filepath.Join(p.root, "unknown-t.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = local
	store.mu.Unlock()
	defer close(gate)

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false)
	if !ok || task.fsPath != "/unknown-t.txt" {
		t.Fatalf("таймаут неизвестной записи не поставил plain-файл в очередь: ok=%v task=%+v", ok, task)
	}
	if backend.creates != 0 {
		t.Errorf("классификация не должна трогать backend: creates=%d", backend.creates)
	}
}

// TestRunIngestTimeoutKnownDropsTask — design B-(ii), вторая точка
// (повторная классификация воркера): таймаут для известной записи — задание
// снимается БЕЗ записи в backend (спека «Таймаут при повторной
// классификации воркера»); повтор — следующий close правки.
func TestRunIngestTimeoutKnownDropsTask(t *testing.T) {
	p, _, store, _, idx, log := newIngestTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	local := filepath.Join(p.root, "worker-k.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(9, "/worker-k.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateInSync)
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = local
	store.mu.Unlock()
	defer close(gate)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/worker-k.txt", local: local, key: "/worker-k.txt"}); err != nil {
		t.Fatalf("runIngest: %v (задание должно сниматься без ошибки)", err)
	}
	if n := len(log.snapshot()); n != 0 {
		t.Errorf("операций backend = %d, ожидается 0: %v", n, log.snapshot())
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync: %d, ожидается 0", n)
	}
}

// TestRunIngestTimeoutUnknownUploadsAsNewFile — design B-(ii): таймаут в
// воркере для неизвестной записи — прежний фолбэк «uploading as new file»
// + Warn (definitive-ветка не затронута).
func TestRunIngestTimeoutUnknownUploadsAsNewFile(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	local := filepath.Join(p.root, "worker-u.txt")
	data := []byte("brand new")
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	gate := make(chan struct{})
	store.mu.Lock()
	store.standardGate = gate
	store.standardGatePath = local
	store.mu.Unlock()
	defer close(gate)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/worker-u.txt", local: local, key: "/worker-u.txt"}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if got := backend.content("/worker-u.txt"); !bytes.Equal(got, data) {
		t.Errorf("содержимое backend = %q, ожидается %q", got, data)
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (новый файл)", n)
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync = %d, ожидается 0 (plain → replace-after-upload)", n)
	}
}

// TestScenario1212HydratedInSyncNoReupload — задача 1.3, регрессия живого
// таймлайна 11.12 (стенд B3-круга): FETCH-гидрация 32-байтного известного
// in-sync плейсхолдера, close, ДВА STANDARD-таймаута (роутер + повторная
// классификация воркера) → провайдер НЕ классифицирует свой плейсхолдер как
// plain: ни задания, ни записи в backend, ни DEHYDRATE (пере-выгрузка
// hydrated-записи в таймлайне вела к зависанию чтения >40 c).
func TestScenario1212HydratedInSyncNoReupload(t *testing.T) {
	p, backend, store, _, idx, _, log := notifyJournalTestProvider(t)
	p.stateQueryTimeout = 50 * time.Millisecond
	local := filepath.Join(p.root, "reg.txt")
	if err := os.WriteFile(local, patternBytes(32), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(555, "/reg.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	// Hydrated in-sync плейсхолдер после FETCH-гидрации; STANDARD-запрос
	// блокируется гейтом — оба таймаута таймлайна инжектируются (смотри
	// TestClassifyStateQueryTimeoutKeepsRouterAlive).
	gate := make(chan struct{})
	store.mu.Lock()
	store.standard[local] = &cfapi.CFPlaceholderStandardInfo{InSyncState: cfapi.InSyncStateInSync, OnDiskDataSize: 32}
	store.standardGate = gate
	store.standardGatePath = local
	store.mu.Unlock()
	defer close(gate)

	// Точка 1 — роутер: close с таймаутом → известная запись → задачи нет.
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false); ok {
		t.Fatal("роутер создал задание выгрузки для известной in-sync записи")
	}
	// Точка 2 — воркер: задание, уже стоявшее в коалисере, при таймауте
	// повторной классификации снимается без записи в backend.
	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/reg.txt", local: local, key: "/reg.txt"}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if n := len(log.snapshot()); n != 0 {
		t.Errorf("операций backend = %d, ожидается 0: %v", n, log.snapshot())
	}
	if backend.creates != 0 {
		t.Errorf("попыток Create = %d, ожидается 0", backend.creates)
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync: %d, ожидается 0", n)
	}
	if n := store.dehydrateAckCount(); n != 0 {
		t.Errorf("ACK_DEHYDRATE: %d, ожидается 0 (дегидратации нет)", n)
	}
}

// --- Гейт «не плейсхолдер + известен + неизменён» и исход удаления
// --- (change cfapi-not-a-cloud-file-known-skip, задачи 3–6).

// errNotAPlaceholderHRESULT — HRESULT_FROM_WIN32(ERROR_NOT_A_CLOUD_FILE),
// бит-паттерн 0x80070178 (HRESULT — int32; знаковое представление
// -2147024520 = 0x80070178 - 2^32): тот же код, что errNotAPlaceholderCode
// (pkg/cfapi, identity.go) — предикат cfapi.IsNotAPlaceholder распознаёт
// ошибку STANDARD-запроса с этим кодом как определённый ответ «не
// плейсхолдер».
var errNotAPlaceholderHRESULT = cfapi.HRESULT(-2147024520) // 0x80070178

// failingStatSource — дескриптор с отказом Stat (G8: F.Stat открытого
// дескриптора не читается — гейт обязан вернуть прежний путь plain → upload
// с текстом ошибки; живой дескриптор с отказавшим Stat невоспроизводим —
// openLocalSharedRead его не возвращает, поэтому ядро гейта зовётся прямо).
type failingStatSource struct{ err error }

func (f failingStatSource) Stat() (os.FileInfo, error) { return nil, f.err }

// gateNotACloudFileErr — включить на фейке istore определённый ответ «не
// плейсхолдер» для всех STANDARD-запросов (модель фильтра, снявшего файл с
// виртуализации после выгрузки: CfGetPlaceholderInfo отвечает 0x80070178).
func gateNotACloudFileErr(store *fakeIngestStore) {
	store.mu.Lock()
	store.standardErr = &cfapi.HRESULTError{Call: "CfGetPlaceholderInfo", Code: errNotAPlaceholderHRESULT}
	store.mu.Unlock()
}

// gateRealUploadOnce — РЕАЛЬНАЯ последовательность построения индекса
// (риск 1 design'а: не ручной idx.Put): файл с выровненным по 100 нс mtime →
// runIngest (plain → upload) → finalize (replace-after-upload: convert,
// os.Chtimes) → idx.Put по inode backend. Возвращает запись backend из
// наблюдённого stat локального файла (модель «backend хранит размер/mtime
// версии на момент выгрузки» — та же форма, что uploadedEntry). Выравнивание
// mtime обязательно: разрешение NTFS/FILETIME — 100 нс, recreate
// (os.Chtimes в createEntry) округляет, и несовпадение наносекунд было бы
// ложным «changed» без вины гейта.
func gateRealUploadOnce(t *testing.T, p *Provider, backend *fakeIngestBackend, fstore *fakeStore, idx *Index, name string, data []byte) BackendEntry {
	t.Helper()
	local := filepath.Join(p.root, name)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mt := time.Unix(1700000000, 500000000)
	if err := os.Chtimes(local, mt, mt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	fi, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat local: %v", err)
	}
	fsPath := "/" + name
	if err := p.runIngest(context.Background(), ingestTask{fsPath: fsPath, local: local, key: strings.ToLower(fsPath)}); err != nil {
		t.Fatalf("выгрузка №1: %v", err)
	}
	if backend.creates != 1 {
		t.Fatalf("creates = %d, ожидается 1 (выгрузка №1)", backend.creates)
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Fatalf("конверсий = %d, ожидается 1 (replace-after-upload №1)", n)
	}
	if _, known := idx.LookupPath(fsPath); !known {
		t.Fatal("индекс не построен реальной последовательностью (upload → finalize → idx.Put)")
	}
	return BackendEntry{
		Name:      name,
		Inode:     777, // инод логируется, условием не является — намеренно чужой
		Size:      fi.Size(),
		MtimeSec:  fi.ModTime().Unix(),
		MtimeNsec: uint32(fi.ModTime().Nanosecond()),
		IsDir:     false,
	}
}

// gatePrimeLister — положить запись в листер backend (стенд backend.Stat
// гейта: полный BackendEntry листер отдаёт только листингом каталога).
func gatePrimeLister(lister *fakeBackend, dir string, entry BackendEntry) {
	lister.mu.Lock()
	lister.dirs[dir] = []BackendEntry{entry}
	lister.mu.Unlock()
}

// TestRunIngestNotACloudFileKnownSkipsByPath — G1 (skip при known по пути):
// ответ «не плейсхолдер» для известной записи при совпадении размера и
// mtime с записью backend — skip: ни выгрузки, ни createEntry, ни записи в
// индекс (индекс строен реальной последовательностью, см. gateRealUploadOnce),
// маркер `-> skip (no upload)` в логе. Инод backend намеренно чужой (777) —
// инод логируется, условием не является (design п. 3).
func TestRunIngestNotACloudFileKnownSkipsByPath(t *testing.T) {
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "g1.txt"
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
	gatePrimeLister(lister, "/", entry)
	inoBefore, ok := idx.LookupPath("/" + name)
	if !ok {
		t.Fatal("запись индекса потеряна до гейта")
	}
	opsBaseline, createsBaseline := len(log.snapshot()), backend.creates
	gateNotACloudFileErr(store)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: filepath.Join(p.root, name), key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v (skip завершает задачу без ошибки)", err)
	}
	if n := len(log.snapshot()) - opsBaseline; n != 0 {
		t.Errorf("счётчик выгрузок (операций backend) = %d, ожидается 0: %v", n, log.snapshot()[opsBaseline:])
	}
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (запись backend не создаётся)", backend.creates, createsBaseline)
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (плейсхолдер не создаётся)", n)
	}
	if n := len(store.setSyncs); n != 0 {
		t.Errorf("SetInSync = %d, ожидается 0 (финализации нет)", n)
	}
	inoAfter, known := idx.LookupPath("/" + name)
	if !known || inoAfter != inoBefore {
		t.Errorf("индекс изменён гейтом: (ino=%d known=%v), ожидается неизменным (ino=%d)", inoAfter, known, inoBefore)
	}
	if n := hook.count("-> skip (no upload)"); n != 1 {
		t.Errorf("маркер skip в логе %d раз, ожидается 1", n)
	}
	if n := hook.count("-> upload (plain"); n != 0 {
		t.Errorf("маркер upload гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestNotACloudFileKnownSkipsByInode — G2 (skip при known по
// иноде): тот же skip при ПОЛНОЙ согласованности идентификаторов — инод
// записи backend равен иноду индекса (known тем же LookupPath: FileID до
// задачи воркера не доносится). Сверка — по размеру/mtime; инод — только в
// строке гейта (backend_ino против FileID задачи).
func TestRunIngestNotACloudFileKnownSkipsByInode(t *testing.T) {
	p, backend, store, fstore, idx, log := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "g2.txt"
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
	ino, known := idx.LookupPath("/" + name)
	if !known {
		t.Fatal("запись индекса потеряна до гейта")
	}
	entry.Inode = ino // полная согласованность: инод backend == инод индекса
	gatePrimeLister(lister, "/", entry)
	opsBaseline := len(log.snapshot())
	gateNotACloudFileErr(store)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: filepath.Join(p.root, name), key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if n := len(log.snapshot()) - opsBaseline; n != 0 {
		t.Errorf("операций backend = %d, ожидается 0: %v", n, log.snapshot()[opsBaseline:])
	}
	if n := hook.count("-> skip (no upload)"); n != 1 {
		t.Errorf("маркер skip в логе %d раз, ожидается 1", n)
	}
	if n := hook.count(fmt.Sprintf("backend_ino=%d", ino)); n != 1 {
		t.Errorf("строки гейта с backend_ino=%d нет (инод не логирован)", ino)
	}
}

// TestRunIngestNotACloudFileGateMismatchUploads — G3/G4/G5/G11: расхождение
// размера, секунд, наносекунд mtime или backend-каталог — прежний путь
// plain → upload (сравнение строгое, без допуска; каталог выгрузке не
// подлежит), маркера skip нет; строка гейта несёт обе стороны и суффикс
// changed.
func TestRunIngestNotACloudFileGateMismatchUploads(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tweak func(e *BackendEntry)
	}{
		{"size", func(e *BackendEntry) { e.Size++ }},                 // G3
		{"mtime-sec", func(e *BackendEntry) { e.MtimeSec-- }},        // G4
		{"mtime-nsec", func(e *BackendEntry) { e.MtimeNsec += 100 }}, // G5
		{"backend-dir", func(e *BackendEntry) { e.IsDir = true }},    // G11
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, fstore, idx, log := newIngestTestProvider(t)
			lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
			p.backend = lister
			hook := &logCapture{}
			logger.AddHook(hook)
			const name = "gm.txt"
			entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
			tc.tweak(&entry)
			gatePrimeLister(lister, "/", entry)
			opsBaseline, createsBaseline := len(log.snapshot()), backend.creates
			gateNotACloudFileErr(store)

			if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: filepath.Join(p.root, name), key: "/" + name}); err != nil {
				t.Fatalf("runIngest: %v", err)
			}
			if n := len(log.snapshot()) - opsBaseline; n == 0 {
				t.Error("выгрузки не было (операций backend 0), ожидается plain-выгрузка")
			}
			if backend.creates != createsBaseline+1 {
				t.Errorf("creates = %d, ожидается %d (plain-выгрузка)", backend.creates, createsBaseline+1)
			}
			if n := hook.count("-> skip (no upload)"); n != 0 {
				t.Errorf("маркер skip в логе: %d, ожидается 0", n)
			}
			if n := hook.count("-> upload (plain; changed)"); n != 1 {
				t.Errorf("строк гейта с суффиксом changed = %d, ожидается 1", n)
			}
		})
	}
}

// TestRunIngestNotACloudFileGateBackendMissingUploads — G6: записи backend
// нет («не найдено» — листинг каталога без записи) — прежний путь
// plain → upload, текст ошибки в строке гейта.
func TestRunIngestNotACloudFileGateBackendMissingUploads(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "g6.txt"
	gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
	createsBaseline := backend.creates
	gateNotACloudFileErr(store)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: filepath.Join(p.root, name), key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if backend.creates != createsBaseline+1 {
		t.Errorf("creates = %d, ожидается %d (plain-выгрузка)", backend.creates, createsBaseline+1)
	}
	if n := hook.count("-> upload (plain; backend stat failed)"); n != 1 {
		t.Errorf("строк гейта с суффиксом отказа stat = %d, ожидается 1", n)
	}
	if n := hook.count("file does not exist"); n != 1 {
		t.Errorf("текста «не найдено» в строке гейта нет (%d)", n)
	}
	if n := hook.count("-> skip (no upload)"); n != 0 {
		t.Errorf("маркер skip в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestNotACloudFileGateBackendTransportErrorUploads — G7:
// транспортная ошибка backend (недоступный hub) — прежний путь
// plain → upload, текст ошибки в строке гейта.
func TestRunIngestNotACloudFileGateBackendTransportErrorUploads(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}, failNum: 1} // первый List — отказ
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "g7.txt"
	gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
	createsBaseline := backend.creates
	gateNotACloudFileErr(store)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: filepath.Join(p.root, name), key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if backend.creates != createsBaseline+1 {
		t.Errorf("creates = %d, ожидается %d (plain-выгрузка)", backend.creates, createsBaseline+1)
	}
	if n := lister.listCalls(); n != 1 {
		t.Errorf("backend.List вызывался %d раз, ожидается 1 (одна оценка гейта)", n)
	}
	if n := hook.count("-> upload (plain; backend stat failed)"); n != 1 {
		t.Errorf("строк гейта с суффиксом отказа stat = %d, ожидается 1", n)
	}
	if n := hook.count("backend недоступен"); n != 1 {
		t.Errorf("текста транспортной ошибки в строке гейта нет (%d)", n)
	}
	if n := hook.count("-> skip (no upload)"); n != 0 {
		t.Errorf("маркер skip в логе: %d, ожидается 0", n)
	}
}

// TestGateLocalStatFailedUploads — G8: отказ F.Stat открытого дескриптора —
// гейт не принимает решение (false → прежний путь plain → upload), текст
// ошибки в строке гейта. Прямой вызов ядра гейта: openLocalSharedRead не
// возвращает дескриптор с отказавшим Stat (отказ там = отказ открытия),
// живой дескриптор с отказавшим Stat невоспроизводим.
func TestGateLocalStatFailedUploads(t *testing.T) {
	p, _, _, _, _, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {{
		Name: "g8.txt", Inode: 5, Size: 3, MtimeSec: 1700000000, MtimeNsec: 500000000,
	}}}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	if p.skipKnownUnchanged(context.Background(), failingStatSource{err: errors.New("handle closed")}, "/g8.txt", 9) {
		t.Fatal("гейт пропустил выгрузку при отказе локального stat")
	}
	if n := hook.count("-> upload (plain; backend stat failed)"); n != 1 {
		t.Errorf("строк гейта с суффиксом отказа stat = %d, ожидается 1", n)
	}
	if n := hook.count("local stat: handle closed"); n != 1 {
		t.Errorf("текста ошибки локального stat в строке гейта нет (%d)", n)
	}
	if n := hook.count("-> skip (no upload)"); n != 0 {
		t.Errorf("маркер skip в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestNotACloudFileUnknownUploadsWithoutBackendStat — G9: ответ
// «не плейсхолдер» для НЕизвестной записи — прежняя plain-выгрузка; гейт не
// начинается, backend (стенд backend.Stat) не вызывается.
func TestRunIngestNotACloudFileUnknownUploadsWithoutBackendStat(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	local := filepath.Join(p.root, "g9.txt")
	data := patternBytes(6)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	gateNotACloudFileErr(store)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/g9.txt", local: local, key: "/g9.txt"}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if got := backend.content("/g9.txt"); !bytes.Equal(got, data) {
		t.Errorf("содержимое backend = %q, ожидается %q (plain-выгрузка)", got, data)
	}
	if n := lister.listCalls(); n != 0 {
		t.Errorf("backend вызывался %d раз, ожидается 0 (unknown — без backend.Stat)", n)
	}
	if n := hook.count("not-a-cloud-file gate"); n != 0 {
		t.Errorf("строк гейта = %d, ожидается 0", n)
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1 (как до change'а)", n)
	}
}

// TestRunIngestOtherHRESULTKnownUploadsAsBefore — G10: прочий HRESULT
// (не 0x80070178) при известной записи — вердикт как до
// change'а: plain → upload, гейт не начинается, backend не вызывается.
func TestRunIngestOtherHRESULTKnownUploadsAsBefore(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	local := filepath.Join(p.root, "g10.txt")
	data := patternBytes(7)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(12, "/g10.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	store.mu.Lock()
	// 0x80070160 (Win32 352, ERROR_OPLOCK_NOT_GRANTED; литерал в знаковой форме
	// 0x80070160 - 2^32 = -2147024544) — прочий HRESULT, семантика для гейта
	// не важна: IsNotAPlaceholder на нём false.
	store.standardErr = &cfapi.HRESULTError{Call: "CfGetPlaceholderInfo", Code: cfapi.HRESULT(-2147024544)}
	store.mu.Unlock()

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/g10.txt", local: local, key: "/g10.txt"}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if got := backend.content("/g10.txt"); !bytes.Equal(got, data) {
		t.Errorf("содержимое backend = %q, ожидается %q (plain-выгрузка как до change'а)", got, data)
	}
	if n := lister.listCalls(); n != 0 {
		t.Errorf("backend вызывался %d раз, ожидается 0 (гейт не начинается)", n)
	}
	if n := hook.count("not-a-cloud-file gate"); n != 0 {
		t.Errorf("строк гейта = %d, ожидается 0", n)
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1", n)
	}
}

// ---------------------------------------------------------------------------
// Гейт расхождения in-sync плейсхолдера (change insync-size-mismatch-gate,
// design.md §3/§6): верификация перед in-sync skip, сброс, выгрузка.
// ---------------------------------------------------------------------------

// gateDivergeLocal — «правка мимо классификации»: реальное содержимое
// размером size и mtime, выставленный тестом (модель дефекта: append при
// живом оплок-держателе / правка при выключенном serve — флаг in-sync
// плейсхолдера не снят).
func gateDivergeLocal(t *testing.T, p *Provider, name string, size int, mtime time.Time) {
	t.Helper()
	local := filepath.Join(p.root, name)
	if err := os.WriteFile(local, patternBytes(size), 0o644); err != nil {
		t.Fatalf("write local %s: %v", name, err)
	}
	if err := os.Chtimes(local, mtime, mtime); err != nil {
		t.Fatalf("chtimes %s: %v", name, err)
	}
}

// gateDivergedInSyncSetup — сценарий «проглоченная правка» (G1-стиль):
// файл реально выгружен (gateRealUploadOnce — индекс построен реальной
// последовательностью), локальная запись дописана (edited против uploaded)
// с mtime на минуту свежее версии выгрузки, классификация отвечает
// placeholder in-sync. Листер тест праймит сам (записью entry или своей —
// варианты вердиктов G2-G8).
func gateDivergedInSyncSetup(t *testing.T, p *Provider, backend *fakeIngestBackend, fstore *fakeStore, idx *Index, istore *fakeIngestStore, name string, uploaded, edited int) (BackendEntry, string) {
	t.Helper()
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(uploaded))
	mtime := time.Unix(entry.MtimeSec, int64(entry.MtimeNsec)).Add(time.Minute)
	gateDivergeLocal(t, p, name, edited, mtime)
	local := filepath.Join(p.root, name)
	istore.setStandard(local, cfapi.InSyncStateInSync)
	return entry, local
}

// assertNoInsyncReset — сбросы in-sync не выполнялись (спека «Нет
// доказательства»: пропуск без изменения состояния плейсхолдера).
func assertNoInsyncReset(t *testing.T, store *fakeIngestStore) {
	t.Helper()
	if resets := store.setSyncStateCalls(); len(resets) != 0 {
		t.Errorf("сбросы in-sync = %+v, ожидается 0 (состояние не тронуто)", resets)
	}
}

// TestRunIngestInSyncLocalNewerResetsAndUploads — G1 (design.md §6, spec
// «Расхождение подтверждено»): in-sync плейсхолдер с локальной правкой
// (23 против 10, mtime свежее допуска) не пропускается — верификация
// свежим List доказывает freshLocalNewer, сброс in-sync (NotInSync),
// выгрузка донесла контент, финализация вернула in-sync; маркер
// insync_size_mismatch_gate с обоими размерами в логе. На базовой линии
// задача гасла в in-sync skip — выгрузки не было никогда.
func TestRunIngestInSyncLocalNewerResetsAndUploads(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate1.txt"
	const uploaded, edited = 10, 23
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v (расхождение не прерывает задачу)", err)
	}
	resets := store.setSyncStateCalls()
	if len(resets) != 1 || resets[0].path != local || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Fatalf("сбросы in-sync = %+v, ожидается один NotInSync по %s", resets, local)
	}
	if backend.creates != createsBaseline+1 {
		t.Errorf("creates = %d, ожидается %d (выгрузка после сброса)", backend.creates, createsBaseline+1)
	}
	if got := backend.content("/" + name); len(got) != edited {
		t.Errorf("размер контента backend = %d, ожидается %d (правка донесена)", len(got), edited)
	}
	if n := len(store.setSyncs); n != 1 {
		t.Errorf("SetInSync (финализация) = %d, ожидается 1 (итог in-sync)", n)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 1 {
		t.Errorf("маркеров insync_size_mismatch_gate = %d, ожидается 1", n)
	}
	if n := hook.count(fmt.Sprintf("local=%d backend=%d", edited, uploaded)); n != 1 {
		t.Errorf("строки гейта с размерами local=%d backend=%d нет (%d)", edited, uploaded, n)
	}
	if n := hook.count("[insync_reset_failed]"); n != 0 {
		t.Errorf("маркер insync_reset_failed в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncSameSizeSkips — G2 (документированное ограничение):
// правка того же размера с тем же mtime — вердикт freshEqual, пропуск без
// сброса и без выгрузки (гейт строго повторяет решение walk).
func TestRunIngestInSyncSameSizeSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate2.txt"
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(23))
	local := filepath.Join(p.root, name)
	gateDivergeLocal(t, p, name, 23, time.Unix(entry.MtimeSec, int64(entry.MtimeNsec)))
	store.setStandard(local, cfapi.InSyncStateInSync)
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v (skip завершает задачу без ошибки)", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncRemoteNewerSkips — G3 (spec «Нет доказательства»,
// «версия бэкенда новее»): размер разошёлся, запись backend свежее
// локальной записи за пределами допуска — freshBackendNewer, пропуск без
// сброса (правка с другой машины ещё не применена локально).
func TestRunIngestInSyncRemoteNewerSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate3.txt"
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(23))
	local := filepath.Join(p.root, name)
	// локальная запись СТАРШЕ версии backend больше допуска (модель «правка
	// с другой машины записана в backend, локально ещё старая версия»)
	gateDivergeLocal(t, p, name, 10, time.Unix(entry.MtimeSec-300, int64(entry.MtimeNsec)))
	entry.Size = 23 // backend хранит более новую версию
	store.setStandard(local, cfapi.InSyncStateInSync)
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncAmbiguousSkips — G4 (документированное ограничение):
// размер разошёлся при |Δmtime| ≤ freshMtimeSlack — freshAmbiguous, пропуск
// без сброса (гейт не решает за конфликт обеих сторон).
func TestRunIngestInSyncAmbiguousSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate4.txt"
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(10))
	local := filepath.Join(p.root, name)
	gateDivergeLocal(t, p, name, 23, time.Unix(entry.MtimeSec, int64(entry.MtimeNsec)).Add(time.Second))
	store.setStandard(local, cfapi.InSyncStateInSync)
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncBackendMissingSkips — G5 (spec «Нет доказательства»):
// записи backend нет (листинг каталога без записи) — сброса нет, задача
// пропущена (выгрузка чужой удалённой записи не resurrect-ится гейтом).
func TestRunIngestInSyncBackendMissingSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate5.txt"
	_, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, 10, 23)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncListErrorSkips — G6 (spec «Нет доказательства»):
// транспортная ошибка List (недоступный hub) — сброса нет, задача
// пропущена (повтор — следующий walk/событие).
func TestRunIngestInSyncListErrorSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}, failNum: 1} // первый List — отказ
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate6.txt"
	_, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, 10, 23)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := lister.listCalls(); n != 1 {
		t.Errorf("backend.List вызывался %d раз, ожидается 1 (одна оценка гейта)", n)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncLocalStatErrorSkips — G7 (spec «Нет доказательства»):
// локальная запись не статится (удалена пользователем до задачи) — сброса
// нет и List не начинается: гейт не трогает состояние записи, которую не
// может доказать; задача снимается без выгрузки (выгружать нечего).
func TestRunIngestInSyncLocalStatErrorSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate7.txt"
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, 10, 23)
	gatePrimeLister(lister, "/", entry)
	// файл удалён: классификация отвечает по STANDARD-модели (карта), а
	// StatOf гейта честно падает (os.Lstat мимо диска)
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local: %v", err)
	}
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := lister.listCalls(); n != 0 {
		t.Errorf("backend.List вызывался %d раз, ожидается 0 (StatOf раньше List)", n)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncStaleListingFreshListEqualSkips — G8 (спека «Листинг
// walk-а устарел», безопасность D-relax): листинг walk-а показывал старую
// версию, но свежий List гейта уже возвращает запись, равную локальной
// записи (сервер выровнялся) — freshEqual, пропуск без сброса и без
// выгрузки: сценарий D15 «откат сервера его же контентом» не мутирует
// состояние.
func TestRunIngestInSyncStaleListingFreshListEqualSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate8.txt"
	const uploaded, edited = 10, 23
	_, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	// «свежий» List уже видит версию, равную локальной записи (правка
	// донесена другим путём; листинг walk-а был устаревшим)
	mtime := time.Unix(1700000000, 500000000).Add(time.Minute)
	gatePrimeLister(lister, "/", BackendEntry{
		Name: name, Inode: 777, Size: int64(edited),
		MtimeSec: mtime.Unix(), MtimeNsec: uint32(mtime.Nanosecond()),
	})
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер гейта в логе: %d, ожидается 0", n)
	}
}

// TestRunIngestInSyncMismatchIgnoresJobFileSize — G11 (design.md §6):
// размер события в задаче воркера не участвует — ingestTask не несёт
// размера (watcher-путь строит job с FileSize=0), детекция только по
// StatOf/List; задача, построенная как watcher-ом (fsPathOf/localJoin),
// доходит до сброса и выгрузки.
func TestRunIngestInSyncMismatchIgnoresJobFileSize(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate11.txt"
	const uploaded, edited = 10, 23
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	// задача строится тем же способом, что watcher (ingest.go
	// handleLocalClose/routeWatcherEvent): без размера — путь и ключ
	fsPath := p.fsPathOf(local)
	if fsPath != "/"+name {
		t.Fatalf("fsPathOf = %q, ожидается /%s", fsPath, name)
	}
	task := ingestTask{fsPath: fsPath, local: localJoin(p.root, fsPath), key: strings.ToLower(fsPath)}

	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if resets := store.setSyncStateCalls(); len(resets) != 1 || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Errorf("сбросы in-sync = %+v, ожидается один NotInSync", resets)
	}
	if backend.creates != createsBaseline+1 {
		t.Errorf("creates = %d, ожидается %d (выгрузка без участия FileSize)", backend.creates, createsBaseline+1)
	}
	if got := backend.content("/" + name); len(got) != edited {
		t.Errorf("размер контента backend = %d, ожидается %d", len(got), edited)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 1 {
		t.Errorf("маркеров гейта = %d, ожидается 1", n)
	}
}

// TestRunIngestInSyncDuplicateAfterUploadSkips — G12 (design.md §6):
// повторная задача после успешной выгрузки — запись backend уже равна
// локальной записи, freshEqual — nil без второго сброса и второй выгрузки
// (гейт не зацикливает выгрузку того же контента).
func TestRunIngestInSyncDuplicateAfterUploadSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate12.txt"
	const uploaded, edited = 10, 23
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	gatePrimeLister(lister, "/", entry)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("первый runIngest: %v", err)
	}
	createsAfterFirst := backend.creates
	if createsAfterFirst != 2 {
		t.Fatalf("creates после первой выгрузки = %d, ожидается 2", createsAfterFirst)
	}
	// листинг «догнал» выгрузку: запись = фактический локальный stat
	fi, err := os.Stat(local)
	if err != nil {
		t.Fatalf("stat local: %v", err)
	}
	gatePrimeLister(lister, "/", BackendEntry{
		Name:      name,
		Inode:     777,
		Size:      fi.Size(),
		MtimeSec:  fi.ModTime().Unix(),
		MtimeNsec: uint32(fi.ModTime().Nanosecond()),
	})

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("повторный runIngest: %v (skip завершает задачу без ошибки)", err)
	}
	if backend.creates != createsAfterFirst {
		t.Errorf("creates = %d, ожидается %d (второй выгрузки нет)", backend.creates, createsAfterFirst)
	}
	if resets := store.setSyncStateCalls(); len(resets) != 1 {
		t.Errorf("сбросов in-sync = %d, ожидается 1 (только первая задача)", len(resets))
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 1 {
		t.Errorf("маркеров гейта = %d, ожидается 1 (только первая задача)", n)
	}
	if n := len(store.setSyncs); n != 1 {
		t.Errorf("SetInSync = %d, ожидается 1 (финализация первой задачи)", n)
	}
}

// ---------------------------------------------------------------------------
// Арбитраж подозрения в гейте (change cfapi-offline-edit-startup-reconcile,
// задача 3.1): признак перечитывается на исполнении (boundedSyncState —
// ModifiedDataSize того же STANDARD-ответа); исходы — конфликтная копия
// (backendNewer/ambiguous), сброс+выгрузка (equal), прежний skip
// (modified=0). G13-G19.
// ---------------------------------------------------------------------------

// gateSuspectSetup — фикстура подозрения: файл реально выгружен
// (gateRealUploadOnce), локальная запись переписана size/mtime теста
// (gateDivergeLocal; localMtimeDelta — от базы mtime выгрузки, может быть
// отрицательным), классификация отвечает placeholder in-sync с носителем
// setModified(n). remoteSize/remoteMtimeDelta — запись-правка backend для
// листера (версия «с другой машины»). Возвращает её и локальный путь.
// Вызывается ОДИН раз на тест — gateRealUploadOnce внутри неё выполняет
// саму выгрузку фикстуры.
func gateSuspectSetup(t *testing.T, p *Provider, backend *fakeIngestBackend, fstore *fakeStore, idx *Index, istore *fakeIngestStore, name string, uploaded int, localSize int64, localMtimeDelta time.Duration, remoteSize int64, remoteMtimeDelta time.Duration, modified int64) (BackendEntry, string) {
	t.Helper()
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(uploaded))
	base := time.Unix(entry.MtimeSec, int64(entry.MtimeNsec))
	gateDivergeLocal(t, p, name, int(localSize), base.Add(localMtimeDelta))
	local := filepath.Join(p.root, name)
	istore.setStandard(local, cfapi.InSyncStateInSync)
	if modified > 0 {
		istore.setModified(t, local, modified)
	}
	remote := entry
	remote.Size = remoteSize
	remote.MtimeSec = base.Add(remoteMtimeDelta).Unix()
	remote.MtimeNsec = uint32(base.Add(remoteMtimeDelta).Nanosecond())
	return remote, local
}

// TestRunIngestSuspectStaleListingModifiedZeroSkips — G13 (спека
// «Устаревший листинг»): свежий List гейта равен локальной записи, признак
// на исполнении отсутствует (modified=0) — пропуск без мутаций: ни сброса,
// ни выгрузки, ни конфликтной копии, ни маркеров подозрения, счётчики не
// растут.
func TestRunIngestSuspectStaleListingModifiedZeroSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate13.txt"
	const uploaded = 10
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, 23)
	// «свежий» List уже видит версию, равную локальной записи (правка
	// донесена другим путём); признака нет (setStandard без setModified)
	mtime := time.Unix(entry.MtimeSec, int64(entry.MtimeNsec)).Add(time.Minute)
	gatePrimeLister(lister, "/", BackendEntry{
		Name: name, Inode: 777, Size: 23,
		MtimeSec: mtime.Unix(), MtimeNsec: uint32(mtime.Nanosecond()),
	})
	e := withEvents(t, p)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := len(fstore.revertCalls()); n != 0 {
		t.Errorf("конфликтных копий = %d, ожидается 0", n)
	}
	for _, marker := range []string{"[suspect_arbitrated]", "[insync_size_mismatch_gate]"} {
		if n := hook.count(marker); n != 0 {
			t.Errorf("маркер %s в логе: %d, ожидается 0", marker, n)
		}
	}
	if c := e.counter(cntSuspectDetected); c != 0 {
		t.Errorf("счётчик suspect-detected = %d, ожидается 0", c)
	}
	if c := e.counter(cntSuspectUpload); c != 0 {
		t.Errorf("счётчик suspect-upload = %d, ожидается 0", c)
	}
}

// TestRunIngestSuspectBackendNewerConflictCopy — G14 (спека «Свежий List
// подтверждает backendNewer»): задача подозрения (modified>0) при более
// новой записи hub — одна конфликтная копия локального содержимого, затем
// плейсхолдер версии бэкенда (createEntry); ни Update(Dehydrate) до копии,
// ни выгрузки исходного пути, ни сброса in-sync.
func TestRunIngestSuspectBackendNewerConflictCopy(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate14.txt"
	const uploaded = 23
	// локальная офлайн-правка (10 байт) СТАРШЕ версии backend (99 байт,
	// на 10 минут свежее) — правка с другой машины донесена в hub
	remote, local := gateSuspectSetup(t, p, backend, fstore, idx, store, name, uploaded, 10, -300*time.Second, 99, 600*time.Second, 10)
	base := time.Unix(remote.MtimeSec, int64(remote.MtimeNsec)).Add(-600 * time.Second)
	gatePrimeLister(lister, "/", remote)
	p.WithEvents(&fakeEventsMeta{}, applyCfg(), EventsHooks{})
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v (конфликтная копия не прерывает задачу ошибкой)", err)
	}
	// Конфликтная копия — обычный файл с содержимым локальной правки
	// (mtime копии — локальное время модификации записи).
	cn := conflictName(name, base.Add(-300*time.Second), func(string) bool { return false })
	b, err := os.ReadFile(filepath.Join(p.root, cn))
	if err != nil || len(b) != 10 {
		t.Fatalf("конфликтная копия %s: %d байт err=%v, ожидается содержимое правки (10)", cn, len(b), err)
	}
	// Ни сброса in-sync, ни выгрузки исходного пути, ни Update до копии.
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки исходного пути нет)", backend.creates, createsBaseline)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван %d раз, ожидается 0 (дегидратации нет)", n)
	}
	// Плейсхолдер версии бэкенда построен заново createEntry-примитивом.
	converts := fstore.convertCalls()
	if len(converts) != 2 || converts[1].path != local || converts[1].ino != remote.Inode {
		t.Fatalf("конверсии = %+v, ожидается рекреация %s с identity %d", converts, local, remote.Inode)
	}
	if n := hook.count("[suspect_arbitrated] verdict=backend-newer outcome=conflict-copy"); n != 1 {
		t.Errorf("маркер исхода conflict-copy: %d, ожидается 1", n)
	}
}

// TestRunIngestSuspectAmbiguousConflictCopy — G15 (арбитраж, строка
// ambiguous): размер разошёлся при |Δmtime| ≤ freshMtimeSlack при признаке —
// исход как у backendNewer: конфликтная копия без выгрузки и сброса.
func TestRunIngestSuspectAmbiguousConflictCopy(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate15.txt"
	const uploaded = 23
	// правили обе стороны в пределах допуска: локаль 10 байт на +1с от
	// версии hub (99 байт)
	remote, local := gateSuspectSetup(t, p, backend, fstore, idx, store, name, uploaded, 10, time.Second, 99, 0, 10)
	base := time.Unix(remote.MtimeSec, int64(remote.MtimeNsec))
	gatePrimeLister(lister, "/", remote)
	p.WithEvents(&fakeEventsMeta{}, applyCfg(), EventsHooks{})
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	cn := conflictName(name, base.Add(time.Second), func(string) bool { return false })
	if _, err := os.Stat(filepath.Join(p.root, cn)); err != nil {
		t.Fatalf("конфликтная копия %s: %v", cn, err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки исходного пути нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[suspect_arbitrated] verdict=ambiguous outcome=conflict-copy"); n != 1 {
		t.Errorf("маркер исхода conflict-copy (ambiguous): %d, ожидается 1", n)
	}
}

// TestRunIngestSuspectLocalNewerResetsAndUploads — G16 (стоп-регрессия G1
// с признаком): freshLocalNewer при признаке — прежний путь diverged-ветки
// (сброс + выгрузка), арбитраж подозрения не затрагивается (нет маркеров
// [suspect_arbitrated]).
func TestRunIngestSuspectLocalNewerResetsAndUploads(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate16.txt"
	const uploaded, edited = 10, 23
	entry, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	store.setModified(t, local, 13) // признак есть, но вердикт localNewer — прежний путь
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	resets := store.setSyncStateCalls()
	if len(resets) != 1 || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Fatalf("сбросы in-sync = %+v, ожидается один NotInSync", resets)
	}
	if backend.creates != createsBaseline+1 {
		t.Errorf("creates = %d, ожидается %d (выгрузка после сброса)", backend.creates, createsBaseline+1)
	}
	if got := backend.content("/" + name); len(got) != edited {
		t.Errorf("размер контента backend = %d, ожидается %d (правка донесена)", len(got), edited)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 1 {
		t.Errorf("маркеров insync_size_mismatch_gate = %d, ожидается 1", n)
	}
	if n := hook.count("[suspect_arbitrated]"); n != 0 {
		t.Errorf("маркер арбитража подозрения при diverged: %d, ожидается 0", n)
	}
}

// TestRunIngestSuspectAbsentNoConflictCopy — G17 (не подозрение:
// modified=0 при размере ≠ бэкенду — backendNewer): прежний skip без
// конфликтной копии (правка с другой машины ещё не применена локально,
// локальных записей нет).
func TestRunIngestSuspectAbsentNoConflictCopy(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate17.txt"
	const uploaded = 23
	// локальная запись старее версии hub (модель «правка с другой машины
	// записана в backend, локально ещё старая версия»); ПРИЗНАКА НЕТ
	remote, local := gateSuspectSetup(t, p, backend, fstore, idx, store, name, uploaded, 10, -300*time.Second, 99, 600*time.Second, 0)
	gatePrimeLister(lister, "/", remote)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := len(fstore.revertCalls()); n != 0 {
		t.Errorf("конфликтных копий = %d, ожидается 0 (не подозрение)", n)
	}
	if n := hook.count("[suspect_arbitrated]"); n != 0 {
		t.Errorf("маркер арбитража без признака: %d, ожидается 0", n)
	}
}

// TestRunIngestSuspectAbsentEqualVerdictSkips — G18 (спека «Устаревший
// листинг» при равном вердикте): свежий List равен локали по размеру и
// времени, признак на исполнении отсутствует — skip без мутаций; счётчики
// подозрения не растут (листинг walk-а при этом устарел: его запись была
// меньшего размера — потому задача и дошла до гейта).
func TestRunIngestSuspectAbsentEqualVerdictSkips(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate18.txt"
	const uploaded, edited = 10, 23
	// запись листинга walk-а (uploaded=10) не равна локальной записи (23) —
	// задача доходит до гейта
	_, local := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	// «свежий» List равен локальной записи; признак на исполнении
	// отсутствует (завершившаяся синхронизация обнулила modified)
	mtime := time.Unix(1700000000, 500000000).Add(time.Minute)
	gatePrimeLister(lister, "/", BackendEntry{
		Name: name, Inode: 777, Size: int64(edited),
		MtimeSec: mtime.Unix(), MtimeNsec: uint32(mtime.Nanosecond()),
	})
	e := withEvents(t, p)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	assertNoInsyncReset(t, store)
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d (выгрузки нет)", backend.creates, createsBaseline)
	}
	if n := hook.count("[suspect_arbitrated]"); n != 0 {
		t.Errorf("маркер арбитража: %d, ожидается 0", n)
	}
	for _, k := range []evCounter{cntSuspectDetected, cntSuspectConflict, cntSuspectUpload} {
		if c := e.counter(k); c != 0 {
			t.Errorf("счётчик %d = %d, ожидается 0", k, c)
		}
	}
}

// TestRunIngestSuspectRepeatNoSecondConflictCopy — G19 (спека «Повторная
// задача»): после исхода «конфликтная копия» повторная задача того же пути
// (плейсхолдер уже версии бэкенда, modified=0 — синхронизация завершилась)
// проходит прежним skip — вторая конфликтная копия не создаётся.
func TestRunIngestSuspectRepeatNoSecondConflictCopy(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate19.txt"
	const uploaded = 23
	remote, local := gateSuspectSetup(t, p, backend, fstore, idx, store, name, uploaded, 10, -300*time.Second, 99, 600*time.Second, 10)
	gatePrimeLister(lister, "/", remote)
	p.WithEvents(&fakeEventsMeta{}, applyCfg(), EventsHooks{})

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("первый runIngest: %v", err)
	}
	if n := len(fstore.revertCalls()); n != 1 {
		t.Fatalf("конфликтных копий после первой задачи = %d, ожидается 1", n)
	}
	// Завершившаяся синхронизация (createEntry MARK_IN_SYNC) обнуляет
	// признак (модель фильтра; верификация probe'ом 12.12).
	store.setModified(t, local, 0)

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("повторный runIngest: %v (skip завершает задачу без ошибки)", err)
	}
	if n := len(fstore.revertCalls()); n != 1 {
		t.Errorf("конфликтных копий = %d, ожидается 1 (вторая копия не создаётся)", n)
	}
	assertNoInsyncReset(t, store)
	if n := hook.count("outcome=conflict-copy"); n != 1 {
		t.Errorf("маркеров исхода conflict-copy = %d, ожидается 1", n)
	}
}

// TestRunIngestSuspectEqualResetsAndUploads — G20 (спека «Равные метаданные
// при локальной записи», change cfapi-offline-edit-startup-reconcile):
// freshEqual при признаке (same-size правка, mtime в допуске — прежде
// невидимый для гейта класс) — мутирующий исход reset-upload: ровно один
// сброс NotInSync, выгрузка донесла контент, маркер
// [suspect_arbitrated] verdict=equal outcome=reset-upload; конфликтной
// копии и Update(Dehydrate) нет.
func TestRunIngestSuspectEqualResetsAndUploads(t *testing.T) {
	p, backend, store, fstore, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate20.txt"
	const uploaded = 10
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(uploaded))
	// same-size правка: содержимое переписано (тот же размер), mtime
	// оставлен равным версии выгрузки (в допуске) — freshEqual
	gateDivergeLocal(t, p, name, uploaded, time.Unix(entry.MtimeSec, int64(entry.MtimeNsec)))
	local := filepath.Join(p.root, name)
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setModified(t, local, int64(uploaded))
	gatePrimeLister(lister, "/", entry)
	createsBaseline := backend.creates

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/" + name, local: local, key: "/" + name}); err != nil {
		t.Fatalf("runIngest: %v (reset-upload не прерывает задачу ошибкой)", err)
	}
	resets := store.setSyncStateCalls()
	if len(resets) != 1 || resets[0].path != local || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Fatalf("сбросы in-sync = %+v, ожидается один NotInSync по %s", resets, local)
	}
	if backend.creates != createsBaseline+1 {
		t.Errorf("creates = %d, ожидается %d (выгрузка после сброса)", backend.creates, createsBaseline+1)
	}
	if got := backend.content("/" + name); len(got) != uploaded {
		t.Errorf("размер контента backend = %d, ожидается %d (правка донесена)", len(got), uploaded)
	}
	if n := len(store.setSyncs); n != 1 {
		t.Errorf("SetInSync (финализация) = %d, ожидается 1 (итог in-sync)", n)
	}
	if n := hook.count("[suspect_arbitrated] verdict=equal outcome=reset-upload"); n != 1 {
		t.Errorf("маркер исхода reset-upload: %d, ожидается 1", n)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 0 {
		t.Errorf("маркер diverged-ветки при equal: %d, ожидается 0", n)
	}
	// Конфликтной копии нет, дегидрации нет.
	if n := len(fstore.revertCalls()); n != 0 {
		t.Errorf("конфликтных копий = %d, ожидается 0", n)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызван %d раз, ожидается 0", n)
	}
}

// TestJournalReplaySuspectEqualReachesUpload — G21 (спека MODIFIED
// «Подозрение с равными метаданными доезжает до выгрузки»): журнальная
// запись OpUpload задачи подозрения при равных метаданных реплеится
// replayer'ом — исход reset-upload доезжает до выгрузки (сброс NotInSync,
// контент донесён), Ack выставлен после неё (журнал пуст).
func TestJournalReplaySuspectEqualReachesUpload(t *testing.T) {
	p, backend, store, fstore, idx, j, log := notifyJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "gate21.txt"
	const uploaded = 10
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(uploaded))
	gateDivergeLocal(t, p, name, uploaded, time.Unix(entry.MtimeSec, int64(entry.MtimeNsec)))
	local := filepath.Join(p.root, name)
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setModified(t, local, int64(uploaded))
	gatePrimeLister(lister, "/", entry)
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/" + name}); err != nil {
		t.Fatalf("journal add: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	go p.runJournalReplay(ctx, stop)
	waitFor(t, func() bool { return len(j.Ops()) == 0 && logHas(log, "open:/"+name) })
	cancel()
	close(stop)

	if !logHas(log, "open:/"+name) {
		t.Error("выгрузки реплеем нет (open в opLog не зафиксирован)")
	}
	if got := backend.content("/" + name); len(got) != uploaded {
		t.Errorf("размер контента backend = %d, ожидается %d (правка донесена)", len(got), uploaded)
	}
	resets := store.setSyncStateCalls()
	if len(resets) != 1 || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Errorf("сбросы in-sync = %+v, ожидается один NotInSync", resets)
	}
	if n := hook.count("[suspect_arbitrated] verdict=equal outcome=reset-upload"); n != 1 {
		t.Errorf("маркер исхода reset-upload: %d, ожидается 1", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (Ack после выгрузки)", journalOpPaths(ops))
	}
}

// TestJournalReplayUploadInSyncLocalNewerReachesUpload — R1 (design.md §6,
// spec «Реплей доезжает до выгрузки»): журнальная запись OpUpload
// in-sync плейсхолдера с расхождением (локально 23, бэкенд 6) реплеится
// replayer'ом — выгрузка выполнена, Ack выставлен (журнал пуст ровно
// один раз). На базовой линии тест был бы красным: реплей гас в in-sync
// skip и Ack'ал запись без выгрузки.
func TestJournalReplayUploadInSyncLocalNewerReachesUpload(t *testing.T) {
	p, backend, store, fstore, idx, j, log := notifyJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "r1.txt"
	const uploaded, edited = 6, 23
	entry, _ := gateDivergedInSyncSetup(t, p, backend, fstore, idx, store, name, uploaded, edited)
	gatePrimeLister(lister, "/", entry)
	if err := j.Add(JournalOp{Type: OpUpload, Path: "/" + name}); err != nil {
		t.Fatalf("journal add: %v", err)
	}
	// baseline: одна выгрузка фикстуры = один create в opLog (opLog под
	// мьютексом — счётчик creates небезопасно читать из горутины replayer'а)
	if n := logCount(log, "create:/"+name); n != 1 {
		t.Fatalf("creates фикстуры = %d, ожидается 1", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	go p.runJournalReplay(ctx, stop)
	// повторная выгрузка записи идёт веткой OpenWrite (Create отвечает
	// EEXIST — запись уже в backend) — ждём open
	waitFor(t, func() bool { return len(j.Ops()) == 0 && logHas(log, "open:/"+name) })
	cancel()
	close(stop)

	if !logHas(log, "open:/"+name) {
		t.Error("выгрузки реплеем нет (open в opLog не зафиксирован)")
	}
	if got := backend.content("/" + name); len(got) != edited {
		t.Errorf("размер контента backend = %d, ожидается %d", len(got), edited)
	}
	if resets := store.setSyncStateCalls(); len(resets) != 1 || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Errorf("сбросы in-sync = %+v, ожидается один NotInSync", resets)
	}
	if n := len(log.snapshot()); n < 2 {
		t.Errorf("операций backend = %d, ожидается >= 2 (первая выгрузка + реплей)", n)
	}
	if n := hook.count("[insync_size_mismatch_gate]"); n != 1 {
		t.Errorf("маркеров гейта = %d, ожидается 1", n)
	}
	if ops := j.Ops(); len(ops) != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (Ack после выгрузки)", journalOpPaths(ops))
	}
}

// TestWalkLocalNewerInSyncReachesUploadThroughWorker — W1 (design.md §6,
// воркер-путь e2e): checkFreshness (events == nil — режим без подписки)
// ставит local-newer in-sync плейсхолдер в очередь выгрузки, коалисер
// выдаёт задание в db.reqs, runIngest доводит до выгрузки через гейт
// расхождения (сброс NotInSync + выгрузка). На базовой линии постановка
// была, но выгрузка гасла в in-sync skip воркера.
func TestWalkLocalNewerInSyncReachesUploadThroughWorker(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	const rel = "/w1.bin"
	local := localJoin(p.root, rel)
	// divergedStore-стиль: реальный файл (7 байт, mtime 13с) + модель
	// фильтра (STANDARD in-sync, identity = inode backend) + stat-версия
	// для сверки свежести
	const ino = uint64(410)
	mtime := time.Unix(13, 0)
	if err := os.WriteFile(local, patternBytes(7), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := os.Chtimes(local, mtime, mtime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	entry := BackendEntry{Name: "w1.bin", Inode: ino, Size: 7, MtimeSec: 10}
	fstore.mu.Lock()
	fstore.local[local] = true
	fstore.standard[local] = fakeStdInfoWithIdentity(ino)
	fstore.standard[local].InSyncState = cfapi.InSyncStateInSync
	fstore.stats = map[string]fakeStat{local: {size: 7, mtime: mtime}}
	fstore.mu.Unlock()
	store.setStandard(local, cfapi.InSyncStateInSync)
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": {entry}}}
	db := newIngestDebouncer(time.Millisecond, wallClock{})
	p.ingestDb = db // коалисер: queueUpload кладёт в reqs (воркер не запущен)

	fc := p.checkFreshness(entry, rel, local)

	if fc.counts.queuedUpload != 1 || fc.counts.total() != 1 {
		t.Fatalf("счётчики: %+v, ожидается queued-upload=1", fc.counts)
	}
	task := recvTask(t, db.reqs)
	if task.fsPath != rel || task.local != local {
		t.Fatalf("задание выгрузки: %+v, ожидается %s", task, rel)
	}
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v (воркер доводит до выгрузки)", err)
	}
	if backend.creates != 1 {
		t.Errorf("creates = %d, ожидается 1 (выгрузка через воркер-путь)", backend.creates)
	}
	if got := backend.content(rel); len(got) != 7 {
		t.Errorf("размер контента backend = %d, ожидается 7", len(got))
	}
	if resets := store.setSyncStateCalls(); len(resets) != 1 || resets[0].state != cfapi.InSyncStateNotInSync {
		t.Errorf("сбросы in-sync = %+v, ожидается один NotInSync", resets)
	}
	if n := len(store.setSyncs); n != 1 {
		t.Errorf("SetInSync (финализация) = %d, ожидается 1", n)
	}
}

// TestClassifyNotifyCloseInSyncIgnoresFileSize — C1 (spec «In-sync close с
// ненулевым размером»): классификация close-completion in-sync плейсхолдера
// не создаёт задачу при ЛЮБОМ FileSize события; сравнения с backend на
// classify-пути нет (0 List — верификация только в воркере). Укрепляет
// ветку «placeholder in sync -> ignore» (design.md D8 шаг 1). Якорь негатива
// суженного skip (change cfapi-close-sign-post): modified=0 задан явно
// (T2) — ignore держится именно на отсутствии признака.
func TestClassifyNotifyCloseInSyncIgnoresFileSize(t *testing.T) {
	for _, fileSize := range []int64{0, 23} {
		t.Run(fmt.Sprintf("file-size-%d", fileSize), func(t *testing.T) {
			p, _, store, _, _, _ := newIngestTestProvider(t)
			lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
			p.backend = lister
			local := filepath.Join(p.root, "c1.txt")
			if err := os.WriteFile(local, patternBytes(23), 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			store.setStandard(local, cfapi.InSyncStateInSync)
			store.setModified(t, local, 0) // T2: признака нет — явный якорь негатива

			if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileSize: fileSize}, false); ok {
				t.Errorf("FileSize=%d: in-sync плейсхолдер поставлен в очередь", fileSize)
			}
			if n := lister.listCalls(); n != 0 {
				t.Errorf("FileSize=%d: классификация обратилась к backend %d раз, ожидается 0", fileSize, n)
			}
		})
	}
}

// TestCloseUntrackedEditQueuesUpload — T1 (spec «In-sync close при
// нетрекнутой локальной правке», change cfapi-close-sign-post): close
// in-sync плейсхолдера с ModifiedDataSize больше нуля ставит РОВНО одну
// задачу выгрузки через существующий путь роутера (classify → db.submit),
// при любом FileSize события. Мутаций на classify-пути нет (Update и
// SetInSyncState — запрет дельты); сравнения с backend нет (0 List —
// верификация только в воркере, R2-прецедент цел).
func TestCloseUntrackedEditQueuesUpload(t *testing.T) {
	for _, fileSize := range []int64{0, 23} {
		t.Run(fmt.Sprintf("file-size-%d", fileSize), func(t *testing.T) {
			p, _, store, fstore, _, _ := newIngestTestProvider(t)
			lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
			p.backend = lister
			local := filepath.Join(p.root, "t1.txt")
			if err := os.WriteFile(local, patternBytes(23), 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			store.setStandard(local, cfapi.InSyncStateInSync)
			store.setModified(t, local, 15)
			db := newIngestDebouncer(time.Millisecond, wallClock{})
			p.ingestDb = db // путь роутера: classify → db.submit (воркер не запущен)

			job := &cfapi.NotifyFileCloseCompletionJob{Path: local, FileSize: fileSize}
			if task, ok := p.classifyNotifyClose(context.Background(), job, false); !ok {
				t.Fatalf("FileSize=%d: признак нетрекнутой правки проглочен in-sync-skip'ом", fileSize)
			} else if task.fsPath != "/t1.txt" {
				t.Fatalf("FileSize=%d: задача = %+v, ожидается /t1.txt", fileSize, task)
			}
			// Роутер (ingest.go, CloseCompletion): единственная постановка — db.submit.
			db.submit(ingestTask{fsPath: "/t1.txt", local: local, key: "/t1.txt"})
			got := recvTask(t, db.reqs)
			if got.fsPath != "/t1.txt" || got.key != "/t1.txt" {
				t.Fatalf("FileSize=%d: задание = %+v, ожидается /t1.txt", fileSize, got)
			}
			if n := len(fstore.updateCalls()); n != 0 {
				t.Errorf("FileSize=%d: Update вызовов = %d, ожидается 0 (мутации — запрет дельты)", fileSize, n)
			}
			if n := len(store.setSyncs); n != 0 {
				t.Errorf("FileSize=%d: SetInSync вызовов = %d, ожидается 0", fileSize, n)
			}
			if n := len(store.setSyncStateCalls()); n != 0 {
				t.Errorf("FileSize=%d: SetInSyncState вызовов = %d, ожидается 0", fileSize, n)
			}
			if n := lister.listCalls(); n != 0 {
				t.Errorf("FileSize=%d: классификация обратилась к backend %d раз, ожидается 0", fileSize, n)
			}
		})
	}
}

// TestClassifyNotACloudFileKnownKeepsTaskNoBackendStat — R1 (роутер без
// правок кода): classifyNotifyClose при NOT_A_CLOUD_FILE для известной
// записи ставит задачу выгрузки как раньше и НЕ обращается к backend
// (решение — на дескрипторе воркера, design п. 1).
func TestClassifyNotACloudFileKnownKeepsTaskNoBackendStat(t *testing.T) {
	p, _, store, _, idx, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {{
		Name: "r1.txt", Inode: 3, Size: 1, MtimeSec: 1700000000, MtimeNsec: 500000000,
	}}}}
	p.backend = lister

	local := filepath.Join(p.root, "r1.txt")
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := idx.Put(7, "/r1.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	gateNotACloudFileErr(store)

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false)
	if !ok || task.fsPath != "/r1.txt" {
		t.Fatalf("роутер не поставил задачу как раньше: ok=%v task=%+v", ok, task)
	}
	if n := lister.listCalls(); n != 0 {
		t.Errorf("классификатор вызвал backend %d раз, ожидается 0", n)
	}
}

// TestJournalReplayUploadHitsGateSkip — J1 (журнальный реплей без правок
// journal.go): executeUploadOp исполняет тот же runIngest — известный
// неизменённый файл с ответом «не плейсхолдер» завершает операцию без
// выгрузки (nil — replayer Ack'ает), повтор в журнал не ставится.
func TestJournalReplayUploadHitsGateSkip(t *testing.T) {
	p, backend, store, fstore, idx, j, log := notifyJournalTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	hook := &logCapture{}
	logger.AddHook(hook)

	const name = "j1.txt"
	entry := gateRealUploadOnce(t, p, backend, fstore, idx, name, patternBytes(12))
	gatePrimeLister(lister, "/", entry)
	opsBaseline, createsBaseline := len(log.snapshot()), backend.creates
	gateNotACloudFileErr(store)

	if err := p.executeUploadOp(context.Background(), &JournalOp{Type: OpUpload, Path: "/" + name}); err != nil {
		t.Fatalf("executeUploadOp: %v (skip — операция исполнена)", err)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (повторно не ставится)", n)
	}
	if n := len(log.snapshot()) - opsBaseline; n != 0 {
		t.Errorf("операций backend = %d, ожидается 0: %v", n, log.snapshot()[opsBaseline:])
	}
	if backend.creates != createsBaseline {
		t.Errorf("creates = %d, ожидается %d", backend.creates, createsBaseline)
	}
	if n := hook.count("-> skip (no upload)"); n != 1 {
		t.Errorf("маркер skip в логе %d раз, ожидается 1 (реплей дошёл до гейта)", n)
	}
}

// TestDeleteOutcomeSuppressed — M1: удаление, распознанное как собственное
// событие применителя, не передаётся в backend; в логе outcome=suppressed
// и НЕТ outcome=propagated (лживое «delete propagated» исчезло, таймлайн
// 11.12).
func TestDeleteOutcomeSuppressed(t *testing.T) {
	p, backend, store, _, idx, j, _ := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	if err := idx.Put(31, "/m1.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	p.markSelfEvent("/m1.txt")

	p.notifyDeletePath(filepath.Join(p.root, "m1.txt"), 31, false, testConn, testTransfer, testRequest)

	if backend.deletes != 0 {
		t.Errorf("deletes = %d, ожидается 0 (супрессия — backend не трогается)", backend.deletes)
	}
	if n := hook.count("outcome=suppressed"); n != 1 {
		t.Errorf("строк outcome=suppressed = %d, ожидается 1", n)
	}
	if n := hook.count("outcome=propagated"); n != 0 {
		t.Errorf("строк outcome=propagated = %d, ожидается 0", n)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто (исход успех — журнал не нужен)", j.Ops())
	}
	if n := store.deleteAckCount(); n != 1 {
		t.Fatalf("ack'ов = %d, ожидается 1", n)
	}
	if store.lastDeleteAck().status != cfapi.StatusSuccess {
		t.Errorf("ack status = 0x%x, ожидается StatusSuccess (подавление не блокирует rm)", store.lastDeleteAck().status)
	}
}

// TestDeleteOutcomePropagated — M2: удаление передано в backend — успех и
// идемпотентный ENOENT (записи уже нет) оба дают outcome=propagated; индекс
// снят, ровно один ack со статусом успеха.
func TestDeleteOutcomePropagated(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withEntry bool // true — запись в backend есть; false — уже нет (ENOENT)
	}{
		{"deleted", true},
		{"idempotent-enoent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
			hook := &logCapture{}
			logger.AddHook(hook)
			if err := idx.Put(32, "/m2.txt"); err != nil {
				t.Fatalf("idx.Put: %v", err)
			}
			if tc.withEntry {
				backend.mu.Lock()
				backend.files["/m2.txt"] = []byte("x")
				backend.inodes["/m2.txt"] = 32
				backend.mu.Unlock()
			}

			p.notifyDeletePath(filepath.Join(p.root, "m2.txt"), 32, false, testConn, testTransfer, testRequest)

			if backend.deletes != 1 {
				t.Errorf("deletes = %d, ожидается 1", backend.deletes)
			}
			if n := hook.count("outcome=propagated"); n != 1 {
				t.Errorf("строк outcome=propagated = %d, ожидается 1", n)
			}
			if _, ok := idx.Path(32); ok {
				t.Error("индекс не почищен")
			}
			if n := store.deleteAckCount(); n != 1 {
				t.Fatalf("ack'ов = %d, ожидается 1", n)
			}
			if ack := store.lastDeleteAck(); ack.status != cfapi.StatusSuccess {
				t.Errorf("ack status = 0x%x, ожидается StatusSuccess", ack.status)
			}
		})
	}
}

// TestDeleteOutcomeNotApplicable — M3: досрочный выход ядра без подавления и
// без передачи в backend (этап-1: ibackend недоступен) — строка close-ветки
// несёт outcome=not-applicable (раньше печаталось безусловное
// «delete propagated»), журнала нет (исход успех — повтор не нужен).
func TestDeleteOutcomeNotApplicable(t *testing.T) {
	p, backend, _, _, idx, j, _ := notifyJournalTestProvider(t)
	p.ibackend = nil // hub недоступен — режим этапа 1
	hook := &logCapture{}
	logger.AddHook(hook)
	if err := idx.Put(45, "/m3.txt"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}

	if proceed := p.handleCloseCompletionDeleted(closeDeletedJob(p, "m3.txt", 45)); proceed {
		t.Fatal("ветка Deleted вернула обычную классификацию")
	}
	if n := hook.count("outcome=not-applicable"); n != 1 {
		t.Errorf("строк outcome=not-applicable = %d, ожидается 1", n)
	}
	if n := hook.count("outcome=propagated") + hook.count("outcome=suppressed"); n != 0 {
		t.Errorf("чужих исходов в логе = %d, ожидается 0", n)
	}
	if backend.deletes != 0 {
		t.Errorf("deletes = %d, ожидается 0", backend.deletes)
	}
	if n := len(j.Ops()); n != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
}

// TestDeleteOutcomeErrorNoOutcomeLine — M4: отказ backend (перманентный и
// транзиентный) — строки ошибок ядра остаются, исходов propagated/suppressed
// для этого удаления нет, ack несёт код отказа.
func TestDeleteOutcomeErrorNoOutcomeLine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		errno    syscall.Errno
		wantNote string
	}{
		{"permanent", syscall.EACCES, "delete denied"},
		{"transient", syscall.EIO, "transient"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, store, _, idx, _, _ := notifyJournalTestProvider(t)
			hook := &logCapture{}
			logger.AddHook(hook)
			if err := idx.Put(46, "/m4.txt"); err != nil {
				t.Fatalf("idx.Put: %v", err)
			}
			backend.mu.Lock()
			backend.files["/m4.txt"] = []byte("x")
			backend.inodes["/m4.txt"] = 46
			backend.deleteErr = tc.errno
			backend.mu.Unlock()

			p.notifyDeletePath(filepath.Join(p.root, "m4.txt"), 46, false, testConn, testTransfer, testRequest)

			if n := hook.count(tc.wantNote); n == 0 {
				t.Errorf("строки ошибки ядра (%s) нет в логе", tc.wantNote)
			}
			if n := hook.count("outcome=propagated") + hook.count("outcome=suppressed"); n != 0 {
				t.Errorf("строк исхода при отказе backend = %d, ожидается 0", n)
			}
			if _, ok := idx.Path(46); !ok {
				t.Error("индекс снят при отказе backend (fix-1.5: запись остаётся)")
			}
			if n := store.deleteAckCount(); n != 1 {
				t.Fatalf("ack'ов = %d, ожидается 1", n)
			}
			if ack := store.lastDeleteAck(); ack.status == cfapi.StatusSuccess {
				t.Error("ack status = Success, ожидается код отказа backend")
			}
		})
	}
}

// --- Коммит FETCH-гидрации на close-completion (change
// --- cfapi-fetch-hydration-commitment, задачи 4.4).

// closeCommitFixture — провайдер close-коммита: локальный файл на диске
// (onDisk байт), запись регистра (declared, backend), запись backend в
// листере, факты плейсхолдера в istore. Возвращает провайдер и локальный
// путь (job.Path close-уведомления).
func closeCommitFixture(t *testing.T, declared, backendSize, onDisk int64, facts placeholderFacts) (*Provider, *fakeIngestBackend, *fakeIngestStore, *fakeStore, *opLog, string) {
	t.Helper()
	p, backend, store, fstore, _, log := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	local := filepath.Join(p.root, "cc.txt")
	if err := os.WriteFile(local, patternBytes(int(onDisk)), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	gatePrimeLister(lister, "/", BackendEntry{Name: "cc.txt", Inode: 555, Size: backendSize, MtimeSec: 1700000100, MtimeNsec: 0})
	p.needsResize.Record("/cc.txt", declared, backendSize)
	store.setFacts(local, facts)
	return p, backend, store, fstore, log, local
}

// TestCloseCommitInSyncVerify — спека «Закрытие, плейсхолдер остался in-sync»:
// Update с метаданными backend и Dehydrate|VerifyInSync, запись снята,
// fetch-commit-ok point=close mode=verify, задачи выгрузки нет (Q8: правка
// пользователя между FETCH и close не стирается аттестацией VerifyInSync).
func TestCloseCommitInSyncVerify(t *testing.T) {
	p, backend, _, fstore, _, local := closeCommitFixture(t, 4, 18, 4, placeholderFacts{Declared: 4, InSync: true})
	hook := &logCapture{}
	logger.AddHook(hook)

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false)

	if ok {
		t.Fatalf("задача выгрузки создана после коммита: %+v", task)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1", len(updates))
	}
	u := updates[0]
	if u.path != local {
		t.Errorf("Update path = %q, ожидается %q", u.path, local)
	}
	if u.size != 18 {
		t.Errorf("Update size = %d, ожидается 18 (метаданные свежей backend-записи)", u.size)
	}
	if u.flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagVerifyInSync {
		t.Errorf("Update flags = 0x%x, ожидается DEHYDRATE|VERIFY_IN_SYNC", u.flags)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); pending {
		t.Error("запись регистра не снята успешным коммитом")
	}
	if n := hook.count("fetch-commit-ok point=close mode=verify"); n != 1 {
		t.Errorf("маркер fetch-commit-ok point=close mode=verify: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-close"); n != 1 {
		t.Errorf("диагностический маркер fetch-commit-close: %d, ожидается 1 (M5)", n)
	}
	if n := backend.creates; n != 0 {
		t.Errorf("creates = %d, ожидается 0 (задача не создаётся)", n)
	}
}

// TestCloseCommitRollbackSignatureForce — спека «Закрытие, плейсхолдер
// усечён до устаревшего размера»: не in-sync, на диске S_p — Update с
// Dehydrate|MarkInSync (сигнатура отката), запись снята, задачи нет.
func TestCloseCommitRollbackSignatureForce(t *testing.T) {
	p, _, _, fstore, _, local := closeCommitFixture(t, 4, 18, 4, placeholderFacts{Declared: 4, InSync: false})
	hook := &logCapture{}
	logger.AddHook(hook)

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false)

	if ok {
		t.Fatalf("задача выгрузки создана после коммита: %+v", task)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1", len(updates))
	}
	if u := updates[0]; u.flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync || u.size != 18 {
		t.Errorf("Update = {size:%d flags:0x%x}, ожидается {18, DEHYDRATE|MARK_IN_SYNC}", u.size, u.flags)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); pending {
		t.Error("запись регистра не снята принудительным коммитом")
	}
	if n := hook.count("fetch-commit-ok point=close mode=force"); n != 1 {
		t.Errorf("маркер fetch-commit-ok point=close mode=force: %d, ожидается 1", n)
	}
}

// TestCloseCommitNoSignatureSkipped — спека «Закрытие без признака отката»:
// не in-sync и на диске не S_p — Update нет, fetch-commit-skipped, запись
// остаётся, close обрабатывается как раньше (правка пользователя, R3).
func TestCloseCommitNoSignatureSkipped(t *testing.T) {
	p, _, store, fstore, _, local := closeCommitFixture(t, 4, 18, 18, placeholderFacts{Declared: 4, InSync: false})
	hook := &logCapture{}
	logger.AddHook(hook)
	store.setStandard(local, cfapi.InSyncStateNotInSync) // классификация после skip

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false)

	if !ok {
		t.Fatal("задача выгрузки не создана (close обрабатывается как раньше)")
	}
	if task.fsPath != "/cc.txt" {
		t.Errorf("task.fsPath = %q, ожидается /cc.txt", task.fsPath)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (UpdatePlaceholderByPath не вызывается)", n)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); !pending {
		t.Error("запись регистра снята при skip (должна остаться для гвара)")
	}
	if n := hook.count("fetch-commit-skipped point=close reason=no-signature"); n != 1 {
		t.Errorf("маркер fetch-commit-skipped reason=no-signature: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-ok"); n != 0 {
		t.Errorf("маркер fetch-commit-ok при skip: %d, ожидается 0", n)
	}
}

// TestCloseCommitPinnedSkipped — спека «Pinned плейсхолдер» (Q9): Update нет,
// fetch-commit-skipped reason=pinned, запись остаётся.
func TestCloseCommitPinnedSkipped(t *testing.T) {
	p, _, store, fstore, _, local := closeCommitFixture(t, 4, 18, 4, placeholderFacts{Declared: 4, InSync: true, Pinned: true})
	hook := &logCapture{}
	logger.AddHook(hook)
	store.setStandard(local, cfapi.InSyncStateInSync) // классификация после skip: in sync -> ignore

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false)

	if ok {
		t.Fatalf("задача выгрузки создана для in-sync записи: %+v", task)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (pinned не коммитится)", n)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); !pending {
		t.Error("запись регистра снята при pinned-пропуске")
	}
	if n := hook.count("fetch-commit-skipped point=close reason=pinned"); n != 1 {
		t.Errorf("маркер fetch-commit-skipped reason=pinned: %d, ожидается 1", n)
	}
}

// TestCloseCommitBackendErrorKeepsRecord — спека «Ошибка на закрытии»:
// свежую backend-запись прочитать не удалось — fetch-commit-failed, запись
// остаётся, close обрабатывается как раньше (страховка — гвард runIngest).
func TestCloseCommitBackendErrorKeepsRecord(t *testing.T) {
	p, _, store, fstore, _, local := closeCommitFixture(t, 4, 18, 4, placeholderFacts{Declared: 4, InSync: true})
	store.setStandard(local, cfapi.InSyncStateNotInSync)
	hook := &logCapture{}
	logger.AddHook(hook)
	// Отказ листера — первая же попытка List в backendEntryStat коммита.
	lister := p.backend.(*fakeBackend)
	lister.mu.Lock()
	lister.failNum = 1 << 30
	lister.mu.Unlock()

	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false); !ok {
		t.Fatal("задача выгрузки не создана при отказе коммита")
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (коммит не состоялся)", n)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); !pending {
		t.Error("запись регистра снята при отказавшем коммите")
	}
	if n := hook.count("fetch-commit-failed point=close reason=backend"); n != 1 {
		t.Errorf("маркер fetch-commit-failed reason=backend: %d, ожидается 1", n)
	}
}

// TestCloseCommitSuspectQueuesUpload — T3 (spec «Успешный коммит гидрации
// при признаке», change cfapi-close-sign-post): путь в регистре, признак
// нетрекнутой правки (modified=15, same-size правка в ходе сессии
// гидрации) читается ДО коммита, успешный коммит (verify) задачу НЕ гасит —
// провал к классификации, где правило одно. Мутации — ровно Update коммита;
// единственный List — stat коммита (классификация и постановка backend не
// читают).
func TestCloseCommitSuspectQueuesUpload(t *testing.T) {
	p, _, store, fstore, _, local := closeCommitFixture(t, 4, 18, 4, placeholderFacts{Declared: 4, InSync: true})
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setModified(t, local, 15)
	lister := p.backend.(*fakeBackend)
	hook := &logCapture{}
	logger.AddHook(hook)

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false)

	if !ok {
		t.Fatal("задача выгрузки не создана: успешный коммит проглотил признак")
	}
	if task.fsPath != "/cc.txt" {
		t.Errorf("task.fsPath = %q, ожидается /cc.txt", task.fsPath)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1 (ровно коммит; классификация мутаций не вводит)", len(updates))
	}
	if u := updates[0]; u.flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagVerifyInSync {
		t.Errorf("Update flags = 0x%x, ожидается DEHYDRATE|VERIFY_IN_SYNC (verify-коммит)", u.flags)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); pending {
		t.Error("запись регистра не снята успешным коммитом")
	}
	if n := hook.count("fetch-commit-ok point=close mode=verify"); n != 1 {
		t.Errorf("маркер fetch-commit-ok point=close mode=verify: %d, ожидается 1 (коммит был до постановки)", n)
	}
	// Единственный List — backendEntryStat коммита: pre-check и классификация
	// после провала ходят только в istore (R2-прецедент цел).
	if n := lister.listCalls(); n != 1 {
		t.Errorf("List вызовов = %d, ожидается 1 (только stat коммита)", n)
	}
}

// TestCloseCommitNoSignatureSuspectQueuesUpload — T4 (spec «Незавершённый
// коммит гидрации при признаке», change cfapi-close-sign-post): коммит не
// выполнен (нет сигнатуры отката), состояние плейсхолдера in sync с
// ModifiedDataSize больше нуля — задача выгрузки поставлена, ignore не
// применялся (preSuspect сработал бы и при commit=true — правило одно).
func TestCloseCommitNoSignatureSuspectQueuesUpload(t *testing.T) {
	p, _, store, fstore, _, local := closeCommitFixture(t, 4, 18, 18, placeholderFacts{Declared: 4, InSync: false})
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setModified(t, local, 15)
	lister := p.backend.(*fakeBackend)
	hook := &logCapture{}
	logger.AddHook(hook)

	task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false)

	if !ok {
		t.Fatal("задача выгрузки не создана: ignore применился вопреки признаку")
	}
	if task.fsPath != "/cc.txt" {
		t.Errorf("task.fsPath = %q, ожидается /cc.txt", task.fsPath)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (коммит не состоялся)", n)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); !pending {
		t.Error("запись регистра снята при skip (должна остаться для гвара)")
	}
	if n := hook.count("fetch-commit-skipped point=close reason=no-signature"); n != 1 {
		t.Errorf("маркер fetch-commit-skipped reason=no-signature: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-ok"); n != 0 {
		t.Errorf("маркер fetch-commit-ok при skip: %d, ожидается 0", n)
	}
	// Постановка без обращения к backend: единственный List — stat коммита.
	if n := lister.listCalls(); n != 1 {
		t.Errorf("List вызовов = %d, ожидается 1 (только stat коммита)", n)
	}
}

// TestCloseCommitCleanReaderIgnored — T5 (spec «Закрытие, плейсхолдер
// остался in-sync», оговорка дельты, change cfapi-close-sign-post):
// коммит успешен и признака нет (modified=0 явно — чистая гидрация
// читателя) — прежний исход «in sync -> ignore», задача не создаётся
// (якорь негатива Pending-пути).
func TestCloseCommitCleanReaderIgnored(t *testing.T) {
	p, _, store, fstore, _, local := closeCommitFixture(t, 4, 18, 4, placeholderFacts{Declared: 4, InSync: true})
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setModified(t, local, 0)
	hook := &logCapture{}
	logger.AddHook(hook)

	if task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 555}, false); ok {
		t.Fatalf("задача выгрузки создана без признака: %+v", task)
	}
	if n := len(fstore.updateCalls()); n != 1 {
		t.Errorf("Update вызовов = %d, ожидается 1 (коммит состоял)", n)
	}
	if _, pending := p.needsResize.Pending("/cc.txt"); pending {
		t.Error("запись регистра не снята успешным коммитом")
	}
	if n := hook.count("fetch-commit-ok point=close mode=verify"); n != 1 {
		t.Errorf("маркер fetch-commit-ok point=close mode=verify: %d, ожидается 1", n)
	}
}

// TestCloseSeriesSuspectCoalescesToOneTask — T6 (идемпотентность, change
// cfapi-close-sign-post): серия close одного пути с признаком сливается
// коалисером в ОДНУ задачу; после исхода (признак снят — modified=0,
// как после доводки воркером) новые close задач не создают.
func TestCloseSeriesSuspectCoalescesToOneTask(t *testing.T) {
	p, _, store, _, _, _ := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
	p.backend = lister
	local := filepath.Join(p.root, "t6.txt")
	if err := os.WriteFile(local, patternBytes(23), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateInSync)
	store.setModified(t, local, 15)
	clock := newFakeClock(time.Unix(0, 0))
	db := newIngestDebouncer(2*time.Second, clock)
	p.ingestDb = db
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		db.run(ctx, stop)
	}()
	defer func() {
		close(stop)
		<-done
	}()
	router := func() {
		// Путь роутера CloseCompletion (ingest.go): классификация → db.submit.
		if task, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false); ok {
			db.submit(task)
		}
	}

	router()
	router()
	router()
	waitFor(t, func() bool { return db.Received() == 3 })
	clock.advance(2 * time.Second)
	waitFor(t, func() bool { return db.FiredConsumed() == 1 })
	if got := recvTask(t, db.out); got.fsPath != "/t6.txt" {
		t.Fatalf("задание = %+v, ожидается /t6.txt", got)
	}
	assertNoTask(t, db.out) // серия из трёх close слилась в одну задачу

	// Исход (воркер довёл до выгрузки/сброса): признак снят — дальнейшие
	// close задач не создают (in-sync без признака — прежний ignore).
	store.setModified(t, local, 0)
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local}, false); ok {
		t.Fatal("после исхода создана новая задача (признак должен быть снят)")
	}
	assertNoTask(t, db.out)
	if n := lister.listCalls(); n != 0 {
		t.Errorf("классификация обратилась к backend %d раз, ожидается 0", n)
	}
}

// --- Гвард размера перед выгрузкой (change cfapi-fetch-hydration-commitment,
// --- задачи 5.1/5.3).

// backendOpsOnly — операции backend из журнала (без insync/insync-state
// фиксаций istore): инвариант гвара/коммита — backend не трогается.
func backendOpsOnly(ops []string) []string {
	var out []string
	for _, op := range ops {
		switch strings.SplitN(op, ":", 2)[0] {
		case "create", "open", "write", "truncate", "flush", "delete", "rmdir", "rename", "mkdir":
			out = append(out, op)
		}
	}
	return out
}

// guardTaskFixture — провайдер и задача выгрузки для сценариев гвара:
// локальный файл размером localSize с mtime = базовый + mtimeDeltaSec,
// backend-запись backendSize в листере (backendSize <= 0 — записи нет),
// факты плейсхолдера и STANDARD-состояние inSync. Регистр — вызывающий.
func guardTaskFixture(t *testing.T, localSize, backendSize, mtimeDeltaSec int64, inSync bool, facts placeholderFacts) (*Provider, *fakeIngestBackend, *fakeIngestStore, *fakeStore, *opLog, ingestTask) {
	t.Helper()
	p, backend, store, fstore, _, log := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{}}
	p.backend = lister
	local := filepath.Join(p.root, "g.txt")
	if err := os.WriteFile(local, patternBytes(int(localSize)), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mt := time.Unix(1700000100+mtimeDeltaSec, 0)
	if err := os.Chtimes(local, mt, mt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if backendSize > 0 {
		gatePrimeLister(lister, "/", BackendEntry{Name: "g.txt", Inode: 666, Size: backendSize, MtimeSec: 1700000100, MtimeNsec: 0})
	}
	store.setFacts(local, facts)
	if inSync {
		store.setStandard(local, cfapi.InSyncStateInSync)
	} else {
		store.setStandard(local, cfapi.InSyncStateNotInSync)
	}
	task := ingestTask{fsPath: "/g.txt", local: local, key: "/g.txt"}
	return p, backend, store, fstore, log, task
}

// TestUploadGuardRefusesLocalNewerEcho — сценарий E12 (design.md, поток
// «Платформа сняла in-sync, откат после закрытия»): запись (4, 18), локаль 4
// (localNewer — in-sync гейт расходится и сбрасывает), бэкенд 18. Гвард
// отказывает: тела нет, записей backend нет, ремонт Update с
// Dehydrate|MarkInSync, запись регистра снята, задача завершена без повтора.
func TestUploadGuardRefusesLocalNewerEcho(t *testing.T) {
	p, _, _, fstore, log, task := guardTaskFixture(t, 4, 18, 10, true, placeholderFacts{Declared: 4, InSync: true})
	p.needsResize.Record("/g.txt", 4, 18)
	opsBefore := len(log.snapshot())
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v (отказ гвара завершает задачу без ошибки)", err)
	}
	if backendOps := backendOpsOnly(log.snapshot()[opsBefore:]); len(backendOps) != 0 {
		t.Errorf("операций backend = %d, ожидается 0 (бэкенд не трогается): %v", len(backendOps), backendOps)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1 (ремонт)", len(updates))
	}
	if u := updates[0]; u.path != task.local || u.size != 18 || u.flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync {
		t.Errorf("ремонт = {path:%q size:%d flags:0x%x}, ожидается {%q 18 DEHYDRATE|MARK_IN_SYNC}", u.path, u.size, u.flags, task.local)
	}
	if _, pending := p.needsResize.Pending("/g.txt"); pending {
		t.Error("запись регистра не снята успешным ремонтом")
	}
	if n := hook.count("upload-guard-refused reason=hydration-echo"); n != 1 {
		t.Errorf("маркер upload-guard-refused: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-ok point=guard mode=force"); n != 1 {
		t.Errorf("маркер fetch-commit-ok point=guard: %d, ожидается 1", n)
	}
}

// TestUploadGuardRefusesBackendNewerEcho — тот же исход при вердикте
// backendNewer (mtime локали старее бэкенда): гвард опирается на запись
// регистра, а не на вердикт сверки свежести (D4).
func TestUploadGuardRefusesBackendNewerEcho(t *testing.T) {
	p, _, _, fstore, log, task := guardTaskFixture(t, 4, 18, -10, false, placeholderFacts{Declared: 4, InSync: false})
	p.needsResize.Record("/g.txt", 4, 18)
	opsBefore := len(log.snapshot())
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if backendOps := backendOpsOnly(log.snapshot()[opsBefore:]); len(backendOps) != 0 {
		t.Errorf("операций backend = %d, ожидается 0 (бэкенд не трогается): %v", len(backendOps), backendOps)
	}
	if n := len(fstore.updateCalls()); n != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1 (ремонт)", n)
	}
	if n := hook.count("upload-guard-refused reason=hydration-echo"); n != 1 {
		t.Errorf("маркер upload-guard-refused: %d, ожидается 1", n)
	}
}

// TestUploadGuardNoRecordUploadsAsBefore — (4, 18, без записи, localNewer):
// выгрузка как раньше — запись backend пишется (эхо без регистрации не
// ловится, Q2 — узкий гвард).
func TestUploadGuardNoRecordUploadsAsBefore(t *testing.T) {
	p, backend, _, fstore, log, task := guardTaskFixture(t, 4, 18, 10, true, placeholderFacts{Declared: 4, InSync: true})
	// backend-фейк: существующая запись 18 байт — перезапись поверх (EEXIST).
	backend.mu.Lock()
	backend.files["/g.txt"] = patternBytes(18)
	backend.mu.Unlock()
	opsBefore := len(log.snapshot())
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	kinds := log.kinds()[opsBefore:]
	seen := map[string]bool{}
	for _, k := range kinds {
		seen[k] = true
	}
	if !seen["create"] && !seen["open"] {
		t.Errorf("выгрузка не состоялась: операции %v", kinds)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (ремонта нет)", n)
	}
	if n := hook.count("upload-guard-refused"); n != 0 {
		t.Errorf("маркер upload-guard-refused без записи регистра: %d, ожидается 0", n)
	}
}

// TestUploadGuardOtherSizesProceed — (18, 18) и (20, 18) с записью (4, 18),
// запись бэкенда отсутствует и отказ stat бэкенда — выгрузка как раньше
// (равные размеры не блокируются, Q6).
func TestUploadGuardOtherSizesProceed(t *testing.T) {
	cases := []struct {
		name            string
		localSize       int64
		backendListSize int64 // 0 — записи в листере нет
		failLister      bool
	}{
		{name: "equal sizes", localSize: 18, backendListSize: 18},
		{name: "local bigger", localSize: 20, backendListSize: 18},
		{name: "backend entry missing", localSize: 4, backendListSize: 0},
		{name: "backend stat failed", localSize: 4, backendListSize: 18, failLister: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, _, fstore, log, task := guardTaskFixture(t, tc.localSize, tc.backendListSize, 0, false, placeholderFacts{Declared: 4, InSync: false})
			p.needsResize.Record("/g.txt", 4, 18)
			backend.mu.Lock()
			backend.files["/g.txt"] = patternBytes(18)
			backend.mu.Unlock()
			if tc.failLister {
				lister := p.backend.(*fakeBackend)
				lister.mu.Lock()
				lister.failNum = 1 << 30
				lister.mu.Unlock()
			}
			opsBefore := len(log.snapshot())
			hook := &logCapture{}
			logger.AddHook(hook)

			if err := p.runIngest(context.Background(), task); err != nil {
				t.Fatalf("runIngest: %v", err)
			}
			kinds := log.kinds()[opsBefore:]
			seen := map[string]bool{}
			for _, k := range kinds {
				seen[k] = true
			}
			if !seen["create"] && !seen["open"] {
				t.Errorf("выгрузка не состоялась: операции %v", kinds)
			}
			// Ремонта гвара нет: Update с Dehydrate|MarkInSync не выполняется
			// (Update финализации — Dehydrate|VerifyInSync — допустим: 4a
			// приводит declared к выгруженной версии).
			for _, u := range fstore.updateCalls() {
				if u.flags == cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync {
					t.Errorf("ремонт гвара выполнен: {path:%q size:%d}", u.path, u.size)
				}
			}
			if n := hook.count("upload-guard-refused"); n != 0 {
				t.Errorf("маркер upload-guard-refused: %d, ожидается 0", n)
			}
		})
	}
}

// TestUploadGuardPinnedSkipsRepair — Q9: отказ гвара есть, ремонта нет,
// запись регистра остаётся.
func TestUploadGuardPinnedSkipsRepair(t *testing.T) {
	p, _, _, fstore, log, task := guardTaskFixture(t, 4, 18, 0, false, placeholderFacts{Declared: 4, InSync: false, Pinned: true})
	p.needsResize.Record("/g.txt", 4, 18)
	opsBefore := len(log.snapshot())
	hook := &logCapture{}
	logger.AddHook(hook)

	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if backendOps := backendOpsOnly(log.snapshot()[opsBefore:]); len(backendOps) != 0 {
		t.Errorf("операций backend = %d, ожидается 0 (бэкенд не трогается): %v", len(backendOps), backendOps)
	}
	if n := len(fstore.updateCalls()); n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (pinned не ремонтируется)", n)
	}
	if _, pending := p.needsResize.Pending("/g.txt"); !pending {
		t.Error("запись регистра снята при pinned-пропуске (должна остаться)")
	}
	if n := hook.count("upload-guard-refused reason=hydration-echo"); n != 1 {
		t.Errorf("маркер upload-guard-refused: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-skipped point=guard reason=pinned"); n != 1 {
		t.Errorf("маркер fetch-commit-skipped reason=pinned: %d, ожидается 1", n)
	}
}

// TestUploadSizeGuardTable — таблица решений чистой функции uploadSizeGuard
// (design.md, тест-контракт).
func TestUploadSizeGuardTable(t *testing.T) {
	cases := []struct {
		name       string
		local      int64
		backend    int64
		pending    needsResizeEntry
		hasPending bool
		want       uploadGuardDecision
	}{
		{name: "echo signature", local: 4, backend: 18, pending: needsResizeEntry{Declared: 4, Backend: 18}, hasPending: true, want: uploadRefuseHydrationEcho},
		{name: "no pending record", local: 4, backend: 18, hasPending: false, want: uploadProceed},
		{name: "local size differs", local: 5, backend: 18, pending: needsResizeEntry{Declared: 4, Backend: 18}, hasPending: true, want: uploadProceed},
		{name: "backend size differs", local: 4, backend: 20, pending: needsResizeEntry{Declared: 4, Backend: 18}, hasPending: true, want: uploadProceed},
		{name: "equal sizes", local: 18, backend: 18, pending: needsResizeEntry{Declared: 4, Backend: 18}, hasPending: true, want: uploadProceed},
		{name: "local bigger", local: 20, backend: 18, pending: needsResizeEntry{Declared: 4, Backend: 18}, hasPending: true, want: uploadProceed},
		{name: "zero sizes", local: 0, backend: 0, pending: needsResizeEntry{Declared: 0, Backend: 0}, hasPending: true, want: uploadProceed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := uploadSizeGuard(tc.local, tc.backend, tc.pending, tc.hasPending); got != tc.want {
				t.Errorf("uploadSizeGuard(%d, %d, %+v, %v) = %v, ожидается %v", tc.local, tc.backend, tc.pending, tc.hasPending, got, tc.want)
			}
		})
	}
}

// --- Приведение объявленного размера после выгрузки (fix origin E12,
// --- change cfapi-fetch-hydration-commitment, задача 4a.3).

// TestFinalizeDeclaredFixed — спека «Объявленный размер устарел»: полный
// прогон выгрузки поверх существующей записи (placeholder-ветка финализации)
// — после SetInSync Update с метаданными выгруженной версии и
// Dehydrate|VerifyInSync, маркер finalize-declared-fixed.
func TestFinalizeDeclaredFixed(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	backend.mu.Lock()
	backend.files["/fd.txt"] = patternBytes(4) // существующая запись — EEXIST -> OpenWrite
	backend.mu.Unlock()
	local := filepath.Join(p.root, "fd.txt")
	if err := os.WriteFile(local, patternBytes(10), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	mt := time.Unix(1700000100, 500000000)
	if err := os.Chtimes(local, mt, mt); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateNotInSync)
	store.setFacts(local, placeholderFacts{Declared: 4, InSync: false})
	hook := &logCapture{}
	logger.AddHook(hook)

	task := ingestTask{fsPath: "/fd.txt", local: local, key: "/fd.txt"}
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 {
		t.Fatalf("Update вызовов = %d, ожидается 1 (приведение declared)", len(updates))
	}
	u := updates[0]
	if u.path != local || u.size != 10 || u.flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagVerifyInSync {
		t.Errorf("Update = {path:%q size:%d flags:0x%x}, ожидается {%q 10 DEHYDRATE|VERIFY_IN_SYNC}", u.path, u.size, u.flags, local)
	}
	if n := hook.count("finalize-declared-fixed"); n != 1 {
		t.Errorf("маркер finalize-declared-fixed: %d, ожидается 1", n)
	}
	if n := hook.count("finalize-declared-failed"); n != 0 {
		t.Errorf("маркер finalize-declared-failed на успехе: %d, ожидается 0", n)
	}
}

// TestFinalizeDeclaredActualSkips — спека «Объявленный размер актуален»:
// declared равен размеру выгруженной версии — Update нет, поведение как
// раньше.
func TestFinalizeDeclaredActualSkips(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	backend.mu.Lock()
	backend.files["/fd.txt"] = patternBytes(4)
	backend.inodes["/fd.txt"] = 42
	backend.mu.Unlock()
	local := filepath.Join(p.root, "fd.txt")
	if err := os.WriteFile(local, patternBytes(10), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setFacts(local, placeholderFacts{Declared: 10, InSync: true})
	updatesBefore := len(fstore.updateCalls())

	if completed, err := p.finalizeIngest(context.Background(), ingestTask{fsPath: "/fd.txt", local: local, key: "/fd.txt"}, true, 42, 10, time.Unix(1700000100, 0), nil); err != nil || !completed {
		t.Fatalf("finalizeIngest = (%v, %v), ожидается (true, nil)", completed, err)
	}
	if n := len(fstore.updateCalls()) - updatesBefore; n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (declared актуален)", n)
	}
}

// TestFinalizeDeclaredStaleKeeps — спека «Файл изменён после выгрузки»:
// declared устарел, но размер на диске не равен выгруженной версии —
// finalize-declared-stale, Update нет (правка донесётся следующим close).
func TestFinalizeDeclaredStaleKeeps(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	backend.mu.Lock()
	backend.files["/fd.txt"] = patternBytes(4)
	backend.inodes["/fd.txt"] = 42
	backend.mu.Unlock()
	local := filepath.Join(p.root, "fd.txt")
	if err := os.WriteFile(local, patternBytes(18), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setFacts(local, placeholderFacts{Declared: 4, InSync: true})
	hook := &logCapture{}
	logger.AddHook(hook)
	updatesBefore := len(fstore.updateCalls())

	completed, err := p.finalizeIngest(context.Background(), ingestTask{fsPath: "/fd.txt", local: local, key: "/fd.txt"}, true, 42, 10, time.Unix(1700000100, 0), nil)
	if err != nil || !completed {
		t.Fatalf("finalizeIngest = (%v, %v), ожидается (true, nil) (SetInSync состоялся, snap не задан)", completed, err)
	}
	if n := len(fstore.updateCalls()) - updatesBefore; n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (файл изменён)", n)
	}
	if n := hook.count("finalize-declared-stale reason=changed"); n != 1 {
		t.Errorf("маркер finalize-declared-stale: %d, ожидается 1", n)
	}
}

// TestFinalizeDeclaredFailedAsBefore — спека «Ошибка приведения»: отказ
// чтения фактов плейсхолдера — finalize-declared-failed, финализация
// завершается как раньше (in-sync установлен, контент выгружен).
func TestFinalizeDeclaredFailedAsBefore(t *testing.T) {
	p, backend, store, fstore, _, _ := newIngestTestProvider(t)
	backend.mu.Lock()
	backend.files["/fd.txt"] = patternBytes(4)
	backend.inodes["/fd.txt"] = 42
	backend.mu.Unlock()
	local := filepath.Join(p.root, "fd.txt")
	if err := os.WriteFile(local, patternBytes(10), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.mu.Lock()
	store.factsErr = errFake("fake: state query failed")
	store.mu.Unlock()
	hook := &logCapture{}
	logger.AddHook(hook)
	updatesBefore := len(fstore.updateCalls())

	if completed, err := p.finalizeIngest(context.Background(), ingestTask{fsPath: "/fd.txt", local: local, key: "/fd.txt"}, true, 42, 10, time.Unix(1700000100, 0), nil); err != nil || !completed {
		t.Fatalf("finalizeIngest = (%v, %v), ожидается (true, nil) (SetInSync состоялся)", completed, err)
	}
	if n := len(fstore.updateCalls()) - updatesBefore; n != 0 {
		t.Errorf("Update вызовов = %d, ожидается 0 (приведение не состоялось)", n)
	}
	if n := hook.count("finalize-declared-failed"); n != 1 {
		t.Errorf("маркер finalize-declared-failed: %d, ожидается 1", n)
	}
	// Поведение как раньше: SetInSync выполнен, задача завершена успешно.
	if n := len(store.setSyncs); n != 1 {
		t.Errorf("SetInSync = %d, ожидается 1 (финализация дошла до in-sync)", n)
	}
}

// TestFetchHydrationCommitChain — сквозной юнит цепочки (задача 4b.1,
// design.md потоки): FETCH (объявлен 4, бэкенд 18, in-sync) → регистр →
// закрытие в обоих состояниях (in-sync — verify-коммит; no-signature —
// запись переживает close) → задача (L=4, B=18) → бэкенд-фейк без записей,
// ремонт вызван (гвард).
func TestFetchHydrationCommitChain(t *testing.T) {
	p, _, store, fstore, _, log := newIngestTestProvider(t)
	lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {{Name: "chain.bin", Inode: 7, Size: 18, MtimeSec: 1700000100, MtimeNsec: 0}}}}
	p.backend = lister
	p.fbackend = &fakeFetchBackend{files: map[string][]byte{"/chain.bin": patternBytes(18)}}
	if err := p.idx.Put(7, "/chain.bin"); err != nil {
		t.Fatalf("idx.Put: %v", err)
	}
	local := filepath.Join(p.root, "chain.bin")
	if err := os.WriteFile(local, patternBytes(4), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	store.setFacts(local, placeholderFacts{Declared: 4, InSync: true})
	hook := &logCapture{}
	logger.AddHook(hook)
	task := ingestTask{fsPath: "/chain.bin", local: local, key: "/chain.bin"}

	// --- Фаза 1: FETCH-проба пишет запись; close при оставшемся in-sync —
	// verify-коммит метаданными backend, задача выгрузки не создаётся.
	// Проба асинхронна (change cfapi-delete-fetch-terminal, задача 2.1):
	// запись появляется после передачи ответа — тест дожидается её.
	job := fetchJob(7, 0, 18)
	job.Path = local
	handleFetchData(context.Background(), p, job)
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending("/chain.bin")
		return ok
	})
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 7}, false); ok {
		t.Fatal("задача создана после verify-коммита закрытия")
	}
	updates := fstore.updateCalls()
	if len(updates) != 1 || updates[0].flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagVerifyInSync || updates[0].size != 18 {
		t.Fatalf("коммит закрытия = %+v, ожидается {size:18, DEHYDRATE|VERIFY_IN_SYNC}", updates)
	}
	if _, ok := p.needsResize.Pending("/chain.bin"); ok {
		t.Fatal("запись регистра не снята коммитом закрытия")
	}

	// Модель платформы после verify-коммита: диск приведён к declared 18 с
	// метаданными backend. Задача, вставшая в очередь до коммита, завершается
	// пропуском (in-sync, версии равны) — бэкенд не трогается.
	if err := os.Truncate(local, 18); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	mtB := time.Unix(1700000100, 0)
	if err := os.Chtimes(local, mtB, mtB); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	store.setStandard(local, cfapi.InSyncStateInSync)
	opsBefore := len(log.snapshot())
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest (фаза 1): %v", err)
	}
	if backendOps := backendOpsOnly(log.snapshot()[opsBefore:]); len(backendOps) != 0 {
		t.Errorf("фаза 1: операций backend = %d, ожидается 0: %v", len(backendOps), backendOps)
	}

	// --- Фаза 2: FETCH снова — при FETCH плейсхолдер ещё in-sync (запись
	// заводится); к закрытию платформа сняла in-sync; close видит on-disk
	// 18 != S_p — skip; после закрытия платформа откатывает диск к 4;
	// задача (L=4, B=18) отказывается гвардом, ремонт вызван, бэкенд не
	// тронут.
	store.setFacts(local, placeholderFacts{Declared: 4, InSync: true})
	job2 := fetchJob(7, 0, 18)
	job2.Path = local
	handleFetchData(context.Background(), p, job2)
	waitFor(t, func() bool {
		_, ok := p.needsResize.Pending("/chain.bin")
		return ok
	}) // повторный FETCH перезавёл запись (проба асинхронна)
	if err := os.WriteFile(local, patternBytes(18), 0o644); err != nil {
		t.Fatalf("write 18: %v", err)
	}
	// Платформа сняла in-sync к моменту закрытия (STANDARD-состояние и факт).
	store.setStandard(local, cfapi.InSyncStateNotInSync)
	store.setFacts(local, placeholderFacts{Declared: 4, InSync: false})
	updatesBefore := len(fstore.updateCalls())
	if _, ok := p.classifyNotifyClose(context.Background(), &cfapi.NotifyFileCloseCompletionJob{Path: local, FileID: 7}, false); !ok {
		t.Fatal("задача не создана при no-signature закрытии (обработка как раньше)")
	}
	if n := len(fstore.updateCalls()) - updatesBefore; n != 0 {
		t.Errorf("Update при no-signature закрытии = %d, ожидается 0", n)
	}
	if _, ok := p.needsResize.Pending("/chain.bin"); !ok {
		t.Fatal("запись регистра снята при no-signature закрытии")
	}
	if err := os.Truncate(local, 4); err != nil { // откат платформы к S_p
		t.Fatalf("truncate back: %v", err)
	}
	opsBefore = len(log.snapshot())
	if err := p.runIngest(context.Background(), task); err != nil {
		t.Fatalf("runIngest (фаза 2): %v", err)
	}
	if backendOps := backendOpsOnly(log.snapshot()[opsBefore:]); len(backendOps) != 0 {
		t.Errorf("фаза 2: операций backend = %d, ожидается 0 (эхо не выгружено): %v", len(backendOps), backendOps)
	}
	repair := fstore.updateCalls()[updatesBefore:]
	if len(repair) != 1 || repair[0].size != 18 || repair[0].flags != cfapi.UpdateFlagDehydrate|cfapi.UpdateFlagMarkInSync {
		t.Fatalf("ремонт = %+v, ожидается {size:18, DEHYDRATE|MARK_IN_SYNC}", repair)
	}
	if _, ok := p.needsResize.Pending("/chain.bin"); ok {
		t.Error("запись регистра не снята ремонтом гвара")
	}
	// Цепочка маркеров (M1-M2): проба → коммит close (verify) → skip → гвард.
	// Маркеры пробы асинхронны — дожидаемся обоих.
	waitFor(t, func() bool { return hook.count("fetch-mismatch") == 2 })
	if n := hook.count("fetch-commit-ok point=close mode=verify"); n != 1 {
		t.Errorf("fetch-commit-ok point=close mode=verify: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-skipped point=close reason=no-signature"); n != 1 {
		t.Errorf("fetch-commit-skipped reason=no-signature: %d, ожидается 1", n)
	}
	if n := hook.count("upload-guard-refused reason=hydration-echo"); n != 1 {
		t.Errorf("upload-guard-refused: %d, ожидается 1", n)
	}
	if n := hook.count("fetch-commit-ok point=guard mode=force"); n != 1 {
		t.Errorf("fetch-commit-ok point=guard mode=force: %d, ожидается 1", n)
	}
}

// TestBackendPathCaseStrictDouble — T0 (change fix-cfapi-backend-path-case,
// задача 5.1): двойники backend строгие exact-match — фиксируется
// регистрозависимая модель: List по lower-каталогу не отвечает записями
// (каталог с регистром backend не матчится), Open/Delete lower-путей —
// not found, объект под фактическим регистром цел. Впервые даёт негативное
// покрытие регистра: маскировки регистра-промаха двойником нет.
func TestBackendPathCaseStrictDouble(t *testing.T) {
	log := &opLog{}
	backend := newFakeIngestBackend(log)
	backend.mu.Lock()
	backend.dirs["/00PRODUCTION"] = true
	backend.inodes["/00PRODUCTION"] = 2
	backend.files["/00PRODUCTION/data.bin"] = []byte("payload")
	backend.inodes["/00PRODUCTION/data.bin"] = 5
	backend.mu.Unlock()

	if f, eno := backend.OpenWrite(nil, "/00production/data.bin"); eno != syscall.ENOENT || f != nil {
		t.Errorf("OpenWrite lower = (%v, %v), ожидается (nil, ENOENT)", f, eno)
	}
	if eno := backend.Delete(nil, "/00production/data.bin"); eno != syscall.ENOENT {
		t.Errorf("Delete lower = %v, ожидается ENOENT", eno)
	}
	if got := string(backend.content("/00PRODUCTION/data.bin")); got != "payload" {
		t.Errorf("объект повреждён строгой моделью: %q", got)
	}

	lister := &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "00PRODUCTION", Inode: 2, IsDir: true}},
	}}
	if entries, err := lister.List(context.Background(), "/00production"); err == nil || len(entries) != 0 {
		t.Errorf("List lower = (%v, %v), ожидается (пусто, ошибка нет-каталога)", entries, err)
	}
	entries, err := lister.List(context.Background(), "/")
	if err != nil || len(entries) != 1 || entries[0].Name != "00PRODUCTION" {
		t.Errorf("List verbatim = (%v, %v), ожидается [00PRODUCTION]", entries, err)
	}
}

// --- change fix-cfapi-replay-idempotency: намерение выгрузки (группа 2),
// --- квитанция полноты источника (группа 3), гвард регресса (группа 4.1) ---

// TestRunIngestIntentAckedOnSuccess — задача 2.2 (сценарий «Успешная
// выгрузка»): после успешной финализации операции OpUpload пути в журнале
// нет и строки этого ключа в файле нет (инвариант I-2, рестарт нейтрален).
func TestRunIngestIntentAckedOnSuccess(t *testing.T) {
	p, backend, _, fstore, idx, j, _, _ := newJournalTestProvider(t)
	local := filepath.Join(p.root, "intent-ok.txt")
	data := patternBytes(128)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/intent-ok.txt", local: local, key: "/intent-ok.txt"}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0 (намерение снято)", got)
	}
	if j.HasPending(OpUpload, "/intent-ok.txt") {
		t.Error("HasPending(OpUpload) истинен после успешной выгрузки")
	}
	if n := countJournalLines(t, j); n != 0 {
		t.Errorf("строк в файле журнала = %d, ожидается 0", n)
	}
	if got := backend.content("/intent-ok.txt"); !bytes.Equal(got, data) {
		t.Errorf("содержимое backend не совпало (%d байт)", len(got))
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1", n)
	}
	ino := backend.inodeOf("/intent-ok.txt")
	if ino == 0 {
		t.Fatal("выгрузка не дошла до backend")
	}
	if got, ok := idx.Path(ino); !ok || got != "/intent-ok.txt" {
		t.Errorf("idx.Path(%d) = (%q, %v), ожидается /intent-ok.txt", ino, got, ok)
	}
}

// TestRunIngestIntentLeftOnFailure — задача 2.2 (сценарий «Обрыв выгрузки»)
// и решение оркестратора 2026-12-18 (remove busy): при отказе Flush и при
// незавершённой замене (файл занят при удалении после Flush) операция
// ОСТАЁТСЯ в журнале с квитанцией; повтор по журналу доводит финализацию
// без записи данных в backend.
func TestRunIngestIntentLeftOnFailure(t *testing.T) {
	p, backend, _, fstore, _, j, log, _ := newJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}

	// Часть 1 (сценарий «Обрыв выгрузки»): отказ Flush — намерение остаётся.
	local := filepath.Join(p.root, "intent-fail.txt")
	data := patternBytes(128)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	backend.mu.Lock()
	backend.flushErr = syscall.EIO
	backend.mu.Unlock()
	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/intent-fail.txt", local: local, key: "/intent-fail.txt"}); !errors.Is(err, syscall.EIO) {
		t.Fatalf("runIngest = %v, ожидается EIO", err)
	}
	if got := j.Len(); got != 1 {
		t.Fatalf("Len журнала = %d, ожидается 1 (намерение остаётся при отказе)", got)
	}
	if !j.HasPending(OpUpload, "/intent-fail.txt") {
		t.Error("HasPending(OpUpload) ложен при отказавшей задаче")
	}
	if n := countJournalLines(t, j); n != 1 {
		t.Errorf("строк в файле = %d, ожидается 1", n)
	}

	// Часть 2 (remove busy): Flush успешен, квитанция записана, замена не
	// доведена (файл занят чужим хендлом без FILE_SHARE_DELETE) — намерение
	// с квитанцией остаётся: завершение — за replayer'ом (финализирующий
	// повтор без записи данных).
	p.backend = &fakeBackend{dirs: map[string][]BackendEntry{
		"/": {{Name: "intent-fail.txt", Inode: backend.inodeOf("/intent-fail.txt"), Size: int64(len(data)), MtimeSec: 1700000100, MtimeNsec: 0}},
	}}
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	h, herr := windows.CreateFile(path16, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if herr != nil {
		t.Skipf("не удалось взять читающий хендл без DELETE-share (окружение): %v", herr)
	}
	backend.mu.Lock()
	backend.flushErr = 0
	backend.mu.Unlock()
	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/intent-fail.txt", local: local, key: "/intent-fail.txt"}); err != nil {
		t.Fatalf("runIngest (remove busy) = %v, ожидается nil (Warn, намерение остаётся)", err)
	}
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("close holder handle: %v", err)
	}
	if n := hook.count("pending (file busy), content uploaded, will retry on next close/restart"); n != 1 {
		t.Errorf("строк Warn «pending (file busy)»: %d, ожидается 1", n)
	}
	op, ok := j.Pending(OpUpload, "/intent-fail.txt")
	if !ok {
		t.Fatal("намерение не осталось в журнале после незавершённой замены")
	}
	if !op.Flushed || op.Size != int64(len(data)) {
		t.Errorf("операция без квитанции: %+v (MarkFlushed должен был записать размер)", op)
	}
	if n := countJournalLines(t, j); n != 2 {
		t.Errorf("строк в файле = %d, ожидается 2 (строка намерения + строка квитанции)", n)
	}

	// Повтор по журналу — финализирующий: без Create/OpenWrite/Pwrite/
	// Truncate/Flush, замена доводится; операция снимается (Ack — в replayer'е,
	// здесь вручную).
	opsBefore := log.snapshot()
	convertsBefore := len(fstore.convertCalls())
	if err := p.executeUploadOp(context.Background(), op); err != nil {
		t.Fatalf("executeUploadOp (replay) = %v, ожидается nil", err)
	}
	if err := j.Ack(op); err != nil {
		t.Fatalf("Ack после повтора: %v", err)
	}
	for _, k := range log.snapshot()[len(opsBefore):] {
		if kind := strings.SplitN(k, ":", 2)[0]; kind == "create" || kind == "open" || kind == "write" || kind == "truncate" || kind == "flush" {
			t.Errorf("повтор с квитанцией записал данные в backend: %q", k)
		}
	}
	if n := len(fstore.convertCalls()) - convertsBefore; n != 1 {
		t.Errorf("конверсий при повторе = %d, ожидается 1 (замена доведена)", n)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0", got)
	}
	if n := countJournalLines(t, j); n != 0 {
		t.Errorf("строк в файле после повтора = %d, ожидается 0", n)
	}
	if got := backend.content("/intent-fail.txt"); !bytes.Equal(got, data) {
		t.Errorf("содержимое backend не сохранилось (%d байт)", len(got))
	}
}

// TestRunIngestCancelAfterCreateQueuesDelete — задача 2.4 (сценарий
// «Удаление источника после начала записи»): источник удалён после Create
// записи backend и до подтверждения версии — в журнале OpDelete с inode
// созданной записи, OpUpload пути нет; повтор executeDeleteOp удаляет запись
// с тем же inode и не трогает запись с другим inode.
func TestRunIngestCancelAfterCreateQueuesDelete(t *testing.T) {
	p, backend, _, _, _, j, log := notifyJournalTestProvider(t)
	local := filepath.Join(p.root, "cancel-create.txt")
	if err := os.WriteFile(local, patternBytes(64), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	wg := make(chan struct{})
	backend.mu.Lock()
	backend.writeGate = wg
	backend.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/cancel-create.txt", local: local, key: "/cancel-create.txt"})
	}()
	waitFor(t, func() bool { return containsKind(log, "create") })

	// Удаление источника в окне записи (REMOVED → отмена).
	p.handleLocalRemoved(local)
	close(wg)
	if err := <-done; err != nil {
		t.Fatalf("runIngest = %v, ожидается nil", err)
	}
	ops := j.Ops()
	if len(ops) != 1 || ops[0].Type != OpDelete || ops[0].Path != "/cancel-create.txt" {
		t.Fatalf("журнал = %+v, ожидается один delete /cancel-create.txt", ops)
	}
	createdIno := backend.inodeOf("/cancel-create.txt")
	if ops[0].Ino != createdIno {
		t.Errorf("op.Ino = %d, ожидается inode созданной записи %d", ops[0].Ino, createdIno)
	}
	for _, op := range ops {
		if op.Type == OpUpload {
			t.Errorf("OpUpload пути остался в журнале: %+v", op)
		}
	}

	// Повтор удаления: чужая запись (другой inode по пути) не трогается.
	// Содержимое чужой записи задаётся ЯВНО (ревью 1 MAJOR 3): задача могла
	// увидеть флаг отмены до первой порции — запись создана пустой; какие
	// байты в ней есть, не должно зависеть от гонки.
	if err := os.Remove(local); err != nil {
		t.Fatalf("remove local: %v", err)
	}
	backend.mu.Lock()
	backend.files["/cancel-create.txt"] = []byte("foreign partial data") // чужая запись с содержимым
	backend.inodes["/cancel-create.txt"] = createdIno + 100              // чужой inode
	backend.mu.Unlock()
	err := p.executeDeleteOp(context.Background(), ops[0])
	if !isPermanentOpError(err) {
		t.Fatalf("executeDeleteOp(чужой inode) = %v, ожидается перманентное снятие", err)
	}
	if got := backend.content("/cancel-create.txt"); len(got) == 0 {
		t.Error("чужая запись удалена по устаревшему inode")
	}

	// Запись с тем же inode — удаление доводится, журнал пуст (Ack — в
	// replayer'е, здесь вручную).
	backend.mu.Lock()
	backend.inodes["/cancel-create.txt"] = createdIno
	backend.mu.Unlock()
	if err := p.executeDeleteOp(context.Background(), ops[0]); err != nil {
		t.Fatalf("executeDeleteOp(свой inode) = %v, ожидается nil", err)
	}
	if err := j.Ack(ops[0]); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if got := backend.content("/cancel-create.txt"); len(got) != 0 {
		t.Error("созданная запись не удалена повтором по inode")
	}
	if len(j.Ops()) != 0 {
		t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
	}
}

// mutateOnWriteBackend — fakeIngestBackend, чьи Create/OpenWrite отдают
// файл с хуком на ПЕРВОЙ Pwrite (симуляция роста/mtime источника во время
// выгрузки — change fix-cfapi-replay-idempotency, задача 3.2).
type mutateOnWriteBackend struct {
	*fakeIngestBackend
	onWrite func()
	mutated atomic.Bool
}

func (b *mutateOnWriteBackend) wrap(f ingestFile, eno syscall.Errno) (ingestFile, syscall.Errno) {
	if eno != 0 {
		return f, eno
	}
	return &mutateOnWriteFile{fakeIngestFile: *f.(*fakeIngestFile), bk: b}, 0
}

func (b *mutateOnWriteBackend) Create(ctx meta.Context, p string) (ingestFile, syscall.Errno) {
	f, eno := b.fakeIngestBackend.Create(ctx, p)
	return b.wrap(f, eno)
}

func (b *mutateOnWriteBackend) OpenWrite(ctx meta.Context, p string) (ingestFile, syscall.Errno) {
	f, eno := b.fakeIngestBackend.OpenWrite(ctx, p)
	return b.wrap(f, eno)
}

type mutateOnWriteFile struct {
	fakeIngestFile
	bk *mutateOnWriteBackend
}

func (f *mutateOnWriteFile) Pwrite(ctx meta.Context, buf []byte, off int64) (int, syscall.Errno) {
	if f.bk.mutated.CompareAndSwap(false, true) && f.bk.onWrite != nil {
		f.bk.onWrite()
	}
	return f.fakeIngestFile.Pwrite(ctx, buf, off)
}

// TestRunIngestUnstableSourceNotCommitted — задача 3.2 (сценарии «Источник
// вырос во время чтения», «Источник изменил mtime», «Писатель появился во
// время чтения»): Truncate и Flush не вызываются, финализация не
// выполняется, операция ожидает в журнале, маркер ingest_source_unstable с
// соответствующим reason.
func TestRunIngestUnstableSourceNotCommitted(t *testing.T) {
	cases := []struct {
		name       string
		wantReason string // reason в маркере ingest_source_unstable
		hook       func(local string)
		probe      func() func(string) error
	}{
		{name: "grew", wantReason: "grew", hook: func(local string) {
			f, err := os.OpenFile(local, os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				panic(err)
			}
			defer f.Close()
			if _, err := f.Write(patternBytes(64)); err != nil {
				panic(err)
			}
		}},
		{name: "mtime", wantReason: "mtime", hook: func(local string) {
			mt := time.Unix(1700000500, 0)
			if err := os.Chtimes(local, mt, mt); err != nil {
				panic(err)
			}
		}},
		{name: "writer-after-read", wantReason: "writer", probe: func() func(string) error {
			calls := 0
			return func(string) error {
				calls++
				if calls == 1 {
					return nil // проба до чтения успешна
				}
				return windows.ERROR_SHARING_VIOLATION // писатель появился
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _, fstore, _, j, log := notifyJournalTestProvider(t)
			hook := &logCapture{}
			logger.AddHook(hook)
			local := filepath.Join(p.root, "unstable.txt")
			data := patternBytes(128)
			if err := os.WriteFile(local, data, 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			if tc.hook != nil {
				mb := &mutateOnWriteBackend{fakeIngestBackend: backendOf(t, p), onWrite: func() { tc.hook(local) }}
				p.ibackend = mb
			}
			if tc.probe != nil {
				prev := ingestWriterProbe
				ingestWriterProbe = tc.probe()
				defer func() { ingestWriterProbe = prev }()
			}

			err := p.runIngest(context.Background(), ingestTask{fsPath: "/unstable.txt", local: local, key: "/unstable.txt"})
			if !errors.Is(err, errSourceUnstable) {
				t.Fatalf("runIngest = %v, ожидается errSourceUnstable", err)
			}
			for _, k := range log.kinds() {
				if k == "truncate" || k == "flush" {
					t.Fatalf("версия подтверждена при нестабильном источнике: %v", log.kinds())
				}
			}
			if n := len(fstore.convertCalls()); n != 0 {
				t.Errorf("финализация выполнена при нестабильном источнике (%d конверсий)", n)
			}
			if got := j.Len(); got != 1 {
				t.Errorf("Len журнала = %d, ожидается 1 (операция ожидает)", got)
			}
			if c := hook.count("ingest_source_unstable"); c < 1 {
				t.Errorf("маркеров ingest_source_unstable = %d, ожидается >= 1", c)
			}
			if c := hook.count("reason=" + tc.wantReason); c < 1 {
				t.Errorf("reason=%s в логе отсутствует", tc.wantReason)
			}
		})
	}
}

// backendOf — fakeIngestBackend провайдера (для обёрток с хуками).
func backendOf(t *testing.T, p *Provider) *fakeIngestBackend {
	t.Helper()
	b, ok := p.ibackend.(*fakeIngestBackend)
	if !ok {
		t.Fatal("ibackend провайдера не fakeIngestBackend")
	}
	return b
}

// TestRunIngestStableSourceCommitsBytesRead — задача 3.2 (сценарий «Источник
// полон и неподвижен»): Truncate вызывается с числом прочитанных байтов,
// Flush и финализация выполняются, маркер unstable отсутствует.
func TestRunIngestStableSourceCommitsBytesRead(t *testing.T) {
	p, backend, _, fstore, _, j, log := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	local := filepath.Join(p.root, "stable.txt")
	data := patternBytes(5000)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}

	if err := p.runIngest(context.Background(), ingestTask{fsPath: "/stable.txt", local: local, key: "/stable.txt"}); err != nil {
		t.Fatalf("runIngest: %v", err)
	}
	foundTruncate, foundFlush := false, false
	for _, k := range log.snapshot() {
		if k == fmt.Sprintf("truncate:/stable.txt:%d", len(data)) {
			foundTruncate = true
		}
		if k == "flush:/stable.txt" {
			foundFlush = true
		}
	}
	if !foundTruncate {
		t.Errorf("truncate с числом прочитанных байтов (%d) не найден: %v", len(data), log.snapshot())
	}
	if !foundFlush {
		t.Error("flush не найден")
	}
	if n := len(fstore.convertCalls()); n != 1 {
		t.Errorf("конверсий = %d, ожидается 1", n)
	}
	if got := j.Len(); got != 0 {
		t.Errorf("Len журнала = %d, ожидается 0 (намерение снято)", got)
	}
	if c := hook.count("ingest_source_unstable"); c != 0 {
		t.Errorf("маркер ingest_source_unstable на стабильном источнике: %d, ожидается 0", c)
	}
	_ = backend
}

// TestRunIngestWriterProbeDefersUpload — задача 3.1 (сценарий «Источник
// открыт на запись до чтения» и «Файл с постоянно открытым дескриптором»):
// отказ пробы до чтения — содержимое не читается, Create/OpenWrite не
// вызываются, в opLog нет записей, операция в журнале, маркер reason=writer;
// повторные задачи оставляют одну строку и queued учитывает операцию.
func TestRunIngestWriterProbeDefersUpload(t *testing.T) {
	p, backend, _, _, _, j, log := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	local := filepath.Join(p.root, "held.txt")
	data := patternBytes(128)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	prev := ingestWriterProbe
	ingestWriterProbe = func(string) error {
		return windows.ERROR_SHARING_VIOLATION
	}
	defer func() { ingestWriterProbe = prev }()

	for i := 0; i < 2; i++ {
		// Обе задачи — исход unstable (кулдаун сбрасывается, чтобы вторая
		// задача снова прошла пробу, а не гейт кулдауна): без записи в
		// backend и без новых строк журнала.
		p.ingestBlockedReset("/held.txt")
		err := p.runIngest(context.Background(), ingestTask{fsPath: "/held.txt", local: local, key: "/held.txt"})
		if !errors.Is(err, errSourceUnstable) {
			t.Fatalf("задача #%d: runIngest = %v, ожидается errSourceUnstable", i, err)
		}
	}
	if len(log.snapshot()) != 0 {
		t.Errorf("opLog не пуст: %v", log.snapshot())
	}
	if n := backend.creates + backend.opens; n != 0 {
		t.Errorf("Create/OpenWrite вызваны при отказе пробы: %d, ожидается 0", n)
	}
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (повторные задачи дубликатов не пишут)", got)
	}
	if n := countJournalLines(t, j); n != 1 {
		t.Errorf("строк в файле журнала = %d, ожидается 1", n)
	}
	if c := hook.count("ingest_source_unstable"); c < 1 {
		t.Errorf("маркеров ingest_source_unstable = %d, ожидается >= 1", c)
	}
	if c := hook.count("reason=writer"); c < 1 {
		t.Error("reason=writer в логе отсутствует")
	}
	if snap := p.ingestSnapshot(); snap.queued != 1 {
		t.Errorf("queued = %d, ожидается 1 (операция журнала видна в прогресс-маркере)", snap.queued)
	}
}

// TestRunIngestOriginRegressionGuardTable — задача 4.1 (D5, инвариант I-4):
// таблица происхождений × состояний записи backend. Непричинные задачи
// (scan/replay) с источником короче записи и не новее её по mtime снимаются
// без записи в backend с Warn version-regression; события пользователя и
// все прочие состояния — выгрузка как раньше.
func TestRunIngestOriginRegressionGuardTable(t *testing.T) {
	entryOf := func(name string, size int64, mtimeSec int64) BackendEntry {
		return BackendEntry{Name: name, Inode: 11, Size: size, MtimeSec: mtimeSec, MtimeNsec: 0}
	}
	cases := []struct {
		name    string
		origin  ingestOrigin
		localSz int
		localMt time.Time
		entry   BackendEntry // запись lister'а; Name "" — записи нет
		listErr bool         // отказ листинга
		refuse  bool         // ожидается отказ гварда
	}{
		{name: "event/shorter-stale", origin: originEvent, localSz: 512, localMt: time.Unix(10, 0), entry: entryOf("reg.bin", 1024, 100), refuse: false},
		{name: "scan/shorter-stale", origin: originScan, localSz: 512, localMt: time.Unix(10, 0), entry: entryOf("reg.bin", 1024, 100), refuse: true},
		{name: "replay/shorter-stale", origin: originReplay, localSz: 512, localMt: time.Unix(10, 0), entry: entryOf("reg.bin", 1024, 100), refuse: true},
		{name: "scan/shorter-newer", origin: originScan, localSz: 512, localMt: time.Unix(200, 0), entry: entryOf("reg.bin", 1024, 100), refuse: false},
		{name: "replay/longer", origin: originReplay, localSz: 2048, localMt: time.Unix(10, 0), entry: entryOf("reg.bin", 1024, 100), refuse: false},
		{name: "replay/entry-absent", origin: originReplay, localSz: 512, localMt: time.Unix(10, 0), entry: BackendEntry{}, refuse: false},
		{name: "replay/list-error", origin: originReplay, localSz: 512, localMt: time.Unix(10, 0), entry: entryOf("reg.bin", 1024, 100), listErr: true, refuse: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, backend, _, _, _, j, _, _ := newJournalTestProvider(t)
			hook := &logCapture{}
			logger.AddHook(hook)
			lister := &fakeBackend{dirs: map[string][]BackendEntry{"/": {}}}
			if tc.entry.Name != "" {
				lister.dirs["/"] = append(lister.dirs["/"], tc.entry)
			}
			if tc.listErr {
				lister.failNum = 1
			}
			p.backend = lister
			local := filepath.Join(p.root, "reg.bin")
			data := patternBytes(tc.localSz)
			if err := os.WriteFile(local, data, 0o644); err != nil {
				t.Fatalf("write local: %v", err)
			}
			if err := os.Chtimes(local, tc.localMt, tc.localMt); err != nil {
				t.Fatalf("chtimes: %v", err)
			}
			// Запись backend существует (поверх неё шла бы запись).
			backend.mu.Lock()
			backend.files["/reg.bin"] = patternBytes(1024)
			backend.inodes["/reg.bin"] = 11
			backend.mu.Unlock()

			err := p.runIngest(context.Background(), ingestTask{fsPath: "/reg.bin", local: local, key: "/reg.bin", origin: tc.origin})
			if tc.refuse {
				if err != nil {
					t.Fatalf("runIngest = %v, ожидается nil (отказ гварда без ошибки)", err)
				}
				if n := backend.creates + backend.opens; n != 0 {
					t.Errorf("Create/OpenWrite вызваны при отказе: %d, ожидается 0", n)
				}
				if c := hook.count("upload-guard-refused reason=version-regression"); c != 1 {
					t.Errorf("маркеров version-regression = %d, ожидается 1", c)
				}
				if got := j.Len(); got != 0 {
					t.Errorf("Len журнала = %d, ожидается 0 (намерение снято)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("runIngest = %v, ожидается nil (выгрузка как раньше)", err)
			}
			if got := backend.content("/reg.bin"); !bytes.Equal(got, data) {
				t.Errorf("запись backend = %d байт, ожидается %d (выгрузка выполнена)", len(got), len(data))
			}
			if c := hook.count("version-regression"); c != 0 {
				t.Errorf("маркер version-regression при разрешённой выгрузке: %d, ожидается 0", c)
			}
			if got := j.Len(); got != 0 {
				t.Errorf("Len журнала = %d, ожидается 0", got)
			}
		})
	}
}

// TestIngestRouterRequestsRescanOnDispatcherDrop — спека «Отброшенные
// задания диспетчера» (change fix-cfapi-write-meta-create, задача 5.3):
// рост Dispatcher.Dropped() — одно предупреждение с маркером [notify_dropped]
// и запрос локального скана с причиной queue-overflow.
func TestIngestRouterRequestsRescanOnDispatcherDrop(t *testing.T) {
	p, _, _, _, _, _ := newIngestTestProvider(t)
	p.dropPollInterval = 5 * time.Millisecond
	opts := cfapi.DefaultQueueOptions()
	opts.DirectoryCreated = 1
	d := cfapi.NewDispatcher(opts)
	db := newIngestDebouncer(time.Millisecond, wallClock{})

	prev := logger.Level
	logger.SetLevel(logrus.InfoLevel)
	defer logger.SetLevel(prev)
	hook := &logCapture{}
	logger.AddHook(hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.ingestRouter(ctx, db, d, stop)
	}()

	// Переполнение очереди DirectoryCreated: при ёмкости 1 пачка заданий
	// гарантированно даёт хотя бы один отброс.
	dropped := false
	for i := 0; i < 8 && !dropped; i++ {
		if err := d.OnNotifyDirectoryCreated(&cfapi.NotifyDirectoryCreatedJob{Path: p.root + `\drop-dir`}); err != nil {
			dropped = true
		}
	}
	if !dropped {
		t.Fatal("переполнение очереди DirectoryCreated не достигнуто (фикстура сломана)")
	}
	waitFor(t, func() bool { return hook.count("[notify_dropped]") >= 1 })
	if reason, ok := p.pendingRescan(); !ok || reason != "queue-overflow" {
		t.Fatalf("pendingRescan = (%q, %v), ожидается (queue-overflow, true)", reason, ok)
	}
	// Ревью M8 (сценарий «Потерь нет»): при растущем, но НЕМЕНЯЮЩЕМСЯ
	// счётчике новых предупреждений нет — одно на приращение.
	time.Sleep(3 * p.dropPollInterval)
	if n := hook.count("[notify_dropped]"); n != 1 {
		t.Errorf("строк [notify_dropped] без приращения = %d, ожидается 1", n)
	}
	cancel()
	<-done
}

// TestFinalizeRecreateFailureRequestsDirReconcile — спека «Отказ
// пересоздания» (change fix-cfapi-write-meta-create, задача 5.4): после
// отказа пересоздания в очереди точечных сверок — родитель с причиной
// recreate-failed; failed++ как прежде.
func TestFinalizeRecreateFailureRequestsDirReconcile(t *testing.T) {
	p, backend, _, _, idx, _ := newIngestTestProvider(t)
	local := filepath.Join(p.root, "recreate-reconcile.txt")
	data := patternBytes(64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	p.store = &convertFailStore{
		fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}},
		failPaths: map[string]error{local: errFake("fake: convert failed")},
	}

	p.runIngest(context.Background(), ingestTask{fsPath: "/recreate-reconcile.txt", local: local, key: "/recreate-reconcile.txt"})

	reason, ok := p.pendingDirReconciles()["/"]
	if !ok || reason != "recreate-failed" {
		t.Fatalf("точечная сверка = (%q, %v), ожидается (recreate-failed, true)", reason, ok)
	}
	if p.ingestFailed.Load() != 1 {
		t.Errorf("failed = %d, ожидается 1", p.ingestFailed.Load())
	}
	// Контент выгружен (ничего не потеряно), индекс не получил запись.
	if len(backend.content("/recreate-reconcile.txt")) != len(data) {
		t.Error("контент не выгружен в backend")
	}
	if _, ok := idx.Path(backend.inodeOf("/recreate-reconcile.txt")); ok {
		t.Error("индекс получил запись при отказе пересоздания")
	}
}

// TestIngestNewFileTerminalOutcomes — спека «Терминальные состояния
// выгрузки нового локального файла» (change fix-cfapi-write-meta-create,
// задача 5.5): каждый исход задачи различим строкой лога с путём —
// выгружен (uploaded N bytes, in sync + запись индекса + пустой журнал),
// отказ записи/Flush (Warn с путём + OpUpload), источник исчез (Warn
// open local; после прохода replayer'а снята с INFO
// reason=source_gone_no_entry), источник занят (OpUpload +
// [ingest_source_blocked]).
func TestIngestNewFileTerminalOutcomes(t *testing.T) {
	newCase := func(t *testing.T) (*Provider, *fakeIngestBackend, *fakeStore, *Index, *Journal) {
		t.Helper()
		p, backend, _, fstore, idx, _ := newIngestTestProvider(t)
		j := withJournal(t, p)
		return p, backend, fstore, idx, j
	}
	seedWitness := func(t *testing.T, p *Provider) string {
		t.Helper()
		local := filepath.Join(p.root, "witness.txt")
		if err := os.WriteFile(local, []byte("terminal outcome"), 0o644); err != nil {
			t.Fatalf("write local: %v", err)
		}
		return local
	}
	seedHook := func(t *testing.T) *logCapture {
		t.Helper()
		prev := logger.Level
		logger.SetLevel(logrus.InfoLevel)
		t.Cleanup(func() { logger.SetLevel(prev) })
		hook := &logCapture{}
		logger.AddHook(hook)
		return hook
	}

	t.Run("uploaded -> in sync line, index, empty journal", func(t *testing.T) {
		p, backend, _, idx, j := newCase(t)
		local := seedWitness(t, p)
		hook := seedHook(t)

		p.runIngest(context.Background(), ingestTask{fsPath: "/witness.txt", local: local, key: "/witness.txt"})

		if n := hook.count("ingest /witness.txt: uploaded 16 bytes, in sync"); n != 1 {
			t.Errorf("строк `uploaded 16 bytes, in sync` = %d, ожидается 1", n)
		}
		if _, ok := idx.Path(backend.inodeOf("/witness.txt")); !ok {
			t.Error("пара (inode, путь) не в индексе")
		}
		if n := j.Len(); n != 0 {
			t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
		}
	})

	t.Run("write refused -> warn and journal op", func(t *testing.T) {
		p, backend, _, _, j := newCase(t)
		local := seedWitness(t, p)
		backend.writeErr = syscall.EIO
		hook := seedHook(t)

		p.runIngest(context.Background(), ingestTask{fsPath: "/witness.txt", local: local, key: "/witness.txt"})

		if n := hook.count("ingest /witness.txt: write backend"); n != 1 {
			t.Errorf("строк Warn об отказе записи = %d, ожидается 1", n)
		}
		if !j.HasPending(OpUpload, "/witness.txt") {
			t.Error("OpUpload не в журнале после отказа записи")
		}
	})

	t.Run("flush refused -> warn and journal op", func(t *testing.T) {
		p, backend, _, _, j := newCase(t)
		local := seedWitness(t, p)
		backend.flushErr = syscall.EIO
		hook := seedHook(t)

		p.runIngest(context.Background(), ingestTask{fsPath: "/witness.txt", local: local, key: "/witness.txt"})

		if n := hook.count("ingest /witness.txt: flush:"); n != 1 {
			t.Errorf("строк Warn об отказе Flush = %d, ожидается 1", n)
		}
		if !j.HasPending(OpUpload, "/witness.txt") {
			t.Error("OpUpload не в журнале после отказа Flush")
		}
	})

	t.Run("source gone before open -> replay drops upload", func(t *testing.T) {
		p, backend, _, idx, j := newCase(t)
		local := seedWitness(t, p)
		hook := seedHook(t)

		// Файл удалён до открытия источника.
		if err := os.Remove(local); err != nil {
			t.Fatalf("remove: %v", err)
		}
		p.runIngest(context.Background(), ingestTask{fsPath: "/witness.txt", local: local, key: "/witness.txt"})

		if n := hook.count("ingest /witness.txt: open local:"); n != 1 {
			t.Errorf("строк Warn «open local» = %d, ожидается 1", n)
		}
		if n := backend.createsCount(); n != 0 {
			t.Errorf("creates = %d, ожидается 0", n)
		}
		// Семантический merge (replay 2/2, ревью 1 MINOR 7): воркер снимает
		// СВОЁ намерение на «open local: gone» напрямую (same outcome, что
		// перманентное снятие replayer'ом); чужое/прежнее не трогается
		// (ts-гвард Ack). Точечная сверка не нужна: записи backend нет.
		if j.HasPending(OpUpload, "/witness.txt") {
			t.Error("намерение воркера не снято на «open local: gone»")
		}
		if n := j.Len(); n != 0 {
			t.Errorf("журнал = %+v, ожидается пусто", j.Ops())
		}
		if _, ok := idx.Path(backend.inodeOf("/witness.txt")); ok {
			t.Error("запись индекса появилась без выгрузки")
		}
	})

	t.Run("source blocked -> journal op and marker", func(t *testing.T) {
		p, backend, _, _, j := newCase(t)
		local := seedWitness(t, p)
		hook := seedHook(t)

		// Чужой exclusive-хендл (share mode 0): все ingestOpenAttempts
		// попыток открытия получают sharing violation.
		path16, err := windows.UTF16PtrFromString(local)
		if err != nil {
			t.Fatalf("utf16: %v", err)
		}
		h, herr := windows.CreateFile(path16, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if herr != nil {
			t.Skipf("не удалось взять exclusive-хендл (окружение): %v", herr)
		}
		err = p.runIngest(context.Background(), ingestTask{fsPath: "/witness.txt", local: local, key: "/witness.txt"})
		if cerr := windows.CloseHandle(h); cerr != nil {
			t.Errorf("close exclusive handle: %v", cerr)
		}
		if !errors.Is(err, errSourceBlocked) {
			t.Fatalf("runIngest = %v, ожидается errSourceBlocked", err)
		}
		if n := backend.createsCount(); n != 0 {
			t.Errorf("creates = %d, ожидается 0", n)
		}
		if !j.HasPending(OpUpload, "/witness.txt") {
			t.Error("OpUpload не в журнале после исхода «источник занят»")
		}
		if n := hook.count("[ingest_source_blocked]"); n != 1 {
			t.Errorf("строк [ingest_source_blocked] = %d, ожидается 1", n)
		}
	})
}

// blockingConvertStore — Convert блокируется до закрытия канала (симуляция
// зависшей цепочки пересоздания под бюджетом финализации, ревью M8:
// сценарий «Зависание финализации»).
type blockingConvertStore struct {
	fakeStore
	gate chan struct{}
}

func (s *blockingConvertStore) Convert(path string, isDir bool, identity []byte, flags uint32) error {
	<-s.gate // CfConvert завис (чужой оплока-держатель)
	return s.fakeStore.Convert(path, isDir, identity, flags)
}

// TestIngestFinalizeStuckRequestsDirReconcile — спека «Зависание
// финализации» (ревью M8): пересоздание превысило бюджет финализации —
// errSourceStuck, точечная сверка каталога запрошена (плейсхолдер
// восстанавливается без рестарта), намерение с квитанцией остаётся.
func TestIngestFinalizeStuckRequestsDirReconcile(t *testing.T) {
	p, backend, _, _, idx, _ := newIngestTestProvider(t)
	j := withJournal(t, p)
	local := filepath.Join(p.root, "stuck-recreate.txt")
	data := patternBytes(64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	gate := make(chan struct{})
	defer close(gate) // отпустить оставленную цепочку пересоздания
	p.store = &blockingConvertStore{
		fakeStore: fakeStore{local: map[string]bool{}, localReal: map[string]bool{}},
		gate:      gate,
	}
	p.ingestFinalizeBudget = 50 * time.Millisecond

	err := p.runIngest(context.Background(), ingestTask{fsPath: "/stuck-recreate.txt", local: local, key: "/stuck-recreate.txt"})
	if !errors.Is(err, errSourceStuck) {
		t.Fatalf("runIngest = %v, ожидается errSourceStuck", err)
	}
	if reason, ok := p.pendingDirReconciles()["/"]; !ok || reason != "recreate-failed" {
		t.Errorf("точечная сверка = (%q, %v), ожидается (recreate-failed, true)", reason, ok)
	}
	if !j.HasPending(OpUpload, "/stuck-recreate.txt") {
		t.Error("операция с квитанцией не осталась в журнале")
	}
	// Локальная запись после состоявшегося удаления и оборванной цепочки
	// пересоздания — состояние недетерминировано (созданная до конверсии
	// запись может остаться) — восстанавливается точечной сверкой каталога.
	if len(backend.content("/stuck-recreate.txt")) != len(data) {
		t.Error("контент не выгружен в backend")
	}
	if _, ok := idx.Path(backend.inodeOf("/stuck-recreate.txt")); ok {
		t.Error("индекс получил запись при зависшей финализации")
	}
}

// TestIngestStopDuringUploadKeepsIntent — спека «Остановка serve»
// (терминальные состояния, ревью M8): остановка во время задачи — намерение
// OpUpload остаётся в журнале, повторный запуск доводит выгрузку.
func TestIngestStopDuringUploadKeepsIntent(t *testing.T) {
	p, backend, _, _, _, oplog0 := newIngestTestProvider(t)
	j := withJournal(t, p)
	local := filepath.Join(p.root, "stopped.txt")
	// Две порции: остановка между порциями записи — до Truncate/Flush
	// (версия не подтверждена, детерминированно).
	data := patternBytes(p.ingestBlockSize() + 64)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	// Первая порция блокирована; остановка в окне записи.
	backend.writeGate = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.runIngest(ctx, ingestTask{fsPath: "/stopped.txt", local: local, key: "/stopped.txt"})
	}()
	waitFor(t, func() bool { return backend.createsCount() >= 1 })
	cancel()
	close(backend.writeGate)
	if err := <-done; err != nil && !errors.Is(err, errSourceStuck) {
		// nil — остановка между порциями; errSourceStuck — исход
		// stuck-by-stop бюджета вызова, приостановленного отменой
		// (change cfapi-ingest-read-deadline): оба несут задачу-останов,
		// намерение в журнале сохраняется.
		t.Fatalf("runIngest (остановлен) = %v, ожидается nil или errSourceStuck", err)
	}
	_ = oplog0
	if !j.HasPending(OpUpload, "/stopped.txt") {
		t.Fatal("намерение OpUpload не осталось в журнале после остановки")
	}
	if op, ok := j.Pending(OpUpload, "/stopped.txt"); ok && op.Flushed {
		t.Error("квитанция стоит при остановке до Flush")
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, data) {
		t.Errorf("локальный файл изменён остановкой: %v", err)
	}

	// Повторный запуск: файл выгружается целиком, журнал пуст. Оставленные
	// вызовы первой попытки (stuck-by-stop) закрываются поздно — до их
	// завершения финализация может упереться в занятый файл; ждём очистки
	// реестра, затем перезапускаем до доведения.
	waitFor(t, func() bool { return len(p.ingestStuckSnapshot()) == 0 })
	// Кулдаун пути после исхода остановки снимается напрямую (TTL 30 c в
	// тесте не ждём; прод-путь снимает первый успешный запуск).
	p.blockedMu.Lock()
	delete(p.blockedUntil, "/stopped.txt")
	p.blockedMu.Unlock()
	backend.mu.Lock()
	backend.writeGate = nil
	backend.mu.Unlock()
	task := ingestTask{fsPath: "/stopped.txt", local: local, key: "/stopped.txt"}
	for i := 0; i < 10 && !bytes.Equal(backend.content("/stopped.txt"), data); i++ {
		_ = p.runIngest(context.Background(), task)
	}
	waitFor(t, func() bool { return bytes.Equal(backend.content("/stopped.txt"), data) })
	waitFor(t, func() bool { return j.Len() == 0 })
}

// TestIngestReadFailureJournalsOp — ревью 1 MINOR 8 (спека «Ошибка чтения
// источника» в буквальном виде): проба «нет писателя» проходит, а ЧТЕНИЕ
// источника отказывает (диапазонная блокировка байтов через LockFile —
// чтение чужого диапазона отвечает ERROR_LOCK_VIOLATION): исход —
// транзиентная ошибка чтения, OpUpload в журнале, Create/OpenWrite не
// вызывались (порция не доезжает до backend).
func TestIngestReadFailureJournalsOp(t *testing.T) {
	p, backend, _, _, _, j, log := notifyJournalTestProvider(t)
	hook := &logCapture{}
	logger.AddHook(hook)
	local := filepath.Join(p.root, "locked-range.txt")
	data := patternBytes(256)
	if err := os.WriteFile(local, data, 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	path16, err := windows.UTF16PtrFromString(local)
	if err != nil {
		t.Fatalf("utf16: %v", err)
	}
	// Локодержатель: блокируем весь файл — чтение из ДРУГОГО хендла
	// отказывает (проба GENERIC_READ|FILE_SHARE_READ проходит: share
	// локодержателя разрешает чтение).
	h, herr := windows.CreateFile(path16, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if herr != nil {
		t.Skipf("не удалось взять читающий хендл (окружение): %v", herr)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	// LockFileEx, флаги LOCKFILE_EXCLUSIVE_LOCK (2) без
	// LOCKFILE_FAIL_IMMEDIATELY — блокирует горутину до захвата, как
	// LockFile; эксклюзивная блокировка диапазона [0, 2 ГБ).
	const lockfileExclusiveLock = 2
	if lerr := windows.LockFileEx(h, lockfileExclusiveLock, 0, 0x7FFFFFFF, 0, &windows.Overlapped{}); lerr != nil {
		t.Skipf("не удалось заблокировать диапазон (окружение): %v", lerr)
	}
	defer func() { _ = windows.UnlockFileEx(h, 0, 0x7FFFFFFF, 0, &windows.Overlapped{}) }()

	// Хендл задачи — отдельное открытие (share READ|WRITE совместим с
	// локодержателем; os.Open здесь же прошёл бы, нужна независимая ручка).
	var opens atomic.Int64
	prev := ingestOpenLocal
	defer func() { ingestOpenLocal = prev }()
	ingestOpenLocal = func(name string) (*os.File, error) {
		opens.Add(1)
		h2, oerr := windows.CreateFile(path16, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if oerr != nil {
			return nil, oerr
		}
		return os.NewFile(uintptr(h2), name), nil
	}

	err = p.runIngest(context.Background(), ingestTask{fsPath: "/locked-range.txt", local: local, key: "/locked-range.txt"})
	if err == nil || errors.Is(err, errSourceBlocked) || errors.Is(err, errSourceStuck) || errors.Is(err, errSourceUnstable) {
		t.Fatalf("runIngest = %v, ожидается отказ чтения источника", err)
	}
	if n := opens.Load(); n != 1 {
		t.Errorf("вызовов открытия = %d, ожидается 1 (отказ чтения — не отказ открытия)", n)
	}
	if got := j.Len(); got != 1 {
		t.Errorf("Len журнала = %d, ожидается 1 (OpUpload после отказа чтения)", got)
	}
	if !j.HasPending(OpUpload, "/locked-range.txt") {
		t.Error("HasPending(OpUpload) ложен после отказа чтения")
	}
	// Create до цикла чтения — штатный порядок runIngest: пустая запись
	// создаётся, но ДАННЫЕ не пишутся (write/truncate/flush отсутствуют).
	for _, k := range log.kinds() {
		if k == "write" || k == "truncate" || k == "flush" {
			t.Errorf("данные записаны в backend при отказе чтения: %v", log.kinds())
		}
	}
	if got := backend.content("/locked-range.txt"); len(got) != 0 {
		t.Errorf("в backend записаны данные (%d байт), ожидается пустая запись", len(got))
	}
	if c := hook.count("ingest_source_unstable"); c != 0 {
		t.Errorf("маркер unstable на отказе чтения: %d, ожидается 0 (проба прошла)", c)
	}
}
