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
	"flag"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/juicedata/juicefs/pkg/version"
)

// newMetricsLabelsTestContext builds a real cli.Context carrying only the
// --custom-labels flag metricsCommonLabels reads (same pattern as the
// meta-proxy outbox tests), so c.IsSet reflects the parsed arguments.
func newMetricsLabelsTestContext(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	set := flag.NewFlagSet("metrics-labels", flag.ContinueOnError)
	for _, f := range []cli.Flag{&cli.StringFlag{Name: "custom-labels"}} {
		if err := f.Apply(set); err != nil {
			t.Fatalf("apply flag: %s", err)
		}
	}
	if err := set.Parse(args); err != nil {
		t.Fatalf("parse args %v: %s", args, err)
	}
	return cli.NewContext(nil, set, nil)
}

// metricsLabelsLogCapture records the messages logged while the test runs;
// the hook is removed at cleanup (mirrors the pkg/meta captureLogger).
type metricsLabelsLogCapture struct {
	mu       sync.Mutex
	messages []string
}

func (c *metricsLabelsLogCapture) Levels() []logrus.Level {
	return logrus.AllLevels
}

func (c *metricsLabelsLogCapture) Fire(e *logrus.Entry) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, e.Message)
	return nil
}

func (c *metricsLabelsLogCapture) contains(prefix string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.messages {
		if strings.Contains(m, prefix) {
			return true
		}
	}
	return false
}

// TestMetricsCommonLabels (fix-events-bridge-reader-live-tail, task 1.2/D4):
// the helper extracted from wrapRegister returns exactly the label set
// wrapRegister has always attached — mp/vol_name/juicefs_version/instance,
// then --custom-labels on top, with a warning for a reserved-name override.
// No network, no registry: the returned map is compared to the expectation.
// The invalid --custom-labels format exits via logger.Fatalf and cannot be
// exercised in-process (same limitation as the other Fatalf guards).
func TestMetricsCommonLabels(t *testing.T) {
	hostname, err := os.Hostname()
	require.NoError(t, err, "the test machine must report a hostname")

	t.Run("base set without custom labels", func(t *testing.T) {
		c := newMetricsLabelsTestContext(t)
		got := metricsCommonLabels(c, "meta-proxy", "my-volume")
		require.Equal(t, prometheus.Labels{
			"mp":              "meta-proxy",
			"vol_name":        "my-volume",
			"juicefs_version": version.Version(),
			"instance":        hostname,
		}, got, "the base set must match the wrapRegister label set exactly")
	})

	t.Run("custom labels are added", func(t *testing.T) {
		c := newMetricsLabelsTestContext(t, "--custom-labels", "team:agio;region:eu-central")
		got := metricsCommonLabels(c, "mount", "my-volume")
		require.Equal(t, prometheus.Labels{
			"mp":              "mount",
			"vol_name":        "my-volume",
			"juicefs_version": version.Version(),
			"instance":        hostname,
			"team":            "agio",
			"region":          "eu-central",
		}, got, "custom labels must join the base set")
	})

	t.Run("reserved label overrides with a warning", func(t *testing.T) {
		cap := &metricsLabelsLogCapture{}
		prevHooks, prevLevel := logger.Hooks, logger.Level
		logger.AddHook(cap)
		logger.SetLevel(logrus.WarnLevel)
		t.Cleanup(func() {
			logger.SetLevel(prevLevel)
			logger.Hooks = prevHooks
		})

		c := newMetricsLabelsTestContext(t, "--custom-labels", "mp:other")
		got := metricsCommonLabels(c, "meta-proxy", "my-volume")

		require.Equal(t, "other", got["mp"],
			"the current wrapRegister behavior overrides a reserved label after warning")
		assert.True(t, cap.contains(`overriding reserved label: "mp"`),
			"the reserved override must be warned about, got %v", cap.messages)
	})
}
