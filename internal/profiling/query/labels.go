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

func documentLabels(
	scope observation.Scope,
	samples []types.ProfileLabelDefinition,
) ([]observation.LabelDefinition, error) {
	fields, err := profilingstore.QueryLabels(scope)
	if err != nil || len(samples) == 0 || scope == observation.ScopeTypeHost {
		return fields, err
	}

	return slices.DeleteFunc(fields, func(field observation.LabelDefinition) bool {
		if !types.IsSampleContainerMetadata(field.Name) {
			return false
		}
		return slices.ContainsFunc(samples, func(sample types.ProfileLabelDefinition) bool {
			return sample.Name == field.Name
		})
	}), nil
}

// QueryLabels composes owned document and sample declarations for catalog and matching.
func (s *Selector) QueryLabels(scope observation.Scope) ([]QueryLabel, error) {
	var samples []types.ProfileLabelDefinition
	var sampleErr error
	if s.DocumentFilter.ProfileType != "" {
		samples, sampleErr = profiling.SampleLabels(s.ProfileName, s.SampleType)
	}
	documents, err := documentLabels(scope, samples)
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
	if sampleErr != nil {
		return result, fmt.Errorf("%w: %w", ErrInvalidQuery, sampleErr)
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

// selectCPUSamples uses a half-open hit-time range for a single CPU task or window.
// Omitted protobuf bounds (0, 0) retain the upload-time query.
func selectCPUSamples(filter *profilingstore.Filter) {
	if filter.ProfileType != profiling.ProfileTypeID(profiling.ProfileNameCPU, profiling.CPUTime) || (filter.TracerTaskID == "" && filter.TracerID == "") {
		return
	}
	if filter.StartTime.UnixMilli() == 0 && filter.EndTime.UnixMilli() == 0 {
		return
	}
	filter.SampleRange = &observation.TimeRange{Start: filter.StartTime, End: filter.EndTime}
	filter.StartTime, filter.EndTime = time.Time{}, time.Time{}
}

// The selected metric is returned even for an empty search. Its position
// is local to each pprof, so only the per-document index goes to visit.
func (s *ProfileQueryService) visitSelectedProfileDocuments(
	ctx context.Context,
	selector *Selector,
	visit func(*profilingstore.Document, int) error,
) (types.SampleType, error) {
	filter := selector.DocumentFilter
	// SelectStacks also accepts a directly constructed or updated filter.
	if filter.ProfileType != selector.profileID {
		var err error
		selector, err = NewSelector(filter.ProfileType)
		if err != nil {
			return types.SampleType{}, err
		}
	}
	selected := selector.SampleType
	latestOnly := selector.isPhysicalUsage()
	if latestOnly && filter.TracerID == "" && filter.TracerTaskID == "" {
		return selected, fmt.Errorf("%w: physical usage requires a single task id", ErrInvalidQuery)
	}

	filter.Limit = maxProfileQueryRecords + 1
	records, samples, labelCount := 0, 0, 0
	var latest *profilingstore.Document
	var latestIndex int
	err := s.profileStorage.Search(ctx, &filter, func(batch []*profilingstore.Document) error {
		if len(batch) > maxProfileQueryRecords-records {
			return fmt.Errorf("%w: matching profiles exceed %d records; narrow the time range or filters", ErrInvalidQuery, maxProfileQueryRecords)
		}

		records += len(batch)
		for _, document := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}

			if document.ProfileData == nil || document.ProfileData.Profile == nil {
				return errors.New("stored profile data is missing")
			}

			if filter.ProfileType != "" && !slices.Contains(document.ProfileData.ProfileTypes, filter.ProfileType) {
				return fmt.Errorf("stored profile type %q does not match query type %q",
					document.ProfileData.ProfileTypes, filter.ProfileType)
			}

			if filter.ProfileType == "" && profiling.IsPhysicalUsageID(document.ProfileData.ProfileTypes[0]) {
				return fmt.Errorf("%w: physical usage label queries require a profile type and single task id", ErrInvalidQuery)
			}

			profile := document.ProfileData.Profile
			sampleIndex := -1
			if filter.ProfileType != "" {
				sampleIndex = slices.Index(window.SampleTypes(profile), selected)
				if sampleIndex < 0 {
					return fmt.Errorf("stored profile lacks sample type %q with unit %q", selected.Type, selected.Unit)
				}
			}
			if len(profile.Sample) > maxProfileQuerySamples-samples {
				return fmt.Errorf("%w: matching profiles exceed %d samples; narrow the time range or filters", ErrInvalidQuery, maxProfileQuerySamples)
			}

			samples += len(profile.Sample)
			hasCPUTime := document.ProfileData.ProfileTypes.HasCPUTime()
			selected := profile.Sample[:0]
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
				timeIndex := -1
				for i, label := range sample.Label {
					if label == nil {
						return errors.New("stored sample contains a nil label")
					}

					name, ok := profileString(profile.StringTable, label.Key)
					if !ok || name == "" {
						return fmt.Errorf("stored sample label has invalid key index %d", label.Key)
					}

					if name == types.ProfileLabelTimestampMS && hasCPUTime {
						if timeIndex != -1 || label.Str != 0 || label.Num <= 0 {
							return errors.New("invalid stored CPU sample timestamp")
						}
						timeIndex = i
						continue
					}
					if _, err := profileLabelValue(profile, label); err != nil {
						return err
					}
				}
				if timeIndex >= 0 {
					hit := time.UnixMilli(sample.Label[timeIndex].Num)
					if span := filter.SampleRange; span != nil && (hit.Before(span.Start) || !hit.Before(span.End)) {
						continue
					}
					// Numeric label values are ignored by the merger. Time only selects hits.
					sample.Label = slices.Delete(sample.Label, timeIndex, timeIndex+1)
				}
				selected = append(selected, sample)
			}

			profile.Sample = selected
			if latestOnly {
				if latest == nil || profile.TimeNanos > latest.ProfileData.Profile.TimeNanos {
					latest, latestIndex = document, sampleIndex
				}
			} else if err := visit(document, sampleIndex); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return selected, fmt.Errorf("query profiles: %w", err)
	}

	if records == 0 {
		if filter.SampleRange == nil {
			return selected, ErrProfilesAbsent
		}
		return selected, s.checkEmptySelection(ctx, &filter)
	}

	if latest != nil {
		return selected, visit(latest, latestIndex)
	}

	return selected, nil
}

// checkEmptySelection distinguishes an empty time range from a mismatched selector.
func (s *ProfileQueryService) checkEmptySelection(ctx context.Context, filter *profilingstore.Filter) error {
	allTimes := *filter
	allTimes.SampleRange = nil
	allTimes.Limit = 1
	ids, err := s.profileStorage.Values(ctx, &allTimes, types.DocumentFieldTracerID)
	if err != nil || len(ids) != 0 {
		return err
	}
	if filter.TracerID != "" {
		return ErrProfilesAbsent
	}

	// Publication alone proves completion, not that a window matched the filters.
	// Only a task with no windows at all can rely on the marker alone.
	published, err := s.profileStorage.IsCommitted(ctx, filter.TracerTaskID)
	if err != nil {
		return err
	}
	if !published {
		return ErrProfilesAbsent
	}
	task := profilingstore.Filter{TracerTaskID: filter.TracerTaskID, Limit: 1}
	ids, err = s.profileStorage.Values(ctx, &task, types.DocumentFieldTracerID)
	if err != nil {
		return err
	}
	if len(ids) != 0 {
		return ErrProfilesAbsent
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
	selectCPUSamples(&selector.DocumentFilter)
	if span := selector.DocumentFilter.SampleRange; span != nil {
		// Include hits at the final millisecond without advancing the
		// inclusive millisecond bound used for untimed windows in storage.
		span.End = span.End.Add(time.Nanosecond)
	}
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
	var definitions []observation.LabelDefinition
	if len(req.Matchers) != 0 {
		selector, err = parseLabelSelector(req.Matchers, req.Start, req.End)
		if err != nil {
			return nil, err
		}
		definitions = selector.documentLabels
	} else {
		definitions, err = profilingstore.QueryLabels(observation.ScopeTypeUnknown)
		if err != nil {
			return nil, err
		}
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
		documentNames = append(documentNames, name)
	}
	if selector == nil {
		return &typesv1.LabelNamesResponse{Names: documentNames}, nil
	}

	names, err := s.collectProfileLabels(ctx, selector, "")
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

	name := req.Name
	if name == "__profile_type__" {
		name = "profile_type"
	}
	if selector.isDocumentLabel(name) {
		if len(selector.SampleMatchers) != 0 {
			return nil, fmt.Errorf("%w: document label values cannot be constrained by sample labels", ErrInvalidQuery)
		}

		if selector.DocumentFilter.SampleRange != nil {
			// Bounds may straddle a gap. Only windows with a selected hit contribute.
			names, err := s.collectProfileLabels(ctx, selector, name)
			if err != nil {
				return nil, err
			}
			return &typesv1.LabelValuesResponse{Names: names[:min(len(names), 100)]}, nil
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

	names, err := s.collectProfileLabels(ctx, selector, req.Name)
	if err != nil {
		return nil, err
	}

	return &typesv1.LabelValuesResponse{Names: names}, nil
}

// collectProfileLabels discovers names when name is empty, otherwise values of name.
func (s *ProfileQueryService) collectProfileLabels(ctx context.Context, selector *Selector, name string) ([]string, error) {
	values := make(map[string]struct{})
	documentNames := make(map[string]bool, len(selector.documentLabels))
	for i := range selector.documentLabels {
		documentNames[selector.documentLabels[i].Name] = true
	}
	_, err := s.visitSelectedProfileDocuments(ctx, selector, func(
		document *profilingstore.Document, _ int,
	) error {
		if documentNames[name] {
			if len(document.ProfileData.Profile.Sample) == 0 {
				return nil
			}
			value, err := document.LabelValue(name)
			if err != nil {
				return err
			}
			if value != "" {
				values[value] = struct{}{}
			}
			return nil
		}
		profileName := selector.ProfileName
		if selector.DocumentFilter.ProfileType == "" {
			profileName, _, _ = profiling.LookupProfile(document.ProfileData.ProfileTypes[0])
		}
		for _, matcher := range selector.SampleMatchers {
			if !profiling.SupportsStoredSampleLabel(profileName, matcher.Name) {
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
				if documentNames[key] || strings.HasPrefix(key, "__") || !profiling.SupportsStoredSampleLabel(profileName, key) {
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
