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

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/factory"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

func testBatch(value int64) *SampleBatch {
	return &SampleBatch{Samples: []aggregation.Sample{{Value: []int64{value}}}}
}

func pipelineConfig(f profilefmt.Formatter) *PipelineConfig {
	return &PipelineConfig{
		AggregationConfig: AggregationConfig{
			ProfileName: "irqtracing",
			SampleTypes: []types.SampleType{{Type: "irq", Unit: "count"}},
		},
		AggregationMode: AggregationModeOneShot,
		Formatter:       f,
	}
}

type captureOutput struct {
	name         output.Format
	windows      []*types.AggregationWindow
	completions  int
	closes       int
	err          error
	contextCheck func(context.Context)
}

func (f *captureOutput) Name() output.Format { return f.name }

func (f *captureOutput) Add(ctx context.Context, w *types.AggregationWindow) error {
	if f.contextCheck != nil {
		f.contextCheck(ctx)
	}

	f.windows = append(f.windows, w)

	return f.err
}
func (f *captureOutput) Complete(context.Context) error { f.completions++; return nil }
func (f *captureOutput) Close() error                   { f.closes++; return nil }

func TestNewPipelineConfig(t *testing.T) {
	for _, mode := range []AggregationMode{AggregationModeStreaming, AggregationModeOneShot} {
		cfg := pipelineConfig(&captureOutput{})
		cfg.AggregationMode = mode
		cfg.TracerTaskID = "task-123"
		p := NewPipeline(cfg)
		invalidInterval := p.aggregationInterval != defaultAggregationInterval || cfg.AggregationInterval != 0
		invalidMode := p.aggregationMode != mode
		invalidTaskID := p.tracerTaskID != cfg.TracerTaskID
		if invalidInterval || invalidMode || invalidTaskID || cap(p.queue) != pipelineQueueCapacity {
			t.Fatal("configuration changed")
		}
	}

	if p := NewPipeline(&PipelineConfig{}); p.tracerTaskID != "" {
		t.Fatal("pipeline generated a second task identity")
	}
}

func TestOnCPUHitTimeGrouping(t *testing.T) {
	for _, format := range []output.Format{output.Stream, output.JSON, output.Collapsed, output.SVG, output.ChromeTrace, output.Speedscope, output.TUI} {
		t.Run(string(format), func(t *testing.T) {
			f := &captureOutput{name: format}
			cfg := pipelineConfig(f)
			cfg.ProfileName = profiling.ProfileNameCPU
			cfg.SampleTypes = []types.SampleType{profiling.CPUTime}
			p := NewPipeline(cfg)
			for _, ms := range []int64{100, 110} {
				batch := testBatch(1)
				batch.Samples[0].Labels = []types.ProfileLabel{
					{Name: types.ProfileLabelTimestampMS, Kind: types.ProfileLabelNumber, NumberValue: ms},
					types.ProfileCPULabel(0),
				}
				if err := p.Enqueue(t.Context(), batch); err != nil {
					t.Fatal(err)
				}
			}
			p.Close()
			if err := p.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(f.windows) != 1 {
				t.Fatalf("got %d windows, want 1", len(f.windows))
			}
			a := &f.windows[0].Aggregated
			if format == output.Stream || format == output.JSON {
				if len(a.Samples) != 2 || len(a.LabelSets) != 2 {
					t.Fatalf("lost distinct hits: %+v", a)
				}
				for i, ms := range []int64{100, 110} {
					if a.LabelSets[i][0].Name != types.ProfileLabelTimestampMS || a.LabelSets[i][0].NumberValue != ms {
						t.Fatalf("unexpected labels: %v", a.LabelSets)
					}
				}
			} else if len(a.Samples) != 1 || a.Samples[0].Value[0] != 2 || len(a.LabelSets) != 1 ||
				!slices.Equal(a.LabelSets[0], []types.ProfileLabel{types.ProfileCPULabel(0)}) {
				t.Fatalf("expected one combined stack on CPU 0: %+v", a)
			}
		})
	}
}

func TestPipelineRunDrainsAcceptedRecords(t *testing.T) {
	f := &captureOutput{}
	p := NewPipeline(pipelineConfig(f))
	for range 2 {
		if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
			t.Fatal(err)
		}
	}

	p.Close()

	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	if len(f.windows) != 1 || f.windows[0].Aggregated.Samples[0].Value[0] != 2 {
		t.Fatalf("windows=%v", f.windows)
	}
}

func TestPipelineEnqueueFullQueue(t *testing.T) {
	for _, mode := range []AggregationMode{AggregationModeStreaming, AggregationModeOneShot} {
		name := map[AggregationMode]string{
			AggregationModeStreaming: "streaming",
			AggregationModeOneShot:   "one shot",
		}[mode]
		t.Run(name, func(t *testing.T) {
			f := &captureOutput{}
			cfg := pipelineConfig(f)
			cfg.AggregationMode = mode
			p := NewPipeline(cfg)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			// Delay the consumer so the next delivery must wait for queue space.
			for range cap(p.queue) {
				if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
					t.Fatal(err)
				}
			}

			enqueued := make(chan error, 1)
			go func() {
				enqueued <- p.Enqueue(ctx, testBatch(7))
				close(enqueued)
			}()
			defer func() { cancel(); <-enqueued }()
			select {
			case err := <-enqueued:
				t.Fatalf("full queue delivery returned before consumption: %v", err)
			case <-time.After(20 * time.Millisecond):
			}

			done := make(chan error, 1)
			go func() {
				done <- p.Run(ctx)
				close(done)
			}()
			defer func() { cancel(); <-done }()
			if err := <-enqueued; err != nil {
				t.Fatal(err)
			}

			p.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			var total int64
			for _, w := range f.windows {
				for i := range w.Aggregated.Samples {
					total += w.Aggregated.Samples[i].Value[0]
				}
			}

			if want := int64(cap(p.queue)) + 7; total != want {
				t.Fatalf("delivered weight = %d, want %d", total, want)
			}
		})
	}
}

func TestPipelineEnqueueFullQueueDeadline(t *testing.T) {
	p := NewPipeline(pipelineConfig(&captureOutput{}))
	for range cap(p.queue) {
		if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	batch := testBatch(7)
	if err := p.Enqueue(ctx, batch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Enqueue() = %v, want deadline exceeded", err)
	}

	if len(p.queue) != cap(p.queue) || batch.Samples[0].Value[0] != 7 {
		t.Fatal("canceled delivery changed the queue or rejected batch")
	}
}

func TestPipelineEnqueueRequiresActiveContext(t *testing.T) {
	p := NewPipeline(pipelineConfig(&captureOutput{}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.Enqueue(ctx, testBatch(1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Enqueue() = %v, want cancellation", err)
	}
	p.Close()
	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineReturnsFinalOutputFailure(t *testing.T) {
	failure := errors.New("store unavailable")
	f := &captureOutput{err: failure}
	p := NewPipeline(pipelineConfig(f))
	if err := p.Enqueue(t.Context(), testBatch(3)); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if err := p.Run(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("Run() = %v, want output failure", err)
	}
	if len(f.windows) != 1 || f.completions != 0 {
		t.Fatalf("windows=%d completions=%d", len(f.windows), f.completions)
	}
}

func TestPipelineCancellationDoesNotExport(t *testing.T) {
	f := &captureOutput{}
	p := NewPipeline(pipelineConfig(f))
	if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p.Close()
	if err := p.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(f.windows) != 0 || f.completions != 0 {
		t.Fatal("canceled pipeline exported output")
	}
}

func TestPipelineOneShotDrainsBatchAndWritesOneWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	f := testFormatter(t, output.JSON, path)
	p := NewPipeline(pipelineConfig(f))
	if err := p.Enqueue(t.Context(), testBatch(9)); err != nil {
		t.Fatal(err)
	}

	p.Close()

	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := f.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}

	var got types.ProfilingWindow
	if err := json.Unmarshal(readOutput(t, path), &got); err != nil {
		t.Fatal(err)
	}

	if got.Profile.Sample[0].Value[0] != 9 {
		t.Fatal(got.Profile)
	}
}

func TestPipelinePeriodicWindowKeepsRecordsArrivingDuringExport(t *testing.T) {
	f := &blockingOutput{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	cfg := pipelineConfig(f)
	cfg.AggregationMode = AggregationModeStreaming
	cfg.AggregationInterval = time.Millisecond
	p := NewPipeline(cfg)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
		t.Fatal(err)
	}

	select {
	case <-f.entered:
	case <-time.After(time.Second):
		t.Fatal("output did not start")
	}

	if err := p.Enqueue(t.Context(), testBatch(2)); err != nil {
		t.Fatal(err)
	}

	close(f.release)
	p.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if f.total != 3 {
		t.Fatalf("total=%d", f.total)
	}
}

func TestPipelineReportsDroppedSamples(t *testing.T) {
	for _, tc := range []struct {
		name       string
		collection uint64
	}{{
		name:       "no loss",
		collection: 0,
	}, {
		name:       "collection",
		collection: 3,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &captureOutput{}
			p := NewPipeline(pipelineConfig(f))
			batch := testBatch(1)
			batch.DroppedSamples = map[string]uint64{types.DropReasonCollection: tc.collection}
			if err := p.Enqueue(t.Context(), batch); err != nil {
				t.Fatal(err)
			}

			p.Close()

			if err := p.Run(t.Context()); err != nil {
				t.Fatal(err)
			}

			got := f.windows[0].DroppedSamples
			if got[types.DropReasonCollection] != tc.collection {
				t.Fatal(got)
			}
		})
	}
}

func TestPipelineFinalSnapshotUsesRuntimeContext(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, "task")
	f := &captureOutput{contextCheck: func(ctx context.Context) {
		if ctx.Err() != nil || ctx.Value(key{}) != "task" {
			t.Error("delivery lost context")
		}
	}}
	p := NewPipeline(pipelineConfig(f))
	if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
		t.Fatal(err)
	}

	p.Close()

	if err := p.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineOwnsAggregationTime(t *testing.T) {
	for _, mode := range []AggregationMode{AggregationModeStreaming, AggregationModeOneShot} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			f := &captureOutput{}
			cfg := pipelineConfig(f)
			cfg.AggregationMode = mode
			p := NewPipeline(cfg)
			for range 2 {
				start := time.Now()
				if err := p.consumeBatch(t.Context(), queuedBatch{
					batch:      testBatch(1),
					enqueuedAt: start,
				}); err != nil {
					t.Fatal(err)
				}

				end := start.Add(time.Second)
				if err := p.snapshot(t.Context(), end); err != nil {
					t.Fatal(err)
				}

				w := f.windows[len(f.windows)-1]
				invalidStart := w.Aggregated.TimeNanos != start.UnixNano()
				invalidDuration := w.Aggregated.DurationNanos != int64(time.Second)
				if invalidStart || invalidDuration || !p.windowStart.IsZero() {
					t.Fatal("window interval was not sealed/reset")
				}
			}
		})
	}
}

func TestPipelineLeavesFormatterCompletionToCaller(t *testing.T) {
	f := &captureOutput{}
	p := NewPipeline(pipelineConfig(f))
	if err := p.Enqueue(t.Context(), testBatch(1)); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.windows) != 1 || f.completions != 0 || f.closes != 0 {
		t.Fatalf("windows=%d completions=%d closes=%d", len(f.windows), f.completions, f.closes)
	}
}

func testFormatter(t *testing.T, format output.Format, destination string) profilefmt.Formatter {
	t.Helper()
	formatter, err := factory.NewFormatter(profilefmt.Config{
		Format:       format,
		Destination:  destination,
		TracerTaskID: "task",
		ToolName:     "test",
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

func readOutput(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestPipelineCapturesConfiguration(t *testing.T) {
	cfg := &PipelineConfig{AggregationConfig: AggregationConfig{
		ContainerID: "original-container",
		ProfileName: "process_cpu",
		SampleTypes: []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
	}}
	p := NewPipeline(cfg)
	cfg.ContainerID = "changed"
	p.aggregator.Drain()
	if p.containerID != "original-container" {
		t.Fatal(p.containerID)
	}
}

func TestSoftIRQWindowUsesCommonProfileAndQuality(t *testing.T) {
	f := &captureOutput{}
	p := NewPipeline(&PipelineConfig{
		AggregationConfig: AggregationConfig{
			ContainerID: "irq-container",
			ProfileName: "irqtracing",
			SampleTypes: []types.SampleType{{Type: "irq", Unit: "count"}},
		},
		AggregationMode: AggregationModeOneShot,
		Formatter:       f,
	})
	if err := p.Enqueue(t.Context(), &SampleBatch{
		Samples: []aggregation.Sample{{
			UserFrames: frames("raise"),
			Labels:     []types.ProfileLabel{types.ProfileCPULabel(2), types.ProfileStringLabel("irq_context", "source")},
			Value:      []int64{7},
		}},
		DroppedSamples: map[string]uint64{types.DropReasonCollection: 3},
	}); err != nil {
		t.Fatal(err)
	}

	p.Close()

	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}

	w := f.windows[0]
	want := types.SampleType{
		Type: "irq",
		Unit: "count",
	}
	if len(w.SampleTypes) != 1 || w.SampleTypes[0] != want || len(w.Aggregated.Samples[0].Value) != 1 {
		t.Fatalf("unexpected IRQ sample types %v and values %v", w.SampleTypes, w.Aggregated.Samples[0].Value)
	}

	incorrectContainer := w.ContainerID != "irq-container"
	incorrectDrops := w.DroppedSamples[types.DropReasonCollection] != 3
	incorrectValue := w.Aggregated.Samples[0].Value[0] != 7
	if incorrectContainer || incorrectDrops || incorrectValue {
		t.Fatal(w)
	}

	if !slices.Contains(w.Aggregated.LabelSets[0], types.ProfileCPULabel(2)) {
		t.Fatal(w)
	}
}

func frames(names ...string) []types.ProfileFrame {
	result := make([]types.ProfileFrame, len(names))
	for i, name := range names {
		result[i].Name = name
	}

	return result
}

func TestPipelineReturnsAggregationFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		samples []aggregation.Sample
	}{
		{
			name: "overflow",
			samples: []aggregation.Sample{
				{Value: []int64{math.MaxInt64}},
				{Value: []int64{1}},
				{Value: []int64{-1}},
			},
		},
		{
			name: "invalid labels",
			samples: []aggregation.Sample{
				{Labels: []types.ProfileLabel{{Name: "invalid"}}, Value: []int64{0}},
				{Value: []int64{1}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &captureOutput{}
			p := NewPipeline(pipelineConfig(f))
			if err := p.Enqueue(t.Context(), &SampleBatch{Samples: tc.samples}); err != nil {
				t.Fatal(err)
			}
			p.Close()
			if err := p.Run(t.Context()); err == nil {
				t.Fatal("Run succeeded after aggregation failure")
			}
			if len(f.windows) != 0 || f.completions != 0 {
				t.Fatal("failed pipeline exported output")
			}
		})
	}
}

func TestPipelineSnapshotTransfersDroppedSamples(t *testing.T) {
	f := &captureOutput{}
	p := NewPipeline(pipelineConfig(f))
	for _, dropped := range []uint64{3, 5} {
		start := time.Now()
		if err := p.consumeBatch(t.Context(), queuedBatch{
			batch: &SampleBatch{
				DroppedSamples: map[string]uint64{types.DropReasonCollection: dropped},
			},
			enqueuedAt: start,
		}); err != nil {
			t.Fatal(err)
		}

		if err := p.snapshot(t.Context(), start.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	if len(f.windows) != 2 || f.windows[0].DroppedSamples[types.DropReasonCollection] != 3 ||
		f.windows[1].DroppedSamples[types.DropReasonCollection] != 5 {
		t.Fatalf("windows share dropped sample state: %+v", f.windows)
	}

	if err := p.snapshot(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}

	if len(f.windows) != 2 {
		t.Fatal("empty window was exported")
	}
}

func TestPipelineSnapshotRetainsPhysicalUsage(t *testing.T) {
	for _, format := range []output.Format{output.Stream, output.JSON} {
		t.Run(string(format), func(t *testing.T) {
			f := &captureOutput{name: format}
			cfg := pipelineConfig(f)
			cfg.ProfileName = "memory"
			cfg.SampleTypes = []types.SampleType{{Type: "physical_usage", Unit: "bytes"}}
			p := NewPipeline(cfg)
			end := time.Unix(100, 0)
			deltas := []int64{8192, 0, -4096, -4096, -4096, 4096}
			totals := []int64{8192, 8192, 4096, 0, 0, 0}
			for i, delta := range deltas {
				if err := p.consumeBatch(t.Context(), queuedBatch{
					batch:      testBatch(delta),
					enqueuedAt: end,
				}); err != nil {
					t.Fatal(err)
				}

				end = end.Add(time.Second)
				if err := p.snapshot(t.Context(), end); err != nil {
					t.Fatal(err)
				}

				got := &f.windows[i].Aggregated
				want := delta
				if format == output.Stream {
					want = totals[i]
					if got.TimeNanos != end.UnixNano() || got.DurationNanos != 0 {
						t.Fatal("retained result is not timestamped at observation")
					}
				}

				if got.Samples[0].Value[0] != want {
					t.Fatalf("window %d value=%d, want %d", i, got.Samples[0].Value[0], want)
				}
			}

			if f.windows[0].Aggregated.Samples[0].Value[0] != 8192 {
				t.Fatal("later windows mutated earlier output")
			}

			if err := p.snapshot(t.Context(), end.Add(time.Second)); err != nil {
				t.Fatal(err)
			}

			wantWindows := len(deltas)
			if format == output.Stream {
				wantWindows++
			}

			if len(f.windows) != wantWindows {
				t.Fatalf("idle windows=%d, want %d", len(f.windows), wantWindows)
			}
			seen := make(map[string]bool)
			for i, w := range f.windows {
				if format == output.Stream {
					if w.TracerID == "" || seen[w.TracerID] {
						t.Fatalf("remote window %d has missing or repeated tracer_id %q", i, w.TracerID)
					}
					seen[w.TracerID] = true
				} else if w.TracerID != "" {
					t.Fatalf("local window %d has tracer_id %q", i, w.TracerID)
				}
			}
		})
	}
}

func TestPipelineSnapshotEmitsInitialZeroAndRejectsLoss(t *testing.T) {
	f := &captureOutput{name: output.Stream}
	cfg := pipelineConfig(f)
	cfg.ProfileName = "memory"
	cfg.SampleTypes = []types.SampleType{{Type: "physical_usage", Unit: "bytes"}}
	p := NewPipeline(cfg)
	if err := p.snapshot(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}

	if len(f.windows) != 1 || len(f.windows[0].Aggregated.Samples) != 0 {
		t.Fatal("initial zero state missing")
	}

	p.droppedSamples = map[string]uint64{types.DropReasonCollection: 1}
	if err := p.snapshot(t.Context(), time.Now()); err == nil || len(f.windows) != 1 {
		t.Fatal("collection loss published a live result")
	}
}

func TestPipelineValidatesSampleTypes(t *testing.T) {
	cfg := pipelineConfig(&captureOutput{name: output.Speedscope})
	cfg.ProfileName = "heap"
	space := types.SampleType{
		Type: "space",
		Unit: "bytes",
	}
	objects := types.SampleType{
		Type: "objects",
		Unit: "count",
	}

	for _, sampleTypes := range [][]types.SampleType{{objects}, {space}, {objects, space}} {
		cfg.SampleTypes = sampleTypes
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid sample types %v: %v", sampleTypes, err)
		}
	}
	for _, sampleTypes := range [][]types.SampleType{
		nil,
		{space, space},
		{{Type: "objects:count", Unit: "count"}},
		{space, {Type: "objects"}},
		{space, {Unit: "count"}},
	} {
		cfg.SampleTypes = sampleTypes
		if err := cfg.Validate(); err == nil {
			t.Fatalf("accepted invalid sample types %v for %s", sampleTypes, cfg.ProfileName)
		}
	}
}

func TestPipelinePreservesSampleTypes(t *testing.T) {
	out := &captureOutput{name: output.JSON}
	cfg := pipelineConfig(out)
	cfg.ProfileName = "heap"
	cfg.SampleTypes = []types.SampleType{{Type: "objects", Unit: "count"}, {Type: "space", Unit: "bytes"}}
	p := NewPipeline(cfg)
	batch := &SampleBatch{Samples: []aggregation.Sample{
		{Value: []int64{1, 10}},
		{Value: []int64{3, 30}},
	}}
	if err := p.Enqueue(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(out.windows) != 1 || !slices.Equal(out.windows[0].SampleTypes, cfg.SampleTypes) ||
		!slices.Equal(out.windows[0].Aggregated.Samples[0].Value, []int64{4, 40}) {
		t.Fatalf("unexpected multi-metric windows: %v", out.windows)
	}
}
