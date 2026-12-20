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

// Пакетный запуск дегидратации подкоманды `clouddrive dehydrate` (change
// add-cfapi-dehydrate-primitive, design.md D; образец — RunHydrate
// hydrate_cli.go): границы корня, классификация WalkDir ДО первой мутации
// (skip-записи и список целей в порядке обхода, index — позиция в обходе
// включая пропущенные), пул Parallel исполнителей (дефолт 2) — по одной
// цели на исполнителя, внутри цели вызовы примитива строго
// последовательны; отказ цели не влияет на соседние. Маркеры stdout —
// грамматика `[progress] dehydrate-tree:` (префикс не пересекается с
// семейством serve `[progress] hydrate:`, с `hydrate-tree:` и `repair:`;
// `path=` — последний ключ, значение — остаток строки). Кэш листинга
// backend — один вызов на каталог за прогон (только класс G, инвариант
// I7). Предел отсутствия прогресса DehydrateStallTimeout — error code=stall,
// код 1 (застрявший syscall прерывает только выход процесса — тот же
// приём, что hydrate/repair). Отменённый ctx — останов без строк
// done/error, ненулевой код.
package cfprovider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// dehydrateTreeMarker — префикс маркеров прогона (design.md D9).
const dehydrateTreeMarker = "[progress] dehydrate-tree: "

// DehydrateFatal — строка фатальной ошибки команды (design.md D9, грамматика
// `error code=<CODE> path=<PATH>`): no_state_dir/state_dir_unavailable/
// hub_unavailable печатает cmd до RunDehydrate (fail-closed до первой
// мутации); outside_root/not_found/is_directory_without_recursive/
// walk_failed/stall печатает сам RunDehydrate.
func DehydrateFatal(code, path string) string {
	return fmt.Sprintf("%serror code=%s path=%s", dehydrateTreeMarker, code, path)
}

// DehydrateOptions — параметры запуска RunDehydrate (зеркало HydrateOptions).
type DehydrateOptions struct {
	Path      string // дегидрируемый файл или каталог (под Root)
	Root      string // корень sync root (граница: Path обязан лежать внутри)
	Recursive bool   // каталог дегидратируется целиком (без флага — отказ)
	Parallel  int    // исполнители целей; < 1 → DefaultDehydrateParallel
	Stall     time.Duration
	Out       io.Writer // маркеры [progress] dehydrate-tree: (nil → io.Discard)
}

// dehydrateOut — сериализованная печать маркеров (цели обрабатываются
// параллельными исполнителями — строки не должны перемешиваться, I8).
type dehydrateOut struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *dehydrateOut) printf(format string, args ...interface{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Fprintf(o.w, format, args...)
}

// dehydrateTask — цель прогона: позиция в обходе (index — сквозной по всем
// записям обхода, включая пропущенные) и цель примитива.
type dehydrateTask struct {
	index  int
	target DehydrateTarget
}

// dehydrateClassifyFailed — запись с жёсткой ошибкой классификации
// (state=failed code=unknown, код выхода 1, соседние продолжаются).
type dehydrateClassifyFailed struct {
	index int
	path  string
	size  int64
}

// backendListResult — кэшированный исход листинга каталога backend.
type backendListResult struct {
	entries []BackendEntry
	err     error
}

// backendListCache — обёртка DehydrateOps с кэшем листинга backend на
// каталог за прогон (инвариант I7: не более одного листинга на каталог;
// обращается только класс G — плейсхолдеры листинга не требуют).
type backendListCache struct {
	DehydrateOps
	mu    sync.Mutex
	cache map[string]backendListResult
}

// Лок удерживается на весь листинг (single-flight): два исполнителя,
// начавшие один каталог одновременно, иначе оба промахнулись бы мимо кэша
// и вызвали листинг дважды — инвариант I7 «не более одного листинга на
// каталог за прогон».
func (c *backendListCache) BackendList(ctx context.Context, dir string) ([]BackendEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if res, ok := c.cache[dir]; ok {
		return res.entries, res.err
	}
	entries, err := c.DehydrateOps.BackendList(ctx, dir)
	c.cache[dir] = backendListResult{entries: entries, err: err}
	return entries, err
}

// Blocked — делегирование стыка dehydrateBlocker внутренним ops: обёртка
// не должна скрывать блокер от примитива, иначе стык маркера «битого»
// плейсхолдера (реализация — реестр битых плейсхолдеров, broken.go, change
// fix-cfapi-fetch-fail-fast, design.md D13) на боевом пути RunDehydrate
// молча обходится — type assertion в Dehydrate видит только обёртку.
// Внутренний ops без блокера — не blocked.
func (c *backendListCache) Blocked(fsPath string) (string, bool) {
	if blocker, ok := c.DehydrateOps.(dehydrateBlocker); ok {
		return blocker.Blocked(fsPath)
	}
	return "", false
}

// RunDehydrate выполняет `dehydrate PATH [--recursive]` и возвращает код
// выхода (0 — все цели ok/skip, включая пустой список; 1 — любой отказ:
// outside_root/not_found/is_directory_without_recursive/walk_failed/
// state=failed/stall; отменённый ctx — ненулевой код без строки-итога).
// Классификация ДО первой мутации; сначала весь обход и все by-path
// чтения, затем begin и пул исполнителей.
func RunDehydrate(ctx context.Context, ops DehydrateOps, opt DehydrateOptions) int {
	if opt.Parallel < 1 {
		opt.Parallel = DefaultDehydrateParallel
	}
	if opt.Stall < 1 {
		opt.Stall = DehydrateStallTimeout
	}
	out := opt.Out
	if out == nil {
		out = io.Discard
	}
	o := &dehydrateOut{w: out}
	// 1. Границы корня — тот же приём, что repairPathInsideRoot
	// (path == root — вне: дегидратируются записи корня, не сам корень).
	if !repairPathInsideRoot(opt.Path, opt.Root) {
		o.printf("%s\n", DehydrateFatal("outside_root", opt.Path))
		return 1
	}
	// 2. Существование и тип цели: каталог требует --recursive (спека
	// «dehydrate принимает META-URL и ровно один путь и ограничен корнем»).
	_, _, _, isDir, err := ops.Lstat(opt.Path)
	if err != nil {
		// Не найдено — определённый ответ; прочая ошибка (доступ/сбой) не
		// маскируется «не найдено» — walk_failed.
		if errors.Is(err, fs.ErrNotExist) {
			o.printf("%s\n", DehydrateFatal("not_found", opt.Path))
		} else {
			o.printf("%s\n", DehydrateFatal("walk_failed", opt.Path))
		}
		return 1
	}
	if isDir && !opt.Recursive {
		o.printf("%s\n", DehydrateFatal("is_directory_without_recursive", opt.Path))
		return 1
	}
	// 3. Классификация до мутаций (спека «dehydrate классифицирует записи до
	// изменения»): обход WalkDir, только файлы; наблюдение — ops.Lstat (без
	// открытия), плейсхолдерность — STANDARD-запрос. Записи, которые WalkDir
	// подал как файлы, но Lstat показал каталоги, пропускаются без строки
	// (как в RunHydrate); жёсткая ошибка чтения состояния записи —
	// classify-failed этой записи (state=failed code=unknown, соседние
	// продолжаются). Индекс (inode/канонический путь) цели перечитывает
	// примитив Dehydrate — авторитетно состояние на момент мутации.
	var tasks []dehydrateTask
	var skipLines []string
	var classifyFailed []dehydrateClassifyFailed
	var totalBytes int64
	index := 0
	walkErr := filepath.WalkDir(opt.Path, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr // ошибка обхода — error code=walk_failed
		}
		if d.IsDir() {
			return nil
		}
		i := index
		index++
		attrs, size, mtime, entryIsDir, lerr := ops.Lstat(p)
		if lerr != nil {
			classifyFailed = append(classifyFailed, dehydrateClassifyFailed{index: i, path: p, size: size})
			return nil
		}
		if entryIsDir {
			return nil
		}
		fsPath := DehydrateFsPath(opt.Root, p)
		class, skip, cerr := dehydrateClassifyFile(ops, p, fsPath, attrs, size)
		if cerr != nil {
			classifyFailed = append(classifyFailed, dehydrateClassifyFailed{index: i, path: p, size: size})
			return nil
		}
		if skip != "" {
			skipLines = append(skipLines, fmt.Sprintf("skip index=%d reason=%s path=%s", i, skip, p))
			return nil
		}
		target := DehydrateTarget{Path: p, FsPath: fsPath, Class: class, Attrs: attrs, Size: size, Mtime: mtime}
		tasks = append(tasks, dehydrateTask{index: i, target: target})
		totalBytes += size
		return nil
	})
	if walkErr != nil {
		o.printf("%s\n", DehydrateFatal("walk_failed", opt.Path))
		return 1
	}
	// 4. Маркеры begin + skip + отказы классификации (спека «dehydrate
	// выводит маркеры прогресса» и «строка done подводит итог»: отказы
	// классификации не входят в files).
	o.printf("%sbegin files=%d bytes=%d path=%s\n", dehydrateTreeMarker, len(tasks), totalBytes, opt.Path)
	for _, s := range skipLines {
		o.printf("%s%s\n", dehydrateTreeMarker, s)
	}
	var okCount, failCount, doneBytes, lateSkips atomic.Int64
	var lastProgressNs atomic.Int64
	for _, f := range classifyFailed {
		failCount.Add(1)
		o.printf("%sfile index=%d state=failed code=unknown size=%d path=%s\n", dehydrateTreeMarker, f.index, f.size, f.path)
	}
	// Кэш листинга backend на каталог за прогон (I7).
	cached := &backendListCache{DehydrateOps: ops, cache: map[string]backendListResult{}}
	lastProgressNs.Store(time.Now().UnixNano())
	var wg sync.WaitGroup
	pool := make(chan dehydrateTask)
	for w := 0; w < opt.Parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range pool {
				runDehydrateTarget(ctx, cached, o, t, &okCount, &failCount, &doneBytes, &lateSkips, &lastProgressNs)
			}
		}()
	}
	go func() {
		defer close(pool)
		for _, t := range tasks {
			if ctx.Err() != nil {
				return // проверка отмены перед каждой целью
			}
			pool <- t
		}
	}()
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()
	// 6. Цикл ожидания: завершение целей / отмена / предел отсутствия
	// прогресса (завершившаяся цель перезаряжает часы — lastProgressNs
	// пишут исполнители).
	for {
		remaining := opt.Stall - time.Since(time.Unix(0, lastProgressNs.Load()))
		if remaining <= 0 {
			o.printf("%s\n", DehydrateFatal("stall", opt.Path))
			return 1
		}
		timer := time.NewTimer(remaining)
		select {
		case <-allDone:
			timer.Stop()
			if ctx.Err() != nil {
				// Отменённый контекст — останов без строки-итога (приложение
				// завершает дочерний процесс).
				return 1
			}
			o.printf("%sdone files=%d ok=%d skipped=%d failed=%d bytes=%d path=%s\n",
				dehydrateTreeMarker, len(tasks), okCount.Load(), len(skipLines)+int(lateSkips.Load()), failCount.Load(), totalBytes, opt.Path)
			if failCount.Load() > 0 {
				return 1
			}
			return 0
		case <-ctx.Done():
			timer.Stop()
			return 1
		case <-timer.C:
			// Срок оценки истёк — фактический прогресс перепроверяется
			// вверху цикла (гонка перезарядки с истечением таймера).
		}
	}
}

// runDehydrateTarget — примитив на одной цели из исполнителя пула: строка
// progress (done — кумулятивная сумма логических размеров обработанных
// целей, включая текущую) и строка file. Отменённый ctx — без строк цели
// (останов, спека «dehydrate обрабатывает цели параллельно и независимо»).
// Поздние skip-исходы примитива (дрейф состояния после классификации:
// например, цель дегидратирована параллельным процессом) — строка skip с
// реальной причиной; в итог они входят в skipped и код выхода не портят
// (данных на диске нет — задача дегидратации для записи исчерпана).
func runDehydrateTarget(ctx context.Context, ops DehydrateOps, o *dehydrateOut, t dehydrateTask, okCount, failCount, doneBytes, lateSkips, lastProgressNs *atomic.Int64) {
	if ctx.Err() != nil {
		return // отменённый контекст — цель не начинается
	}
	res := Dehydrate(ctx, ops, t.target)
	if ctx.Err() != nil {
		return
	}
	switch res.Outcome {
	case DehydrateOk:
		done := doneBytes.Add(t.target.Size)
		lastProgressNs.Store(time.Now().UnixNano())
		o.printf("%sprogress index=%d done=%d size=%d path=%s\n", dehydrateTreeMarker, t.index, done, t.target.Size, t.target.Path)
		okCount.Add(1)
		o.printf("%sfile index=%d state=ok size=%d path=%s\n", dehydrateTreeMarker, t.index, t.target.Size, t.target.Path)
	case DehydrateSkipDehydrated, DehydrateSkipNotPlaceholder, DehydrateSkipNotUploaded:
		lateSkips.Add(1)
		lastProgressNs.Store(time.Now().UnixNano())
		o.printf("%sskip index=%d reason=%s path=%s\n", dehydrateTreeMarker, t.index, res.Code, t.target.Path)
	default:
		done := doneBytes.Add(t.target.Size)
		lastProgressNs.Store(time.Now().UnixNano())
		o.printf("%sprogress index=%d done=%d size=%d path=%s\n", dehydrateTreeMarker, t.index, done, t.target.Size, t.target.Path)
		failCount.Add(1)
		code := res.Code
		if res.Outcome != DehydrateFailed || code == "" {
			code = DehydrateCodeUnknown
		}
		o.printf("%sfile index=%d state=failed code=%s size=%d path=%s\n", dehydrateTreeMarker, t.index, code, t.target.Size, t.target.Path)
	}
}
