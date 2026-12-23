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

package observation

import "fmt"

// LabelDefinition describes logical query capabilities, without storage paths.
type LabelDefinition struct {
	Name      string   `json:"name"`
	Help      string   `json:"help"`
	ValueKind string   `json:"value_kind"`
	Unit      string   `json:"unit,omitempty"`
	Operators []string `json:"operators,omitempty"`
}

// MetadataLabels describes the identity fields applicable to a target scope.
// Unknown scope includes optional container fields for mixed-scope catalogs.
func MetadataLabels(scope Scope) ([]LabelDefinition, error) {
	if scope != ScopeTypeUnknown && scope != ScopeTypeHost && scope != ScopeTypeContainer {
		return nil, fmt.Errorf("unsupported metadata scope %q", scope)
	}
	result := []LabelDefinition{
		{
			Name:      FieldRegion,
			Help:      "Region",
			ValueKind: "string",
		},
		{
			Name:      FieldHostname,
			Help:      "Node hostname",
			ValueKind: "string",
		},
	}
	if scope != ScopeTypeHost {
		result = append(
			result,
			LabelDefinition{
				Name:      FieldContainerID,
				Help:      "Container ID",
				ValueKind: "string",
			},
			LabelDefinition{
				Name:      FieldContainerName,
				Help:      "Container name",
				ValueKind: "string",
			},
			LabelDefinition{
				Name:      FieldContainerHostname,
				Help:      "Container hostname",
				ValueKind: "string",
			},
			LabelDefinition{
				Name:      FieldContainerNamespace,
				Help:      "Container namespace",
				ValueKind: "string",
			},
			LabelDefinition{
				Name:      FieldContainerType,
				Help:      "Container workload type",
				ValueKind: "string",
			},
			LabelDefinition{
				Name:      FieldContainerQoS,
				Help:      "Container quality of service",
				ValueKind: "string",
			},
		)
	}
	return result, nil
}
