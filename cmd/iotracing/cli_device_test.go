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

package main

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestParseDeviceNumbersRejectsInvalidSpecs(t *testing.T) {
	cases := []string{
		"",
		" ",
		",",
		"4096:0",
		"8:1048576",
		"8",
		"8:0:1",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			if _, err := parseDeviceNumbers(tc); err == nil {
				t.Fatalf("parseDeviceNumbers(%q) error = nil, want error", tc)
			}
		})
	}
}

func TestParseDeviceNumbersAcceptsBoundaryValues(t *testing.T) {
	got, err := parseDeviceNumbers("8:0,4095:1048575")
	if err != nil {
		t.Fatalf("parseDeviceNumbers() error = %v", err)
	}

	want := []uint32{
		8 << 20,
		4095<<20 | 1048575,
	}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("device[%d] = %d, want %d", i, got[i], want[i])
		}
	}
}

func newIOProfileCLIContext(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	var parsed *cli.Context
	app := &cli.App{
		Flags:     appFlags(),
		Writer:    io.Discard,
		ErrWriter: io.Discard,
		Before:    validateFlags,
		Action: func(c *cli.Context) error {
			parsed = c
			return nil
		},
	}
	argv := append([]string{"iotracing", "--bpf-path", "/test/iotracing.o"}, args...)
	if err := app.RunContext(context.Background(), argv); err != nil {
		t.Fatalf("parse profile CLI: %v", err)
	}
	return parsed
}

func TestMainActionRejectsInvalidIOSamplingFlags(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "invalid mode without SVG",
			args: []string{"--no-io-profile-svg", "--io-stack-mode", "invalid"},
			want: "unsupported IO stack sampling mode",
		},
		{
			name: "invalid count without SVG",
			args: []string{"--no-io-profile-svg", "--io-stack-period", "0"},
			want: "--io-stack-period requires a positive integer IO count",
		},
		{
			name: "invalid interval with JSON output",
			args: []string{"--output", "json", "--io-stack-mode", "io_time", "--io-stack-period", "1ms"},
			want: "--io-stack-period requires a positive number of seconds",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := &cli.App{
				Flags:     appFlags(),
				Writer:    io.Discard,
				ErrWriter: io.Discard,
				Before:    validateFlags,
				Action:    mainAction,
			}
			args := append([]string{"iotracing", "--bpf-path", "/missing/iotracing.o"}, test.args...)
			err := app.RunContext(t.Context(), args)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want CLI error containing %q before BPF setup", err, test.want)
			}
		})
	}
}

func TestIOProfileSamplingOptions(t *testing.T) {
	for _, test := range []struct {
		name      string
		args      []string
		mode      ioprofile.SamplingMode
		interval  time.Duration
		every     uint64
		wantError bool
	}{
		{
			name:  "combined by default",
			mode:  ioprofile.ModeCount,
			every: 100,
		},
		{
			name:     "time default",
			args:     []string{"--io-stack-mode", "io_time"},
			mode:     ioprofile.ModeTime,
			interval: time.Millisecond,
		},
		{
			name:     "time explicit",
			args:     []string{"--io-stack-mode", "io_time", "--io-stack-period", "0.002"},
			mode:     ioprofile.ModeTime,
			interval: 2 * time.Millisecond,
		},
		{
			name:  "count explicit",
			args:  []string{"--io-stack-mode", "io_count", "--io-stack-period", "17"},
			mode:  ioprofile.ModeCount,
			every: 17,
		},
		{
			name:      "zero time interval",
			args:      []string{"--io-stack-mode", "io_time", "--io-stack-period", "0"},
			wantError: true,
		},
		{
			name:      "negative time interval",
			args:      []string{"--io-stack-mode", "io_time", "--io-stack-period", "-1"},
			wantError: true,
		},
		{
			name:      "zero operation count",
			args:      []string{"--io-stack-mode", "io_count", "--io-stack-period", "0"},
			wantError: true,
		},
		{
			name:      "unqualified mode",
			args:      []string{"--io-stack-mode", "time"},
			wantError: true,
		},
		{
			name:      "fractional operation count",
			args:      []string{"--io-stack-period", "0.5"},
			wantError: true,
		},
		{
			name:      "time needs a number in seconds",
			args:      []string{"--io-stack-mode", "io_time", "--io-stack-period", "1ms"},
			wantError: true,
		},
		{
			name:      "non-finite seconds",
			args:      []string{"--io-stack-mode", "io_time", "--io-stack-period", "NaN"},
			wantError: true,
		},
		{
			name:      "time exceeds duration range",
			args:      []string{"--io-stack-mode", "io_time", "--io-stack-period", "9223372037"},
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newIOProfileCLIContext(t, test.args...)
			options, err := loadIOProfileOptions(c, 8)
			if (err != nil) != test.wantError {
				t.Fatalf("sampling error = %v, want error %t", err, test.wantError)
			}
			if test.wantError {
				return
			}
			if options.config.Mode != test.mode || options.config.Interval != test.interval ||
				options.config.Every != test.every {
				t.Fatalf(
					"sampling = %+v, want mode=%s interval=%s every=%d",
					options.config,
					test.mode,
					test.interval,
					test.every,
				)
			}
		})
	}
}

func TestIOProfileFlagsDoNotChangeDiagnosticDefaults(t *testing.T) {
	c := newIOProfileCLIContext(t)
	cfg, filters, err := loadConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.durationSecond != 8 || cfg.maxProcess != 10 || cfg.maxFilesPerProcess != 5 ||
		cfg.maxStack != 10 || cfg.scheduleThreshold != 100 {
		t.Fatalf("diagnostic defaults changed: %+v", cfg)
	}
	want := map[string]any{bpfFilterEventTimeout: uint64(100000000)}
	if !reflect.DeepEqual(filters, want) {
		t.Fatalf("diagnostic filter changed: %#v", filters)
	}
	snapshot := &types.IOTracingSnapshot{IOProfileError: "IO profile setup failed"}
	var old, current bytes.Buffer
	printIOTracingSnapshot(&old, snapshot)
	if err := localSnapshotWriter(&current, outputText)(snapshot); err != nil {
		t.Fatal(err)
	}
	if old.String() != current.String() {
		t.Fatal("IO Profile error leaked into diagnostic stdout")
	}
}

func TestIOProfileOutputBudgetRetainsOriginalReport(t *testing.T) {
	snapshot := &types.IOTracingSnapshot{
		Processes: []types.ProcessFileIOStats{{PID: 42}},
		StallStacks: []types.IOScheduleEvent{{
			PID: 42,
			TID: 43,
		}},
		IOProfile: &types.ProfilingWindow{
			Profile: &profilev1.Profile{StringTable: []string{"", "optional payload"}},
		},
	}
	limitIOProfileSupplement(snapshot, 0)
	if snapshot.IOProfile == nil || snapshot.IOProfileError != "" {
		t.Fatal("text output applied a JSON report limit")
	}
	limitIOProfileSupplement(snapshot, 1)
	if snapshot.IOProfile != nil || snapshot.IOProfileError == "" {
		t.Fatal("oversized profile did not degrade to an optional-result error")
	}
	if len(snapshot.Processes) != 1 || snapshot.Processes[0].PID != 42 || len(snapshot.StallStacks) != 1 ||
		snapshot.StallStacks[0].TID != 43 {
		t.Fatalf("profile budget changed original observations: %+v", snapshot)
	}
}

func TestIOProfileFlagCompatibility(t *testing.T) {
	for _, test := range []struct {
		name       string
		args       []string
		exportSVG  bool
		wantBudget bool
		wantError  bool
	}{
		{
			name:       "old output",
			exportSVG:  true,
			args:       []string{"--output", "json"},
			wantBudget: true,
		},
		{
			name:      "combined profile",
			exportSVG: true,
			args:      []string{"--io-stack-mode", "io_count"},
		},
		{
			name:      "diagnostic device filter with profile",
			exportSVG: true,
			args:      []string{"--device", "8:0"},
		},
		{
			name:      "default text exports SVG",
			exportSVG: true,
		},
		{
			name:       "JSON skips local SVG",
			args:       []string{"--output", "json", "--no-io-profile-svg"},
			wantBudget: true,
		},
		{
			name:       "remote storage skips local SVG",
			args:       []string{"--output-storage", "/test/socket"},
			wantBudget: true,
		},
		{
			name:      "removed process filter",
			args:      []string{"--pid", "1"},
			wantError: true,
		},
		{
			name:      "removed container filter",
			args:      []string{"--container-id", "container"},
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := &cli.App{
				Flags:     appFlags(),
				Writer:    io.Discard,
				ErrWriter: io.Discard,
				Before:    validateFlags,
				Action: func(c *cli.Context) error {
					options, err := loadIOProfileOptions(c, 8)
					if err != nil {
						return err
					}
					if options.exportSVG != test.exportSVG {
						t.Errorf("export SVG = %t, want %t", options.exportSVG, test.exportSVG)
					}
					if (options.maxSnapshotBytes != 0) != test.wantBudget {
						t.Errorf("JSON report budget = %d, want a limit: %t", options.maxSnapshotBytes, test.wantBudget)
					}
					return nil
				},
			}
			args := append([]string{"iotracing", "--bpf-path", "/test/iotracing.o"}, test.args...)
			err := app.Run(args)
			if (err != nil) != test.wantError {
				t.Fatalf("CLI error = %v, want error %t", err, test.wantError)
			}
		})
	}
}
