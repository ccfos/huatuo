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

// Package flamegraph renders profiling windows as SVG flamegraphs.
package flamegraph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/types"
)

// formatter accumulates windows and writes an SVG flame graph at completion.
type formatter struct {
	aggregator  *aggregation.Aggregator
	taskID      string
	destination *localfile.Destination
	style       Style
	labels      func(types.SampleType, []types.ProfileLabel) []types.ProfileLabel
	metrics     profilefmt.MetricSelection
}

var _ profilefmt.Formatter = (*formatter)(nil)

// NewFormatter initializes SVG output.
func NewFormatter(cfg profilefmt.Config) (profilefmt.Formatter, error) {
	cfg.Format = output.SVG
	destination, err := profilefmt.NewLocalDestination(cfg)
	if err != nil {
		return nil, err
	}

	f := &formatter{
		destination: destination,
		aggregator:  aggregation.New(),
		taskID:      cfg.TracerTaskID,
		style:       DefaultStyle,
	}
	if cfg.Display != nil {
		if len(cfg.Display.SampleTypes) > 1 && !destination.IsDirectory() {
			return nil, errors.New("multiple SVG views require a directory destination")
		}
		f.metrics.Selected = slices.Clone(cfg.Display.SampleTypes)
		f.labels = cfg.Display.SVGLabels
	}
	return f, nil
}

func (*formatter) Name() output.Format { return output.SVG }

func (f *formatter) Add(ctx context.Context, w *types.AggregationWindow) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if len(f.metrics.Selected) == 0 && f.labels != nil && len(w.SampleTypes) == 1 {
		f.metrics.Selected = slices.Clone(w.SampleTypes)
	}
	if err := f.metrics.Observe(w); err != nil {
		return err
	}
	return f.aggregator.AddProfile(ctx, &w.Aggregated)
}

func (f *formatter) Complete(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if f.aggregator.Empty() && !f.destination.IsStdout() {
		return nil
	}

	w := types.AggregationWindow{
		ProfileName: f.metrics.ProfileName,
		SampleTypes: f.metrics.SampleTypes,
		Aggregated:  f.aggregator.Drain(),
	}
	if len(f.metrics.Selected) == 0 {
		return f.write(ctx, &w)
	}

	// Select metrics after merging so derived values use the totals of all windows.
	failures := []error{}
	for _, metric := range f.metrics.Selected {
		if ctx.Err() != nil {
			break
		}
		compute, err := profilefmt.FlameGraphValue(w.ProfileName, metric, w.SampleTypes)
		if err != nil {
			failures = append(failures, err)
			break
		}
		selected, selectErr := window.SelectMetric(&w, metric, compute)
		if selectErr != nil {
			failures = append(failures, selectErr)
			break
		}
		if f.labels != nil {
			selected.Aggregated.LabelSets = make([][]types.ProfileLabel, len(w.Aggregated.LabelSets))
			for i, labels := range w.Aggregated.LabelSets {
				if ctx.Err() != nil {
					break
				}
				selected.Aggregated.LabelSets[i] = f.labels(metric, labels)
			}
		}
		if err := f.write(ctx, selected); err != nil {
			failures = append(failures, err)
		}
	}
	if err := ctx.Err(); err != nil && !slices.Contains(failures, err) {
		failures = append(failures, err)
	}
	if len(failures) == 1 {
		return failures[0]
	}
	return errors.Join(failures...)
}

func (f *formatter) write(ctx context.Context, w *types.AggregationWindow) error {
	if err := profilefmt.ClampNegativeSamples(ctx, f.taskID, &w.Aggregated); err != nil {
		return err
	}

	var tree processor
	var total int64
	var stack []types.ProfileFrame
	var labels []string
	err := profilefmt.WalkSamples(ctx, &w.Aggregated, func(
		frames []types.ProfileFrame,
		kernelStart int,
		sampleLabels []types.ProfileLabel,
		weight int64,
	) error {
		// Zero identities remain in the aggregate but must not affect graph height.
		if weight == 0 {
			return nil
		}
		if weight > math.MaxInt64-total {
			return fmt.Errorf("flamegraph: total weight overflows int64")
		}
		total += weight

		for i := kernelStart; i < len(frames); i++ {
			if frames[i].File != "" && frames[i].Line > 0 {
				frames[i].Name = kernelFunction(frames[i].Name)
			}
		}

		if len(sampleLabels) > 0 {
			labels = profilefmt.DisplayLabels(labels[:0], sampleLabels)
			stack = stack[:0]
			for _, label := range labels {
				stack = append(stack, types.ProfileFrame{Name: label})
			}
			stack = append(stack, frames...)
			frames = stack
		}
		tree.Process(Stack{
			Frames:  frames,
			Samples: weight,
		})
		return nil
	})
	if err != nil {
		return err
	}

	if total == 0 && len(f.metrics.Selected) != 0 {
		return nil
	}
	return f.destination.WriteAndClose(func(w io.Writer) error {
		return tree.render(w, f.style)
	})
}

func (f *formatter) Close() error { return f.destination.Close() }

func displayName(frame types.ProfileFrame) string {
	if frame.File == "" || frame.Line <= 0 {
		return frame.Name
	}
	// Escape control characters and keep quotes around paths containing spaces.
	file := strconv.Quote(frame.File)
	if !strings.Contains(frame.File, " ") {
		file = file[1 : len(file)-1]
	}
	return frame.Name + " " + file + ":" + strconv.FormatInt(frame.Line, 10)
}

// Merge instruction offsets on the same line only for main kernel symbols.
func kernelFunction(name string) string {
	symbol, ok := strings.CutSuffix(name, " [kernel]_[k]")
	if !ok {
		return name
	}
	fn, offset, ok := strings.Cut(symbol, "/+")
	if !ok || fn == "" {
		return name
	}
	if _, err := strconv.ParseUint(offset, 10, 64); err != nil {
		return name
	}
	return fn + "_[k]"
}
