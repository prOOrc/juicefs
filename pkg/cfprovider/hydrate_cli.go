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

// Пакетная гидрация подкоманды `clouddrive hydrate` (change
// add-fetch-worker-release-antihang, design.md D10, задачи 6.2/6.3):
// классификация до гидрации (WalkDir, только файлы; не плейсхолдер и
// уже гидратированные — skip), список гидратации в порядке обхода,
// Parallel исполнителей (дефолт 2), внутри файла диапазоны HydrateChunk
// (8 МиБ = HighLenMax: один диапазон — один FETCH явной гидрации,
// HIGH-полоса — тот же профиль нагрузки, что у «Скачать сейчас»)
// СТРОГО последовательно, один CfHydratePlaceholder на диапазон; файл
// открыт одним защищённым хендлом всю гидратацию (ops.Open —
// CfOpenFileWithOplock, закрытие ops.Close после последнего диапазона —
// change fix-cfapi-cancel-key-aliasing).
// Отказ диапазона — state=failed code=hydrate_failed для файла, соседние
// файлы продолжаются; проверка отмены контекста — перед каждым диапазоном
// и каждым файлом (ctx.Err() — останов без строки-итога: приложение
// завершает дочерний процесс). Маркеры stdout — грамматика
// `[progress] hydrate-tree:` (префикс выбран не `hydrate:`, чтобы не
// пересекаться с семейством маркеров активности serve `[progress] hydrate:`;
// `path=` — последний ключ, значение — остаток строки). Предел отсутствия
// прогресса HydrateStallTimeout: ни один диапазон не завершился за срок —
// error code=stall, код 1 (застрявший CfHydratePlaceholder прерывает только
// выход процесса — тот же приём, что repair; горутина остаётся в syscall'е).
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

// ErrNotAPlaceholder — сентинел «запись не плейсхолдер» для HydrateOps.OnDisk
// (классификация hydrate, ревью MINOR 8): отличает определённый ответ «не
// плейсхолдер» (skip not_placeholder) от прочих ошибок чтения состояния
// (доступ/сбой — отказ классификации: state=failed, код 1). Реальные ops
// (cmd/clouddrive.go) отображают cfapi.IsNotAPlaceholder на него.
var ErrNotAPlaceholder = errors.New("not a cloud file (placeholder)")

// Константы CLI-гидрации (design.md D10): диапазон = HighLenMax (порог
// порционирования FETCH — один диапазон рождает один FETCH явной
// гидрации), дефолт параллелизма файлов, предел отсутствия прогресса.
const (
	HydrateChunk           = int64(8) << 20
	DefaultHydrateParallel = 2
	HydrateStallTimeout    = 2 * time.Minute
)

// HydrateOps — операции файловой системы/фильтра для RunHydrate (точка
// подмены в тестах; реальные — cloudDriveHydrateOps в cmd/clouddrive.go).
type HydrateOps interface {
	// Lstat — атрибуты и логический размер записи БЕЗ открытия файла
	// (GetFileAttributesEx; os.Lstat на плейсхолдере открывает хендл).
	Lstat(path string) (attrs uint32, size int64, isDir bool, err error)
	// OnDisk — OnDiskDataSize плейсхолдера (STANDARD-запрос); не
	// плейсхолдер — ошибка (классификация даёт skip not_placeholder).
	OnDisk(path string) (onDisk int64, err error)
	// Open — открыть файл для гидратации всех его диапазонов одним
	// защищённым хендлом (CfOpenFileWithOplock; change
	// fix-cfapi-cancel-key-aliasing).
	Open(path string) (HydrateFile, error)
}

// HydrateFile — открытый для гидратации файл: диапазоны строго
// последовательно, хендл живёт до конца файла (один CfCloseHandle на файл,
// change fix-cfapi-cancel-key-aliasing).
type HydrateFile interface {
	// Range — CfHydratePlaceholder диапазона [off, off+length); блокирует
	// до завершения гидрации диапазона.
	Range(off, length int64) error
	// Close — закрыть хендл ровно одним CfCloseHandle; вызывается один раз
	// при любом выходе. Возвращаемая ошибка всегда nil: результат закрытия
	// не трактуется (change fix-cfapi-cancel-key-aliasing, design.md D12 —
	// CfCloseHandle VOID) — вызывающий его не разбирает.
	Close() error
}

// HydrateOptions — параметры запуска RunHydrate.
type HydrateOptions struct {
	Path      string // гидрируемый файл или каталог (под Root)
	Root      string // корень sync root (граница: Path обязан лежать внутри)
	Recursive bool   // каталог гидрируется целиком (без флага — отказ)
	Parallel  int    // исполнители файлов; < 1 → DefaultHydrateParallel
	Stall     time.Duration
	Out       io.Writer // маркеры [progress] hydrate-tree: (nil → io.Discard)
}

// hydrateOut — сериализованная печать маркеров (файлы обрабатываются
// параллельными исполнителями — строки не должны перемешиваться).
type hydrateOut struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *hydrateOut) printf(format string, args ...interface{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Fprintf(o.w, format, args...)
}

// hydrateEntry — файл списка гидратации: позиция в обходе (index — сквозной
// по всем записям обхода, включая пропущенные), путь, логический размер.
type hydrateEntry struct {
	index int
	path  string
	size  int64
}

// RunHydrate выполняет `hydrate PATH [--recursive]` и возвращает код выхода
// (0 — все файлы списка гидратированы или список пуст; 1 — любой отказ:
// outside_root/not_found/is_directory_without_recursive/walk_failed/
// state=failed/stall; отменённый ctx — ненулевой код без строки-итога).
// Классификация ДО первого вызова гидрации; файлы — не более Parallel
// исполнителей, диапазоны одного файла — строго по порядку смещений.
func RunHydrate(ctx context.Context, ops HydrateOps, opt HydrateOptions) int {
	if opt.Parallel < 1 {
		opt.Parallel = DefaultHydrateParallel
	}
	if opt.Stall < 1 {
		opt.Stall = HydrateStallTimeout
	}
	out := opt.Out
	if out == nil {
		out = io.Discard
	}
	o := &hydrateOut{w: out}
	// 1. Границы корня — тот же приём, что repairPathInsideRoot
	// (path == root — вне: гидрируются записи корня, не сам корень).
	if !repairPathInsideRoot(opt.Path, opt.Root) {
		o.printf("[progress] hydrate-tree: error code=outside_root path=%s\n", opt.Path)
		return 1
	}
	// 2. Существование и тип цели: каталог требует --recursive (спека
	// «hydrate принимает ровно один путь и ограничен корнем»).
	_, _, isDir, err := ops.Lstat(opt.Path)
	if err != nil {
		// Не найдено — определённый ответ; прочая ошибка (доступ/сбой) не
		// маскируется «не найдено» (ревью MINOR 8) — walk_failed.
		if errors.Is(err, fs.ErrNotExist) {
			o.printf("[progress] hydrate-tree: error code=not_found path=%s\n", opt.Path)
		} else {
			o.printf("[progress] hydrate-tree: error code=walk_failed path=%s\n", opt.Path)
		}
		return 1
	}
	if isDir && !opt.Recursive {
		o.printf("[progress] hydrate-tree: error code=is_directory_without_recursive path=%s\n", opt.Path)
		return 1
	}
	// 3. Классификация до гидрации (спека «hydrate классифицирует записи до
	// гидрации»): обход WalkDir, только файлы; логический размер —
	// ops.Lstat (без открытия), OnDiskDataSize — STANDARD-запрос. Не
	// плейсхолдер (определённый ответ ErrNotAPlaceholder) — skip
	// not_placeholder; прочая ошибка чтения состояния записи — отказ
	// классификации ЭТОЙ записи (state=failed, код 1, соседние файлы
	// продолжаются — ревью MINOR 8); OnDiskDataSize не меньше размера
	// (включая пустые файлы) — skip already_hydrated; остальное — список
	// гидратации в порядке обхода. Скип-маркеры собираются здесь (до begin)
	// и печатаются после него — грамматика спеки: begin, затем skip.
	var hydrateList []hydrateEntry
	var skipLines []string
	var classifyFailed []hydrateEntry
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
		_, size, entryIsDir, lerr := ops.Lstat(p)
		if lerr != nil || entryIsDir {
			return lerr
		}
		onDisk, oerr := ops.OnDisk(p)
		if oerr != nil {
			if errors.Is(oerr, ErrNotAPlaceholder) {
				// Определённое «не плейсхолдер» — гидрация не выполняется.
				skipLines = append(skipLines, fmt.Sprintf("skip index=%d reason=not_placeholder path=%s", i, p))
				return nil
			}
			// Прочая ошибка чтения состояния — отказ классификации записи:
			// state=failed (ревью MINOR 8), остальные файлы продолжаются.
			classifyFailed = append(classifyFailed, hydrateEntry{index: i, path: p, size: size})
			return nil
		}
		if onDisk >= size {
			// Уже гидратирован (OnDiskDataSize >= логического размера).
			skipLines = append(skipLines, fmt.Sprintf("skip index=%d reason=already_hydrated path=%s", i, p))
			return nil
		}
		hydrateList = append(hydrateList, hydrateEntry{index: i, path: p, size: size})
		totalBytes += size
		return nil
	})
	if walkErr != nil {
		o.printf("[progress] hydrate-tree: error code=walk_failed path=%s\n", opt.Path)
		return 1
	}
	// 4. Маркеры begin + skip + отказы классификации (спека «hydrate
	// выводит маркеры прогресса»).
	o.printf("[progress] hydrate-tree: begin files=%d bytes=%d path=%s\n", len(hydrateList), totalBytes, opt.Path)
	for _, s := range skipLines {
		o.printf("[progress] hydrate-tree: %s\n", s)
	}
	var okCount, failCount atomic.Int64
	var lastProgressNs atomic.Int64
	for _, e := range classifyFailed {
		// Отказ классификации записи (ревью MINOR 8): файл не гидрируется,
		// код 1, остальные продолжаются. Код маркера — hydrate_failed:
		// грамматика маркеров — контракт аппа (новый код не вводится).
		failCount.Add(1)
		o.printf("[progress] hydrate-tree: file index=%d state=failed code=hydrate_failed size=%d path=%s\n", e.index, e.size, e.path)
	}
	lastProgressNs.Store(time.Now().UnixNano())
	var wg sync.WaitGroup
	tasks := make(chan hydrateEntry)
	for w := 0; w < opt.Parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range tasks {
				runHydrateFile(ctx, ops, o, e, &okCount, &failCount, &lastProgressNs)
			}
		}()
	}
	go func() {
		defer close(tasks)
		for _, e := range hydrateList {
			if ctx.Err() != nil {
				return // проверка отмены перед каждым файлом
			}
			tasks <- e
		}
	}()
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()
	// 6. Цикл ожидания: завершение файлов / отмена / предел отсутствия
	// прогресса. remaining пересчитывается на каждой итерации от момента
	// последнего завершённого диапазона — завершившийся диапазон
	// перезаряжает часы (lastProgressNs пишут исполнители).
	for {
		remaining := opt.Stall - time.Since(time.Unix(0, lastProgressNs.Load()))
		if remaining <= 0 {
			o.printf("[progress] hydrate-tree: error code=stall path=%s\n", opt.Path)
			return 1
		}
		timer := time.NewTimer(remaining)
		select {
		case <-allDone:
			timer.Stop()
			if ctx.Err() != nil {
				// Отменённый контекст — останов без строки-итога (D10:
				// приложение завершает дочерний процесс).
				return 1
			}
			o.printf("[progress] hydrate-tree: done files=%d ok=%d skipped=%d failed=%d bytes=%d path=%s\n",
				len(hydrateList), okCount.Load(), len(skipLines), failCount.Load(), totalBytes, opt.Path)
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

// runHydrateFile — гидрация одного файла диапазонами HydrateChunk строго
// последовательно (одна горутина на файл — диапазоны никогда не параллельны,
// спека «hydrate гидрирует файл диапазонами по 8 МиБ»). Файл открывается
// одним защищённым хендлом ДО цикла диапазонов и закрывается один раз при
// любом выходе (change fix-cfapi-cancel-key-aliasing: закрытие хендла на
// каждом стыке диапазонов рвало внутренний запрос передачи — платформа
// отменяла уже выставленные запросы следующего диапазона). Отказ диапазона —
// state=failed code=hydrate_failed, следующие диапазоны файла не
// выполняются, прочие файлы продолжаются; отказ открытия — тот же маркер без
// вызовов диапазонов. Отменённый контекст на границе диапазона — останов
// БЕЗ маркера файла и без учёта ok/failed (D10: «останов без строки»).
func runHydrateFile(ctx context.Context, ops HydrateOps, o *hydrateOut, e hydrateEntry, okCount, failCount *atomic.Int64, lastProgressNs *atomic.Int64) {
	if ctx.Err() != nil {
		return // проверка отмены перед файлом: открытий нет
	}
	f, err := ops.Open(e.path)
	if err != nil {
		failCount.Add(1)
		o.printf("[progress] hydrate-tree: file index=%d state=failed code=hydrate_failed size=%d path=%s\n", e.index, e.size, e.path)
		return
	}
	defer f.Close() // одно CfCloseHandle при любом выходе; результат не разбирается (D12)
	failed := false
	aborted := false
	for off := int64(0); off < e.size; off += HydrateChunk {
		if ctx.Err() != nil {
			aborted = true // проверка отмены перед каждым диапазоном
			break
		}
		length := HydrateChunk
		if off+length > e.size {
			length = e.size - off
		}
		if rerr := f.Range(off, length); rerr != nil {
			failed = true
			failCount.Add(1)
			o.printf("[progress] hydrate-tree: file index=%d state=failed code=hydrate_failed size=%d path=%s\n", e.index, e.size, e.path)
			break
		}
		lastProgressNs.Store(time.Now().UnixNano()) // диапазон завершился
		o.printf("[progress] hydrate-tree: progress index=%d done=%d size=%d path=%s\n", e.index, off+length, e.size, e.path)
	}
	if aborted {
		return
	}
	if !failed {
		okCount.Add(1)
		o.printf("[progress] hydrate-tree: file index=%d state=ok size=%d path=%s\n", e.index, e.size, e.path)
	}
}
