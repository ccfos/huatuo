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

package formatter

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

// MetricSelection keeps the sample type order consistent across windows.
type MetricSelection struct {
	ProfileName string
	SampleTypes []types.SampleType
	Selected    []types.SampleType
}

// SingleMetric configures a format that can display one metric per output.
func (c Config) SingleMetric() (MetricSelection, error) {
	if c.Display == nil || len(c.Display.SampleTypes) == 0 {
		return MetricSelection{}, nil
	}
	if len(c.Display.SampleTypes) != 1 {
		return MetricSelection{}, fmt.Errorf("%s requires one display metric", c.Format)
	}
	return MetricSelection{Selected: slices.Clone(c.Display.SampleTypes)}, nil
}

// Observe checks that equal positions still refer to the same sample types.
func (m *MetricSelection) Observe(w *types.AggregationWindow) error {
	if len(w.SampleTypes) == 0 {
		return fmt.Errorf("profile %q requires sample types", w.ProfileName)
	}
	if len(m.Selected) == 0 {
		if len(w.SampleTypes) == 1 {
			return nil
		}
		m.Selected = []types.SampleType{types.DefaultSampleType(w.SampleTypes)}
	}
	if m.SampleTypes == nil {
		m.ProfileName = w.ProfileName
		m.SampleTypes = slices.Clone(w.SampleTypes)
	} else if m.ProfileName != w.ProfileName || !slices.Equal(m.SampleTypes, w.SampleTypes) {
		return fmt.Errorf("sample types changed between windows")
	}
	return nil
}

// Select picks the raw value before aggregation for single-metric formats.
// Flame graphs keep all values until they can compute weights from the totals.
func (m *MetricSelection) Select(w *types.AggregationWindow) (*types.AggregationWindow, error) {
	if err := m.Observe(w); err != nil {
		return nil, err
	}
	if len(m.Selected) == 0 {
		return w, nil
	}
	return window.SelectMetric(w, m.Selected[0], nil)
}

var flameGraphValues = map[string]map[types.SampleType]func([]types.SampleType) (types.SampleValue, error){
	profiling.ProfileNameIO: {types.IODuration: types.IOMeanLatency},
}

// FlameGraphValue supplies the optional display calculation for both SVG and
// Grafana. The input values must already be merged by stack and labels.
func FlameGraphValue(
	name string,
	metric types.SampleType,
	sampleTypes []types.SampleType,
) (types.SampleValue, error) {
	if prepare := flameGraphValues[name][metric]; prepare != nil {
		return prepare(sampleTypes)
	}

	return nil, nil
}

// DisplayLabels projects labels only at the presentation boundary. Quoting
// prevents multi-value and numeric labels from becoming ambiguous prefixes.
func DisplayLabels(dst []string, labels []types.ProfileLabel) []string {
	for i := range labels {
		dst = append(dst, DisplayLabel(&labels[i], labels))
	}
	return dst
}

// DisplayLabel formats a label using the full sample label set for IRQ vector names.
func DisplayLabel(label *types.ProfileLabel, labels []types.ProfileLabel) string {
	if label.Kind == types.ProfileLabelNumber {
		return label.Name + "=" + strconv.FormatInt(label.NumberValue, 10) + " " + strconv.Quote(label.NumberUnit)
	}

	value := label.StringValue
	if label.Name == types.ProfileLabelIRQVector {
		for i := range labels {
			if labels[i].Name != types.ProfileLabelIRQType {
				continue
			}
			if labels[i].StringValue == "softirq" {
				value = SoftIRQVectorName(value)
			}
			break
		}
	}
	return label.Name + "=" + strconv.Quote(value)
}

// SoftIRQVectorName returns the display name for a known softirq vector.
func SoftIRQVectorName(vector string) string {
	names := [...]string{"HI", "TIMER", "NET_TX", "NET_RX", "BLOCK", "IRQ_POLL", "TASKLET", "SCHED", "HRTIMER", "RCU"}
	if n, err := strconv.ParseUint(vector, 10, 32); err == nil && n < uint64(len(names)) {
		return names[n]
	}

	return vector
}

// WalkWindow creates display frames without changing shared frame identities.
func WalkWindow(ctx context.Context, w *types.AggregationWindow, visit func([]string, int64) error) error {
	var path []string
	return WalkSamples(ctx, &w.Aggregated, func(frames []string, labels []types.ProfileLabel, weight int64) error {
		path = append(DisplayLabels(path[:0], labels), frames...)
		return visit(path, weight)
	})
}

// WalkSamples passes each root-first stack separately from its labels. The
// callback borrows frames and labels only for the duration of the call.
func WalkSamples(
	ctx context.Context,
	a *types.AggregatedProfile,
	visit func([]string, []types.ProfileLabel, int64) error,
) error {
	var frames []string
	for i := range a.Samples {
		if err := ctx.Err(); err != nil {
			return err
		}

		sample := &a.Samples[i]
		frames = frames[:0]
		if sample.UserStack != 0 {
			for _, id := range a.Stacks[sample.UserStack-1] {
				frames = append(frames, a.Frames[id].Name)
			}
		}

		if sample.KernelStack != 0 {
			for _, id := range a.Stacks[sample.KernelStack-1] {
				frames = append(frames, a.Frames[id].Name+"_[k]")
			}
		}

		if sample.UserStack == 0 && sample.KernelStack == 0 {
			frames = append(frames, "[unknown]")
		}

		if err := visit(frames, window.Labels(a, sample), sample.Value[0]); err != nil {
			return err
		}
	}

	return nil
}
