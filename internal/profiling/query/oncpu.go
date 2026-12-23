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

package query

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
)

var (
	// ErrOutsideRecording distinguishes lack of coverage from an empty selection.
	ErrOutsideRecording = errors.New("selection is outside the recording")
	// ErrClockUncertain means wall time cannot uniquely place the requested hits.
	ErrClockUncertain = errors.New("recording clock is uncertain")
)

// OnCPUSelection is a half-open interval in elapsed nanoseconds or Unix milliseconds.
type OnCPUSelection struct {
	TimeBasis  string
	Start, End int64
	MaxNodes   int64
	Labels     map[string]string
}

// Validate checks the request before the service fetches any recording blocks.
func (s OnCPUSelection) Validate() error {
	if s.Start < 0 || s.End <= s.Start || s.MaxNodes < 0 {
		return fmt.Errorf("%w: require 0 <= start < end and non-negative max_nodes", ErrInvalidQuery)
	}
	for name := range s.Labels {
		if !slices.Contains(onCPULabels, name) {
			return fmt.Errorf("%w: unsupported OnCPU label %q", ErrInvalidQuery, name)
		}
	}
	switch s.TimeBasis {
	case "elapsed_ns":
		return nil
	case "unix_ms":
		if s.End > math.MaxInt64/int64(time.Millisecond) {
			return fmt.Errorf("%w: Unix milliseconds exceed nanosecond range", ErrInvalidQuery)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown recording time basis", ErrInvalidQuery)
	}
}

type hitInterval struct {
	start, end   int64
	lower, upper int64
}

func (selection OnCPUSelection) interval(ctx context.Context, recording *oncpu.Recording) (hitInterval, error) {
	if err := ctx.Err(); err != nil {
		return hitInterval{}, err
	}
	if err := selection.Validate(); err != nil {
		return hitInterval{}, err
	}
	if recording == nil {
		return hitInterval{}, fmt.Errorf("%w: recording is required", ErrInvalidQuery)
	}
	start, end := selection.Start, selection.End
	lower := -int64(recording.StartNS)
	upper := lower
	if selection.TimeBasis == "unix_ms" {
		start *= int64(time.Millisecond)
		end *= int64(time.Millisecond)
		var ok bool
		lower, upper, ok = recording.ClockOffsetRange()
		if !ok {
			return hitInterval{}, ErrClockUncertain
		}
	}

	// Capture end is inclusive. Check both extremes of the possible offset
	// before deciding that even an empty selection has known coverage.
	first, last := int64(recording.StartNS), int64(recording.EndNS)
	if last+upper < start || first+lower >= end {
		return hitInterval{}, ErrOutsideRecording
	}
	if last+lower < start || first+upper >= end {
		return hitInterval{}, ErrClockUncertain
	}

	return hitInterval{start: start, end: end, lower: lower, upper: upper}, nil
}

// Only hits unambiguously inside the half-open selection contribute to either panel.
func (r hitInterval) contains(ts int64) (bool, error) {
	if ts+r.upper < r.start || ts+r.lower >= r.end {
		return false, nil
	}
	if ts+r.lower < r.start || ts+r.upper >= r.end {
		return false, ErrClockUncertain
	}
	return true, nil
}

// SelectOnCPU builds a Pyroscope flame graph from a verified native recording.
// All hit times are relative to the same boot, even across out-of-order batches.
func SelectOnCPU(
	ctx context.Context,
	recording *oncpu.Recording,
	selection OnCPUSelection,
) (*querierv1.SelectMergeStacktracesResponse, error) {
	selected, err := aggregateOnCPUSelection(ctx, recording, selection)
	if err != nil {
		return nil, err
	}
	profile, err := window.BuildProfile(ctx, profiling.ProfileTypeCpuSample, selected)
	if err != nil {
		return nil, err
	}
	grouping := flameGraphGroupingForType(profiling.ProfileTypeCpuSample)
	grouping.missingStack = "[stack unavailable]"
	graph, err := buildFlameGraph(ctx, profile, 0, selection.MaxNodes, grouping)
	if err != nil {
		return nil, err
	}
	return &querierv1.SelectMergeStacktracesResponse{Flamegraph: graph}, nil
}

func aggregateOnCPUSelection(
	ctx context.Context,
	recording *oncpu.Recording,
	selection OnCPUSelection,
) (*types.AggregatedProfile, error) {
	agg := aggregation.New()
	var total int64
	err := selection.visit(ctx, recording, func(hit *oncpu.RecordedHit, _ int64) error {
		// Bound the whole tree, including sums across distinct stacks.
		var err error
		total, err = window.AddValues(total, hit.WeightNS)
		if err != nil {
			return err
		}
		return hit.AddTo(agg, hit.WeightNS)
	})
	if err != nil {
		return nil, err
	}
	selected := agg.Drain()
	return &selected, nil
}

var onCPULabels = []string{types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelPID}

func hitLabel(hit *oncpu.Hit, name string) string {
	switch name {
	case types.ProfileLabelComm:
		return hit.Comm
	case types.ProfileLabelCPU:
		return types.ProfileCPULabel(hit.CPU).StringValue
	case types.ProfileLabelPID:
		return types.ProfilePIDLabel(hit.PID).StringValue
	default:
		return ""
	}
}

// visit selects the same hits for labels, the flame graph and the time series.
func (s OnCPUSelection) visit(ctx context.Context, recording *oncpu.Recording, consume func(hit *oncpu.RecordedHit, elapsedNS int64) error) error {
	interval, err := s.interval(ctx, recording)
	if err != nil {
		return err
	}
hits:
	for i := range recording.Hits {
		if err := ctx.Err(); err != nil {
			return err
		}
		hit := &recording.Hits[i]
		ts := int64(hit.KernelObservedNS)
		included, timeErr := interval.contains(ts)
		if !included && timeErr == nil {
			continue
		}
		for k, v := range s.Labels {
			if hitLabel(&hit.Hit, k) != v {
				continue hits
			}
		}
		// An uncertain boundary only matters for hits matching the labels.
		if timeErr != nil {
			return timeErr
		}
		// The midpoint only positions an included hit relative to the selection start.
		elapsedNS := ts + interval.lower - interval.start + (interval.upper-interval.lower)/2
		if err := consume(hit, elapsedNS); err != nil {
			return err
		}
	}
	return nil
}

// OnCPULabelValues returns available keys when no label was requested.
func OnCPULabelValues(ctx context.Context, recording *oncpu.Recording, selection OnCPUSelection, name string) ([]string, error) {
	if name != "" && !slices.Contains(onCPULabels, name) {
		return nil, fmt.Errorf("%w: unsupported OnCPU label %q", ErrInvalidQuery, name)
	}
	values := make(map[string]struct{})
	err := selection.visit(ctx, recording, func(hit *oncpu.RecordedHit, _ int64) error {
		if name == "" {
			for _, key := range onCPULabels {
				values[key] = struct{}{}
			}
		} else {
			values[hitLabel(&hit.Hit, name)] = struct{}{}
			if len(values) > maxProfileLabelValues {
				return fmt.Errorf("%w: too many label values; narrow the range", ErrInvalidQuery)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The label picker expects a JSON array even if no hits matched.
	if len(values) == 0 {
		return []string{}, nil
	}
	return slices.Sorted(maps.Keys(values)), nil
}

// ValidateSeriesStep rejects invalid seconds before reading recording blocks.
func ValidateSeriesStep(stepSeconds float64) error {
	if !(stepSeconds > 0 && stepSeconds <= float64(math.MaxInt64/int64(time.Second))) {
		return fmt.Errorf("%w: invalid series step", ErrInvalidQuery)
	}
	return nil
}

// SelectOnCPUSeries sums sampled CPU nanoseconds in occupied display buckets.
// A drag always selects the underlying hits again, independently of this step.
func SelectOnCPUSeries(
	ctx context.Context,
	recording *oncpu.Recording,
	selection OnCPUSelection,
	stepSeconds float64,
) (*querierv1.SelectSeriesResponse, error) {
	if selection.TimeBasis != "unix_ms" {
		return nil, fmt.Errorf("%w: require Unix milliseconds for series", ErrInvalidQuery)
	}
	if err := ValidateSeriesStep(stepSeconds); err != nil {
		return nil, err
	}

	const maxPoints = 10000
	stepMS := max(int64(math.Ceil(stepSeconds*1000)), 1+(selection.End-selection.Start-1)/maxPoints)
	buckets := make(map[int64]int64)
	err := selection.visit(ctx, recording, func(hit *oncpu.RecordedHit, elapsedNS int64) error {
		bucket := selection.Start + elapsedNS/int64(time.Millisecond)/stepMS*stepMS
		var err error
		buckets[bucket], err = window.AddValues(buckets[bucket], hit.WeightNS)
		return err
	})
	if err != nil {
		return nil, err
	}
	series := &typesv1.Series{Labels: []*typesv1.LabelPair{{Name: "id", Value: recording.TaskID}}}
	for timestamp, weight := range buckets {
		series.Points = append(series.Points, &typesv1.Point{Timestamp: timestamp, Value: float64(weight)})
	}
	slices.SortFunc(series.Points, func(a, b *typesv1.Point) int { return cmp.Compare(a.Timestamp, b.Timestamp) })
	return &querierv1.SelectSeriesResponse{Series: []*typesv1.Series{series}}, nil
}
