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

package formatter_test

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/factory"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestFormatterCollapsedOutput(t *testing.T) {
	window := &types.AggregationWindow{
		ProfileName: "irqtracing",
		SampleTypes: []types.SampleType{{Type: "irq", Unit: "count"}},
		Aggregated: types.AggregatedProfile{
			Frames: []types.ProfileFrame{{Name: "source"}, {Name: "raise;net\nrx"}, {Name: "raise:net rx"}},
			Stacks: [][]uint32{{0, 1}, {0, 2}},
			Samples: []types.AggregatedSample{
				{UserStack: 1, Value: []int64{3}},
				{UserStack: 2, Value: []int64{2}},
			},
		},
	}
	destination := filepath.Join(t.TempDir(), "profile")
	formatter := createFormatter(t, output.Collapsed, destination)
	if err := formatter.Add(t.Context(), window); err != nil {
		t.Fatalf("Formatter.Add() error = %v", err)
	}

	if err := formatter.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := string(readDestination(t, destination)); got != "source;raise:net rx 5\n" {
		t.Fatalf("output = %q", got)
	}
}

func TestIODurationByFormat(t *testing.T) {
	for _, tc := range []struct {
		format output.Format
		want   string
	}{
		{output.Collapsed, "work 90000\n"},
		{output.Speedscope, "\"weights\":[90000]"},
		{output.ChromeTrace, "\"ts\":20,\"dur\":70"},
		{output.SVG, "work (30000 samples,"},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			f, err := factory.NewFormatter(profilefmt.Config{
				Format:      tc.format,
				Destination: path,
				Display:     &profilefmt.DisplayOptions{SampleTypes: []types.SampleType{types.IODuration}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })

			for _, values := range [][]int64{{2, 20000, 4096}, {1, 70000, 1024}} {
				w := sampleWindow(0, "work")
				w.ProfileName = profiling.ProfileNameIO
				w.SampleTypes = types.IOProfileSampleTypes()
				w.Aggregated.Samples[0].Value = values
				if err := f.Add(t.Context(), w); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			if got := string(readDestination(t, path)); !strings.Contains(got, tc.want) {
				t.Fatalf("missing %q in %s output", tc.want, tc.format)
			}
		})
	}
}

func TestFormatterFlameGraphOutput(t *testing.T) {
	for _, format := range []output.Format{output.FlameGraph, output.SVG} {
		t.Run(string(format), func(t *testing.T) {
			destination := filepath.Join(t.TempDir(), "profile")
			window := sampleWindow(3, "source", "raise_softirq_[k]")
			formatter := createFormatter(t, format, destination)
			if err := formatter.Add(t.Context(), window); err != nil {
				t.Fatalf("Formatter.Add() error = %v", err)
			}

			if err := formatter.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			if got := string(readDestination(t, destination)); !strings.Contains(got, "<svg") ||
				!strings.Contains(got, "raise_softirq_[k]") {
				t.Fatalf("output does not contain an SVG flame graph: %q", got)
			}
		})
	}
}

func TestSVGSingleMetric(t *testing.T) {
	path := filepath.Join(t.TempDir(), "primary.svg")
	w := sampleWindow(3, "work")
	f, err := factory.NewFormatter(profilefmt.Config{
		Format:      output.SVG,
		Destination: path,
		Display:     &profilefmt.DisplayOptions{SampleTypes: w.SampleTypes},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := f.Add(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readDestination(t, path)), "work (3 samples,") {
		t.Fatal("SVG view lost the selected sample type")
	}
}

func TestSVGViewErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancelAt int
	}{
		{name: "cancel first view", cancelAt: 1},
		{name: "write failure then cancellation", cancelAt: 2},
		{name: "write failure then missing metric"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dir := t.TempDir()
			w := sampleWindow(3, "work")
			w.Aggregated.LabelSets = [][]types.ProfileLabel{{types.ProfilePIDLabel(42)}}
			w.Aggregated.Samples[0].LabelSet = 1
			views := []types.SampleType{w.SampleTypes[0], w.SampleTypes[0]}
			if tc.cancelAt == 0 {
				views[1] = types.SampleType{Type: "cpu", Unit: "nanoseconds"}
			}
			calls := 0
			f, err := factory.NewFormatter(profilefmt.Config{
				Format:      output.SVG,
				Destination: dir,
				Display: &profilefmt.DisplayOptions{
					SampleTypes: views,
					SVGLabels: func(_ types.SampleType, labels []types.ProfileLabel) []types.ProfileLabel {
						calls++
						if calls == tc.cancelAt {
							cancel()
						}
						return labels
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			if err := f.Add(ctx, w); err != nil {
				t.Fatal(err)
			}
			if tc.cancelAt != 1 {
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
			}
			err = f.Complete(ctx)
			if tc.cancelAt == 1 {
				//nolint:errorlint // The formatter must return a lone cancellation unwrapped.
				if err != context.Canceled || calls != 1 {
					t.Fatalf("Complete() = %v, label callbacks = %d", err, calls)
				}
				return
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing first write failure: %v", err)
			}
			if tc.cancelAt == 2 && !errors.Is(err, context.Canceled) {
				t.Fatalf("missing cancellation: %v", err)
			}
			if tc.cancelAt == 0 && !strings.Contains(err.Error(), "no sample type") {
				t.Fatalf("missing metric selection error: %v", err)
			}
		})
	}
}

func TestFormatterJSONOutput(t *testing.T) {
	window := &types.AggregationWindow{
		ProfileName:    "process_cpu",
		SampleTypes:    []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		DroppedSamples: map[string]uint64{types.DropReasonCollection: 3},
	}
	destination := filepath.Join(t.TempDir(), "profile")
	formatter := createFormatter(t, output.JSON, destination)
	if err := formatter.Add(t.Context(), window); err != nil {
		t.Fatal(err)
	}

	var got types.ProfilingWindow
	if err := json.Unmarshal(readDestination(t, destination), &got); err != nil {
		t.Fatal(err)
	}

	if got.DroppedSamples[types.DropReasonCollection] != 3 {
		t.Fatalf("window = %+v", got)
	}
}

func TestFormatterCombinesWindows(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "profile")
	formatter := createFormatter(t, output.Collapsed, destination)
	window := sampleWindow(7, "work")
	for range 2 {
		if err := formatter.Add(t.Context(), window); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("output finalized before Complete")
	}

	if err := formatter.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}

	if string(readDestination(t, destination)) != "work 14\n" {
		t.Fatalf("output=%q", string(readDestination(t, destination)))
	}
}

func TestFormatterJSONConversionFailurePreservesOutput(t *testing.T) {
	const previous = "previous result\n"
	invalid := &types.AggregationWindow{ProfileName: "invalid"}

	for _, kind := range []string{"existing", "absent", "directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "profile.json")
			switch kind {
			case "existing":
				if err := os.WriteFile(path, []byte(previous), 0o600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				path = dir
			}

			formatter := createFormatter(t, output.JSON, path)
			if err := formatter.Add(t.Context(), invalid); err == nil {
				t.Fatal("Add() error = nil, want conversion failure")
			}

			switch kind {
			case "existing":
				if got := string(readDestination(t, path)); got != previous {
					t.Fatalf("previous result = %q, want %q", got, previous)
				}
			case "absent":
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("conversion failure left output file: %v", err)
				}
			case "directory":
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("conversion failure created %d output files", len(entries))
				}
			}
		})
	}
}

func TestFormatterCancellationDoesNotCreateFile(t *testing.T) {
	for _, format := range []output.Format{
		output.Collapsed,
		output.SVG,
		output.JSON,
		output.Speedscope,
		output.ChromeTrace,
	} {
		t.Run(string(format), func(t *testing.T) {
			for _, operation := range []string{"add", "complete"} {
				t.Run(operation, func(t *testing.T) {
					destination := filepath.Join(t.TempDir(), "profile")
					formatter := createFormatter(t, format, destination)
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					var err error
					if operation == "add" {
						err = formatter.Add(ctx, &types.AggregationWindow{
							ProfileName: "process_cpu",
							SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
						})
					} else {
						err = formatter.Complete(ctx)
					}

					//nolint:errorlint // Verify the exact Formatter cancellation contract.
					if err != context.Canceled {
						t.Fatalf("%s error = %v", operation, err)
					}

					if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("canceled output created a file")
					}
				})
			}
		})
	}
}

func createFormatter(t *testing.T, format output.Format, destination string) profilefmt.Formatter {
	t.Helper()
	formatter, err := factory.NewFormatter(profilefmt.Config{
		Format:      format,
		Destination: destination,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := formatter.Close(); err != nil {
			t.Error(err)
		}
	})

	return formatter
}

func readDestination(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestFormatterEmptyCollectionDoesNotCreateFile(t *testing.T) {
	for _, format := range []output.Format{output.Collapsed, output.SVG, output.JSON} {
		t.Run(string(format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			formatter := createFormatter(t, format, path)
			if err := formatter.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("empty output created a file: %v", err)
			}
		})
	}
}

func TestFormatterStandardOutputIsNotClosed(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}

	defer file.Close()
	previous := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = previous }()
	formatter, err := factory.NewFormatter(profilefmt.Config{
		Format:      output.JSON,
		Destination: "stdout",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := formatter.Add(t.Context(), &types.AggregationWindow{
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := formatter.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := formatter.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := file.WriteString("still open"); err != nil {
		t.Fatal(err)
	}
}

func TestFormatterOwnsAccumulatedValues(t *testing.T) {
	for _, format := range []output.Format{"", output.SVG} {
		t.Run(string(format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			f := createFormatter(t, format, path)
			window := sampleWindow(4096, "original")
			if err := f.Add(t.Context(), window); err != nil {
				t.Fatal(err)
			}

			window.Aggregated.Frames[0].Name = "mutated"
			window.Aggregated.Samples[0].Value[0] = 1
			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			got := string(readDestination(t, path))
			if !strings.Contains(got, "original") || strings.Contains(got, "mutated") {
				t.Fatalf("retained caller data: %s", got)
			}

			if format == "" && got != "original 4096\n" {
				t.Fatalf("stack weight changed: %q", got)
			}
		})
	}
}

func sampleWindow(value int64, names ...string) *types.AggregationWindow {
	frames := make([]types.ProfileFrame, len(names))
	stack := make([]uint32, len(names))
	for i, name := range names {
		frames[i] = types.ProfileFrame{Name: name}
		stack[i] = uint32(i)
	}

	return &types.AggregationWindow{
		ProfileName: "irqtracing",
		SampleTypes: []types.SampleType{{Type: "irq", Unit: "count"}},
		Aggregated: types.AggregatedProfile{
			Frames:  frames,
			Stacks:  [][]uint32{stack},
			Samples: []types.AggregatedSample{{UserStack: 1, Value: []int64{value}}},
		},
	}
}

func TestSummaryFormattersAccumulateSignedFullIdentities(t *testing.T) {
	for _, format := range []output.Format{output.Collapsed, output.SVG, output.Speedscope} {
		t.Run(string(format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			f := createFormatter(t, format, path)
			for _, value := range []int64{-4096, 8192, -4096} {
				w := sampleWindow(value, "work")
				if err := f.Add(t.Context(), w); err != nil {
					t.Fatal(err)
				}
			}
			// Identical display names with different source locations must not cancel
			// before negative results are clamped at completion.
			w := sampleWindow(8192, "other")
			w.Aggregated.Frames[0].File = "positive.go"
			if err := f.Add(t.Context(), w); err != nil {
				t.Fatal(err)
			}

			w.Aggregated.Frames[0].File = "negative.go"
			w.Aggregated.Samples[0].Value = []int64{-4096}
			if err := f.Add(t.Context(), w); err != nil {
				t.Fatal(err)
			}

			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("published before Complete")
			}

			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			data := string(readDestination(t, path))
			switch format {
			case output.Collapsed:
				if data != "other 8192\n" {
					t.Fatalf("weights: %q", data)
				}
			case output.SVG:
				if !strings.Contains(data, "8192") {
					t.Fatal("live weight missing")
				}
			case output.Speedscope:
				var result struct {
					Profiles []struct {
						EndValue int64 `json:"endValue"`
					} `json:"profiles"`
				}

				if err := json.Unmarshal([]byte(data), &result); err != nil {
					t.Fatal(err)
				}

				if len(result.Profiles) != 1 || result.Profiles[0].EndValue != 8192 {
					t.Fatalf("weights: %+v", result)
				}
			}
		})
	}
}

func TestSummaryFormattersPublishCanceledSamples(t *testing.T) {
	for _, format := range []output.Format{output.Collapsed, output.SVG, output.Speedscope} {
		t.Run(string(format), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "profile")
			f := createFormatter(t, format, path)
			for _, value := range []int64{4096, -4096} {
				if err := f.Add(t.Context(), sampleWindow(value, "work")); err != nil {
					t.Fatal(err)
				}
			}

			if err := f.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}

			if _, err := os.Stat(path); err != nil {
				t.Fatalf("zero result missing: %v", err)
			}
		})
	}
}

func TestSVGCancelingDeepStacksDoesNotIncreaseHeight(t *testing.T) {
	var heights []int
	for _, canceled := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "profile.svg")
		f := createFormatter(t, output.SVG, path)
		if canceled {
			for _, value := range []int64{7, -7} {
				if err := f.Add(t.Context(), sampleWindow(value, "root", "deep", "leaf")); err != nil {
					t.Fatal(err)
				}
			}
		}

		if err := f.Add(t.Context(), sampleWindow(1, "other")); err != nil {
			t.Fatal(err)
		}

		if err := f.Complete(t.Context()); err != nil {
			t.Fatal(err)
		}

		data := readDestination(t, path)
		var svg struct {
			Height int `xml:"height,attr"`
		}
		if err := xml.Unmarshal(data, &svg); err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(data), `data-title="deep`) {
			t.Fatal("canceled stack rendered")
		}

		heights = append(heights, svg.Height)
	}

	if heights[0] == 0 || heights[0] != heights[1] {
		t.Fatalf("canceled stack changed height: %v", heights)
	}
}
