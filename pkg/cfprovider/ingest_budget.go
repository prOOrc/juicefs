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

// Примитив «вызов под бюджетом» (change cfapi-ingest-read-deadline,
// design.md §1): зависший sync syscall (чтение источника, открытие,
// финализация через CfOpenFileWithOplock) больше не занимает воркер пула
// выгрузки и Stop() навсегда — вызов исполняется в отдельной горутине под
// бюджетом времени; по исчерпании горутина-задача уходит с исходом stuck, а
// результат и дескриптор переходят во владение оставленной горутине, которая
// при позднем возврате закрывает дескриптор и снимает запись реестра
// зависших вызовов.
//
// Отличие от boundedSyncState (ingest.go): его результат не несёт ресурса —
// сборщик с потолком 30с выбрасывает поздний результат. Здесь результат
// несёт дескриптор, и его обязан закрыть тот, кто дождался возврата; поэтому
// сборщика и потолка ожидания нет — сборщик позднего результата сама
// горутина вызова, она живёт до возврата syscall и делает только late.
package cfprovider

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"
)

// errBudget — вызов не вернулся за бюджет (change cfapi-ingest-read-deadline):
// результат принадлежит оставленной горутине. Распознаётся вызывающим через
// errors.Is; отмена ctx — через ctx.Err().
var errBudget = errors.New("cfprovider: call budget exhausted")

// callOutcome — результат вызова callWithBudget, передаваемый по каналу
// ёмкости 1 (одно сообщение на вызов).
type callOutcome[T any] struct {
	v   T
	err error
}

// callWithBudget исполняет call под бюджетом времени (change
// cfapi-ingest-read-deadline, design.md §1). Таймаут распознаётся через
// errors.Is(err, errBudget), отмена ctx — через ctx.Err(). Владение
// результатом принадлежит ровно одному: либо вызвавшему (результат передан
// по done), либо оставленной горутине (late). Передача владения под мьютексом
// — проверка «вызывающий ушёл» и передача результата — одна критическая
// секция с обеих сторон (без этого есть interleaving, при котором результат
// не достаётся никому, а дескриптор утекает; проверяется тест-серией 200
// итераций границы бюджета). late выполняется ровно один раз, в горутине
// вызова; его предел — закрыть свой дескриптор, снять запись реестра, одна
// строка лога (продолжать задачу оставленная горутина не имеет права:
// CloseHandle поверх ждущего чтения сам виснет). Паника внутри call роняет
// процесс (recover не добавляется — design.md §1).
func callWithBudget[T any](ctx context.Context, budget time.Duration,
	call func() (T, error), late func(T, error)) (T, error) {
	var (
		mu        sync.Mutex
		abandoned bool
		done      = make(chan callOutcome[T], 1)
	)
	go func() {
		v, err := call()
		mu.Lock()
		if abandoned {
			mu.Unlock()
			late(v, err)
			return
		}
		done <- callOutcome[T]{v, err}
		mu.Unlock()
	}()

	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case r := <-done:
		return r.v, r.err
	case <-t.C:
	case <-ctx.Done():
	}

	var zero T
	mu.Lock()
	abandoned = true
	var (
		r  callOutcome[T]
		ok bool
	)
	select {
	case r = <-done: // вызов вернулся на границе бюджета — результат ещё наш
		ok = true
	default:
	}
	mu.Unlock()
	if ok {
		return r.v, r.err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return zero, errBudget
}

// budgetLost — распознавание исхода «вызов не вернулся» по ошибке от
// callWithBudget: errBudget — бюджет исчерпан (byStop=false); ошибка,
// совпадающая с отменой cctx при живой отмене, — Stop (фаза B) либо
// остановка serve (byStop=true). Ошибка самого вызова, вернувшегося на
// границе бюджета, — не lost (результат принадлежит задаче).
func budgetLost(cctx context.Context, err error) (lost, byStop bool) {
	if err == nil {
		return false, false
	}
	if errors.Is(err, errBudget) {
		return true, false
	}
	if cerr := cctx.Err(); cerr != nil && errors.Is(err, cerr) {
		return true, true
	}
	return false, false
}

// boundedCtx — контекст задачи с привязкой к Stop (change
// cfapi-ingest-read-deadline, design.md §1/A1): Stop сегодня не отменяет ctx
// пула (воркеры приходят из serve), поэтому фаза B потолка Stop отменяет
// отдельный stopCtx провайдера; AfterFunc доносит отмену до контекстов
// вызовов под бюджетом. До первого Start (часть тестов логики без Start)
// stopCtx нет — обычный WithCancel.
func (p *Provider) boundedCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	p.stopMu.RLock()
	stopCtx := p.stopCtx
	p.stopMu.RUnlock()
	cctx, cancel := context.WithCancel(ctx)
	if stopCtx == nil {
		return cctx, cancel
	}
	stop := context.AfterFunc(stopCtx, cancel)
	return cctx, func() {
		stop()
		cancel()
	}
}

// ownedFile — открытый дескриптор источника выгрузки с явным владением
// (change cfapi-ingest-read-deadline, design.md §2a): после оставления
// порции чтения (readLocalBounded) отложенный Close задачи обязан молчать —
// реальный дескриптор закрывает оставленная горутина ровно один раз
// (CloseHandle поверх ждущего чтения сам виснет).
type ownedFile struct {
	f *os.File

	mu        sync.Mutex
	abandoned bool
}

func newOwnedFile(f *os.File) *ownedFile {
	return &ownedFile{f: f}
}

// MarkAbandoned — задача отдала владение дескриптором оставленной горутине;
// последующие Close задачи — no-op.
func (o *ownedFile) MarkAbandoned() {
	o.mu.Lock()
	o.abandoned = true
	o.mu.Unlock()
}

// Close закрывает дескриптор, если владение ещё у задачи.
func (o *ownedFile) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.abandoned {
		return nil
	}
	return o.f.Close()
}

// Stat — снимок гвардии финализации по открытому хендлу (statSource).
func (o *ownedFile) Stat() (os.FileInfo, error) {
	return o.f.Stat()
}
