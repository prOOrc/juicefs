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

// Тесты реакции провайдера и hub-команд CLI на состояние «нужен вход»
// (change fix-cfapi-oidc-token-refresh, design D9/D11): золотой маркер serve,
// объявитель по фронту, нормализация ошибки CLI, политики стека и демпфер
// Warn цикла подключения. Без cldapi/реестра и без сети.
package cmd

import (
	"errors"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/oidc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mutate_test_job_number: 27

// TestClouddriveAuthMarkerGolden — формат маркера зафиксирован: приложение
// разбирает его в экран «требуется вход» (парный change).
func TestClouddriveAuthMarkerGolden(t *testing.T) {
	assert.Equal(t, "[progress] auth: state=login_required", cloudDriveLoginRequiredMarker)
}

// TestCloudDriveAuthStateAnnouncer — маркер печатается по фронту: два подряд
// true — одна строка; true, false, true — две (требования «Маркер „нужен
// вход" в serve» и «Перевооружение маркера „нужен вход"»).
func TestCloudDriveAuthStateAnnouncer(t *testing.T) {
	var lines []string
	a := &loginRequiredAnnouncer{out: func(line string) { lines = append(lines, line) }}

	a.handle(true)
	a.handle(true)
	require.Len(t, lines, 1, "repeated true must stay quiet")
	assert.Equal(t, cloudDriveLoginRequiredMarker, lines[0])

	a.handle(false)
	a.handle(false)
	require.Len(t, lines, 1, "false must not print")

	a.handle(true)
	require.Len(t, lines, 2, "re-armed state must print again")
	assert.Equal(t, cloudDriveLoginRequiredMarker, lines[1])
}

// TestClouddriveLoginRequiredCLIError — errno-слои теряют причину; по
// последней ошибке менеджера команда возвращает текст «нужен вход», при иной
// ошибке — исходную (требование «Причина „нужен вход" после errno-слоёв и
// дегидратация»).
func TestClouddriveLoginRequiredCLIError(t *testing.T) {
	origErr := errors.New("listing: input/output error")
	authErr := oidc.ErrLoginRequired

	got := loginRequiredError(origErr, authErr)
	require.ErrorIs(t, got, oidc.ErrLoginRequired)
	assert.Equal(t, "oidc: login required", got.Error())

	assert.Equal(t, origErr, loginRequiredError(origErr, nil))
	assert.Equal(t, origErr, loginRequiredError(origErr, errors.New("other")))
	assert.Nil(t, loginRequiredError(nil, nil))
}

// TestCloudDriveStackOptionsPolicies — политики стека serve и hub-команд CLI
// (требования «Политика интерактивного входа стека serve» и «Политика
// интерактивного входа hub-команд CLI»).
func TestCloudDriveStackOptionsPolicies(t *testing.T) {
	var gotHook bool
	serve := serveStackOptions(func(bool) { gotHook = true })
	assert.Equal(t, oidc.InteractiveUntilFirstToken, serve.InteractivePolicy)
	require.NotNil(t, serve.OnLoginRequired)
	serve.OnLoginRequired(true)
	assert.True(t, gotHook, "serve options must carry the passed hook")

	cli := cliStackOptions()
	assert.Equal(t, oidc.InteractiveOnlyWithoutCache, cli.InteractivePolicy)
	assert.Nil(t, cli.OnLoginRequired, "CLI stack must not carry a hook")
}

// TestConnectWarnPolicyLoginRequiredQuiet — Warn о попытках подключения в
// состоянии «нужен вход»: один раз на переход, далее не чаще раза в 10 минут;
// иная причина — Warn на каждой попытке и сброс состояния (требование «Цикл
// подключения serve в состоянии „нужен вход"», сценарий «Старт с непригодным
// кэшем без пользователя»).
func TestConnectWarnPolicyLoginRequiredQuiet(t *testing.T) {
	base := time.Unix(1700000000, 0)
	now := base
	p := newConnectWarnPolicy()
	p.now = func() time.Time { return now }

	// Переход в состояние: Warn.
	assert.True(t, p.note(true), "first login-required attempt must warn")
	// t+30 с: та же причина — тихо (Debug).
	now = base.Add(30 * time.Second)
	assert.False(t, p.note(true), "repeated login-required within the interval must stay quiet")
	// t+10 минут: снова Warn.
	now = base.Add(10*time.Minute + time.Second)
	assert.True(t, p.note(true), "after the interval the attempt must warn again")
	// Иная причина: Warn и сброс.
	assert.True(t, p.note(false), "non-auth failures warn on every attempt")
	now = base.Add(11 * time.Minute)
	assert.True(t, p.note(false), "non-auth failures keep warning")
	// Снова «нужен вход» после сброса: Warn как на первом переходе.
	assert.True(t, p.note(true), "a fresh login-required transition must warn")
}
