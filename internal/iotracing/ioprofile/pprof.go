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

// Each pprof sample carries bytes, operations and duration together. The
// encoder reuses the shared single-value pprof encoder for stack framing.
package ioprofile

import (
	"context"
	"fmt"
	"slices"
	"sort"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

// ioSampleTypes defines the column order shared by the encoder and decoder.
var ioSampleTypes = [...][2]string{
	{"bytes", "bytes"},
	{"operations", "count"},
	{"duration", "nanoseconds"},
}

type Builder struct {
	window types.AggregationWindow
	frames map[types.ProfileFrame]uint32
	values [][3]int64
}

func NewBuilder(startNS, durationNS int64) *Builder {
	return &Builder{
		window: types.AggregationWindow{
			ProfileType: ProfileType,
			Aggregated: types.AggregatedProfile{
				TimeNanos:     startNS,
				DurationNanos: durationNS,
			},
		},
		frames: make(map[types.ProfileFrame]uint32),
	}
}

func (b *Builder) Add(frames []types.ProfileFrame, labels []types.ProfileLabel, stats Stats) error {
	values := [3]int64{stats.Bytes, stats.Count, stats.DurationNS}
	for _, value := range values {
		if value < 0 {
			return fmt.Errorf("file io measured values must be nonnegative")
		}
	}
	normalized, err := types.NormalizeLabels(slices.Clone(labels))
	if err != nil {
		return err
	}
	for _, label := range normalized {
		if label.Kind != types.ProfileLabelString {
			return fmt.Errorf("file io profile requires string label %q", label.Name)
		}
	}
	a := &b.window.Aggregated
	sample := types.AggregatedSample{Value: values[0]}
	if len(frames) > 0 {
		stack := make([]uint32, 0, len(frames))
		for _, frame := range frames {
			id, exists := b.frames[frame]
			if !exists {
				id = uint32(len(a.Frames))
				b.frames[frame] = id
				a.Frames = append(a.Frames, frame)
			}
			stack = append(stack, id)
		}
		a.Stacks = append(a.Stacks, stack)
		sample.UserStack = uint32(len(a.Stacks))
	}
	if len(normalized) > 0 {
		a.LabelSets = append(a.LabelSets, normalized)
		sample.LabelSet = uint32(len(a.LabelSets))
	}
	a.Samples = append(a.Samples, sample)
	b.values = append(b.values, values)
	return nil
}

func (b *Builder) Profile(ctx context.Context) (*profilev1.Profile, error) {
	if err := window.Validate(&b.window); err != nil {
		return nil, err
	}
	p, err := window.BuildProfile(ctx, &b.window)
	if err != nil {
		return nil, err
	}
	intern := func(value string) int64 {
		id := int64(len(p.StringTable))
		p.StringTable = append(p.StringTable, value)
		return id
	}
	for _, spec := range ioSampleTypes[1:] {
		p.SampleType = append(p.SampleType, &profilev1.ValueType{
			Type: intern(spec[0]),
			Unit: intern(spec[1]),
		})
	}
	p.DefaultSampleType = p.SampleType[0].Type
	for i, sample := range p.Sample {
		values := b.values[i]
		sample.Value = []int64{values[0], values[1], values[2]}
	}
	return p, nil
}

// DecodeOptions controls the scope and display labels of the decoded profile.
type DecodeOptions struct {
	// ContainerFor enables container and other groups for a raw bamai capture.
	ContainerFor func(pod.CgroupCSSRef) *pod.Container
	Hostnames    map[string]string
}

// Decode builds the graph from the measured values without changing the input profile.
func Decode(
	ctx context.Context,
	profile *profilev1.Profile,
	droppedSamples map[string]uint64,
	options DecodeOptions,
) (*Profile, error) {
	decoder, err := newProfileDecoder(ctx, profile)
	if err != nil {
		return nil, err
	}
	groups := make(map[groupKey]*Group)
	result := &Profile{
		DroppedSamples:  droppedSamples,
		NumericComplete: true,
	}
	for _, count := range droppedSamples {
		if count != 0 {
			result.NumericComplete = false
			break
		}
	}
	for _, sample := range profile.Sample {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		identity, direction, outcome, stats, err := decoder.sample(sample)
		if err != nil {
			return nil, err
		}
		pid := labelValue(identity.Labels, types.ProfileLabelPID)
		labels, metadata, err := attributedLabels(identity.Labels, pid, options)
		if err != nil {
			return nil, err
		}
		identity.Labels = slices.DeleteFunc(labels, func(label types.ProfileLabel) bool {
			return label.Name == "direction"
		})
		var group *Group
		if options.ContainerFor != nil {
			key := groupKey{scope: ScopeOther, direction: direction}
			if containerID := labelValue(metadata, observation.FieldContainerID); containerID != "" {
				key.scope, key.containerID = ScopeContainer, containerID
			}
			group = getGroup(groups, key)
			if group.Root.Labels == nil {
				group.Root.Labels = metadata
			} else if !slices.Equal(group.Root.Labels, metadata) {
				return nil, fmt.Errorf("file io container labels are inconsistent")
			}
		}

		if group != nil {
			if err := addOutcome(group, &identity, stats, outcome); err != nil {
				return nil, err
			}
		}
		host := getGroup(groups, groupKey{scope: ScopeHost, direction: direction})
		if err := addOutcome(host, &identity, stats, outcome); err != nil {
			return nil, err
		}
	}
	result.Groups = make([]Group, 0, len(groups))
	for _, group := range groups {
		sortNodes(group.Root)
		result.Groups = append(result.Groups, *group)
	}
	sort.Slice(result.Groups, func(i, j int) bool {
		a, b := &result.Groups[i], &result.Groups[j]
		if a.Scope != b.Scope {
			if a.Scope == ScopeHost {
				return true
			}
			if b.Scope == ScopeHost {
				return false
			}
			return a.Scope < b.Scope
		}
		if a.ContainerID != b.ContainerID {
			return a.ContainerID < b.ContainerID
		}
		return a.Direction < b.Direction
	})
	return result, nil
}

type profileDecoder struct {
	profile   *profilev1.Profile
	locations map[uint64]*profilev1.Location
	functions map[uint64]*profilev1.Function
}

func newProfileDecoder(ctx context.Context, profile *profilev1.Profile) (*profileDecoder, error) {
	if profile == nil || profile.TimeNanos <= 0 || profile.DurationNanos <= 0 ||
		len(profile.StringTable) == 0 || profile.StringTable[0] != "" || len(profile.SampleType) != len(ioSampleTypes) {
		return nil, fmt.Errorf("file io requires one timed capture with three sample types")
	}
	decoder := profileDecoder{
		profile:   profile,
		locations: make(map[uint64]*profilev1.Location),
		functions: make(map[uint64]*profilev1.Function),
	}
	for i, spec := range ioSampleTypes {
		sampleType := profile.SampleType[i]
		if sampleType == nil {
			return nil, fmt.Errorf("file io profile has nil sample type at column %d", i)
		}
		name, err := decoder.text(sampleType.Type)
		if err != nil {
			return nil, err
		}
		unit, err := decoder.text(sampleType.Unit)
		if err != nil {
			return nil, err
		}
		if name != spec[0] || unit != spec[1] {
			return nil, fmt.Errorf("file io profile column %d requires %s/%s", i, spec[0], spec[1])
		}
	}
	for _, location := range profile.Location {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if location == nil || location.Id == 0 || decoder.locations[location.Id] != nil {
			return nil, fmt.Errorf("file io has an invalid or duplicate location")
		}
		if len(location.Line) != 1 || location.Line[0] == nil {
			return nil, fmt.Errorf("file io location %d requires one function line", location.Id)
		}
		decoder.locations[location.Id] = location
	}
	for _, function := range profile.Function {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if function == nil || function.Id == 0 || decoder.functions[function.Id] != nil {
			return nil, fmt.Errorf("file io has an invalid or duplicate function")
		}
		decoder.functions[function.Id] = function
	}
	return &decoder, nil
}

func (d *profileDecoder) sample(sample *profilev1.Sample) (stackIdentity, string, string, Stats, error) {
	var identity stackIdentity
	var err error
	if sample == nil || len(sample.Value) != len(ioSampleTypes) {
		return identity, "", "", Stats{}, fmt.Errorf("file io sample must contain three measured values")
	}
	for _, value := range sample.Value {
		if value < 0 {
			return identity, "", "", Stats{}, fmt.Errorf("file io values must be nonnegative")
		}
	}
	identity, err = d.identity(sample)
	if err != nil {
		return identity, "", "", Stats{}, err
	}
	var direction, outcome string
	for _, label := range identity.Labels {
		switch label.Name {
		case "direction":
			if direction != "" || label.StringValue == "" {
				return identity, "", "", Stats{}, fmt.Errorf("file io requires one direction label")
			}
			direction = label.StringValue
		case "result":
			if outcome != "" || label.StringValue == "" {
				return identity, "", "", Stats{}, fmt.Errorf("file io requires one result label")
			}
			outcome = label.StringValue
		}
	}
	if direction != DirectionRead && direction != DirectionWrite {
		return identity, "", "", Stats{}, fmt.Errorf("file io direction must be read or write")
	}
	if outcome != "success" && outcome != "error" {
		return identity, "", "", Stats{}, fmt.Errorf("unsupported file io result %q", outcome)
	}
	stats := Stats{
		Bytes:      sample.Value[0],
		Count:      sample.Value[1],
		DurationNS: sample.Value[2],
	}
	if stats.Count == 0 || (outcome == "error" && stats.Bytes != 0) {
		return identity, "", "", Stats{}, fmt.Errorf("file io sample has inconsistent returned bytes and operation count")
	}
	return identity, direction, outcome, stats, nil
}

func (d *profileDecoder) text(index int64) (string, error) {
	if index < 0 || index >= int64(len(d.profile.StringTable)) {
		return "", fmt.Errorf("file io profile references missing string %d", index)
	}

	return d.profile.StringTable[index], nil
}

func (d *profileDecoder) identity(sample *profilev1.Sample) (stackIdentity, error) {
	var identity stackIdentity
	for i := len(sample.LocationId) - 1; i >= 0; i-- {
		location := d.locations[sample.LocationId[i]]
		if location == nil {
			return identity, fmt.Errorf("file io sample references missing location %d", sample.LocationId[i])
		}
		line := location.Line[0]
		function := d.functions[line.FunctionId]
		if function == nil {
			return identity, fmt.Errorf("file io location %d references missing function %d", location.Id, line.FunctionId)
		}
		name, err := d.text(function.Name)
		if err != nil {
			return identity, err
		}
		filename, err := d.text(function.Filename)
		if err != nil {
			return identity, err
		}
		identity.Frames = append(identity.Frames, types.ProfileFrame{
			Name: name,
			File: filename,
			Line: line.Line,
		})
	}
	for _, label := range sample.Label {
		if label == nil || label.Str == 0 {
			return identity, fmt.Errorf("file io profile requires string labels")
		}
		name, err := d.text(label.Key)
		if err != nil {
			return identity, err
		}
		value, err := d.text(label.Str)
		if err != nil {
			return identity, err
		}
		identity.Labels = append(identity.Labels, types.ProfileStringLabel(name, value))
	}
	labels, err := types.NormalizeLabels(identity.Labels)
	if err != nil {
		return identity, err
	}
	identity.Labels = labels

	return identity, nil
}
