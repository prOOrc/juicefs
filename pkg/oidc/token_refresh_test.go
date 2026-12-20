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
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prOOrc/oidc-login/pkg/sdk"
	"github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

// mutate_test_job_number: 28

// Фейковые значения секретов для тестов диагностики (никаких реальных токенов).
const (
	fakeAccessSecret  = "FAKE-access-secret-value-0123456789abcdef0123456789"
	fakeIDSecret      = "FAKE-id-secret-value-0123456789abcdef0123456789abcdef"
	fakeRefreshSecret = "FAKE-refresh-secret-value-0123456789abcdef01234567"
)

// newRefreshTestManager — менеджер с фейками, сброс процессных состояний
// (design D5/D12/D13), фейковые часы от base и захват лога.
func newRefreshTestManager(t *testing.T, base time.Time) (*TokenManager, *fakeClock, *fakeTokenStore, *fakeRefresher, *fakeLogin, *logCapture) {
	t.Helper()
	resetProcessStatesForTest()
	clock := &fakeClock{now: base}
	j := &callJournal{}
	st := newFakeTokenStore(j)
	rf := &fakeRefresher{journal: j}
	lg := &fakeLogin{}
	tm := newTestTokenManager(t, clock, st, rf, lg)
	h := &logCapture{}
	attachLog(t, h)
	t.Cleanup(tm.Stop)
	return tm, clock, st, rf, lg, h
}

// seedIDToken — ID-токен с заданным окном относительно base.
func seedIDToken(base time.Time, lifetime, remaining time.Duration) string {
	return unsignedIDToken("user-1", base.Add(-lifetime+remaining), base.Add(remaining))
}

// tokenSetIn — набор с заданным окном и refresh-токеном (фейковые значения).
func tokenSetIn(base time.Time, lifetime, remaining time.Duration, refreshToken string) *sdk.TokenSet {
	return &sdk.TokenSet{
		AccessToken:  fakeAccessSecret,
		IDToken:      seedIDToken(base, lifetime, remaining),
		RefreshToken: refreshToken,
	}
}

// TestRefreshMarginForLifetime — границы запаса (design D2, требование
// «Запас проактивного refresh»).
func TestRefreshMarginForLifetime(t *testing.T) {
	base := time.Unix(1700000000, 0)
	cases := []struct {
		name string
		exp  time.Time
		iat  time.Time
		want time.Duration
	}{
		{"4h clamps to 15m", base.Add(4 * time.Hour), base, 15 * time.Minute},
		{"60m clamps to 15m", base.Add(time.Hour), base, 15 * time.Minute},
		{"10m gives 2m30s", base.Add(10 * time.Minute), base, 2*time.Minute + 30*time.Second},
		{"1m clamps up to 2m", base.Add(time.Minute), base, 2 * time.Minute},
		{"no iat gives 10m", base.Add(time.Hour), time.Time{}, 10 * time.Minute},
		{"iat >= exp gives 10m", base.Add(time.Hour), base.Add(time.Hour), 10 * time.Minute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := refreshMargin(c.exp, c.iat); got != c.want {
				t.Fatalf("refreshMargin = %s, want %s", got, c.want)
			}
		})
	}
}

// TestTokenManagerProactiveRefreshInsideWindow — refresh начинается в окне
// запаса и не начинается вне его (требования «Проактивный refresh»,
// «Токен вне окна обновления подаётся без refresh»).
func TestTokenManagerProactiveRefreshInsideWindow(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, st, rf, _, h := newRefreshTestManager(t, base)
	st.setDisk(tokenSetIn(base, time.Hour, 16*time.Minute, "R1"))
	seedToken(tm, tokenSetIn(base, time.Hour, 16*time.Minute, "R1"))
	rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R2")}}

	// 16 минут до exp: вне окна — refresh нет, токен прежний.
	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if bearer != "Bearer "+seedIDToken(base, time.Hour, 16*time.Minute) {
		t.Fatalf("bearer mismatch outside window")
	}
	if rf.calls() != 0 {
		t.Fatalf("refresh outside the window: %d calls", rf.calls())
	}

	// 15 минут до exp: окно — refresh выполняется, набор сохранён, bearer новый.
	clock.Advance(time.Minute)
	bearer, err = tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken in window: %v", err)
	}
	if rf.calls() != 1 {
		t.Fatalf("refresh in window: %d calls, want 1", rf.calls())
	}
	if st.saves < 1 {
		t.Fatalf("Save not called on refresh")
	}
	if bearer == "Bearer "+seedIDToken(base, time.Hour, 15*time.Minute) {
		t.Fatalf("bearer was not replaced by the rotated set")
	}
	if n := h.countLevel(logrus.InfoLevel, "OIDC_TOKEN event=refresh_ok source=refresh"); n != 1 {
		t.Fatalf("refresh_ok Info lines: %d, want 1", n)
	}
}

// TestTokenManagerTransientFailureBackoffAndGraceToken — ретраи с нарастающей
// паузой (t, t+15с, t+45с, t+105с, t+225с); неудачная попытка и пауза между
// попытками подают прежний токен, пока валиден; после истечения —
// ErrTokenUnavailable, не ErrLoginRequired (требования
// «Ретраи refresh с нарастающей паузой», «Прежний токен подаётся во время ретраев»).
func TestTokenManagerTransientFailureBackoffAndGraceToken(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, st, rf, _, h := newRefreshTestManager(t, base)
	// Токен живёт ещё 2 минуты: попытки в окне, прежний токен валиден.
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	st.setDisk(tokenSetIn(base, time.Hour, 2*time.Minute, "R1"))
	seedToken(tm, tokenSetIn(base, time.Hour, 2*time.Minute, "R1"))
	transient := errors.New("connection reset by peer")
	rf.script = []fakeRefreshResp{
		{err: transient}, {err: transient}, {err: transient}, {err: transient},
		{ts: tokenSetIn(base, time.Hour, time.Hour, "R2")},
	}

	old := seedIDToken(base, time.Hour, 2*time.Minute)
	// t: первая попытка — неудача, календарь отодвигает следующую на 15 с;
	// RPC получает прежний валидный токен (требование «Прежний токен
	// подаётся во время ретраев», решение оркестратора по ревью).
	if _, err := tm.BearerToken(context.Background()); err != nil {
		t.Fatalf("first attempt: err = %v, want the still-valid old token", err)
	}
	// t+1s: между попытками — прежний токен.
	clock.Advance(time.Second)
	bearer, err := tm.BearerToken(context.Background())
	if err != nil || bearer != "Bearer "+old {
		t.Fatalf("between attempts: bearer=%q err=%v", bearer, err)
	}
	// t+14s: календарь ещё держит — прежний токен без refresh.
	clock.Advance(13 * time.Second)
	if _, err := tm.BearerToken(context.Background()); err != nil {
		t.Fatalf("within backoff: %v", err)
	}
	if rf.calls() != 1 {
		t.Fatalf("refresh fired within backoff: %d calls", rf.calls())
	}
	// t+15s, t+45s: попытки 2-3 — неудачи (паузы 30 с, 60 с), токен ещё
	// валиден — прежний токен без ошибки.
	clock.Set(base.Add(15 * time.Second))
	bearer, err = tm.BearerToken(context.Background())
	if err != nil || bearer != "Bearer "+old {
		t.Fatalf("attempt 2: bearer=%q err=%v, want the old token", bearer, err)
	}
	clock.Set(base.Add(45 * time.Second))
	bearer, err = tm.BearerToken(context.Background())
	if err != nil || bearer != "Bearer "+old {
		t.Fatalf("attempt 3: bearer=%q err=%v, want the old token", bearer, err)
	}
	// t+105s: попытка 4 — неудача; запас токена истёк (остаток 15 с меньше
	// skew 30 с) — ErrTokenUnavailable (требование «Прежний токен подаётся
	// во время ретраев», сценарий «Токен истёк во время ретраев»).
	clock.Set(base.Add(105 * time.Second))
	if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrTokenUnavailable) {
		t.Fatalf("attempt 4: err = %v", err)
	}
	if rf.calls() != 4 {
		t.Fatalf("after attempt 4: %d refresh calls, want 4", rf.calls())
	}
	// Токен истёк (t+105s > exp-30s): между попытками — ErrTokenUnavailable.
	clock.Advance(5 * time.Second)
	if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrTokenUnavailable) ||
		errors.Is(err, ErrLoginRequired) {
		t.Fatalf("after expiry: err = %v", err)
	}
	// t+225s: пятая попытка — успех.
	clock.Set(base.Add(225 * time.Second))
	bearer, err = tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("final attempt: %v", err)
	}
	if bearer == "Bearer "+old {
		t.Fatalf("bearer was not replaced after success")
	}
	// Warn-строки refresh_failed: attempt=1..4 (reason=verify_failed —
	// произвольная ошибка без классифицируемых обёрток).
	for n := 1; n <= 4; n++ {
		sub := fmt.Sprintf("OIDC_TOKEN event=refresh_failed reason=verify_failed attempt=%d", n)
		if c := h.countLevel(logrus.WarnLevel, sub); c != 1 {
			t.Fatalf("Warn %q: %d lines, want 1", sub, c)
		}
	}
}

// TestTokenManagerPermanentRejectionIsLoginRequired — клиентские ошибки
// RFC 6749 §5.2 переводят в sticky-состояние «нужен вход» (требование
// «Постоянный отказ refresh означает „нужен вход"»).
func TestTokenManagerPermanentRejectionIsLoginRequired(t *testing.T) {
	codes := []string{"invalid_grant", "invalid_client", "unauthorized_client",
		"invalid_request", "unsupported_grant_type", "invalid_scope"}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			base := time.Unix(1700000000, 0)
			tm, _, st, rf, lg, h := newRefreshTestManager(t, base)
			tm.SetInteractivePolicy(InteractiveOnlyWithoutCache) // непригодный кэш: вход запрещён
			st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
			seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
			rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: code}}}

			_, err := tm.BearerToken(context.Background())
			if !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("err = %v, want ErrLoginRequired", err)
			}
			if !strings.Contains(err.Error(), "oidc: login required ("+code+")") {
				t.Fatalf("error text = %q", err.Error())
			}
			sub := fmt.Sprintf("OIDC_TOKEN event=login_required reason=%s", code)
			if n := h.countLevel(logrus.WarnLevel, sub); n != 1 {
				t.Fatalf("Warn %q: %d lines, want 1", sub, n)
			}
			// Sticky: повторные вызовы без refresh.
			if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
				t.Fatalf("second call: err = %v", err)
			}
			if rf.calls() != 1 {
				t.Fatalf("refresh repeated: %d calls", rf.calls())
			}
			if lg.calls() != 0 {
				t.Fatalf("login started under restricted policy")
			}
		})
	}
}

// TestTokenManagerAdoptsTokenRotatedByAnotherProcess — набор с более поздним
// exp на диске принимается без refresh (требование «Приём набора, ротированного
// другим процессом»).
func TestTokenManagerAdoptsTokenRotatedByAnotherProcess(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, _, h := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	seedToken(tm, tokenSetIn(base, time.Hour, 10*time.Minute, "R1")) // exp T+10м — в окне
	st.setDisk(tokenSetIn(base, time.Hour, 55*time.Minute, "R2"))    // exp T+55м — вне окна

	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if bearer != "Bearer "+seedIDToken(base, time.Hour, 55*time.Minute) {
		t.Fatalf("bearer is not the disk set")
	}
	if rf.calls() != 0 {
		t.Fatalf("refresh spent on adoption: %d calls", rf.calls())
	}
	if n := h.countLevel(logrus.InfoLevel, "OIDC_TOKEN event=adopted source=cache"); n != 1 {
		t.Fatalf("adopted Info lines: %d, want 1", n)
	}
}

// TestTokenManagerKeepsNewerInMemoryTokenWhenDiskIsStale — при более новом
// наборе в памяти refresh идёт refresh-токеном из памяти (требование
// «Перечитывание кэша под межпроцессной блокировкой», сценарий «Диск старее памяти»).
func TestTokenManagerKeepsNewerInMemoryTokenWhenDiskIsStale(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	seedToken(tm, tokenSetIn(base, time.Hour, 10*time.Minute, "R_MEM")) // exp T+10м
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R_DISK"))    // exp T+5м — старее
	rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R_NEW")}}

	if _, err := tm.BearerToken(context.Background()); err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if got := rf.lastToken(); got != "R_MEM" {
		t.Fatalf("refresh used %q, want memory token R_MEM", got)
	}
}

// TestTokenManagerRereadsAfterRejectedRefresh — после постоянного отказа
// менеджер перечитывает файл и принимает появившийся валидный набор
// (требование «Приём набора, ротированного другим процессом», сценарий
// «Набор появился после отказа»).
func TestTokenManagerRereadsAfterRejectedRefresh(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, lg, _ := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rotated := tokenSetIn(base, time.Hour, 55*time.Minute, "R2")
	rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
	rf.onCall = func() {
		st.setDisk(rotated) // другой процесс записал свежий набор за время запроса
	}

	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v (want adopted set)", err)
	}
	if bearer != "Bearer "+rotated.IDToken {
		t.Fatalf("bearer is not the rotated set")
	}
	if lg.calls() != 0 {
		t.Fatalf("login started despite adoption")
	}
}

// TestTokenManagerRefreshUnderCacheLock — порядок критической секции
// Lock → FindByKey → Refresh → Save → Unlock (требование «Перечитывание кэша
// под межпроцессной блокировкой», сценарий «Порядок под блокировкой»).
func TestTokenManagerRefreshUnderCacheLock(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R2")}}

	if _, err := tm.BearerToken(context.Background()); err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	want := []string{"Lock", "FindByKey", "Refresh", "Save", "Unlock"}
	got := st.journal.snapshot()
	if len(got) != len(want) {
		t.Fatalf("journal = %v, want %v", got, want)
	}
	for i, item := range want {
		if got[i] != item {
			t.Fatalf("journal = %v, want %v", got, want)
		}
	}
}

// TestTokenManagerCacheLockTimeoutIsTransient — занятая блокировка даёт
// транзиентный отказ без входа в login required (требование «Ожидание
// блокировки кэша»).
func TestTokenManagerCacheLockTimeoutIsTransient(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, lg, h := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	tm.cacheLockTimeoutOverride = 100 * time.Millisecond
	seedToken(tm, tokenSetIn(base, time.Hour, -5*time.Minute, "R1")) // истёкший
	st.lockBusy = true

	start := time.Now()
	_, err := tm.BearerToken(context.Background())
	if time.Since(start) > 3*time.Second {
		t.Fatalf("lock wait exceeded the override: %s", time.Since(start))
	}
	if !errors.Is(err, ErrTokenUnavailable) || errors.Is(err, ErrLoginRequired) {
		t.Fatalf("err = %v, want transient ErrTokenUnavailable", err)
	}
	if rf.calls() != 0 {
		t.Fatalf("refresh ran without the lock: %d calls", rf.calls())
	}
	if lg.calls() != 0 {
		t.Fatalf("login started on lock timeout")
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=refresh_skipped reason=lock_timeout"); n != 1 {
		t.Fatalf("refresh_skipped Warn lines: %d, want 1", n)
	}
}

// TestTokenManagerDoesNotWaitWhenRefreshInFlight — валидный токен подаётся
// без ожидания идущего refresh (требование «Запрос не ждёт идущий refresh»).
func TestTokenManagerDoesNotWaitWhenRefreshInFlight(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
	seedToken(tm, tokenSetIn(base, time.Hour, 10*time.Minute, "R1")) // в окне
	st.setDisk(tokenSetIn(base, time.Hour, 10*time.Minute, "R1"))
	rf.script = []fakeRefreshResp{{block: true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tm.token(ctx, acquireBackground)
	}()
	waitFor(t, func() bool { return rf.calls() == 1 })

	start := time.Now()
	bearer, err := tm.BearerToken(context.Background())
	elapsed := time.Since(start)
	cancel()
	<-done
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("BearerToken waited on the in-flight refresh: %s", elapsed)
	}
	if bearer != "Bearer "+seedIDToken(base, time.Hour, 10*time.Minute) {
		t.Fatalf("bearer is not the current token")
	}
}

// TestTokenManagerRotatedTokenSavedBeforeUse — набор сохраняется до возврата
// (требование «Обновлённый набор сохраняется до использования»).
func TestTokenManagerRotatedTokenSavedBeforeUse(t *testing.T) {
	base := time.Unix(1700000000, 0)
	// Две неудачных записи и одна успешная: Save вызван трижды.
	{
		tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R2")}}
		st.failSaves = 2

		bearer, err := tm.BearerToken(context.Background())
		if err != nil {
			t.Fatalf("BearerToken: %v", err)
		}
		if st.saves != 3 {
			t.Fatalf("Save calls: %d, want 3", st.saves)
		}
		if bearer != "Bearer "+tokenSetIn(base, time.Hour, time.Hour, "R2").IDToken {
			t.Fatalf("bearer is not the rotated set")
		}
	}
	// Все записи неудачны: Warn save_failed, набор всё равно используется.
	{
		tm, _, st, rf, _, h := newRefreshTestManager(t, base)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R2")}}
		st.failSaves = 10

		bearer, err := tm.BearerToken(context.Background())
		if err != nil {
			t.Fatalf("BearerToken: %v", err)
		}
		if st.saves != 3 {
			t.Fatalf("Save calls: %d, want 3", st.saves)
		}
		if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=save_failed attempts=3"); n != 1 {
			t.Fatalf("save_failed Warn lines: %d, want 1", n)
		}
		if bearer != "Bearer "+tokenSetIn(base, time.Hour, time.Hour, "R2").IDToken {
			t.Fatalf("in-memory token not used after save failure")
		}
	}
}

// timeoutErr — фейковая сетевая ошибка таймаута (net.Error с Timeout()).
type timeoutErr struct{}

func (e *timeoutErr) Error() string   { return "i/o timeout" }
func (e *timeoutErr) Timeout() bool   { return true }
func (e *timeoutErr) Temporary() bool { return true }

// TestClassifyRefreshError — причина и признак постоянства по классам ошибок
// (требование «Постоянный отказ refresh означает „нужен вход"», сценарий
// «Классификация ошибок»).
func TestClassifyRefreshError(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		reason    string
		permanent bool
	}{
		{"client error", &oauth2.RetrieveError{ErrorCode: "invalid_grant"}, "invalid_grant", true},
		{"other oauth2 code", &oauth2.RetrieveError{ErrorCode: "temporarily_unavailable"}, "oauth2_temporarily_unavailable", false},
		{"server_error", &oauth2.RetrieveError{ErrorCode: "server_error"}, "oauth2_server_error", false},
		{"http status without code", &oauth2.RetrieveError{Response: &http.Response{StatusCode: 503}}, "http_503", false},
		{"deadline exceeded", fmt.Errorf("client.Refresh: %w", context.DeadlineExceeded), "timeout", false},
		{"network timeout", fmt.Errorf("client.Refresh: %w", &timeoutErr{}), "timeout", false},
		{"canceled", fmt.Errorf("client.Refresh: %w", context.Canceled), "canceled", false},
		{"tls", fmt.Errorf("client.Refresh: %w", &net.OpError{Op: "dial", Err: x509.UnknownAuthorityError{}}), "tls", false},
		{"network", fmt.Errorf("client.Refresh: %w", &net.OpError{Op: "dial", Err: errors.New("connection refused")}), "network", false},
		{"verify failed", errors.New("id_token is missing in the token response"), "verify_failed", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason, permanent := classifyRefreshError(c.err)
			if reason != c.reason || permanent != c.permanent {
				t.Fatalf("classifyRefreshError = (%q, %v), want (%q, %v)", reason, permanent, c.reason, c.permanent)
			}
		})
	}
}

// TestTokenManagerCachedBearerAndSubjectNeverBlock — пробы не блокируются
// идущим refresh и не подают почти истёкший токен (требование «Неблокирующая
// проба токена»).
func TestTokenManagerCachedBearerAndSubjectNeverBlock(t *testing.T) {
	base := time.Unix(1700000000, 0)
	// Refresh заблокирован: обе пробы завершаются менее чем за 100 мс.
	{
		tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
		tok := tokenSetIn(base, time.Hour, 10*time.Minute, "R1")
		seedToken(tm, tok)
		st.setDisk(tok)
		rf.script = []fakeRefreshResp{{block: true}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = tm.token(ctx, acquireBackground)
		}()
		waitFor(t, func() bool { return rf.calls() == 1 })

		start := time.Now()
		bearer := tm.CachedBearerToken(context.Background())
		sub := tm.Subject(context.Background())
		elapsed := time.Since(start)
		cancel()
		<-done
		if elapsed > 100*time.Millisecond {
			t.Fatalf("probes waited on the in-flight refresh: %s", elapsed)
		}
		if bearer != "Bearer "+tok.IDToken {
			t.Fatalf("CachedBearerToken = %q", bearer)
		}
		if sub != "user-1" {
			t.Fatalf("Subject = %q, want user-1", sub)
		}
	}
	// Остаток 30 секунд и менее: пустая строка.
	{
		tm, _, _, _, _, _ := newRefreshTestManager(t, base)
		seedToken(tm, tokenSetIn(base, time.Hour, 29*time.Second, "R1"))
		if got := tm.CachedBearerToken(context.Background()); got != "" {
			t.Fatalf("CachedBearerToken = %q, want empty", got)
		}
		if got := tm.Subject(context.Background()); got != "" {
			t.Fatalf("Subject = %q, want empty", got)
		}
	}
}

// TestTokenManagerLogsNoSecrets — значения токенов и сырые тексты SDK не
// попадают в лог, desc проходит фильтр (требование «Диагностика токена без секретов»).
func TestTokenManagerLogsNoSecrets(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, st, rf, _, h := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
	// Ошибка вида «verifyToken вставил весь токен в текст» и RetrieveError с
	// токенами в описании.
	rf.script = []fakeRefreshResp{
		{err: fmt.Errorf("id_token is missing in the token response: %#v", &sdk.TokenSet{
			AccessToken: fakeAccessSecret, IDToken: fakeIDSecret, RefreshToken: fakeRefreshSecret,
		})},
		{err: &oauth2.RetrieveError{
			ErrorCode:        "invalid_grant",
			ErrorDescription: "The grant for token " + fakeRefreshSecret + " was revoked: " + fakeIDSecret,
		}},
	}

	if _, err := tm.BearerToken(context.Background()); err != nil {
		t.Fatalf("first attempt: err = %v, want the still-valid old token", err)
	}
	// Календарь отодвинут транзиентной неудачей — выходим из паузы.
	clock.Advance(20 * time.Second)
	if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("second attempt: err = %v", err)
	}
	for _, line := range h.lines() {
		for _, secret := range []string{fakeAccessSecret, fakeIDSecret, fakeRefreshSecret} {
			if strings.Contains(line, secret) {
				t.Fatalf("log line leaks the token value: %q", line)
			}
		}
	}
	if n := h.countLevel(logrus.WarnLevel, "OIDC_TOKEN event=refresh_failed"); n != 1 {
		t.Fatalf("refresh_failed Warn lines: %d, want 1", n)
	}
	line := ""
	for _, l := range h.lines() {
		if strings.Contains(l, "OIDC_TOKEN event=login_required") {
			line = l
		}
	}
	if !strings.Contains(line, "desc=") || !strings.Contains(line, "<redacted>") {
		t.Fatalf("login_required line lacks the sanitized desc: %q", line)
	}
}

// TestTokenManagerRefresherLoopStops — Stop останавливает фоновый цикл и
// идемпотентна (требование «Жизненным циклом токена владеет обёртка»).
func TestTokenManagerRefresherLoopStops(t *testing.T) {
	base := time.Unix(1700000000, 0)
	tm, clock, st, rf, _, _ := newRefreshTestManager(t, base)
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	// Токены обновления немедленно истекают — цикл повторяет попытки каждый
	// тик; фейковые часы движут фоном (тикер — реального времени).
	seedToken(tm, tokenSetIn(base, time.Hour, 0, "R1"))
	st.setDisk(tokenSetIn(base, time.Hour, 0, "R1"))
	rf.fallback = &fakeRefreshResp{ts: tokenSetIn(base, time.Hour, 0, "R_N")}
	tm.tickOverride = 10 * time.Millisecond
	stopClock := make(chan struct{})
	defer close(stopClock)
	go func() {
		for {
			select {
			case <-stopClock:
				return
			case <-time.After(time.Millisecond):
				clock.Advance(5 * time.Millisecond)
			}
		}
	}()
	// Цикл запускается вручную, чтобы тест дождался конца текущей итерации
	// после Stop (ревью: чтение счётчикаSave без мьютекса — гонка данных).
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		tm.refresherLoop()
	}()

	waitFor(t, func() bool { return st.savesCount() >= 3 })
	tm.Stop()
	<-loopDone // конец итерации: счётчик Save больше не мутируется
	n := st.savesCount()
	time.Sleep(120 * time.Millisecond)
	if st.savesCount() != n {
		t.Fatalf("refresh continued after Stop: %d -> %d", n, st.savesCount())
	}
	tm.Stop() // идемпотентна — без паники
}

// TestTokenManagerForceRefresh — принудительный refresh игнорирует валидность
// и календарь; sticky-состояние отвечает без I/O (требование «Принудительный
// refresh»).
func TestTokenManagerForceRefresh(t *testing.T) {
	base := time.Unix(1700000000, 0)
	// Валидный токен вне окна: refresh ровно один раз, набор сохранён.
	{
		tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		seedToken(tm, tokenSetIn(base, time.Hour, 40*time.Minute, "R1"))
		st.setDisk(tokenSetIn(base, time.Hour, 40*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R2")}}

		if err := tm.ForceRefresh(context.Background()); err != nil {
			t.Fatalf("ForceRefresh: %v", err)
		}
		if rf.calls() != 1 {
			t.Fatalf("refresh calls: %d, want 1", rf.calls())
		}
		if st.saves != 1 {
			t.Fatalf("Save calls: %d, want 1", st.saves)
		}
	}
	// Sticky «нужен вход»: ErrLoginRequired без I/O.
	{
		tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}
		if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
			t.Fatalf("BearerToken: err = %v", err)
		}
		n := rf.calls()
		if err := tm.ForceRefresh(context.Background()); !errors.Is(err, ErrLoginRequired) {
			t.Fatalf("ForceRefresh: err = %v", err)
		}
		if rf.calls() != n {
			t.Fatalf("ForceRefresh bypassed the rejected-token note: %d -> %d", n, rf.calls())
		}
	}
}

// TestTokenManagerRejectedTokenNotResentBySecondInstance — refresh-токен,
// постоянно отвергнутый IdP, не отправляется повторно ни одним экземпляром
// менеджера этого процесса; набор с другим refresh-токеном обрабатывается по
// общим правилам (требование «Отвергнутый refresh-токен не отправляется
// повторно», design D12, задача 2.6). Тест падает при отключении проверки
// rejectedRefreshTokens: второй экземпляр отправил бы R1 в IdP.
func TestTokenManagerRejectedTokenNotResentBySecondInstance(t *testing.T) {
	base := time.Unix(1700000000, 0)
	// Первый экземпляр: IdP отверг refresh-токен R1 (invalid_grant) — заметка D12.
	{
		tm, _, st, rf, _, _ := newRefreshTestManager(t, base)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		rf.script = []fakeRefreshResp{{err: &oauth2.RetrieveError{ErrorCode: "invalid_grant"}}}

		if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
			t.Fatalf("first instance: err = %v, want ErrLoginRequired", err)
		}
		if rf.calls() != 1 || rf.lastToken() != "R1" {
			t.Fatalf("first instance refresh: %d calls, last token %q", rf.calls(), rf.lastToken())
		}
	}
	// Второй экземпляр с тем же R1: ErrLoginRequired с той же причиной,
	// без сетевого вызова (процессная заметка переживает экземпляры).
	{
		clock := &fakeClock{now: base}
		j := &callJournal{}
		st := newFakeTokenStore(j)
		rf := &fakeRefresher{journal: j}
		lg := &fakeLogin{}
		tm := newTestTokenManager(t, clock, st, rf, lg)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		t.Cleanup(tm.Stop)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R1"))

		_, err := tm.BearerToken(context.Background())
		if !errors.Is(err, ErrLoginRequired) {
			t.Fatalf("second instance with R1: err = %v, want ErrLoginRequired", err)
		}
		if !strings.Contains(err.Error(), "oidc: login required (invalid_grant)") {
			t.Fatalf("error text = %q, want the same reason", err.Error())
		}
		if rf.calls() != 0 {
			t.Fatalf("rejected refresh token sent again: %d calls", rf.calls())
		}
		if lg.calls() != 0 {
			t.Fatalf("login started for the rejected token")
		}
	}
	// Второй экземпляр с R2: другой refresh-токен — refresh вызывается с R2.
	{
		clock := &fakeClock{now: base}
		j := &callJournal{}
		st := newFakeTokenStore(j)
		rf := &fakeRefresher{journal: j}
		lg := &fakeLogin{}
		tm := newTestTokenManager(t, clock, st, rf, lg)
		tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
		t.Cleanup(tm.Stop)
		st.setDisk(tokenSetIn(base, time.Hour, 5*time.Minute, "R2"))
		seedToken(tm, tokenSetIn(base, time.Hour, 5*time.Minute, "R2"))
		rf.script = []fakeRefreshResp{{ts: tokenSetIn(base, time.Hour, time.Hour, "R_NEW")}}

		if _, err := tm.BearerToken(context.Background()); err != nil {
			t.Fatalf("second instance with R2: %v", err)
		}
		if rf.calls() != 1 || rf.lastToken() != "R2" {
			t.Fatalf("refresh: %d calls, last token %q, want one call with R2", rf.calls(), rf.lastToken())
		}
	}
}
