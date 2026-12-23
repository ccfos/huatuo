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

import "github.com/ccfos/huatuo/pkg/profiling"

type ProfileSelector struct {
	Regions       []string      `json:"regions,omitempty"`
	Object        ObjectRef     `json:"object"`
	Window        TimeRange     `json:"window"`
	ProfileTypeID string        `json:"profile_type_id"`
	Filters       []LabelFilter `json:"filters,omitempty"`
}

type QueryProfilesRequest struct {
	Selector ProfileSelector `json:"selector"`
	TopN     int             `json:"top_n,omitempty"`
	SortBy   ProfileSortBy   `json:"sort_by,omitempty"`
}

type QueryProfilesResponse struct {
	Profile     ProfileData `json:"profile"`
	QueryStatus QueryStatus `json:"query_status"`
}

type ProfileData struct {
	SampleType        string              `json:"sample_type"`
	SampleMode        profiling.Mode      `json:"sample_mode,omitempty"`
	SampleUnit        string              `json:"sample_unit"`
	SampleCount       uint64              `json:"sample_count"`
	TotalSampleWeight float64             `json:"total_sample_weight"`
	Hotspots          []ProfileHotspot    `json:"hotspots"`
	Objects           []ObjectAssociation `json:"objects"`
	FlamegraphViewURL string              `json:"flamegraph_view_url,omitempty"`
}

type ProfileSummary struct {
	Kind           profiling.Type       `json:"kind,omitempty"`
	Mode           profiling.Mode       `json:"mode,omitempty"`
	Filters        []LabelFilter        `json:"filters,omitempty"`
	Objects        []ObjectAssociation  `json:"objects"`
	ProfileTypeID  string               `json:"profile_type_id"`
	SampleType     string               `json:"sample_type"`
	Unit           string               `json:"unit"`
	SampleCount    *uint64              `json:"sample_count,omitempty"`
	SamplingPeriod *float64             `json:"sampling_period,omitempty"`
	SamplingUnit   string               `json:"sampling_unit,omitempty"`
	TotalWeight    *float64             `json:"total_weight,omitempty"`
	Normalization  ProfileNormalization `json:"normalization"`
}

type StackFrame struct {
	ID       string `json:"id"`
	Function string `json:"function,omitempty"`
	Module   string `json:"module,omitempty"`
	File     string `json:"file,omitempty"`
	Line     *int   `json:"line,omitempty"`
	Address  string `json:"address,omitempty"`
}

type ProfileHotspot struct {
	Frame       StackFrame `json:"frame"`
	SelfWeight  float64    `json:"self_weight"`
	TotalWeight float64    `json:"total_weight"`
	SelfRatio   *float64   `json:"self_ratio,omitempty"`
	TotalRatio  *float64   `json:"total_ratio,omitempty"`
}

type CompareProfilesRequest struct {
	Baseline      ProfileSelector         `json:"baseline"`
	Target        ProfileSelector         `json:"target"`
	Method        ProfileComparisonMethod `json:"method"`
	Normalization ProfileNormalization    `json:"normalization"`
	MatchBy       ProfileMatchBy          `json:"match_by"`
	TopN          int                     `json:"top_n,omitempty"`
}

type CompareProfilesResponse struct {
	Comparable  bool                     `json:"comparable"`
	Reason      string                   `json:"reason,omitempty"`
	Method      ProfileComparisonMethod  `json:"method"`
	MatchBy     ProfileMatchBy           `json:"match_by"`
	Baseline    ProfileComparisonSummary `json:"baseline"`
	Target      ProfileComparisonSummary `json:"target"`
	Differences []ProfileDifference      `json:"differences"`
	QueryStatus QueryStatus              `json:"query_status"`
}

type ProfileComparisonSummary struct {
	ProfileSummary

	Time Validity `json:"time"`
}

type ProfileDifference struct {
	Frames         []StackFrame `json:"frames"`
	MatchStatus    string       `json:"match_status"`
	BaselineWeight *float64     `json:"baseline_weight,omitempty"`
	TargetWeight   *float64     `json:"target_weight,omitempty"`
	Delta          *float64     `json:"delta,omitempty"`
	ChangeRatio    *float64     `json:"change_ratio,omitempty"`
	Reason         string       `json:"reason,omitempty"`
}
