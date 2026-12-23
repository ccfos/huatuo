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
	"encoding/json"
	"time"

	"github.com/ccfos/huatuo/pkg/profiling"
)

type SearchObjectsRequest struct {
	Regions []string     `json:"regions,omitempty"`
	Object  *ObjectRef   `json:"object,omitempty"`
	Query   string       `json:"query,omitempty"`
	Kinds   []ObjectKind `json:"kinds,omitempty"`
	Scope   ObjectScope  `json:"scope,omitempty"`
	At      *time.Time   `json:"at,omitempty"`
	Window  *TimeRange   `json:"window,omitempty"`
	Fields  []string     `json:"fields,omitempty"`
	Page    PageRequest  `json:"page,omitempty"`
}

type SearchObjectsResponse struct {
	Objects     []ObjectMatch       `json:"objects"`
	States      []ObjectStateRecord `json:"states,omitempty"`
	Unresolved  []ObjectResolution  `json:"unresolved"`
	NextCursor  string              `json:"next_cursor,omitempty"`
	QueryStatus QueryStatus         `json:"query_status"`
}

type ObjectMatch struct {
	Object      Object `json:"object"`
	MatchReason string `json:"match_reason"`
}

type ObjectStateRecord struct {
	Object   ObjectRef    `json:"object"`
	Category string       `json:"category"`
	Validity Validity     `json:"validity"`
	Fields   []NamedValue `json:"fields"`
}

type ObjectResolution struct {
	Role        string           `json:"role,omitempty"`
	RawIdentity map[string]Value `json:"raw_identity"`
	Candidates  []ObjectRef      `json:"candidates"`
	Reason      string           `json:"reason"`
}

type SearchObservationsRequest struct {
	Regions    []string    `json:"regions,omitempty"`
	Object     ObjectRef   `json:"object"`
	Window     TimeRange   `json:"window"`
	IDs        []string    `json:"ids,omitempty"`
	Forms      []string    `json:"forms,omitempty"`
	Dimensions []string    `json:"dimensions,omitempty"`
	Page       PageRequest `json:"page,omitempty"`
}

type SearchObservationsResponse struct {
	Observations []ObservationDescriptor `json:"observations"`
	NextCursor   string                  `json:"next_cursor,omitempty"`
	QueryStatus  QueryStatus             `json:"query_status"`
}

type ObservationDescriptor struct {
	Regions           []string          `json:"regions"`
	ID                string            `json:"id"`
	Form              string            `json:"form"`
	Dimensions        []string          `json:"dimensions"`
	Help              string            `json:"help"`
	ValueKind         string            `json:"value_kind,omitempty"`
	Unit              string            `json:"unit,omitempty"`
	Kind              profiling.Type    `json:"kind,omitempty"`
	Mode              profiling.Mode    `json:"mode,omitempty"`
	SampleType        string            `json:"sample_type,omitempty"`
	ResolutionSeconds *float64          `json:"resolution_seconds,omitempty"`
	Labels            []LabelDefinition `json:"labels,omitempty"`
	Aggregations      []string          `json:"aggregations,omitempty"`
	QueryTool         string            `json:"query_tool"`
	QueryArguments    json.RawMessage   `json:"query_arguments"`
}

type SearchRelationsRequest struct {
	Regions   []string          `json:"regions,omitempty"`
	Object    ObjectRef         `json:"object"`
	Window    TimeRange         `json:"window"`
	Types     []string          `json:"types,omitempty"`
	Direction RelationDirection `json:"direction"`
	Page      PageRequest       `json:"page,omitempty"`
}

type SearchRelationsResponse struct {
	Relations   []Relation           `json:"relations"`
	Unresolved  []UnresolvedRelation `json:"unresolved"`
	NextCursor  string               `json:"next_cursor,omitempty"`
	QueryStatus QueryStatus          `json:"query_status"`
}

type Relation struct {
	Kind     string    `json:"kind"`
	From     ObjectRef `json:"from"`
	To       ObjectRef `json:"to"`
	Validity Validity  `json:"validity"`
}

type UnresolvedRelation struct {
	Kind     string           `json:"kind"`
	From     RelationEndpoint `json:"from"`
	To       RelationEndpoint `json:"to"`
	Validity Validity         `json:"validity"`
	Reason   string           `json:"reason"`
}

type RelationEndpoint struct {
	Object      *ObjectRef       `json:"object,omitempty"`
	Candidates  []ObjectRef      `json:"candidates,omitempty"`
	RawIdentity map[string]Value `json:"raw_identity,omitempty"`
}
