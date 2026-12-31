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
	"encoding/json"
	"encoding/xml"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/chrometrace"
	"github.com/ccfos/huatuo/internal/profiling/formatter/collapsed"
	"github.com/ccfos/huatuo/internal/profiling/formatter/factory"
	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
	jsonoutput "github.com/ccfos/huatuo/internal/profiling/formatter/json"
	"github.com/ccfos/huatuo/internal/profiling/formatter/remotestore"
	"github.com/ccfos/huatuo/internal/profiling/formatter/speedscope"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestNewFormatterFormats(t *testing.T) {
	for _, tc := range []struct {
		format output.Format
		name   output.Format
		suffix string
	}{
		{
			format: "",
			name:   output.Collapsed,
			suffix: ".folded",
		},
		{
			format: output.Collapsed,
			name:   output.Collapsed,
			suffix: ".folded",
		},
		{
			format: output.FlameGraph,
			name:   output.SVG,
			suffix: ".svg",
		},
		{
			format: output.SVG,
			name:   output.SVG,
			suffix: ".svg",
		},
		{
			format: output.JSON,
			name:   output.JSON,
			suffix: ".json",
		},
		{
			format: output.Speedscope,
			name:   output.Speedscope,
			suffix: ".speedscope.json",
		},
		{
			format: output.ChromeTrace,
			name:   output.ChromeTrace,
			suffix: ".chrometrace.json",
		},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			dir := t.TempDir()
			f, err := factory.NewFormatter(profilefmt.Config{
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
				ProfileName: "process_cpu",
				SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
				Aggregated: types.AggregatedProfile{
					Frames: []types.ProfileFrame{{Name: "root"}},
					Stacks: [][]uint32{{0}},
					Samples: []types.AggregatedSample{{
						UserStack: 1,
						Value:     []int64{1},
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

func renderSVG(t *testing.T, window *types.AggregationWindow) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "profile.svg")
	f, err := factory.NewFormatter(profilefmt.Config{Format: output.SVG, Destination: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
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
	return string(data)
}

func TestRenderKeepsSymbolsOutOfJavaScript(t *testing.T) {
	symbol := `');alert(1);//<script>alert(2)</script>`
	window := &types.AggregationWindow{
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		Aggregated: types.AggregatedProfile{
			Frames: []types.ProfileFrame{{Name: "root"}, {Name: symbol}},
			Stacks: [][]uint32{{0, 1}},
			Samples: []types.AggregatedSample{{
				UserStack: 1,
				Value:     []int64{1},
			}},
		},
	}
	content := renderSVG(t, window)
	if strings.Contains(content, `onmouseover="s('`) ||
		strings.Contains(content, "<script>alert(2)</script>") {
		t.Fatalf("SVG embeds an untrusted symbol as executable markup: %s", content)
	}

	if !strings.Contains(content, `data-title="`) ||
		!strings.Contains(content, "&lt;script&gt;alert(2)&lt;/script&gt;") {
		t.Fatalf("SVG does not preserve the escaped symbol as data: %s", content)
	}
}

func TestSourceFrameWeights(t *testing.T) {
	window := &types.AggregationWindow{
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		Aggregated: types.AggregatedProfile{
			Frames: []types.ProfileFrame{
				{
					Name: "foo",
					File: "a b.c",
					Line: 8,
				},
				{
					Name: "foo a",
					File: "b.c",
					Line: 8,
				},
				{Name: "foo"},
				{
					Name: "foo",
					File: "a b.c",
					Line: 9,
				},
				{
					Name: "schedule/+1 [kernel]",
					File: "core.c",
					Line: 100,
				},
				{
					Name: "schedule/+2 [kernel]",
					File: "core.c",
					Line: 100,
				},
			},
			Stacks: [][]uint32{{0}, {1}, {2}, {3}, {4}, {5}},
			Samples: []types.AggregatedSample{
				{
					UserStack: 1,
					Value:     []int64{2},
				},
				{
					UserStack: 2,
					Value:     []int64{3},
				},
				{
					UserStack: 3,
					Value:     []int64{5},
				},
				{
					UserStack: 4,
					Value:     []int64{7},
				},
				{
					UserStack: 1,
					Value:     []int64{11},
				},
				{
					KernelStack: 5,
					Value:       []int64{2},
				},
				{
					KernelStack: 6,
					Value:       []int64{2},
				},
			},
		},
	}
	content := renderSVG(t, window)
	for _, title := range []string{
		"foo &#34;a b.c&#34;:8 (13 samples, ",
		"foo a b.c:8 (3 samples, ",
		"foo (5 samples, ",
		"foo &#34;a b.c&#34;:9 (7 samples, ",
		"schedule_[k] core.c:100 (4 samples, ",
	} {
		if strings.Count(content, "<title>"+title) != 1 {
			t.Errorf("expected one SVG frame starting with %q", title)
		}
	}
}

func TestSubpackageConstructors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		newFormatter func(profilefmt.Config) (profilefmt.Formatter, error)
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
			if f, err := tc.newFormatter(profilefmt.Config{}); err == nil || f != nil {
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

			f, err := tc.newFormatter(profilefmt.Config{
				Destination:  path,
				TracerTaskID: "test",
				ToolName:     "profiler",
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
	f, err := factory.NewFormatter(profilefmt.Config{
		Format:      output.ChromeTrace,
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
			ProfileName: "process_cpu",
			SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
			Aggregated: types.AggregatedProfile{
				Frames:  []types.ProfileFrame{{Name: "root"}},
				Stacks:  [][]uint32{{0}},
				Samples: []types.AggregatedSample{{UserStack: 1, Value: []int64{value}}},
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
	f, err := factory.NewFormatter(profilefmt.Config{
		Format:      output.ChromeTrace,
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
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		Aggregated: types.AggregatedProfile{
			Frames:  []types.ProfileFrame{{Name: "root"}},
			Stacks:  [][]uint32{{0}},
			Samples: []types.AggregatedSample{{UserStack: 1, Value: []int64{-1000}}},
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
	f, err := factory.NewFormatter(profilefmt.Config{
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
	f, err := factory.NewFormatter(profilefmt.Config{
		Format:       output.Stream,
		Destination:  path,
		TracerTaskID: "test",
		ToolName:     "profiler",
	})
	if err != nil {
		t.Fatal(err)
	}

	if f.Name() != output.Stream {
		t.Fatalf("remote formatter name = %q", f.Name())
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFormattersPreserveUnsymbolizedStack(t *testing.T) {
	window := &types.AggregationWindow{
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		Aggregated: types.AggregatedProfile{
			Frames: []types.ProfileFrame{{Name: "0x1234"}},
			Stacks: [][]uint32{{0}},
			Samples: []types.AggregatedSample{{
				UserStack: 1,
				Value:     []int64{7},
			}},
		},
	}
	for _, format := range []output.Format{
		output.Collapsed, output.SVG, output.Speedscope, output.ChromeTrace,
	} {
		t.Run(string(format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			formatter, err := factory.NewFormatter(profilefmt.Config{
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

			if format == output.Collapsed && string(data) != "0x1234 7\n" {
				t.Fatalf("weight changed: %s", data)
			}
		})
	}
}

// Preserve the profile-wide scale when a parent owns samples not belonging to
// any child. Verify the public SVG output, including absolute sibling offsets.
func TestRenderSelfSamples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.svg")
	f, err := factory.NewFormatter(profilefmt.Config{
		Format:      output.SVG,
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

	window := &types.AggregationWindow{
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		Aggregated: types.AggregatedProfile{
			Frames: []types.ProfileFrame{{Name: "a"}, {Name: "child"}, {Name: "leaf"}, {Name: "sibling"}, {Name: "b"}},
			Stacks: [][]uint32{{0}, {0, 1}, {0, 1, 2}, {0, 3}, {4}},
			Samples: []types.AggregatedSample{
				{
					UserStack: 1,
					Value:     []int64{40},
				},
				{
					UserStack: 2,
					Value:     []int64{20},
				},
				{
					UserStack: 3,
					Value:     []int64{10},
				},
				{
					UserStack: 4,
					Value:     []int64{10},
				},
				{
					UserStack: 5,
					Value:     []int64{20},
				},
			},
		},
	}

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

	var document struct {
		Frames []struct {
			Title string `xml:"title"`
			Rect  struct {
				X     float64 `xml:"x,attr"`
				Width float64 `xml:"width,attr"`
			} `xml:"rect"`
		} `xml:"g"`
	}
	if err := xml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}

	want := map[string][2]float64{
		"a (80 samples, 80.00%)":       {10, 944},
		"child (30 samples, 30.00%)":   {10, 354},
		"leaf (10 samples, 10.00%)":    {10, 118},
		"sibling (10 samples, 10.00%)": {364, 118},
		"b (20 samples, 20.00%)":       {954, 236},
	}
	for _, fr := range document.Frames {
		if dimensions, ok := want[fr.Title]; ok {
			if fr.Rect.X != dimensions[0] || fr.Rect.Width != dimensions[1] {
				t.Errorf("%s: got x=%g, width=%g; want %v", fr.Title, fr.Rect.X, fr.Rect.Width, dimensions)
			}
			delete(want, fr.Title)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing frames: %v", want)
	}
}
