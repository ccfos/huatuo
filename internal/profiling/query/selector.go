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
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"
)

type Selector struct {
	DocumentFilter profilingstore.Filter
	SampleMatchers []*labels.Matcher
	documentLabels []observation.LabelDefinition
}

func (s *Selector) isDocumentLabel(name string) bool {
	for i := range s.documentLabels {
		if s.documentLabels[i].Name == name {
			return true
		}
	}
	return false
}

func ParseSelector(expression, profileType string) (*Selector, error) {
	matchers, err := parser.ParseMetricSelector(expression)
	if err != nil {
		return nil, fmt.Errorf("%w: parse selector: %w", ErrInvalidQuery, err)
	}

	selector := &Selector{}
	// The type matcher may follow a label whose level depends on that type.
	if profileType == "" {
		for _, matcher := range matchers {
			if matcher.Name == "__profile_type__" || matcher.Name == "profile_type" {
				profileType = matcher.Value
				break
			}
		}
	}
	var samples []types.ProfileLabelDefinition
	if profileType != "" {
		// Historical profiles without a declaration keep all document labels.
		samples, _ = profiling.SampleLabels(profileType)
	}
	selector.documentLabels, err = documentLabels(observation.ScopeTypeUnknown, samples)
	if err != nil {
		return nil, err
	}
	var documentMatchers []*labels.Matcher
	for _, matcher := range matchers {
		switch matcher.Name {
		case "id":
			matcher.Name = "tracer_id"
		case "__profile_type__":
			matcher.Name = "profile_type"
		case "tracer_name", "tracer_type":
			return nil, fmt.Errorf("%w: unsupported document label %q", ErrInvalidQuery, matcher.Name)
		}
		if selector.isDocumentLabel(matcher.Name) {
			documentMatchers = append(documentMatchers, matcher)
			continue
		}

		if strings.HasPrefix(matcher.Name, "__") {
			return nil, fmt.Errorf("%w: unsupported reserved label %q", ErrInvalidQuery, matcher.Name)
		}

		if matcher.Type != labels.MatchEqual && matcher.Type != labels.MatchRegexp {
			return nil, fmt.Errorf("%w: sample label %q only supports = and =~", ErrInvalidQuery, matcher.Name)
		}

		selector.SampleMatchers = append(selector.SampleMatchers, matcher)
	}

	selector.DocumentFilter.ProfileType = profileType
	if err := resolveProfileMatchers(&selector.DocumentFilter, documentMatchers, profileType); err != nil {
		return nil, err
	}
	for _, matcher := range selector.SampleMatchers {
		if !profiling.SupportsStoredSampleLabel(selector.DocumentFilter.ProfileType, matcher.Name) {
			return nil, fmt.Errorf("%w: sample label %q is unavailable for profile type %q", ErrInvalidQuery, matcher.Name, selector.DocumentFilter.ProfileType)
		}
	}

	return selector, nil
}
