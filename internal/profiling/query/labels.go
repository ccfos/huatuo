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
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxProfileQuerySamples = 1_000_000
	maxProfileQueryLabels  = 10_000_000
	maxProfileLabelValues  = 1000
)

// LabelQueryLevel identifies where a query condition is evaluated.
type LabelQueryLevel uint8

const (
	LabelQueryLevelUnknown LabelQueryLevel = iota
	LabelQueryLevelDocument
	LabelQueryLevelSample
)

type QueryLabel struct {
	observation.LabelDefinition
	Level LabelQueryLevel
}

func documentLabels(profileType string, scope observation.Scope) ([]observation.LabelDefinition, error) {
	fields, err := profilingstore.QueryLabels(scope)
	if profileType == profiling.ProfileTypeFilesystemIO {
		fields = slices.DeleteFunc(fields, func(field observation.LabelDefinition) bool {
			return types.IsIOProfileContainerLabel(field.Name)
		})
	}
	return fields, err
}

// QueryLabels composes owned document and sample declarations for catalog and matching.
func QueryLabels(profileTypeID string, scope observation.Scope) ([]QueryLabel, error) {
	documents, err := documentLabels(profileTypeID, scope)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
	}
	result := make([]QueryLabel, 0, len(documents))
	seen := make(map[string]bool, len(documents))
	for i := range documents {
		definition := documents[i]
		if seen[definition.Name] {
			return nil, fmt.Errorf("%w: conflicting label definition %q", ErrInvalidQuery, definition.Name)
		}
		seen[definition.Name] = true
		result = append(result, QueryLabel{
			LabelDefinition: definition,
			Level:           LabelQueryLevelDocument,
		})
	}
	if profileTypeID != "" {
		samples, err := profiling.SampleLabels(profileTypeID)
		if err != nil {
			return result, fmt.Errorf("%w: %w", ErrInvalidQuery, err)
		}
		for i := range samples {
			sample := &samples[i]
			if seen[sample.Name] {
				return nil, fmt.Errorf("%w: conflicting label definition %q", ErrInvalidQuery, sample.Name)
			}
			seen[sample.Name] = true
			result = append(result, QueryLabel{
				LabelDefinition: observation.LabelDefinition{
					Name:      sample.Name,
					Help:      sample.Help,
					ValueKind: "string",
					Operators: []string{"eq", "regex"},
				},
				Level: LabelQueryLevelSample,
			})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// profileLabelValue uses the same representation for discovery and matching.
func profileLabelValue(profile *googlev1.Profile, label *googlev1.Label) (string, error) {
	if label.Str != 0 {
		value, ok := profileString(profile.StringTable, label.Str)
		if !ok {
			return "", fmt.Errorf("stored sample label has invalid string index %d", label.Str)
		}

		return value, nil
	}

	unit, ok := profileString(profile.StringTable, label.NumUnit)
	if !ok {
		return "", fmt.Errorf("stored sample label has invalid unit index %d", label.NumUnit)
	}

	value := strconv.FormatInt(label.Num, 10)
	if unit != "" {
		value += " " + unit
	}

	return value, nil
}

func matchSampleLabels(profile *googlev1.Profile, sample *googlev1.Sample, matchers []*labels.Matcher) (bool, error) {
	if sample == nil {
		return false, nil
	}

	for _, matcher := range matchers {
		present, matched := false, false
		for _, label := range sample.Label {
			if label == nil {
				return false, errors.New("stored sample contains a nil label")
			}

			name, ok := profileString(profile.StringTable, label.Key)
			if !ok {
				return false, fmt.Errorf("stored sample label has invalid key index %d", label.Key)
			}

			if name != matcher.Name {
				continue
			}

			present = true
			value, err := profileLabelValue(profile, label)
			if err != nil {
				return false, err
			}

			if matcher.Matches(value) {
				matched = true
				break
			}
		}
		// A missing label is distinct from an explicitly stored empty string.
		if !matched && (present || matcher.Type != labels.MatchRegexp || !matcher.Matches("")) {
			return false, nil
		}
	}

	return true, nil
}

func (s *ProfileQueryService) visitSelectedProfileDocuments(ctx context.Context, filter *profilingstore.Filter, maxRecords int, visit func(*profilingstore.Document) error) error {
	var metadata []string
	var err error
	if filter.ProfileType != "" {
		metadata, err = window.Metadata(filter.ProfileType)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidQuery, err)
		}
	}

	latestOnly := filter.ProfileType == profiling.ProfileTypePhysicalUsage
	if latestOnly && filter.ID == "" {
		return fmt.Errorf("%w: physical usage requires a single task id", ErrInvalidQuery)
	}

	filter.Limit = maxRecords + 1
	records, samples, labelCount := 0, 0, 0
	var latest *profilingstore.Document
	err = s.profileStorage.Search(ctx, filter, func(batch []*profilingstore.Document) error {
		if len(batch) > maxRecords-records {
			return fmt.Errorf("%w: matching profiles exceed %d records; narrow the time range or filters", ErrInvalidQuery, maxRecords)
		}

		records += len(batch)
		for _, document := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}

			if document.ProfileData == nil || document.ProfileData.Profile == nil {
				return errors.New("stored profile data is missing")
			}

			if filter.ProfileType != "" && document.ProfileData.ProfileType != filter.ProfileType {
				return fmt.Errorf("stored profile type %q does not match query type %q", document.ProfileData.ProfileType, filter.ProfileType)
			}

			if filter.ProfileType == "" && document.ProfileData.ProfileType == profiling.ProfileTypePhysicalUsage {
				return fmt.Errorf("%w: physical usage label queries require a profile type and single task id", ErrInvalidQuery)
			}

			profile := document.ProfileData.Profile
			if metadata != nil {
				found := false
				for _, sampleType := range profile.SampleType {
					if sampleType == nil {
						continue
					}

					name, _ := profileString(profile.StringTable, sampleType.Type)
					unit, _ := profileString(profile.StringTable, sampleType.Unit)
					if name == metadata[1] && unit == metadata[2] {
						found = true
						break
					}
				}

				if !found {
					return fmt.Errorf("stored profile lacks sample type %q with unit %q", metadata[1], metadata[2])
				}
			}
			if len(profile.Sample) > maxProfileQuerySamples-samples {
				return fmt.Errorf("%w: matching profiles exceed %d samples; narrow the time range or filters", ErrInvalidQuery, maxProfileQuerySamples)
			}

			samples += len(profile.Sample)
			for _, sample := range profile.Sample {
				if err := ctx.Err(); err != nil {
					return err
				}

				if sample == nil {
					continue
				}

				if len(sample.Label) > maxProfileQueryLabels-labelCount {
					return fmt.Errorf("%w: matching profiles exceed %d labels; narrow the time range or filters", ErrInvalidQuery, maxProfileQueryLabels)
				}

				labelCount += len(sample.Label)
				for _, label := range sample.Label {
					if label == nil {
						return errors.New("stored sample contains a nil label")
					}

					name, ok := profileString(profile.StringTable, label.Key)
					if !ok || name == "" {
						return fmt.Errorf("stored sample label has invalid key index %d", label.Key)
					}

					if _, err := profileLabelValue(profile, label); err != nil {
						return err
					}
				}
			}

			if latestOnly {
				if latest == nil || profile.TimeNanos > latest.ProfileData.Profile.TimeNanos {
					latest = document
				}
			} else if err := visit(document); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("query profiles: %w", err)
	}

	if records == 0 {
		return ErrProfilesAbsent
	}

	if latest != nil {
		return visit(latest)
	}

	return nil
}

func parseLabelSelector(matchers []string, start, end int64) (*Selector, error) {
	if end < start {
		return nil, fmt.Errorf("%w: end time precedes start time", ErrInvalidQuery)
	}

	if len(matchers) != 1 {
		return nil, fmt.Errorf("%w: exactly one matcher group is required", ErrInvalidQuery)
	}

	selector, err := ParseSelector(matchers[0], "")
	if err != nil {
		return nil, err
	}

	if err := validateProfileHostScope(&selector.DocumentFilter); err != nil {
		return nil, err
	}

	selector.DocumentFilter.StartTime = time.UnixMilli(start)
	selector.DocumentFilter.EndTime = time.UnixMilli(end)
	return selector, nil
}

// LabelNames preserves the empty-request capability list for existing clients.
func (s *ProfileQueryService) LabelNames(ctx context.Context, req *typesv1.LabelNamesRequest) (_ *typesv1.LabelNamesResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(ctx, returnedErr) }()
	if req == nil {
		return nil, fmt.Errorf("%w: request is required", ErrInvalidQuery)
	}

	var selector *Selector
	var err error
	var profileType string
	if len(req.Matchers) != 0 {
		selector, err = parseLabelSelector(req.Matchers, req.Start, req.End)
		if err != nil {
			return nil, err
		}
		profileType = selector.DocumentFilter.ProfileType
	}
	definitions, err := documentLabels(profileType, observation.ScopeTypeUnknown)
	if err != nil {
		return nil, err
	}
	var documentNames []string
	for i := range definitions {
		name := definitions[i].Name
		if len(definitions[i].Operators) == 0 {
			continue
		}
		if name == "profile_type" {
			continue
		}
		if name == "tracer_id" {
			name = "id"
		}
		documentNames = append(documentNames, name)
	}
	if selector == nil {
		return &typesv1.LabelNamesResponse{Names: documentNames}, nil
	}

	names, err := s.collectSampleLabels(ctx, selector, "")
	if err != nil {
		return nil, err
	}

	names = append(names, documentNames...)
	slices.Sort(names)
	return &typesv1.LabelNamesResponse{Names: slices.Compact(names)}, nil
}

func (s *ProfileQueryService) LabelValues(ctx context.Context, req *typesv1.LabelValuesRequest) (_ *typesv1.LabelValuesResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(ctx, returnedErr) }()
	if req == nil {
		return nil, fmt.Errorf("%w: request is required", ErrInvalidQuery)
	}

	if req.Name == "" {
		return nil, fmt.Errorf("%w: label name is required", ErrInvalidQuery)
	}

	selector, err := parseLabelSelector(req.Matchers, req.Start, req.End)
	if err != nil {
		return nil, err
	}

	if selector.DocumentFilter.ProfileType == "" {
		return nil, fmt.Errorf("%w: no __profile_type__ matcher present", ErrInvalidQuery)
	}

	if req.Name == "scope" {
		return &typesv1.LabelValuesResponse{Names: []string{string(observation.ScopeTypeHost), string(observation.ScopeTypeContainer)}}, nil
	}

	definitions, err := documentLabels(selector.DocumentFilter.ProfileType, observation.ScopeTypeUnknown)
	if err != nil {
		return nil, err
	}
	name := req.Name
	switch name {
	case "id":
		name = "tracer_id"
	case "__profile_type__":
		name = "profile_type"
	}
	documentLabel := false
	for i := range definitions {
		if definitions[i].Name == name {
			documentLabel = true
			break
		}
	}
	if documentLabel {
		if len(selector.SampleMatchers) != 0 {
			return nil, fmt.Errorf("%w: document label values cannot be constrained by sample labels", ErrInvalidQuery)
		}

		selector.DocumentFilter.Limit = 100
		names, err := s.profileStorage.Values(ctx, &selector.DocumentFilter, req.Name)
		if err != nil {
			return nil, fmt.Errorf("get document label values: %w", err)
		}

		return &typesv1.LabelValuesResponse{Names: names}, nil
	}

	if strings.HasPrefix(req.Name, "__") {
		return nil, fmt.Errorf("%w: unsupported reserved label %q", ErrInvalidQuery, req.Name)
	}

	names, err := s.collectSampleLabels(ctx, selector, req.Name)
	if err != nil {
		return nil, err
	}

	return &typesv1.LabelValuesResponse{Names: names}, nil
}

// collectSampleLabels discovers names when name is empty, otherwise values of name.
func (s *ProfileQueryService) collectSampleLabels(ctx context.Context, selector *Selector, name string) ([]string, error) {
	values := make(map[string]struct{})
	definitions, err := documentLabels(selector.DocumentFilter.ProfileType, observation.ScopeTypeUnknown)
	if err != nil {
		return nil, err
	}
	documentNames := make(map[string]bool, len(definitions)+2)
	for i := range definitions {
		documentNames[definitions[i].Name] = true
	}
	documentNames["id"] = true
	err = s.visitSelectedProfileDocuments(ctx, &selector.DocumentFilter, maxProfileQueryRecords, func(document *profilingstore.Document) error {
		profileType := document.ProfileData.ProfileType
		for _, matcher := range selector.SampleMatchers {
			if !profiling.SupportsStoredSampleLabel(profileType, matcher.Name) {
				return nil
			}
		}

		profile := document.ProfileData.Profile
		for _, sample := range profile.Sample {
			if err := ctx.Err(); err != nil {
				return err
			}

			matched, err := matchSampleLabels(profile, sample, selector.SampleMatchers)
			if err != nil {
				return err
			}

			if !matched {
				continue
			}

			for _, label := range sample.Label {
				key, _ := profileString(profile.StringTable, label.Key)
				if documentNames[key] || strings.HasPrefix(key, "__") || !profiling.SupportsStoredSampleLabel(profileType, key) {
					continue
				}

				value := key
				if name != "" {
					if key != name {
						continue
					}

					value, err = profileLabelValue(profile, label)
					if err != nil {
						return err
					}
				}
				values[value] = struct{}{}
				if len(values) > maxProfileLabelValues {
					return fmt.Errorf("%w: distinct label values exceed %d; narrow the time range or filters", ErrInvalidQuery, maxProfileLabelValues)
				}
			}
		}

		return nil
	})
	if err != nil && !errors.Is(err, ErrProfilesAbsent) {
		return nil, err
	}

	names := make([]string, 0, len(values))
	for value := range values {
		names = append(names, value)
	}

	slices.Sort(names)
	return names, nil
}
