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

// Тесты подключения каркаса подписчика (add-cfapi-events-consumer, задача
// 2.1, design.md D2/D13): WithEvents возвращает провайдера для цепочки,
// Events() отдаёт каркас, State() до старта Run — stopped, хук поколения
// полномочий доходит до клиента меты. cldapi.dll не вызывается —
// newTestProvider с подменными backend/store (инвариант «Движок проверяется
// без CfAPI»).

package cfprovider

import (
	"context"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta/pb"
)

// fakeEventsMeta — подмена EventsMeta: подписание не открывается, колбэк
// поколения запоминается (проверка слота — задача 3.x, здесь — сам слот).
type fakeEventsMeta struct {
	authzFn func()
}

func (m *fakeEventsMeta) OpenWatchEvents(ctx context.Context, cursor []byte) (pb.MetaService_WatchEventsClient, error) {
	return nil, errFake("fake: stream not implemented in wiring test")
}

func (m *fakeEventsMeta) SetOnAuthzGenerationChange(fn func()) {
	m.authzFn = fn
}

// EventsMeta-совместимость подмены (структурная типизация интерфейса).
var _ EventsMeta = (*fakeEventsMeta)(nil)

// TestEventsSkeletonWiring — каркас подключается и стартует в stopped;
// Events() без WithEvents — nil (поведение без флага не меняется);
// SetOnAuthzGenerationChange доходит до клиента меты (design.md D17).
func TestEventsSkeletonWiring(t *testing.T) {
	root := t.TempDir()
	store := &fakeStore{local: map[string]bool{}}
	p, _ := newTestProvider(t, root, &fakeBackend{}, store)

	if p.Events() != nil {
		t.Fatal("без WithEvents подписчик должен отсутствовать (design.md D13)")
	}
	fake := &fakeEventsMeta{}
	got := p.WithEvents(fake, DefaultEventsConfig(), EventsHooks{})
	if got != p {
		t.Fatal("WithEvents должен возвращать провайдера для цепочки (прецедент WithJournal)")
	}
	ev := p.Events()
	if ev == nil {
		t.Fatal("Events() = nil после WithEvents")
	}
	if ev.State() != EventsStopped {
		t.Fatalf("State() = %q, ожидается stopped до старта Run", ev.State())
	}
	if ev.cfg.DedupWindow != DefaultEventsConfig().DedupWindow {
		t.Error("конфиг подписчика не сохранён")
	}
	if ev.dedup == nil || ev.buf == nil || ev.cursor == nil {
		t.Fatal("каркас без дедупликации, буфера или курсора")
	}
	// Слот поколения полномочий: колбэк сохраняется у клиента меты.
	called := false
	ev.meta.SetOnAuthzGenerationChange(func() { called = true })
	if fake.authzFn == nil {
		t.Fatal("SetOnAuthzGenerationChange не дошёл до клиента меты")
	}
	fake.authzFn()
	if !called {
		t.Error("колбэк поколения не вызван")
	}
}
