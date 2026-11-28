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

func labelStringValues(filter *LabelFilter) ([]string, error) {
	values := make([]string, 0, len(filter.Values))
	for i := range filter.Values {
		value := &filter.Values[i]
		if err := validateValue(value); err != nil {
			return nil, err
		}
		if value.Kind != ValueKindString {
			return nil, invalid("label %q requires string values", filter.Name)
		}
		values = append(values, *value.String)
	}
	return values, nil
}
