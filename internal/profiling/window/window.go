// Copyright 2026, 2027 The HuaTuo Authors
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

// Package window validates and converts immutable aggregation windows.
package window

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/ccfos/huatuo/pkg/types"
)

// Validate is the trust boundary for windows decoded from Toolstream.
func Validate(w *types.AggregationWindow) error {
	if w == nil {
		return fmt.Errorf("profiling aggregation window is required")
	}

	if err := ValidateSampleTypes(w.ProfileName, w.SampleTypes); err != nil {
		return err
	}

	a := &w.Aggregated
	if a.TimeNanos <= 0 || a.DurationNanos < 0 {
		return fmt.Errorf("profiling window requires a positive timestamp and nonnegative duration")
	}

	if err := ValidateDropReasons(w.DroppedSamples); err != nil {
		return err
	}

	return validateAggregated(context.Background(), a, len(w.SampleTypes))
}

// ValidateDropReasons checks the supported reasons in decoded profiling data.
func ValidateDropReasons(droppedSamples map[string]uint64) error {
	for reason := range droppedSamples {
		if reason != types.DropReasonCollection && reason != types.DropReasonAggregationQueue {
			return fmt.Errorf("unsupported profiling drop reason %q", reason)
		}
	}

	return nil
}

// ValidateAggregated verifies the dictionary references in a decoded profile.
func ValidateAggregated(ctx context.Context, a *types.AggregatedProfile) error {
	return validateAggregated(ctx, a, 0)
}

func validateSampleWidth(index, got, want int) error {
	if got != want {
		return sampleWidthError(index, got, want)
	}
	return nil
}

func sampleWidthError(index, got, want int) error {
	return fmt.Errorf("sample %d has %d values, want %d", index, got, want)
}

// A standalone aggregate has no sample type metadata to check against.
func validateAggregated(ctx context.Context, a *types.AggregatedProfile, width int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	const checkInterval = 1024
	framesOverflow := uint64(len(a.Frames)) > math.MaxUint32
	stacksOverflow := uint64(len(a.Stacks)) > math.MaxUint32
	labelsOverflow := uint64(len(a.LabelSets)) > math.MaxUint32
	if framesOverflow || stacksOverflow || labelsOverflow {
		return fmt.Errorf("profiling dictionary exceeds uint32 capacity")
	}

	for i, stack := range a.Stacks {
		if i%checkInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if len(stack) == 0 {
			return fmt.Errorf("profiling stack %d is empty; use id zero", i+1)
		}

		for index, id := range stack {
			if index != 0 && index%checkInterval == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if uint64(id) >= uint64(len(a.Frames)) {
				return fmt.Errorf("profiling stack %d references missing frame %d", i+1, id)
			}
		}
	}

	for id, ref := range a.Cgroups {
		if id == 0 || uint64(id) > uint64(len(a.LabelSets)) || ref.Subsystem == "" {
			return fmt.Errorf("invalid profiling cgroup for label set %d", id)
		}
	}

	for i, labels := range a.LabelSets {
		if i%checkInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if len(labels) == 0 && a.Cgroups[uint32(i+1)].Subsystem == "" {
			return fmt.Errorf("profiling label set %d is empty; use id zero", i+1)
		}

		if err := types.ValidateLabels(labels); err != nil {
			return fmt.Errorf("profiling label set %d: %w", i+1, err)
		}
	}

	for i := range a.Samples {
		if i%checkInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		s := &a.Samples[i]
		if len(s.Value) == 0 {
			return fmt.Errorf("profiling sample %d has no values", i)
		}
		if width != 0 {
			if err := validateSampleWidth(i, len(s.Value), width); err != nil {
				return err
			}
		}
		missingUserStack := uint64(s.UserStack) > uint64(len(a.Stacks))
		missingKernelStack := uint64(s.KernelStack) > uint64(len(a.Stacks))
		missingLabels := uint64(s.LabelSet) > uint64(len(a.LabelSets))
		if missingUserStack || missingKernelStack || missingLabels {
			return fmt.Errorf("profiling sample %d references a missing dictionary entry", i)
		}
	}

	return ctx.Err()
}

// ValidateSampleTypes checks the fields used to build each query ID.
func ValidateSampleTypes(name string, sampleTypes []types.SampleType) error {
	if name == "" || strings.Contains(name, ":") {
		return fmt.Errorf("invalid profile name %q", name)
	}
	if len(sampleTypes) == 0 {
		return fmt.Errorf("profile %q requires sample types", name)
	}
	for i, metric := range sampleTypes {
		if metric.Type == "" || metric.Unit == "" ||
			strings.Contains(metric.Type, ":") || strings.Contains(metric.Unit, ":") {
			return fmt.Errorf("invalid sample type %q with unit %q", metric.Type, metric.Unit)
		}
		if slices.Contains(sampleTypes[:i], metric) {
			return fmt.Errorf("duplicate sample type %q with unit %q", metric.Type, metric.Unit)
		}
	}
	return nil
}

func AddValues(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, fmt.Errorf("profiling value addition overflows int64: %d + %d", a, b)
	}

	return a + b, nil
}

func ScaleValue(value, multiplier int64) (int64, error) {
	if multiplier <= 0 {
		return 0, fmt.Errorf("profiling multiplier must be positive: %d", multiplier)
	}

	if value > math.MaxInt64/multiplier || value < math.MinInt64/multiplier {
		return 0, fmt.Errorf("profiling value conversion overflows int64: %d * %d", value, multiplier)
	}

	return value * multiplier, nil
}

// AppendFrames borrows dictionary strings and preserves user/kernel ordering.
// kernelStart identifies the first kernel frame in the returned slice.
func AppendFrames(
	dst []types.ProfileFrame,
	a *types.AggregatedProfile,
	sample *types.AggregatedSample,
) ([]types.ProfileFrame, int) {
	if sample.UserStack != 0 {
		for _, id := range a.Stacks[sample.UserStack-1] {
			dst = append(dst, a.Frames[id])
		}
	}

	kernelStart := len(dst)
	if sample.KernelStack != 0 {
		for _, id := range a.Stacks[sample.KernelStack-1] {
			dst = append(dst, a.Frames[id])
		}
	}

	return dst, kernelStart
}

func Labels(a *types.AggregatedProfile, sample *types.AggregatedSample) []types.ProfileLabel {
	if sample.LabelSet == 0 {
		return nil
	}

	return a.LabelSets[sample.LabelSet-1]
}

// SelectMetric keeps one metric and shares the source window's immutable dictionaries.
func SelectMetric(
	w *types.AggregationWindow, metric types.SampleType, compute types.SampleValue,
) (*types.AggregationWindow, error) {
	index := slices.Index(w.SampleTypes, metric)
	if index < 0 {
		return nil, fmt.Errorf("no sample type for %q with unit %q", metric.Type, metric.Unit)
	}

	view := *w
	view.SampleTypes = []types.SampleType{w.SampleTypes[index]}
	view.Aggregated.Samples = slices.Clone(w.Aggregated.Samples)
	for i := range view.Aggregated.Samples {
		row := &view.Aggregated.Samples[i]
		if err := validateSampleWidth(i, len(row.Value), len(w.SampleTypes)); err != nil {
			return nil, err
		}
		row.Value = []int64{compute.Get(row.Value, index)}
	}
	return &view, nil
}
