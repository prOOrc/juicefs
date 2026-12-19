/*
 * JuiceFS, Copyright 2024 Juicedata, Inc.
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

package oidc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prOOrc/oidc-login/pkg/sdk"
	"github.com/prOOrc/oidc-login/pkg/tokencache"
	"github.com/sirupsen/logrus"
)

func TestNewTokenManagerEmptyConfig(t *testing.T) {
	_, err := NewTokenManager(Config{})
	if err == nil {
		t.Fatal("expected error for empty config")
	}
}

func TestGenerateState(t *testing.T) {
	s1 := GenerateState()
	s2 := GenerateState()
	if s1 == s2 {
		t.Error("GenerateState should produce unique values")
	}
	if len(s1) == 0 {
		t.Error("GenerateState should not return empty string")
	}
}

// fakeClock — инъекция времени: тест двигает now вручную (design D3).
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// callJournal — общий журнал порядка вызовов фейков (Lock → FindByKey →
// Refresh → Save → Unlock, задача 2.4).
type callJournal struct {
	mu    sync.Mutex
	items []string
}

func (j *callJournal) add(item string) {
	j.mu.Lock()
	j.items = append(j.items, item)
	j.mu.Unlock()
}

func (j *callJournal) snapshot() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.items...)
}

func (j *callJournal) count(item string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, it := range j.items {
		if it == item {
			n++
		}
	}
	return n
}

// fakeTokenStore — набор в памяти («диск»), счётчики Lock/FindByKey/Save,
// общий журнал вызовов, режим «блокировка занята» (задача 1.3).
type fakeTokenStore struct {
	mu        sync.Mutex
	sets      map[string]*sdk.TokenSet // «диск»; один набор в тестах — ключ "disk"
	failSaves int                      // первые N вызовов Save возвращают ошибку
	lockErr   error                    // Lock отвечает ошибкой
	lockBusy  bool                     // Lock блокируется навсегда (занято другим процессом)
	journal   *callJournal
	locks     int
	finds     int
	saves     int
}

func newFakeTokenStore(j *callJournal) *fakeTokenStore {
	return &fakeTokenStore{sets: map[string]*sdk.TokenSet{}, journal: j}
}

func (s *fakeTokenStore) setDisk(ts *sdk.TokenSet) {
	s.mu.Lock()
	s.sets["disk"] = ts
	s.mu.Unlock()
}

func (s *fakeTokenStore) disk() *sdk.TokenSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sets["disk"]
}

// savesCount читает счётчик Save под мьютексом — фоновый цикл пишет его из
// другой горутины (гонка данных в TestTokenManagerRefresherLoopStops, ревью).
func (s *fakeTokenStore) savesCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves
}

func (s *fakeTokenStore) FindByKey(config tokencache.Config, key tokencache.Key) (*sdk.TokenSet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finds++
	s.journal.add("FindByKey")
	ts, ok := s.sets["disk"]
	if !ok {
		return nil, errors.New("no token file")
	}
	return ts, nil
}

func (s *fakeTokenStore) Save(config tokencache.Config, key tokencache.Key, tokenSet sdk.TokenSet) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	s.journal.add("Save")
	if s.failSaves > 0 {
		s.failSaves--
		return errors.New("disk full")
	}
	cp := tokenSet
	s.sets["disk"] = &cp
	return nil
}

func (s *fakeTokenStore) Lock(config tokencache.Config, key tokencache.Key) (io.Closer, error) {
	s.mu.Lock()
	s.locks++
	s.journal.add("Lock")
	busy, lerr := s.lockBusy, s.lockErr
	s.mu.Unlock()
	if lerr != nil {
		return nil, lerr
	}
	if busy {
		// Занято навсегда: lockCache уходит по таймауту, горутина остаётся
		// ждать (тестовый процесс короткоживущий).
		<-make(chan struct{})
	}
	return &fakeUnlock{s: s}, nil
}

type fakeUnlock struct {
	s *fakeTokenStore
}

func (u *fakeUnlock) Close() error {
	u.s.mu.Lock()
	u.s.journal.add("Unlock")
	u.s.mu.Unlock()
	return nil
}

// fakeRefreshResp — один шаг сценария fakeRefresher.
type fakeRefreshResp struct {
	ts    *sdk.TokenSet
	err   error
	block bool // блокируется до отмены ctx (идущий refresh)
}

// fakeRefresher — сценарий ответов: успех с ротацией, *oauth2.RetrieveError,
// транзиентная ошибка, блокировка до отмены ctx (задача 1.3).
type fakeRefresher struct {
	mu       sync.Mutex
	script   []fakeRefreshResp
	fallback *fakeRefreshResp // ответ после исчерпания сценария
	onCall   func()           // хук теста: сработает перед ответом (ротация диска)
	journal  *callJournal
	callsN   int
	with     []string // значения refresh-токенов по вызовам (фейковые)
}

func (r *fakeRefresher) Refresh(ctx context.Context, refreshToken string) (*sdk.TokenSet, error) {
	r.mu.Lock()
	r.callsN++
	r.with = append(r.with, refreshToken)
	r.journal.add("Refresh")
	var step fakeRefreshResp
	switch {
	case len(r.script) > 0:
		step = r.script[0]
		r.script = r.script[1:]
	case r.fallback != nil:
		step = *r.fallback
	default:
		r.mu.Unlock()
		return nil, errors.New("no scripted refresh response")
	}
	onCall := r.onCall
	r.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	if step.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return step.ts, step.err
}

func (r *fakeRefresher) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.callsN
}

func (r *fakeRefresher) lastToken() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.with) == 0 {
		return ""
	}
	return r.with[len(r.with)-1]
}

// fakeLogin — сценарий интерактивного входа: успех/ошибка/блокировка (задача 1.3).
type fakeLogin struct {
	mu      sync.Mutex
	ts      *sdk.TokenSet
	err     error
	block   bool          // блокируется до отмены ctx
	release chan struct{} // если задан — ждать закрытия канала
	callsN  int
	onStart func()
}

func (l *fakeLogin) Do(ctx context.Context) (*sdk.TokenSet, error) {
	l.mu.Lock()
	l.callsN++
	onStart := l.onStart
	block, release, ts, err := l.block, l.release, l.ts, l.err
	l.mu.Unlock()
	if onStart != nil {
		onStart()
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return ts, err
}

func (l *fakeLogin) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.callsN
}

// newTestTokenManager собирает менеджер с фейковыми deps напрямую, без sdk.New
// (задача 1.3). Часы — фейковые от base.
func newTestTokenManager(t *testing.T, clock *fakeClock, st *fakeTokenStore, rf *fakeRefresher, lg *fakeLogin) *TokenManager {
	t.Helper()
	tm, err := NewTokenManager(Config{IssuerURL: "https://idp.example", ClientID: "test-client"})
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	tm.now = clock.Now
	tm.deps = &tokenDeps{
		refresher: rf,
		store:     st,
		login:     lg,
		cacheCfg:  tokencache.Config{Directory: "test-cache-dir", Storage: tokencache.StorageDisk},
		cacheKey:  tokencache.Key{},
	}
	return tm
}

// seedToken кладёт in-memory набор, минуя acquire (без логов и hook'ов).
func seedToken(tm *TokenManager, tok *sdk.TokenSet) {
	tm.mu.Lock()
	tm.cur = tok
	tm.mu.Unlock()
}

// unsignedIDToken — JWT без подписи (header.payload.sig): обёртка подпись не
// проверяет — достаточно payload с sub/iat/exp (задача 1.3).
func unsignedIDToken(sub string, iat, exp time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, err := json.Marshal(struct {
		Sub string `json:"sub"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}{sub, iat.Unix(), exp.Unix()})
	if err != nil {
		panic(err)
	}
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// logCapture — hook на tmLogger: пишет текст и уровень строк (образец —
// pkg/cfprovider/provider_test.go:38, задача 1.3).
type logCapture struct {
	mu       sync.Mutex
	messages []string
	levels   []logrus.Level
}

func (h *logCapture) Fire(e *logrus.Entry) error {
	h.mu.Lock()
	h.messages = append(h.messages, e.Message)
	h.levels = append(h.levels, e.Level)
	h.mu.Unlock()
	return nil
}

func (h *logCapture) Levels() []logrus.Level { return logrus.AllLevels }

func (h *logCapture) count(substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.messages {
		if strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

// countLevel — число строк с подстрокой на заданном уровне (требование
// «Журнал событий токена»: Info/Warn).
func (h *logCapture) countLevel(level logrus.Level, substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for i, m := range h.messages {
		if h.levels[i] == level && strings.Contains(m, substr) {
			n++
		}
	}
	return n
}

func (h *logCapture) lines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.messages...)
}

// resetInteractiveGateForTest сбрасывает процессный шлюз входа (design D5).
func resetInteractiveGateForTest() {
	interactiveGate.Store(false)
}

// resetRejectedRefreshTokensForTest очищает заметку отвергнутых refresh-токенов
// (design D12).
func resetRejectedRefreshTokensForTest() {
	rejectedRefreshTokens.Range(func(k, _ interface{}) bool {
		rejectedRefreshTokens.Delete(k)
		return true
	})
}

// resetLoginRequiredWarnForTest очищает демпфер Warn (design D13).
func resetLoginRequiredWarnForTest() {
	loginRequiredWarn.mu.Lock()
	loginRequiredWarn.last = map[string]time.Time{}
	loginRequiredWarn.mu.Unlock()
}

// resetProcessStatesForTest — общий сброс процессных состояний design.md D5,
// D12, D13; каждый тест групп 2–3 начинается с него.
func resetProcessStatesForTest() {
	resetInteractiveGateForTest()
	resetRejectedRefreshTokensForTest()
	resetLoginRequiredWarnForTest()
}

// waitFor — условное ожидание с таймаутом (для горутин фейков).
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within 2s")
}

// tokenSetOf — набор из фейковых значений (секреты только фейковые).
func tokenSetOf(idToken, refreshToken string) *sdk.TokenSet {
	return &sdk.TokenSet{AccessToken: "fake-access-" + strings.Repeat("a", 8), IDToken: idToken, RefreshToken: refreshToken}
}

// attachLog — ставит hook и регистрирует снятие по завершении теста
// (logrus.Logger не имеет RemoveHook — сбрасываем карту hooks; syslog-hook в
// тестах не установлен).
func attachLog(t *testing.T, h *logCapture) {
	t.Helper()
	tmLogger.AddHook(h)
	t.Cleanup(func() {
		tmLogger.Hooks = logrus.LevelHooks{}
	})
}
