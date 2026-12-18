// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package autotracing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/procfs"
)

func TestNewCPUSysBindsConfig(t *testing.T) {
	originalConfig := configSnapshot()
	t.Cleanup(func() {
		Set(originalConfig)
	})

	testConfig := &Config{}
	testConfig.CPUSys.Interval = 12
	testConfig.CPUSys.IntervalTracing = 300
	testConfig.CPUSys.RunTracingToolTimeout = 7
	testConfig.CPUIdle.UserThreshold = 99
	testConfig.CPUIdle.DeltaUserThreshold = 98
	testConfig.CPUIdle.UsageThreshold = 97
	testConfig.CPUIdle.DeltaUsageThreshold = 96
	testConfig.CPUSys.UserThreshold = 75
	testConfig.CPUSys.DeltaUserThreshold = 45
	testConfig.CPUSys.UsageThreshold = 90
	testConfig.CPUSys.DeltaUsageThreshold = 55
	testConfig.CPUSys.SysThreshold = 50
	testConfig.CPUSys.DeltaSysThreshold = 15
	Set(testConfig)

	attr, err := newCPUSys()
	if err != nil {
		t.Fatalf("newCPUSys() error = %v", err)
	}
	tracer, ok := attr.TracingData.(*cpuSysTracing)
	if !ok {
		t.Fatalf("TracingData type = %T, want *cpuSysTracing", attr.TracingData)
	}
	if tracer.interval != 12*time.Second {
		t.Errorf("interval = %s, want 12s", tracer.interval)
	}
	if tracer.minTraceInterval != 300*time.Second {
		t.Errorf("minTraceInterval = %s, want 5m0s", tracer.minTraceInterval)
	}
	if tracer.traceDuration != 7*time.Second {
		t.Errorf("traceDuration = %s, want 7s", tracer.traceDuration)
	}
	if tracer.threshold != (cpuSysThreshold{usage: 50, delta: 15}) {
		t.Errorf("threshold = %+v, want usage=50 delta=15", tracer.threshold)
	}
	if tracer.userThreshold != (cpuSysThreshold{usage: 75, delta: 45}) || tracer.totalThreshold != (cpuSysThreshold{usage: 90, delta: 55}) {
		t.Fatalf("host thresholds must use CPUSys independently of CPUIdle: user=%+v total=%+v", tracer.userThreshold, tracer.totalThreshold)
	}
}

func TestReadHostCPUTimes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name      string
		input     string
		expected  cpuUsage
		wantError string
	}{
		{
			name:     "aggregate counters and guest time",
			input:    "cpu 100 10 30 860 5 2 3 1 50 4\ncpu0 10 1 3 86\n",
			expected: cpuUsage{system: 30, total: 1011, user: 110, busy: 145},
		},
		{
			name:     "minimum counters",
			input:    "cpu 1 2 3 4\n",
			expected: cpuUsage{system: 3, total: 10, user: 3, busy: 6},
		},
		{
			name:     "unrelated counters can be ignored",
			input:    "cpu 1 2 3 4\nintr invalid\ncpu0 invalid\n",
			expected: cpuUsage{system: 3, total: 10, user: 3, busy: 6},
		},
		{name: "missing aggregate", input: "cpu0 1 2 3 4\n", wantError: "aggregate CPU counters are missing"},
		{name: "missing idle", input: "cpu 1 2 3\n", wantError: "require user, nice, system and idle"},
		{name: "invalid counter", input: "cpu 1 2 invalid 4\n", wantError: "parse aggregate CPU system counter"},
		{name: "negative counter", input: "cpu 1 2 3 -4\n", wantError: "parse aggregate CPU idle counter"},
		{name: "zero counters", input: "cpu 0 0 0 0\n", wantError: "aggregate CPU counters are empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			statPath := filepath.Join(t.TempDir(), "stat")
			if err := os.WriteFile(statPath, []byte(test.input), 0o600); err != nil {
				t.Fatal(err)
			}
			actual, err := readHostCPUTimes(statPath)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("readHostCPUTimes() error = %v, want containing %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if actual != test.expected {
				t.Fatalf("readHostCPUTimes() = %+v, want %+v", actual, test.expected)
			}
		})
	}
}

func TestReadCPUUsageUsesProcfsPrefix(t *testing.T) {
	originalPrefix := filepath.Dir(procfs.DefaultPath())
	t.Cleanup(func() {
		procfs.RootPrefix(originalPrefix)
	})

	root := t.TempDir()
	procfs.RootPrefix(root)
	procDir := filepath.Join(root, "proc")
	if err := os.MkdirAll(procDir, 0o755); err != nil {
		t.Fatalf("os.MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(procDir, "stat"),
		[]byte("cpu 100 10 30 860\n"),
		0o600,
	); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	actual, err := readHostCPUTimes(procfs.Path("stat"))
	if err != nil {
		t.Fatalf("readHostCPUTimes() error = %v", err)
	}
	expected := cpuUsage{
		system: 30,
		total:  1000,
		user:   110,
		busy:   140,
	}
	if actual != expected {
		t.Fatalf("readHostCPUTimes() = %+v, want %+v", actual, expected)
	}
}

func TestCPUSysStateUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		samples          []cpuUsage
		expectedValid    []bool
		expectedPercent  int64
		expectedDelta    int64
		hasSystemPercent bool
	}{
		{
			name: "consecutive samples",
			samples: []cpuUsage{
				{system: 20, total: 100},
				{system: 40, total: 200},
				{system: 70, total: 300},
			},
			expectedValid:    []bool{false, true, true},
			expectedPercent:  30,
			expectedDelta:    10,
			hasSystemPercent: true,
		},
		{
			name: "unchanged counters",
			samples: []cpuUsage{
				{system: 20, total: 100},
				{system: 20, total: 100},
			},
			expectedValid: []bool{false, false},
		},
		{
			name: "counter reset",
			samples: []cpuUsage{
				{system: 100, total: 1000},
				{system: 120, total: 1100},
				{system: 10, total: 100},
				{system: 30, total: 200},
			},
			expectedValid:    []bool{false, true, false, true},
			expectedPercent:  20,
			hasSystemPercent: true,
		},
		{
			name: "system delta exceeds total delta",
			samples: []cpuUsage{
				{system: 10, total: 100},
				{system: 20, total: 200},
				{system: 100, total: 250},
			},
			expectedValid: []bool{false, true, false},
		},
		{
			name: "system advances without total",
			samples: []cpuUsage{
				{system: 10, total: 100},
				{system: 20, total: 200},
				{system: 30, total: 200},
			},
			expectedValid: []bool{false, true, false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state := &cpuSysState{}
			for i, sample := range tt.samples {
				if actual := state.update(sample); actual != tt.expectedValid[i] {
					t.Fatalf(
						"update(sample %d) = %t, want %t",
						i,
						actual,
						tt.expectedValid[i],
					)
				}
			}
			if state.systemPercent != tt.expectedPercent {
				t.Errorf(
					"systemPercent = %d, want %d",
					state.systemPercent,
					tt.expectedPercent,
				)
			}
			if state.systemPercentDelta != tt.expectedDelta {
				t.Errorf(
					"systemPercentDelta = %d, want %d",
					state.systemPercentDelta,
					tt.expectedDelta,
				)
			}
			if state.hasSystemPercent != tt.hasSystemPercent {
				t.Errorf(
					"hasSystemPercent = %t, want %t",
					state.hasSystemPercent,
					tt.hasSystemPercent,
				)
			}
		})
	}
}

func TestCPUSysTracingShouldTrace(t *testing.T) {
	t.Parallel()

	sampledAt := time.Unix(1000, 0)
	tests := []struct {
		name          string
		systemPercent int64
		systemDelta   int64
		lastTraceAt   time.Time
		expected      bool
	}{
		{name: "both exceed thresholds", systemPercent: 52, systemDelta: 25, expected: true},
		{name: "only usage exceeds", systemPercent: 52, systemDelta: 10},
		{name: "only delta exceeds", systemPercent: 40, systemDelta: 25},
		{name: "values equal thresholds", systemPercent: 45, systemDelta: 20},
		{
			name:          "cooldown active",
			systemPercent: 52,
			systemDelta:   25,
			lastTraceAt:   sampledAt.Add(-299 * time.Second),
		},
		{
			name:          "cooldown elapsed",
			systemPercent: 52,
			systemDelta:   25,
			lastTraceAt:   sampledAt.Add(-300 * time.Second),
			expected:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state := cpuSysState{
				systemPercent:      tt.systemPercent,
				systemPercentDelta: tt.systemDelta,
			}
			tracer := cpuSysTracing{
				minTraceInterval: 300 * time.Second,
				threshold:        cpuSysThreshold{usage: 45, delta: 20},
				lastTraceAt:      tt.lastTraceAt,
			}
			if actual := tracer.shouldTrace(&state, sampledAt); actual != tt.expected {
				t.Fatalf("shouldTrace() = %t, want %t", actual, tt.expected)
			}
		})
	}
}

func TestCPUSysTracingDataJSON(t *testing.T) {
	t.Parallel()

	encoded, err := json.Marshal(cpuSysTracingData{
		SystemPercent:               52,
		SystemPercentThreshold:      45,
		SystemPercentDelta:          25,
		SystemPercentDeltaThreshold: 20,
		ProfileTool:                 cpuToolPerf,
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var actual map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &actual); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	expected := map[string]string{
		"system_percent":                 "52",
		"system_percent_threshold":       "45",
		"system_percent_delta":           "25",
		"system_percent_delta_threshold": "20",
		"flamedata":                      "null",
		"profile_tool":                   `"perf"`,
	}
	if len(actual) != len(expected) {
		t.Fatalf("JSON fields = %v, want %v", actual, expected)
	}
	for field, expectedValue := range expected {
		if actualValue, ok := actual[field]; !ok || string(actualValue) != expectedValue {
			t.Errorf("JSON field %q = %s, want %s", field, actualValue, expectedValue)
		}
	}
}

func BenchmarkReadHostCPUTimes(b *testing.B) {
	statPath := filepath.Join(b.TempDir(), "stat")
	if err := os.WriteFile(statPath, []byte("cpu 100 10 30 860 5 2 3 1 50 4\n"), 0o600); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := readHostCPUTimes(statPath); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCPUAdditionalTriggersIndependently(t *testing.T) {
	for _, kind := range []string{"user", "total"} {
		for _, tc := range []struct {
			name                          string
			usage, delta                  int64
			zeroThreshold, cooldown, want bool
		}{
			{
				name:  "exceeds",
				usage: 51,
				delta: 21,
				want:  true,
			},
			{
				name:  "usage boundary",
				usage: 50,
				delta: 21,
			},
			{
				name:  "delta boundary",
				usage: 51,
				delta: 20,
			},
			{
				name:          "zero threshold",
				usage:         51,
				delta:         21,
				zeroThreshold: true,
				want:          true,
			},
			{
				name:          "zero threshold boundary",
				usage:         0,
				delta:         21,
				zeroThreshold: true,
			},
			{
				name:     "cooldown",
				usage:    51,
				delta:    21,
				cooldown: true,
			},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				now := time.Unix(1000, 0)
				c := cpuSysTracing{
					threshold: cpuSysThreshold{
						usage: 100,
						delta: 100,
					},
					minTraceInterval: time.Minute,
				}
				state := cpuSysState{}
				threshold := cpuSysThreshold{
					usage: 50,
					delta: 20,
				}
				if tc.zeroThreshold {
					threshold.usage = 0
				}
				if kind == "user" {
					c.userThreshold = threshold
					state.userPercent = tc.usage
					state.userPercentDelta = tc.delta
				} else {
					c.totalThreshold = threshold
					state.totalPercent = tc.usage
					state.totalPercentDelta = tc.delta
				}
				if tc.cooldown {
					c.lastTraceAt = now.Add(-time.Second)
				}
				if got := c.shouldTrace(&state, now); got != tc.want {
					t.Fatalf("trigger=%v want=%v", got, tc.want)
				}
			})
		}
	}
}

func TestCPUSysAdditionalThresholdValidation(t *testing.T) {
	for _, value := range []int64{-1, 101} {
		for _, field := range []string{"UserThreshold", "DeltaUserThreshold", "UsageThreshold", "DeltaUsageThreshold"} {
			cfg := &Config{}
			switch field {
			case "UserThreshold":
				cfg.CPUSys.UserThreshold = value
			case "DeltaUserThreshold":
				cfg.CPUSys.DeltaUserThreshold = value
			case "UsageThreshold":
				cfg.CPUSys.UsageThreshold = value
			case "DeltaUsageThreshold":
				cfg.CPUSys.DeltaUsageThreshold = value
			}
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "CPUSys."+field) {
				t.Fatalf("%s=%d: want scoped CPUSys error, got %v", field, value, err)
			}
		}
	}

	t.Run("constructor checks timing before additional thresholds", func(t *testing.T) {
		cfg := CPUSysConfig{
			UserThreshold:         101,
			IntervalTracing:       1800,
			RunTracingToolTimeout: 10,
		}

		err := cfg.validateTimingAndThresholds()
		if err == nil || !strings.Contains(err.Error(), "validate cpu system config: sampling interval") {
			t.Fatalf("validateTimingAndThresholds() error = %v, want scoped sampling interval error", err)
		}
		cfg.Interval = 10
		err = cfg.validateTimingAndThresholds()
		if err == nil || !strings.Contains(err.Error(), "CPUSys.UserThreshold") {
			t.Fatalf("validateTimingAndThresholds() error = %v, want scoped user threshold error", err)
		}
	})
}
