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
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	internalconfig "github.com/ccfos/huatuo/internal/config"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/types"
)

func validIRQTracingConfig() IRQTracingConfig {
	return IRQTracingConfig{
		SampleInterval:            2,
		RunTracingToolTimeout:     3,
		IntervalTracing:           300,
		MaxEventsPerSecond:        1000,
		CPUsThreshold:             3,
		PercentDeltaThreshold:     20,
		RelativeIncreaseThreshold: 30,
		SampleThreshold:           10,
		PercentThreshold:          80,
	}
}

func TestIRQTracingConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*IRQTracingConfig)
		wantErr string
	}{
		{name: "valid"},
		{
			name:    "invalid line mode",
			mutate:  func(c *IRQTracingConfig) { c.KernelLineMode = 3 },
			wantErr: "KernelLineMode",
		},
		{name: "maximum rate limit", mutate: func(c *IRQTracingConfig) { c.MaxEventsPerSecond = maxIRQTracingEventsPerSecond }},
		{name: "zero sampling interval", mutate: func(c *IRQTracingConfig) { c.SampleInterval = 0 }, wantErr: "SampleInterval"},
		{name: "sampling interval overflow", mutate: func(c *IRQTracingConfig) { c.SampleInterval = maxTimerDurationSeconds + 1 }, wantErr: "SampleInterval"},
		{name: "zero trace interval", mutate: func(c *IRQTracingConfig) { c.IntervalTracing = 0 }, wantErr: "minimum trace interval"},
		{name: "trace interval overflow", mutate: func(c *IRQTracingConfig) { c.IntervalTracing = maxTimerDurationSeconds + 1 }, wantErr: "minimum trace interval"},
		{name: "zero trace duration", mutate: func(c *IRQTracingConfig) { c.RunTracingToolTimeout = 0 }, wantErr: "profile duration"},
		{name: "trace duration overflow", mutate: func(c *IRQTracingConfig) { c.RunTracingToolTimeout = maxProfileDurationSeconds + 1 }, wantErr: "profile duration"},
		{name: "zero rate limit", mutate: func(c *IRQTracingConfig) { c.MaxEventsPerSecond = 0 }, wantErr: "max events per second"},
		{name: "rate limit of one", mutate: func(c *IRQTracingConfig) { c.MaxEventsPerSecond = 1 }, wantErr: "max events per second"},
		{name: "rate limit overflow", mutate: func(c *IRQTracingConfig) { c.MaxEventsPerSecond = maxIRQTracingEventsPerSecond + 1 }, wantErr: "max events per second"},
		{name: "zero minimum CPUs", mutate: func(c *IRQTracingConfig) { c.CPUsThreshold = 0 }, wantErr: "CPUsThreshold"},
		{name: "negative usage delta", mutate: func(c *IRQTracingConfig) { c.PercentDeltaThreshold = -1 }, wantErr: "PercentDeltaThreshold"},
		{name: "usage delta over 100", mutate: func(c *IRQTracingConfig) { c.PercentDeltaThreshold = 101 }, wantErr: "PercentDeltaThreshold"},
		{name: "negative relative increase", mutate: func(c *IRQTracingConfig) { c.RelativeIncreaseThreshold = -1 }, wantErr: "relative increase threshold"},
		{name: "zero consecutive samples", mutate: func(c *IRQTracingConfig) { c.SampleThreshold = 0 }, wantErr: "SampleThreshold"},
		{name: "negative usage threshold", mutate: func(c *IRQTracingConfig) { c.PercentThreshold = -1 }, wantErr: "PercentThreshold"},
		{name: "usage threshold over 100", mutate: func(c *IRQTracingConfig) { c.PercentThreshold = 101 }, wantErr: "PercentThreshold"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validIRQTracingConfig()
			if test.mutate != nil {
				test.mutate(&config)
			}
			err := config.validate()
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("IRQTracingConfig.validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("IRQTracingConfig.validate() error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

func writeIRQTracingTestCommand(t *testing.T, script string) string {
	t.Helper()
	originalCoreBinDir := internalconfig.CoreBinDir
	t.Cleanup(func() { internalconfig.CoreBinDir = originalCoreBinDir })
	internalconfig.CoreBinDir = t.TempDir()
	path := filepath.Join(internalconfig.CoreBinDir, types.TracerNameIRQTracing)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o600); err != nil {
		t.Fatalf("write fake irqtracing: %v", err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("make fake irqtracing executable: %v", err)
	}
	return path
}

func TestRunIRQTracingPassesArguments(t *testing.T) {
	path := writeIRQTracingTestCommand(t, `printf '%s\n' "$@" > "$0.args"
exit 2`)

	for _, mode := range []symbol.KernelLineMode{symbol.KernelLinesDisabled, symbol.KernelLinesOnly, symbol.KernelLinesWithInline} {
		value := strconv.Itoa(int(mode))
		t.Run("mode "+value, func(t *testing.T) {
			cfg := validIRQTracingConfig()
			cfg.RunTracingToolTimeout = 4
			cfg.MaxEventsPerSecond = 800
			cfg.KernelLineMode = mode
			started := timeutil.Now()
			err := runIRQTracing(t.Context(), "irq-task", started, 4, &cfg)
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
				t.Fatalf("runIRQTracing() error = %v, want exit code 2", err)
			}
			output, err := os.ReadFile(path + ".args")
			if err != nil {
				t.Fatalf("read irqtracing arguments: %v", err)
			}
			args := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
			want := []string{
				"--bpf-path", filepath.Join(internalconfig.CoreBpfDir, "irqtracing.o"),
				"--cpu-list", "4",
				"--duration", "4",
				"--max-events-per-second-per-cpu", "800",
				"--file-name-line-with-kernel", value,
				"--output-format", "stream",
				"--output-sync-mode", "sync",
				"--output-path", toolstream.DefaultSockPath,
				"--tracer-task-id", "irq-task",
				"--tracer-started-timestamp", started.FormatUTC(),
			}
			assert.Equal(t, want, args)
		})
	}
}

func TestRunIRQTracingKeepsStderrTail(t *testing.T) {
	writeIRQTracingTestCommand(t, `head -c 70000 /dev/zero | tr '\000' x
printf 'stderr-start\n' >&2
head -c 70000 /dev/zero | tr '\000' y >&2
printf 'stderr-tail\n' >&2
exit 2`)

	cfg := validIRQTracingConfig()
	err := runIRQTracing(t.Context(), "irq-task", timeutil.Now(), 4, &cfg)
	if err == nil {
		t.Fatal("runIRQTracing() error = nil")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("runIRQTracing() error = %v, want exit code 2", err)
	}
	message := err.Error()
	wantDiagnostic := strings.Repeat("y", (4<<10)-len("stderr-tail\n")) + "stderr-tail"
	if !strings.Contains(message, "output=\""+wantDiagnostic+"\"") {
		t.Fatalf("runIRQTracing() error = %v, want the final 4 KiB of stderr", err)
	}
	for _, unwanted := range []string{"stderr-start", "(truncated)"} {
		if strings.Contains(message, unwanted) {
			t.Fatalf("runIRQTracing() error contains %q", unwanted)
		}
	}
	if len(message) > (4<<10)+1024 {
		t.Fatalf("runIRQTracing() error length = %d", len(message))
	}
}

func TestIRQTracingEventFields(t *testing.T) {
	for _, test := range []struct {
		mode        string
		command     string
		cpu         int64
		minCPUs     int
		samples     [][]int64
		wantPayload string
	}{
		{
			mode:    irqTracingModeSpike,
			command: "exit 0",
			cpu:     4,
			minCPUs: 1,
			samples: [][]int64{{35}, {35}},
			wantPayload: `{
				"mode":"spike", "profile_cpu":4, "profile_status":"ready",
				"profile_should_cpus":[{"cpu":4,"previous_usage":35,"current_usage":35,"delta_usage":0}],
				"irq_percent":35, "irq_sample_interval_secs":2, "irq_percent_delta":0,
				"irq_percent_delta_threshold":0, "irq_cpus_threshold":1
			}`,
		},
		{
			mode:    irqTracingModeSustained,
			command: "exit 2",
			cpu:     5,
			minCPUs: 2,
			samples: [][]int64{{80}, {90}, {95}},
			wantPayload: `{
				"mode":"sustained", "profile_cpu":5, "profile_status":"failed",
				"profile_should_cpus":[{"cpu":5,"previous_usage":80,"current_usage":95,"delta_usage":15}],
				"irq_percent":95, "irq_sample_interval_secs":2,
				"irq_percent_threshold":80, "irq_sample_threshold":3
			}`,
		},
	} {
		t.Run(test.mode, func(t *testing.T) {
			writeIRQTracingTestCommand(t, test.command)
			events := subscribeAutotracingEvents(t)
			config := validIRQTracingConfig()
			config.CPUsThreshold = test.minCPUs
			config.PercentDeltaThreshold = 0
			config.RelativeIncreaseThreshold = 0
			config.SampleThreshold = 3
			var tracer irqTracing
			if err := tracer.applyConfig(&config); err != nil {
				t.Fatal(err)
			}
			match, ok := observeIRQPercentages(&tracer.detector, &tracer.config, []int64{test.cpu}, test.samples...)
			if !ok {
				t.Fatalf("expected mode %q", test.mode)
			}
			if err := tracer.buildTracingAndSave(t.Context(), match, time.Now()); err != nil {
				t.Fatal(err)
			}
			event := readAutotracingEvent(t, events)
			next := validIRQTracingConfig()
			if err := tracer.applyConfig(&next); err != nil {
				t.Fatal(err)
			}
			assert.Equal(t, types.TracerNameIRQTracing, event.TracerName)
			assert.Equal(t, types.TracerRunTypeAutotracing, event.TracerRunType)
			assert.NotEmpty(t, event.TracerID)
			data, err := json.Marshal(event.TracerData)
			if err != nil {
				t.Fatal(err)
			}
			assert.JSONEq(t, test.wantPayload, string(data))
		})
	}
}

func observeIRQPercentages(
	detector *irqTracingDetector,
	config *IRQTracingConfig,
	cpus []int64,
	samples ...[]int64,
) (irqTracingMatch, bool) {
	counters := make(map[int64]procfs.CPUStat, len(cpus))
	for i, cpu := range cpus {
		if samples[0][i] >= 0 {
			counters[cpu] = procfs.CPUStat{Idle: 10}
		}
	}
	sampledAt := time.Unix(0, 0)
	detector.Observe(counters, sampledAt, time.Time{}, config)

	var match irqTracingMatch
	var ok bool
	for _, percents := range samples {
		sampledAt = sampledAt.Add(time.Second)
		for i, cpu := range cpus {
			percent := percents[i]
			if percent < 0 {
				delete(counters, cpu)
				continue
			}
			stat := counters[cpu]
			stat.IRQ += float64(percent) / 100
			stat.Idle += float64(100-percent) / 100
			counters[cpu] = stat
		}
		match, ok = detector.Observe(counters, sampledAt, time.Time{}, config)
	}
	return match, ok
}

func TestIRQSpike(t *testing.T) {
	for _, test := range []struct {
		name    string
		samples [][]int64
		want    []CPUIrqUsageStatus
	}{
		{
			name:    "equal spikes on sparse CPUs keep ID order",
			samples: [][]int64{{10, 10, 10}, {30, 30, 10}},
			want: []CPUIrqUsageStatus{
				{CPU: 2, PreviousPercent: 10, CurrentPercent: 30, DeltaPercent: 20},
				{CPU: 9, PreviousPercent: 10, CurrentPercent: 30, DeltaPercent: 20},
			},
		},
		{name: "too few CPUs", samples: [][]int64{{10, 10, 10}, {30, 10, 10}}},
		{name: "absolute increase too small", samples: [][]int64{{10, 10, 10}, {15, 15, 10}}},
		{name: "relative increase too small", samples: [][]int64{{60, 60, 60}, {75, 75, 60}}},
		{
			name:    "zero baseline can spike",
			samples: [][]int64{{0, 0, 0}, {20, 20, 0}},
			want: []CPUIrqUsageStatus{
				{CPU: 2, PreviousPercent: 0, CurrentPercent: 20, DeltaPercent: 20},
				{CPU: 9, PreviousPercent: 0, CurrentPercent: 20, DeltaPercent: 20},
			},
		},
		{name: "returning CPU requires a baseline", samples: [][]int64{{10, -1, 10}, {30, 90, 10}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := IRQTracingConfig{
				CPUsThreshold:             2,
				PercentDeltaThreshold:     10,
				RelativeIncreaseThreshold: 50,
				SampleThreshold:           10,
				PercentThreshold:          80,
			}
			var detector irqTracingDetector
			match, ok := observeIRQPercentages(&detector, &config, []int64{9, 2, 17}, test.samples...)
			if test.want == nil {
				assert.False(t, ok)
				return
			}
			if !ok {
				t.Fatal("expected spike")
			}
			assert.Equal(t, irqTracingModeSpike, match.mode)
			assert.Equal(t, test.want[0], match.selected)
			assert.Equal(t, test.want, match.candidates)
		})
	}
}

func TestIRQSustained(t *testing.T) {
	for _, test := range []struct {
		name      string
		samples   [][]int64
		intervals int64
		want      []CPUIrqUsageStatus
	}{
		{name: "too few samples", intervals: 3, samples: [][]int64{{90, 90}, {90, 90}}},
		{name: "below threshold", intervals: 3, samples: [][]int64{{70, 70}, {70, 70}, {70, 70}}},
		{name: "low sample breaks continuity", intervals: 3, samples: [][]int64{{90, 90}, {50, 50}, {95, 95}}},
		{name: "low sample resets a full window", intervals: 2, samples: [][]int64{{90, 0}, {95, 0}, {70, 0}, {90, 0}}},
		{name: "offline CPU loses history", intervals: 3, samples: [][]int64{{90, 0}, {-1, 0}, {90, 0}, {90, 0}}},
		{
			name:      "CPU replacement with the same online count loses history",
			intervals: 2,
			samples:   [][]int64{{90, -1}, {90, -1}, {-1, 90}, {90, -1}, {90, -1}},
		},
		{
			name:      "uses first of the latest N samples and selects highest utilization",
			intervals: 3,
			samples:   [][]int64{{80, 81}, {86, 83}, {89, 85}, {99, 90}},
			want: []CPUIrqUsageStatus{
				{CPU: 2, PreviousPercent: 83, CurrentPercent: 90, DeltaPercent: 7},
				{CPU: 9, PreviousPercent: 86, CurrentPercent: 99, DeltaPercent: 13},
			},
		},
		{
			name:      "one sample qualifies on the first usable interval",
			intervals: 1,
			samples:   [][]int64{{90, 10}},
			want:      []CPUIrqUsageStatus{{CPU: 9, PreviousPercent: 90, CurrentPercent: 90}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := IRQTracingConfig{
				CPUsThreshold:             3,
				PercentDeltaThreshold:     20,
				RelativeIncreaseThreshold: 30,
				SampleThreshold:           test.intervals,
				PercentThreshold:          80,
			}
			var detector irqTracingDetector
			match, ok := observeIRQPercentages(&detector, &config, []int64{9, 2}, test.samples...)
			if test.want == nil {
				assert.False(t, ok)
				return
			}
			if !ok {
				t.Fatal("expected sustained IRQ usage")
			}
			assert.Equal(t, irqTracingModeSustained, match.mode)
			assert.Equal(t, 9, match.selected.CPU)
			assert.Equal(t, test.want, match.candidates)
		})
	}
}

func TestIRQRulePrecedence(t *testing.T) {
	config := IRQTracingConfig{
		CPUsThreshold:             2,
		PercentDeltaThreshold:     10,
		RelativeIncreaseThreshold: 15,
		SampleThreshold:           3,
		PercentThreshold:          80,
	}
	for _, test := range []struct {
		name string
		last []int64
		mode string
		cpu  int
	}{
		{name: "spike is preferred", last: []int64{100, 93}, mode: irqTracingModeSpike, cpu: 9},
		{name: "sustained with only one spike", last: []int64{85, 99}, mode: irqTracingModeSustained, cpu: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var detector irqTracingDetector
			match, ok := observeIRQPercentages(&detector, &config, []int64{9, 2}, []int64{80, 80}, []int64{80, 80}, test.last)
			if !ok {
				t.Fatalf("expected mode %q", test.mode)
			}
			assert.Equal(t, test.mode, match.mode)
			assert.Equal(t, test.cpu, match.selected.CPU)
		})
	}
}

func TestIRQCounterDiscontinuity(t *testing.T) {
	for _, test := range []struct {
		name   string
		sample procfs.CPUStat
	}{
		{name: "unchanged counters", sample: procfs.CPUStat{Idle: 9.0, IRQ: 0.5, SoftIRQ: 0.5}},
		{name: "total counter rollback", sample: procfs.CPUStat{Idle: 1.0, IRQ: 0.5, SoftIRQ: 0.5}},
		{name: "IRQ counter rollback", sample: procfs.CPUStat{Idle: 9.7, IRQ: 0.4, SoftIRQ: 0.5}},
		{name: "softIRQ counter rollback", sample: procfs.CPUStat{Idle: 9.7, IRQ: 0.5, SoftIRQ: 0.4}},
		{name: "interrupt delta exceeds total", sample: procfs.CPUStat{Idle: 8.9, IRQ: 1.2, SoftIRQ: 0.5}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := IRQTracingConfig{
				CPUsThreshold:         1,
				PercentDeltaThreshold: 10,
				SampleThreshold:       2,
				PercentThreshold:      80,
			}
			var detector irqTracingDetector
			sampledAt := time.Unix(0, 0)
			_, ok := detector.Observe(map[int64]procfs.CPUStat{4: {Idle: 9.0}}, sampledAt, time.Time{}, &config)
			assert.False(t, ok)
			_, ok = detector.Observe(map[int64]procfs.CPUStat{4: {
				Idle: 9.0, IRQ: 0.5, SoftIRQ: 0.5,
			}}, sampledAt.Add(time.Second), time.Time{}, &config)
			assert.False(t, ok)
			_, ok = detector.Observe(map[int64]procfs.CPUStat{4: test.sample}, sampledAt.Add(2*time.Second), time.Time{}, &config)
			assert.False(t, ok)

			sample := test.sample
			sample.IRQ++
			_, ok = detector.Observe(map[int64]procfs.CPUStat{4: sample}, sampledAt.Add(3*time.Second), time.Time{}, &config)
			assert.False(t, ok)
			sample.IRQ++
			match, ok := detector.Observe(map[int64]procfs.CPUStat{4: sample}, sampledAt.Add(4*time.Second), time.Time{}, &config)
			if !ok {
				t.Fatal("expected sustained IRQ usage after rebuilding the baseline")
			}
			assert.Equal(t, irqTracingModeSustained, match.mode)
			assert.Equal(t, 4, match.selected.CPU)
		})
	}

	t.Run("interrupt delta sum overflows", func(t *testing.T) {
		config := validIRQTracingConfig()
		config.SampleThreshold = 2
		state := irqCPUState{
			total:       30,
			irq:         27,
			samples:     []int64{90, 90},
			next:        1,
			highSamples: 2,
		}

		const delta = uint64(1) << 63
		state.observe(30+delta, 27+delta, delta, &config)

		assert.Equal(t, uint64(30)+delta, state.total)
		assert.Equal(t, uint64(27)+delta, state.irq)
		assert.Equal(t, delta, state.softIRQ)
		assert.Empty(t, state.samples)
		assert.Zero(t, state.next)
		assert.Zero(t, state.highSamples)
	})
}

func TestIRQCooldownUpdatesSamples(t *testing.T) {
	config := IRQTracingConfig{
		CPUsThreshold:             1,
		PercentDeltaThreshold:     20,
		RelativeIncreaseThreshold: 30,
		SampleThreshold:           2,
		PercentThreshold:          80,
	}
	var detector irqTracingDetector
	start := time.Unix(1000, 0)
	nextTraceAt := start.Add(2 * time.Second)
	_, ok := detector.Observe(map[int64]procfs.CPUStat{0: {Idle: 9.0}}, start, nextTraceAt, &config)
	assert.False(t, ok)
	_, ok = detector.Observe(map[int64]procfs.CPUStat{0: {Idle: 9.1, IRQ: 0.9}}, start.Add(time.Second), nextTraceAt, &config)
	assert.False(t, ok)
	match, ok := detector.Observe(map[int64]procfs.CPUStat{0: {Idle: 9.21, IRQ: 1.79}}, nextTraceAt, nextTraceAt, &config)
	if !ok {
		t.Fatal("expected a sustained observation after cooldown")
	}
	assert.Equal(t, irqTracingModeSustained, match.mode)
	assert.Equal(t, int64(90), match.candidates[0].PreviousPercent)
	assert.Equal(t, int64(89), match.selected.CurrentPercent)
}

func TestIRQReadsProcStat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stat")
	if err := os.WriteFile(path, []byte(`intr 123
cpu2 20 0 0 0 0 10 4 0 7 8
cpu0 10 0 0 0 0 5 2 0 3 4
ctxt 999
`), 0o600); err != nil {
		t.Fatal(err)
	}
	fs, err := procfs.NewFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := fs.Stat()
	if err != nil {
		t.Fatal(err)
	}
	var detector irqTracingDetector
	config := validIRQTracingConfig()
	_, ok := detector.Observe(stat.CPU, time.Time{}, time.Time{}, &config)
	assert.False(t, ok)
	assert.Len(t, detector.cpus, 2)
	assert.Equal(t, &irqCPUState{total: 17, irq: 5, softIRQ: 2}, detector.cpus[0])
	assert.Equal(t, &irqCPUState{total: 34, irq: 10, softIRQ: 4}, detector.cpus[2])
}

func TestIRQTracingStartLoadsCurrentConfig(t *testing.T) {
	previous := configSnapshot().Clone()
	t.Cleanup(func() { Set(previous) })

	config := &Config{IRQTracing: validIRQTracingConfig()}
	config.IRQTracing.SampleInterval = 7
	config.IRQTracing.IntervalTracing = 90
	config.IRQTracing.KernelLineMode = symbol.KernelLinesWithInline
	config.IRQTracing.RunTracingToolTimeout = 4
	config.IRQTracing.MaxEventsPerSecond = 800
	config.IRQTracing.CPUsThreshold = 2
	config.IRQTracing.PercentDeltaThreshold = 15
	config.IRQTracing.RelativeIncreaseThreshold = 25
	config.IRQTracing.SampleThreshold = 6
	config.IRQTracing.PercentThreshold = 70
	Set(config)

	tracer := &irqTracing{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := tracer.Start(ctx); !errors.Is(err, types.ErrExitByCancelCtx) {
		t.Fatalf("Start() error = %v", err)
	}

	assert.Equal(t, 7*time.Second, tracer.sampleInterval)
	assert.Equal(t, 90*time.Second, tracer.intervalTracing)
	assert.Equal(t, config.IRQTracing, tracer.config)
}
