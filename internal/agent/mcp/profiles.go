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

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
)

func profileTopN(limit int) (int, error) {
	if limit == 0 {
		limit = 10
	}
	if err := CheckLimit("top_n", limit, 1000); err != nil {
		return 0, err
	}
	return limit, nil
}

func (s *Queries) profileSelection(input *ProfileSelector) (*query.Selector, error) {
	if err := s.validateQueryWindow(input.Window); err != nil {
		return nil, err
	}
	if _, _, _, _, err := profiling.DescribeType(input.ProfileTypeID); err != nil {
		return nil, invalid("%v", err)
	}
	identity, err := resolveNode(input.Object, input.Regions)
	if err != nil {
		return nil, err
	}
	definitions, err := query.QueryLabels(input.ProfileTypeID, observation.ScopeTypeHost)
	if err != nil {
		return nil, normalizeProfileQueryError(err)
	}
	available := make(map[string]*query.QueryLabel, len(definitions))
	for i := range definitions {
		available[definitions[i].Name] = &definitions[i]
	}
	parts := []string{"region=" + strconv.Quote(identity.Region), "hostname=" + strconv.Quote(identity.Hostname), "scope=\"host\""}
	for i := range input.Filters {
		filter := &input.Filters[i]
		definition, exists := available[filter.Name]
		if !exists || !slices.Contains(definition.Operators, string(filter.Operator)) {
			return nil, unsupported("unsupported Profile label or operator: %s %s", filter.Name, filter.Operator)
		}
		values, err := labelStringValues(filter)
		if err != nil {
			return nil, err
		}
		if len(values) != 1 {
			return nil, invalid("Profile label %q requires one value", filter.Name)
		}
		if filter.Name == "region" && values[0] != identity.Region {
			return nil, invalid("region filter conflicts with object")
		}
		if filter.Name == "hostname" && values[0] != identity.Hostname {
			return nil, invalid("hostname filter conflicts with object")
		}
		if definition.Level == query.LabelQueryLevelDocument && (values[0] == "" || values[0] == "all" || values[0] == "All" || values[0] == "*") {
			return nil, invalid("document label %q requires an exact non-wildcard value", filter.Name)
		}
		op := "="
		if filter.Operator == "regex" {
			op = "=~"
		}
		parts = append(parts, filter.Name+op+strconv.Quote(values[0]))
	}
	selector, err := query.ParseSelector("{"+strings.Join(parts, ",")+"}", input.ProfileTypeID)
	if err != nil {
		return nil, invalid("%v", err)
	}
	selector.DocumentFilter.Window = &input.Window
	return selector, nil
}

func (s *Queries) selectProfileStacks(ctx context.Context, input *ProfileSelector, selection *query.Selector) (query.StackResult, ProfileSummary, error) {
	filter := &selection.DocumentFilter
	route, err := s.storage.Resolve(StorageKindElasticsearch, filter.Region)
	if err != nil {
		return query.StackResult{}, ProfileSummary{}, err
	}
	store, err := s.esBackends[route.Elasticsearch].ProfilingStore(filter.Region)
	if err != nil {
		return query.StackResult{}, ProfileSummary{}, err
	}
	service, err := query.NewProfileQueryService(store)
	if err != nil {
		return query.StackResult{}, ProfileSummary{}, err
	}
	stacks, err := service.SelectStacks(ctx, selection)
	err = normalizeProfileQueryError(err)
	if err != nil {
		return query.StackResult{}, ProfileSummary{}, err
	}
	kind, mode, _, _, _ := profiling.DescribeType(input.ProfileTypeID)
	objects := []ObjectAssociation{{
		Object: input.Object,
		Role:   "target",
	}}
	summary := ProfileSummary{
		Kind:    kind,
		Mode:    mode,
		Filters: cloneLabelFilters(input.Filters),
		Objects: objects,
		Time: Validity{
			Start: &input.Window.Start,
			End:   &input.Window.End,
		},
		ProfileTypeID: input.ProfileTypeID,
		SampleType:    stacks.SampleType,
		Unit:          stacks.Unit,
		SampleCount:   &stacks.SampleCount,
		TotalWeight:   &stacks.TotalWeight,
		Normalization: "none",
	}
	return stacks, summary, nil
}

func profileFrame(frame *query.Frame) StackFrame {
	result := StackFrame{
		ID:       frame.ID,
		Function: frame.Function,
		Module:   frame.Module,
		File:     frame.File,
		Address:  frame.Address,
	}
	if frame.Line != 0 {
		line := int(frame.Line)
		result.Line = &line
	}
	return result
}

func (s *Queries) QueryProfiles(ctx context.Context, input *QueryProfilesRequest) (_ QueryProfilesResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return QueryProfilesResponse{}, invalid("request is required")
	}
	request := *input
	request.Selector = cloneProfileSelector(&input.Selector)
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return QueryProfilesResponse{}, err
	}
	defer done()
	limit, err := profileTopN(request.TopN)
	if err != nil {
		return QueryProfilesResponse{}, err
	}
	if request.SortBy == "" {
		request.SortBy = ProfileSortByTotal
	}
	if request.SortBy != ProfileSortByTotal && request.SortBy != ProfileSortBySelf {
		return QueryProfilesResponse{}, invalid("sort_by must be self or total")
	}
	selection, err := s.profileSelection(&request.Selector)
	if err != nil {
		return QueryProfilesResponse{}, err
	}
	stacks, summary, err := s.selectProfileStacks(ctx, &request.Selector, selection)
	if err != nil {
		return QueryProfilesResponse{}, err
	}
	hotspots := query.AggregateHotspots(&stacks, string(request.SortBy))
	if len(hotspots) > limit {
		hotspots = hotspots[:limit]
	}
	result := QueryProfilesResponse{Profile: ProfileData{
		Summary:  summary,
		Hotspots: make([]ProfileHotspot, 0, len(hotspots)),
	}}
	for i := range hotspots {
		node := &hotspots[i]
		value := ProfileHotspot{
			Frame:       profileFrame(&node.Frame),
			SelfWeight:  node.SelfWeight,
			TotalWeight: node.TotalWeight,
		}
		if stacks.TotalWeight > 0 {
			self, total := node.SelfWeight/stacks.TotalWeight, node.TotalWeight/stacks.TotalWeight
			value.SelfRatio, value.TotalRatio = &self, &total
		}
		result.Profile.Hotspots = append(result.Profile.Hotspots, value)
	}
	if stacks.SampleCount > 0 {
		result.Profile.ViewURL, err = query.BuildViewURL(s.profileViewBaseURL, selection)
		if err != nil {
			return QueryProfilesResponse{}, err
		}
	}
	result.Meta = responseMeta(profileIssues(&stacks, "/profile"))
	if err := s.checkOutput(ctx, result); err != nil {
		return QueryProfilesResponse{}, err
	}
	return result, nil
}

func (s *Queries) CompareProfiles(ctx context.Context, input *CompareProfilesRequest) (_ CompareProfilesResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return CompareProfilesResponse{}, invalid("request is required")
	}
	request := *input
	request.Baseline = cloneProfileSelector(&input.Baseline)
	request.Target = cloneProfileSelector(&input.Target)
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return CompareProfilesResponse{}, err
	}
	defer done()
	nodes, err := profileTopN(request.TopN)
	if err != nil {
		return CompareProfilesResponse{}, err
	}
	if request.Method != "absolute" && request.Method != "relative" && request.Method != "both" {
		return CompareProfilesResponse{}, invalid("Profile comparison method must be absolute, relative, or both")
	}
	if request.MatchBy != "stack" {
		return CompareProfilesResponse{}, unsupported("Profile comparisons currently require match_by=stack")
	}
	if request.Normalization != "none" && request.Normalization != "total" {
		return CompareProfilesResponse{}, unsupported("Profile normalization must be none or total")
	}
	baselineFilter, err := s.profileSelection(&request.Baseline)
	if err != nil {
		return CompareProfilesResponse{}, err
	}
	targetFilter, err := s.profileSelection(&request.Target)
	if err != nil {
		return CompareProfilesResponse{}, err
	}
	if _, err := requireSingleRegion([]string{baselineFilter.DocumentFilter.Region, targetFilter.DocumentFilter.Region}); err != nil {
		return CompareProfilesResponse{}, err
	}
	baseline, baselineSummary, err := s.selectProfileStacks(ctx, &request.Baseline, baselineFilter)
	if err != nil {
		return CompareProfilesResponse{}, err
	}
	target, targetSummary, err := s.selectProfileStacks(ctx, &request.Target, targetFilter)
	if err != nil {
		return CompareProfilesResponse{}, err
	}
	result := CompareProfilesResponse{
		Method:      request.Method,
		MatchBy:     request.MatchBy,
		Baseline:    baselineSummary,
		Target:      targetSummary,
		Differences: []ProfileDifference{},
	}
	differences, err := query.CompareStacks(&baseline, &target, string(request.Normalization))
	if err != nil {
		if errors.Is(err, query.ErrInvalidQuery) {
			result.Reason = err.Error()
		} else {
			return CompareProfilesResponse{}, err
		}
	} else {
		result.Comparable = true
		result.Baseline.Normalization, result.Target.Normalization = request.Normalization, request.Normalization
		if request.Normalization == "total" {
			result.Baseline.Unit, result.Target.Unit = "ratio", "ratio"
			baselineTotal, targetTotal := 1.0, 1.0
			result.Baseline.TotalWeight, result.Target.TotalWeight = &baselineTotal, &targetTotal
		}
		for i := range differences {
			difference := &differences[i]
			item := ProfileDifference{
				Frames:         []StackFrame{},
				MatchStatus:    difference.MatchStatus,
				BaselineWeight: &difference.BaselineWeight,
				TargetWeight:   &difference.TargetWeight,
			}
			for j := range difference.Frames {
				item.Frames = append(item.Frames, profileFrame(&difference.Frames[j]))
			}
			if request.Method != "relative" {
				item.Delta = &difference.Delta
			}
			if request.Method != "absolute" {
				item.ChangeRatio = difference.ChangeRatio
				if item.ChangeRatio == nil {
					item.Reason = "zero_baseline"
				}
			}
			result.Differences = append(result.Differences, item)
		}
	}
	if len(result.Differences) > nodes {
		result.Differences = result.Differences[:nodes]
	}
	issues := profileIssues(&baseline, "/baseline")
	issues = append(issues, profileIssues(&target, "/target")...)
	result.Meta = responseMeta(issues)
	if err := s.checkOutput(ctx, result); err != nil {
		return CompareProfilesResponse{}, err
	}
	return result, nil
}

func cloneProfileSelector(input *ProfileSelector) ProfileSelector {
	result := *input
	result.Regions = slices.Clone(input.Regions)
	result.Filters = cloneLabelFilters(input.Filters)
	return result
}

func profileIssues(stacks *query.StackResult, path string) []QueryIssue {
	var issues []QueryIssue
	if stacks.HasUnresolvedFrames {
		issues = append(issues, newQueryIssue(path, QueryReasonStackFrameUnresolved))
	}
	if stacks.HasReportedLoss {
		issues = append(issues, newQueryIssue(path, QueryReasonSampleLossDetected))
	}
	return issues
}
