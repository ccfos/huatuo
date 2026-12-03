// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func addCPUTraceView(baseURL string, document *TracingDocument) error {
	if document.TracerName != types.TracerNameCPUIdle && document.TracerName != types.TracerNameCPUSys {
		return nil
	}

	raw, ok := document.TracerData.(json.RawMessage)
	if !ok {
		return nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		// Historical tracer data can be any non-null JSON value.
		return nil
	}

	var tool string
	if err := json.Unmarshal(fields["profile_tool"], &tool); err != nil {
		return nil
	}

	if tool != types.ProfileToolPerf && tool != types.ProfileToolProfiler {
		return nil
	}

	if _, ok := fields["flamedata"]; ok {
		delete(fields, "flamedata")
		data, err := json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("encode cpu trace data: %w", err)
		}

		responseDocument := *document.Document
		responseDocument.TracerData = json.RawMessage(data)
		document.Document = &responseDocument
	}

	var err error
	document.FlamegraphViewURL, err = buildTraceViewURL(baseURL, tool, document.Document)
	return err
}

func buildTraceViewURL(baseURL, tool string, trace *tracingstore.Document) (string, error) {
	if baseURL == "" {
		return "", nil
	}
	if tool == types.ProfileToolPerf {
		return profilequery.BuildViewURL(baseURL, profilequery.ViewPanelPerf, &profilequery.Selector{
			DocumentFilter: profilingstore.Filter{TracerID: trace.TracerID},
		})
	}

	started := trace.StartedTimestamp.Time
	uploaded := trace.UploadedTimestamp.Time
	if uploaded.Before(started) {
		return "", errors.New("cpu trace upload time precedes its start time")
	}

	// Grafana uses millisecond endpoints, while storage keeps finer precision.
	from := started.Truncate(time.Millisecond)
	to := uploaded.Truncate(time.Millisecond)
	if to.Before(uploaded) || !from.Before(to) {
		to = to.Add(time.Millisecond)
	}

	scope := observation.ScopeTypeHost
	if trace.TracerName == types.TracerNameCPUIdle {
		scope = observation.ScopeTypeContainer
	}

	return profilequery.BuildViewURL(baseURL, profilequery.ViewPanelContinuousProfiling, &profilequery.Selector{
		DocumentFilter: profilingstore.Filter{
			Scope:       scope,
			Region:      trace.Region,
			Hostname:    trace.Hostname,
			ContainerID: trace.ContainerID,
			TracerID:    trace.TracerID,
			StartTime:   from,
			EndTime:     to,
			ProfileType: profiling.ProfileTypeCpuSample,
		},
	})
}
