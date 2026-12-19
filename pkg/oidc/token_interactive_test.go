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

package oidc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

// mutate_test_job_number: 29

// TestInteractiveGateOncePerProcess — одна интерактивная попытка на процесс
// независимо от числа экземпляров TokenManager (требование «Одна попытка
// интерактивного входа на процесс», сценарий «Второй менеджер в том же процессе»).
// Экземпляры создаются вручную (без newRefreshTestManager — тот сбрасывает
// процессный шлюз посреди теста).
func TestInteractiveGateOncePerProcess(t *testing.T) {
	base := time.Unix(1700000000, 0)
	resetProcessStatesForTest()
	clock := &fakeClock{now: base}
	j := &callJournal{}
	st := newFakeTokenStore(j)
	rf := &fakeRefresher{journal: j}
	lg := &fakeLogin{release: make(chan struct{})}
	h := &logCapture{}
	attachLog(t, h)
	newInstance := func(loginTimeout time.Duration) *TokenManager {
		tm := newTestTokenManager(t, clock, st, rf, lg)
		tm.loginTimeoutOverride = loginTimeout
		t.Cleanup(tm.Stop)
		return tm
	}
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rf.script = []fakeRefreshResp{
		{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}},
		{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}},
		{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}},
	}
	tmA := newInstance(250 * time.Millisecond) // вход прервётся по дедлайну

	done := make(chan error, 1)
	go func() {
		_, err := tmA.BearerToken(context.Background())
		done <- err
	}()
	waitFor(t, func() bool { return lg.calls() == 1 })

	// Второй менеджер того же процесса: вход не запускается — шлюз занят.
	tmB := newInstance(0)
	start := time.Now()
	_, err := tmB.BearerToken(context.Background())
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("second manager waited %s on the busy gate", elapsed)
	}
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("second manager: err = %v", err)
	}
	if lg.calls() != 1 {
		t.Fatalf("login attempts: %d, want 1", lg.calls())
	}
	// Первый вход завершается по дедлайну; состояние «нужен вход» сохраняется.
	if err := <-done; !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("first manager: err = %v", err)
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=login_failed reason=timeout"); n != 1 {
		t.Fatalf("login_failed Warn lines: %d, want 1", n)
	}
	// Третий менеджер после неудачи: шлюз остаётся занятым — без нового входа.
	tmC := newInstance(0)
	if _, err := tmC.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("third manager: err = %v", err)
	}
	if lg.calls() != 1 {
		t.Fatalf("login attempts after failure: %d, want 1", lg.calls())
	}
}

// TestInteractiveAllowedWhenCacheEmpty — пустой кэш и ограниченная политика:
// вход запускается, результат сохранён и подан (требование «Политика
// интерактивного входа», сценарий «Пустой кэш — первый старт»).
func TestInteractiveAllowedWhenCacheEmpty(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, _, lg, h := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	fresh := tokenSetIn(base, time.Hour, time.Hour, "R_LOGIN")
	lg.mu.Lock()
	lg.ts = fresh
	lg.mu.Unlock()

	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if bearer != "Bearer "+fresh.IDToken {
		t.Fatalf("bearer is not the login result")
	}
	if lg.calls() != 1 {
		t.Fatalf("login calls: %d, want 1", lg.calls())
	}
	if st.saves != 1 {
		t.Fatalf("Save calls: %d, want 1 (login result persisted)", st.saves)
	}
	if n := h.countLevel(logrus.InfoLevel, "OIDC_TOKEN event=login_ok"); n != 1 {
		t.Fatalf("login_ok Info lines: %d, want 1", n)
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=login_required reason=no_token interactive=pending"); n != 1 {
		t.Fatalf("login_required pending Warn lines: %d, want 1", n)
	}
}

// TestInteractiveRestrictedPolicyDeniesUnusableCache — непригодный кэш в
// ограниченном режиме даёт ErrLoginRequired без входа (требование «Политика
// интерактивного входа», сценарий «Непригодный кэш в ограниченном режиме»).
func TestInteractiveRestrictedPolicyDeniesUnusableCache(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, lg, h := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}

	_, err := tm.BearerToken(context.Background())
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("err = %v, want ErrLoginRequired", err)
	}
	if lg.calls() != 0 {
		t.Fatalf("login started under restricted policy: %d calls", lg.calls())
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=login_required reason=invalid_grant interactive=denied"); n != 1 {
		t.Fatalf("login_required denied Warn lines: %d, want 1", n)
	}
}

// TestInteractiveStartupPolicyUntilFirstToken — стартовый режим разрешает
// вход, после первого токена повторный отказ даёт ErrLoginRequired без нового
// входа (требование «Политика интерактивного входа», сценарий «Стартовый режим
// до первого токена»).
func TestInteractiveStartupPolicyUntilFirstToken(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, st, rf, lg, h := newRefreshTestManager(t, base)
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	fresh := tokenSetIn(base, time.Hour, time.Hour, "R_LOGIN")
	lg.mu.Lock()
	lg.ts = fresh
	lg.mu.Unlock()

	// Старт: вход запускается и даёт рабочий токен.
	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("first BearerToken: %v", err)
	}
	if bearer != "Bearer "+fresh.IDToken {
		t.Fatalf("bearer is not the login result")
	}
	// Повторный отказ refresh: вход НЕ повторяется.
	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	clock.Advance(46 * time.Minute) // остаток 14 минут — в окне запаса
	_, err = tm.BearerToken(context.Background())
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("second BearerToken: err = %v", err)
	}
	if lg.calls() != 1 {
		t.Fatalf("login repeated after the first token: %d calls", lg.calls())
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=login_required reason=invalid_grant interactive=denied"); n != 1 {
		t.Fatalf("denied Warn lines: %d, want 1", n)
	}
}

// TestInteractiveNeverAfterFirstToken — после первого приобретённого токена
// вход не запускается ни при какой политике (требование «Условия запуска
// интерактивного входа», сценарий «После первого токена — никогда»).
func TestInteractiveNeverAfterFirstToken(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, st, rf, lg, _ := newRefreshTestManager(t, base)
	// Токен приобретён из кэша (adopt — путь loadFromCache).
	tok := tokenSetIn(base, time.Hour, 40*time.Minute, "R1")
	tm.adopt(tok)
	st.setDisk(tok)

	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	clock.Advance(26 * time.Minute) // остаток 14 минут — в окне запаса
	_, err := tm.BearerToken(context.Background())
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("err = %v, want ErrLoginRequired", err)
	}
	if lg.calls() != 0 {
		t.Fatalf("login started after the first token: %d calls", lg.calls())
	}
}

// TestInteractiveFailureKeepsLoginRequired — неудачная попытка (таймаут,
// отмена, ошибка flow) оставляет состояние «нужен вход» (требование «Одна
// попытка интерактивного входа на процесс», сценарий «Таймаут входа»).
func TestInteractiveFailureKeepsLoginRequired(t *testing.T) {
	cases := []struct {
		name  string
		setup func(lg *fakeLogin, tm *TokenManager)
		want  string
	}{
		{"timeout", func(lg *fakeLogin, tm *TokenManager) {
			lg.mu.Lock()
			lg.block = true
			lg.mu.Unlock()
			tm.loginTimeoutOverride = 120 * time.Millisecond
		}, "timeout"},
		{"canceled", func(lg *fakeLogin, tm *TokenManager) {
			lg.mu.Lock()
			lg.err = fmt.Errorf("browser flow: %w", context.Canceled)
			lg.mu.Unlock()
		}, "canceled"},
		{"failed", func(lg *fakeLogin, tm *TokenManager) {
			lg.mu.Lock()
			lg.err = errors.New("callback port is busy")
			lg.mu.Unlock()
		}, "failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := time.Unix(1700000000, 0)
			tm, _, _, _, lg, h := newRefreshTestManager(t, base)
			c.setup(lg, tm)

			_, err := tm.BearerToken(context.Background())
			if !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("err = %v, want ErrLoginRequired", err)
			}
			if !strings.Contains(err.Error(), "oidc: login required ("+c.want+")") {
				t.Fatalf("error text = %q", err.Error())
			}
			sub := fmt.Sprintf("OIDC_TOKEN event=login_failed reason=%s", c.want)
			if n := h.countLevel(logrus.WarnLevel, sub); n != 1 {
				t.Fatalf("Warn %q: %d lines, want 1", sub, n)
			}
			// Состояние сохранено: повторный вызов без новой попытки входа.
			n := lg.calls()
			if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("second call: err = %v", err)
			}
			if lg.calls() != n {
				t.Fatalf("login retried after failure")
			}
		})
	}
}

// TestInteractiveProbesNeverLogin — пробы не запускают вход (требование
// «Параметры интерактивного входа», сценарий «Проба не запускает вход»).
func TestInteractiveProbesNeverLogin(t *testing.T) {
	base := time.Unix(1700000000, 0)
	// Пустой кэш.
	{
		tm, _, _, _, lg, _ := newRefreshTestManager(t, base)
		if got := tm.CachedBearerToken(context.Background()); got != "" {
			t.Fatalf("CachedBearerToken = %q, want empty", got)
		}
		if got := tm.Subject(context.Background()); got != "" {
			t.Fatalf("Subject = %q, want empty", got)
		}
		if lg.calls() != 0 {
			t.Fatalf("probe started the login: %d calls", lg.calls())
		}
	}
	// Непригодный кэш (истёкший набор в памяти).
	{
		tm, _, _, _, lg, _ := newRefreshTestManager(t, base)
		seedToken(tm, tokenSetIn(base, time.Hour, 0, "R1"))
		if got := tm.CachedBearerToken(context.Background()); got != "" {
			t.Fatalf("CachedBearerToken = %q, want empty", got)
		}
		if got := tm.Subject(context.Background()); got != "" {
			t.Fatalf("Subject = %q, want empty", got)
		}
		if lg.calls() != 0 {
			t.Fatalf("probe started the login: %d calls", lg.calls())
		}
	}
}

// TestTokenManagerRepeatedLoginRequiredIsQuiet — повторный переход с той же
// причиной пишется debug, через интервал — снова Warn, иная причина — Warn
// (требование «Повторный переход в „нужен вход" не спамит Warn»).
func TestTokenManagerRepeatedLoginRequiredIsQuiet(t *testing.T) {
	base := time.Unix(1700000000, 0)
	clock := &fakeClock{now: base}
	j := &callJournal{}
	newInstance := func() (*TokenManager, *fakeTokenStore, *fakeRefresher, *fakeLogin) {
		st := newFakeTokenStore(j)
		rf := &fakeRefresher{journal: j}
		lg := &fakeLogin{}
		tm := newTestTokenManager(t, clock, st, rf, lg)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		return tm, st, rf, lg
	}
	resetProcessStatesForTest()
	h := &logCapture{}
	attachLog(t, h)
	// Демпфер пишет повторный переход уровнем debug — поднимаем уровень,
	// чтобы хук увидел строку (в prod-логе она видна только в debug).
	oldLevel := tmLogger.GetLevel()
	tmLogger.SetLevel(logrus.DebugLevel)
	t.Cleanup(func() { tmLogger.SetLevel(oldLevel) })

	// t: первый экземпляр — Warn.
	tmA, stA, rfA, _ := newInstance()
	stA.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rfA.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	if _, err := tmA.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("A: err = %v", err)
	}
	// t+30s: второй экземпляр с той же причиной — debug.
	clock.Set(base.Add(30 * time.Second))
	tmB, stB, rfB, _ := newInstance()
	stB.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rfB.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	if _, err := tmB.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("B: err = %v", err)
	}
	// t+10 минут и более: снова Warn.
	clock.Set(base.Add(10*time.Minute + time.Second))
	tmC, stC, rfC, _ := newInstance()
	stC.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rfC.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	if _, err := tmC.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("C: err = %v", err)
	}
	// Иная причина — Warn (пустой кэш: вход разрешён и терпит неудачу).
	clock.Set(base.Add(10*time.Minute + 2*time.Second))
	tmD, _, _, lgD := newInstance()
	lgD.mu.Lock()
	lgD.err = errors.New("callback port is busy")
	lgD.mu.Unlock()
	if _, err := tmD.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("D: err = %v", err)
	}

	reason := "OIDC_TOKEN event=login_required reason=invalid_grant"
	if n := h.countLevel(logrus.WarnLevel, reason); n != 2 {
		t.Fatalf("Warn %q: %d lines, want 2 (A and C)", reason, n)
	}
	if n := h.countLevel(logrus.DebugLevel, reason); n != 1 {
		t.Fatalf("Debug %q: %d lines, want 1 (B)", reason, n)
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=login_required reason=no_token"); n != 1 {
		t.Fatalf("Warn for no_token: %d lines, want 1", n)
	}
}

// TestInteractiveLoginNotStartedOrCanceledByStop — Stop() не даёт входу
// начаться после остановки и отменяет уже начатый (решение по ревью: вход мог
// стартовать после Stop и не отменялся им).
func TestInteractiveLoginNotStartedOrCanceledByStop(t *testing.T) {
	base := time.Unix(1700000000, 0)
	// Stop до попытки: вход не запускается вовсе.
	{
		tm, _, st, rf, lg, _ := newRefreshTestManager(t, base)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
		tm.Stop()

		_, err := tm.BearerToken(context.Background())
		if !errors.Is(err, ErrLoginRequired) {
			t.Fatalf("after Stop: err = %v, want ErrLoginRequired", err)
		}
		if lg.calls() != 0 {
			t.Fatalf("login started after Stop: %d calls", lg.calls())
		}
	}
	// Stop во время входа: идущий вход отменяется. Набор есть только на
	// «диске»: в памяти его нет — иначе валидный снимок вернул бы токен до
	// попытки входа (как в TestInteractiveGateOncePerProcess).
	{
		tm, _, st, rf, lg, h := newRefreshTestManager(t, base)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
		lg.mu.Lock()
		lg.release = make(chan struct{})
		lg.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			_, err := tm.BearerToken(context.Background())
			done <- err
		}()
		waitFor(t, func() bool { return lg.calls() == 1 })
		tm.Stop()
		if err := <-done; !errors.Is(err, ErrLoginRequired) {
			t.Fatalf("stopped login: err = %v, want ErrLoginRequired", err)
		}
		if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=login_failed reason=canceled"); n != 1 {
			t.Fatalf("login_failed canceled Warn lines: %d, want 1", n)
		}
	}
}

// TestTokenManagerAuthStateHook — hook получает фронты true, false, true
// (требование «Hook состояния входа», сценарий «Фронты состояния»).
func TestTokenManagerAuthStateHook(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, _, rf, lg, _ := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	var mu sync.Mutex
	var seq []bool
	tm.SetOnLoginRequired(func(loginRequired bool) {
		mu.Lock()
		seq = append(seq, loginRequired)
		mu.Unlock()
	})
	release := make(chan struct{})
	lg.mu.Lock()
	lg.release = release
	lg.ts = tokenSetIn(base, time.Hour, time.Hour, "R_LOGIN")
	lg.mu.Unlock()
	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}

	done := make(chan error, 1)
	go func() {
		_, err := tm.BearerToken(context.Background())
		done <- err
	}()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seq) == 1 && seq[0]
	})
	close(release) // вход завершается успехом → cb(false)
	if err := <-done; err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	// Повторный отказ refresh после истечения токена → cb(true).
	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	clock.Advance(46 * time.Minute)
	if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("second BearerToken: err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seq) != 3 || seq[0] != true || seq[1] != false || seq[2] != true {
		t.Fatalf("hook sequence = %v, want [true false true]", seq)
	}
}
