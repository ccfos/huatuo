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

package matcher

import (
	"fmt"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/pkg/observation"
)

// ContainerMatcher filters *pod.Container instances using pre-compiled FieldMatcher
// include/exclude semantics. Construct via NewContainerMatcher.
//
// A nil ContainerMatcher always returns true (match-all semantics).
type ContainerMatcher struct {
	*inclusionMatcher[*pod.Container]
}

// NewContainerMatcher compiles include and exclude FieldSpecs into a ContainerMatcher.
// Returns an error if any pattern is invalid.
func NewContainerMatcher(include, exclude []FieldSpec[*pod.Container]) (*ContainerMatcher, error) {
	im, err := newInclusionMatcher(include, exclude)
	if err != nil {
		return nil, err
	}
	return &ContainerMatcher{im}, nil
}

// ContainerFilter holds the include and exclude rules applied to discovered containers.
type ContainerFilter struct {
	Included []*Rule `toml:"Included,omitempty"`
	Excluded []*Rule `toml:"Excluded,omitempty"`
}

func (f *ContainerFilter) Clone() *ContainerFilter {
	if f == nil {
		return nil
	}
	return &ContainerFilter{
		Included: CloneRules(f.Included),
		Excluded: CloneRules(f.Excluded),
	}
}

// UsesField reports whether the filter explicitly selects or excludes a field.
func (f *ContainerFilter) UsesField(field string) bool {
	if f == nil {
		return false
	}
	for _, rules := range [][]*Rule{f.Included, f.Excluded} {
		for _, r := range rules {
			if r != nil && r.Field == field && r.Pattern != "" {
				return true
			}
		}
	}
	return false
}

func (f *ContainerFilter) Build() (*ContainerMatcher, error) {
	if f == nil {
		return nil, nil
	}
	included, err := rulesAsContainerSpecs(f.Included)
	if err != nil {
		return nil, fmt.Errorf("included: %w", err)
	}
	excluded, err := rulesAsContainerSpecs(f.Excluded)
	if err != nil {
		return nil, fmt.Errorf("excluded: %w", err)
	}
	return NewContainerMatcher(included, excluded)
}

// Match reports whether c passes the filter: present in the include set
// (when one is configured) and absent from the exclude set.
// A nil ContainerMatcher always returns true.
func (cm *ContainerMatcher) Match(c *pod.Container) bool {
	if cm == nil {
		return true
	}
	return cm.inclusionMatcher.match(c)
}

// rulesAsContainerSpecs converts rules with non-empty Field and Pattern into FieldSpecs.
func rulesAsContainerSpecs(rules []*Rule) ([]FieldSpec[*pod.Container], error) {
	specs := make([]FieldSpec[*pod.Container], 0, len(rules))
	for _, r := range rules {
		if r == nil || r.Field == "" || r.Pattern == "" {
			continue
		}
		extract := containerFieldExtractor(r.Field)
		if extract == nil {
			return nil, fmt.Errorf("unsupported container filter field %q", r.Field)
		}
		specs = append(specs, FieldSpec[*pod.Container]{
			Name:    r.Field,
			Pattern: r.Pattern,
			Extract: extract,
		})
	}
	return specs, nil
}

func containerFieldExtractor(field string) func(*pod.Container) string {
	switch field {
	case observation.FieldContainerNamespace:
		return func(c *pod.Container) string { return c.LabelNamespace() }
	case observation.FieldContainerHostname:
		return func(c *pod.Container) string { return c.Hostname }
	case observation.FieldContainerType:
		return func(c *pod.Container) string { return c.Type.String() }
	case observation.FieldContainerQoS:
		return func(c *pod.Container) string { return c.Qos.String() }
	default:
		return nil
	}
}
