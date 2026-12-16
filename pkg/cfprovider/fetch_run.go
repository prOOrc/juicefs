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

// Часы прогресса и abandon fetch-джобы (change add-fetch-worker-release-
// antihang, design.md D1/D2): одно выполнение джобы несёт fetchRun — один
// перезаряжаемый таймер, признак abandon, счётчик доставленного фильтру и
// отмена контекста backend-вызова. События прогресса (design.md D2:
// возврат Pread с n > 0 и успешная передача порции) перезаряжают часы —
// до первой передачи на fetchFirstByteTimeout (дедлайн первого байта),
// после неё на fetchWatchdogTimeout (предел простоя). Срабатывание часов —
// abandon: слот воркера освобождается немедленно (воркер получает закрытие
// канала abandon), контекст backend-вызова отменяется, оставленная
// горутина-обработчик после возврата блокирующего вызова отвечает фильтру
// ровно один раз — StatusCloudFileRequestCanceled на недоставленный остаток
// (design.md D4), терминал cause=watchdog.
//
// Тексты предупреждений — чистые функции (токены fetch-first-byte /
// fetch-watchdog, подстрока worker released — контракт спеки «Зависшая без
// прогресса fetch-джоба освобождает воркер»).
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/cfapi"
)

// errFetchAbandoned — исход abandon (design.md D3): runFetchJob возвращает
// его воркеру в момент срабатывания часов — слот свободен, не дожидаясь
// возврата блокирующего вызова backend. Обработчик джобы живёт дальше без
// слота и сам доводит джобу до ровно одного ответа.
var errFetchAbandoned = errors.New("fetch job abandoned: worker slot released")

// причины срабатывания часов (design.md D1): ни байта в трансфер —
// first-byte, простой после передачи — stall.
const (
	fetchCauseFirstByte = "first-byte"
	fetchCauseStall     = "stall"
)

// fetchRun — состояние одного выполнения fetch-джобы: часы прогресса
// (design.md D1/D2), признак abandon и отмена контекста backend-вызова.
// mu — короткие критические секции; доступ к полям — только через методы.
type fetchRun struct {
	p   *Provider
	job *cfapi.FetchDataJob

	mu        sync.Mutex
	timer     *time.Timer
	epoch     int                // поколение взвода: колбэк устаревшего таймера уходит без abandon
	armed     bool               // часы взведены (срабатывание активно)
	abandoned bool               // abandon состоялся (ровно один раз)
	cause     string             // "first-byte" | "stall" — причина последнего взвода
	delivered int64              // байты, доставленные фильтру этой джобой (счётчик прогресса)
	cancel    context.CancelFunc // отмена jctx (openFetchFile/агрегатор), публикация bindCancel
	phase     func() string      // снимок фазы для текста Warn (публикация bindPhase)
	changed   chan struct{}      // закрытие — abandon, ровно один раз
}

// newFetchRun — состояние выполнения джобы; часы не взведены (взвод —
// run.arm на старте read-фазы, fetch.go).
func newFetchRun(p *Provider, job *cfapi.FetchDataJob) *fetchRun {
	return &fetchRun{
		p:       p,
		job:     job,
		cause:   fetchCauseFirstByte,
		changed: make(chan struct{}),
	}
}

// arm — взвод часов на предел d (перезарядка); после abandon — no-op.
// Каждый взвод создаёт свежий time.AfterFunc с номером поколения: колбэк
// предыдущего взвода, уже поставленный в очередь на mu, уходит без abandon
// (e != epoch) — перезарядка событием прогресса не оставляет живую джобу.
func (r *fetchRun) arm(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.abandoned {
		return
	}
	if r.timer != nil {
		r.timer.Stop()
	}
	// Причина срабатывания — по доставленному (design.md D1): ни байта в
	// трансфер — дедлайн первого байта, после передачи — предел простоя.
	if r.delivered > 0 {
		r.cause = fetchCauseStall
	} else {
		r.cause = fetchCauseFirstByte
	}
	r.armed = true
	r.epoch++
	e := r.epoch
	r.timer = time.AfterFunc(d, func() {
		r.onExpire(e)
	})
}

// progress — событие прогресса (design.md D2): transferred=false — Pread
// вернул n > 0 байт; transferred=true — передача фильтру прошла
// (delivered += n). Перезарядка часов: delivered == 0 → предел первого
// байта, иначе предел простоя (причины — в arm).
func (r *fetchRun) progress(n int64, transferred bool) {
	if transferred {
		r.mu.Lock()
		r.delivered += n
		r.mu.Unlock()
	}
	r.arm(r.limitOf())
}

// limitOf — активный предел по доставленному (design.md D1): до первой
// передачи — fetchFirstByteTimeout, после — fetchWatchdogTimeout.
func (r *fetchRun) limitOf() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.delivered > 0 {
		return r.p.fetchWatchdogTimeout
	}
	return r.p.fetchFirstByteTimeout
}

// bindCancel — публикация отмены jctx (вызывается один раз на выполнение,
// fetch.go serveFetchJob); срабатывание часов вызывает её вне mu.
func (r *fetchRun) bindCancel(c context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancel = c
}

// bindPhase — публикация снимка фазы для текста Warn (вызывается один раз
// на выполнение; фаза — атомарная строка serveFetchJob).
func (r *fetchRun) bindPhase(f func() string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.phase = f
}

// isAbandoned — признак abandon (после него часы не взводятся, а обработчик
// отвечает отменой на недоставленный остаток).
func (r *fetchRun) isAbandoned() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.abandoned
}

// abandonCh — канал, закрываемый при abandon (воркер ждёт его рядом с
// терминалом обработчика — design.md D3).
func (r *fetchRun) abandonCh() <-chan struct{} {
	return r.changed
}

// stopClock — остановка часов на терминале (и при уступке: джоба вернётся
// в полосу, часы начнутся заново на следующем выполнении). После остановки
// срабатывание невозможно — признак abandon «заморожен».
func (r *fetchRun) stopClock() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = false
	if r.timer != nil {
		r.timer.Stop()
	}
}

// stopClockIfActive — атомарные «не abandon? + остановка часов» в одной
// критической секции (ревью MINOR 4): true — abandon ещё не был и теперь
// невозможен, выполнение продолжает отвечать (фаза ответа CfExecute под
// дедлайном не живёт — ревью MAJOR 2); false — часы уже сработали,
// обработчик отвечает отменой на остаток сам. Закрывает окно между
// раздельными isAbandoned()-проверкой и stopClock().
func (r *fetchRun) stopClockIfActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.abandoned {
		return false
	}
	r.armed = false
	if r.timer != nil {
		r.timer.Stop()
	}
	return true
}

// onExpire — колбэк таймера, единственная точка abandon (design.md D3).
// Под mu: устаревшее поколение, невзведённые часы или состоявшийся abandon
// — выход; иначе признак abandon, снятие взведения, чтение cancel/причины.
// Вне mu: отмена контекста backend-вызова, Warn с чистым текстом и закрытие
// канала abandon. Признак watchdog на терминальной записи ставит обработчик
// (fetch.go: run.isAbandoned() → diag.watchdog).
func (r *fetchRun) onExpire(e int) {
	r.mu.Lock()
	if !r.armed || r.abandoned || e != r.epoch {
		r.mu.Unlock()
		return
	}
	r.abandoned = true
	r.armed = false
	cancel := r.cancel
	cause := r.cause
	phaseOf := r.phase
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	ph := ""
	if phaseOf != nil {
		ph = phaseOf()
	}
	switch cause {
	case fetchCauseFirstByte:
		logger.Warnf("%s", fetchFirstByteText(r.job, r.p.fetchFirstByteTimeout, ph))
	default:
		logger.Warnf("%s", fetchStallText(r.job, r.p.fetchWatchdogTimeout, ph))
	}
	close(r.changed)
}

// fetchFirstByteText — чистая сборка предупреждения дедлайна первого байта
// (токен fetch-first-byte, подстрока worker released — контракт спеки).
func fetchFirstByteText(job *cfapi.FetchDataJob, d time.Duration, phase string) string {
	return fmt.Sprintf("fetch-first-byte path=%s fileID=%d: no first byte within %s (last phase=%s): worker released, job answers canceled",
		job.Path, job.FileID, d, phase)
}

// fetchStallText — чистая сборка предупреждения предела простоя (токен
// fetch-watchdog — сохранён прежний корреляционный ключ, design.md D11).
func fetchStallText(job *cfapi.FetchDataJob, d time.Duration, phase string) string {
	return fmt.Sprintf("fetch-watchdog path=%s fileID=%d: no progress for %s (last phase=%s): worker released, job answers canceled",
		job.Path, job.FileID, d, phase)
}

// fetchLiveInc — инкремент живых джоб файла (design.md D9): начало
// serveFetchJob при job.FileID != 0.
func (p *Provider) fetchLiveInc(fileID uint64) {
	p.fetchLiveMu.Lock()
	p.fetchLive[fileID]++
	p.fetchLiveMu.Unlock()
}

// fetchLiveDec — декремент живых джоб файла: finish() и ветка уступки
// (fetch.go) — там же, где снимается hydrateActive.
func (p *Provider) fetchLiveDec(fileID uint64) {
	p.fetchLiveMu.Lock()
	if n := p.fetchLive[fileID]; n <= 1 {
		delete(p.fetchLive, fileID)
	} else {
		p.fetchLive[fileID] = n - 1
	}
	p.fetchLiveMu.Unlock()
}

// fetchLiveBusy — у файла есть другие живые джобы (проба пропускается:
// design.md D9 — без открытия файла и без fetch-probe-failed).
func (p *Provider) fetchLiveBusy(fileID uint64) bool {
	if fileID == 0 {
		return false
	}
	p.fetchLiveMu.Lock()
	defer p.fetchLiveMu.Unlock()
	return p.fetchLive[fileID] > 0
}
