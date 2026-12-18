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

package cfprovider

import (
	"os"
	"path/filepath"
	"testing"
)

func writeStateFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func stateFileExists(t *testing.T, dir, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, name))
	if err == nil {
		return true
	}
	if os.IsNotExist(err) {
		return false
	}
	t.Fatalf("stat %s: %v", name, err)
	return false
}

func readMarker(t *testing.T, stateDir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stateDir, viewMarkerName))
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	return string(b)
}

// Первый запуск: состояния нет — маркер фиксируется без сброса.
func TestResetStateView_FreshDir(t *testing.T) {
	dir := t.TempDir()
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if reset {
		t.Error("fresh dir must not report a reset")
	}
	if got := readMarker(t, dir); got != "companies/acme" {
		t.Errorf("marker = %q, want %q", got, "companies/acme")
	}
}

// Первый запуск на несуществующем вложенном пути (первая установка:
// state-dir ещё не создан ни NewIndex, ни NewJournal — они позже).
func TestResetStateView_CreatesMissingStateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "AgioDrive", "vol1")
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if reset {
		t.Error("fresh dir must not report a reset")
	}
	if got := readMarker(t, dir); got != "companies/acme" {
		t.Errorf("marker = %q, want %q", got, "companies/acme")
	}
}

// Видение не менялось: журналы сохраняются.
func TestResetStateView_SameViewKeepsState(t *testing.T) {
	dir := t.TempDir()
	writeStateFile(t, dir, viewMarkerName, "companies/acme")
	writeStateFile(t, dir, indexJournalName, "idx-bytes")
	writeStateFile(t, dir, opsJournalName, "ops-bytes")
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if reset {
		t.Error("same view must not report a reset")
	}
	if !stateFileExists(t, dir, indexJournalName) || !stateFileExists(t, dir, opsJournalName) {
		t.Error("journals must survive an unchanged view")
	}
}

// Смена видения: журналы прежнего видения сбрасываются, маркер обновляется.
func TestResetStateView_ViewChangedWipesState(t *testing.T) {
	dir := t.TempDir()
	writeStateFile(t, dir, viewMarkerName, "")
	writeStateFile(t, dir, indexJournalName, "idx-bytes")
	writeStateFile(t, dir, opsJournalName, "ops-bytes")
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if !reset {
		t.Error("view change must report a reset")
	}
	if stateFileExists(t, dir, indexJournalName) || stateFileExists(t, dir, opsJournalName) {
		t.Error("journals of the previous view must be removed")
	}
	if got := readMarker(t, dir); got != "companies/acme" {
		t.Errorf("marker = %q, want %q", got, "companies/acme")
	}
}

// Живой кейс 28.11: state до маркера (апгрейд whole-volume → subdir) —
// состояние сбрасывается.
func TestResetStateView_LegacyStateWithoutMarker(t *testing.T) {
	dir := t.TempDir()
	writeStateFile(t, dir, indexJournalName, "idx-bytes")
	writeStateFile(t, dir, opsJournalName, "ops-bytes")
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if !reset {
		t.Error("legacy state without a marker must be reset")
	}
	if stateFileExists(t, dir, indexJournalName) || stateFileExists(t, dir, opsJournalName) {
		t.Error("legacy journals must be removed")
	}
	if got := readMarker(t, dir); got != "companies/acme" {
		t.Errorf("marker = %q, want %q", got, "companies/acme")
	}
}

// Смена видения: broken.journal удаляется вместе с журналами индекса и ops;
// то же видение — метки сохраняются.
func TestResetStateView_WipesBrokenJournal(t *testing.T) {
	dir := t.TempDir()
	writeStateFile(t, dir, viewMarkerName, "")
	writeStateFile(t, dir, indexJournalName, "idx-bytes")
	writeStateFile(t, dir, opsJournalName, "ops-bytes")
	writeStateFile(t, dir, BrokenJournalName, "broken-bytes")
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if !reset {
		t.Error("view change must report a reset")
	}
	if stateFileExists(t, dir, indexJournalName) || stateFileExists(t, dir, opsJournalName) || stateFileExists(t, dir, BrokenJournalName) {
		t.Error("journals of the previous view (including broken.journal) must be removed")
	}
	if got := readMarker(t, dir); got != "companies/acme" {
		t.Errorf("marker = %q, want %q", got, "companies/acme")
	}

	// то же видение: broken.journal сохраняется
	writeStateFile(t, dir, BrokenJournalName, "broken-bytes")
	reset, err = ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if reset {
		t.Error("same view must not report a reset")
	}
	if !stateFileExists(t, dir, BrokenJournalName) {
		t.Error("broken.journal must survive an unchanged view")
	}
}

// Смена видения: needsresize.journal удаляется вместе с журналами индекса,
// ops и broken (design.md fix-cfapi-replay-idempotency, стык с
// ResetStateIfViewChanged: пути в реестре размеров видозависимы);
// то же видение — файл сохраняется.
func TestResetStateView_WipesNeedsResizeJournal(t *testing.T) {
	dir := t.TempDir()
	writeStateFile(t, dir, viewMarkerName, "")
	writeStateFile(t, dir, indexJournalName, "idx-bytes")
	writeStateFile(t, dir, opsJournalName, "ops-bytes")
	writeStateFile(t, dir, BrokenJournalName, "broken-bytes")
	writeStateFile(t, dir, needsResizeJournalName, "needsresize-bytes")
	reset, err := ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if !reset {
		t.Error("view change must report a reset")
	}
	if stateFileExists(t, dir, indexJournalName) || stateFileExists(t, dir, opsJournalName) ||
		stateFileExists(t, dir, BrokenJournalName) || stateFileExists(t, dir, needsResizeJournalName) {
		t.Error("journals of the previous view (including needsresize.journal) must be removed")
	}
	if got := readMarker(t, dir); got != "companies/acme" {
		t.Errorf("marker = %q, want %q", got, "companies/acme")
	}

	// то же видение: needsresize.journal сохраняется
	writeStateFile(t, dir, needsResizeJournalName, "needsresize-bytes")
	reset, err = ResetStateIfViewChanged(dir, "companies/acme")
	if err != nil {
		t.Fatalf("reset: %v", err)
	}
	if reset {
		t.Error("same view must not report a reset")
	}
	if !stateFileExists(t, dir, needsResizeJournalName) {
		t.Error("needsresize.journal must survive an unchanged view")
	}
}
