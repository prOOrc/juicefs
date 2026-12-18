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

// Тесты классификации явной гидрации (change add-explicit-hydration-high,
// задача 1.3; сценарии спеки specs/fetch-priority-lanes/spec.md): таблица
// из пяти случаев через classifyFetch напрямую (не через admit) — блок
// приложения «Скачать сейчас» с флагом ExplicitHydration и длиной в
// пределах HighLenMax — HIGH независимо от инициатора; флаг длиннее
// HighLenMax полосу не меняет (совпадает с тем же заданием без флага);
// задания без флага классифицируются по-прежнему. cldapi.dll не вызывается.
package cfprovider

import "testing"

// TestFetchLanesClassifyExplicit — таблица правила 3 (design.md: после
// hintedHigh и !selfInitiated, до правила длины). Граница порога — по
// включению (len == HighLenMax — HIGH).
func TestFetchLanesClassifyExplicit(t *testing.T) {
	const max = int64(8) << 20
	cases := []struct {
		name     string
		length   int64
		self     bool
		explicit bool
		want     fetchLane
	}{
		{"явная гидрация от собственного соединения ровно на пороге — HIGH", max, true, true, laneHigh},
		{"явная гидрация от чужого соединения меньше порога — HIGH", max - 1, false, true, laneHigh},
		{"гигантская явная гидрация от собственного соединения — как без флага (LOW)", max + 1, true, true, laneLow},
		{"без флага: self в пределах порога — HIGH (без изменений)", 4 << 20, true, false, laneHigh},
		{"без флага: self-гигант — LOW (без изменений)", 64 << 20, true, false, laneLow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyFetch(max, c.length, c.self, false, c.explicit); got != c.want {
				t.Fatalf("classifyFetch(len=%d self=%v explicit=%v) = %v, ожидается %v", c.length, c.self, c.explicit, got, c.want)
			}
		})
	}
	// Гигант с флагом: полоса совпадает с полосой того же задания без флага
	// (спека «Флаг явной гидрации не меняет полосу заданий длиннее
	// HighLenMax»).
	with := classifyFetch(max, max+1, true, false, true)
	without := classifyFetch(max, max+1, true, false)
	if with != without || with != laneLow {
		t.Fatalf("гигант с флагом = %v, без флага = %v, ожидается совпадение и LOW", with, without)
	}
}

// TestFetchLanesAdmitExplicit — признак флага доходит от admit до полосы
// (contract фидера, задача 1.2): self-гигант с explicit и длиной в пределах
// порога попадает в HIGH, тот же размер без флага — LOW (подчинение правилу
// длины), фидером передаётся вычисленный из job.Flags признак.
func TestFetchLanesAdmitExplicit(t *testing.T) {
	l, _ := newTestLanes(t, 2, nil)
	l.admit(fetchJob(1, 0, 4<<20), 4<<20, true, false, true)   // explicit ≤ порога → HIGH
	l.admit(fetchJob(2, 0, 4<<20), 4<<20, true, false, false)  // без флага → правило длины → HIGH
	l.admit(fetchJob(3, 0, 64<<20), 64<<20, true, false, true) // explicit-гигант → LOW
	l.mu.Lock()
	high, low := l.high.Len(), l.low.Len()
	l.mu.Unlock()
	if high != 2 || low != 1 {
		t.Fatalf("после admit: high=%d low=%d, ожидается high=2 low=1", high, low)
	}
}
