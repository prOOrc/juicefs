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

package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/urfave/cli/v2"
	"golang.org/x/sys/windows/registry"
)

// withTestSyncRootBase — подмена корневой ветки SyncRootManager на временный
// подключ `Software\Agio\clouddrive-test\<uuid>` (задача 9.6): тесты
// обязаны писать только под тестовый подключ, реальные ключи
// AgioDrive!* не затрагиваются. Очистка — t.Cleanup: восстановление
// переменной и удаление дерева тестового подключа.
func withTestSyncRootBase(t *testing.T) string {
	t.Helper()
	orig := syncRootManagerKeyPath
	testBase := `Software\Agio\clouddrive-test\` + uuid.NewString()
	syncRootManagerKeyPath = testBase
	t.Cleanup(func() {
		syncRootManagerKeyPath = orig
		_ = registryDeleteTree(registry.CURRENT_USER, testBase)
	})
	return testBase
}

// cloudDriveTestRoot — правдоподобный путь корня для теста (в реестр пишут
// только хелперы реестра, каталог не создаётся).
func cloudDriveTestRoot(name string) string {
	return `C:\AgioTest\` + name + `-` + uuid.NewString()
}

// requireSyncRootPath — UserSyncRoots\<SID> ключа равен ожидаемому пути.
func requireSyncRootPath(t *testing.T, keyPath, sid, want string) {
	t.Helper()
	got, err := readSyncRootRegistryPath(keyPath, sid)
	if err != nil {
		t.Fatalf("read UserSyncRoots of HKCU\\%s: %v", keyPath, err)
	}
	if !cloudDrivePathsEqual(got, want) {
		t.Fatalf("UserSyncRoots of HKCU\\%s = %q, want %q", keyPath, got, want)
	}
}

// requireKeyMissing — ключ реестра отсутствует.
func requireKeyMissing(t *testing.T, keyPath string) {
	t.Helper()
	if _, err := registry.OpenKey(registry.CURRENT_USER, keyPath, registry.QUERY_VALUE); !errors.Is(err, registry.ErrNotExist) {
		t.Fatalf("key HKCU\\%s must be deleted, got err %v", keyPath, err)
	}
}

// (а)(б) задача 9.6: два register с разными account-id → два ключа со
// своими путями; unregister одного — второй цел.
func TestCloudDriveMultiRootRegistry(t *testing.T) {
	base := withTestSyncRootBase(t)
	sid, err := currentUserSIDStr()
	if err != nil {
		t.Fatalf("current user SID: %v", err)
	}
	rootA := cloudDriveTestRoot("root-a")
	rootB := cloudDriveTestRoot("root-b")

	// (а) два register с разными account-id.
	if err := writeSyncRootRegistry(rootA, sid, "Agio", `C:\icons\a.exe,0`); err != nil {
		t.Fatalf("register root A (Agio): %v", err)
	}
	if err := writeSyncRootRegistry(rootB, sid, "company1", `C:\icons\b.exe,3`); err != nil {
		t.Fatalf("register root B (company1): %v", err)
	}
	keys, err := listCloudDriveSyncRootKeys(sid)
	if err != nil {
		t.Fatalf("list sync root keys: %v", err)
	}
	if len(keys) != 2 || keys["Agio"] == "" || keys["company1"] == "" {
		t.Fatalf("want exactly keys Agio and company1, got %v", keys)
	}
	for id, keyPath := range keys {
		if !strings.HasPrefix(keyPath, base+`\`) {
			t.Fatalf("key of %s escaped the test base: HKCU\\%s", id, keyPath)
		}
	}
	requireSyncRootPath(t, keys["Agio"], sid, rootA)
	requireSyncRootPath(t, keys["company1"], sid, rootB)

	// IconResource: пользовательский ресурс пишется как задан.
	keyIcon, err := registry.OpenKey(registry.CURRENT_USER, keys["Agio"], registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("open key of Agio: %v", err)
	}
	iconA, _, err := keyIcon.GetStringValue("IconResource")
	keyIcon.Close()
	if err != nil {
		t.Fatalf("read IconResource of Agio: %v", err)
	}
	if iconA != `C:\icons\a.exe,0` {
		t.Fatalf("IconResource of Agio = %q, want C:\\icons\\a.exe,0", iconA)
	}

	// (б) unregister корня A — ключ A снесён, ключ B цел.
	if err := deleteSyncRootRegistry(rootA, sid); err != nil {
		t.Fatalf("unregister root A: %v", err)
	}
	requireKeyMissing(t, keys["Agio"])
	requireSyncRootPath(t, keys["company1"], sid, rootB)
	if err := deleteSyncRootRegistry(rootB, sid); err != nil {
		t.Fatalf("unregister root B: %v", err)
	}
	requireKeyMissing(t, keys["company1"])
}

// (в) задача 9.6: legacy-ключ (Agio) с тем же путём мигрирует — удалён,
// новый ключ с новым id создан; чужой ключ другого пути не тронут.
func TestCloudDriveLegacyKeyMigration(t *testing.T) {
	withTestSyncRootBase(t)
	sid, err := currentUserSIDStr()
	if err != nil {
		t.Fatalf("current user SID: %v", err)
	}
	rootX := cloudDriveTestRoot("root-x")
	rootY := cloudDriveTestRoot("root-y")

	// Рукописный legacy-ключ и сосед на другом пути.
	if err := writeSyncRootRegistry(rootX, sid, "Agio", "legacy.exe,0"); err != nil {
		t.Fatalf("write legacy key (Agio): %v", err)
	}
	if err := writeSyncRootRegistry(rootY, sid, "other", "other.exe,0"); err != nil {
		t.Fatalf("write neighbor key (other): %v", err)
	}

	// Первый register с новым id на тот же путь: legacy удалён, новый создан.
	if err := writeSyncRootRegistry(rootX, sid, "company1", "new.exe,1"); err != nil {
		t.Fatalf("register root X (company1): %v", err)
	}
	keys, err := listCloudDriveSyncRootKeys(sid)
	if err != nil {
		t.Fatalf("list sync root keys: %v", err)
	}
	if keys["Agio"] != "" {
		t.Fatalf("legacy key was not migrated: %v", keys)
	}
	if keys["company1"] == "" || keys["other"] == "" {
		t.Fatalf("want keys company1 and other, got %v", keys)
	}
	requireSyncRootPath(t, keys["company1"], sid, rootX)
	requireSyncRootPath(t, keys["other"], sid, rootY)
	requireKeyMissing(t, syncRootRegistryPath(sid, "Agio"))

	// Повторный register своего id (тот же путь) — соседей не затрагивает.
	if err := writeSyncRootRegistry(rootX, sid, "company1", "new.exe,1"); err != nil {
		t.Fatalf("re-register root X (company1): %v", err)
	}
	requireSyncRootPath(t, keys["other"], sid, rootY)
}

// (г) задача 9.6: детект регистрации по пути среди ключей провайдера —
// каждый корень матчит только свой ключ; чужие формат/SID/путь не матчатся;
// путь сравнивается без учёта регистра (Windows).
func TestCloudDriveStatusDetection(t *testing.T) {
	base := withTestSyncRootBase(t)
	sid, err := currentUserSIDStr()
	if err != nil {
		t.Fatalf("current user SID: %v", err)
	}
	rootA := cloudDriveTestRoot("root-a")
	rootB := cloudDriveTestRoot("root-b")
	if err := writeSyncRootRegistry(rootA, sid, "Agio", "a.exe,0"); err != nil {
		t.Fatalf("register root A (Agio): %v", err)
	}
	if err := writeSyncRootRegistry(rootB, sid, "company2", "b.exe,0"); err != nil {
		t.Fatalf("register root B (company2): %v", err)
	}
	// Ключи, которые детект обязан пропустить: чужой SID и мусорный
	// accountId (не нашего формата). Создаются напрямую под тестовой базой.
	foreignSID := base + `\` + cloudDriveSyncRootKeyName("S-1-5-0-99999", "Agio")
	if k, _, err := registry.CreateKey(registry.CURRENT_USER, foreignSID, registry.SET_VALUE); err != nil {
		t.Fatalf("create foreign-SID key: %v", err)
	} else {
		k.Close()
	}
	garbage := base + `\` + cloudDriveProviderID + `!` + sid + `!bad!id`
	if k, _, err := registry.CreateKey(registry.CURRENT_USER, garbage, registry.SET_VALUE); err != nil {
		t.Fatalf("create garbage key: %v", err)
	} else {
		k.Close()
	}

	matchedA, err := syncRootKeysForRoot(rootA, sid)
	if err != nil {
		t.Fatalf("status detect root A: %v", err)
	}
	if len(matchedA) != 1 || matchedA[0] != syncRootRegistryPath(sid, "Agio") {
		t.Fatalf("status detect root A = %v, want [%s]", matchedA, syncRootRegistryPath(sid, "Agio"))
	}
	matchedB, err := syncRootKeysForRoot(rootB, sid)
	if err != nil {
		t.Fatalf("status detect root B: %v", err)
	}
	if len(matchedB) != 1 || matchedB[0] != syncRootRegistryPath(sid, "company2") {
		t.Fatalf("status detect root B = %v, want [%s]", matchedB, syncRootRegistryPath(sid, "company2"))
	}
	// Windows-семантика пути: регистр не важен.
	matchedCase, err := syncRootKeysForRoot(strings.ToLower(rootA), sid)
	if err != nil {
		t.Fatalf("status detect root A (lowercase): %v", err)
	}
	if len(matchedCase) != 1 {
		t.Fatalf("case-insensitive detect = %v, want exactly one key", matchedCase)
	}
	// Незарегистрированный корень — пусто.
	matchedNone, err := syncRootKeysForRoot(cloudDriveTestRoot("nowhere"), sid)
	if err != nil {
		t.Fatalf("status detect unregistered root: %v", err)
	}
	if len(matchedNone) != 0 {
		t.Fatalf("unregistered root matched %v, want none", matchedNone)
	}
	// (б) повторно: unregister A по пути не задевает ключ B.
	if err := deleteSyncRootRegistry(strings.ToLower(rootA), sid); err != nil {
		t.Fatalf("unregister root A (lowercase): %v", err)
	}
	requireSyncRootPath(t, matchedB[0], sid, rootB)
}

// (д) задача 9.6: санитизация accountId — допустимы [A-Za-z0-9._-], до 64
// символов; мусор (пробелы, `!`, `\`, не-ASCII, пустой, длинный) — ошибка.
func TestCloudDriveAccountIDSanitization(t *testing.T) {
	valid := []string{"Agio", "a", "Co.1_x-2", "0-9A-Za-z._-", strings.Repeat("a", 64)}
	for _, id := range valid {
		if err := validateCloudDriveAccountID(id); err != nil {
			t.Errorf("account id %q must be accepted, got %v", id, err)
		}
	}
	invalid := []string{"", "a b", "a!b", `a\b`, "a/b", "a:b", "acc#ent", "пароль", strings.Repeat("a", 65)}
	for _, id := range invalid {
		if err := validateCloudDriveAccountID(id); err == nil {
			t.Errorf("account id %q must be rejected", id)
		}
	}
}

// Флаги задачи 9.6 объявлены на родителе clouddrive: --account-id с дефолтом
// Agio (прежнее поведение полностью сохраняется) и --icon-resource.
func TestCloudDriveAccountFlagsPresent(t *testing.T) {
	cmd := cmdCloudDrive()
	var accountID, iconResource *cli.StringFlag
	for _, f := range cmd.Flags {
		if sf, ok := f.(*cli.StringFlag); ok {
			switch sf.Name {
			case "account-id":
				accountID = sf
			case "icon-resource":
				iconResource = sf
			}
		}
	}
	if accountID == nil {
		t.Fatal("clouddrive is missing the --account-id flag")
	}
	if accountID.Value != cloudDriveAccountID {
		t.Fatalf("--account-id default = %q, want %q (legacy behavior)", accountID.Value, cloudDriveAccountID)
	}
	if iconResource == nil {
		t.Fatal("clouddrive is missing the --icon-resource flag")
	}
	if iconResource.Value != "" {
		t.Fatalf("--icon-resource default = %q, want empty (computed at register time as <exe>,0)", iconResource.Value)
	}
}
