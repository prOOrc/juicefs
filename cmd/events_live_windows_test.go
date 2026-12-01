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

// Живая проба полного событийного круга на реальном стенде (add-cfapi-events-
// consumer, задача 11.1). Запускается только с AGIO_DRIVE_LIVE=1 (иначе —
// SKIP, обычные гейты её не гоняют). Стенд по умолчанию локальный: redis в
// Docker (127.0.0.1:6379, DB 14 по умолчанию), meta-proxy с
// --outbox-enabled --events-enabled, два `clouddrive serve` (продюсер без
// флага, потребитель с --events-subscription) против прокси. Storage — file://
// на временный каталог, никаких внешних сервисов.
//
// Что доказывает: полный круг семи типов (FILE_CREATED, FILE_WRITTEN,
// FILE_RENAMED, DIR_CREATED, DIR_DELETED, FILE_DELETED, DIR_MOVED) — продюсер
// пишет в свой sync root, потребитель видит правки БЕЗ рестарта; identity
// совпадает на обеих сторонах; перенос каталога без echo-петли; латентность
// FILE_WRITTEN (20 замеров; гейт p50 ≤ 2с / p95 ≤ 5с относится к сегменту
// доставки «версия выгружена в hub → видна у потребителя»; полный круг
// «закрытие файла у продюсера → видна у потребителя» несёт спроектированный
// дебаунс выгрузки 2с — ingestDebounceDelay, отключить его нельзя, — поэтому
// полный круг фиксируется в логе теста); resume после разрыва стрима
// (рестарт meta-proxy: событие, случившееся в разрыве, подтягивается
// потребителем без его рестарта, курсор сохранён).
//
// Замечания по среде (честно):
//   - реальный suspend машины из теста недостижим — resume симулируется
//     разрывом стрима (убийство meta-proxy); на stage-прокси рестартовать
//     общий прокси нельзя, там сценарий («правка с другой машины подтягивается
//     на рестарте потребителя») гоняется вручную перезапуском serve.
//   - в этой среде (Windows + Docker Desktop NAT) клиент prOOrc/go-redis
//     (replace в go.mod) сжигает несколько read-timeout'ов на ПЕРВОЙ команде
//     каждого нового соединения — прецедент задокументирован в архиве
//     add-meta-events-bridge («Примечание к гейтам», delivery-тесты на
//     Windows+Docker-NAT). Мета-URL стенда поэтому несёт ?read-timeout=0.3s —
//     цена одного нового соединения падает до секунд; на других машинах
//     параметр безвреден.
//   - «видимость в проводнике» проверяется наблюдаемой частью: размер и
//     состав каталога читаются обычными os.Stat/ReadDir (FindFirstFile-уровень
//     запроса к namespace), без принудительного обновления. Саму отрисовку
//     проводника (SHChangeNotify — D22, best-effort) из автотеста не увидеть —
//     ручной хвост владельца.
//   - ТЕСТ НЕ ДЕЛАЕТ cfapi-ВЫЗОВОВ К ФАЙЛАМ sync root: CfOpenFileWithOplock
//     (PlaceholderStandardInfoByPath/PlaceholderStateByPath из постороннего
//     процесса) в окно remove+create-финализации выгрузки вешает oplock-break
//     без ACK — воркер ingest'а провайдера блокируется навсегда, конвейер
//     выгрузки встаёт (живая проба 01.12: первая выгрузка проходит, все
//     последующие — нет; в смоук-прогоне без cfapi-вызовов тот же круг
//     проходил). Поэтому identity читается из индексов state-dir
//     (cfprovider.NewIndex/LookupPath), завершение выгрузки — по строке
//     `uploaded` в логе продюсера.
//
// Артефакты: процессы (proxy + 2 serve) убиваются всегда; sync root'ы
// разрегистрируются; DB редиса FLUSHDB в начале и в конце; каталог стенда
// удаляется (AGIO_DRIVE_LIVE_KEEP=1 — оставить для разбора, процессы всё
// равно убиваются). Переменные: AGIO_DRIVE_LIVE_BIN — готовый бинарь движка
// (пропустить сборку), AGIO_DRIVE_LIVE_KEEP=1 — сохранить каталог стенда.
package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sys/windows/registry"

	"github.com/juicedata/juicefs/pkg/cfprovider"
)

// Константы стенда. DB 14 — по конвенции живых проб (задевать 8-13 нельзя;
// 14/15 использует cmd/integration_test.go — FLUSHDB до и после).
const (
	liveRedisAddr       = "127.0.0.1:6379"
	liveRedisDB         = 14
	liveVolume          = "events-live-probe"
	liveReadTimeout     = "0.3s" // компенсация среды: см. шапку файла
	liveProxyLogMarker  = "gRPC server listening on"
	liveWalkDoneMarker  = "walk complete:"
	liveStateLiveMarker = "state=live"
	liveBinName         = "jfs-cfapi-live.exe"
)

// liveWaitTimeout — общий потолок ожидания одного шага круга; латентность
// FILE_WRITTEN с дебаунсом укладывается с запасом.
const liveWaitTimeout = 90 * time.Second

// TestEventsLiveFullCircle — полный событийный круг против реального стенда
// (meta-proxy + два serve). Без AGIO_DRIVE_LIVE=1 — SKIP.
func TestEventsLiveFullCircle(t *testing.T) {
	if os.Getenv("AGIO_DRIVE_LIVE") != "1" {
		t.Skip("live probe: set AGIO_DRIVE_LIVE=1 to run the full stand (redis + meta-proxy + two serves)")
	}

	base := filepath.Join(os.TempDir(), "events-live-"+time.Now().Format("150405")+"-"+uuid.NewString()[:8])
	dirs := liveDirs{
		bucket:    filepath.Join(base, "bucket"),
		prodRoot:  filepath.Join(base, "prod-root"),
		consRoot:  filepath.Join(base, "cons-root"),
		prodState: filepath.Join(base, "prod-state"),
		consState: filepath.Join(base, "cons-state"),
		logs:      filepath.Join(base, "logs"),
		binDir:    filepath.Join(base, "bin"),
	}
	for _, d := range []string{dirs.bucket, dirs.prodRoot, dirs.consRoot, dirs.prodState, dirs.consState, dirs.logs, dirs.binDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// Каталог стенда удаляется в cleanup последним (LIFO — регистрируем
	// первым), если не просят сохранить для разбора.
	keep := os.Getenv("AGIO_DRIVE_LIVE_KEEP") == "1"
	t.Cleanup(func() {
		if !keep {
			_ = os.RemoveAll(base)
		} else {
			t.Logf("live stand kept at %s", base)
		}
	})

	// Реестр Explorer — только под временным подключом (как в
	// withTestSyncRootBase): register/unregister идут в этом процессе,
	// реальные ключи AgioDrive!* не затрагиваются.
	restoreKey := syncRootManagerKeyPath
	testBase := `Software\Agio\clouddrive-test\` + uuid.NewString()
	syncRootManagerKeyPath = testBase
	t.Cleanup(func() {
		syncRootManagerKeyPath = restoreKey
		_ = registryDeleteTree(registry.CURRENT_USER, testBase)
	})

	bin := filepath.Join(dirs.binDir, liveBinName)
	liveBuildBinary(t, bin)
	liveFlushDB(t)

	metaURL := fmt.Sprintf("redis://%s/%d?read-timeout=%s", liveRedisAddr, liveRedisDB, liveReadTimeout)
	grpcAddr := fmt.Sprintf("127.0.0.1:%d", liveFreePort(t))

	// Формат тома (in-process, как в integration_test.go).
	if err := Main([]string{"", "format", "--storage", "file", "--bucket", dirs.bucket, "--trash-days", "0", metaURL, liveVolume}); err != nil {
		t.Fatalf("format: %v", err)
	}

	// Регистрация sync root'ов (in-process; CfRegisterSyncRoot реальный).
	liveRegister(t, dirs.prodRoot, "live-prod")
	liveRegister(t, dirs.consRoot, "live-cons")
	t.Cleanup(func() {
		liveUnregister(t, dirs.prodRoot, "live-prod")
		liveUnregister(t, dirs.consRoot, "live-cons")
	})

	// meta-proxy: продюсер outbox + мост WatchEvents.
	proxy := liveStart(t, bin, dirs.logs, "proxy", "meta-proxy",
		"--meta-backend", metaURL, "--addr", grpcAddr, "--outbox-enabled", "--events-enabled")
	liveWaitLog(t, filepath.Join(dirs.logs, "proxy.log"), liveProxyLogMarker, liveWaitTimeout, "meta-proxy listen")

	// Продюсер («другая машина») и потребитель (--events-subscription).
	liveStartServe(t, bin, dirs.logs, "prod", dirs.prodRoot, dirs.prodState, false, "grpc://"+grpcAddr)
	cons := liveStartServe(t, bin, dirs.logs, "cons", dirs.consRoot, dirs.consState, true, "grpc://"+grpcAddr)
	liveWaitLog(t, filepath.Join(dirs.logs, "prod.log"), liveWalkDoneMarker, liveWaitTimeout, "producer walk")
	liveWaitLog(t, filepath.Join(dirs.logs, "cons.log"), liveStateLiveMarker, liveWaitTimeout, "consumer live")
	// FLUSHDB в конце — после смерти процессов (LIFO: регистрация после их
	// cleanup'ов).
	t.Cleanup(func() {
		rdb := redis.NewClient(&redis.Options{Addr: liveRedisAddr, DB: liveRedisDB})
		_ = rdb.FlushDB(context.Background()).Err()
		rdb.Close()
	})

	prodRoot, consRoot := dirs.prodRoot, dirs.consRoot

	// При падении теста — хвосты логов стенда в вывод (диагностика без KEEP).
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, name := range []string{"proxy", "prod", "cons"} {
			if b, err := os.ReadFile(filepath.Join(dirs.logs, name+".log")); err == nil {
				t.Logf("DIAG %s.log tail:\n%s", name, tailOf(string(b), 1200))
			}
		}
	})

	// Рабочий подкаталог пробы — DIR_CREATED первым шагом круга.
	liveStep(t, "DIR_CREATED", func() {
		if err := os.Mkdir(filepath.Join(prodRoot, "live"), 0o755); err != nil {
			t.Fatalf("mkdir live: %v", err)
		}
		liveWaitExists(t, filepath.Join(consRoot, "live"), true, "consumer sees dir 'live'")
	})

	// FILE_CREATED: файл у продюсера → плейсхолдер у потребителя, identity
	// совпадает (inode backend на обеих сторонах — по индексам state-dir),
	// контент гидрируется.
	aProd := filepath.Join(prodRoot, "live", "a.txt")
	aCons := filepath.Join(consRoot, "live", "a.txt")
	liveStep(t, "FILE_CREATED", func() {
		liveWriteFile(t, aProd, "hello-v1\n")
		liveWaitExists(t, aCons, true, "consumer sees a.txt")
		prodIno, consIno := liveIdentityPair(t, dirs.prodState, dirs.consState, "/live/a.txt")
		if prodIno == 0 || prodIno != consIno {
			t.Fatalf("identity mismatch: producer inode %d, consumer inode %d", prodIno, consIno)
		}
		got, err := os.ReadFile(aCons)
		if err != nil {
			t.Fatalf("read consumer placeholder (hydration): %v", err)
		}
		if string(got) != "hello-v1\n" {
			t.Fatalf("consumer content = %q, want %q", got, "hello-v1\n")
		}
	})

	// FILE_WRITTEN: дописывание → выгрузка продюсера (по строке лога — не
	// касаясь файла: см. liveWaitUpload), затем событие у потребителя.
	// Таймаут на первом — проблема выгрузки, на втором — доставки.
	liveStep(t, "FILE_WRITTEN", func() {
		liveAppendFile(t, aProd, "world-v2\n")
		liveWaitUpload(t, filepath.Join(dirs.logs, "prod.log"), "/live/a.txt", 2, "producer re-upload")
		liveWaitSize(t, aCons, len("hello-v1\nworld-v2\n"), "consumer sees new size")
		got, err := os.ReadFile(aCons)
		if err != nil {
			t.Fatalf("read consumer placeholder: %v", err)
		}
		if string(got) != "hello-v1\nworld-v2\n" {
			t.Fatalf("consumer content = %q after append", got)
		}
	})

	// FILE_DELETED: отдельный файл, применённый потребителем через
	// FILE_CREATED (не через rename-apply: запись после identity-first
	// переименования остаётся hydrated/not-in-sync — применитель честно
	// защищает её от удаления, см. находку в tasks.md 11.1).
	cProd := filepath.Join(prodRoot, "live", "c.txt")
	cCons := filepath.Join(consRoot, "live", "c.txt")
	liveStep(t, "FILE_DELETED", func() {
		liveWriteFile(t, cProd, "delete-me\n")
		liveWaitExists(t, cCons, true, "consumer sees c.txt")
		liveSettle(t, 2*time.Second)
		if err := os.Remove(cProd); err != nil {
			t.Fatalf("unlink c.txt: %v", err)
		}
		liveWaitExists(t, cCons, false, "consumer c.txt gone")
	})

	// FILE_RENAMED: старого нет, новое с прежней identity.
	bProd := filepath.Join(prodRoot, "live", "b.txt")
	bCons := filepath.Join(consRoot, "live", "b.txt")
	liveStep(t, "FILE_RENAMED", func() {
		before := liveInodeAt(t, dirs.consState, "/live/a.txt")
		if before == 0 {
			t.Fatalf("consumer identity lost before rename")
		}
		if err := os.Rename(aProd, bProd); err != nil {
			t.Fatalf("rename: %v", err)
		}
		liveWaitExists(t, bCons, true, "consumer sees b.txt")
		liveWaitExists(t, aCons, false, "consumer a.txt gone")
		var after uint64
		liveWaitFor(t, "consumer index inode of /live/b.txt", liveWaitTimeout, func() bool {
			after = liveInodeAt(t, dirs.consState, "/live/b.txt")
			return after != 0
		})
		if before != after {
			t.Fatalf("identity changed across rename: %d -> %d", before, after)
		}
	})

	// DIR_CREATED (второй) + ребёнок для DIR_MOVED.
	childProd := filepath.Join(prodRoot, "live", "mvdir", "child.txt")
	childCons := filepath.Join(consRoot, "live", "mvdir", "child.txt")
	var childIno uint64
	liveStep(t, "DIR_CREATED/mvdir+child", func() {
		if err := os.Mkdir(filepath.Join(prodRoot, "live", "mvdir"), 0o755); err != nil {
			t.Fatalf("mkdir mvdir: %v", err)
		}
		liveWaitExists(t, filepath.Join(consRoot, "live", "mvdir"), true, "consumer sees mvdir")
		liveWriteFile(t, childProd, "child-v1\n")
		liveWaitExists(t, childCons, true, "consumer sees child.txt")
		_, childIno = liveIdentityPair(t, dirs.prodState, dirs.consState, "/live/mvdir/child.txt")
		if childIno == 0 {
			t.Fatalf("child identity is zero")
		}
	})

	// DIR_DELETED: пустой каталог исчезает у потребителя.
	liveStep(t, "DIR_DELETED", func() {
		liveSettle(t, 3*time.Second)
		emptyProd := filepath.Join(prodRoot, "live", "empty")
		emptyCons := filepath.Join(consRoot, "live", "empty")
		if err := os.Mkdir(emptyProd, 0o755); err != nil {
			t.Fatalf("mkdir empty: %v", err)
		}
		liveWaitExists(t, emptyCons, true, "consumer sees empty dir")
		if err := os.Remove(emptyProd); err != nil {
			t.Fatalf("rmdir empty: %v", err)
		}
		liveWaitExists(t, emptyCons, false, "consumer empty dir gone")
	})

	// DIR_MOVED: перенос каталога с детьми; дети с прежней identity под
	// новым путём; один перенос на диске, стабильность во времени (без
	// echo-петли: строка потребителя про suppress/echo не является ошибкой —
	// проверяем наблюдаемое: старого пути нет, новый стабильный).
	mvCons2 := filepath.Join(consRoot, "live", "mvdir2")
	liveStep(t, "DIR_MOVED", func() {
		liveSettle(t, 3*time.Second)
		if err := os.Rename(filepath.Join(prodRoot, "live", "mvdir"), filepath.Join(prodRoot, "live", "mvdir2")); err != nil {
			t.Fatalf("rename mvdir: %v", err)
		}
		liveWaitExists(t, filepath.Join(mvCons2, "child.txt"), true, "consumer sees moved child")
		liveWaitExists(t, filepath.Join(consRoot, "live", "mvdir"), false, "consumer old mvdir gone")
		var moved uint64
		liveWaitFor(t, "consumer index inode of /live/mvdir2/child.txt", liveWaitTimeout, func() bool {
			moved = liveInodeAt(t, dirs.consState, "/live/mvdir2/child.txt")
			return moved != 0
		})
		if moved != childIno {
			t.Fatalf("child identity changed across dir move: %d -> %d", childIno, moved)
		}
		// Стабильность: через 3с тот же результат (нет самопетли).
		time.Sleep(3 * time.Second)
		if _, err := os.Stat(filepath.Join(mvCons2, "child.txt")); err != nil {
			t.Fatalf("moved child vanished after settle: %v", err)
		}
		if _, err := os.Stat(filepath.Join(consRoot, "live", "mvdir")); !os.IsNotExist(err) {
			t.Fatalf("old mvdir reappeared (echo loop): %v", err)
		}
	})

	// Латентность FILE_WRITTEN: 20 замеров. Сегмент доставки — от момента,
	// когда версия выгружена продюсером в hub (строка `uploaded` в логе
	// продюсера), до появления размера у потребителя; гейт p50 ≤ 2с / p95 ≤ 5с
	// относится к доставке. Полный круг (закрытие файла → виден) фиксируем
	// в лог: у него спроектированный пол 2с (дебаунс выгрузки продюсера).
	latFile := filepath.Join(prodRoot, "live", "lat.txt")
	latCons := filepath.Join(consRoot, "live", "lat.txt")
	prodLog := filepath.Join(dirs.logs, "prod.log")
	var full, delivery []time.Duration
	liveStep(t, "FILE_WRITTEN latency", func() {
		liveWriteFile(t, latFile, "v0\n")
		liveWaitUpload(t, prodLog, "/live/lat.txt", 1, "lat.txt v0 upload")
		liveWaitExists(t, latCons, true, "consumer sees lat.txt")
		size := len("v0\n")
		for i := 1; i <= 20; i++ {
			line := fmt.Sprintf("measurement-%d\n", i)
			liveAppendFile(t, latFile, line)
			t0 := time.Now()
			liveWaitUpload(t, prodLog, "/live/lat.txt", i+1, fmt.Sprintf("lat.txt measurement %d upload", i))
			t1 := time.Now()
			size += len(line)
			liveWaitSize(t, latCons, size, fmt.Sprintf("consumer sees measurement %d", i))
			t2 := time.Now()
			full = append(full, t2.Sub(t0))
			delivery = append(delivery, t2.Sub(t1))
			// Пауза между замерами: развязать окно debounce выгрузки и окно
			// apply потребителя (при бек-ту-бек аппендах вскрывается дефект
			// «выгрузка после чужого apply не происходит» — см. tasks.md 11.1;
			// темп пользователя — секунды между правками).
			liveSettle(t, 5*time.Second)
		}
	})
	f50, f95 := livePercentileOf(full, 50), livePercentileOf(full, 95)
	d50, d95 := livePercentileOf(delivery, 50), livePercentileOf(delivery, 95)
	t.Logf("LATENCY full circle p50=%s p95=%s (содержит спроектированный дебаунс выгрузки продюсера 2с)", f50, f95)
	t.Logf("LATENCY delivery p50=%s p95=%s", d50, d95)
	if d50 > 2*time.Second {
		t.Fatalf("delivery p50 %s > 2s", d50)
	}
	if d95 > 5*time.Second {
		t.Fatalf("delivery p95 %s > 5s", d95)
	}

	// Resume после разрыва стрима: рестарт meta-proxy (на stage общий прокси
	// рестартовать нельзя — там сценарий «правка с другой машины подтягивается
	// на рестарте потребителя» гоняется перезапуском serve вручную). Запись
	// в окне разрыва падает в журнал продюсера и доигрывается после возврата
	// прокси; потребитель видит её БЕЗ собственного рестарта.
	gapProd := filepath.Join(prodRoot, "live", "gap.txt")
	gapCons := filepath.Join(consRoot, "live", "gap.txt")
	liveStep(t, "resume-after-stream-break", func() {
		liveWriteFile(t, gapProd, "gap-v1\n")
		liveWaitExists(t, gapCons, true, "consumer sees gap.txt v1")

		// Разрыв: убить прокси.
		liveKillTree(t, proxy.Process.Pid)
		time.Sleep(2 * time.Second)

		// Правка в окне разрыва (выгрузка упадёт в ops-журнал продюсера).
		liveAppendFile(t, gapProd, "gap-v2\n")

		// Прокси возвращается на тот же порт.
		liveStart(t, bin, dirs.logs, "proxy", "meta-proxy",
			"--meta-backend", metaURL, "--addr", grpcAddr, "--outbox-enabled", "--events-enabled")
		liveWaitLog(t, filepath.Join(dirs.logs, "proxy.log"), liveProxyLogMarker, liveWaitTimeout, "meta-proxy re-listen")

		// Журнал продюсера доигрывает выгрузку; потребитель переподключается
		// с применённым курсором и получает событие.
		liveWaitSizeT(t, gapCons, len("gap-v1\ngap-v2\n"), 150*time.Second, "consumer sees gap v2 after reconnect")
		if !liveProcessAlive(cons.Process.Pid) {
			t.Fatalf("consumer process %d died during resume", cons.Process.Pid)
		}
		if _, err := os.Stat(filepath.Join(dirs.consState, "events.cursor")); err != nil {
			t.Fatalf("consumer cursor file missing: %v", err)
		}
	})

	// Финальная сводка — основа записи в tasks.md.
	t.Logf("RESULT: seven-type circle PASS; delivery p50=%s p95=%s; full circle p50=%s p95=%s (includes designed 2s producer ingest debounce)", d50, d95, f50, f95)
}

// liveDirs — каталоги стенда.
type liveDirs struct {
	bucket, prodRoot, consRoot, prodState, consState, logs, binDir string
}

// liveStep — именованный шаг круга: имя попадает в лог при падении.
func liveStep(t *testing.T, name string, fn func()) {
	t.Helper()
	t.Logf("STEP %s", name)
	fn()
}

// liveSettle — пауза оседания: применитель потребителя скипает события по
// out-of-sync записям в транзиентном окне своего предыдущего identity-first
// apply (см. события applyFileDeleted/applyFileWritten «out-of-sync;
// skipped»), реалистичный темп пользователя (секунды) вне этих окон.
func liveSettle(t *testing.T, d time.Duration) {
	t.Helper()
	time.Sleep(d)
}

// liveBuildBinary собирает движок с тегами cfapi-сборки (тот же рецепт, что в
// гейтах задачи 10.1), если AGIO_DRIVE_LIVE_BIN не указан.
func liveBuildBinary(t *testing.T, bin string) {
	t.Helper()
	if alt := os.Getenv("AGIO_DRIVE_LIVE_BIN"); alt != "" {
		if _, err := os.Stat(alt); err != nil {
			t.Fatalf("AGIO_DRIVE_LIVE_BIN %s: %v", alt, err)
		}
		if err := copyFile(alt, bin, false); err != nil {
			t.Fatalf("copy prebuilt binary: %v", err)
		}
		return
	}
	// Тест лежит в cmd/, корень модуля — на уровень выше.
	repo, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	repo = filepath.Dir(repo)
	cmd := exec.Command("go", "build", "-tags", "cfapionly,nosqlite,nogspt,nogateway,nowebdav", "-o", bin, ".")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build engine: %v\n%s", err, out)
	}
}

// liveFlushDB — чистая DB стенда до пробы (повторный FLUSHDB — в cleanup,
// после смерти процессов).
func liveFlushDB(t *testing.T) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: liveRedisAddr, DB: liveRedisDB})
	defer rdb.Close()
	if err := rdb.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("flushdb %d: %v", liveRedisDB, err)
	}
}

// liveRegister — регистрация sync root в этом процессе (реальный
// CfRegisterSyncRoot + Explorer-ключи под временной веткой).
func liveRegister(t *testing.T, root, accountID string) {
	t.Helper()
	if err := Main([]string{"", "clouddrive", "--root", root, "--account-id", accountID, "register"}); err != nil {
		t.Fatalf("register %s: %v", root, err)
	}
}

// liveUnregister — разрегистрация sync root (cleanup; отказ не фатален —
// проба и так заканчивается).
func liveUnregister(t *testing.T, root, accountID string) {
	t.Helper()
	if err := Main([]string{"", "clouddrive", "--root", root, "--account-id", accountID, "unregister"}); err != nil {
		t.Logf("unregister %s: %v", root, err)
	}
}

// liveStart — запуск подпроцесса движка с логом в файл; процесс регистрируется
// в cleanup (kill tree всегда, даже при панике теста).
func liveStart(t *testing.T, bin, logsDir, name string, args ...string) *exec.Cmd {
	t.Helper()
	logPath := filepath.Join(logsDir, name+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create log %s: %v", logPath, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		t.Fatalf("start %s: %v", name, err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		logFile.Close()
		liveKillTree(t, pid)
	})
	return cmd
}

// liveStartServe — clouddrive serve против указанного meta-url (флаги
// родителя до подкоманды — parent-chain urfave/cli).
func liveStartServe(t *testing.T, bin, logsDir, name, root, stateDir string, events bool, metaURI string) *exec.Cmd {
	t.Helper()
	args := []string{"clouddrive", "--root", root, "--state-dir", stateDir}
	if events {
		args = append(args, "--events-subscription")
	}
	args = append(args, "serve", metaURI)
	return liveStart(t, bin, logsDir, name, args...)
}

// liveWaitLog — ждать подстроки в файле лога (поллинг с таймаутом); при
// неудаче — хвост лога в сообщении.
func liveWaitLog(t *testing.T, path, substr string, timeout time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			last = string(b)
			if strings.Contains(last, substr) {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("%s: marker %q not found in %s within %s; log tail: %s", what, substr, path, timeout, tailOf(last, 1500))
}

// liveWaitExists — ждать появления/исчезновения пути у потребителя.
func liveWaitExists(t *testing.T, path string, want bool, what string) {
	t.Helper()
	liveWaitFor(t, what, liveWaitTimeout, func() bool {
		_, err := os.Stat(path)
		return want == (err == nil)
	})
}

// liveWaitSize — ждать точный логический размер записи sync root (os.Stat по
// плейсхолдеру возвращает логический размер из метаданных — это и есть
// наблюдаемая «видимость в проводнике»: обычный stat без F5-действий).
func liveWaitSize(t *testing.T, path string, size int, what string) {
	t.Helper()
	liveWaitFor(t, what, liveWaitTimeout, func() bool {
		fi, err := os.Stat(path)
		return err == nil && fi.Size() == int64(size)
	})
}

// liveWaitSizeT — то же с явным таймаутом (resume ждёт дольше шага круга).
func liveWaitSizeT(t *testing.T, path string, size int, timeout time.Duration, what string) {
	t.Helper()
	liveWaitFor(t, what, timeout, func() bool {
		fi, err := os.Stat(path)
		return err == nil && fi.Size() == int64(size)
	})
}

// liveWaitFor — общий поллинг условия.
func liveWaitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s: condition not met within %s", what, timeout)
}

// liveWaitUpload ждёт в логе продюсера n-ю строку выгрузки записи
// `ingest <fsPath>: uploaded` (финализация выгрузки завершена). Лог — а не
// cfapi-запросы к файлу: CfOpenFileWithOplock из теста в окно
// remove+create-финализации вешает oplock-break без ACK, и воркер ingest'а
// блокируется навсегда (живая проба 01.12: первая выгрузка проходит, весь
// конвейер встаёт; в смоук-прогоне без cfapi-вызовов тот же круг проходил).
func liveWaitUpload(t *testing.T, prodLog, fsPath string, n int, what string) {
	t.Helper()
	want := fmt.Sprintf("ingest %s: uploaded", fsPath)
	deadline := time.Now().Add(liveWaitTimeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(prodLog); err == nil && strings.Count(string(b), want) >= n {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("%s: %d occurrences of %q not found in %s within %s", what, n, want, prodLog, liveWaitTimeout)
}

// liveInodeAt — inode записи в индексе данного state-dir (0 — записи нет).
// Индекс, а не cfapi-запрос к плейсхолдеру: см. liveWaitUpload.
func liveInodeAt(t *testing.T, stateDir, indexPath string) uint64 {
	t.Helper()
	ix, err := cfprovider.NewIndex(stateDir)
	if err != nil {
		t.Fatalf("open index %s: %v", stateDir, err)
	}
	defer func() {
		if err := ix.Close(); err != nil {
			t.Logf("close index %s: %v", stateDir, err)
		}
	}()
	ino, ok := ix.LookupPath(indexPath)
	if !ok {
		return 0
	}
	return ino
}

// liveIdentityPair возвращает (producer inode, consumer inode) записи по
// индексам state-dir, дожидаясь ненулевых значений на обеих сторонах
// (появляются после финализации выгрузки / применения события).
func liveIdentityPair(t *testing.T, prodState, consState, indexPath string) (uint64, uint64) {
	t.Helper()
	var prodIno, consIno uint64
	liveWaitFor(t, "producer index inode of "+indexPath, liveWaitTimeout, func() bool {
		prodIno = liveInodeAt(t, prodState, indexPath)
		return prodIno != 0
	})
	liveWaitFor(t, "consumer index inode of "+indexPath, liveWaitTimeout, func() bool {
		consIno = liveInodeAt(t, consState, indexPath)
		return consIno != 0
	})
	return prodIno, consIno
}

// liveWriteFile / liveAppendFile — запись на стороне продюсера.
func liveWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func liveAppendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("append open %s: %v", path, err)
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		t.Fatalf("append write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("append close %s: %v", path, err)
	}
}

// livePercentileOf — перцентиль pct (50 или 95) по выборке длительностей.
func livePercentileOf(ds []time.Duration, pct int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := len(sorted) * pct / 100
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// liveKillTree — taskkill /F /T по PID (/T — страховка на случай детей).
// Отсутствие процесса — не ошибка.
func liveKillTree(t *testing.T, pid int) {
	t.Helper()
	_ = exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid)).Run()
}

// liveProcessAlive — жив ли процесс (tasklist по PID).
func liveProcessAlive(pid int) bool {
	return exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH").Run() == nil
}

// liveFreePort — свободный TCP-порт для прокси (между закрытием слушателя и
// запуском прокси порт может занять кто-то другой — тогда прокси упадёт с
// FATAL в логе, и liveWaitLog это поймает).
func liveFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// tailOf — хвост строки для сообщений.
func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
