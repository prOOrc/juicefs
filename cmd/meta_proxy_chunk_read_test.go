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
	"strings"
	"testing"
)

// TestChunkMaintenanceWarningTokens (fix-meta-proxy-fragmented-chunk-read,
// T014): the single startup line of the meta proxy server mode must carry the
// compaction, 1001 and 1000 tokens — operators grep for them to understand
// why fragmented chunks are not compacted on the proxy.
func TestChunkMaintenanceWarningTokens(t *testing.T) {
	w := chunkMaintenanceWarning()
	if w == "" {
		t.Fatalf("chunk maintenance warning must not be empty")
	}
	for _, token := range []string{"compaction", "1001", "1000"} {
		if !strings.Contains(w, token) {
			t.Fatalf("chunk maintenance warning must contain %q, got: %s", token, w)
		}
	}
	if strings.Count(w, "\n") != 0 {
		t.Fatalf("chunk maintenance warning must be a single line, got: %s", w)
	}
}
