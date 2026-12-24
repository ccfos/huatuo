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
	"slices"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	phlaremodel "github.com/grafana/pyroscope/pkg/model"
)

func buildFlameGraph(
	ctx context.Context,
	profile *googlev1.Profile,
	sampleTypeIndex int,
	maxNodes int64,
	grouping flameGraphGrouping,
) (*querierv1.FlameGraph, error) {
	tree := new(phlaremodel.Tree)

	locationMap := make(map[uint64]*googlev1.Location, len(profile.Location))
	for _, loc := range profile.Location {
		if loc == nil {
			continue
		}

		locationMap[loc.Id] = loc
	}

	functionMap := make(map[uint64]*googlev1.Function, len(profile.Function))
	for _, fn := range profile.Function {
		if fn == nil {
			continue
		}

		functionMap[fn.Id] = fn
	}

	for _, sample := range profile.Sample {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sample == nil || len(sample.Value) <= sampleTypeIndex {
			continue
		}

		value := sample.Value[sampleTypeIndex]

		stack := make([]string, 0, len(sample.LocationId)+2)
		for _, locId := range sample.LocationId {
			loc, exists := locationMap[locId]
			if !exists || len(loc.Line) == 0 {
				continue
			}

			// Get the first line entry (primary function)
			line := loc.Line[0]
			if line == nil {
				continue
			}

			fn, exists := functionMap[line.FunctionId]
			if !exists {
				continue
			}

			funcName, ok := profileString(profile.StringTable, fn.Name)
			if !ok {
				continue
			}

			stack = append(stack, funcName)
		}

		// Give a genuinely missing stack a display name only after aggregation.
		// Invalid location references must never acquire a synthetic frame.
		if len(stack) == 0 {
			if len(sample.LocationId) != 0 || grouping.missingStack == "" {
				continue
			}
			stack = append(stack, grouping.missingStack)
		}

		if len(grouping.keys) != 0 {
			stack = grouping.appendFrames(profile.StringTable, sample, stack)
		}

		// pprof stores the leaf first, while InsertStack expects the root first.
		slices.Reverse(stack)
		tree.InsertStack(value, stack...)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	graph := phlaremodel.NewFlameGraph(tree, maxNodes)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return graph, nil
}
