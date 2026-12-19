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
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/prOOrc/oidc-login/pkg/sdk"
	"github.com/sirupsen/logrus"
)

// mutate_test_job_number: 30

const (
	wiringClientID = "wiring-client"
	wiringKeyID    = "wiring-key-1"
	// Фейковое описание IdP с токеноподобной строкой — для проверки фильтра.
	wiringGrantDesc = "The refresh token is invalid or revoked: fake-token-value-0123456789abcdef0123456789"
)

// wiringIdP — httptest-провайдер IdP на loopback: discovery, JWKS, /token со
// сценариями; подпись RS256 (образец харнесса —
// pkg/oidc/validator_integration_test.go:39-113, задача 2.5).
type wiringIdP struct {
	*httptest.Server
	issuer    string
	privKey   *rsa.PrivateKey
	tokenHits int32 // счётчик запросов /token
	grantErr  int32 // 1 — /token отвечает 400 invalid_grant
}

func newWiringIdP(t *testing.T) *wiringIdP {
	t.Helper()

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}

	pubKey := &privKey.PublicKey
	jwk := map[string]interface{}{
		"kty": "RSA",
		"kid": wiringKeyID,
		"use": "sig",
		"n":   base64.RawURLEncoding.EncodeToString(pubKey.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pubKey.E)).Bytes()),
	}

	p := &wiringIdP{privKey: privKey}

	var issuerURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"issuer":                           issuerURL,
			"jwks_uri":                         issuerURL + "/.well-known/jwks.json",
			"authorization_endpoint":           issuerURL + "/auth",
			"token_endpoint":                   issuerURL + "/token",
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []interface{}{jwk}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&p.tokenHits, 1)
		if atomic.LoadInt32(&p.grantErr) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant",
				"error_description": wiringGrantDesc,
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "wiring-access-token-fake-0123456789abcdef",
			"id_token":      p.mintIDToken(t, time.Now(), time.Hour),
			"refresh_token": "R2",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	})

	srv := httptest.NewServer(mux)
	issuerURL = srv.URL
	p.Server = srv
	p.issuer = issuerURL
	t.Cleanup(srv.Close)
	return p
}

// mintIDToken подписывает ID-токен RS256 с sub/iat/exp (аудитория — client id).
func (p *wiringIdP) mintIDToken(t *testing.T, now time.Time, lifetime time.Duration) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": p.issuer,
		"aud": wiringClientID,
		"sub": "user-wiring",
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(lifetime).Unix(),
	}
	return p.signClaims(t, claims)
}

// mintIDTokenWindow — ID-токен с заданным окном относительно now: iat подобран
// так, что запас refresh (четверть жизни) покрывает остаток exp при
// remaining < lifetime/4 — набор попадает в окно обновления.
func (p *wiringIdP) mintIDTokenWindow(t *testing.T, now time.Time, lifetime, remaining time.Duration) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": p.issuer,
		"aud": wiringClientID,
		"sub": "user-wiring",
		"iat": now.Add(-(lifetime - remaining)).Unix(),
		"exp": now.Add(remaining).Unix(),
	}
	return p.signClaims(t, claims)
}

func (p *wiringIdP) signClaims(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header = map[string]interface{}{"alg": "RS256", "kid": wiringKeyID}
	signed, err := token.SignedString(p.privKey)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signed
}

func (p *wiringIdP) hits() int32 {
	return atomic.LoadInt32(&p.tokenHits)
}

// wiringManager — менеджер на реальном sdk.New (httptest-IdP, TempDir-кэш).
// Политика InteractiveOnlyWithoutCache, fakeLogin не подставляется — вход не
// запускается (задача 2.5). Тесты на реальных часах: начинается со сброса
// процессных состояний (задача 1.3).
func wiringManager(t *testing.T, idp *wiringIdP, cacheDir string) (*TokenManager, *logCapture) {
	t.Helper()
	resetProcessStatesForTest()
	tm, err := NewTokenManager(Config{
		IssuerURL: idp.issuer,
		ClientID:  wiringClientID,
		CacheDir:  cacheDir,
	})
	if err != nil {
		t.Fatalf("NewTokenManager: %v", err)
	}
	tm.SetInteractivePolicy(InteractiveOnlyWithoutCache)
	h := &logCapture{}
	attachLog(t, h)
	t.Cleanup(tm.Stop)
	return tm, h
}

// TestTokenManagerWiringRefreshPersistsRotatedToken — реальный sdk.New →
// Client.Refresh → файл кэша содержит новый refresh- и ID-токен (требование
// «Обновлённый набор сохраняется до использования», сценарий «Реальный файл
// кэша SDK»).
func TestTokenManagerWiringRefreshPersistsRotatedToken(t *testing.T) {
	idp := newWiringIdP(t)
	cacheDir := t.TempDir()

	// Засеять файл кэша реальным репозиторием SDK.
	probe, err := sdk.New(context.Background(), sdk.Config{
		IssuerURL: idp.issuer,
		ClientID:  wiringClientID,
		Scopes:    DefaultScopes,
		CacheDir:  cacheDir,
	})
	if err != nil {
		t.Fatalf("sdk.New probe: %v", err)
	}
	defer probe.Stop()
	seeded := sdk.TokenSet{
		AccessToken:  "wiring-access-token-seeded-fake-0123456789",
		IDToken:      idp.mintIDTokenWindow(t, time.Now(), time.Hour, -time.Minute), // истёкший: refresh на первом RPC
		RefreshToken: "R1",
	}
	if err := probe.TokenCacheRepository.Save(probe.CacheConfig, probe.CacheKey, seeded); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	tm, h := wiringManager(t, idp, cacheDir)
	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if idp.hits() != 1 {
		t.Fatalf("/token hits: %d, want 1", idp.hits())
	}
	if strings.HasSuffix(bearer, seeded.IDToken) {
		t.Fatalf("bearer was not rotated")
	}
	// Файл кэша содержит новый набор.
	rotated, err := probe.TokenCacheRepository.FindByKey(probe.CacheConfig, probe.CacheKey)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	if rotated.RefreshToken != "R2" {
		t.Fatalf("cached refresh token = %q, want R2", rotated.RefreshToken)
	}
	if rotated.IDToken == seeded.IDToken {
		t.Fatalf("cached ID token was not rotated")
	}
	if n := h.countLevel(logrus.InfoLevel, "OIDC_TOKEN event=refresh_ok source=refresh"); n != 1 {
		t.Fatalf("refresh_ok Info lines: %d, want 1", n)
	}
}

// TestTokenManagerWiringAdoptsFromSharedCache — второй менеджер с тем же
// oidc-cache-dir принимает набор из файла SDK без вызова refresh (требование
// «Приём набора, ротированного другим процессом», сценарий «Общий кэш на
// реальном SDK»).
func TestTokenManagerWiringAdoptsFromSharedCache(t *testing.T) {
	idp := newWiringIdP(t)
	cacheDir := t.TempDir()

	probe, err := sdk.New(context.Background(), sdk.Config{
		IssuerURL: idp.issuer,
		ClientID:  wiringClientID,
		Scopes:    DefaultScopes,
		CacheDir:  cacheDir,
	})
	if err != nil {
		t.Fatalf("sdk.New probe: %v", err)
	}
	defer probe.Stop()
	shared := sdk.TokenSet{
		AccessToken:  "wiring-access-token-shared-fake-0123456789",
		IDToken:      idp.mintIDTokenWindow(t, time.Now(), time.Hour, 30*time.Minute), // вне окна
		RefreshToken: "R1",
	}
	if err := probe.TokenCacheRepository.Save(probe.CacheConfig, probe.CacheKey, shared); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	tm, h := wiringManager(t, idp, cacheDir)
	bearer, err := tm.BearerToken(context.Background())
	if err != nil {
		t.Fatalf("BearerToken: %v", err)
	}
	if bearer != "Bearer "+shared.IDToken {
		t.Fatalf("bearer is not the shared cached set")
	}
	if idp.hits() != 0 {
		t.Fatalf("refresh called on adoption: %d /token hits", idp.hits())
	}
	if n := h.countLevel(logrus.InfoLevel, "OIDC_TOKEN event=adopted source=cache"); n != 1 {
		t.Fatalf("adopted Info lines: %d, want 1", n)
	}
}

// TestTokenManagerWiringInvalidGrantIsLoginRequired — реальный ответ IdP
// HTTP 400 invalid_grant даёт ErrLoginRequired и Warn-строку (требование
// «Постоянный отказ refresh означает „нужен вход"», сценарий «Реальный ответ IdP»).
func TestTokenManagerWiringInvalidGrantIsLoginRequired(t *testing.T) {
	idp := newWiringIdP(t)
	cacheDir := t.TempDir()

	probe, err := sdk.New(context.Background(), sdk.Config{
		IssuerURL: idp.issuer,
		ClientID:  wiringClientID,
		Scopes:    DefaultScopes,
		CacheDir:  cacheDir,
	})
	if err != nil {
		t.Fatalf("sdk.New probe: %v", err)
	}
	defer probe.Stop()
	seeded := sdk.TokenSet{
		AccessToken:  "wiring-access-token-seeded-fake-0123456789",
		IDToken:      idp.mintIDTokenWindow(t, time.Now(), time.Hour, -time.Minute), // истёкший: refresh на первом RPC
		RefreshToken: "R1",
	}
	if err := probe.TokenCacheRepository.Save(probe.CacheConfig, probe.CacheKey, seeded); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	atomic.StoreInt32(&idp.grantErr, 1)
	tm, h := wiringManager(t, idp, cacheDir)
	_, err = tm.BearerToken(context.Background())
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("err = %v, want ErrLoginRequired", err)
	}
	if idp.hits() != 1 {
		t.Fatalf("/token hits: %d, want 1", idp.hits())
	}
	warn := "OIDC_TOKEN event=login_required reason=invalid_grant"
	if n := h.countLevel(logrus.WarnLevel, warn); n != 1 {
		t.Fatalf("Warn %q: %d lines, want 1", warn, n)
	}
	// Отвергнутый refresh-токен повторно не отправляется (D12): sticky и
	// заметка процесса — ни одного нового запроса /token.
	if _, err := tm.BearerToken(context.Background()); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("second call: err = %v", err)
	}
	if idp.hits() != 1 {
		t.Fatalf("rejected token was resent: %d /token hits", idp.hits())
	}
	// Описание IdP прошло фильтр: токеноподобная серия заменена на <redacted>.
	sawDesc := false
	for _, line := range h.lines() {
		if strings.Contains(line, "desc=") {
			sawDesc = true
			if strings.Contains(line, "fake-token-value-0123456789abcdef0123456789") {
				t.Fatalf("desc line leaks the token-like run: %q", line)
			}
			if !strings.Contains(line, "<redacted>") {
				t.Fatalf("desc line lacks <redacted>: %q", line)
			}
		}
	}
	if !sawDesc {
		t.Fatalf("no desc= line captured")
	}
}
