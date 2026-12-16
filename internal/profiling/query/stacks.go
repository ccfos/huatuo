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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

// Frame retains the available symbol and module identity used for matching.
type Frame struct {
	ID       string `json:"id"`
	Function string `json:"function,omitempty"`
	Module   string `json:"module,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int64  `json:"line,omitempty"`
	Address  string `json:"address,omitempty"`
}

type Stack struct {
	Frames []Frame
	Weight float64
}

type StackResult struct {
	Stacks              []Stack
	SampleType          string
	Unit                string
	SampleCount         uint64
	TotalWeight         float64
	HasReportedLoss     bool
	HasUnresolvedFrames bool
}

// SelectStacks uses the same bounded reader and sample validation as flamegraphs.
// It retains complete stacks before any presentation truncation or comparison.
func (s *ProfileQueryService) SelectStacks(ctx context.Context, selector *Selector) (_ StackResult, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(ctx, returnedErr) }()
	if selector == nil || selector.DocumentFilter.Window == nil || selector.DocumentFilter.ProfileType == "" {
		return StackResult{}, fmt.Errorf("%w: stack query requires a type and observation window", ErrInvalidQuery)
	}
	filter := &selector.DocumentFilter
	metadata, err := window.Metadata(filter.ProfileType)
	if err != nil {
		return StackResult{}, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
	}
	result := StackResult{
		Stacks:     []Stack{},
		SampleType: metadata[1],
		Unit:       metadata[2],
	}
	index := map[string]int{}
	copyFilter := *filter
	err = s.visitSelectedProfileDocuments(ctx, &copyFilter, maxProfileQueryRecords, func(document *profilingstore.Document) error {
		profile := document.ProfileData.Profile
		if document.ProfileData.Metrics != nil {
			for _, count := range document.ProfileData.Metrics.DroppedSamples {
				if count > 0 {
					result.HasReportedLoss = true
				}
			}
		}
		sampleIndex := -1
		for i, typ := range profile.SampleType {
			if typ == nil {
				continue
			}
			name, _ := profileString(profile.StringTable, typ.Type)
			unit, _ := profileString(profile.StringTable, typ.Unit)
			if name == result.SampleType && unit == result.Unit {
				sampleIndex = i
				break
			}
		}
		if sampleIndex < 0 {
			return fmt.Errorf("stored profile sample type does not match selector")
		}
		locations := make(map[uint64]*googlev1.Location, len(profile.Location))
		functions := make(map[uint64]*googlev1.Function, len(profile.Function))
		mappings := make(map[uint64]*googlev1.Mapping, len(profile.Mapping))
		for _, location := range profile.Location {
			if location != nil {
				locations[location.Id] = location
			}
		}
		for _, function := range profile.Function {
			if function != nil {
				functions[function.Id] = function
			}
		}
		for _, mapping := range profile.Mapping {
			if mapping != nil {
				mappings[mapping.Id] = mapping
			}
		}
		for _, sample := range profile.Sample {
			if err := ctx.Err(); err != nil {
				return err
			}
			if sample == nil || sampleIndex >= len(sample.Value) || sample.Value[sampleIndex] < 0 {
				return fmt.Errorf("stored profile contains invalid sample values")
			}
			matched, err := matchSampleLabels(profile, sample, selector.SampleMatchers)
			if err != nil {
				return err
			}
			if !matched {
				continue
			}
			weight := float64(sample.Value[sampleIndex])
			result.TotalWeight += weight
			result.SampleCount++
			if math.IsInf(result.TotalWeight, 0) {
				return fmt.Errorf("profile total weight overflows float64")
			}
			if len(sample.LocationId) == 0 && filter.ProfileType == profiling.ProfileTypeFilesystemIO {
				// IO retains measured returns even when no stack was recorded.
				if weight > 0 {
					result.HasUnresolvedFrames = true
				}
				continue
			}
			frames := make([]Frame, 0, len(sample.LocationId))
			for _, id := range sample.LocationId {
				if err := ctx.Err(); err != nil {
					return err
				}
				location := locations[id]
				if location == nil {
					return fmt.Errorf("stored profile references missing location %d", id)
				}
				module := ""
				if mapping := mappings[location.MappingId]; mapping != nil {
					file, _ := profileString(profile.StringTable, mapping.Filename)
					build, _ := profileString(profile.StringTable, mapping.BuildId)
					if file != "" || build != "" {
						module = file + "@" + build
					}
				}
				if len(location.Line) == 0 {
					if module == "" || location.Address == 0 {
						return fmt.Errorf("stored unsymbolized frame has no module identity")
					}
					frame := Frame{
						Module:  module,
						Address: strconv.FormatUint(location.Address, 16),
					}
					frame.ID = frameIdentity(&frame)

					frames = append(frames, frame)
				}
				for _, line := range location.Line {
					if line == nil {
						return fmt.Errorf("stored profile has a nil source line")
					}
					function := functions[line.FunctionId]
					if function == nil {
						return fmt.Errorf("stored profile references missing function %d", line.FunctionId)
					}
					name, ok := profileString(profile.StringTable, function.Name)
					if !ok || name == "" {
						return fmt.Errorf("stored profile has an invalid function name")
					}
					file, _ := profileString(profile.StringTable, function.Filename)
					frame := Frame{
						Function: name,
						Module:   module,
						File:     file,
						Line:     line.Line,
					}
					frame.ID = frameIdentity(&frame)
					if frame.Module == "" && frame.File == "" {
						result.HasUnresolvedFrames = true
						// Keep unresolved observations distinct across windows; a display name
						// alone cannot establish that two samples refer to the same code frame.
						identity, err := json.Marshal([]string{document.Region, document.Hostname, document.TracerID, document.StartedTimestamp.FormatUTC(), strconv.FormatUint(location.Id, 10), frame.ID})
						if err != nil {
							return err
						}
						hash := sha256.Sum256(identity)
						frame.ID = hex.EncodeToString(hash[:])
					}
					frames = append(frames, frame)
				}
			}
			if len(frames) == 0 {
				return fmt.Errorf("stored profile sample has no stack identity")
			}
			slices.Reverse(frames)
			data, err := json.Marshal(frames)
			if err != nil {
				return err
			}
			key := string(data)
			entry, found := index[key]
			if !found {
				entry = len(result.Stacks)
				index[key] = entry
				result.Stacks = append(result.Stacks, Stack{Frames: frames})
			}
			result.Stacks[entry].Weight += weight
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrProfilesAbsent) {
		return StackResult{}, err
	}
	slices.SortFunc(result.Stacks, func(a, b Stack) int {
		if a.Weight != b.Weight {
			if a.Weight > b.Weight {
				return -1
			}
			return 1
		}
		aa, _ := json.Marshal(a.Frames)
		bb, _ := json.Marshal(b.Frames)
		return strings.Compare(string(aa), string(bb))
	})
	return result, nil
}

func frameIdentity(frame *Frame) string {
	data, _ := json.Marshal(frame)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// Hotspot describes a function across all matching stacks.
type Hotspot struct {
	Frame       Frame
	SelfWeight  float64
	TotalWeight float64
}

// AggregateHotspots merges source lines while retaining module and unresolved identities.
func AggregateHotspots(result *StackResult, sortBy string) []Hotspot {
	nodes := make(map[string]*Hotspot)
	for i := range result.Stacks {
		stack := &result.Stacks[i]
		visited := make(map[string]bool, len(stack.Frames))
		for j := range stack.Frames {
			frame := stack.Frames[j]
			if frame.Function != "" && (frame.Module != "" || frame.File != "") {
				frame.ID = ""
				frame.Line = 0
				frame.Address = ""
				frame.ID = frameIdentity(&frame)
			}
			node := nodes[frame.ID]
			if node == nil {
				node = &Hotspot{Frame: frame}
				nodes[frame.ID] = node
			}
			if !visited[frame.ID] {
				node.TotalWeight += stack.Weight
				visited[frame.ID] = true
			}
			if j == len(stack.Frames)-1 {
				node.SelfWeight += stack.Weight
			}
		}
	}
	resultNodes := make([]Hotspot, 0, len(nodes))
	for _, node := range nodes {
		resultNodes = append(resultNodes, *node)
	}
	sort.Slice(resultNodes, func(i, j int) bool {
		a, b := &resultNodes[i], &resultNodes[j]
		left, right := a.TotalWeight, b.TotalWeight
		if sortBy == "self" {
			left, right = a.SelfWeight, b.SelfWeight
		}
		if left != right {
			return left > right
		}
		return a.Frame.ID < b.Frame.ID
	})
	return resultNodes
}

type StackDifference struct {
	Frames         []Frame
	MatchStatus    string
	BaselineWeight float64
	TargetWeight   float64
	Delta          float64
	ChangeRatio    *float64
}

func CompareStacks(baseline, target *StackResult, normalization string) ([]StackDifference, error) {
	if baseline.HasReportedLoss || target.HasReportedLoss {
		return nil, fmt.Errorf("%w: reported sample loss prevents a complete Profile comparison", ErrInvalidQuery)
	}
	if baseline.HasUnresolvedFrames || target.HasUnresolvedFrames {
		return nil, fmt.Errorf("%w: Profile comparison requires identifiable stacks on both sides", ErrInvalidQuery)
	}
	if baseline.SampleCount == 0 || target.SampleCount == 0 {
		return nil, fmt.Errorf("%w: Profile comparison requires samples on both sides", ErrInvalidQuery)
	}
	if baseline.SampleType != target.SampleType || baseline.Unit != target.Unit {
		return nil, fmt.Errorf("%w: Profile sample types or units differ", ErrInvalidQuery)
	}
	baselineScale, targetScale := 1.0, 1.0
	switch normalization {
	case "none":
	case "total":
		if baseline.TotalWeight == 0 || target.TotalWeight == 0 {
			return nil, fmt.Errorf("%w: total normalization requires nonzero total weights", ErrInvalidQuery)
		}
		baselineScale, targetScale = baseline.TotalWeight, target.TotalWeight
	default:
		return nil, fmt.Errorf("%w: unsupported normalization %q", ErrInvalidQuery, normalization)
	}
	entries := map[string]*StackDifference{}
	for side, result := range []*StackResult{baseline, target} {
		for i := range result.Stacks {
			stack := &result.Stacks[i]
			for j := range stack.Frames {
				frame := &stack.Frames[j]
				if frame.Module == "" && frame.File == "" {
					return nil, fmt.Errorf("%w: frame %q lacks module or source identity for comparison", ErrInvalidQuery, frame.Function)
				}
			}
			data, err := json.Marshal(stack.Frames)
			if err != nil {
				return nil, err
			}
			key := string(data)
			item := entries[key]
			if item == nil {
				item = &StackDifference{Frames: slices.Clone(stack.Frames)}
				entries[key] = item
			}
			if side == 0 {
				item.BaselineWeight = stack.Weight / baselineScale
				item.MatchStatus = "baseline_only"
			} else {
				item.TargetWeight = stack.Weight / targetScale
				if item.MatchStatus == "baseline_only" {
					item.MatchStatus = "matched"
				} else {
					item.MatchStatus = "target_only"
				}
			}
		}
	}
	differences := make([]StackDifference, 0, len(entries))
	for _, item := range entries {
		item.Delta = item.TargetWeight - item.BaselineWeight
		if item.BaselineWeight != 0 {
			ratio := item.Delta / item.BaselineWeight
			if !math.IsInf(ratio, 0) && !math.IsNaN(ratio) {
				item.ChangeRatio = &ratio
			}
		}
		differences = append(differences, *item)
	}
	slices.SortFunc(differences, func(a, b StackDifference) int {
		if math.Abs(a.Delta) != math.Abs(b.Delta) {
			if math.Abs(a.Delta) > math.Abs(b.Delta) {
				return -1
			}
			return 1
		}
		aa, _ := json.Marshal(a.Frames)
		bb, _ := json.Marshal(b.Frames)
		return strings.Compare(string(aa), string(bb))
	})
	return differences, nil
}
