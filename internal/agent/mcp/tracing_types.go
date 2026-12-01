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
	"time"

	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
)

type QueryTracingRequest struct {
	Regions     []string      `json:"regions,omitempty"`
	Object      ObjectRef     `json:"object"`
	Window      TimeRange     `json:"window"`
	TracerTypes []string      `json:"tracer_types,omitempty"`
	TracerNames []string      `json:"tracer_names,omitempty"`
	TracerIDs   []string      `json:"tracer_ids,omitempty"`
	Filters     []LabelFilter `json:"filters,omitempty"`
	Page        PageRequest   `json:"page,omitempty"`
}

type QueryTracingResponse struct {
	Documents  []TracingDocument `json:"documents"`
	NextCursor string            `json:"next_cursor,omitempty"`
	Meta       ResponseMeta      `json:"meta"`
}

type TracingDocument struct {
	*tracingstore.Document

	Ref        TracingRecordRef    `json:"ref"`
	Timestamp  time.Time           `json:"timestamp"`
	Objects    []ObjectAssociation `json:"objects"`
	Unresolved []ObjectResolution  `json:"unresolved,omitempty"`
	ViewURL    string              `json:"view_url,omitempty"`
}

type TracingRecordRef struct {
	Region string `json:"region"`
	ID     string `json:"id"`
}
