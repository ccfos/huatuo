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

package window

import (
	"context"
	"fmt"
	"slices"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	"github.com/ccfos/huatuo/pkg/types"
)

// SampleTypes preserves the value positions even if a dictionary reference is invalid.
func SampleTypes(p *profilev1.Profile) []types.SampleType {
	sampleTypes := make([]types.SampleType, len(p.SampleType))
	for i, st := range p.SampleType {
		if st == nil || st.Type < 0 || st.Type >= int64(len(p.StringTable)) ||
			st.Unit < 0 || st.Unit >= int64(len(p.StringTable)) {
			continue
		}
		sampleTypes[i] = types.SampleType{
			Type: p.StringTable[st.Type],
			Unit: p.StringTable[st.Unit],
		}
	}
	return sampleTypes
}

// Encode wraps the pprof and its delivery metadata for JSON output.
func Encode(ctx context.Context, w *types.AggregationWindow) (*types.ProfilingWindow, error) {
	p, err := BuildProfile(ctx, w)
	if err != nil {
		return nil, err
	}

	return &types.ProfilingWindow{
		TracerID:              w.TracerID,
		TracerStartedUnixNano: w.TracerStartedUnixNano,
		ContainerID:           w.ContainerID,
		ProfileType:           w.ProfileType,
		Profile:               p,
		DroppedSamples:        w.DroppedSamples,
	}, nil
}

// PrimarySampleType checks that the declared metric is present in the sample types.
// Single-metric producers can omit the list.
func PrimarySampleType(profileType string, sampleTypes []types.SampleType) (types.SampleType, error) {
	parts, err := Metadata(profileType)
	if err != nil {
		return types.SampleType{}, err
	}

	primary := types.SampleType{
		Type: parts[1],
		Unit: parts[2],
	}
	if len(sampleTypes) != 0 && !slices.Contains(sampleTypes, primary) {
		return types.SampleType{}, fmt.Errorf("profile %q lacks its primary sample type", profileType)
	}
	for _, sampleType := range sampleTypes {
		if sampleType.Type == "" || sampleType.Unit == "" {
			return types.SampleType{}, fmt.Errorf("profiling sample type and unit are required")
		}
	}
	return primary, nil
}

// BuildProfile trusts internally constructed windows; external callers must
// Validate first. Values are already in their final units, with no period.
func BuildProfile(ctx context.Context, w *types.AggregationWindow) (*profilev1.Profile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	primary, err := PrimarySampleType(w.ProfileType, w.SampleTypes)
	if err != nil {
		return nil, err
	}

	a := &w.Aggregated
	p := &profilev1.Profile{
		TimeNanos:     a.TimeNanos,
		DurationNanos: a.DurationNanos,
		StringTable:   []string{""},
	}
	strings := map[string]int64{"": 0}
	intern := func(s string) int64 {
		if id, ok := strings[s]; ok {
			return id
		}

		id := int64(len(p.StringTable))
		strings[s] = id
		p.StringTable = append(p.StringTable, s)

		return id
	}
	sampleTypes := w.SampleTypes
	if len(sampleTypes) == 0 {
		sampleTypes = []types.SampleType{primary}
	}
	for _, sampleType := range sampleTypes {
		typ := &profilev1.ValueType{
			Type: intern(sampleType.Type),
			Unit: intern(sampleType.Unit),
		}
		p.SampleType = append(p.SampleType, typ)
		if len(sampleTypes) > 1 && sampleType == primary {
			p.DefaultSampleType = typ.Type
		}
	}
	// The same dictionary frame can occur in both user and kernel stacks.
	type locationKey struct {
		frameID  uint32
		isKernel bool
	}
	locations := make(map[locationKey]uint64, len(a.Frames))

	var emptyLabelString int64
	p.Sample = make([]*profilev1.Sample, 0, len(a.Samples))
	for i := range a.Samples {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		s := &a.Samples[i]
		if len(s.Value) != len(sampleTypes) {
			return nil, fmt.Errorf(
				"sample %d has %d values, want %d",
				i,
				len(s.Value),
				len(sampleTypes),
			)
		}
		sample := &profilev1.Sample{Value: s.Value}
		for stackIndex, stackID := range [2]uint32{s.KernelStack, s.UserStack} {
			if stackID == 0 {
				continue
			}

			stack := a.Stacks[stackID-1]
			for j := len(stack) - 1; j >= 0; j-- {
				key := locationKey{
					frameID:  stack[j],
					isKernel: stackIndex == 0,
				}
				id := locations[key]
				if id == 0 {
					f := &a.Frames[key.frameID]
					name := f.Name
					if key.isKernel {
						name += "_[k]"
					}

					id = uint64(len(p.Location)) + 1
					locations[key] = id
					p.Function = append(p.Function, &profilev1.Function{
						Id:         id,
						Name:       intern(name),
						SystemName: intern(name),
						Filename:   intern(f.File),
					})
					p.Location = append(p.Location, &profilev1.Location{
						Id: id,
						Line: []*profilev1.Line{{
							FunctionId: id,
							Line:       f.Line,
						}},
					})
				}

				sample.LocationId = append(sample.LocationId, id)
			}
		}

		for _, label := range Labels(a, s) {
			item := &profilev1.Label{Key: intern(label.Name)}
			if label.Kind == types.ProfileLabelString {
				item.Str = intern(label.StringValue)
				if item.Str == 0 {
					if emptyLabelString == 0 {
						emptyLabelString = int64(len(p.StringTable))
						p.StringTable = append(p.StringTable, "")
					}

					item.Str = emptyLabelString
				}
			} else {
				item.Num = label.NumberValue
				item.NumUnit = intern(label.NumberUnit)
			}

			sample.Label = append(sample.Label, item)
		}

		p.Sample = append(p.Sample, sample)
	}

	return p, nil
}
