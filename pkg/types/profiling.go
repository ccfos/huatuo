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

package types

import profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

const (
	ProfileToolPerf     = "perf"
	ProfileToolProfiler = "profiler"
)

// ProfilingWindow carries one complete pprof including all its sample types.
type ProfilingWindow struct {
	TracerID              string             `json:"tracer_id,omitempty"`
	TracerStartedUnixNano int64              `json:"started_unix_nano"`
	ContainerID           string             `json:"container_id,omitempty"`
	ProfileType           string             `json:"profile_type"`
	Profile               *profilev1.Profile `json:"profile,omitempty"`
	DroppedSamples        map[string]uint64  `json:"dropped_samples,omitempty"`
}

const (
	DropReasonAggregationQueue = "aggregation_queue"
	DropReasonCollection       = "collection"
)

// SampleType describes the name and unit of a sample value in pprof order.
type SampleType struct {
	Type string `json:"type"`
	Unit string `json:"unit"`
}

// DefaultSampleType follows pprof's last-value convention for a non-empty list.
func DefaultSampleType(sampleTypes []SampleType) SampleType {
	return sampleTypes[len(sampleTypes)-1]
}

// SampleValue computes a display value from a merged pprof sample and the selected metric index.
type SampleValue func(values []int64, index int) int64

// Get uses the raw metric unless the display defines a derived value.
func (f SampleValue) Get(values []int64, index int) int64 {
	if f != nil {
		return f(values, index)
	}
	return values[index]
}

// AggregationWindow owns immutable dictionaries for one delivery interval.
type AggregationWindow struct {
	// The producer assigns TracerID once before submitting a window to remote storage.
	TracerID              string            `json:"tracer_id,omitempty"`
	TracerStartedUnixNano int64             `json:"started_unix_nano"`
	ContainerID           string            `json:"container_id,omitempty"`
	ProfileName           string            `json:"profile_name"`
	SampleTypes           []SampleType      `json:"sample_types"`
	DroppedSamples        map[string]uint64 `json:"dropped_samples,omitempty"`
	Aggregated            AggregatedProfile `json:"aggregated"`
}

// Profile stack expansion and batch admission must use the same limits.
const (
	MaxProfileBatchTextBytes = 1 << 20
	MaxProfileSampleFrames   = 4096
)

type ProfileFrame struct {
	Name string `json:"name"`
	File string `json:"file,omitempty"`
	Line int64  `json:"line,omitempty"`
}

// ProfileCgroup identifies the sampled cgroup until bamai resolves its container.
// Keep kernel addresses out of labels and the pprof string table.
type ProfileCgroup struct {
	Subsystem string `json:"subsystem"`
	CSSAddr   uint64 `json:"css_addr"`
	CgroupID  uint64 `json:"cgroup_id"`
}

type AggregatedProfile struct {
	TimeNanos     int64                    `json:"time_nanos"`
	DurationNanos int64                    `json:"duration_nanos"`
	Frames        []ProfileFrame           `json:"frames"`
	Stacks        [][]uint32               `json:"stacks"`
	Cgroups       map[uint32]ProfileCgroup `json:"cgroups,omitempty"` // keyed by label set ID
	LabelSets     [][]ProfileLabel         `json:"label_sets"`
	Samples       []AggregatedSample       `json:"samples"`
}

// Stack and label IDs are one-based; zero denotes empty content.
// Frame IDs are zero-based. IDs never cross a window boundary.
type AggregatedSample struct {
	UserStack   uint32  `json:"user_stack"`
	KernelStack uint32  `json:"kernel_stack"`
	LabelSet    uint32  `json:"label_set"`
	Value       []int64 `json:"value"`
}
