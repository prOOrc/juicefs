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

package meta

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func resetErrnoThrottle() {
	errnoLogMu.Lock()
	defer errnoLogMu.Unlock()
	errnoLogLast = make(map[string]time.Time)
}

// newErrnoHook resets the throttle state, pins the logger to InfoLevel and
// captures its output; the previous level and hooks are restored on cleanup.
func newErrnoHook(t *testing.T) *logtest.Hook {
	t.Helper()
	resetErrnoThrottle()
	prevLevel := logger.GetLevel()
	logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { logger.SetLevel(prevLevel) })
	hooks := logger.ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() { logger.ReplaceHooks(hooks) })
	return logtest.NewLocal(&logger.Logger)
}

func boomEntries(hook *logtest.Hook) []*logrus.Entry {
	var found []*logrus.Entry
	for _, e := range hook.AllEntries() {
		if strings.Contains(e.Message, "boom") {
			found = append(found, e)
		}
	}
	return found
}

func TestErrnoThrottle(t *testing.T) {
	t.Run("SameErrorLoggedOnce", func(t *testing.T) {
		hook := newErrnoHook(t)
		for i := 0; i < 1000; i++ {
			if eno := errno(errors.New("boom")); eno != syscall.EIO {
				t.Fatalf("errno returned %v, want EIO", eno)
			}
		}
		entries := boomEntries(hook)
		if len(entries) > 1 {
			t.Fatalf("got %d log entries for 1000 identical errors: %v", len(entries), entries)
		}
		for _, e := range entries {
			if msg := e.Message; msg != "error: boom" {
				t.Fatalf("unexpected log entry: %s", msg)
			}
			if msg := e.Message; strings.Contains(msg, "goroutine") || strings.Contains(msg, "debug.Stack") {
				t.Fatalf("unexpected stack trace without debug level: %s", msg)
			}
		}
	})

	t.Run("DistinctErrorsNotMerged", func(t *testing.T) {
		hook := newErrnoHook(t)
		const texts = 50
		const repeats = 20
		for i := 0; i < texts; i++ {
			for j := 0; j < repeats; j++ {
				errno(fmt.Errorf("unique error %d", i))
			}
		}
		if got := len(hook.AllEntries()); got != texts {
			t.Fatalf("got %d log entries for %d distinct errors, want %d", got, texts, texts)
		}
	})

	t.Run("WindowExpiryLogsAgain", func(t *testing.T) {
		hook := newErrnoHook(t)
		if eno := errno(errors.New("boom")); eno != syscall.EIO {
			t.Fatalf("errno returned %v, want EIO", eno)
		}
		// backdate the last log beyond the window
		errnoLogMu.Lock()
		for k, last := range errnoLogLast {
			errnoLogLast[k] = last.Add(-2 * errnoLogWindow)
		}
		errnoLogMu.Unlock()
		if eno := errno(errors.New("boom")); eno != syscall.EIO {
			t.Fatalf("errno returned %v, want EIO", eno)
		}
		if got := len(boomEntries(hook)); got != 2 {
			t.Fatalf("got %d log entries after window expiry, want 2", got)
		}
	})

	t.Run("DebugLevelAddsStack", func(t *testing.T) {
		hook := newErrnoHook(t)
		logger.SetLevel(logrus.DebugLevel)
		if eno := errno(errors.New("debug boom")); eno != syscall.EIO {
			t.Fatalf("errno returned %v, want EIO", eno)
		}
		entries := boomEntries(hook)
		if len(entries) != 1 {
			t.Fatalf("got %d log entries for a single error, want 1", len(entries))
		}
		if msg := entries[0].Message; !strings.Contains(msg, "goroutine") {
			t.Fatalf("expected stack trace with debug level, got: %s", msg)
		}
	})

	t.Run("MapGrowthBounded", func(t *testing.T) {
		resetErrnoThrottle()
		for i := 0; i < errnoLogMaxEntries+100; i++ {
			shouldLogUnexpectedErr(fmt.Sprintf("stale %d", i))
		}
		// backdate all entries so the next insert evicts them
		errnoLogMu.Lock()
		for k, last := range errnoLogLast {
			errnoLogLast[k] = last.Add(-2 * errnoLogWindow)
		}
		size := len(errnoLogLast)
		errnoLogMu.Unlock()
		if size <= errnoLogMaxEntries {
			t.Fatalf("throttle map has %d entries, want more than %d before cleanup", size, errnoLogMaxEntries)
		}
		if !shouldLogUnexpectedErr("fresh") {
			t.Fatal("fresh error text must be logged")
		}
		errnoLogMu.Lock()
		size = len(errnoLogLast)
		errnoLogMu.Unlock()
		if size != 1 {
			t.Fatalf("throttle map has %d entries after cleanup, want 1", size)
		}
	})
}
