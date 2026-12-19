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

package meta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// mockTokenProvider simulates a token provider for testing withAuth.
type mockTokenProvider struct {
	token     string
	err       error
	forceErr  error
	subject   string
	callCount int32
	forced    int32
	policy    oidc.InteractivePolicy
	hook      func(bool)
	delay     func() // optional delay to test singleflight coalescing
}

func (m *mockTokenProvider) BearerToken(ctx context.Context) (string, error) {
	atomic.AddInt32(&m.callCount, 1)
	if m.delay != nil {
		m.delay()
	}
	return m.token, m.err
}

func (m *mockTokenProvider) CachedBearerToken(ctx context.Context) string {
	return m.token
}

func (m *mockTokenProvider) ForceRefresh(ctx context.Context) error {
	atomic.AddInt32(&m.forced, 1)
	return m.forceErr
}

func (m *mockTokenProvider) SetInteractivePolicy(p oidc.InteractivePolicy) {
	m.policy = p
}

func (m *mockTokenProvider) SetOnLoginRequired(cb func(bool)) {
	m.hook = cb
}

func (m *mockTokenProvider) Subject(ctx context.Context) string {
	return m.subject
}

func (m *mockTokenProvider) Stop() {}

// slowTokenProvider blocks for a fixed duration to let goroutines pile up in singleflight.Do.
type slowTokenProvider struct {
	token     string
	callCount int32
	duration  time.Duration
}

func (s *slowTokenProvider) BearerToken(ctx context.Context) (string, error) {
	atomic.AddInt32(&s.callCount, 1)
	time.Sleep(s.duration) // block long enough for other goroutines to reach Do
	return s.token, nil
}

func (s *slowTokenProvider) CachedBearerToken(ctx context.Context) string {
	return s.token
}

func (s *slowTokenProvider) ForceRefresh(ctx context.Context) error {
	return nil
}

func (s *slowTokenProvider) Subject(ctx context.Context) string {
	return ""
}

func (s *slowTokenProvider) Stop() {}

func TestWithAuthWithoutOIDC(t *testing.T) {
	m := &grpcMeta{sid: 42}
	ctx := m.withAuth(context.Background())

	md, ok := metadata.FromOutgoingContext(ctx)
	assert.True(t, ok)
	assert.Equal(t, []string{"42"}, md["x-session-id"])
	assert.Empty(t, md["authorization"])
}

// TestNewGRPCMetaWithoutOIDC_NoNilTokenManager is a regression test: newGRPCMeta
// used to wrap a nil *oidc.TokenManager in the tokenProvider interface, making
// the interface non-nil and panicking in withAuth on the first call.
func TestNewGRPCMetaWithoutOIDC_NoNilTokenManager(t *testing.T) {
	m, err := newGRPCMeta("grpc", "127.0.0.1:19563", DefaultConf())
	assert.NoError(t, err)
	gm, ok := m.(*grpcMeta)
	assert.True(t, ok)

	// The interface must be truly nil (not a typed nil pointer).
	assert.True(t, gm.tokenManager == nil, "tokenManager interface must be truly nil")

	// withAuth must not panic and must not add an authorization header.
	ctx := gm.withAuth(context.Background())
	md, _ := metadata.FromOutgoingContext(ctx)
	assert.Empty(t, md["authorization"])
}

func TestWithAuthWithOIDC(t *testing.T) {
	mock := &mockTokenProvider{token: "Bearer abc123"}
	m := &grpcMeta{sid: 7, tokenManager: mock}
	ctx := m.withAuth(context.Background())

	md, ok := metadata.FromOutgoingContext(ctx)
	assert.True(t, ok)
	assert.Equal(t, []string{"7"}, md["x-session-id"])
	assert.Equal(t, []string{"Bearer abc123"}, md["authorization"])
	assert.Equal(t, int32(1), atomic.LoadInt32(&mock.callCount))
}

func TestWithAuthEmptyToken(t *testing.T) {
	mock := &mockTokenProvider{token: ""}
	m := &grpcMeta{sid: 1, tokenManager: mock}
	ctx := m.withAuth(context.Background())

	md, ok := metadata.FromOutgoingContext(ctx)
	assert.True(t, ok)
	assert.Equal(t, []string{"1"}, md["x-session-id"])
	assert.Empty(t, md["authorization"])
	assert.Equal(t, int32(1), atomic.LoadInt32(&mock.callCount))
}

func TestWithAuthNilContext(t *testing.T) {
	m := &grpcMeta{sid: 5}
	ctx := m.withAuth(nil)

	md, ok := metadata.FromOutgoingContext(ctx)
	assert.True(t, ok)
	assert.Equal(t, []string{"5"}, md["x-session-id"])
}

func TestWithAuthSingleflightCoalescing(t *testing.T) {
	mock := &slowTokenProvider{token: "Bearer slow", duration: 50 * time.Millisecond}
	m := &grpcMeta{sid: 10, tokenManager: mock}

	const goroutines = 10
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			_ = m.withAuth(context.Background())
		}()
	}
	wg.Wait()

	// All 10 goroutines should have been coalesced into a single BearerToken call.
	assert.Equal(t, int32(1), atomic.LoadInt32(&mock.callCount),
		"singleflight should coalesce all concurrent calls into one")
}

// --- Локальный отказ RPC без валидного токена и немедленный disconnect
// (design D6; задачи 4.3). ---

// newAuthTestMeta — клиент с FEK-кэшем, hook'ом wipe и заданным провайдером.
func newAuthTestMeta(sid uint64, tp tokenProvider) *grpcMeta {
	m := &grpcMeta{
		sid:            sid,
		fekCache:       expirable.NewLRU[uint64, *fekEntry](10, nil, time.Minute),
		offlineTimeout: 15 * time.Minute,
		tokenManager:   tp,
	}
	return m
}

// TestWithAuthLoginRequiredDisconnectsImmediately — ErrLoginRequired при
// установленной сессии разрывает сессию в том же вызове withAuth (требование
// «Login required разрывает сессию немедленно»).
func TestWithAuthLoginRequiredDisconnectsImmediately(t *testing.T) {
	err := fmt.Errorf("%w (invalid_grant)", oidc.ErrLoginRequired)
	fek := bytes.Repeat([]byte{0xAB}, 32)

	// sid = 7: disconnect, onWipe один раз, FEK-кэш пуст, менее 1 с.
	mock := &mockTokenProvider{token: "Bearer x", err: err}
	m := newAuthTestMeta(7, mock)
	m.fekCache.Add(1, &fekEntry{fek: fek, version: 1})
	var wiped int32
	m.SetOnWipe(func() { atomic.AddInt32(&wiped, 1) })

	start := time.Now()
	ctx := m.withAuth(context.Background())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("disconnect took %s", elapsed)
	}
	require.Equal(t, HubDisconnected, m.HubState())
	require.Equal(t, int32(1), atomic.LoadInt32(&wiped), "onWipe must fire exactly once")
	require.Zero(t, m.fekCache.Len(), "FEK cache must be wiped")
	require.Equal(t, make([]byte, 32), fek)
	// Тот же вызов отвечает локальным отказом через отметку в контексте
	// (отменённый контекст — на последующих вызовах, см. fails-fast тест).
	require.NotNil(t, authFailureFromContext(ctx), "the failure must be marked in the context")

	// sid = 0: сессия ещё не установлена — HubOnline, без «hub disconnected».
	mock0 := &mockTokenProvider{token: "Bearer x", err: err}
	m0 := newAuthTestMeta(0, mock0)
	ctx0 := m0.withAuth(context.Background())
	require.Equal(t, HubOnline, m0.HubState())
	require.Equal(t, int32(1), atomic.LoadInt32(&wiped), "no extra wipe")
	if md, ok := metadata.FromOutgoingContext(ctx0); ok {
		assert.Empty(t, md["authorization"])
	}
	assert.NotNil(t, authFailureFromContext(ctx0), "the failure must be marked in the context")
}

// TestWithAuthAfterLoginRequiredFailsFast — после разрыва последующие запросы
// завершаются сразу без RPC (требование «Запросы после разрыва и до установки
// сессии», сценарий «Запросы после разрыва»).
func TestWithAuthAfterLoginRequiredFailsFast(t *testing.T) {
	err := fmt.Errorf("%w (invalid_grant)", oidc.ErrLoginRequired)
	mock := &mockTokenProvider{token: "Bearer x", err: err}
	m := newAuthTestMeta(7, mock)
	_ = m.withAuth(context.Background()) // разрыв
	require.Equal(t, HubDisconnected, m.HubState())

	ctx := m.withAuth(context.Background())
	require.Equal(t, context.Canceled, ctx.Err(), "the context must be canceled immediately")
}

// TestWithAuthTokenUnavailableFailsLocally — транзиентная ошибка: без
// authorization, x-session-id сохранён, отказ доступен через
// authFailureFromContext (требование «Отказ RPC без валидного токена»,
// сценарий «Метаданные без токена»).
func TestWithAuthTokenUnavailableFailsLocally(t *testing.T) {
	err := fmt.Errorf("%w (http_503)", oidc.ErrTokenUnavailable)
	mock := &mockTokenProvider{token: "", err: err}
	m := newAuthTestMeta(42, mock)
	require.Equal(t, HubOnline, m.HubState(), "transient failure must not disconnect")

	ctx := m.withAuth(context.Background())
	md, ok := metadata.FromOutgoingContext(ctx)
	require.True(t, ok)
	assert.Equal(t, []string{"42"}, md["x-session-id"])
	assert.Empty(t, md["authorization"])
	assert.Equal(t, err, authFailureFromContext(ctx))
}

// TestGRPCMetaRPCFailsLocallyOnLoginRequired — Load отвечает локальным
// Unauthenticated с текстом «нужен вход», менее 1 с, без сервера (требование
// «Отказ RPC без валидного токена», сценарий «Unary RPC»).
func TestGRPCMetaRPCFailsLocallyOnLoginRequired(t *testing.T) {
	m, err := newGRPCMeta("grpc", "127.0.0.1:1", DefaultConf())
	require.NoError(t, err)
	defer func() {
		_ = m.Shutdown()
	}()
	gm := m.(*grpcMeta)
	gm.tokenManager = &mockTokenProvider{token: "", err: fmt.Errorf("%w (invalid_grant)", oidc.ErrLoginRequired)}

	start := time.Now()
	_, err = gm.Load(true)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Load took %s", elapsed)
	}
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.Unauthenticated, st.Code())
	assert.True(t, strings.HasPrefix(st.Message(), "oidc: login required"), "message = %q", st.Message())
}

// TestGRPCMetaStreamFailsLocallyOnLoginRequired — OpenWatchEvents не
// открывает поток при отказе токена (требование «Отказ RPC без валидного
// токена», сценарий «Stream RPC»).
func TestGRPCMetaStreamFailsLocallyOnLoginRequired(t *testing.T) {
	m, err := newGRPCMeta("grpc", "127.0.0.1:1", DefaultConf())
	require.NoError(t, err)
	defer func() {
		_ = m.Shutdown()
	}()
	gm := m.(*grpcMeta)
	gm.tokenManager = &mockTokenProvider{token: "", err: fmt.Errorf("%w (lock_timeout)", oidc.ErrTokenUnavailable)}

	start := time.Now()
	_, err = gm.OpenWatchEvents(context.Background(), nil)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("OpenWatchEvents took %s", elapsed)
	}
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.Unauthenticated, st.Code())
	assert.True(t, strings.HasPrefix(st.Message(), "oidc: token unavailable"), "message = %q", st.Message())
}

// TestIsLoginRequired — распознавание сентинела и локального статуса
// (требование «Доступ к ошибке и политике входа», сценарий «Распознавание отказа»).
func TestIsLoginRequired(t *testing.T) {
	sentinel := fmt.Errorf("%w (invalid_grant)", oidc.ErrLoginRequired)
	local := status.Error(codes.Unauthenticated, "oidc: login required (invalid_grant)")
	other := status.Error(codes.Unauthenticated, "invalid token")
	otherKind := status.Error(codes.PermissionDenied, "denied")
	assert.True(t, IsLoginRequired(sentinel))
	assert.True(t, IsLoginRequired(local))
	assert.False(t, IsLoginRequired(other))
	assert.False(t, IsLoginRequired(otherKind))
	assert.False(t, IsLoginRequired(nil))
	assert.False(t, IsLoginRequired(errors.New("boom")))
}

// TestGRPCMetaPassesOIDCPolicyAndHook — политика и hook пробрасываются в
// менеджер токена (требования «Доступ к ошибке и политике входа» и «Hook
// состояния входа», сценарии проброса).
func TestGRPCMetaPassesOIDCPolicyAndHook(t *testing.T) {
	m, err := newGRPCMeta("grpc", "127.0.0.1:1", DefaultConf())
	require.NoError(t, err)
	defer func() {
		_ = m.Shutdown()
	}()
	gm := m.(*grpcMeta)
	mock := &mockTokenProvider{}
	gm.tokenManager = mock

	var got []bool
	cb := func(loginRequired bool) {
		got = append(got, loginRequired)
	}
	gm.SetOIDCInteractivePolicy(oidc.InteractiveOnlyWithoutCache)
	gm.SetOnOIDCLoginRequired(cb)
	assert.Equal(t, oidc.InteractiveOnlyWithoutCache, mock.policy, "policy must reach the token manager")
	mock.hook(true)
	mock.hook(false)
	assert.Equal(t, []bool{true, false}, got, "hook must reach the token manager")
	assert.NoError(t, gm.OIDCAuthError(), "no acquisition yet — no error")
}
