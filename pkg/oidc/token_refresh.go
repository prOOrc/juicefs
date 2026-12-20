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
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/prOOrc/oidc-login/pkg/sdk"
	"golang.org/x/oauth2"
)

// Константы политики (design D3).
const (
	refreshTick             = 30 * time.Second // каденс фонового цикла
	minRefreshMargin        = 2 * time.Minute  // D2
	maxRefreshMargin        = 15 * time.Minute // D2
	defaultRefreshMargin    = 10 * time.Minute // D2: без iat
	expirySkew              = 30 * time.Second // «валиден» = осталось больше skew
	refreshHTTPTimeout      = 20 * time.Second // один вызов Client.Refresh
	cacheLockTimeout        = 30 * time.Second // ожидание блокировки кэша
	saveAttempts            = 3                // попытки Save
	saveRetryDelay          = 100 * time.Millisecond
	retryBackoffBase        = 15 * time.Second // пауза после n-й неудачи:
	retryBackoffMax         = 2 * time.Minute  // min(15s << (n-1), 2m)
	discoveryTimeout        = 15 * time.Second // как прежде (token_manager.go:55)
	interactiveLoginTimeout = 10 * time.Minute // как AuthenticationTimeout SDK
)

// errCacheLockTimeout — блокировка кэша не получена за отведённое время.
var errCacheLockTimeout = errors.New("oidc: cache lock timeout")

// acquireMode — режим приобретения токена (design D3).
type acquireMode int

const (
	acquireRPC        acquireMode = iota // из withAuth: не ждёт идущий refresh, пока токен валиден
	acquireBackground                    // фоновый цикл: ждёт
	acquireForced                        // ForceRefresh: игнорирует валидность и календарь
)

// rejectedRefreshTokens запоминает refresh-токены, постоянно отвергнутые IdP в
// этом процессе (design D12): ключ — sha256 значения токена, значение — причина
// из словаря D8. Значение токена в заметке не хранится и не логируется.
var rejectedRefreshTokens sync.Map // map[[sha256.Size]byte]string

// tokenClaims — локально разобранные поля полезной нагрузки ID-токена.
type tokenClaims struct {
	sub    string
	exp    time.Time
	iat    time.Time
	iatSet bool
}

// decodeTokenClaims parses 'sub', 'exp' and 'iat' from the ID token payload
// locally, without signature verification (the proxy verifies the signature —
// the wrapper only needs the lifetime for the refresh schedule, design D2).
func decodeTokenClaims(idToken string) (tokenClaims, bool) {
	parts := strings.SplitN(idToken, ".", 3)
	if len(parts) != 3 {
		return tokenClaims{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return tokenClaims{}, false
	}
	var raw struct {
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
		Iat int64  `json:"iat"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return tokenClaims{}, false
	}
	if raw.Exp <= 0 {
		return tokenClaims{}, false
	}
	c := tokenClaims{sub: raw.Sub, exp: time.Unix(raw.Exp, 0)}
	if raw.Iat > 0 {
		c.iat = time.Unix(raw.Iat, 0)
		c.iatSet = true
	}
	return c, true
}

// tokenState — пригодность набора для подачи в RPC и позиция в окне refresh.
type tokenState struct {
	valid    bool // IDToken != "", exp разобран, exp - now > expirySkew (D2)
	inWindow bool // exp - now <= refreshMargin (D2)
}

// stateOf evaluates the token set against the clock (design D2).
func stateOf(ts *sdk.TokenSet, now time.Time) tokenState {
	if ts == nil || ts.IDToken == "" {
		return tokenState{}
	}
	c, ok := decodeTokenClaims(ts.IDToken)
	if !ok {
		return tokenState{}
	}
	st := tokenState{}
	st.valid = now.Add(expirySkew).Before(c.exp)
	st.inWindow = c.exp.Sub(now) <= refreshMarginOf(c)
	return st
}

// refreshMarginOf вычисляет запас по разобранным полям (D2).
func refreshMarginOf(c tokenClaims) time.Duration {
	if !c.iatSet || c.iat.IsZero() || !c.iat.Before(c.exp) {
		return defaultRefreshMargin
	}
	return refreshMargin(c.exp, c.iat)
}

// refreshMargin returns the proactive refresh lead (design D2): a quarter of
// the token lifetime, clamped to [2 min, 15 min]; 10 min without a usable 'iat'.
func refreshMargin(exp, iat time.Time) time.Duration {
	if iat.IsZero() || !iat.Before(exp) {
		return defaultRefreshMargin
	}
	margin := exp.Sub(iat) / 4
	if margin < minRefreshMargin {
		margin = minRefreshMargin
	}
	if margin > maxRefreshMargin {
		margin = maxRefreshMargin
	}
	return margin
}

// retryBackoff — пауза после n-й подряд транзиентной неудачи (design D3):
// min(15s << (n-1), 2m) — 15 с, 30 с, 60 с, далее каждые 120 с.
func retryBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	d := retryBackoffBase << uint(n-1)
	if d <= 0 || d > retryBackoffMax { // переполнение сдвига — тоже максимум
		return retryBackoffMax
	}
	return d
}

// expOf — 'exp' ID-токена набора (для правила «побеждает более поздний exp»).
func expOf(ts *sdk.TokenSet) (time.Time, bool) {
	if ts == nil {
		return time.Time{}, false
	}
	c, ok := decodeTokenClaims(ts.IDToken)
	if !ok {
		return time.Time{}, false
	}
	return c.exp, true
}

// newerTokenSet returns the set with the later ID-token 'exp' of the pair
// (disk, memory); on equal 'exp' the disk set wins — another process may have
// rotated the refresh token (design D4).
func newerTokenSet(disk, mem *sdk.TokenSet) *sdk.TokenSet {
	diskExp, diskOK := expOf(disk)
	memExp, memOK := expOf(mem)
	switch {
	case !diskOK && !memOK:
		return nil
	case diskOK && !memOK:
		return disk
	case !diskOK && memOK:
		return mem
	case !diskExp.Before(memExp):
		return disk
	default:
		return mem
	}
}

// expiresInOf — остаток жизни ID-токена набора (для строк OIDC_TOKEN, D8).
func expiresInOf(ts *sdk.TokenSet, now time.Time) time.Duration {
	exp, ok := expOf(ts)
	if !ok {
		return 0
	}
	return exp.Sub(now)
}

// currentTick — каденс фонового цикла и календаря попыток (тесты сокращают
// константу тестовым полем tickOverride).
func (m *TokenManager) currentTick() time.Duration {
	if m.tickOverride > 0 {
		return m.tickOverride
	}
	return refreshTick
}

func (m *TokenManager) snapshot() (*sdk.TokenSet, tokenState) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cur == nil {
		return nil, tokenState{}
	}
	return m.cur, stateOf(m.cur, m.now())
}

func (m *TokenManager) current() *sdk.TokenSet {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cur
}

// stickyLoginRequired — состояние «нужен вход» без I/O (инвариант I6).
func (m *TokenManager) stickyLoginRequired() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.loginRequired {
		return nil
	}
	return fmt.Errorf("%w (%s)", ErrLoginRequired, m.loginReason)
}

func (m *TokenManager) loginState() (reason, desc string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loginReason, m.loginDesc
}

// nextAttemptAt — ранний момент следующей попытки refresh (календарь D3).
func (m *TokenManager) nextAttemptAt() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.nextAttempt
}

// markLoginRequired enters the terminal login-required state (sticky for the
// instance, invariant I6), writes the transition line with the D13 damper and
// reports the front to the hook outside the mutexes (design D5, D13). The line
// is written here — at the transition itself — so a permanent refusal first
// seen by the background loop or by ForceRefresh is logged too (решение по
// ревью: строка только в interactiveOrFail теряла журнал событий токена).
// Repeated transitions while already in the state do not log or re-fire the
// hook.
func (m *TokenManager) markLoginRequired(reason, desc string) error {
	m.mu.Lock()
	already := m.loginRequired
	m.loginRequired = true
	m.loginReason = reason
	m.loginDesc = desc
	cb := m.authStateCb
	m.mu.Unlock()
	if !already {
		// interactive= предсказывает, начнёт ли этот экземпляр вход: denied,
		// если политика или процессный шлюз его не пустят, иначе pending.
		interactive := "denied"
		if m.mayStartInteractive() && !interactiveGate.Load() {
			interactive = "pending"
		}
		m.logLoginRequired(reason, desc, interactive)
		if cb != nil {
			cb(true)
		}
	}
	return fmt.Errorf("%w (%s)", ErrLoginRequired, reason)
}

// noteRefreshFailure records a transient refresh failure: the Warn line (D8)
// and the attempt calendar advance; the old token keeps serving while valid.
func (m *TokenManager) noteRefreshFailure(reason string, cause error, base *sdk.TokenSet) error {
	m.mu.Lock()
	m.failures++
	n := m.failures
	backoff := retryBackoff(n)
	m.nextAttempt = m.now().Add(backoff)
	m.mu.Unlock()
	line := fmt.Sprintf("OIDC_TOKEN event=refresh_failed reason=%s attempt=%d next_in=%s expires_in=%s",
		reason, n, backoff, expiresInOf(base, m.now()))
	if d := sanitizedDesc(cause); d != "" {
		line += " desc=" + d
	}
	tmLogger.Warn(line)
	return fmt.Errorf("%w (%s)", ErrTokenUnavailable, reason)
}

// acquire records a freshly obtained set (refresh or login), clears the
// login-required state and re-arms the hook (design D5).
func (m *TokenManager) acquire(tok *sdk.TokenSet) *sdk.TokenSet {
	m.mu.Lock()
	m.cur = tok
	m.loginRequired = false
	m.loginReason = ""
	m.loginDesc = ""
	m.failures = 0
	m.nextAttempt = m.now().Add(m.currentTick())
	cb := m.authStateCb
	m.mu.Unlock()
	m.gotToken.Store(true)
	if cb != nil {
		cb(false)
	}
	return tok
}

// adopt takes the set recorded by another process (newer 'exp' on disk)
// without spending the refresh token (design D4).
func (m *TokenManager) adopt(tok *sdk.TokenSet) *sdk.TokenSet {
	m.mu.Lock()
	m.cur = tok
	m.loginRequired = false
	m.loginReason = ""
	m.loginDesc = ""
	m.failures = 0
	m.nextAttempt = m.now().Add(m.currentTick())
	cb := m.authStateCb
	m.mu.Unlock()
	m.gotToken.Store(true)
	if cb != nil {
		cb(false)
	}
	tmLogger.Infof("OIDC_TOKEN event=adopted source=cache expires_in=%s", expiresInOf(tok, m.now()))
	return tok
}

// token is the single acquisition path of the wrapper (design D3): valid
// out-of-window tokens are served immediately, in-window and forced requests
// go through the refresh critical section, permanent failures route the RPC
// path into the interactive login gate (design D5). A transient failure or a
// cache-lock timeout never breaks an RPC whose token is still valid: the
// previous token keeps serving (решение оркестратора по ревью; требование
// «Прежний токен подаётся во время ретраев»).
func (m *TokenManager) token(ctx context.Context, mode acquireMode) (*sdk.TokenSet, error) {
	if err := m.stickyLoginRequired(); err != nil { // I6: без I/O
		return nil, err
	}
	cur, st := m.snapshot()
	if st.valid && !st.inWindow && mode != acquireForced {
		return cur, nil
	}
	deps, err := m.ensureManager(ctx) // discovery ≤ discoveryTimeout; ошибка — ErrTokenUnavailable
	if err != nil {
		return nil, err
	}
	if st.valid && mode == acquireRPC {
		if !m.refreshMu.TryLock() {
			return cur, nil // refresh уже идёт: RPC продолжает с валидным токеном
		}
	} else {
		m.refreshMu.Lock()
	}
	defer m.refreshMu.Unlock()

	cur, st = m.snapshot() // пере-проверка: предыдущий владелец мог уже обновить
	if err := m.stickyLoginRequired(); err != nil {
		return nil, err
	}
	if st.valid && !st.inWindow && mode != acquireForced {
		return cur, nil
	}
	if mode != acquireForced && m.now().Before(m.nextAttemptAt()) {
		if st.valid {
			return cur, nil
		}
		return nil, fmt.Errorf("%w (backoff)", ErrTokenUnavailable)
	}
	tok, err := m.refreshCriticalSection(ctx, deps, mode == acquireForced)
	if err == nil {
		return tok, nil
	}
	if mode == acquireRPC && errors.Is(err, ErrTokenUnavailable) {
		// Транзиентный отказ и тайм-аут блокировки не рвут RPC: прежний
		// валидный токен продолжает подаваться, пока не истечёт его запас
		// (требование «Прежний токен подаётся во время ретраев»).
		if cur, st := m.snapshot(); st.valid {
			return cur, nil
		}
	}
	if mode != acquireRPC || !errors.Is(err, ErrLoginRequired) {
		return nil, err
	}
	return m.interactiveOrFail(ctx, deps, err) // D5: вход — только из BearerToken
}

// refreshCriticalSection is the «блокировка → перечитывание → refresh → save»
// section (design D4). The refresh token is taken from the set with the later
// 'exp' of the pair (disk, memory); a set rotated by another process is
// adopted without spending the refresh token; a refresh token permanently
// rejected by the IdP is never sent again in this process (design D12).
func (m *TokenManager) refreshCriticalSection(ctx context.Context, deps *tokenDeps, force bool) (*sdk.TokenSet, error) {
	unlock, err := m.lockCache(ctx, deps)
	if err != nil {
		// Отмена или дедлайн ctx — не «занятая блокировка»: причина берётся
		// из словаря D8 (canceled/timeout), lock_timeout — только тайм-аут
		// ожидания блокировки.
		reason := "lock_timeout"
		switch {
		case errors.Is(err, context.Canceled):
			reason = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			reason = "timeout"
		}
		tmLogger.Warnf("OIDC_TOKEN event=refresh_skipped reason=%s", reason)
		return nil, fmt.Errorf("%w (%s)", ErrTokenUnavailable, reason)
	}
	defer func() {
		_ = unlock.Close()
	}()

	disk, derr := deps.store.FindByKey(deps.cacheCfg, deps.cacheKey)
	if derr != nil {
		disk = nil // файла нет или JSON не читается: на диске ничего новее нет
	}
	base := newerTokenSet(disk, m.current()) // по exp ID-токена; при равенстве — диск
	switch {
	case base == nil:
		return nil, m.markLoginRequired("no_token", "") // в кэше и в памяти набора нет
	case base.RefreshToken == "":
		return nil, m.markLoginRequired("no_refresh_token", "")
	}
	if bs := stateOf(base, m.now()); !force && bs.valid && !bs.inWindow {
		return m.adopt(base), nil // ротировал другой процесс: refresh не тратится
	}
	fp := sha256.Sum256([]byte(base.RefreshToken)) // D12: отпечаток refresh-токена
	if reason, ok := rejectedRefreshTokens.Load(fp); ok {
		return nil, m.markLoginRequired(reason.(string), "") // этот токен IdP уже отверг
	}

	rctx, cancel := context.WithTimeout(ctx, refreshHTTPTimeout)
	defer cancel()
	tok, rerr := deps.refresher.Refresh(rctx, base.RefreshToken)
	if rerr != nil {
		reason, permanent := classifyRefreshError(rerr)
		if permanent {
			// Писатель, не берущий блокировку, мог записать свежий набор за время запроса.
			if again, aerr := deps.store.FindByKey(deps.cacheCfg, deps.cacheKey); aerr == nil && again != nil &&
				again.IDToken != base.IDToken && stateOf(again, m.now()).valid {
				_ = m.adopt(again)
				return again, nil
			}
			rejectedRefreshTokens.Store(fp, reason) // D12
			return nil, m.markLoginRequired(reason, sanitizedDesc(rerr))
		}
		return nil, m.noteRefreshFailure(reason, rerr, base)
	}
	m.saveWithRetry(ctx, deps, tok) // ≤ saveAttempts; неудача — Warn save_failed (I5)
	tmLogger.Infof("OIDC_TOKEN event=refresh_ok source=refresh expires_in=%s", expiresInOf(tok, m.now()))
	return m.acquire(tok), nil
}

// lockCache acquires the inter-process cache lock with a bounded wait
// (design D4). The wait runs in a goroutine and hands the result over an
// UNBUFFERED channel: with a buffered channel a give-up after the goroutine
// already acquired the lock would leak the held flock.
func (m *TokenManager) lockCache(ctx context.Context, deps *tokenDeps) (io.Closer, error) {
	type acquired struct {
		closer io.Closer
		err    error
	}
	giveUp := make(chan struct{})
	ch := make(chan acquired) // без буфера — обязательно
	go func() {
		closer, err := deps.store.Lock(deps.cacheCfg, deps.cacheKey)
		select {
		case ch <- acquired{closer, err}:
		case <-giveUp:
			if closer != nil {
				_ = closer.Close()
			}
		}
	}()
	timeout := cacheLockTimeout
	if m.cacheLockTimeoutOverride > 0 {
		timeout = m.cacheLockTimeoutOverride
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case a := <-ch:
		if a.err != nil {
			return nil, a.err
		}
		return a.closer, nil
	case <-ctx.Done():
		close(giveUp)
		return nil, ctx.Err()
	case <-timer.C:
		close(giveUp)
		return nil, errCacheLockTimeout
	}
}

// saveWithRetry persists the rotated set before it is handed to the caller
// (invariant I5): up to saveAttempts calls with saveRetryDelay pauses; total
// failure is a Warn, the in-memory token is used anyway.
func (m *TokenManager) saveWithRetry(ctx context.Context, deps *tokenDeps, tok *sdk.TokenSet) {
	for attempt := 1; attempt <= saveAttempts; attempt++ {
		if serr := deps.store.Save(deps.cacheCfg, deps.cacheKey, *tok); serr == nil {
			return
		}
		if attempt == saveAttempts {
			break
		}
		select {
		case <-ctx.Done():
			tmLogger.Warnf("OIDC_TOKEN event=save_failed attempts=%d", attempt)
			return
		case <-time.After(saveRetryDelay):
		}
	}
	tmLogger.Warnf("OIDC_TOKEN event=save_failed attempts=%d", saveAttempts)
}

// startRefresher launches the wrapper's own background loop (design D10); the
// SDK refresher is never started, so the two loops cannot conflict.
func (m *TokenManager) startRefresher() {
	go m.refresherLoop()
}

// refresherLoop ticks every refreshTick; each tick runs the acquisition path
// in background mode (design D10).
func (m *TokenManager) refresherLoop() {
	ticker := time.NewTicker(m.currentTick())
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			// Контекст такта: тик минус запас 5 с (в тестах тик сокращён —
			// тогда контекст на величину тика).
			tick := m.currentTick()
			budget := tick - 5*time.Second
			if budget <= 0 {
				budget = tick
			}
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			_, _ = m.token(ctx, acquireBackground)
			cancel()
		}
	}
}

// permanentOAuth2Errors — клиентские ошибки RFC 6749 §5.2: повтор того же
// refresh-токена не может удаться (design D3).
var permanentOAuth2Errors = map[string]bool{
	"invalid_request":        true,
	"invalid_client":         true,
	"invalid_grant":          true,
	"unauthorized_client":    true,
	"unsupported_grant_type": true,
	"invalid_scope":          true,
}

// classifyRefreshError возвращает причину из закрытого словаря D8 и признак
// постоянства. Текст err в лог не идёт.
func classifyRefreshError(err error) (reason string, permanent bool) {
	var re *oauth2.RetrieveError // golang.org/x/oauth2 v0.36.0: ErrorCode, Response
	if errors.As(err, &re) {
		switch {
		case re.ErrorCode != "" && permanentOAuth2Errors[re.ErrorCode]:
			return re.ErrorCode, true
		case re.ErrorCode != "":
			return "oauth2_" + sanitizeErrorCode(re.ErrorCode), false // temporarily_unavailable, server_error, прочие
		case re.Response != nil:
			return fmt.Sprintf("http_%d", re.Response.StatusCode), false
		}
		return "oauth2_error", false
	}
	var ne net.Error
	var ua x509.UnknownAuthorityError
	var op *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout", false
	case errors.Is(err, context.Canceled):
		return "canceled", false
	case errors.As(err, &ua): // x509-ошибки приходят внутри *net.OpError — проверяются раньше него
		return "tls", false
	case errors.As(err, &op):
		return "network", false
	}
	return "verify_failed", false // HTTP прошёл, SDK не принял набор (verifyToken)
}

// sanitizeErrorCode limits an IdP error code to a safe log token (D8): only
// letters, digits and '_' survive, at most 64 of them; an empty result falls
// back to «error», so the reason stays inside the closed dictionary
// (oauth2_error).
func sanitizeErrorCode(code string) string {
	if len(code) > 64 {
		code = code[:64]
	}
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range code {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			b.WriteRune(r)
		}
	}
	if s := b.String(); s != "" {
		return s
	}
	return "error"
}

// tokenLikeRun — серия «токеноподобных» символов (D8), подлежащая замене.
var tokenLikeRun = regexp.MustCompile(`[A-Za-z0-9_./+=-]{24,}`)

// sanitizeDescription prepares the IdP error description for the log (D8):
// printable ASCII, at most 120 characters, runs of 24+ token-like characters
// are replaced with <redacted>.
func sanitizeDescription(desc string) string {
	var b strings.Builder
	for _, r := range desc {
		if r >= 0x20 && r < 0x7F {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	s := tokenLikeRun.ReplaceAllString(b.String(), "<redacted>")
	if len(s) > 120 {
		s = s[:120]
	}
	return strings.TrimSpace(s)
}

// sanitizedDesc extracts the log-safe description of an IdP error (D8): only
// for *oauth2.RetrieveError with a non-empty description.
func sanitizedDesc(err error) string {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) || re.ErrorDescription == "" {
		return ""
	}
	return sanitizeDescription(re.ErrorDescription)
}
