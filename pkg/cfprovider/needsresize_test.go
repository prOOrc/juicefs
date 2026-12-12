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

// Юнит-тесты регистра needsResize (change cfapi-fetch-hydration-commitment,
// задача 2.2): Record/Pending, Commit удаляет, TTL удаляет лениво,
// перезапись обновляет. Часы — подменные (поле now).
package cfprovider

import (
	"testing"
	"time"
)

// TestNeedsResizeRegistryRecordPending — запись появляется у того же ключа
// и несёт оба размера.
func TestNeedsResizeRegistryRecordPending(t *testing.T) {
	r := newNeedsResizeRegistry(needsResizeTTL)
	r.Record("/a.txt", 4, 18)
	e, ok := r.Pending("/a.txt")
	if !ok {
		t.Fatal("запись не найдена по ключу /a.txt")
	}
	if e.Declared != 4 || e.Backend != 18 {
		t.Errorf("запись = (%d, %d), ожидается (4, 18)", e.Declared, e.Backend)
	}
	if _, ok := r.Pending("/b.txt"); ok {
		t.Error("чужой ключ вернул запись")
	}
}

// TestNeedsResizeRegistryCommitRemoves — Commit удаляет запись: гвард после
// коммита регистрацию не видит.
func TestNeedsResizeRegistryCommitRemoves(t *testing.T) {
	r := newNeedsResizeRegistry(needsResizeTTL)
	r.Record("/a.txt", 4, 18)
	r.Commit("/a.txt")
	if _, ok := r.Pending("/a.txt"); ok {
		t.Error("запись осталась после Commit")
	}
	// Commit неизвестного ключа — no-op без паники.
	r.Commit("/missing.txt")
}

// TestNeedsResizeRegistryTTLExpires — запись старше TTL считается
// отсутствующей и удаляется лениво (спека «Устаревшая запись регистра»).
func TestNeedsResizeRegistryTTLExpires(t *testing.T) {
	r := newNeedsResizeRegistry(time.Hour)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	r.Record("/a.txt", 4, 18)

	now = now.Add(time.Hour) // ровно TTL — ещё жива
	if _, ok := r.Pending("/a.txt"); !ok {
		t.Error("запись удалена раньше TTL")
	}
	now = now.Add(time.Second) // TTL + 1 c — истекла
	if _, ok := r.Pending("/a.txt"); ok {
		t.Error("устаревшая запись не удалена")
	}
	if _, ok := r.Pending("/a.txt"); ok {
		t.Error("устаревшая запись не удалена из карты")
	}
}

// TestNeedsResizeRegistryOverwrite — повторный Record того же ключа
// обновляет размеры и время записи (повторный FETCH до коммита).
func TestNeedsResizeRegistryOverwrite(t *testing.T) {
	r := newNeedsResizeRegistry(time.Hour)
	now := time.Unix(1700000000, 0)
	r.now = func() time.Time { return now }
	r.Record("/a.txt", 4, 18)

	first := now
	now = now.Add(5 * time.Minute)
	r.Record("/a.txt", 4, 20)
	e, ok := r.Pending("/a.txt")
	if !ok {
		t.Fatal("запись потеряна после перезаписи")
	}
	if e.Backend != 20 {
		t.Errorf("Backend = %d, ожидается 20 (перезапись обновила размер)", e.Backend)
	}
	if !e.RecordedAt.After(first) {
		t.Errorf("RecordedAt = %v, ожидается обновлённый (%v)", e.RecordedAt, first)
	}
}
