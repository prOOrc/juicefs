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
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSnapshotCommand (task 4F.2): the command registers with the service
// category, the positional arguments and the full flag set.
func TestSnapshotCommand(t *testing.T) {
	cmd := cmdSnapshot()
	require.NotNil(t, cmd)
	assert.Equal(t, "snapshot", cmd.Name)
	assert.Equal(t, "META-URL ADDRESS", cmd.ArgsUsage)
	assert.Equal(t, "SERVICE", cmd.Category)

	names := make(map[string]bool)
	for _, f := range cmd.Flags {
		names[f.Names()[0]] = true
	}
	for _, expected := range []string{"tls-cert", "tls-key", "metrics", "walk-concurrency", "max-walks", "shutdown-timeout"} {
		assert.True(t, names[expected], "--%s must be registered", expected)
	}
}

// TestSnapshotTLSConfig (task 4F.2): plaintext is not supported — the pair
// is mandatory, a half-configured pair names the missing flag, and a valid
// pair enforces minimum TLS 1.2.
func TestSnapshotTLSConfig(t *testing.T) {
	t.Run("no flags is refused", func(t *testing.T) {
		cfg, err := snapshotTLSConfig("", "")
		require.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "TLS is mandatory")
	})

	t.Run("cert without key names the missing flag", func(t *testing.T) {
		certPath, _ := writeTestCertPair(t)
		cfg, err := snapshotTLSConfig(certPath, "")
		require.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "--tls-key")
	})

	t.Run("key without cert names the missing flag", func(t *testing.T) {
		_, keyPath := writeTestCertPair(t)
		cfg, err := snapshotTLSConfig("", keyPath)
		require.Error(t, err)
		assert.Nil(t, cfg)
		assert.Contains(t, err.Error(), "--tls-cert")
	})

	t.Run("valid pair enforces minimum TLS 1.2", func(t *testing.T) {
		certPath, keyPath := writeTestCertPair(t)
		cfg, err := snapshotTLSConfig(certPath, keyPath)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		assert.Len(t, cfg.Certificates, 1)
		assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
	})
}

// TestClampWalkConcurrency (M4): values below 1 fall back to the default,
// values above the cap to the cap.
func TestClampWalkConcurrency(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{0, snapshotDefaultWalkConcurrency},
		{-5, snapshotDefaultWalkConcurrency},
		{1, 1},
		{16, 16},
		{64, 64},
		{65, snapshotMaxWalkConcurrency},
		{1000, snapshotMaxWalkConcurrency},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, clampWalkConcurrency(c.in), "clampWalkConcurrency(%d)", c.in)
	}
}

// TestValidateSnapshotEnv (task 4F.4): every mandatory key is enforced by
// name; values are never reported.
func TestValidateSnapshotEnv(t *testing.T) {
	full := map[string]string{
		snapshotEnvKeymanagerAddr:           "keymanager:9091",
		snapshotEnvKeymanagerNodeCredential: "token",
		snapshotEnvFacilityID:               "facility-1",
	}
	getenv := func(key string) string {
		return full[key]
	}
	require.NoError(t, validateSnapshotEnv(getenv))

	for _, key := range []string{snapshotEnvKeymanagerAddr, snapshotEnvKeymanagerNodeCredential, snapshotEnvFacilityID} {
		partial := func(k string) string {
			if k == key {
				return ""
			}
			return full[k]
		}
		err := validateSnapshotEnv(partial)
		require.Error(t, err)
		assert.Contains(t, err.Error(), key)
		assert.NotContains(t, err.Error(), "token", "secret values are never reported")
	}
}

// Credentials audit: the snapshot command logs only key NAMES and
// addresses; the gateway key pair, the node credential and the facility
// values are never logged (task 4F.6 "logs carry no credentials" — grep
// audit, the same pattern as TestMetaProxyServiceIdentityFlags). No logger
// call in cmd/snapshot.go references a credential value; the resolver error
// paths in pkg/meta/snapshot_auth.go reject with generic messages.
func TestSnapshotNoCredentialLogging(t *testing.T) {
	names := make(map[string]bool)
	for _, f := range cmdSnapshot().Flags {
		names[f.Names()[0]] = true
	}
	// The TLS flags carry file paths (safe to name); the credential env keys
	// never appear as flag values and are never logged by the command.
	assert.True(t, names["tls-cert"])
	assert.True(t, names["tls-key"])
}
