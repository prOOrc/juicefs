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

// Тесты детектора AV-stall (change fix-cfapi-av-scan-stall, задачи 4.1–4.3
// и 9.3): классификатор (чистая функция; инициатор не участвует — итерация
// 2), золотые тексты Warn-записи и маркера, дедупликация эмиссии (часы
// fakeClock — injectable, как markSelfEvent), round-trip файла состояния,
// строка `AV stall:` и встраивание в serveFetchJob (хук noteAVScan один раз
// на джобу с фактами term; на возвращаемое значение и статус ответа не
// влияет — инвариант I1). Итерация 6 (задача 13.2): событие пары основы A
// фиксирует тик подтверждения (путь замера зарегистрирован в store;
// TestServeFetchJobNotifiesAVScan), снимок монолита без пути — событие
// без подтверждения, защитная ветка D27 (TestAVScanEmissionDedup — без
// правок ожиданий).
//
// mutate_test_job_number: 28
package cfprovider

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// avMono — монолитный кандидат по умолчанию: успешный whole-file запрос, не
// explicit, вне сеанса (поля ответа проставляет serveFetchJob).
func avMono(fileID uint64, size int64) avScanCandidate {
	return avScanCandidate{
		fileID:    fileID,
		off:       0,
		leng:      size,
		fileSize:  size,
		sizeKnown: true,
		status:    cfapi.StatusSuccess,
	}
}

// avReject — отвергнутая джоба по умолчанию: CfExecute вернул 0x8007018e,
// CANCEL_FETCH_DATA не доходил.
func avReject(fileID uint64) avScanCandidate {
	return avScanCandidate{
		fileID:   fileID,
		off:      65536,
		leng:     4096,
		fileSize: -1,
		hrFail:   true,
		hresult:  hresultCancelResponseRejected,
	}
}

// TestAVScanClassify — спека «Детектор AV-stall распознаёт паттерн по
// данным фильтра» (итерация 2 — классификация не зависит от инициатора):
// пара в окне → stall; монолит не-explicit вне сеанса → monolith — в том
// числе на подключении движка (self_monolith); explicit / сеансная → none;
// монолит не отвечен успехом → none; отказ с предшествовавшим CANCEL →
// none; монолит сам отвергнут (первой половины нет) → none; окно истекло →
// none; RequiredOffset != 0, RequiredLength != FileSize, размер ниже
// порога, размер неизвестен → none.
func TestAVScanClassify(t *testing.T) {
	now := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
	monolithAt := now.Add(-2 * time.Minute)
	expiredAt := now.Add(-11 * time.Minute)
	size := int64(1) << 20

	base := avMono(7, size)
	cases := []struct {
		name string
		cand avScanCandidate
		seen time.Time
		want avScanClass
	}{
		{"stall_pair_in_window", avReject(7), monolithAt, avScanStall},
		{"monolith", base, time.Time{}, avScanMonolith},
		{"explicit_excluded", func() avScanCandidate {
			c := base
			c.explicit = true
			return c
		}(), time.Time{}, avScanNone},
		// Инициатор не влияет (итерация 2, спека «Инициатор не влияет»):
		// поле удалено, гварда нет — кандидат не различает подключения, та
		// же джоба на подключении движка классифицируется так же, как и от
		// чужого процесса (путь/размер для self-джобы —
		// TestAVScanProbeSizeReadsPathAndSize).
		{"self_monolith", base, time.Time{}, avScanMonolith},
		{"session_excluded", func() avScanCandidate {
			c := base
			c.inSession = true
			return c
		}(), time.Time{}, avScanNone},
		{"monolith_not_answered_success", func() avScanCandidate {
			c := base
			c.status = cfapi.StatusIODeviceError
			return c
		}(), time.Time{}, avScanNone},
		{"cancel_rejected_no_event", func() avScanCandidate {
			c := avReject(7)
			c.cancelled = true
			return c
		}(), monolithAt, avScanNone},
		{"monolith_itself_rejected_no_event", avReject(7), time.Time{}, avScanNone},
		{"window_expired_no_event", avReject(7), expiredAt, avScanNone},
		{"offset_nonzero_no_monolith", func() avScanCandidate {
			c := base
			c.off = 65536
			return c
		}(), time.Time{}, avScanNone},
		{"length_ne_size_no_monolith", func() avScanCandidate {
			c := base
			c.leng = size - 1
			return c
		}(), time.Time{}, avScanNone},
		{"size_below_floor_no_monolith", avMono(7, AVScanMonolithFloor-1), time.Time{}, avScanNone},
		{"size_unknown_no_monolith", func() avScanCandidate {
			c := base
			c.sizeKnown = false
			c.fileSize = -1
			return c
		}(), time.Time{}, avScanNone},
		{"monolith_with_hr_fail_none", func() avScanCandidate {
			c := base
			c.hrFail = true
			c.hresult = 0x80070000
			return c
		}(), time.Time{}, avScanNone},
		// hresult=0x8007018e БЕЗ отказа CfExecute (hrFail=false): stall-ветка
		// не срабатывает — джоба монолитной формы с успешным статусом
		// остаётся monolith (убивает мутанта с убранным hrFail).
		{"hresult_8007018e_without_hr_fail", func() avScanCandidate {
			c := base
			c.hresult = hresultCancelResponseRejected
			return c
		}(), monolithAt, avScanMonolith},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := avScanClassify(tc.cand, tc.seen, now); got != tc.want {
				t.Fatalf("avScanClassify = %v, ожидается %v", got, tc.want)
			}
		})
	}
}

// TestAVScanClassifyFile — таблица чистой классификации файла наблюдения
// (итерация 5, D20–D22): «пути нет» (обе производственные формы ошибки —
// landNotFoundErrors) → Gone; иная ошибка (отказ запроса, access denied обеих
// форм — в том числе delete pending, sharing violation, HRESULT-форма отказа
// CfGetPlaceholderInfo) → Unknown; обычная запись по пути (не плейсхолдер) и
// плейсхолдер с иной ненулевой identity → Replaced; плейсхолдер этого FileID,
// плейсхолдер без определённой identity (нет или короче 8 байт — вне
// договорённости движка) и ответ без структуры → Present (льготно).
func TestAVScanClassifyFile(t *testing.T) {
	const fileID = uint64(7)
	// Идентичность короче 8 байт — InodeIdentity() = 0 (плейсхолдер вне
	// договорённости движка); буфер с запасом за структурой — как
	// fakeStdInfoWithIdentity: FileIdentity — хвост переменной длины.
	buf := make([]byte, unsafe.Sizeof(cfapi.CFPlaceholderStandardInfo{})+4)
	short := (*cfapi.CFPlaceholderStandardInfo)(unsafe.Pointer(&buf[0]))
	short.FileIdentityLength = 4
	type classifyCase struct {
		name          string
		info          *cfapi.CFPlaceholderStandardInfo
		isPlaceholder bool
		err           error
		want          avScanFileState
	}
	cases := []classifyCase{}
	for i, err := range landNotFoundErrors("gone.bin") {
		cases = append(cases, classifyCase{fmt.Sprintf("пути нет (форма %d)", i), nil, false, err, avScanFileGone})
	}
	cases = append(cases,
		classifyCase{"отказ запроса", nil, false, errFake("fake: query failed"), avScanFileUnknown},
		classifyCase{"access denied (os.Lstat)", nil, false, &fs.PathError{Op: "GetFileAttributesEx", Path: "x.bin", Err: windows.ERROR_ACCESS_DENIED}, avScanFileUnknown},
		classifyCase{"access denied (open — delete pending)", nil, false, fmt.Errorf("open x.bin: %w", windows.ERROR_ACCESS_DENIED), avScanFileUnknown},
		classifyCase{"sharing violation (open)", nil, false, fmt.Errorf("open x.bin: %w", windows.ERROR_SHARING_VIOLATION), avScanFileUnknown},
		classifyCase{"HRESULT 0x80070002", nil, false, hrOf(0x80070002), avScanFileUnknown},
		classifyCase{"обычная запись", nil, false, nil, avScanFileReplaced},
		classifyCase{"плейсхолдер этого FileID", fakeStdInfoWithIdentity(7), true, nil, avScanFilePresent},
		classifyCase{"плейсхолдер с иной identity", fakeStdInfoWithIdentity(8), true, nil, avScanFileReplaced},
		classifyCase{"плейсхолдер без identity", &cfapi.CFPlaceholderStandardInfo{}, true, nil, avScanFilePresent},
		classifyCase{"identity короче 8 байт", short, true, nil, avScanFilePresent},
		classifyCase{"ответ без структуры (nil)", nil, true, nil, avScanFilePresent},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := avScanClassifyFile(tc.info, tc.isPlaceholder, tc.err, fileID); got != tc.want {
				t.Fatalf("avScanClassifyFile = %v, ожидается %v", got, tc.want)
			}
		})
	}
}

// TestAVScanProbeSizeReadsPathAndSize — сценарий «Инициатор не влияет»
// (итерация 2): avScanProbeSize БЕЗ раннего выхода по инициатору — кандидату
// монолитной формы на подключении движка (ConnectionKey == ownConnKey)
// читаются путь из индекса и логический размер (sizeKnown = true), иначе
// классификатор не узнал бы первую половину пары.
func TestAVScanProbeSizeReadsPathAndSize(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	data := patternBytes(1 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	local := localJoin(p.root, "/file.bin")
	store.mu.Lock()
	store.stats = map[string]fakeStat{local: {size: int64(len(data))}}
	store.mu.Unlock()
	p.ownConnKey = cfapi.ConnectionKey{Internal: 42} // подключение движка

	job := fetchJob(7, 0, int64(len(data)))
	job.ConnectionKey = p.ownConnKey // initiator=self
	av := p.avScanCandidateOf(job, false)
	if av.sizeKnown {
		t.Fatal("sizeKnown=true до пробы, ожидается false (I/O — только в avScanProbeSize)")
	}
	p.avScanProbeSize(&av)
	if !av.sizeKnown || av.fileSize != int64(len(data)) {
		t.Fatalf("размер не прочитан: sizeKnown=%t fileSize=%d, ожидается true/%d", av.sizeKnown, av.fileSize, int64(len(data)))
	}
	if av.fsPath != local {
		t.Fatalf("путь = %q, ожидается %q", av.fsPath, local)
	}
	if got := avScanClassify(av, time.Time{}, time.Now()); got != avScanMonolith {
		t.Fatalf("класс self-джобы = %v, ожидается avScanMonolith", got)
	}
}

// TestAVScanStallTextGolden — дословный текст Warn-записи (спека «Запись
// FETCH_AV_STALL и дедупликация», итерация 3: note= перечисляет все
// известные источники требования, remedy относится ко всем основам —
// «if the events persist»; вызов через avScanStallRecord, on_disk=-1 —
// замеров посадки у пары нет).
func TestAVScanStallTextGolden(t *testing.T) {
	got := avScanStallText(avScanStallRecord{fileID: 7, fsPath: `C:\Users\u\AgioDrive\doc.bin`,
		size: 1 << 20, monolithLen: 1 << 20, timeoutOff: 65536, timeoutLen: 4096, onDisk: -1,
		elapsed: 121 * time.Second, events: 1, files: 1,
		basis: avScanBasisPair, note: avScanNotePair, root: `C:\Users\u\AgioDrive`})
	want := `FETCH_AV_STALL fileID=7 path=C:\Users\u\AgioDrive\doc.bin size=1048576 monolith_off=0 monolith_len=1048576 timeout_off=65536 timeout_len=4096 elapsed=121s on_disk=-1 events=1 files=1 basis=whole-file-fetch-answered-then-request-timeout note="the engine sees the kernel request range only; the pair comes from opening a cold file for write, from section mapping after FILE_FLAG_SEQUENTIAL_SCAN and from real-time antivirus scans" remedy="the engine must hydrate whole-file requirements itself (FETCH_WHOLE_FILE in the serve log); if the events persist, add a Defender exclusion for C:\Users\u\AgioDrive"`
	if got != want {
		t.Fatalf("текст Warn расходится:\n got  %s\n want %s", got, want)
	}
}

// TestFormatAVScanMarkerGolden — дословная строка маркера (контракт
// [progress]: фиксированный порядок ключей, без путей и кавычек).
func TestFormatAVScanMarkerGolden(t *testing.T) {
	if got, want := formatAVScanMarker(1, 1, 1766118600), "[progress] av-stall: events=1 files=1 last=1766118600"; got != want {
		t.Fatalf("маркер = %q, ожидается %q", got, want)
	}
}

// TestAVScanEmissionDedup — спека «Повтор в пределах интервала»/«Интервал
// истёк» и «Маркер»: первое событие — немедленные Warn и маркер; второе
// событие в пределах AVScanWarnInterval — только счётчики (events=2); спустя
// интервал — новая пара Warn+маркер. Часы — fakeClock (injectable).
func TestAVScanEmissionDedup(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 19, 4, 30, 0, 0, time.UTC))
	p := New(t.TempDir(), "av-vol", nil, nil)
	p.clock = clk

	hook := &logCapture{}
	prevHooks, prevLevel := logger.Hooks, logger.Level
	logger.AddHook(hook)
	logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logger.Hooks = prevHooks
		logger.SetLevel(prevLevel)
	})

	mono := avMono(7, 1<<20)
	reject := avReject(7)

	// Первое событие: пара → events=1, Warn и маркер немедленно.
	p.noteAVScan(mono)
	p.noteAVScan(reject)
	if w := p.avScanSnapshotForTest(); w.Events != 1 || w.Files != 1 {
		t.Fatalf("после первой пары events=%d files=%d, ожидается 1/1", w.Events, w.Files)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
		t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 1 (первое событие)", n)
	}
	if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
		t.Fatalf("маркеров = %d, ожидается 1", n)
	}

	// Второе событие через 1 минуту — без Warn/маркера, events=2.
	clk.advance(time.Minute)
	p.noteAVScan(mono)
	p.noteAVScan(reject)
	if w := p.avScanSnapshotForTest(); w.Events != 2 {
		t.Fatalf("после второй пары events=%d, ожидается 2", w.Events)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
		t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 1 (дедупликация 10 мин)", n)
	}
	if n := hook.count("[progress] av-stall:"); n != 1 {
		t.Fatalf("маркеров = %d, ожидается 1 (дедупликация 10 мин)", n)
	}

	// Спустя 11 минут после Warn — новая эмиссия с текущими счётчиками.
	clk.advance(11 * time.Minute)
	p.noteAVScan(mono)
	p.noteAVScan(reject)
	if w := p.avScanSnapshotForTest(); w.Events != 3 {
		t.Fatalf("после третьей пары events=%d, ожидается 3", w.Events)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 2 {
		t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 2 (интервал истёк)", n)
	}
	if n := hook.count("events=3 files=1"); n < 1 {
		t.Fatalf("новая эмиссия без текущих счётчиков (events=3 files=1)")
	}
}

// avScanSnapshotForTest — снимок счётчиков для проверок (под мьютексом).
func (p *Provider) avScanSnapshotForTest() (st avScanState) {
	p.avScan.mu.Lock()
	defer p.avScan.mu.Unlock()
	return avScanSnapshotLocked(p.avScan)
}

// TestAVScanStateRoundTrip — AVScanStateText/ParseAVScanState: счётчики и
// времена переживают запись/разбор (одна JSON-строка); хвостовой перевод
// строки tolerated; испорченный файл — ошибка.
func TestAVScanStateRoundTrip(t *testing.T) {
	first := time.Date(2026, 12, 19, 4, 30, 0, 0, time.UTC)
	last := time.Date(2026, 12, 19, 5, 20, 0, 0, time.UTC)
	st := avScanState{Events: 3, Files: 2, First: first, Last: last}
	parsed, err := ParseAVScanState([]byte(AVScanStateText(st) + "\n"))
	if err != nil {
		t.Fatalf("ParseAVScanState: %v", err)
	}
	if parsed.Events != 3 || parsed.Files != 2 {
		t.Fatalf("счётчики не пережили round-trip: %+v", parsed)
	}
	if parsed.First.Unix() != first.Unix() || parsed.Last.Unix() != last.Unix() {
		t.Fatalf("времена не пережили round-trip: %+v", parsed)
	}
	if _, err := ParseAVScanState([]byte("{not json")); err == nil {
		t.Fatal("ParseAVScanState(испорченный файл) = nil, ожидается ошибка")
	}
}

// TestAVScanStatusLine — строка `AV stall:` (спека «Состояние детектора
// AV-stall в status»): пустой stateDir — n/a; нет файла или events=0 —
// none; есть события — счётчики и времена первого/последнего.
func TestAVScanStatusLine(t *testing.T) {
	if got := AVScanStatusLine(""); got != "n/a (pass --state-dir or --volume-name to look up)" {
		t.Fatalf("пустой stateDir = %q", got)
	}
	dir := t.TempDir()
	if got := AVScanStatusLine(dir); got != "none" {
		t.Fatalf("без файла состояния = %q, ожидается none", got)
	}
	zero := avScanState{}
	if err := os.WriteFile(filepath.Join(dir, AVScanStateName), []byte(AVScanStateText(zero)), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if got := AVScanStatusLine(dir); got != "none" {
		t.Fatalf("events=0 = %q, ожидается none", got)
	}
	ev := avScanState{
		Events: 3,
		Files:  2,
		First:  time.Date(2026, 12, 19, 4, 30, 0, 0, time.UTC),
		Last:   time.Date(2026, 12, 19, 5, 20, 0, 0, time.UTC),
	}
	if err := os.WriteFile(filepath.Join(dir, AVScanStateName), []byte(AVScanStateText(ev)+"\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	want := "events=3 files=2 first=2026-12-19T04:30:00Z last=2026-12-19T05:20:00Z"
	if got := AVScanStatusLine(dir); got != want {
		t.Fatalf("строка = %q, ожидается %q", got, want)
	}
	// Испорченный файл состояния отличим от «нет событий» (ревью итерации
	// 2, п. 9): значение corrupt, счётчики с нулями молча не подставляются.
	if err := os.WriteFile(filepath.Join(dir, AVScanStateName), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	if got := AVScanStatusLine(dir); got != "corrupt" {
		t.Fatalf("испорченный файл = %q, ожидается corrupt (не none)", got)
	}
}

// TestAVScanStateResetOnStart — сценарий «Перезапуск serve» (спека
// «Состояние детектора AV-stall в status», ветка provider.go: Start —
// avScan.reset + writeStateFile): файл состояния перезаписан нулевыми
// счётчиками, след событий прошлого запуска не переживает старт.
func TestAVScanStateResetOnStart(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, AVScanStateName)
	prev := avScanState{
		Events: 3,
		Files:  2,
		First:  time.Date(2026, 12, 19, 4, 30, 0, 0, time.UTC),
		Last:   time.Date(2026, 12, 19, 5, 20, 0, 0, time.UTC),
	}
	if err := os.WriteFile(stateFile, []byte(AVScanStateText(prev)+"\n"), 0o644); err != nil {
		t.Fatalf("write previous state: %v", err)
	}
	p := New(t.TempDir(), "av-vol", nil, nil)
	p.clock = newFakeClock(time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC))
	p.WithAVScanStateFile(stateFile)
	// Ветка Start (provider.go): reset счётчиков + запись нулевого снимка.
	p.avScan.reset()
	if err := p.avScan.writeStateFile(); err != nil {
		t.Fatalf("writeStateFile: %v", err)
	}
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	st, err := ParseAVScanState(data)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if st.Events != 0 || st.Files != 0 || !st.First.IsZero() || !st.Last.IsZero() {
		t.Fatalf("файл состояния после перезапуска = %+v, ожидается нулевой снимок", st)
	}
}

// avRejectStore — подмена store с инъекцией отказа CfExecute на заданных
// offset'ах (стенд-паттерн AV-stall: ranged-джоба после монолита отвергнута
// 0x8007018e); остальные вызовы — обычная fakeStore.
type avRejectStore struct {
	*fakeStore
	mu      sync.Mutex
	rejects map[int64]uint32
}

func (s *avRejectStore) TransferData(conn cfapi.ConnectionKey, transferKey cfapi.TransferKey, requestKey cfapi.RequestKey, status cfapi.NTStatus, offset, length int64, buf []byte) error {
	s.mu.Lock()
	hr, ok := s.rejects[offset]
	s.mu.Unlock()
	err := s.fakeStore.TransferData(conn, transferKey, requestKey, status, offset, length, buf)
	if ok {
		// Ответ подготовлен, CfExecute его отверг (HRESULT-ошибка — term.hrFail).
		return &cfapi.HRESULTError{Call: "CfExecute", Code: cfapi.HRESULT(hr)}
	}
	return err
}

// TestServeFetchJobNotifiesAVScan — встраивание в serveFetchJob (спека
// «Пара джоб одного файла», инвариант I1): первая джоба «весь файл»
// отвечена успешно и запомнена как первая половина пары (ровно одна запись
// на джобу, длина — факты term) и ставится под наблюдение посадки
// (итерация 3); вторая джоба того же файла отвергнута 0x8007018e — пара
// ставится в реестр подтверждения, и событие фиксирует тик цикла наблюдения
// (итерация 6): Warn FETCH_AV_STALL, маркер, счётчики; наблюдение посадки
// снято (одно требование — одно событие, I2); статус ответа фильтра обеих
// джоб детектором не меняется; джоба «весь файл» на подключении движка
// (ConnectionKey == ownConnKey) классифицируется monolith (итерация 2 —
// гварда инициатора нет).
func TestServeFetchJobNotifiesAVScan(t *testing.T) {
	p, backend, store, idx, _ := newFetchTestProvider(t)
	t.Cleanup(p.avScan.stopLanding)
	fc := newFakeClock(time.Now())
	p.clock = fc
	data := patternBytes(1 << 20)
	backend.files["/file.bin"] = data
	if err := idx.Put(7, "/file.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	local := localJoin(p.root, "/file.bin")
	store.mu.Lock()
	store.stats = map[string]fakeStat{local: {size: int64(len(data))}}
	store.mu.Unlock()
	wholeFileStoreSet(store, local, 0) // путь замера пары (событие — тиком, итерация 6)
	rejects := &avRejectStore{fakeStore: store, rejects: map[int64]uint32{65536: hresultCancelResponseRejected}}
	p.store = rejects

	hook := &logCapture{}
	prevHooks, prevLevel := logger.Hooks, logger.Level
	logger.AddHook(hook)
	logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logger.Hooks = prevHooks
		logger.SetLevel(prevLevel)
	})

	// Джоба 1: whole-file монолит — ответ Success, детектор запоминает
	// первую половину пары (события ещё нет) и ставит файл под наблюдение
	// посадки (итерация 3).
	if err := handleFetchData(context.Background(), p, fetchJob(7, 0, int64(len(data)))); err != nil {
		t.Fatalf("handleFetchData(монолит): %v", err)
	}
	w := p.avScanSnapshotForTest()
	if w.Events != 0 {
		t.Fatalf("после монолита events=%d, ожидается 0 (нет событий без пары)", w.Events)
	}
	p.avScan.mu.Lock()
	seen, ok := p.avScan.seen[7]
	_, inLand := p.avScan.land[7]
	p.avScan.mu.Unlock()
	if !ok || seen.length != int64(len(data)) {
		t.Fatalf("монолит не запомнен как первая половина пары: ok=%t length=%d", ok, seen.length)
	}
	if !inLand {
		t.Fatal("после монолита файл не поставлен под наблюдение посадки")
	}
	calls := store.transferCalls()
	if len(calls) != 1 || calls[0].status != cfapi.StatusSuccess {
		t.Fatalf("ответ монолита изменился детектором: %+v", calls)
	}

	// Джоба 2: ranged-джоба того же файла, CfExecute отвергнут 0x8007018e —
	// пара в реестре, событий до тика нет (итерация 6); тик подтверждения
	// фиксирует событие: Warn FETCH_AV_STALL, маркер, счётчики.
	if err := handleFetchData(context.Background(), p, fetchJob(7, 65536, 4096)); err != nil {
		t.Fatalf("handleFetchData(reject): %v", err)
	}
	w = p.avScanSnapshotForTest()
	if w.Events != 0 || w.Files != 0 {
		t.Fatalf("после отвергнутой джобы events=%d files=%d, ожидается 0/0 (событие фиксирует тик)", w.Events, w.Files)
	}
	landTickDone(t, p, fc)
	w = p.avScanSnapshotForTest()
	if w.Events != 1 || w.Files != 1 {
		t.Fatalf("после тика events=%d files=%d, ожидается 1/1", w.Events, w.Files)
	}
	if n := hook.countWarn("FETCH_AV_STALL"); n != 1 {
		t.Fatalf("Warn FETCH_AV_STALL = %d, ожидается 1", n)
	}
	// Содержимое Warn (инвариант I3, ревью итерации 2, п. 1): путь и размер
	// файла — из снимка монолита (первой половины пары), а не из кандидата
	// отвергнутой ranged-джобы (у той fsPath пуст, fileSize = -1): в записи
	// path=<локальный путь> size=<размер>; size=-1 и пустой path — регрессия.
	if n := hook.countWarn(fmt.Sprintf("path=%s size=%d monolith_off=0", local, int64(len(data)))); n != 1 {
		t.Fatalf("Warn FETCH_AV_STALL без пути/размера монолита (path=%s size=%d): %v",
			local, int64(len(data)), hook.snapshotOf("FETCH_AV_STALL"))
	}
	if n := hook.countWarn("path= size="); n != 0 {
		t.Fatalf("Warn FETCH_AV_STALL с пустым путём (кандидат отвергнутой джобы): %v", hook.snapshotOf("FETCH_AV_STALL"))
	}
	if n := hook.count("[progress] av-stall: events=1 files=1"); n != 1 {
		t.Fatalf("маркеров = %d, ожидается 1", n)
	}
	if _, inLand := landHold(p, 7); inLand {
		t.Fatal("после пары наблюдение посадки файла не снято")
	}
	// Ответ второй джобы — отправленный отказ; детектор статус не менял
	// (FETCH_JOB/FETCH_CANCEL_REJECTED-записи — прежний контракт).
	calls = store.transferCalls()
	if len(calls) != 2 || calls[1].status != cfapi.StatusSuccess || calls[1].offset != 65536 {
		t.Fatalf("ответ ranged-джобы изменился детектором: %+v", calls)
	}

	// Джоба 3: «весь файл» на подключении движка (ConnectionKey ==
	// ownConnKey, initiator=self) — гварда инициатора больше нет (итерация
	// 2): хук noteAVScan вызван, класс monolith — первая половина пары
	// запомнена с путём и размером, событий нет.
	backend.files["/self.bin"] = data
	if err := idx.Put(8, "/self.bin"); err != nil {
		t.Fatalf("index put: %v", err)
	}
	localSelf := localJoin(p.root, "/self.bin")
	store.mu.Lock()
	store.stats[localSelf] = fakeStat{size: int64(len(data))}
	store.mu.Unlock()
	p.ownConnKey = cfapi.ConnectionKey{Internal: 777}
	selfJob := fetchJob(8, 0, int64(len(data)))
	selfJob.ConnectionKey = p.ownConnKey
	if err := handleFetchData(context.Background(), p, selfJob); err != nil {
		t.Fatalf("handleFetchData(self-монолит): %v", err)
	}
	p.avScan.mu.Lock()
	seenSelf, ok := p.avScan.seen[8]
	p.avScan.mu.Unlock()
	if !ok || seenSelf.length != int64(len(data)) || seenSelf.fsPath != localSelf {
		t.Fatalf("self-монолит не классифицирован monolith: ok=%t length=%d fsPath=%q", ok, seenSelf.length, seenSelf.fsPath)
	}
	if w := p.avScanSnapshotForTest(); w.Events != 1 {
		t.Fatalf("после self-монолита events=%d, ожидается 1 (только прежняя пара)", w.Events)
	}
}
