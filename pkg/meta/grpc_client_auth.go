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

package meta

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/juicedata/juicefs/pkg/oidc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DisconnectReasonLoginRequired — причина disconnect при «нужен вход»
// (design D6): отвергнутый refresh-токен, отказ интерактивного входа.
const DisconnectReasonLoginRequired = "oidc login required"

// Константы принудительного refresh после отвержения токена hub (design D7).
const (
	forcedRefreshMinInterval = 2 * time.Minute
	forcedRefreshTimeout     = 25 * time.Second
)

// authFailureKey carries the token acquisition failure in the outgoing
// context; the client interceptors turn it into a local Unauthenticated
// before any network round-trip (design D6, invariant I1).
type authFailureKey struct{}

func withAuthFailure(ctx context.Context, err error) context.Context {
	return context.WithValue(ctx, authFailureKey{}, err)
}

func authFailureFromContext(ctx context.Context) error {
	err, _ := ctx.Value(authFailureKey{}).(error)
	return err
}

// authFailureUnaryInterceptor short-circuits the RPC locally when withAuth
// marked a token failure in the context.
func authFailureUnaryInterceptor(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if err := authFailureFromContext(ctx); err != nil {
		return status.Error(codes.Unauthenticated, err.Error()) // сеть не трогается
	}
	return invoker(ctx, method, req, reply, cc, opts...)
}

// authFailureStreamInterceptor is the stream counterpart of
// authFailureUnaryInterceptor.
func authFailureStreamInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if err := authFailureFromContext(ctx); err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	return streamer(ctx, desc, cc, method, opts...)
}

// noteTokenFailure remembers the token acquisition error and tears the session
// down immediately when the failure is «нужен вход» (design D6): the usual
// disconnect path wipes the keys and fires onWipe. Before NewSession (sid == 0)
// the client is not connected yet — the query just fails locally, and
// connectWithRetry reports the reason in its own line.
func (m *grpcMeta) noteTokenFailure(err error) {
	m.hubMu.Lock()
	m.authErr = err
	m.hubMu.Unlock()
	if errors.Is(err, oidc.ErrLoginRequired) && m.sid != 0 && m.HubState() != HubDisconnected {
		m.disconnect(DisconnectReasonLoginRequired)
	}
}

// handleUnauthenticatedBeat reacts to a heartbeat answered with
// codes.Unauthenticated (design D7): a locally expired token disconnects now
// with the legacy reason; a locally valid token gets one forced refresh (rate
// limited by a successful refresh only) whose permanent failure — or the
// immediate rejection of the fresh token — disconnects with the login-required
// reason. The rejection branch announces the state through the hook: the token
// manager itself stays valid there and its own hook is silent (решение по
// ревью: маркер auth: обязан печататься и в этой ветке).
func (m *grpcMeta) handleUnauthenticatedBeat() {
	if m.HubState() == HubDisconnected {
		return // withAuth уже разорвал сессию (login required)
	}
	if m.tokenManager == nil {
		m.markHubOffline()
		m.checkOfflineTimeout()
		return
	}
	if m.tokenManager.CachedBearerToken(context.Background()) == "" {
		m.disconnect("oidc token expired or revoked") // прежняя причина, сразу
		return
	}
	m.hubMu.Lock()
	recent := !m.lastForcedRefresh.IsZero() && time.Since(m.lastForcedRefresh) < forcedRefreshMinInterval
	m.hubMu.Unlock()
	if recent {
		// Свежевыпущенный токен снова отвергнут: терминальный «нужен вход».
		m.hubMu.Lock()
		cb := m.onLoginRequired
		m.hubMu.Unlock()
		if cb != nil {
			cb(true) // маркер serve: вход токен не выпускал, hook менеджера молчит
		}
		m.disconnect(DisconnectReasonLoginRequired)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), forcedRefreshTimeout)
	defer cancel()
	if err := m.tokenManager.ForceRefresh(ctx); err == nil {
		// Лимит отсчитывается только от успешного refresh: транзиентная
		// неудача его не ставит — следующее отвержение повторяет попытку,
		// а не отключает клиента без выпуска нового токена.
		m.hubMu.Lock()
		m.lastForcedRefresh = time.Now()
		m.hubMu.Unlock()
	} else if errors.Is(err, oidc.ErrLoginRequired) {
		m.disconnect(DisconnectReasonLoginRequired)
		return
	} else {
		// Причина уже записана менеджером Warn-строкой OIDC_TOKEN event=refresh_failed
		// (design D8); правило «ошибка heartbeat — только debug» сохраняется.
		logger.Debugf("OIDC: hub rejected the bearer token, forced refresh did not succeed: %v", err)
	}
	m.markHubOffline() // неудачный такт: переподключение на следующем такте с новым токеном
	m.checkOfflineTimeout()
}

// SetOIDCInteractivePolicy passes the interactive login policy (design D5)
// through to the token manager. Unknown implementations are ignored.
func (m *grpcMeta) SetOIDCInteractivePolicy(p oidc.InteractivePolicy) {
	if tp, ok := m.tokenManager.(interface{ SetInteractivePolicy(oidc.InteractivePolicy) }); ok {
		tp.SetInteractivePolicy(p)
	}
}

// SetOnOIDCLoginRequired installs the auth-state hook (design D9): true on
// entering the login-required state, false after every successful acquisition.
// The hook is also remembered on the client itself: handleUnauthenticatedBeat
// announces the state from branches where the token manager does not
// transition (design D7).
func (m *grpcMeta) SetOnOIDCLoginRequired(cb func(bool)) {
	m.hubMu.Lock()
	m.onLoginRequired = cb
	m.hubMu.Unlock()
	if tp, ok := m.tokenManager.(interface{ SetOnLoginRequired(func(bool)) }); ok {
		tp.SetOnLoginRequired(cb)
	}
}

// OIDCAuthError returns the last token acquisition error (nil — the last
// acquisition succeeded); used by the CLI to recover the «нужен вход» reason
// after errno layers (design D9).
func (m *grpcMeta) OIDCAuthError() error {
	m.hubMu.Lock()
	defer m.hubMu.Unlock()
	return m.authErr
}

// IsLoginRequired сообщает, что err — отказ «нужен вход»: сентинел менеджера
// или локальный статус Unauthenticated с тем же текстом (design D6, D11).
func IsLoginRequired(err error) bool {
	if errors.Is(err, oidc.ErrLoginRequired) {
		return true
	}
	if se, ok := status.FromError(err); ok {
		return se.Code() == codes.Unauthenticated && strings.HasPrefix(se.Message(), oidc.ErrLoginRequired.Error())
	}
	return false
}
