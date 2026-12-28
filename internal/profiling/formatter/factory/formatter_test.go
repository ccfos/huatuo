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

package factory_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	pprofprofile "github.com/google/pprof/profile"
	"golang.org/x/sys/unix"

	output "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/chrometrace"
	"github.com/ccfos/huatuo/internal/profiling/formatter/collapsed"
	"github.com/ccfos/huatuo/internal/profiling/formatter/factory"
	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
	jsonoutput "github.com/ccfos/huatuo/internal/profiling/formatter/json"
	"github.com/ccfos/huatuo/internal/profiling/formatter/remotestore"
	"github.com/ccfos/huatuo/internal/profiling/formatter/speedscope"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestNewFormatterFormats(t *testing.T) {
	for _, tc := range []struct {
		format output.OutputFormat
		name   output.OutputFormat
		suffix string
	}{
		{
			format: "",
			name:   output.FormatCollapsed,
			suffix: ".folded",
		},
		{
			format: output.FormatCollapsed,
			name:   output.FormatCollapsed,
			suffix: ".folded",
		},
		{
			format: output.FormatFlameGraph,
			name:   output.FormatSVG,
			suffix: ".svg",
		},
		{
			format: output.FormatSVG,
			name:   output.FormatSVG,
			suffix: ".svg",
		},
		{
			format: output.FormatJSON,
			name:   output.FormatJSON,
			suffix: ".json",
		},
		{
			format: output.FormatSpeedscope,
			name:   output.FormatSpeedscope,
			suffix: ".speedscope.json",
		},
		{
			format: output.FormatPprof,
			name:   output.FormatPprof,
			suffix: ".pprof.gz",
		},
		{
			format: output.FormatChromeTrace,
			name:   output.FormatChromeTrace,
			suffix: ".chrometrace.json",
		},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			dir := t.TempDir()
			f, err := factory.NewFormatter(output.Config{
				Format:      tc.format,
				Destination: dir,
			})
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := f.Close(); err != nil {
					t.Error(err)
				}
			})
			if got := f.Name(); got != tc.name {
				t.Fatalf("format name = %q, want %q", got, tc.name)
			}

			window := &types.AggregationWindow{
				ProfileType: "profiler:cpu:nanoseconds:cpu:nanoseconds",
				Aggregated: types.AggregatedProfile{
					Frames: []types.ProfileFrame{{Name: "root"}},
					Stacks: [][]uint32{{0}},
					Samples: []types.AggregatedSample{{
						UserStack: 1,
						Value:     1,
					}},
				},
			}
			if err := f.Add(t.Context(), window); err != nil {
				t.Fatal(err)
			}

			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			paths, err := filepath.Glob(filepath.Join(dir, "*"+tc.suffix))
			if err != nil || len(paths) != 1 {
				t.Fatalf("output files: %v, %v", paths, err)
			}

			data, err := os.ReadFile(paths[0])
			if err != nil || len(data) == 0 {
				t.Fatalf("empty output: %v", err)
			}
		})
	}
}

func TestRenderKeepsSymbolsOutOfJavaScript(t *testing.T) {
	symbol := `');alert(1);//<script>alert(2)</script>`
	path := filepath.Join(t.TempDir(), "profile.svg")
	f, err := factory.NewFormatter(output.Config{Format: output.FormatSVG, Destination: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	window := &types.AggregationWindow{Aggregated: types.AggregatedProfile{
		Frames:  []types.ProfileFrame{{Name: "root"}, {Name: symbol}},
		Stacks:  [][]uint32{{0, 1}},
		Samples: []types.AggregatedSample{{UserStack: 1, Value: 1}},
	}}
	if err := f.Add(t.Context(), window); err != nil {
		t.Fatal(err)
	}
	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if strings.Contains(content, `onmouseover="s('`) ||
		strings.Contains(content, "<script>alert(2)</script>") {
		t.Fatalf("SVG embeds an untrusted symbol as executable markup: %s", content)
	}

	if !strings.Contains(content, `data-title="`) ||
		!strings.Contains(content, "&lt;script&gt;alert(2)&lt;/script&gt;") {
		t.Fatalf("SVG does not preserve the escaped symbol as data: %s", content)
	}
}

func TestSubpackageConstructors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		newFormatter func(output.Config) (output.Formatter, error)
	}{
		{
			name:         "collapsed",
			newFormatter: collapsed.NewFormatter,
		},
		{
			name:         "flamegraph",
			newFormatter: flamegraph.NewFormatter,
		},
		{
			name:         "json",
			newFormatter: jsonoutput.NewFormatter,
		},
		{
			name:         "speedscope",
			newFormatter: speedscope.NewFormatter,
		},
		{
			name:         "chrometrace",
			newFormatter: chrometrace.NewFormatter,
		},
		{
			name:         "remotestore",
			newFormatter: remotestore.NewFormatter,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if f, err := tc.newFormatter(output.Config{}); err == nil || f != nil {
				t.Fatal("empty destination accepted")
			}

			path := filepath.Join(t.TempDir(), "output")
			if tc.name == "remotestore" {
				listener, err := net.Listen("unix", path)
				if err != nil {
					t.Fatal(err)
				}

				defer listener.Close()
			}

			f, err := tc.newFormatter(output.Config{
				Destination: path,
				TaskID:      "test",
				ToolName:    "profiler",
			})
			if err != nil {
				t.Fatal(err)
			}

			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestChromeTraceTimelineAcrossWindows(t *testing.T) {
	dir := t.TempDir()
	f, err := factory.NewFormatter(output.Config{
		Format:      output.FormatChromeTrace,
		Destination: dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})

	window := func(value int64) *types.AggregationWindow {
		return &types.AggregationWindow{
			ProfileType: "profiler:cpu:nanoseconds:cpu:nanoseconds",
			Aggregated: types.AggregatedProfile{
				Frames:  []types.ProfileFrame{{Name: "root"}},
				Stacks:  [][]uint32{{0}},
				Samples: []types.AggregatedSample{{UserStack: 1, Value: value}},
			},
		}
	}
	// Each window's stacks are appended to one estimated timeline, so the
	// second event starts where the first one ends.
	if err := f.Add(t.Context(), window(1000)); err != nil {
		t.Fatal(err)
	}
	if err := f.Add(t.Context(), window(2000)); err != nil {
		t.Fatal(err)
	}
	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}

	paths, err := filepath.Glob(filepath.Join(dir, "*.chrometrace.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("output files: %v, %v", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var trace struct {
		Events []struct {
			Name    string `json:"name"`
			Phase   string `json:"ph"`
			StartUS int64  `json:"ts"`
			DurUS   int64  `json:"dur"`
		} `json:"traceEvents"`
	}
	if err := json.Unmarshal(data, &trace); err != nil {
		t.Fatal(err)
	}
	var events []struct {
		StartUS int64
		DurUS   int64
	}
	for _, event := range trace.Events {
		if event.Phase == "X" {
			events = append(events, struct {
				StartUS int64
				DurUS   int64
			}{StartUS: event.StartUS, DurUS: event.DurUS})
		}
	}
	want := []struct {
		StartUS int64
		DurUS   int64
	}{{StartUS: 0, DurUS: 1}, {StartUS: 1, DurUS: 2}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("trace events = %+v, want %+v", events, want)
	}
}

func TestChromeTraceRejectsNegativeWindow(t *testing.T) {
	dir := t.TempDir()
	f, err := factory.NewFormatter(output.Config{
		Format:      output.FormatChromeTrace,
		Destination: dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})

	window := &types.AggregationWindow{
		ProfileType: "profiler:cpu:nanoseconds:cpu:nanoseconds",
		Aggregated: types.AggregatedProfile{
			Frames:  []types.ProfileFrame{{Name: "root"}},
			Stacks:  [][]uint32{{0}},
			Samples: []types.AggregatedSample{{UserStack: 1, Value: -1000}},
		},
	}
	if err := f.Add(t.Context(), window); err == nil {
		t.Fatal("Add() error = nil, want a negative weight error")
	}
	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}

	paths, err := filepath.Glob(filepath.Join(dir, "*.chrometrace.json"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("output files: %v, %v", paths, err)
	}
}

func TestNewFormatterRejectsUnknownFormat(t *testing.T) {
	f, err := factory.NewFormatter(output.Config{
		Format:      "unknown",
		Destination: "stdout",
	})
	if err == nil || f != nil {
		t.Fatalf("unknown format: %v, %v", f, err)
	}
}

func TestNewFormatterRemoteStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	defer listener.Close()
	f, err := factory.NewFormatter(output.Config{
		Format:      output.FormatRemoteStore,
		Destination: path,
		TaskID:      "test",
		ToolName:    "profiler",
	})
	if err != nil {
		t.Fatal(err)
	}

	if f.Name() != output.FormatRemoteStore {
		t.Fatalf("remote formatter name = %q", f.Name())
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFormattersPreserveUnsymbolizedStack(t *testing.T) {
	window := &types.AggregationWindow{
		ProfileType: "profiler:cpu:nanoseconds:cpu:nanoseconds",
		Aggregated: types.AggregatedProfile{
			Frames: []types.ProfileFrame{{Name: "0x1234"}},
			Stacks: [][]uint32{{0}},
			Samples: []types.AggregatedSample{{
				UserStack: 1,
				Value:     7,
			}},
		},
	}
	for _, format := range []output.OutputFormat{
		output.FormatCollapsed, output.FormatSVG, output.FormatSpeedscope, output.FormatChromeTrace,
	} {
		t.Run(string(format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			formatter, err := factory.NewFormatter(output.Config{
				Format:      format,
				Destination: path,
			})
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := formatter.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := formatter.Add(t.Context(), window); err != nil {
				t.Fatal(err)
			}

			if err := formatter.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(string(data), "0x1234") {
				t.Fatalf("address frame lost: %s", data)
			}

			if format == output.FormatCollapsed && string(data) != "0x1234 7\n" {
				t.Fatalf("weight changed: %s", data)
			}
		})
	}
}

func newPprofFormatter(t *testing.T, path string) output.Formatter {
	t.Helper()
	f, err := factory.NewFormatter(output.Config{
		Format:      output.FormatPprof,
		Destination: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

func pprofWindow(typ, unit string) *types.AggregationWindow {
	return &types.AggregationWindow{
		ProfileType: "profiler:" + typ + ":" + unit + ":cpu:nanoseconds",
		Aggregated: types.AggregatedProfile{
			TimeNanos:     100,
			DurationNanos: 20,
			Frames:        []types.ProfileFrame{{Name: "root"}, {Name: "leaf"}},
			Stacks:        [][]uint32{{0, 1}},
			Samples: []types.AggregatedSample{{
				UserStack: 1,
				Value:     7,
			}},
		},
	}
}

func TestLocalPprofRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		typ  string
		unit string
	}{
		{
			typ:  "cpu",
			unit: "nanoseconds",
		},
		{
			typ:  "memory",
			unit: "bytes",
		},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "local.pprof.gz")
			f := newPprofFormatter(t, path)
			w := pprofWindow(tc.typ, tc.unit)
			for _, start := range []int64{100, 110} {
				w.Aggregated.TimeNanos = start
				if err := f.Add(t.Context(), w); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("premature output: %v", err)
			}
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			if err := f.Complete(canceled); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
				t.Fatal("missing gzip header")
			}
			p, err := pprofprofile.ParseData(raw)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.SampleType) != 1 || p.SampleType[0].Unit != tc.unit || p.SampleType[0].Type != tc.typ ||
				p.TimeNanos != 100 || p.DurationNanos != 30 || len(p.Sample) != 1 || p.Sample[0].Value[0] != 14 {
				t.Fatalf("unexpected merged profile: %v", p)
			}
			locations := p.Sample[0].Location
			if len(locations) != 2 || locations[0].Line[0].Function.Name != "leaf" {
				t.Fatalf("unexpected stack: %v", locations)
			}
			cmd := exec.CommandContext(t.Context(), "go", "tool", "pprof", "-top", path)
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "leaf") {
				t.Fatalf("go tool pprof: %v: %s", err, out)
			}
		})
	}
}

func TestLocalPprofEmptyCollectCreatesNoFile(t *testing.T) {
	dir := t.TempDir()
	f := newPprofFormatter(t, dir)
	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("empty collection: %v, %v", files, err)
	}
}

func pprofStdout(t *testing.T, dst *os.File) output.Formatter {
	t.Helper()
	saved := os.Stdout
	os.Stdout = dst
	t.Cleanup(func() {
		os.Stdout = saved
		if err := dst.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	})
	f := newPprofFormatter(t, "stdout")
	if err := f.Add(t.Context(), pprofWindow("cpu", "nanoseconds")); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLocalPprofPipe(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	f := pprofStdout(t, writer)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.Complete(ctx); err != nil {
		t.Fatal(err)
	}
	// Only the caller closes stdout. The reader must then see a complete
	// profile followed by EOF, with no duplicate descriptor left open.
	if err := reader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	profile, err := pprofprofile.Parse(reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(profile.Sample) != 1 || profile.Sample[0].Value[0] != 7 {
		t.Fatalf("pipe profile: %v", profile)
	}
}

func TestLocalPprofBlockedStdout(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	f := pprofStdout(t, writer)
	size, err := unix.FcntlInt(writer.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(make([]byte, size)); err != nil {
		t.Fatal(err)
	}

	// Keep the read end open without consuming anything. Only break the
	// pipe as a last resort so a regression cannot hang the test suite.
	guard := time.AfterFunc(5*time.Second, func() { reader.Close() })
	defer guard.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := f.Complete(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked write: %v", err)
	}
	if !guard.Stop() {
		t.Fatal("blocked write required closing the reader")
	}
	if _, err := writer.Stat(); err != nil {
		t.Fatalf("formatter closed caller stdout: %v", err)
	}
}

func TestLocalPprofStdoutError(t *testing.T) {
	dst, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := pprofStdout(t, dst)
	if err := f.Complete(t.Context()); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("stdout write: %v", err)
	}
}
