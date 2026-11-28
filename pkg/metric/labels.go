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

package metric

import "github.com/ccfos/huatuo/pkg/observation"

// QueryLabels describes common identity selectors, including optional container labels.
func QueryLabels(scope observation.Scope) ([]observation.LabelDefinition, error) {
	result, err := observation.MetadataLabels(scope)
	if err != nil {
		return nil, err
	}
	for i := range result {
		result[i].Operators = []string{"eq", "ne", "in", "regex", "not_regex"}
	}
	return result, nil
}
