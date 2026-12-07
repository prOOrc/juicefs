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

// Тесты читателя стрима и машины состояний (add-cfapi-events-consumer,
// задача 3.1): вердикт старта (design.md D13), backoff с джиттером,
// watchdog 3×heartbeat, slow consumer, замещённое поколение, машина
// состояний и строки журнала (design.md D7), деградация (спека
// «Деградация»), reject курсора → хвостовая подписка. Стрим — по образцу
// fakeWatchEventsStream pkg/meta (фейки без транспорта); тайминги —
// сокращённые значения EventsConfig, реальных 60с/120с нет.
package cfprovider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ---------------------------------------------------------------------------
// Фейки стрима (по образцу fakeWatchEventsClient/fakeWatchEventsStream
// pkg/meta/grpc_client_events_test.go — паттерн скопирован, не импортирован).
// ---------------------------------------------------------------------------

// streamStep — один ответ OpenWatchEvents: готовый стрим или ошибка.
type streamStep struct {
	stream *fakeEventsStream
	err    error
}

// fakeStreamMeta — подменный EventsMeta со сценарием открытий: n-й вызов
// OpenWatchEvents возвращает шаг n; каждый вызов фиксирует курсор. По
// исчерпании сценария — блокирующий стрим (Recv ждёт отмены) или последняя
// ошибка — задаётся полем tail.
type fakeStreamMeta struct {
	mu      sync.Mutex
	steps   []streamStep
	cursors [][]byte
	authzFn func()
	tailErr error
}

func (m *fakeStreamMeta) OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cursors = append(m.cursors, append([]byte(nil), cursor...))
	n := len(m.cursors)
	if n <= len(m.steps) {
		st := m.steps[n-1]
		if st.stream != nil {
			st.stream.ctx = ctx
			return st.stream, nil
		}
		return nil, st.err
	}
	if m.tailErr != nil {
		return nil, m.tailErr
	}
	// Хвост сценария: пустой стрим, Recv блокируется до отмены ctx.
	st := &fakeEventsStream{ctx: ctx}
	m.steps = append(m.steps, streamStep{stream: st})
	return st, nil
}

func (m *fakeStreamMeta) SetOnAuthzGenerationChange(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authzFn = fn
}

func (m *fakeStreamMeta) openCursors() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][]byte(nil), m.cursors...)
}

func (m *fakeStreamMeta) fireAuthz() {
	m.mu.Lock()
	fn := m.authzFn
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// fakeEventsStream — grpc.ServerStreamingClient[WatchEventsResponse] над
// сценарием кадров; после кадров — endErr (или блокировка до отмены ctx /
// закрытия release — для watchdog/superseded).
type fakeEventsStream struct {
	grpc.ClientStream // nil: Header/Trailer/SendMsg/RecvMsg не вызываются
	ctx               context.Context
	frames            []*pb.WatchEventsResponse
	endErr            error
	release           chan struct{} // закрытие разблокирует Recv (superseded)
	i                 int
	exited            atomic.Bool // читатель вышел (Recv вернул ошибку)
}

func (s *fakeEventsStream) Recv() (*pb.WatchEventsResponse, error) {
	defer s.exited.Store(true)
	for s.i < len(s.frames) {
		f := s.frames[s.i]
		s.i++
		return f, nil
	}
	if s.release != nil {
		// Сценарий superseded: блокировка до выпуска (release) или отмены
		// ctx, затем запланированная ошибка.
		select {
		case <-s.release:
		case <-s.ctx.Done():
		}
		if s.endErr != nil {
			return nil, s.endErr
		}
		return nil, s.ctx.Err()
	}
	if s.endErr != nil {
		return nil, s.endErr
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

// Построители кадров (спека «Открытие стрима и протокол»).
func startedFrame(cursor string, hbMs uint32) *pb.WatchEventsResponse {
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Started{Started: &pb.WatchStarted{
		Cursor: []byte(cursor), HeartbeatIntervalMs: hbMs,
	}}}
}

func rejectedFrame(reason pb.WatchCursorRejectReason) *pb.WatchEventsResponse {
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_CursorRejected{CursorRejected: &pb.WatchCursorRejected{Reason: reason}}}
}

func batchFrame(events []*pb.WatchEvent, cursor string) *pb.WatchEventsResponse {
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Events{Events: &pb.WatchEventBatch{
		Events: events, Cursor: []byte(cursor),
	}}}
}

func heartbeatFrame(cursor string) *pb.WatchEventsResponse {
	return &pb.WatchEventsResponse{Frame: &pb.WatchEventsResponse_Heartbeat{Heartbeat: &pb.WatchHeartbeat{
		Cursor: []byte(cursor),
	}}}
}

func statusErr(c codes.Code, msg string) error {
	return status.Error(c, msg)
}

// ---------------------------------------------------------------------------
// Фикстуры.
// ---------------------------------------------------------------------------

// walkCall — фиксация вызова Walk-хука (need + reason).
type walkCall struct {
	need   WalkNeed
	reason WalkReason
}

type walkRecorder struct {
	mu    sync.Mutex
	calls []walkCall
}

func (w *walkRecorder) hook(_ context.Context, need WalkNeed, reason WalkReason) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, walkCall{need: need, reason: reason})
	return nil
}

func (w *walkRecorder) all() []walkCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]walkCall(nil), w.calls...)
}

// shortStreamCfg — сокращённые тайминги: реальные 60с/120с в тестах не
// спятся; backoff/watchdog/degraded/stream-timeout — миллисекунды.
func shortStreamCfg() EventsConfig {
	cfg := DefaultEventsConfig()
	cfg.BackoffBase = 5 * time.Millisecond
	cfg.BackoffMax = 20 * time.Millisecond
	cfg.DegradedRetry = 15 * time.Millisecond
	cfg.StreamTimeout = 250 * time.Millisecond
	cfg.HeartbeatDefault = 100 * time.Millisecond
	cfg.StatsInterval = time.Hour // строка stats в этих тестах не проверяется
	return cfg
}

// newStreamEvents — подписчик с фейковой метой и Walk-хуком; провайдер
// без cldapi.dll (newTestProvider).
func newStreamEvents(t *testing.T, meta EventsMeta, hooks EventsHooks, cfg EventsConfig) *Events {
	t.Helper()
	p, _ := newTestProvider(t, t.TempDir(), &fakeBackend{}, &fakeStore{local: map[string]bool{}, localReal: map[string]bool{}})
	// Журнал задаёт каталог состояния (events.cursor рядом с ops.journal —
	// design.md D8); во временном каталоге, не в DefaultStateDir машины.
	j, err := NewJournal(t.TempDir())
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	p.WithJournal(j).WithEvents(meta, cfg, hooks)
	return p.Events()
}

// runEvents — запустить Run в горутине, вернуть канал результата.
func runEvents(e *Events, ctx context.Context) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- e.Run(ctx)
	}()
	return done
}

// waitForWithin — поллинг условия с дедлайном (тайминги тестов
// миллисекундные; waitFor из fetch_test.go — с фиксированными 3с).
func waitForWithin(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("условие не выполнено за %s: %s", timeout, msg)
}

// diskCursorOf — курсор из events.cursor на диске (base64 std в JSON).
func diskCursorOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%q)", err, b)
	}
	cur, err := base64.StdEncoding.DecodeString(rec.Cursor)
	if err != nil {
		t.Fatalf("cursor не декодируется из base64: %v (%q)", err, rec.Cursor)
	}
	return string(cur)
}

// ---------------------------------------------------------------------------
// Тесты — вердикт старта и хвостовая подписка (design.md D13).
// ---------------------------------------------------------------------------

// TestEventsRunLiveSkipsHubWalk — спека «Сохранённый курсор подтверждён»:
// events.cursor содержит курсор и СВЕЖУЮ отметку полного обхода, сервер
// отвечает WatchStarted → запрос с этим курсором, состояние live, полный
// обход НЕ запускается (только локальная часть NeedLocalScan — design.md
// D13; периодический обход планируется от отметки). Изменение ожидания
// (fix-cfapi-events-reconcile-schedule, задача 5.6): фикстура была «курсор
// без отметки» — теперь старт без отметки проходит полный обход
// reconcile-stale до live (спека «Отметка полного обхода»), поэтому без
// отметки прежний смысл («свежая отметка: листинг hub не запрашивается»)
// не выражается.
func TestEventsRunLiveSkipsHubWalk(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := e.cursor.MarkFullWalkDone(time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("MarkFullWalkDone: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live после WatchStarted")
	cursors := meta.openCursors()
	if len(cursors) == 0 || string(cursors[0]) != "cur-1" {
		t.Fatalf("OpenWatchEvents cursor = %q, ожидается сохранённый %q", cursors, "cur-1")
	}
	waitForWithin(t, 3*time.Second, func() bool { return len(walks.all()) == 1 },
		"хук Walk не вызван для локальной части сверки")
	calls := walks.all()
	for _, c := range calls {
		if c.need == NeedFullWalk {
			t.Fatalf("подтверждённый курсор запустил полный обход: %+v", calls)
		}
	}
	if len(calls) != 1 || calls[0].need != NeedLocalScan || calls[0].reason != WalkReasonStartup {
		t.Fatalf("хук Walk = %+v, ожидается один NeedLocalScan/startup", calls)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsRunNoCursorRunsFullWalk — спека «Нет курсора — хвост»:
// пустой курсор в запросе, WatchStarted.cursor сохраняется ДО начала
// обхода, состояние syncing до завершения обхода, затем live (walk-done).
func TestEventsRunNoCursorRunsFullWalk(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live после стартового обхода")
	cursors := meta.openCursors()
	if len(cursors) == 0 || len(cursors[0]) != 0 {
		t.Fatalf("OpenWatchEvents cursor = %q, ожидается пустой (хвост)", cursors)
	}
	// WatchStarted.cursor сохранён до обхода (design.md D8/D16).
	if got := e.cursor.Load(); string(got) != "srv-1" {
		t.Fatalf("Load() = %q, ожидается стартовая позиция хвоста %q", got, "srv-1")
	}
	waitForWithin(t, 3*time.Second, func() bool { return len(walks.all()) == 1 },
		"хук Walk не вызван для стартового полного обхода")
	calls := walks.all()
	if len(calls) != 1 || calls[0].need != NeedFullWalk || calls[0].reason != WalkReasonNoCursor {
		t.Fatalf("хук Walk = %+v, ожидается один NeedFullWalk/no-cursor", calls)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// runStartupStaleMark — общий сценарий тестов долга «отметка отсутствует /
// старше периода» (задачи 5.2/5.3, спека «Отметка полного обхода»): курсор
// принят, отметка markAt (нулевая — отметки нет), стрим доставляет батч;
// хук полного обхода держится до применения батча («события во время
// стартового обхода применяются»). Возвращает подписчика, рекордер вызовов,
// хук журнала с baseline и канал Run.
func runStartupStaleMark(t *testing.T, markAt time.Time) (*Events, *walkRecorder, *logCapture, int, <-chan error, context.CancelFunc) {
	t.Helper()
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна пик-часов
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			batchFrame([]*pb.WatchEvent{
				evFile(pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, "/doc.txt", 700, 9, baseTime().Add(time.Hour).UnixNano()),
			}, "batch-1"),
		}}},
	}}
	walks := &walkRecorder{}
	var ev *Events
	hook := func(ctx context.Context, need WalkNeed, reason WalkReason) error {
		if need == NeedFullWalk {
			// Обход идёт синхронно в Run; события применяются параллельно —
			// дождаться применения батча внутри обхода.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if ev != nil && string(ev.cursor.Applied()) == "batch-1" {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
		return walks.hook(ctx, need, reason)
	}
	e, p, store := newSchedStream(t, meta, EventsHooks{Walk: hook}, shortStreamCfg())
	ev = e
	seedPlaceholder(t, p, store, "/doc.txt", 700, 5, baseTime(), true, false)
	e.now = func() time.Time { return now }
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if !markAt.IsZero() {
		if err := e.cursor.MarkFullWalkDone(markAt); err != nil {
			t.Fatalf("MarkFullWalkDone: %v", err)
		}
	}
	logHook := &logCapture{}
	logger.AddHook(logHook)
	baseline := len(logHook.messages)
	ctx, cancel := context.WithCancel(context.Background())
	done := runEvents(e, ctx)
	return e, walks, logHook, baseline, done, cancel
}

// assertStartupWalkDebt — исход 5.2/5.3: syncing(reason) → один полный
// обход NeedFullWalk/reason (события применены во время него, RunLocalScan
// не вызван) → live(walk-done); строка live(cursor-accepted) не записана.
func assertStartupWalkDebt(t *testing.T, e *Events, walks *walkRecorder, logHook *logCapture, baseline int, done <-chan error, cancel context.CancelFunc, reason WalkReason) {
	t.Helper()
	wantLines := []string{
		"state=syncing reason=" + string(reason),
		"state=live reason=walk-done",
	}
	waitForWithin(t, 3*time.Second, func() bool { return len(walks.all()) >= 1 },
		"полный обход долга не запущен")
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive },
		"нет live после обхода долга")
	if calls := walks.all(); len(calls) != 1 || calls[0].need != NeedFullWalk || calls[0].reason != reason {
		t.Fatalf("хук Walk = %+v, ожидается один NeedFullWalk/%s (RunLocalScan не вызывается)", calls, reason)
	}
	got := capturedStateLines(t, logHook, baseline)
	if len(got) != len(wantLines) {
		t.Fatalf("строки переходов = %v, ожидается %v (строка cursor-accepted в прогоне с долгом не пишется)", got, wantLines)
	}
	for i := range wantLines {
		if got[i] != wantLines[i] {
			t.Fatalf("переход %d = %q, ожидается %q (все: %v)", i+1, got[i], wantLines[i], got)
		}
	}
	// Событие, доставленное во время обхода, применено до live.
	if e.counter(cntApplied) == 0 {
		t.Error("событие во время стартового обхода не применено")
	}
	if got := string(e.cursor.Applied()); got != "batch-1" {
		t.Errorf("применённая позиция = %q, ожидается %q", got, "batch-1")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsStartupStaleMarkRunsFullWalk — спека «Отметка отсутствует» и
// «Старт с долгом обхода» (fix-cfapi-events-reconcile-schedule, задача 5.2):
// старт с принятым курсором без отметки полного обхода — syncing
// (reconcile-stale) и полный обход до live; локальная часть сверки
// (RunLocalScan) не вызывается; события во время обхода применены.
func TestEventsStartupStaleMarkRunsFullWalk(t *testing.T) {
	e, walks, logHook, baseline, done, cancel := runStartupStaleMark(t, time.Time{})
	assertStartupWalkDebt(t, e, walks, logHook, baseline, done, cancel, WalkReasonReconcileStale)
}

// TestEventsStartupStaleMarkOlderThanInterval — спека «Отметка старше
// периода» (задача 5.3): отметка 25 часов назад — тот же исход, что при
// отсутствующей.
func TestEventsStartupStaleMarkOlderThanInterval(t *testing.T) {
	mark := schedWeek(7, 20, 0, 0).Add(-25 * time.Hour)
	e, walks, logHook, baseline, done, cancel := runStartupStaleMark(t, mark)
	assertStartupWalkDebt(t, e, walks, logHook, baseline, done, cancel, WalkReasonReconcileStale)
}

// TestEventsStartupFreshMarkArmsReconcileFromMark — спека «Отметка свежая»
// (fix-cfapi-events-reconcile-schedule, задачи 4.2/5.1): старт с принятым
// курсором и отметкой 2 часа назад — live(cursor-accepted) без полного
// обхода (только RunLocalScan), периодический обход отложен на
// «отметка + 24 часа + джиттер» (не от «сейчас»), строка reconcile
// scheduled_at записана.
func TestEventsStartupFreshMarkArmsReconcileFromMark(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	e.now = func() time.Time { return now }
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := e.cursor.MarkFullWalkDone(now.Add(-2 * time.Hour)); err != nil {
		t.Fatalf("MarkFullWalkDone: %v", err)
	}
	logHook := &logCapture{}
	logger.AddHook(logHook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live при свежей отметке")
	cursors := meta.openCursors()
	if len(cursors) == 0 || string(cursors[0]) != "cur-1" {
		t.Fatalf("OpenWatchEvents cursor = %q, ожидается сохранённый %q", cursors, "cur-1")
	}
	waitForWithin(t, 3*time.Second, func() bool { return len(walks.all()) == 1 },
		"хук Walk не вызван для локальной части сверки")
	calls := walks.all()
	if len(calls) != 1 || calls[0].need != NeedLocalScan || calls[0].reason != WalkReasonStartup {
		t.Fatalf("хук Walk = %+v, ожидается один NeedLocalScan/startup без полного обхода", calls)
	}
	// Периодический обход — от отметки: mark + 24 ч + джиттер [0;30мин].
	reason, at, peak, ok := e.pendingWalk()
	mark := now.Add(-2 * time.Hour)
	lo := mark.Add(24 * time.Hour) // вторник 18:00 UTC
	hi := lo.Add(30 * time.Minute)
	if !ok || reason != WalkReasonScheduled24h || peak {
		t.Fatalf("pendingWalk = (%s, %s, peak=%v, %v), ожидается scheduled-24h вне окна", reason, at, peak, ok)
	}
	if at.Before(lo) || at.After(hi) {
		t.Fatalf("scheduled_at = %s, ожидается [%s; %s] (отметка + 24 ч + джиттер, не «сейчас»)", at, lo, hi)
	}
	if n := logHook.count("[events] reconcile scheduled_at="); n != 1 {
		t.Errorf("строк reconcile scheduled_at: %d, ожидается 1", n)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsWalkPendingRepeatsWalkOnRestart — спека «Обрыв обхода до
// завершения» (fix-cfapi-events-reconcile-schedule, задача 5.4): файл с
// курсором и walk_pending=true → старт запрашивает сохранённую позицию,
// syncing(walk-pending) и один полный обход до live(walk-done); после
// обхода признак в файле снят и отметка свежая.
func TestEventsWalkPendingRepeatsWalkOnRestart(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	e.now = func() time.Time { return now }
	// Файл прошлого запуска: курсор C и незавершённый полный обход.
	if err := e.cursor.Reset([]byte("cur-C")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := e.cursor.MarkFullWalkStarted(); err != nil {
		t.Fatalf("MarkFullWalkStarted: %v", err)
	}
	logHook := &logCapture{}
	logger.AddHook(logHook)
	baseline := len(logHook.messages)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return len(walks.all()) == 1 },
		"повторный обход walk-pending не запущен")
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live после повторного обхода")
	cursors := meta.openCursors()
	if len(cursors) == 0 || string(cursors[0]) != "cur-C" {
		t.Fatalf("OpenWatchEvents cursor = %q, ожидается сохранённый %q", cursors, "cur-C")
	}
	if calls := walks.all(); len(calls) != 1 || calls[0].need != NeedFullWalk || calls[0].reason != WalkReasonWalkPending {
		t.Fatalf("хук Walk = %+v, ожидается один NeedFullWalk/walk-pending", calls)
	}
	got := capturedStateLines(t, logHook, baseline)
	want := []string{
		"state=syncing reason=walk-pending",
		"state=live reason=walk-done",
	}
	if len(got) != len(want) {
		t.Fatalf("строки переходов = %v, ожидается %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("переход %d = %q, ожидается %q (все: %v)", i+1, got[i], want[i], got)
		}
	}
	// В файле: признак снят (поле omitempty отсутствует), отметка — момент
	// завершения обхода по часам подписчика.
	b, err := os.ReadFile(e.cursor.path)
	if err != nil {
		t.Fatalf("read events.cursor: %v", err)
	}
	if strings.Contains(string(b), `"walk_pending"`) {
		t.Fatalf("events.cursor содержит walk_pending после обхода: %s", b)
	}
	var rec eventsCursorRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("events.cursor не разбирается: %v (%s)", err, b)
	}
	if at, err := time.Parse(time.RFC3339, rec.LastFullWalkAt); err != nil || !at.Equal(now) {
		t.Fatalf("last_full_walk_at = %q, ожидается %s", rec.LastFullWalkAt, now.Format(time.RFC3339))
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsStartupWalkFailureRetriedOnNextWatchStarted — спека «Отметка
// полного обхода» (неудачный обход повторяется, fix-cfapi-events-reconcile-
// schedule, задача 5.5): отказ хука первого обхода оставляет канал в
// syncing с той же парой state+reason; следующий WatchStarted (реконнект)
// повторяет обход — после него live(walk-done). Дедупликация пары
// (фиксация startupReason) видна как единственная строка syncing за прогон.
func TestEventsStartupWalkFailureRetriedOnNextWatchStarted(t *testing.T) {
	now := schedWeek(7, 20, 0, 0) // понедельник 20:00 UTC — вне окна (повтор не уедет в окно)
	walks := &walkRecorder{}
	var attempts int32
	hook := func(ctx context.Context, need WalkNeed, reason WalkReason) error {
		if atomic.AddInt32(&attempts, 1) == 1 {
			return fmt.Errorf("walk is not available") // отказ первого обхода
		}
		return walks.hook(ctx, need, reason)
	}
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}, endErr: io.EOF}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-2", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{Walk: hook}, shortStreamCfg())
	e.now = func() time.Time { return now }
	if err := e.cursor.Reset([]byte("cur-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	logHook := &logCapture{}
	logger.AddHook(logHook)
	baseline := len(logHook.messages)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	// Первый обход отказал: состояние syncing, live не установлен.
	waitForWithin(t, 3*time.Second, func() bool { return atomic.LoadInt32(&attempts) == 1 },
		"первый обход не запущен")
	if st := e.State(); st != EventsSyncing {
		t.Fatalf("состояние после отказа обхода = %s, ожидается syncing", st)
	}
	select {
	case <-done:
		t.Fatalf("Run завершился после отказа обхода")
	default:
	}
	// Следующий WatchStarted повторяет обход; после него live(walk-done).
	waitForWithin(t, 3*time.Second, func() bool {
		return atomic.LoadInt32(&attempts) >= 2 && e.State() == EventsLive
	}, "повторный обход после отказа не довёл канал до live")
	if calls := walks.all(); len(calls) != 1 || calls[0].need != NeedFullWalk || calls[0].reason != WalkReasonReconcileStale {
		t.Fatalf("повторный обход = %+v, ожидается один NeedFullWalk/reconcile-stale", calls)
	}
	got := capturedStateLines(t, logHook, baseline)
	want := []string{
		"state=syncing reason=reconcile-stale",
		"state=live reason=walk-done",
	}
	if len(got) != len(want) {
		t.Fatalf("строки переходов = %v, ожидается %v (повтор печатает ту же пару state+reason)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("переход %d = %q, ожидается %q (все: %v)", i+1, got[i], want[i], got)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsCursorRejectedStartsTailSubscription — спека «Курсор
// отклонён»: WatchCursorRejected(EXPIRED) → syncing(cursor-expired), стрим
// закрыт, новый открыт с ПУСТЫМ курсором; полный обход по правилам resync
// (reason cursor-expired), затем live.
func TestEventsCursorRejectedStartsTailSubscription(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-0", 60000),
			rejectedFrame(pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED),
		}, endErr: io.EOF}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	// Планировщик обходов (задача 8.1) соблюдает окно пик-часов по часам
	// подписчика: пин не-пикового момента — расписание не зависит от
	// реального времени прогона (хвостовой обход исполняется немедленно).
	now := time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC) // среда 20:00 UTC
	e.now = func() time.Time { return now }
	if err := e.cursor.Reset([]byte("old-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	// Свежая отметка полного обхода (fix-cfapi-events-reconcile-schedule,
	// изменение ожидания — фиксация в tasks.md 5.6-бис): без неё старт с
	// принятым курсором проходит полный обход долга reconcile-stale ДО
	// кадра reject, и лимит 10 минут откладывает хвостовой resync. Смысл
	// теста (reject → хвост → обход cursor-expired → live) сохраняется.
	if err := e.cursor.MarkFullWalkDone(now.Add(-time.Hour)); err != nil {
		t.Fatalf("MarkFullWalkDone: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return len(meta.openCursors()) >= 2 },
		"после reject не открыт хвостовой стрим")
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live после resync")
	cursors := meta.openCursors()
	if string(cursors[0]) != "old-1" {
		t.Fatalf("первый запрос курсор = %q, ожидается %q", cursors[0], "old-1")
	}
	if len(cursors[1]) != 0 {
		t.Fatalf("после reject курсор = %q, ожидается пустой (хвост)", cursors[1])
	}
	waitForWithin(t, 3*time.Second, func() bool {
		for _, c := range walks.all() {
			if c.need == NeedFullWalk && c.reason == WalkReasonCursorExpired {
				return true
			}
		}
		return false
	}, "полный обход cursor-expired не запущен")
	var fullWalks []walkCall
	for _, c := range walks.all() {
		if c.need == NeedFullWalk {
			fullWalks = append(fullWalks, c)
		}
	}
	if len(fullWalks) != 1 || fullWalks[0].reason != WalkReasonCursorExpired {
		t.Fatalf("полные обходы = %+v, ожидается один cursor-expired", fullWalks)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsResetDropsPreviousGenerationPosition — спека «Позиция
// предыдущего поколения» (fix-cfapi-events-cursor-precision D3): позиция K
// отклонена (EXPIRED), новый стрим открыт с пустым курсором, WatchStarted
// подтвердил позицию S и стрим разорван до применения событий — повторное
// подключение запрошено с позицией S, а не K (позиция предыдущего
// поколения забывается вместе со сменой поколения).
func TestEventsResetDropsPreviousGenerationPosition(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		// Поколение 1: курсор K отклонён (EXPIRED).
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			rejectedFrame(pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED),
		}, endErr: io.EOF}},
		// Поколение 2: хвост, WatchStarted подтвердил S, стрим разорван
		// до применения событий.
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-S", 60000),
		}, endErr: io.EOF}},
		// Поколение 3: реконнект — ожидается позиция S нового поколения.
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-3", 60000)}}},
	}}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())
	// Планировщик обходов (задача 8.1) соблюдает окно пик-часов по часам
	// подписчика: пин не-пикового момента — хвостовой обход исполняется
	// немедленно (как в тесте reject-хвоста выше).
	e.now = func() time.Time { return time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC) } // среда 20:00 UTC
	// Позиция K была применена предыдущим поколением (след в применённой
	// позиции памяти — MarkApplied; Reset в семантике D3 ставит то же).
	if err := e.cursor.Reset([]byte("old-K")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := e.cursor.MarkApplied([]byte("old-K")); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return len(meta.openCursors()) >= 3 },
		"стрим не открылся трижды (K → хвост → S)")
	cs := meta.openCursors()
	if string(cs[0]) != "old-K" {
		t.Fatalf("первый запрос курсор = %q, ожидается отклонённый %q", cs[0], "old-K")
	}
	if len(cs[1]) != 0 {
		t.Fatalf("после reject курсор = %q, ожидается пустой (хвост)", cs[1])
	}
	if string(cs[2]) != "srv-S" {
		t.Fatalf("реконнект курсор = %q, ожидается позиция нового поколения %q, а не %q", cs[2], "srv-S", "old-K")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// ---------------------------------------------------------------------------
// Позиция батча и сердцебиение (fix-cfapi-events-cursor-precision D1/D2).
// ---------------------------------------------------------------------------

// TestEventsCrashInsideBatchReplaysBatch — спека «Обрыв внутри батча»
// (fix-cfapi-events-cursor-precision D1): WatchStarted подтвердил srv-1,
// доставлен батч из 100 событий с курсором batch-1; применены 40, часы
// курсора сдвинуты за интервал троттлинга (5с), процесс аварийно завершён
// (применение остальных прекращено) → events.cursor содержит позицию, не
// позднее предшествующей батчу (srv-1), а не batch-1; при следующем старте
// запрошена она — батч доставлен повторно целиком.
func TestEventsCrashInsideBatchReplaysBatch(t *testing.T) {
	e := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{}, shortStreamCfg())
	if err := e.cursor.Reset([]byte("srv-1")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	defer e.buf.close()

	// Батч из 100 событий — раскладка читателя (design.md D1): события несут
	// позицию до батча, после последнего — маркер конца батча.
	const total = 100
	before := []byte("srv-1")
	for i := 0; i < total; i++ {
		ev := &pb.WatchEvent{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: fmt.Sprintf("u-%02d", i)}
		if !e.buf.push(ev, before) {
			t.Fatalf("push отклонил событие %d — отбрасывание запрещено", i)
		}
	}
	if !e.buf.push(nil, []byte("batch-1")) {
		t.Fatal("push маркера конца батча отклонён")
	}

	// Применены первые 40; часы курсора сдвинуты за интервал троттлинга —
	// любое продвижение позиции сейчас ушло бы на диск немедленно.
	const applied = 40
	for i := 0; i < applied; i++ {
		it, ok := e.buf.pop()
		if !ok {
			t.Fatalf("буфер закрыт после %d из %d событий", i, applied)
		}
		e.applyItem(context.Background(), it)
	}
	base := time.Now()
	e.cursor.now = func() time.Time { return base.Add(6 * time.Second) }

	// Аварийная остановка: применение остальных прекращено (рестарт).
	// Диск — позиция не позднее предшествующей батчу (курсор батча в файл
	// не попал); она же — старт следующего поколения (батч повторится).
	if got := diskCursorOf(t, e.cursor.path); got != "srv-1" {
		t.Fatalf("events.cursor = %q, ожидается позиция до батча %q (не batch-1)", got, "srv-1")
	}
	if got := string(e.cursor.Applied()); got != "srv-1" {
		t.Fatalf("Applied() = %q, ожидается позиция до батча %q", got, "srv-1")
	}
	if got := e.cursor.Load(); string(got) != "srv-1" {
		t.Fatalf("Load() для следующего старта = %q, ожидается %q (батч доставится повторно)", got, "srv-1")
	}
}

// TestEventsHeartbeatWaitsForAppliedEvents — спека «Сердцебиение после
// неприменённых событий» (fix-cfapi-events-cursor-precision D2): батч из
// трёх событий, применено одно, сердцебиение с позицией H (больше курса
// батча) уже доставлено → применённая позиция в памяти и содержимое
// events.cursor не содержат H; после применения остальных событий и
// маркеров Applied() равна H.
func TestEventsHeartbeatWaitsForAppliedEvents(t *testing.T) {
	e := newStreamEvents(t, &fakeStreamMeta{}, EventsHooks{}, shortStreamCfg())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const hb = "zz-heartbeat" // позиция после конца батча
	stream := &fakeEventsStream{ctx: ctx, frames: []*pb.WatchEventsResponse{
		startedFrame("srv-1", 60000),
		batchFrame([]*pb.WatchEvent{
			{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-1"},
			{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-2"},
			{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-3"},
		}, "batch-1"),
		heartbeatFrame(hb),
	}}
	// pumpStream напрямую (без Run): кадры — в буфер применителя, читатель
	// блокируется на Recv до отмены ctx.
	sigs := make(chan streamSignal, 8)
	frames := make(chan struct{}, 1)
	go e.pumpStream(ctx, stream, sigs, frames)

	// Всё доставлено в буфер: 3 события + маркер конца батча + маркер
	// сердцебиения.
	waitForWithin(t, 3*time.Second, func() bool { return e.buf.Len() == 5 },
		"буфер не наполнился (события, маркер батча, маркер сердцебиения)")

	// Применено одно событие — позиция H ни в памяти, ни на диске.
	it, ok := e.buf.pop()
	if !ok || it.ev == nil {
		t.Fatalf("первый элемент буфера = (%v, %v), ожидается событие", it.ev, ok)
	}
	e.applyItem(context.Background(), it)
	if got := string(e.cursor.Applied()); got == hb {
		t.Fatalf("после одного события Applied() = %q — позиция сердцебиения применена раньше событий", got)
	}
	if got := diskCursorOf(t, e.cursor.path); got == hb {
		t.Fatalf("events.cursor содержит %q — позиция сердцебиения сохранена раньше событий", got)
	}

	// Остальные события и маркеры (конец батча, сердцебиение) — Applied() = H.
	for i := 0; i < 4; i++ {
		it, ok := e.buf.pop()
		if !ok {
			t.Fatalf("буфер закрыт, применено %d из 5 элементов", i+1)
		}
		e.applyItem(context.Background(), it)
	}
	if got := string(e.cursor.Applied()); got != hb {
		t.Fatalf("после всех событий и маркеров Applied() = %q, ожидается %q", got, hb)
	}
}

// TestEventsHeartbeatAdvancesWhenIdle — «тишина» (задача 2.3): без событий
// сердцебиение по-прежнему двигает применённую позицию к хвосту — маркер
// проходит очередь применителя (fix-cfapi-events-cursor-precision D2),
// иначе кольцо вытеснит позицию.
func TestEventsHeartbeatAdvancesWhenIdle(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			heartbeatFrame("srv-2"),
		}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return string(e.cursor.Applied()) == "srv-2" },
		"сердцебиение при тишине не продвинуло применённую позицию к хвосту")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// ---------------------------------------------------------------------------
// Реконнект, сердцебиение, сон (design.md D9).
// ---------------------------------------------------------------------------

// TestEventsReconnectBackoffWithJitter — спека «Задержка растёт и
// ограничена»: чистая backoffDelay — 1, 2, 4, 8, 16 секунд × [1; 1.2],
// потолок BackoffMax (60с) не превышается ни при каком n и джиттере.
func TestEventsReconnectBackoffWithJitter(t *testing.T) {
	e := &Events{cfg: DefaultEventsConfig()}
	var n int
	for i := 0; i < 5; i++ {
		base := time.Second << i // 1, 2, 4, 8, 16 секунд
		seen := e.backoffDelay(&n)
		if seen < base || seen > base+base/5 {
			t.Fatalf("попытка %d: задержка %s, ожидается [%s; %s]", i+1, seen, base, base+base/5)
		}
	}
	if n != 5 {
		t.Fatalf("счётчик попыток = %d, ожидается 5", n)
	}
	// Потолок: база 50с на n-м шаге — с джиттером не выше BackoffMax (60с).
	e.cfg.BackoffBase = 50 * time.Second
	for i := 0; i < 10; i++ {
		if d := e.backoffDelay(&n); d > e.cfg.BackoffMax {
			t.Fatalf("задержка %s превысила потолок %s", d, e.cfg.BackoffMax)
		}
	}
	// Без джиттера — ровно по таблице удвоения.
	e.cfg.BackoffJitter = 0
	e.cfg.BackoffBase = time.Second
	n = 0
	for i := 0; i < 7; i++ {
		want := time.Second << i
		if want > e.cfg.BackoffMax {
			want = e.cfg.BackoffMax
		}
		if got := e.backoffDelay(&n); got != want {
			t.Fatalf("попытка %d: %s, ожидается %s", i+1, got, want)
		}
	}
}

// TestEventsWatchdogThreeMissedHeartbeats — спека «Три пропущенных
// сердцебиения»: heartbeat_interval_ms=40 и кадры не приходят → через
// 3×40мс стрим отменён и открыт заново с применённым курсором.
func TestEventsWatchdogThreeMissedHeartbeats(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 40)}}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-2", 40)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 5*time.Second, func() bool {
		cs := meta.openCursors()
		return len(cs) >= 2
	}, "watchdog не переподключил стрим после 3×heartbeat")
	cs := meta.openCursors()
	if len(cs[0]) != 0 {
		t.Fatalf("первый запрос курсор = %q, ожидается пустой", cs[0])
	}
	if string(cs[1]) != "srv-1" {
		t.Fatalf("реконнект курсор = %q, ожидается применённый %q", cs[1], "srv-1")
	}
	if e.counter(cntReconnects) == 0 {
		t.Error("счётчик реконнектов не увеличен после watchdog")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsWakeFromSleepReconnects — спека «Выход из сна»: watchdog на
// монотонных часах (time.Now в Go монотонный) — сдвиг системных часов
// срабатывание не отменяет; стрим без кадров отменяется таймером 3×hb и
// открывается заново с применённым курсором при первом же тике.
func TestEventsWakeFromSleepReconnects(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 30)}}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-2", 30)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 5*time.Second, func() bool { return len(meta.openCursors()) >= 2 },
		"watchdog не сработал при первом тике после «сна»")
	// Реконнект с применённым курсором, состояние восстановлено до live.
	cs := meta.openCursors()
	if string(cs[len(cs)-1]) != "srv-1" && string(cs[len(cs)-1]) != "srv-2" {
		t.Fatalf("последний реконнект курсор = %q, ожидается применённая позиция", cs[len(cs)-1])
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsSlowConsumerResumesWithCursor — спека «Slow consumer»:
// ResourceExhausted «events: slow consumer» → переподключение БЕЗ задержки
// backoff и с последним применённым курсором (батч применён — его курсор).
// Стрим держится открытым до выпуска (release), чтобы батч гарантированно
// дошёл до применителя (маркер конца двигает позицию) ДО разрыва: с
// маркерами конца батчей (fix-cfapi-events-cursor-precision D1) момент
// реконнекта сам по себе не гарантирует применённость батча.
func TestEventsSlowConsumerResumesWithCursor(t *testing.T) {
	cfg := shortStreamCfg()
	cfg.BackoffBase = 5 * time.Second // при задержке backoff второй стрим не успел бы открыться
	unknown := &pb.WatchEvent{Type: pb.WatchEventType_WATCH_EVENT_TYPE_UNKNOWN, Uuid: "u-1"}
	release := make(chan struct{})
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			batchFrame([]*pb.WatchEvent{unknown}, "batch-1"),
		}, endErr: statusErr(codes.ResourceExhausted, "events: slow consumer"), release: release}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-2", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	// Батч сначала должен дойти до применителя (позиция становится
	// применённой), затем — разрыв стрима и проверка немедленного
	// реконнекта: база backoff 5с, так что второй стрим в этом окне возможен
	// только без задержки.
	waitForWithin(t, 5*time.Second, func() bool { return string(e.cursor.Applied()) == "batch-1" },
		"позиция батча не стала применённой (маркер конца батча)")
	close(release)
	waitForWithin(t, 5*time.Second, func() bool { return len(meta.openCursors()) >= 2 },
		"slow consumer не привёл к немедленному реконнекту")
	cs := meta.openCursors()
	if string(cs[1]) != "batch-1" {
		t.Fatalf("реконнект курсор = %q, ожидается применённый %q", cs[1], "batch-1")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsStreamSupersededStaleReaderExits — спека «Замещённый стрим»:
// читатель поколения 1 получает Aborted «superseded by a newer stream» при
// открытом стриме поколения 2 → завершается, состояние и счётчик
// реконнектов не изменяются (переподписка здесь — по колбэку authz,
// design.md D17).
func TestEventsStreamSupersededStaleReaderExits(t *testing.T) {
	old := &fakeEventsStream{
		frames:  []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)},
		endErr:  statusErr(codes.Aborted, "events: superseded by a newer stream"),
		release: make(chan struct{}),
	}
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: old},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-2", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live на первом стриме")
	meta.fireAuthz() // слот поколения полномочий: переподписка немедленно
	waitForWithin(t, 3*time.Second, func() bool { return len(meta.openCursors()) == 2 },
		"переподписка после authz не открыла второй стрим")
	cs := meta.openCursors()
	if string(cs[1]) != "srv-1" {
		t.Fatalf("переподписка курсор = %q, ожидается применённый %q", cs[1], "srv-1")
	}
	before := e.counter(cntReconnects)
	close(old.release) // читатель замещённого поколения выходит по Aborted
	waitForWithin(t, 3*time.Second, func() bool { return old.exited.Load() }, "читатель поколения 1 не завершился")
	// Ни состояние, ни счётчик реконнектов, ни число стримов не изменились.
	time.Sleep(150 * time.Millisecond)
	if e.State() != EventsLive {
		t.Errorf("состояние после superseded = %s, ожидается live (без изменений)", e.State())
	}
	if e.counter(cntReconnects) != before {
		t.Errorf("счётчик реконнектов изменился: %d → %d", before, e.counter(cntReconnects))
	}
	if n := len(meta.openCursors()); n != 2 {
		t.Errorf("открытий стрима %d, ожидается 2 (без новых реконнектов)", n)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// ---------------------------------------------------------------------------
// Машина состояний и деградация (design.md D7, спека «Состояния канала»).
// ---------------------------------------------------------------------------

// stateLineRE — строка перехода `[events] state=… reason=…`.
var stateLineRE = regexp.MustCompile(`\[events\] state=(\S+) reason=(\S+)`)

// capturedStateLines — новые строки переходов после baseline.
func capturedStateLines(t *testing.T, hook *logCapture, baseline int) []string {
	t.Helper()
	hook.mu.Lock()
	defer hook.mu.Unlock()
	var out []string
	for _, m := range hook.messages[baseline:] {
		if s := stateLineRE.FindStringSubmatch(m); s != nil {
			out = append(out, "state="+s[1]+" reason="+s[2])
		}
	}
	return out
}

// TestEventsStateMachineTransitions — спека «Переходы по таблице»:
// WatchStarted (без курсора) → live по завершении обхода; CursorRejected →
// syncing(cursor-expired); ошибки Unimplemented / FailedPrecondition(версия
// протокола) / PermissionDenied → degraded с причинами словаря; долг
// полного обхода на старте с принятым курсором → syncing(reconcile-stale) и
// syncing(walk-pending), затем live(walk-done) (fix-cfapi-events-reconcile-
// schedule, задача 5.7). Сценарий из трёх эпизодов (по одному Events на
// эпизод, строки — в общий журнал): первый — прежняя таблица (хвостовой
// цикл и degraded-классы, хук пуст — обходы как no-op), второй и третий —
// стартовые долги. Отмена ctx строк состояния не пишет (stopped — только по
// Shutdown), поэтому эпизоды не пересекаются в журнале.
func TestEventsStateMachineTransitions(t *testing.T) {
	hook := &logCapture{}
	logger.AddHook(hook)
	baseline := len(hook.messages)
	runEpisode := func(e *Events, waitCond func() bool, msg string) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := runEvents(e, ctx)
		waitForWithin(t, 5*time.Second, waitCond, msg)
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Run вернул %v, ожидается nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Run не завершился по отмене ctx")
		}
	}

	// Эпизод 1 — таблица переходов хвостового цикла и деградации (прежде —
	// весь тест): старт без курсора → обход → live; реконнект → live;
	// reject → syncing(cursor-expired) → обход → live; Unimplemented /
	// FailedPrecondition(протокол) / PermissionDenied → degraded.
	meta1 := &fakeStreamMeta{steps: []streamStep{
		// старт без курсора: syncing(no-cursor) → полный обход → live(walk-done)
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}, endErr: io.EOF}},
		// реконнект с применённым курсором → live, затем reject → syncing(cursor-expired)
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-2", 60000),
			rejectedFrame(pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_EXPIRED),
		}, endErr: io.EOF}},
		// хвост: обход по cursor-expired → live(walk-done), затем Unimplemented
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-3", 60000)},
			endErr: statusErr(codes.Unimplemented, "unknown method WatchEvents")}},
		// degraded(unimplemented) → FailedPrecondition версии протокола
		{err: statusErr(codes.FailedPrecondition, "events: unsupported protocol_version 99")},
		// degraded(protocol) → PermissionDenied
		{err: statusErr(codes.PermissionDenied, "events: permission revoked")},
		// degraded(permission) — держим открытым до отмены
	}}
	e1 := newStreamEvents(t, meta1, EventsHooks{}, shortStreamCfg())
	runEpisode(e1, func() bool { return e1.State() == EventsDegraded && len(meta1.openCursors()) >= 5 },
		"не дошли до degraded(permission) за отведённое время")

	// Эпизод 2 — старт с долгом reconcile-stale: курсор принят, отметки нет.
	meta2 := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks2 := &walkRecorder{}
	e2 := newStreamEvents(t, meta2, EventsHooks{Walk: walks2.hook}, shortStreamCfg())
	if err := e2.cursor.Reset([]byte("cur-stale")); err != nil {
		t.Fatalf("Reset (эпизод 2): %v", err)
	}
	runEpisode(e2, func() bool { return e2.State() == EventsLive }, "эпизод 2: нет live после обхода долга")

	// Эпизод 3 — старт с долгом walk-pending: курсор принят, прошлый обход
	// начат и не завершён.
	meta3 := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	walks3 := &walkRecorder{}
	e3 := newStreamEvents(t, meta3, EventsHooks{Walk: walks3.hook}, shortStreamCfg())
	if err := e3.cursor.Reset([]byte("cur-pending")); err != nil {
		t.Fatalf("Reset (эпизод 3): %v", err)
	}
	if err := e3.cursor.MarkFullWalkStarted(); err != nil {
		t.Fatalf("MarkFullWalkStarted (эпизод 3): %v", err)
	}
	runEpisode(e3, func() bool { return e3.State() == EventsLive }, "эпизод 3: нет live после обхода долга")

	want := []string{
		"state=syncing reason=no-cursor",
		"state=live reason=walk-done",
		"state=live reason=cursor-accepted",
		"state=syncing reason=cursor-expired",
		"state=live reason=walk-done",
		"state=degraded reason=unimplemented",
		"state=degraded reason=protocol",
		"state=degraded reason=permission",
		"state=syncing reason=reconcile-stale",
		"state=live reason=walk-done",
		"state=syncing reason=walk-pending",
		"state=live reason=walk-done",
	}
	got := capturedStateLines(t, hook, baseline)
	if len(got) != len(want) {
		t.Fatalf("строки переходов = %v, ожидается %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("переход %d = %q, ожидается %q (все: %v)", i+1, got[i], want[i], got)
		}
	}
	// Долговые эпизоды исполнили ровно по одному полному обходу своей причины.
	for _, tc := range []struct {
		calls []walkCall
		want  WalkReason
		name  string
	}{
		{walks2.all(), WalkReasonReconcileStale, "эпизод 2"},
		{walks3.all(), WalkReasonWalkPending, "эпизод 3"},
	} {
		if len(tc.calls) != 1 || tc.calls[0].need != NeedFullWalk || tc.calls[0].reason != tc.want {
			t.Fatalf("%s: хук Walk = %+v, ожидается один NeedFullWalk/%s", tc.name, tc.calls, tc.want)
		}
	}
}

// TestEventsDegradedNeverExitsProcess — спека «Деградация не роняет
// процесс»: degraded → строка записана, Run продолжает работу (повторы
// каждые DegradedRetry), процесс жив, завершение — только по отмене ctx.
func TestEventsDegradedNeverExitsProcess(t *testing.T) {
	meta := &fakeStreamMeta{tailErr: statusErr(codes.Unimplemented, "unknown method WatchEvents")}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsDegraded }, "нет degraded при Unimplemented")
	// Повторы продолжаются (не чаще DegradedRetry), процесс жив.
	waitForWithin(t, 3*time.Second, func() bool { return len(meta.openCursors()) >= 3 }, "повторы в degraded прекратились")
	select {
	case err := <-done:
		t.Fatalf("Run завершился сам с %v — деградация роняет процесс", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsProtocolRejectedDegrades — спека «Неподдерживаемая версия
// протокола»: FailedPrecondition «events: unsupported protocol_version» →
// degraded(protocol), повторные попытки не чаще одного раза в
// DegradedRetry.
func TestEventsProtocolRejectedDegrades(t *testing.T) {
	cfg := shortStreamCfg()
	cfg.DegradedRetry = 2 * time.Second // в окне теста повтора быть не должно
	meta := &fakeStreamMeta{tailErr: statusErr(codes.FailedPrecondition, "events: unsupported protocol_version 7")}
	e := newStreamEvents(t, meta, EventsHooks{}, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsDegraded }, "нет degraded(protocol)")
	time.Sleep(100 * time.Millisecond)
	if n := len(meta.openCursors()); n != 1 {
		t.Errorf("открытий стрима %d за окно DegradedRetry, ожидается 1", n)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsRunDegradedRunsFullWalk — спека «Мост выключен»: Unimplemented
// при старте → degraded(unimplemented) + полный обход (degraded-recovery),
// состояние остаётся degraded до появления стрима.
func TestEventsRunDegradedRunsFullWalk(t *testing.T) {
	meta := &fakeStreamMeta{tailErr: statusErr(codes.Unimplemented, "unknown method WatchEvents")}
	walks := &walkRecorder{}
	e := newStreamEvents(t, meta, EventsHooks{Walk: walks.hook}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsDegraded }, "нет degraded")
	calls := walks.all()
	found := false
	for _, c := range calls {
		if c.need == NeedFullWalk && c.reason == WalkReasonDegradedRecovery {
			found = true
		}
	}
	if !found {
		t.Fatalf("degraded не запустил полный обход degraded-recovery: %+v", calls)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsStateMachineDegradedAfterTimeout — спека «Превышено время без
// стрима»: 119 единиц таймаута — состояние прежнее; после 120 (StreamTimeout
// в сокращении) — degraded(stream-timeout); Run продолжает попытки.
func TestEventsStateMachineDegradedAfterTimeout(t *testing.T) {
	cfg := shortStreamCfg()
	cfg.StreamTimeout = 200 * time.Millisecond
	meta := &fakeStreamMeta{tailErr: statusErr(codes.Unavailable, "connection refused")}
	e := newStreamEvents(t, meta, EventsHooks{}, cfg)

	hook := &logCapture{}
	logger.AddHook(hook)
	baseline := len(hook.messages)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	time.Sleep(80 * time.Millisecond) // 40% таймаута — прежнее состояние
	if st := e.State(); st == EventsDegraded {
		t.Fatalf("состояние %s раньше StreamTimeout, ожидается syncing", st)
	}
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsDegraded }, "нет degraded(stream-timeout) после таймаута")
	waitForWithin(t, 3*time.Second, func() bool {
		for _, l := range capturedStateLines(t, hook, baseline) {
			if l == "state=degraded reason=stream-timeout" {
				return true
			}
		}
		return false
	}, "нет строки degraded/stream-timeout")
	// Run жив и продолжает попытки.
	opens := len(meta.openCursors())
	time.Sleep(50 * time.Millisecond)
	if len(meta.openCursors()) == opens {
		t.Error("попытки стрима в degraded прекратились")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsLogLinesHaveNoFatalAndNoPaths — спека «Нет слова FATAL и нет
// путей»: проиграны переходы, батчи, все классы ошибок — ни одна строка
// канала не содержит fatal (в любом регистре) и абсолютного пути (включая
// реальный корень провайдера), gRPC-ошибки — только code=… msg=….
func TestEventsLogLinesHaveNoFatalAndNoPaths(t *testing.T) {
	local := &pb.WatchEvent{Type: pb.WatchEventType_WATCH_EVENT_TYPE_FILE_WRITTEN, Path: "/docs/notes.txt", Inode: 7, Uuid: "u-1"}
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{
			startedFrame("srv-1", 60000),
			batchFrame([]*pb.WatchEvent{local}, "b-1"),
			rejectedFrame(pb.WatchCursorRejectReason_WATCH_CURSOR_REJECT_REASON_INVALID),
		}, endErr: io.EOF}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-2", 60000)},
			endErr: statusErr(codes.PermissionDenied, "events: permission revoked")}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-3", 60000)},
			endErr: statusErr(codes.Internal, "no session for rpc")}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-4", 60000)},
			endErr: statusErr(codes.ResourceExhausted, "events: slow consumer")}},
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-5", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	hook := &logCapture{}
	logger.AddHook(hook)
	baseline := len(hook.messages)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 5*time.Second, func() bool { return len(meta.openCursors()) >= 5 }, "сценарий ошибок не доигран")
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}

	fatalRE := regexp.MustCompile(`(?i)\bfatal\b`)
	pathRE := regexp.MustCompile(`[A-Za-z]:\\|/Users/|\\Users\\`)
	hook.mu.Lock()
	msgs := append([]string(nil), hook.messages[baseline:]...)
	hook.mu.Unlock()
	for _, m := range msgs {
		// строки канала: `[events] …` и `events …` (читатель/применитель)
		if !strings.HasPrefix(m, "[events]") && !strings.HasPrefix(m, "events ") {
			continue
		}
		if fatalRE.MatchString(m) {
			t.Errorf("строка канала содержит FATAL: %q", m)
		}
		if pathRE.MatchString(m) {
			t.Errorf("строка канала содержит абсолютный путь: %q", m)
		}
	}
}

// TestEventsRunStatsLine — строка `[events] stats` раз в StatsInterval
// (design.md D7): формат с девятью полями, без путей.
func TestEventsRunStatsLine(t *testing.T) {
	cfg := shortStreamCfg()
	cfg.StatsInterval = 30 * time.Millisecond
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, cfg)

	hook := &logCapture{}
	logger.AddHook(hook)
	baseline := len(hook.messages)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)

	waitForWithin(t, 3*time.Second, func() bool {
		hook.mu.Lock()
		defer hook.mu.Unlock()
		return strings.Contains(strings.Join(hook.messages[baseline:], "\n"), "[events] stats applied=")
	}, "строка stats не появилась")
	waitForWithin(t, 3*time.Second, func() bool {
		hook.mu.Lock()
		defer hook.mu.Unlock()
		n := strings.Count(strings.Join(hook.messages[baseline:], "\n"), "[events] stats")
		return n >= 2
	}, "stats не повторяется раз в StatsInterval")
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
}

// TestEventsRunShutdownStopsApplier — ctx.Done: Run возвращает nil, буфер
// закрыт, применитель завершён (applyStop закрыт) — без зависаний.
func TestEventsRunShutdownStopsApplier(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live")

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v, ожидается nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
	select {
	case <-e.applyStop:
	default:
		t.Error("применитель не завершился после отмены ctx")
	}
}

// TestEventsRequestWalkNilHook — nil-хук обходов: Run с событиями работает
// без обходов (вердикт старта не паникует), полный цикл до live; хук с
// ошибкой не роняет Run и логирует отказ без путей.
func TestEventsRequestWalkNilHook(t *testing.T) {
	meta := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	e := newStreamEvents(t, meta, EventsHooks{}, shortStreamCfg())
	if err := e.cursor.Reset([]byte("cur-9")); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runEvents(e, ctx)
	waitForWithin(t, 3*time.Second, func() bool { return e.State() == EventsLive }, "нет live с nil-хуком")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run вернул %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run не завершился по отмене ctx")
	}
	// Ошибка хука не роняет Run и не логирует путь (reason=… failed).
	errHook := func(_ context.Context, _ WalkNeed, _ WalkReason) error {
		return fmt.Errorf("walk is not available")
	}
	meta2 := &fakeStreamMeta{steps: []streamStep{
		{stream: &fakeEventsStream{frames: []*pb.WatchEventsResponse{startedFrame("srv-1", 60000)}}},
	}}
	e2 := newStreamEvents(t, meta2, EventsHooks{Walk: errHook}, shortStreamCfg())
	hook := &logCapture{}
	logger.AddHook(hook)
	baseline := len(hook.messages)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := runEvents(e2, ctx2)
	waitForWithin(t, 3*time.Second, func() bool {
		hook.mu.Lock()
		defer hook.mu.Unlock()
		for _, m := range hook.messages[baseline:] {
			if strings.Contains(m, "walk reason=no-cursor failed") {
				return true
			}
		}
		return false
	}, "отказ обхода не отмечен в журнале")
	cancel2()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		t.Fatal("Run (ошибка хука) не завершился по отмене ctx")
	}
}
