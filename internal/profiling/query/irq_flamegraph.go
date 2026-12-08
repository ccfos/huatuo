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

	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
)

const (
	legacyIRQContextLabel = "irq"
	legacyIRQVectorLabel  = "softirq_vector"
)

var irqFlameGraphGrouping = struct {
	context string
	comm    string
	vector  string
	pid     string
}{
	context: types.ProfileLabelIRQContext,
	comm:    types.ProfileLabelComm,
	vector:  types.ProfileLabelIRQVector,
	pid:     types.ProfileLabelPID,
}

// DefaultFlameGraphGroupingLabelKeys returns the ordered sample labels used by the default flame graph.
func DefaultFlameGraphGroupingLabelKeys(profileType string) ([]string, error) {
	if _, err := window.Metadata(profileType); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
	}

	if profileType == profiling.ProfileTypeIRQTracingSample {
		return []string{
			irqFlameGraphGrouping.context,
			irqFlameGraphGrouping.comm,
			irqFlameGraphGrouping.vector,
			irqFlameGraphGrouping.pid,
		}, nil
	}

	return []string{}, nil
}

func buildIRQFlameGraph(profile *googlev1.Profile, sampleTypeIndex int, maxNodes int64) *querierv1.FlameGraph {
	return buildFlameGraph(profile, sampleTypeIndex, maxNodes, func(sample *googlev1.Sample, stack []string) []string {
		category, group := irqSamplePrefixes(profile.StringTable, sample)
		var root string
		switch category {
		case "source":
			root = "source (total)"
		case "victim":
			root = "victim (total)"
		default:
			return stack
		}

		// Insert the groups before merging so identical stacks can retain distinct IRQ identities.
		if group != "" {
			stack = append(stack, group)
		}

		return append(stack, root)
	})
}

func irqSamplePrefixes(stringTable []string, sample *googlev1.Sample) (string, string) {
	var root, legacyRoot, comm, pid, irqType, vector, legacyVector string
	for _, label := range sample.Label {
		if label == nil {
			continue
		}
		name, _ := profileString(stringTable, label.Key)
		value, _ := profileString(stringTable, label.Str)
		switch name {
		case irqFlameGraphGrouping.context, legacyIRQContextLabel:
			if value == "source" || value == "victim" {
				if name == irqFlameGraphGrouping.context {
					root = value
				} else {
					legacyRoot = value
				}
			}
		case irqFlameGraphGrouping.comm:
			comm = value
		case irqFlameGraphGrouping.pid:
			pid = value
		case types.ProfileLabelIRQType:
			irqType = value
		case irqFlameGraphGrouping.vector:
			vector = value
		case legacyIRQVectorLabel:
			legacyVector = value
		}
	}

	if root == "" {
		root = legacyRoot
	}

	if vector == "" && legacyVector != "" {
		vector = legacyVector
		irqType = "softirq"
	}

	if root == "" || comm == "" || vector == "" || (root == "victim" && pid == "") {
		return root, ""
	}

	if irqType == "softirq" {
		vector = formatter.SoftIRQVectorName(vector)
	}

	if pid == "" {
		pid = "?"
	}

	return root, fmt.Sprintf("%s[%s(%s),%s]", root, comm, pid, vector)
}
