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
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	sdkoidc "github.com/prOOrc/oidc-login/pkg/oidc"
	"github.com/prOOrc/oidc-login/pkg/sdk"
	"github.com/prOOrc/oidc-login/pkg/tlsclientconfig"
	"github.com/prOOrc/oidc-login/pkg/usecases/authentication"
	"github.com/prOOrc/oidc-login/pkg/usecases/authentication/authcode"
)

// loginRequiredWarnInterval — минимальная пауза между Warn-строками о переходе
// в «нужен вход» с одной и той же причиной в этом процессе (design D13).
const loginRequiredWarnInterval = 10 * time.Minute

// InteractivePolicy определяет, когда разрешён browser-login (design D5).
type InteractivePolicy int32

const (
	// InteractiveUntilFirstToken: пока процесс не получил первый токен — первый
	// старт без кэша и непригодный кэш на старте (serve, mount и прочие
	// потребители grpc-меты).
	InteractiveUntilFirstToken InteractivePolicy = iota
	// InteractiveOnlyWithoutCache: только если в кэше нет набора токенов;
	// непригодный кэш даёт ErrLoginRequired (hub-команды CLI clouddrive).
	InteractiveOnlyWithoutCache
)

// interactiveGate разрешает одну интерактивную попытку за время жизни процесса
// независимо от числа экземпляров TokenManager (design D5, инвариант I2).
var interactiveGate atomic.Bool

// loginRequiredWarn — демпфер повторных переходов (design D13): причина →
// момент последней Warn-строки в этом процессе.
var loginRequiredWarn = struct {
	mu   sync.Mutex
	last map[string]time.Time // причина → момент последней Warn-строки
}{last: map[string]time.Time{}}

// shouldWarnLoginRequired сообщает, писать ли переход в «нужен вход» уровнем
// Warn; повторный переход с той же причиной в пределах интервала пишется
// уровнем debug (design D13).
func shouldWarnLoginRequired(reason string, now time.Time) bool {
	loginRequiredWarn.mu.Lock()
	defer loginRequiredWarn.mu.Unlock()
	if t, ok := loginRequiredWarn.last[reason]; ok && now.Sub(t) < loginRequiredWarnInterval {
		return false
	}
	loginRequiredWarn.last[reason] = now
	return true
}

// mayStartInteractive applies the instance policy (design D5): the restricted
// mode allows the login only for the empty cache (first start without a token
// set), the startup mode — until the process has obtained its first token.
func (m *TokenManager) mayStartInteractive() bool {
	switch InteractivePolicy(m.policy.Load()) {
	case InteractiveOnlyWithoutCache:
		reason, _ := m.loginState()
		return reason == "no_token" // первый старт без кэша
	default:
		return !m.gotToken.Load() // стартовый режим: пока процесс не получил токен
	}
}

// logLoginRequired пишет строку перехода в «нужен вход» (design D13): уровень
// Warn, если та же причина не появлялась в процессе в пределах интервала,
// иначе debug (демпфер против шторма цикла connectWithRetry).
func (m *TokenManager) logLoginRequired(reason, desc, interactive string) {
	warn := shouldWarnLoginRequired(reason, m.now())
	line := fmt.Sprintf("OIDC_TOKEN event=login_required reason=%s interactive=%s", reason, interactive)
	if desc != "" {
		line += " desc=" + desc
	}
	if warn {
		tmLogger.Warn(line)
	} else {
		tmLogger.Debug(line)
	}
}

// interactiveOrFail runs the single allowed interactive login (design D5) or
// returns the cause. The D13 transition line is written by markLoginRequired
// (at the transition itself, for every path into the state). Stop() both
// blocks a not-yet-started login and cancels a running one (решение по ревью).
func (m *TokenManager) interactiveOrFail(ctx context.Context, deps *tokenDeps, cause error) (*sdk.TokenSet, error) {
	select {
	case <-m.stop:
		return nil, cause // процесс остановлен: вход не начинается
	default:
	}
	if !m.mayStartInteractive() {
		return nil, cause
	}
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	if cur, st := m.snapshot(); st.valid { // другая горутина процесса уже вошла
		return cur, nil
	}
	if !interactiveGate.CompareAndSwap(false, true) {
		return nil, cause
	}
	select {
	case <-m.stop:
		return nil, cause // Stop пришёл, пока открывался шлюз
	default:
	}
	timeout := interactiveLoginTimeout
	if m.loginTimeoutOverride > 0 {
		timeout = m.loginTimeoutOverride
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	// Отмена входа по Stop() даже если шлюз открылся одновременно с остановкой.
	go func() {
		select {
		case <-m.stop:
			cancel()
		case <-lctx.Done():
		}
	}()
	m.setLoginCancel(cancel) // Stop() отменяет идущий вход
	defer func() {
		m.setLoginCancel(nil)
		cancel()
	}()
	tok, err := deps.login.Do(lctx)
	if err != nil {
		class := loginFailureClass(err)
		tmLogger.Warnf("OIDC_TOKEN event=login_failed reason=%s", class)
		return nil, fmt.Errorf("%w (%s)", ErrLoginRequired, class)
	}
	m.saveWithRetry(ctx, deps, tok)
	tmLogger.Infof("OIDC_TOKEN event=login_ok expires_in=%s", expiresInOf(tok, m.now()))
	return m.acquire(tok), nil
}

// setLoginCancel remembers the cancel func of the login in progress so Stop()
// can abort it (design D10).
func (m *TokenManager) setLoginCancel(cancel context.CancelFunc) {
	m.mu.Lock()
	m.loginCancel = cancel
	m.mu.Unlock()
}

// loginFailureClass сворачивает отказ интерактивного входа в закрытый словарь:
// timeout (дедлайн), canceled (отмена контекста), failed (ошибка flow).
func loginFailureClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "failed"
	}
}

// browserLogin — authorization-code flow в браузере поверх
// sdk.Manager.Authentication; keyboard-фолбэк authenticateLocked SDK
// (sdk/sdk.go:315-327) не используется (design D5).
type browserLogin struct {
	auth     *authentication.Authentication
	provider sdkoidc.Provider // mgr.CacheKey.Provider
}

func (l *browserLogin) Do(ctx context.Context) (*sdk.TokenSet, error) {
	out, err := l.auth.Do(ctx, authentication.Input{
		Provider:        l.provider,
		TLSClientConfig: tlsclientconfig.Config{},
		GrantOptionSet: authentication.GrantOptionSet{
			AuthCodeBrowserOption: &authcode.BrowserOption{
				AuthenticationTimeout: interactiveLoginTimeout,
				BindAddress:           bindAddressOf(l.provider.RedirectURL), // host:port из oidc-redirect-url
			},
		},
	})
	if err != nil {
		return nil, err
	}
	tok := out.TokenSet
	return &tok, nil
}

// bindAddressOf повторяет закрытую extractBindAddress SDK (sdk/sdk.go:381-393):
// host:port локального callback-сервера из redirect URL.
func bindAddressOf(redirectURL string) []string {
	if redirectURL == "" {
		return nil
	}
	u, err := url.Parse(redirectURL)
	if err != nil {
		return nil
	}
	if u.Host == "" {
		return nil
	}
	return []string{u.Host}
}
