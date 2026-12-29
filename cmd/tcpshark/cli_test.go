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
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ccfos/huatuo/internal/config"

	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/cmd/tcpshark/retransmit"
	"github.com/ccfos/huatuo/internal/dropwatch"
)

func TestAppModeValidation(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantError string
	}{
		{
			name:      "mode is required",
			args:      []string{"tcpshark", "--bpf-path", "unused.o"},
			wantError: `capture requires --mode retransmit`,
		},
		{
			name: "retransmit mode",
			args: []string{
				"tcpshark", "--mode", "retransmit", "--bpf-path", "unused.o",
			},
		},
		{
			name: "invalid mode",
			args: []string{
				"tcpshark", "--mode", "invalid", "--bpf-path", "unused.o",
			},
			wantError: `invalid --mode "invalid"; capture requires --mode retransmit`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newTestApp(func(_ *cli.Context) error { return nil })
			err := app.Run(tt.args)
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("Run() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Run() error = %v, want containing %q", err, tt.wantError)
			}
		})
	}
}

func TestAppTLPFlag(t *testing.T) {
	tests := []struct {
		name string
		flag string
		want bool
	}{
		{name: "disabled by default"},
		{name: "long flag", flag: "--enable-tlp", want: true},
		{name: "short alias", flag: "--tlp", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var isTLPEnabled bool
			app := newTestApp(func(c *cli.Context) error {
				isTLPEnabled = c.Bool(cliFlagEnableTLP)
				return nil
			})
			args := []string{
				"tcpshark", "--mode", "retransmit", "--bpf-path", "unused.o",
			}
			if tt.flag != "" {
				args = append(args, tt.flag)
			}

			if err := app.Run(args); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if isTLPEnabled != tt.want {
				t.Fatalf("TLP enabled = %t, want %t", isTLPEnabled, tt.want)
			}
		})
	}
}

func TestAppRateLimitFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want uint64
	}{
		{
			name: "disabled by default",
		},
		{
			name: "explicit limit",
			args: []string{"--max-events-per-second", "100"},
			want: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var maxEventsPerSecond uint64
			app := newTestApp(func(c *cli.Context) error {
				maxEventsPerSecond = c.Uint64(cliFlagMaxEventsPerSecond)
				return nil
			})
			args := []string{
				"tcpshark", "--mode", "retransmit", "--bpf-path", "unused.o",
			}
			args = append(args, tt.args...)

			if err := app.Run(args); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if maxEventsPerSecond != tt.want {
				t.Fatalf("max events/sec = %d, want %d", maxEventsPerSecond, tt.want)
			}
		})
	}
}

func TestAppBPFPathAndFilterValidation(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantError string
	}{
		{
			name: "retransmit file without dropwatch",
			args: []string{"--bpf-path", "tcp_retransmit.o"},
		},
		{
			name: "dropwatch rejects explicit file alone", args: []string{"--with-dropwatch", "--bpf-path", "a.o"}, wantError: "--bpf-path cannot be used with --with-dropwatch",
		},
		{
			name: "dropwatch directory",
			args: []string{
				"--with-dropwatch",
				"--bpf-path-dir", "bpf",
			},
		},
		{
			name: "dropwatch accepts ethertype",
			args: []string{
				"--with-dropwatch",
				"--bpf-path-dir", "bpf",
				"--filter", "ether proto ip and tcp",
			},
		},
		{
			name: "dropwatch rejects Ethernet addresses",
			args: []string{
				"--with-dropwatch",
				"--bpf-path-dir", "bpf",
				"--filter", "ether host 02:00:00:00:00:01",
			},
			wantError: "ethernet header fields are unavailable",
		},
		{
			name: "retransmit rejects Ethernet addresses",
			args: []string{
				"--bpf-path", "tcp_retransmit.o",
				"--filter", "ether host 02:00:00:00:00:01",
			},
			wantError: "invalid --filter for synthetic retransmit packet",
		},
		{
			name: "dropwatch default directory", args: []string{"--with-dropwatch"},
		},
		{
			name: "dropwatch rejects file",
			args: []string{
				"--with-dropwatch",
				"--bpf-path", "tcp_retransmit.o",
				"--bpf-path-dir", "bpf",
			},
			wantError: "--bpf-path and --bpf-path-dir are mutually exclusive",
		},
		{
			name: "retransmit default object",
		},
		{
			name: "retransmit directory",
			args: []string{"--bpf-path-dir", "bpf"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{"tcpshark", "--mode", "retransmit"}
			args = append(args, tt.args...)
			err := newTestApp(func(_ *cli.Context) error { return nil }).Run(args)
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("Run() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Run() error = %v, want containing %q", err, tt.wantError)
			}
		})
	}
}

func TestResolveFilterExpression(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "off keeps empty filter"},
		{
			name: "dropwatch defaults to TCP",
			args: []string{
				"--with-dropwatch",
				"--bpf-path-dir", "bpf",
			},
			want: "tcp",
		},
		{
			name: "dropwatch normalizes shared filter",
			args: []string{
				"--with-dropwatch",
				"--bpf-path-dir", "bpf",
				"--filter", "  tcp and port 443  ",
			},
			want: "tcp and port 443",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			app := newTestApp(func(c *cli.Context) error {
				got = resolveFilterExpression(c)
				return nil
			})
			args := []string{"tcpshark", "--mode", "retransmit"}
			if !slices.Contains(tt.args, "--with-dropwatch") {
				args = append(args, "--bpf-path", "unused.o")
			}
			args = append(args, tt.args...)
			if err := app.Run(args); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("resolveFilterExpression() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAppTracerType(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "tracing by default", want: types.TracerRunTypeTracing},
		{
			name: "events",
			args: []string{"--tracer-type", types.TracerRunTypeEvent},
			want: types.TracerRunTypeEvent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tracerType string
			app := newTestApp(func(c *cli.Context) error {
				tracerType = c.String(toolcli.TracerTypeFlagName)
				return nil
			})
			args := []string{"tcpshark", "--mode", "retransmit", "--bpf-path", "unused.o"}
			args = append(args, tt.args...)

			if err := app.Run(args); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if tracerType != tt.want {
				t.Fatalf("tracer type = %q, want %q", tracerType, tt.want)
			}
		})
	}
}

func TestAppHelpHidesTracerType(t *testing.T) {
	var output bytes.Buffer
	app := newTestApp(func(_ *cli.Context) error { return nil })
	app.Writer = &output

	if err := app.Run([]string{"tcpshark", "--help"}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if strings.Contains(output.String(), toolcli.TracerTypeFlagName) {
		t.Fatalf("help output contains hidden flag %q", toolcli.TracerTypeFlagName)
	}
}

func TestAppRejectsInvalidFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantError string
	}{
		{
			name:      "negative duration",
			args:      []string{"--duration", "-1"},
			wantError: "invalid --duration -1",
		},
		{
			name:      "blank bpf path",
			args:      []string{"--bpf-path", " \t "},
			wantError: "--bpf-path must name an object file",
		},
		{
			name:      "blank bpf directory",
			args:      []string{"--with-dropwatch", "--bpf-path-dir", " \t "},
			wantError: "--bpf-path-dir must name a directory",
		},
		{
			name:      "tracer type validated before filter compilation",
			args:      []string{"--tracer-type", "unknown", "--filter", "("},
			wantError: "invalid tracer type",
		},
		{
			name:      "task id without storage",
			args:      []string{"--tracer-task-id", "d0000000000000000010"},
			wantError: "--tracer-task-id requires --output-storage",
		},
		{
			name:      "unknown tracer type",
			args:      []string{"--tracer-type", "unknown"},
			wantError: `invalid tracer type "unknown"`,
		},
		{
			name:      "unknown output format",
			args:      []string{"--output", "yaml"},
			wantError: `invalid --output "yaml"`,
		},
		{
			name:      "positional argument",
			args:      []string{"unexpected"},
			wantError: `unexpected positional argument "unexpected"`,
		},
		{
			name:      "removed correlation mode",
			args:      []string{"--dropwatch-correlation", "local"},
			wantError: "flag provided but not defined",
		},
		{
			name:      "removed dropwatch path",
			args:      []string{"--dropwatch-bpf-path", "net_dropwatch.o"},
			wantError: "flag provided but not defined",
		},
		{
			name:      "removed dropwatch rate limit",
			args:      []string{"--dropwatch-max-events-per-second", "10"},
			wantError: "flag provided but not defined",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{
				"tcpshark", "--mode", "retransmit",
			}
			args = append(args, tt.args...)
			err := newTestApp(func(_ *cli.Context) error { return nil }).Run(args)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Run() error = %v, want containing %q", err, tt.wantError)
			}
		})
	}
}

func TestAppWritesOutputStorageWarningToStderr(t *testing.T) {
	for _, output := range []string{"json", "yaml", ""} {
		t.Run(output, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			app := newTestApp(func(_ *cli.Context) error { return nil })
			app.Writer = &stdout
			app.ErrWriter = &stderr

			err := app.Run([]string{
				"tcpshark",
				"--mode", "retransmit",
				"--bpf-path", "unused.o",
				"--output", output,
				"--output-storage", "/tmp/unused.sock",
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if got := stdout.String(); got != "" {
				t.Fatalf("stdout = %q, want empty", got)
			}
			if got := stderr.String(); got != "warning: --output is ignored because --output-storage is set\n" {
				t.Fatalf("stderr = %q, want output warning", got)
			}
		})
	}
}

func TestAppDurationUpperBound(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("duration bound exceeds the platform int range")
	}
	for _, seconds := range []int64{maxDurationSeconds, maxDurationSeconds + 1} {
		t.Run(strconv.FormatInt(seconds, 10), func(t *testing.T) {
			called := false
			app := newTestApp(func(_ *cli.Context) error { called = true; return nil })
			err := app.Run([]string{
				"tcpshark", "--mode", "retransmit", "--bpf-path", "unused.o",
				"--duration", strconv.FormatInt(seconds, 10),
			})
			if seconds == maxDurationSeconds {
				if err != nil || !called {
					t.Fatalf("maximum duration: called=%t, error=%v", called, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "invalid --duration") || called {
				t.Fatalf("overflow duration: called=%t, error=%v", called, err)
			}
		})
	}
}

func newTestApp(action cli.ActionFunc) *cli.App {
	return &cli.App{
		Name:   tcpSharkToolName,
		Flags:  appFlags(),
		Before: toolcli.ValidateRootArgs,
		Action: func(c *cli.Context) error {
			if err := validateFlags(c); err != nil {
				return err
			}
			return action(c)
		},
		Writer:    io.Discard,
		ErrWriter: io.Discard,
	}
}

func TestResolveRunOptions(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantPath      string
		wantFilter    string
		wantDropwatch bool
	}{
		{name: "installed object", wantPath: filepath.Join(config.CoreBpfDir, "tcp_retransmit.o")},
		{name: "installed correlation objects", args: []string{"--with-dropwatch"}, wantPath: filepath.Join(config.CoreBpfDir, "tcp_retransmit.o"), wantFilter: "tcp", wantDropwatch: true},
		{
			name:     "retransmit only",
			args:     []string{"--bpf-path", "/objects/tcp_retransmit.o"},
			wantPath: "/objects/tcp_retransmit.o",
		},
		{
			name:          "correlation default filter",
			args:          []string{"--with-dropwatch", "--bpf-path-dir", "/objects"},
			wantPath:      "/objects/tcp_retransmit.o",
			wantFilter:    "tcp",
			wantDropwatch: true,
		},
		{
			name:          "correlation explicit filter",
			args:          []string{"--with-dropwatch", "--bpf-path-dir", "/objects", "--filter", " tcp port 80 "},
			wantPath:      "/objects/tcp_retransmit.o",
			wantFilter:    "tcp port 80",
			wantDropwatch: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var options runOptions
			var output bytes.Buffer
			app := newTestApp(func(c *cli.Context) error {
				options = resolveRunOptions(c, "test-version")
				return nil
			})
			app.Writer = &output
			args := []string{
				"tcpshark", "--mode", "retransmit", "--enable-tlp",
				"--duration", "8", "--max-events-per-second", "12", "--output", "json",
			}
			args = append(args, test.args...)
			if err := app.Run(args); err != nil {
				t.Fatal(err)
			}
			cfg := &options.retransmit
			if options.mode != modeRetransmit || options.durationSeconds != 8 {
				t.Fatalf("run options = %+v", options)
			}
			if cfg.Tracing.BPFPath != test.wantPath || cfg.Tracing.FilterExpression != test.wantFilter ||
				cfg.Tracing.MaxEventsPerSecond != 12 || !cfg.Tracing.TLPEnabled {
				t.Fatalf("tracing config = %+v", cfg.Tracing)
			}
			if cfg.Output != &output || cfg.OutputFormat != retransmit.OutputJSON ||
				cfg.ToolName != tcpSharkToolName || cfg.Version != "test-version" ||
				cfg.TracerType != types.TracerRunTypeTracing {
				t.Fatalf("session config = %+v", cfg)
			}
			if (cfg.Dropwatch != nil) != test.wantDropwatch {
				t.Fatalf("dropwatch config = %+v, enabled = %t", cfg.Dropwatch, test.wantDropwatch)
			}
			if cfg.Dropwatch != nil && (cfg.Dropwatch.BPFPath != filepath.Join(filepath.Dir(test.wantPath), "net_dropwatch.o") ||
				cfg.Dropwatch.FilterExpression != cfg.Tracing.FilterExpression ||
				cfg.Dropwatch.MaxEventsPerSecond != cfg.Tracing.MaxEventsPerSecond ||
				cfg.Dropwatch.HardwareMode != dropwatch.HardwareAuto) {
				t.Fatalf("dropwatch config = %+v", cfg.Dropwatch)
			}
		})
	}
}

func TestDropwatchDeviceFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		include   []string
		exclude   []string
		wantError string
	}{
		{name: "include devices", args: []string{"--with-dropwatch", "--bpf-path-dir", "bpf", "--device", "eth0,eth1"}, include: []string{"eth0", "eth1"}},
		{name: "exclude devices", args: []string{"--with-dropwatch", "--bpf-path-dir", "bpf", "--device-excluded", "lo,eth2"}, exclude: []string{"lo", "eth2"}},
		{name: "mutually exclusive", args: []string{"--with-dropwatch", "--bpf-path-dir", "bpf", "--device", "eth0", "--device-excluded", "lo"}, wantError: "--device and --device-excluded are mutually exclusive"},
		{name: "include requires dropwatch", args: []string{"--bpf-path", "unused.o", "--device", "eth0"}, wantError: "require --with-dropwatch"},
		{name: "exclude requires dropwatch", args: []string{"--bpf-path", "unused.o", "--device-excluded", "lo"}, wantError: "require --with-dropwatch"},
	}
	for i := range tests {
		test := &tests[i]
		t.Run(test.name, func(t *testing.T) {
			var cfg *dropwatch.Config
			app := newTestApp(func(c *cli.Context) error {
				cfg = resolveRunOptions(c, "test").retransmit.Dropwatch
				return nil
			})
			args := append([]string{"tcpshark", "--mode", "retransmit"}, test.args...)
			err := app.Run(args)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("Run() = %v, want containing %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg == nil || !slices.Equal(cfg.IncludeDevices, test.include) ||
				!slices.Equal(cfg.ExcludeDevices, test.exclude) || cfg.HardwareMode != dropwatch.HardwareAuto {
				t.Fatalf("dropwatch config = %+v", cfg)
			}
		})
	}
}
