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

// Тесты хвоста вывода `status <путь>` (финальное интеграционное ревью,
// тесты стыков): строки Broken и Hub — чистый форматтер
// cloudDriveStatusTail, грамматика вывода проверяется таблицей без
// cldapi/реестра.
package cmd

import (
	"testing"
)

// mutate_test_job_number: 26
func TestCloudDriveStatusTail(t *testing.T) {
	cases := []struct {
		name       string
		brokenLine string
		hubLine    string
		want       []string
	}{
		{
			name:       "broken no, no hub line",
			brokenLine: "no",
			hubLine:    "",
			want:       []string{"Broken:     no"},
		},
		{
			name:       "chunks missing with since",
			brokenLine: "chunks missing (since 2026-12-18T10:00:00Z)",
			hubLine:    "",
			want:       []string{"Broken:     chunks missing (since 2026-12-18T10:00:00Z)"},
		},
		{
			name:       "broken n/a with hub line",
			brokenLine: "n/a (pass --state-dir or --volume-name to look up)",
			hubLine:    "not checked (pass META-URL as the second argument to compare the name with the hub)",
			want: []string{
				"Broken:     n/a (pass --state-dir or --volume-name to look up)",
				"Hub:        not checked (pass META-URL as the second argument to compare the name with the hub)",
			},
		},
		{
			name:       "both lines",
			brokenLine: "no",
			hubLine:    "name in hub, same version",
			want: []string{
				"Broken:     no",
				"Hub:        name in hub, same version",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := cloudDriveStatusTail(tc.brokenLine, tc.hubLine)
			if len(got) != len(tc.want) {
				t.Fatalf("строк = %d (%v), ожидается %d (%v)", len(got), got, len(tc.want), tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("строка %d = %q, ожидается %q", i+1, got[i], tc.want[i])
				}
			}
		})
	}
}
