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
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prOOrc/oidc-login/pkg/sdk"
	"github.com/prOOrc/oidc-login/pkg/tokencache"
)

var tmLogger = utils.GetLogger("juicefs")

// Ошибки приобретения токена: текст стабильный и не содержит секретов.
var (
	// ErrLoginRequired терминальна: доступ возвращает только вход пользователя.
	ErrLoginRequired = errors.New("oidc: login required")
	// ErrTokenUnavailable транзиентна (сеть, таймаут, занятая блокировка).
	ErrTokenUnavailable = errors.New("oidc: token unavailable")
)

// tokenRefresher — неинтерактивная поверхность sdk.Manager.Client.
type tokenRefresher interface {
	Refresh(ctx context.Context, refreshToken string) (*sdk.TokenSet, error)
}

// tokenStore — поверхность общего кэша sdk.Manager.TokenCacheRepository.
type tokenStore interface {
	FindByKey(config tokencache.Config, key tokencache.Key) (*sdk.TokenSet, error)
	Save(config tokencache.Config, key tokencache.Key, tokenSet sdk.TokenSet) error
	Lock(config tokencache.Config, key tokencache.Key) (io.Closer, error)
}

// tokenLoginer — browser-flow authorization code поверх sdk.Manager.Authentication.
type tokenLoginer interface {
	Do(ctx context.Context) (*sdk.TokenSet, error)
}

// TokenManager owns the token life cycle (design D1): it keeps its own
// in-memory copy of the token set and uses sdk.Manager only as a holder of
// components (Client, TokenCacheRepository, CacheConfig/CacheKey,
// Authentication). The SDK methods GetToken/GetCachedToken/Authenticate and
// StartRefresher are never called — after expiry they inevitably fall into the
// interactive login, and there is no seam to intervene (design D1).
type TokenManager struct {
	cfg Config

	depsMu sync.Mutex
	deps   *tokenDeps // проводка ensureManager; тесты заполняют напрямую
	mgr    *sdk.Manager

	policy   atomic.Int32 // InteractivePolicy
	gotToken atomic.Bool  // токен был получен в этом процессе

	mu            sync.RWMutex // охраняет поля ниже
	cur           *sdk.TokenSet
	loginRequired bool
	loginReason   string
	loginDesc     string    // sanitized-описание IdP для строки OIDC_TOKEN (D8)
	failures      int       // подряд неудачных попыток refresh
	nextAttempt   time.Time // ранний момент следующей попытки
	authStateCb   func(bool)
	loginCancel   context.CancelFunc // отменяет идущий вход при Stop

	refreshMu sync.Mutex // сериализует критическую секцию refresh
	loginMu   sync.Mutex // сериализует интерактивный вход

	stop     chan struct{}
	stopOnce sync.Once
	now      func() time.Time // инъекция времени

	// Тестовые поля: сокращают константы политики в юнит-тестах (0 —
	// действует константа). Не используются вне _test.go.
	cacheLockTimeoutOverride time.Duration
	loginTimeoutOverride     time.Duration
	tickOverride             time.Duration
}

// tokenDeps — компоненты SDK, которыми обёртка владеет после ensureManager.
type tokenDeps struct {
	refresher tokenRefresher
	store     tokenStore
	login     tokenLoginer
	cacheCfg  tokencache.Config
	cacheKey  tokencache.Key
}

// NewTokenManager creates a manager. OIDC discovery happens lazily on first use.
func NewTokenManager(cfg Config) (*TokenManager, error) {
	if cfg.IsZero() {
		return nil, fmt.Errorf("oidc: config is empty")
	}
	return &TokenManager{
		cfg:  cfg,
		stop: make(chan struct{}),
		now:  time.Now,
		// policy: InteractiveUntilFirstToken (нулевое значение); gotToken: false.
	}, nil
}

// ensureManager performs lazy OIDC discovery and wires the SDK components
// (design D1). The SDK refresher is not started — the wrapper runs its own
// loop (startRefresher).
func (m *TokenManager) ensureManager(ctx context.Context) (*tokenDeps, error) {
	m.depsMu.Lock()
	defer m.depsMu.Unlock()
	if m.deps != nil {
		return m.deps, nil
	}

	dctx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()

	mgr, err := sdk.New(dctx, sdk.Config{
		IssuerURL:    m.cfg.IssuerURL,
		ClientID:     m.cfg.ClientID,
		ClientSecret: m.cfg.ClientSecret,
		RedirectURL:  m.cfg.RedirectURL,
		Scopes:       m.cfg.EffectiveScopes(),
		CacheDir:     m.cfg.CacheDir,
	})
	if err != nil {
		return nil, fmt.Errorf("%w (discovery)", ErrTokenUnavailable)
	}

	m.mgr = mgr
	m.deps = &tokenDeps{
		refresher: mgr.Client,
		store:     mgr.TokenCacheRepository,
		login:     &browserLogin{auth: mgr.Authentication, provider: mgr.CacheKey.Provider},
		cacheCfg:  mgr.CacheConfig,
		cacheKey:  mgr.CacheKey,
	}
	m.loadFromCache(dctx) // одна блокировка-чтение; неудача — Warn, не отказ
	m.startRefresher()    // собственный цикл обёртки
	return m.deps, nil
}

// loadFromCache reads the shared cache file once (one lock-read) and adopts a
// valid set recorded there (by this process earlier or by another process);
// failure is not an error: the refresh loop and BearerToken will retry under
// the usual rules.
func (m *TokenManager) loadFromCache(ctx context.Context) {
	deps := m.deps
	if deps == nil {
		return
	}
	unlock, err := m.lockCache(ctx, deps)
	if err != nil {
		tmLogger.Warn("OIDC_TOKEN event=refresh_skipped reason=lock_timeout")
		return
	}
	disk, err := deps.store.FindByKey(deps.cacheCfg, deps.cacheKey)
	_ = unlock.Close()
	if err != nil || disk == nil || disk.IDToken == "" {
		return // нет набора на диске — обычный первый старт
	}
	if st := stateOf(disk, m.now()); st.valid {
		m.adopt(disk)
	}
}

// BearerToken returns the ID token as a "Bearer ..." string or an error:
// oidc.ErrLoginRequired is terminal, oidc.ErrTokenUnavailable is transient
// (design D1). The only seam where the interactive login may start (design D5).
func (m *TokenManager) BearerToken(ctx context.Context) (string, error) {
	tok, err := m.token(ctx, acquireRPC)
	if err != nil {
		return "", err
	}
	if tok == nil || tok.IDToken == "" {
		return "", fmt.Errorf("%w (no id token)", ErrTokenUnavailable)
	}
	return "Bearer " + tok.IDToken, nil
}

// CachedBearerToken reads the in-memory token only: no discovery, no network,
// no lock waits (design D1, invariant I3). Empty when the token is missing or
// lives 30 seconds or less; safe to call from background goroutines
// (heartbeat OIDC check, design 6.7).
func (m *TokenManager) CachedBearerToken(ctx context.Context) string {
	cur, st := m.snapshot()
	if !st.valid || cur.IDToken == "" {
		return ""
	}
	return "Bearer " + cur.IDToken
}

// Subject returns the 'sub' claim (the platform user ID UUID, invariant A6) of
// the in-memory ID token without any I/O (design D1, invariant I3); empty when
// there is no valid token. Used by the STS refresher (task 7.4).
func (m *TokenManager) Subject(ctx context.Context) string {
	cur, st := m.snapshot()
	if !st.valid || cur.IDToken == "" {
		return ""
	}
	claims, err := cur.DecodeWithoutVerify()
	if err != nil || claims == nil {
		return ""
	}
	return claims.Subject
}

// ForceRefresh performs the refresh critical section now, ignoring the
// validity of the current token and the attempt calendar (design D7).
func (m *TokenManager) ForceRefresh(ctx context.Context) error {
	_, err := m.token(ctx, acquireForced)
	return err
}

// SetInteractivePolicy sets when the browser login is allowed (design D5).
func (m *TokenManager) SetInteractivePolicy(p InteractivePolicy) {
	m.policy.Store(int32(p))
}

// SetOnLoginRequired installs the auth-state hook: true on entering the
// login-required state (before the login attempt), false after every
// successful token acquisition (design D5, D9).
func (m *TokenManager) SetOnLoginRequired(cb func(loginRequired bool)) {
	m.mu.Lock()
	m.authStateCb = cb
	m.mu.Unlock()
}

// Stop останавливает фоновый цикл обёртки, отменяет идущий интерактивный вход
// и останавливает менеджер SDK (для симметрии — рефрешер SDK не запускался).
// Идемпотентна (design D10).
func (m *TokenManager) Stop() {
	m.stopOnce.Do(func() {
		close(m.stop)
	})
	m.mu.RLock()
	cancel := m.loginCancel
	m.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	m.depsMu.Lock()
	mgr := m.mgr
	m.depsMu.Unlock()
	if mgr != nil {
		mgr.Stop()
	}
}

// GenerateState generates a random state string for CSRF protection.
func GenerateState() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.URLEncoding.EncodeToString(b)
}
