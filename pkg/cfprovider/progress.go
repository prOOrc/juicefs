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

// Маркеры прогресса движка (change add-progress-markers, design.md D2/D3):
// реестр atomic-счётчиков гидрации и выгрузки, снапшоты очередей и горутина-
// репортер с периодическими строками `[progress] hydrate:` / `[progress]
// ingest:` уровня INFO. Контракт строк — совместный с клиентским change
// add-mount-progress-ui (agio-band/agio-drive): фиксированный порядок
// ключей, key=value через пробел, без путей и кавычек; клиент разбирает те
// же строки из канала супервизора (золотые строки тестов обоих репо
// совпадают дословно).
//
// Каденс — 2 с, эмиссия только при активности (active>0 || queued>0) плюс
// одна финальная строка серии с active=0 queued=0; в простое строка не
// выводится. Поведение движка (гидрация, выгрузка, walk) не меняется —
// только наблюдаемость.
package cfprovider

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// progressInterval — каденс маркеров [progress] (спека: раз в 2 секунды,
// только при активности).
const progressInterval = 2 * time.Second

// progressCounters — реестр счётчиков прогресса с момента старта процесса
// (design.md D3; hydrate — задания FETCH_DATA, ingest — выгрузки runIngest):
// active — мгновенный датчик заданий в работе (инкремент/декремент вокруг
// задания), done/failed/bytes — накопительные. queued в реестре не хранится —
// это не счётчик, а снапшот очередей ожидания (hydrateSnapshot/ingestSnapshot:
// len каналов диспетчера; журнал + окно коалисера минус active).
type progressCounters struct {
	hydrateActive atomic.Int64
	hydrateDone   atomic.Int64
	hydrateFailed atomic.Int64
	hydrateBytes  atomic.Int64
	ingestActive  atomic.Int64
	ingestDone    atomic.Int64
	ingestBytes   atomic.Int64
}

// progressSnapshot — значения одного вида (гидрация или выгрузка) на момент
// снапшота; queued — очередь ожидания БЕЗ активных заданий. Сравнимость
// (struct из int64) — правило эмиссии «изменилось с прошлой эмиссии».
type progressSnapshot struct {
	active int64
	queued int64
	done   int64
	failed int64
	bytes  int64
}

// fetchDispatcher — реальный диспетчер с очередями (serve); nil — заглушка
// этапа 1 (очередей нет, гидрации нет — тесты и logging-режим).
func (p *Provider) fetchDispatcher() *cfapi.Dispatcher {
	d, _ := p.dispatch.(*cfapi.Dispatcher)
	return d
}

// hydrateSnapshot — снапшот гидрации: счётчики заданий плюс длина очереди
// FETCH_DATA и канала переполнения диспетчера (design.md D3; оба — каналы,
// len доступен — Open Question design.md решён без отдельных счётчиков
// постановки/взятия; отброшенные в переполнение задания видны в queued, пока
// не отвечены статусом отмены).
func (p *Provider) hydrateSnapshot(d *cfapi.Dispatcher) progressSnapshot {
	s := progressSnapshot{
		active: p.progress.hydrateActive.Load(),
		done:   p.progress.hydrateDone.Load(),
		failed: p.progress.hydrateFailed.Load(),
		bytes:  p.progress.hydrateBytes.Load(),
	}
	if d != nil {
		s.queued = int64(len(d.FetchData())) + int64(len(d.FetchDataOverflow()))
	}
	return s
}

// ingestSnapshot — снапшот выгрузки: счётчики (failed — существующий
// p.ingestFailed: задания, снятые после отказа пересоздания плейсхолдера) и
// очередь: журнал невыполненных операций + окно коалисера (принятые, не
// выпущенные задания) минус active (design.md D3 — задание из журнала до Ack
// учитывается и журналом, и active; вычитание снимает двойной счёт).
// Журнал/коалисер могут отсутствовать (режим без каталога состояния, часть
// тестов) — слагаемое 0. Отрицательный результат гонки чтений журнала и
// счётчиков зажимается в 0 (спека «Монотонность»: queued неотрицателен).
func (p *Provider) ingestSnapshot() progressSnapshot {
	s := progressSnapshot{
		active: p.progress.ingestActive.Load(),
		done:   p.progress.ingestDone.Load(),
		failed: p.ingestFailed.Load(),
		bytes:  p.progress.ingestBytes.Load(),
	}
	queued := -s.active
	if p.journal != nil {
		queued += int64(p.journal.Len())
	}
	p.ingestDbMu.Lock()
	db := p.ingestDb
	p.ingestDbMu.Unlock()
	if db != nil {
		queued += db.Pending()
	}
	if queued < 0 {
		queued = 0
	}
	s.queued = queued
	return s
}

// formatProgress — маркерная строка одного вида: `[progress] <kind>: active=
// <int> queued=<int> done=<int> failed=<int> bytes=<int>`. Порядок ключей
// фиксирован (контракт add-mount-progress-ui); логгер добавляет суффикс
// `[файл:строка]` — токен без «=», клиентский парсер его пропускает.
func formatProgress(kind string, s progressSnapshot) string {
	return fmt.Sprintf("[progress] %s: active=%d queued=%d done=%d failed=%d bytes=%d",
		kind, s.active, s.queued, s.done, s.failed, s.bytes)
}

// progressKindState — состояние серии эмиссии одного вида (design.md D2):
// inSeries — на предыдущей проверке была активность (серия продолжается);
// last — значения прошлой эмиссии.
type progressKindState struct {
	kind     string
	inSeries bool
	last     progressSnapshot
}

// step решает эмиссию одного вида на тик репортера: строка выводится, если
// есть активность (active>0 || queued>0 — правило «…ИЛИ есть активность»),
// либо значения изменились с прошлой эмиссии (в т.ч. задание завершилось
// между тиками: серия успела начаться и закончиться), либо серия начатой
// активности перешла в простой — одна финальная строка (active=0 queued=0 —
// фактические значения снапшота). Пустой возврат — тишина в простое.
func (st *progressKindState) step(s progressSnapshot) string {
	isActive := s.active > 0 || s.queued > 0
	var line string
	switch {
	case isActive:
		line = formatProgress(st.kind, s)
		st.inSeries = true
	case st.inSeries || s != st.last:
		// Финальная строка серии либо изменение в простое — одна строка.
		line = formatProgress(st.kind, s)
		st.inSeries = false
	default:
		return ""
	}
	st.last = s
	return line
}

// startProgressReporter запускает горутину маркеров [progress] (design.md
// D2, рядом с пулами воркеров): тикер 2 с, остановка по отмене ctx или
// закрытию stop (паттерн пулов: Stop закрывает канал под stopMu — захваченный
// закрытый канал читаем навсегда).
func (p *Provider) startProgressReporter(ctx context.Context) {
	stop := p.stopChan()
	if stop == nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		ticker := time.NewTicker(progressInterval)
		defer ticker.Stop()
		p.progressReporter(ctx, stop, ticker.C)
	}()
}

// progressReporter — цикл эмиссии: на каждый тик — снапшоты гидрации и
// выгрузки, решение эмиссии по состоянию серий. С включёнными полосами
// (change add-fetch-priority-lanes, design.md D7, задача 4.1) — также
// снапшот планировщика и маркер очереди `[progress] queue: …` (тот же
// каденс: на каждом тике при непустом состоянии — K>0, или N+M>0, или
// B=true; одна финальная строка при переходе в простой; тишина в простом
// без паузы; nil-планировщик — legacy-режим, маркера нет). Канал тиков —
// параметр: тесты двигают каденс без реального времени (фейковый тикер,
// задача 5.2).
func (p *Provider) progressReporter(ctx context.Context, stop chan struct{}, ticks <-chan time.Time) {
	hydrate := &progressKindState{kind: "hydrate"}
	ingest := &progressKindState{kind: "ingest"}
	queue := &queueMarkerState{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticks:
			if line := hydrate.step(p.hydrateSnapshot(p.fetchDispatcher())); line != "" {
				logger.Info(line)
			}
			if line := ingest.step(p.ingestSnapshot()); line != "" {
				logger.Info(line)
			}
			if lanes := p.fetchLanesPtr.Load(); lanes != nil {
				if line := queue.step(lanes.snapshot()); line != "" {
					logger.Info(line)
				}
			}
		}
	}
}
