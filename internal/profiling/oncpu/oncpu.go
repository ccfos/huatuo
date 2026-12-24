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

// Package oncpu describes native CPU samples independently of their transport.
package oncpu

import (
	"fmt"
	"math"
	"time"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

// Hit holds a single observation before window grouping. Frames are root-first
// and may be shared by other hits. Callers must treat them as immutable.
type Hit struct {
	KernelObservedNS uint64
	CPU              uint32
	PID              uint32
	TID              uint32
	Comm             string
	UserFrames       []types.ProfileFrame
	KernelFrames     []types.ProfileFrame
	Count            int64
}

// AddTo groups a hit by the window labels, excluding time and TID.
// Consume the sample here so the temporary label slice stays on the stack.
func (hit *Hit) AddTo(agg *aggregation.Aggregator, weightNS int64) error {
	return agg.Add(&aggregation.Sample{
		UserFrames:   hit.UserFrames,
		KernelFrames: hit.KernelFrames,
		Value:        weightNS,
		Labels: []types.ProfileLabel{
			types.ProfileStringLabel(types.ProfileLabelComm, hit.Comm),
			types.ProfileCPULabel(hit.CPU),
			types.ProfilePIDLabel(hit.PID),
		},
	})
}

// RecordedHit retains the weight supplied by the recording. Readers must
// check it against Count and the capture frequency before returning it.
type RecordedHit struct {
	Hit
	WeightNS int64
}

// ClockSnapshot brackets a monotonic reading with two realtime readings.
// Keep both endpoints even if the wall clock moved backwards.
type ClockSnapshot struct {
	MonotonicNS      uint64
	RealtimeBeforeNS uint64
	RealtimeAfterNS  uint64
}

// Metadata belongs to the capture, including intervals with no hits.
type Metadata struct {
	TaskID  string
	HostID  string
	BootID  string
	StartNS uint64
	EndNS   uint64
	Clocks  []ClockSnapshot
}

type Recording struct {
	Metadata
	FrequencyHz    int
	DroppedSamples uint64
	Hits           []RecordedHit
}

// PeriodNS truncates once per sample, before scaling by its count.
func PeriodNS(frequencyHz int) (int64, error) {
	if frequencyHz <= 0 || frequencyHz > int(time.Second) {
		return 0, fmt.Errorf("invalid CPU sample frequency %d", frequencyHz)
	}
	return int64(time.Second) / int64(frequencyHz), nil
}

// ClockOffsetRange returns the possible realtime offsets for a validated capture.
// A stable realtime-minus-monotonic offset must satisfy every bracket.
// Requiring snapshots around the capture avoids extrapolation and keeps
// adding either offset to a validated hit within the signed timestamp range.
func (meta *Metadata) ClockOffsetRange() (lower, upper int64, ok bool) {
	clocks := meta.Clocks
	if len(clocks) < 2 || clocks[0].MonotonicNS > meta.StartNS || clocks[len(clocks)-1].MonotonicNS < meta.EndNS {
		return 0, 0, false
	}
	lower, upper = int64(math.MinInt64), int64(math.MaxInt64)
	for i, c := range clocks {
		if i > 0 && c.RealtimeBeforeNS < clocks[i-1].RealtimeAfterNS {
			return 0, 0, false
		}
		lower = max(lower, int64(c.RealtimeBeforeNS)-int64(c.MonotonicNS))
		upper = min(upper, int64(c.RealtimeAfterNS)-int64(c.MonotonicNS))
		if lower > upper {
			return 0, 0, false
		}
	}
	return lower, upper, true
}

// UnixTimeRange bounds the whole capture, including periods without hits.
func (meta *Metadata) UnixTimeRange() *profiling.RecordingTimeRange {
	lower, upper, ok := meta.ClockOffsetRange()
	if !ok {
		return nil
	}
	return &profiling.RecordingTimeRange{
		StartUnixNS: int64(meta.StartNS) + lower,
		EndUnixNS:   int64(meta.EndNS) + upper,
	}
}
