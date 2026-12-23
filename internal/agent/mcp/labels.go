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

package mcp

import "slices"

func parseLabelFilterValue(filter *LabelFilter) (string, error) {
	if filter.Name == "" {
		return "", invalid("filter name must not be empty")
	}
	if filter.Operator != FilterOperatorEqual {
		return "", invalid("filter %q only supports operator eq", filter.Name)
	}
	if len(filter.Values) != 1 {
		return "", invalid("filter %q requires exactly one value", filter.Name)
	}
	value := &filter.Values[0]
	if err := validateValue(value); err != nil {
		return "", err
	}
	if value.Kind != ValueKindString {
		return "", invalid("filter %q requires a string value", filter.Name)
	}
	if *value.String == "" {
		return "", invalid("filter %q requires a nonempty string", filter.Name)
	}
	return *value.String, nil
}

func filterEqualityLabels(definitions []LabelDefinition) []LabelDefinition {
	result := make([]LabelDefinition, 0, len(definitions))
	for i := range definitions {
		if !slices.Contains(definitions[i].Operators, string(FilterOperatorEqual)) {
			continue
		}
		result = append(result, definitions[i])
		// MCP owns its advertised capabilities; lower layers retain their operators.
		result[len(result)-1].Operators = []string{string(FilterOperatorEqual)}
	}
	return result
}
