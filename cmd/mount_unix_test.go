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
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMountFlags_NoCompanyIDFlag (drive-sts-client, update-sts-proxy-path-
// request): the mount command must not offer a --company-id flag — the STS
// request is addressed by the mount root (--subdir) and the company is derived
// server-side; a client that still passes --company-id gets an unknown flag.
// The reencrypt/enable-encryption/render-mount commands keep their own
// --company-id (AAD FEK crypto) and are not covered here.
func TestMountFlags_NoCompanyIDFlag(t *testing.T) {
	cmd := cmdMount()
	var names []string
	for _, f := range cmd.Flags {
		names = append(names, f.Names()...)
	}
	require.NotContains(t, names, "company-id", "the mount command must not declare --company-id")
	require.Contains(t, names, "sts-enabled", "the STS surface itself must stay on the mount command")
	require.Contains(t, names, "subdir", "--subdir must remain available (the STS request address)")
}
