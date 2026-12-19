//go:build windows && nowholefile
// +build windows,nowholefile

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

// Значение хука гидратации требования в тест-сборке гейта S10 (change
// fix-cfapi-av-scan-stall, итерация 3, задача 10.1): парный к
// fetch_wholefile_on_test.go — оба несут один и тот же тест с разными
// билд-тегами, ровно один компилируется (как fetch_wholefile_on.go /
// fetch_wholefile_off.go в проде).
package cfprovider

import "testing"

// mutate_test_job_number: 64

// TestWholeFileHydrationEnabledByDefault — постановка задач гидратации
// требования отключена тегом сборки (сам тест назван одинаково с парным
// файлом: под любым набором тегов значение хука сверяется).
func TestWholeFileHydrationEnabledByDefault(t *testing.T) {
	if wholeFileHydrationEnabled() {
		t.Fatal("wholeFileHydrationEnabled = true в тест-сборке с отключающим тегом, ожидается false")
	}
}
