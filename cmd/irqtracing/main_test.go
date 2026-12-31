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
	"flag"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	bpfabi "github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

func TestValidateFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "both missing"},
		{name: "format missing", args: []string{"--output-path", "profile"}},
		{name: "path missing", args: []string{"--output-format", "collapsed"}},
		{name: "empty path", args: []string{"--output-format", "collapsed", "--output-path", ""}, wantErr: "must not be empty"},
		{name: "blank TUI path", args: []string{"--output-format", "tui", "--output-path", " "}, wantErr: "--output-path must not be empty"},
		{name: "stdout", args: []string{"--output-format", "collapsed", "--output-path", "stdout"}},
		{name: "stdout alias", args: []string{"--output-format", "collapsed", "--output-path", "-"}},
		{name: "collapsed", args: []string{"--output-format", "collapsed", "--output-path", "profile"}},
		{name: "flamegraph", args: []string{"--output-format", "flamegraph", "--output-path", "profile.svg"}},
		{name: "svg", args: []string{"--output-format", "svg", "--output-path", "profile.svg"}},
		{name: "json", args: []string{"--output-format", "json", "--output-path", "profile"}},
		{name: "stream", args: []string{"--output-format", "stream", "--output-path", "/run/toolstream.sock", "--tracer-task-id", "d0000000000000000010"}},
		{name: "reserved All", args: []string{"--output-format", "stream", "--output-path", "/run/toolstream.sock", "--tracer-task-id", "All"}, wantErr: "non-zero 20-character XID"},
		{name: "remote missing task", args: []string{"--output-format", "stream", "--output-path", "/run/toolstream.sock"}},
		{name: "local task", args: []string{"--output-format", "collapsed", "--output-path", "profile", "--tracer-task-id", "d0000000000000000010"}},
		{
			name:    "invalid line mode",
			args:    []string{"--file-name-line-with-kernel", "3"},
			wantErr: "--file-name-line-with-kernel",
		},
		{name: "unexpected argument", args: []string{"extra"}, wantErr: "unexpected arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &cli.App{Flags: appFlags(), Action: func(c *cli.Context) error {
				out, err := toolcli.ParseOutput(c, toolcli.IRQOutput)
				if err != nil {
					return err
				}
				return validateFlags(c, out)
			}, Writer: io.Discard, ErrWriter: io.Discard}
			err := app.Run(append([]string{"irqtracing"}, tc.args...))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestRemovedOutputFlags(t *testing.T) {
	for _, name := range []string{"output", "output-storage", "target-cpu"} {
		t.Run(name, func(t *testing.T) {
			app := &cli.App{Flags: appFlags(), Writer: io.Discard, ErrWriter: io.Discard}
			err := app.Run([]string{"irqtracing", "--" + name, "value"})
			if err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
				t.Fatalf("removed flag accepted: %v", err)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	ctx := newOutputFlagContext(
		t,
		"--bpf-path", "/tmp/irqtracing.o",
		"--cpu-list", "0",
		"--duration", "5",
		"--max-events-per-second-per-cpu", "1000",
		"--file-name-line-with-kernel", "2",
		"--output-format", "svg",
	)

	out, err := toolcli.ParseOutput(ctx, toolcli.IRQOutput)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(ctx, out)
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.kernelLineMode != 2 {
		t.Fatalf("source line settings = %+v", cfg)
	}
	if cfg.bpfPath != "/tmp/irqtracing.o" || cfg.cpuID != 0 ||
		cfg.duration != 5 || cfg.maxEventsPerSecondPerCPU != 1000 ||
		cfg.output.Format != output.SVG {
		t.Fatalf("loadConfig() = %+v", cfg)
	}
}

func TestDefaultOutputIsCollapsed(t *testing.T) {
	ctx := newOutputFlagContext(t)
	out, err := toolcli.ParseOutput(ctx, toolcli.IRQOutput)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.kernelLineMode != 0 {
		t.Fatalf("unexpected default source settings: %+v", cfg)
	}
	if cfg.output.Format != output.Collapsed {
		t.Fatalf("default output = %q, want collapsed", cfg.output.Format)
	}
}

func TestParseTargetCPU(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		want       int32
		wantErr    string
	}{
		{
			name: "all",
			want: allCPUsTarget,
		},
		{
			name: "zero",
			list: "0",
		},
		{
			name: "deduplicated",
			list: "0,0-0",
		},
		{
			name:    "multiple",
			list:    "1,3-10",
			wantErr: "supports only one",
		},
		{
			name:    "negative",
			list:    "-1",
			wantErr: "invalid CPU ID",
		},
		{
			name:    "overflow",
			list:    "2147483648",
			wantErr: "between 0 and",
		},
		{
			name:    "offline",
			list:    "2147483647",
			wantErr: "not online",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCPUListID(tc.list)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseCPUListID() = %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

func TestAllCPUsTargetMatchesBPFABI(t *testing.T) {
	generated := bpfabi.IrqtracingTargetAllCpus
	target := allCPUsTarget
	if got, want := uint32(generated), uint32(target); got != want {
		t.Fatalf("generated all-CPU target bits = %#x, want %#x", got, want)
	}
}

func TestValidateDuration(t *testing.T) {
	maxInt := int64(math.MaxInt)
	largestSupportedDuration := maxDurationSeconds
	if maxInt < largestSupportedDuration {
		largestSupportedDuration = maxInt
	}

	tests := []struct {
		name     string
		duration int
		wantErr  bool
	}{
		{name: "one second", duration: 1},
		{name: "largest supported duration", duration: int(largestSupportedDuration)},
		{name: "zero", duration: 0, wantErr: true},
		{name: "negative", duration: -1, wantErr: true},
		{
			name:     "architecture maximum",
			duration: math.MaxInt,
			wantErr:  maxInt > maxDurationSeconds,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateDuration(test.duration)
			if test.wantErr && err == nil {
				t.Fatal("validateDuration() error = nil")
			}
			if !test.wantErr && err != nil {
				t.Fatalf("validateDuration() error = %v", err)
			}
		})
	}
}

func TestValidateMaxEventsPerSecondPerCPU(t *testing.T) {
	for _, limit := range []uint64{0, 2, 1000, maxEventsPerSecondPerCPULimit} {
		if err := validateMaxEventsPerSecondPerCPU(limit); err != nil {
			t.Fatalf("validateMaxEventsPerSecondPerCPU(%d) error = %v", limit, err)
		}
	}

	for _, limit := range []uint64{1, maxEventsPerSecondPerCPULimit + 1} {
		err := validateMaxEventsPerSecondPerCPU(limit)
		if err == nil || !strings.Contains(err.Error(), "must be 0 or between") {
			t.Fatalf("validateMaxEventsPerSecondPerCPU(%d) error = %v", limit, err)
		}
	}
}

func newOutputFlagContext(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	set := flag.NewFlagSet("irqtracing-test", flag.ContinueOnError)
	for _, cliFlag := range appFlags() {
		if err := cliFlag.Apply(set); err != nil {
			t.Fatalf("apply flag: %v", err)
		}
	}
	if err := set.Parse(args); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	app := cli.NewApp()
	app.ErrWriter = io.Discard
	return cli.NewContext(app, set, nil)
}
