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

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	output "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/types"
)

// formatter accumulates windows and writes an SVG flame graph at completion.
type formatter struct {
	aggregator  *aggregation.Aggregator
	taskID      string
	destination *output.LocalDestination
	style       Style
	svg         *output.SVGOptions
	sampleTypes []types.SampleType
}

var _ output.Formatter = (*formatter)(nil)

// NewFormatter initializes SVG output.
func NewFormatter(cfg output.Config) (output.Formatter, error) {
	cfg.Format = output.FormatSVG
	destination, err := output.NewLocalDestination(cfg)
	if err != nil {
		return nil, err
	}

	if cfg.SVG != nil && len(cfg.SVG.ProfileTypes) > 1 && !destination.IsDirectory() {
		return nil, errors.New("multiple SVG views require a directory destination")
	}

	return &formatter{
		destination: destination,
		aggregator:  aggregation.New(),
		taskID:      cfg.TaskID,
		style:       DefaultStyle,
		svg:         cfg.SVG,
	}, nil
}

func (*formatter) Name() output.OutputFormat { return output.FormatSVG }

func (f *formatter) Add(ctx context.Context, w *types.AggregationWindow) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if f.svg != nil && len(f.svg.ProfileTypes) != 0 {
		columns := w.SampleTypes
		if len(columns) == 0 {
			primary, err := window.PrimarySampleType(w.ProfileType, columns)
			if err != nil {
				return err
			}
			columns = []types.SampleType{primary}
		}
		if f.sampleTypes == nil {
			f.sampleTypes = slices.Clone(columns)
		} else if !slices.Equal(f.sampleTypes, columns) {
			return errors.New("flamegraph sample columns changed between windows")
		}
	} else if len(w.SampleTypes) > 1 {
		primary, err := window.Project(w, w.ProfileType)
		if err != nil {
			return err
		}
		w = primary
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

	w := types.AggregationWindow{Aggregated: f.aggregator.Drain(), SampleTypes: f.sampleTypes}
	if f.svg == nil || len(f.svg.ProfileTypes) == 0 {
		return f.write(ctx, &w)
	}

	// Project after merging so derived weights use the totals of all windows.
	failures := []error{}
	for _, metric := range f.svg.ProfileTypes {
		if ctx.Err() != nil {
			break
		}
		projected, projectErr := window.Project(&w, metric)
		if projectErr != nil {
			failures = append(failures, projectErr)
			break
		}
		if f.svg.Labels != nil {
			projected.Aggregated.LabelSets = make([][]types.ProfileLabel, len(w.Aggregated.LabelSets))
			for i, labels := range w.Aggregated.LabelSets {
				if ctx.Err() != nil {
					break
				}
				projected.Aggregated.LabelSets[i] = f.svg.Labels(metric, labels)
			}
		}
		if err := f.write(ctx, projected); err != nil {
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
	if err := output.ClampNegativeSamples(ctx, f.taskID, &w.Aggregated); err != nil {
		return err
	}
	var tree processor
	var total int64
	if err := output.WalkWindow(ctx, w, func(frames []string, value int64) error {
		// Zero identities remain in the aggregate but must not affect graph height.
		if value == 0 {
			return nil
		}

		if value > math.MaxInt64-total {
			return fmt.Errorf("flamegraph: total weight overflows int64")
		}

		total += value
		tree.Process(Stack{
			Names:   frames,
			Samples: value,
		})
		return nil
	}); err != nil {
		return err
	}

	if total == 0 && f.svg != nil && len(f.svg.ProfileTypes) != 0 {
		return nil
	}
	return f.destination.WriteAndClose(func(w io.Writer) error {
		return tree.render(w, f.style)
	})
}

func (f *formatter) Close() error { return f.destination.Close() }
