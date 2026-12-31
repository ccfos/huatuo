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
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/types"
)

// CLI tests must run serially: urfave/cli adds the shared HelpFlag to each app
// and mutates it during App.Run, even when appFlags returns fresh flags.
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
			app := &cli.App{
				Name: dropwatchToolName, Flags: appFlags(), Before: checkCaptureFlags,
				Writer: io.Discard, ErrWriter: io.Discard,
				Action: func(c *cli.Context) error {
					tracerType = c.String(toolcli.TracerTypeFlagName)
					return nil
				},
			}
			args := []string{"dropwatch", "--bpf-path", "unused.o"}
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

func TestMainActionCanceledBeforeStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mainAction(ctx, &dropwatchOptions{}); err != nil {
		t.Fatalf("mainAction() = %v, want successful cancellation", err)
	}
}

func TestStreamDropwatchEventsCancellation(t *testing.T) {
	readErr := errors.New("read failed")
	tests := []struct {
		name    string
		cancel  bool
		readErr error
		wantErr error
	}{
		{name: "reader stopped", readErr: types.ErrExitByCancelCtx},
		{name: "caller canceled", cancel: true, readErr: types.ErrExitByCancelCtx},
		{name: "worker failed", readErr: readErr, wantErr: readErr},
		{name: "read failed during cancellation", cancel: true, readErr: readErr, wantErr: readErr},
		{
			name:    "joined failure during cancellation",
			cancel:  true,
			readErr: errors.Join(types.ErrExitByCancelCtx, readErr),
			wantErr: readErr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			readInto := func(*abi.DropwatchPacketEvent) error {
				if tt.cancel {
					cancel()
				}
				return tt.readErr
			}
			err := streamDropwatchEvents(ctx, readInto, nil, nil, nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("stream = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestAppHelpHidesTracerType(t *testing.T) {
	var output bytes.Buffer
	app := &cli.App{
		Name: dropwatchToolName, Flags: appFlags(), Before: checkCaptureFlags,
		Action: func(_ *cli.Context) error { return nil },
		Writer: io.Discard, ErrWriter: io.Discard,
	}
	app.Writer = &output

	if err := app.Run([]string{"dropwatch", "--help"}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if strings.Contains(output.String(), toolcli.TracerTypeFlagName) {
		t.Fatalf("help output contains hidden flag %q", toolcli.TracerTypeFlagName)
	}
}

func TestValidateFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "negative duration", args: []string{"--duration", "-1"}, want: "invalid --duration"},
		{name: "duration overflow", args: []string{"--duration", "9223372037"}, want: "invalid --duration"},
		{
			name: "sync without storage",
			args: []string{"--output-sync-mode", "sync"},
			want: "--output-sync-mode requires --output-format stream",
		},
		{name: "invalid sync mode", args: []string{"--output-format", "stream", "--output-path", "/unused", "--output-sync-mode", "SYNC"}, want: "expected sync or async"},
		{name: "empty sync mode", args: []string{"--output-format", "stream", "--output-path", "/unused", "--output-sync-mode="}, want: "expected sync or async"},
		{name: "task ID without storage", args: []string{"--tracer-task-id", "d0000000000000000010"}, want: "--tracer-task-id requires --output-format stream"},
		{name: "mutually exclusive devices", args: []string{"--device", "eth0", "--device-excluded", "eth1"}, want: "mutually exclusive"},
		{name: "invalid tracer type", args: []string{"--tracer-type", "invalid"}, want: "invalid tracer type"},
		{name: "unexpected argument", args: []string{"extra"}, want: `unexpected positional argument "extra"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &cli.App{
				Name: dropwatchToolName, Flags: appFlags(),
				Action: checkCaptureFlags,
				Writer: io.Discard, ErrWriter: io.Discard,
			}
			err := app.Run(append([]string{"dropwatch", "--bpf-path", "unused.o"}, tt.args...))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Run() error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestSyncModes(t *testing.T) {
	for _, tc := range []struct {
		args []string
		mode toolstream.SyncMode
	}{
		{nil, 0},
		{[]string{"--output-format", "stream", "--output-path", "/unused", "--output-sync-mode", "async"}, toolstream.SyncModeAsync},
		{[]string{"--output-format", "stream", "--output-path", "/unused"}, toolstream.SyncModeSync},
	} {
		app := &cli.App{Flags: appFlags(), Before: toolcli.ValidateRootArgs, Action: func(ctx *cli.Context) error {
			out, err := toolcli.ParseOutput(ctx, toolcli.EventOutput)
			if err != nil {
				return err
			}
			if got := out.SyncMode; got != tc.mode {
				t.Errorf("SyncMode with %v = %v", tc.args, got)
			}
			return nil
		}}
		if err := app.Run(append([]string{"dropwatch", "--bpf-path", "unused.o"}, tc.args...)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTracerStartedTimestamp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    int64
		wantErr bool
	}{
		{name: "inherited offset", args: []string{"--tracer-started-timestamp", "1970-01-01T08:00:01.123456789+08:00"}, want: 1123456789},
		{name: "event omits start", args: []string{"--tracer-type", "event"}},
		{name: "event rejects start", args: []string{"--tracer-type", "event", "--tracer-started-timestamp", "2026-01-01T00:00:00Z"}, wantErr: true},
		{name: "invalid time", args: []string{"--tracer-started-timestamp", "yesterday"}, wantErr: true},
		{name: "out of range", args: []string{"--tracer-started-timestamp", "3000-01-01T00:00:00Z"}, wantErr: true},
		{name: "default start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now().UnixNano()
			var got int64
			app := &cli.App{Flags: appFlags(), Action: func(c *cli.Context) error {
				var err error
				got, err = toolcli.ResolveTracerStartedUnixNano(c, c.String(toolcli.TracerTypeFlagName))
				return err
			}}
			err := app.Run(append([]string{"dropwatch"}, tc.args...))
			if (err != nil) != tc.wantErr {
				t.Fatalf("start %d, error %v", got, err)
			}
			if len(tc.args) == 0 {
				if got < before || got > time.Now().UnixNano() {
					t.Fatalf("default start %d is outside command execution", got)
				}
			} else if got != tc.want {
				t.Fatalf("start %d, want %d", got, tc.want)
			}
		})
	}
}

func checkCaptureFlags(c *cli.Context) error {
	if err := toolcli.ValidateRootArgs(c); err != nil {
		return err
	}
	out, err := toolcli.ParseOutput(c, toolcli.EventOutput)
	if err != nil {
		return err
	}
	return validateFlags(c, out)
}

func TestOutputPathPreservesFilename(t *testing.T) {
	for _, format := range []string{"text", "stream"} {
		for _, path := range []string{"./stdout", "./stderr", "stdout/", "stderr/", " stdout ", "file", "localfile", "socket"} {
			app := &cli.App{Flags: appFlags(), Action: func(c *cli.Context) error {
				out, err := toolcli.ParseOutput(c, toolcli.EventOutput)
				if out.Path != path {
					t.Errorf("parsed path = %q, want %q", out.Path, path)
				}
				return err
			}}
			if err := app.Run([]string{"dropwatch", "--output-format", format, "--output-path", path}); err != nil {
				t.Errorf("%s %q: %v", format, path, err)
			}
		}
	}
}
