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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
)

type flameGraphGrouping struct {
	profileType string
	keys        []string
}

func flameGraphGroupingForType(profileType string) flameGraphGrouping {
	keys := []string{}
	switch profileType {
	case profiling.ProfileTypeIRQTracingSample:
		keys = []string{types.ProfileLabelIRQContext, types.ProfileLabelComm, types.ProfileLabelPID, types.ProfileLabelIRQVector}
	case profiling.ProfileTypeIOBytes, profiling.ProfileTypeIOLatency:
		keys = []string{
			types.ProfileLabelComm, types.ProfileLabelPID,
			types.ProfileLabelSampleContainerID, observation.FieldContainerHostname,
			types.ProfileLabelIODirection,
		}
	case profiling.ProfileTypeCpuSample:
		keys = []string{types.ProfileLabelComm, types.ProfileLabelPID, types.ProfileLabelJavaEntry}
	case profiling.ProfileTypeOffCpuSample:
		keys = []string{types.ProfileLabelComm, types.ProfileLabelPID, types.ProfileLabelOffCPUReason}
	case profiling.ProfileTypeDloadSample:
		keys = []string{types.ProfileLabelStackScope, types.ProfileLabelComm, types.ProfileLabelPID}
	}
	return flameGraphGrouping{profileType: profileType, keys: keys}
}

// DefaultFlameGraphGroupingLabelKeys returns the ordered sample labels used by the default flame graph.
func DefaultFlameGraphGroupingLabelKeys(profileType string) ([]string, error) {
	if _, err := window.Metadata(profileType); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
	}
	return flameGraphGroupingForType(profileType).keys, nil
}

// Normalize historical numeric grouping labels after filtering. The profile
// merger only includes string label values in its sample identity.
func (g flameGraphGrouping) normalizeNumericLabels(profile *googlev1.Profile) {
	if len(g.keys) == 0 || g.profileType == profiling.ProfileTypeDloadSample {
		return
	}

	var indexes map[string]int64
	for _, sample := range profile.Sample {
		if sample == nil {
			continue
		}
		for _, label := range sample.Label {
			if label == nil || label.Str != 0 || label.Num < 0 {
				continue
			}
			name, _ := profileString(profile.StringTable, label.Key)
			if (name != types.ProfileLabelPID && name != types.ProfileLabelIRQVector) || !slices.Contains(g.keys, name) {
				continue
			}
			unit, ok := profileString(profile.StringTable, label.NumUnit)
			if !ok || unit != "" {
				continue
			}
			if indexes == nil {
				indexes = make(map[string]int64)
			}
			value := strconv.FormatInt(label.Num, 10)
			id, ok := indexes[value]
			if !ok {
				id = int64(len(profile.StringTable))
				indexes[value] = id
				profile.StringTable = append(profile.StringTable, value)
			}
			label.Str, label.Num, label.NumUnit = id, 0, 0
		}
	}
}

func (g flameGraphGrouping) appendFrames(stringTable []string, sample *googlev1.Sample, stack []string) []string {
	var values [5]string
	var javaEntries []string
	var irqType string
	for _, label := range sample.Label {
		if label == nil {
			continue
		}
		key, _ := profileString(stringTable, label.Key)
		if i := slices.Index(g.keys, key); i >= 0 {
			value, _ := profileString(stringTable, label.Str)
			if key == types.ProfileLabelJavaEntry && values[i] != "" {
				if value != "" && value != values[i] {
					javaEntries = append(javaEntries, value)
				}
				continue
			}
			values[i] = value
		} else if key == types.ProfileLabelIRQType && g.profileType == profiling.ProfileTypeIRQTracingSample {
			irqType, _ = profileString(stringTable, label.Str)
		}
	}

	switch g.profileType {
	case profiling.ProfileTypeIRQTracingSample:
		category := values[0]
		if category != "source" && category != "victim" {
			return stack
		}
		if values[1] != "" && values[2] != "" && values[3] != "" {
			if irqType == "softirq" {
				values[3] = formatter.SoftIRQVectorName(values[3])
			}
			stack = append(stack, formatFlameGraphGroup(g.keys, values[:len(g.keys)]))
		}
		stack = append(stack, formatFlameGraphGroup(g.keys[:1], values[:1]))
	case profiling.ProfileTypeIOBytes, profiling.ProfileTypeIOLatency:
		// The stack is leaf-first. Append direction before the process to group by process first.
		if values[4] != "" {
			stack = append(stack, formatFlameGraphGroup(g.keys[4:], values[4:]))
		}
		if values[0] != "" && values[1] != "" {
			stack = append(stack, formatFlameGraphGroup(g.keys[:4], values[:4]))
		}
	case profiling.ProfileTypeCpuSample, profiling.ProfileTypeOffCpuSample:
		if values[0] == "" || values[1] == "" {
			return stack
		}
		keys := g.keys
		groupValues := values[:len(keys)]
		if len(javaEntries) > 0 {
			javaEntries = append(javaEntries, values[2])
			slices.Sort(javaEntries)
			javaEntries = slices.Compact(javaEntries)
			// Repeat the key for each value so distinct sets cannot share a frame name.
			keys = append([]string{keys[0], keys[1]}, slices.Repeat(keys[2:3], len(javaEntries))...)
			groupValues = append(groupValues[:2], javaEntries...)
		}
		stack = append(stack, formatFlameGraphGroup(keys, groupValues))
	case profiling.ProfileTypeDloadSample:
		scope := observation.Scope(values[0])
		// Dload encodes one synthetic user frame outside the kernel stack.
		// Preserve raw frames when that structure cannot be established.
		if len(stack) < 2 || len(stack) != len(sample.LocationId) ||
			(scope != observation.ScopeTypeContainer && scope != observation.ScopeTypeHost) {
			return stack
		}
		root := stack[len(stack)-1]
		if root == "" || strings.HasSuffix(root, "_[k]") || (root == "host") != (scope == observation.ScopeTypeHost) {
			return stack
		}
		for _, frame := range stack[:len(stack)-1] {
			if !strings.HasSuffix(frame, "_[k]") {
				return stack
			}
		}
		stack = stack[:len(stack)-1]
		if values[1] != "" || values[2] != "" {
			stack = append(stack, formatFlameGraphGroup(g.keys[1:], values[1:3]))
		}
		if scope == observation.ScopeTypeContainer {
			return append(stack, formatFlameGraphGroup([]string{types.ProfileLabelStackScope, "container"}, []string{values[0], root}))
		}
		stack = append(stack, formatFlameGraphGroup(g.keys[:1], values[:1]))
	}
	return stack
}

func formatFlameGraphGroup(keys, values []string) string {
	var result strings.Builder
	result.WriteByte('[')
	first := true
	for i, key := range keys {
		value := values[i]
		if value == "" {
			continue
		}
		if !first {
			result.WriteByte(',')
		}
		first = false
		result.WriteString(key)
		result.WriteByte('=')
		if strings.ContainsAny(value, `,=[]"\`) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			value = strconv.Quote(value)
		}
		result.WriteString(value)
	}
	result.WriteByte(']')
	return result.String()
}
