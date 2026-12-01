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

package cmd

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
)

// TestEventsFlagsDefaultsAndScope (add-meta-events-bridge, tail of task 1.2):
// eventsFlags is the single source of the WatchEvents bridge flags — bool
// --events-enabled (default off: the bridge must own no goroutines unless it
// is enabled) and int --events-max-subscriptions (default 600). The flags are
// registered on meta-proxy only: the bridge is a meta-proxy capability, no
// other command may grow them (design, execution flow E).
func TestEventsFlagsDefaultsAndScope(t *testing.T) {
	flags := eventsFlags()
	require.Len(t, flags, 2, "eventsFlags must stay the single registrar of the two bridge flags")

	byName := make(map[string]cli.Flag, len(flags))
	for _, f := range flags {
		byName[f.Names()[0]] = f
	}

	enabled, ok := byName["events-enabled"].(*cli.BoolFlag)
	require.True(t, ok, "--events-enabled must be a bool flag")
	assert.False(t, enabled.Value, "--events-enabled must default to false")

	maxSubscriptions, ok := byName["events-max-subscriptions"].(*cli.IntFlag)
	require.True(t, ok, "--events-max-subscriptions must be an int flag")
	assert.Equal(t, 600, maxSubscriptions.Value, "--events-max-subscriptions must default to 600")

	t.Run("scope: registered on meta-proxy, absent elsewhere", func(t *testing.T) {
		proxy := flagSpecs(cmdMetaProxy().Flags)
		for _, name := range []string{"events-enabled", "events-max-subscriptions"} {
			_, ok := proxy[name]
			assert.True(t, ok, "meta-proxy must register --%s", name)
		}

		// The outbox command is the scope-test precedent (outboxFlags shares
		// flags with mount/gateway); the events flags must not leak there.
		outbox := flagSpecs(cmdOutbox().Flags)
		for _, name := range []string{"events-enabled", "events-max-subscriptions"} {
			_, ok := outbox[name]
			assert.False(t, ok, "outbox must not register --%s", name)
		}
	})
}

// TestMetaProxyEventsMaxSubscriptionsValidation (add-meta-events-bridge,
// task 1.2): the meta-proxy rejects a subscription limit below 1 with an
// early Fatal, before the backend client is built and any connection is
// served. The check itself is the pure validateEventsMaxSubscriptions (the
// Action wraps its error in loggerProxy.Fatalf); the source-level subtest is
// the drift guard that the guard stays wired into the Action ahead of serving.
func TestMetaProxyEventsMaxSubscriptionsValidation(t *testing.T) {
	testCases := []struct {
		name    string
		value   int
		wantErr string // empty means the value must be accepted
	}{
		{
			name:    "zero is rejected",
			value:   0,
			wantErr: "Invalid --events-max-subscriptions 0: must be >= 1",
		},
		{
			name:    "negative is rejected",
			value:   -1,
			wantErr: "Invalid --events-max-subscriptions -1: must be >= 1",
		},
		{
			name:  "one is the minimum accepted",
			value: 1,
		},
		{
			name:  "default 600 is accepted",
			value: 600,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			err := validateEventsMaxSubscriptions(tc.value)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}

	t.Run("Action guards before serving connections", func(t *testing.T) {
		// Source-level drift guard (the Fatalf path exits the process and
		// cannot be exercised in-process): the pure check is called in the
		// meta-proxy Action, its error is fatal, and the guard sits before
		// the first backend client creation — i.e. before any connection is
		// served (task 1.2).
		source, err := os.ReadFile("meta_proxy.go")
		require.NoError(t, err)
		src := string(source)

		const call = `validateEventsMaxSubscriptions(c.Int("events-max-subscriptions"))`
		guard := strings.Index(src, call)
		require.NotEqual(t, -1, guard, "meta-proxy Action must call validateEventsMaxSubscriptions")

		fatalf := strings.Index(src[guard:], "loggerProxy.Fatalf")
		require.NotEqual(t, -1, fatalf, "the validation error must be fatal")

		newClient := strings.Index(src, "meta.NewClient(")
		require.NotEqual(t, -1, newClient)
		assert.Less(t, guard, newClient,
			"the --events-max-subscriptions guard must run before the backend client is created and any connection is served")
	})
}
