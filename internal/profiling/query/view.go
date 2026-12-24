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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/ccfos/huatuo/internal/grafana"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

type ViewPanel string

const (
	ViewPanelPerf                ViewPanel = "autotracing-flame-redirect"
	ViewPanelContinuousProfiling ViewPanel = "huatuo-continuous-profiling"
)

// BuildViewURL encodes a selection for the given Grafana dashboard.
// Empty output means that no page or exact representation is available.
func BuildViewURL(baseURL string, panel ViewPanel, selector *Selector) (string, error) {
	if baseURL == "" || selector == nil {
		return "", nil
	}
	parsed, err := grafana.ParseDashboardBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse profile view URL: %w", err)
	}
	return buildViewURL(parsed, panel, selector)
}

// BuildDocumentViewURL projects the persisted observation into Grafana's
// inclusive millisecond range.
func BuildDocumentViewURL(base *url.URL, document *types.Document, panel ViewPanel, profileType string) (string, error) {
	if base == nil {
		return "", nil
	}
	if document.TracerID == "" || document.TracerTaskID == "" {
		return "", fmt.Errorf("%w: flame graph document requires tracer_id and tracer_task_id", ErrInvalidQuery)
	}
	if document.StartedTimestamp == nil || document.StartedTimestamp.IsZero() || document.UploadedTimestamp.IsZero() {
		return "", fmt.Errorf("%w: flame graph document requires started_timestamp and uploaded_timestamp", ErrInvalidQuery)
	}
	started := document.StartedTimestamp.Time
	uploaded := document.UploadedTimestamp.Time
	if uploaded.Before(started) {
		return "", fmt.Errorf("%w: flame graph document uploaded_timestamp precedes started_timestamp", ErrInvalidQuery)
	}

	from := started.Truncate(time.Millisecond)
	to := uploaded.Truncate(time.Millisecond)
	if to.Before(uploaded) || !from.Before(to) {
		to = to.Add(time.Millisecond)
	}

	scope := observation.ScopeTypeHost
	if document.ContainerID != "" {
		scope = observation.ScopeTypeContainer
	}
	selector := &Selector{
		DocumentFilter: profilingstore.Filter{
			Scope:       scope,
			Region:      document.Region,
			Hostname:    document.Hostname,
			ContainerID: document.ContainerID,
			StartTime:   from,
			EndTime:     to,
			ProfileType: profileType,
		},
	}
	if panel == ViewPanelPerf || document.TracerRunType == types.TracerRunTypeProfiling {
		selector.DocumentFilter.TracerID = document.TracerID
	} else {
		selector.DocumentFilter.TracerTaskID = document.TracerTaskID
	}
	return buildViewURL(base, panel, selector)
}

func buildViewURL(base *url.URL, panel ViewPanel, selector *Selector) (string, error) {
	values := base.Query()
	switch panel {
	case ViewPanelPerf:
		if selector.DocumentFilter.TracerID == "" {
			return "", nil
		}
		values.Set("var-id", selector.DocumentFilter.TracerID)
		if filter := &selector.DocumentFilter; !filter.StartTime.IsZero() && filter.StartTime.Before(filter.EndTime) {
			values.Set("from", strconv.FormatInt(filter.StartTime.UnixMilli(), 10))
			values.Set("to", strconv.FormatInt(filter.EndTime.UnixMilli(), 10))
		}
	case ViewPanelContinuousProfiling:
		if !setContinuousProfilingViewParams(values, selector) {
			return "", nil
		}
	default:
		return "", fmt.Errorf("unknown profile view panel %q", panel)
	}
	return grafana.DashboardURL(base, string(panel), values), nil
}

func setContinuousProfilingViewParams(values url.Values, selector *Selector) bool {
	filter := &selector.DocumentFilter
	if filter.Region == "" || filter.Hostname == "" || filter.ProfileType == "" {
		return false
	}
	// The dashboard reads an inclusive upload-time range. Observation windows are half-open.
	if filter.Window != nil || !filter.StartTime.Before(filter.EndTime) {
		return false
	}
	if filter.ContainerName != "" || filter.ContainerHostname != "" || filter.ContainerNamespace != "" || filter.ContainerType != "" || filter.ContainerQoS != "" {
		return false
	}
	values.Del("var-sample_filters")
	values.Set("orgId", "1")
	values.Set("from", strconv.FormatInt(filter.StartTime.UnixMilli(), 10))
	values.Set("to", strconv.FormatInt(filter.EndTime.UnixMilli(), 10))
	values.Set("var-region", filter.Region)
	values.Set("var-hostname", filter.Hostname)
	values.Set("var-type", filter.ProfileType)
	id := filter.TracerID
	if id == "" {
		id = "$__all"
	}
	values.Set("var-tracer_id", id)
	taskID := filter.TracerTaskID
	if taskID == "" {
		taskID = "$__all"
	}
	values.Set("var-tracer_task_id", taskID)
	switch filter.Scope {
	case observation.ScopeTypeHost:
		values.Set("var-scope", "NOT _exists_:container_id")
		values.Set("var-container_id", "$__all")
	case observation.ScopeTypeContainer:
		if filter.ContainerID == "" {
			return false
		}
		values.Set("var-scope", "_exists_:container_id")
		values.Set("var-container_id", filter.ContainerID)
	default:
		return false
	}
	var sampleFilters strings.Builder
	for _, matcher := range selector.SampleMatchers {
		if matcher == nil || (matcher.Type != labels.MatchEqual && matcher.Type != labels.MatchRegexp) {
			return false
		}
		sampleFilters.WriteByte(',')
		sampleFilters.WriteString(matcher.String())
	}
	if sampleFilters.Len() > 0 {
		values.Set("var-sample_filters", sampleFilters.String())
	}
	return true
}

// BuildTraceViewURL selects the panel for a persisted Autotracing event.
func BuildTraceViewURL(base *url.URL, trace *tracingstore.Document) (string, error) {
	if base == nil || trace.TracerRunType != types.TracerRunTypeAutotracing {
		return "", nil
	}

	raw, ok := trace.TracerData.(json.RawMessage)
	if !ok {
		return "", nil
	}
	var fields struct {
		Tool   string          `json:"profile_tool"`
		Status string          `json:"profile_status"`
		Frames json.RawMessage `json:"flamedata"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", nil
	}
	switch trace.TracerName {
	case types.TracerNameDLoad:
		if fields.Status == "ready" && trace.ContainerID != "" {
			return BuildDocumentViewURL(
				base,
				&trace.Document,
				ViewPanelContinuousProfiling,
				profiling.ProfileTypeID(profiling.ProfileNameDload, profiling.DloadTasks),
			)
		}
	case types.TracerNameIOTracing:
		if fields.Status == "ready" && trace.ContainerID == "" {
			return BuildDocumentViewURL(
				base,
				&trace.Document,
				ViewPanelContinuousProfiling,
				profiling.ProfileTypeID(profiling.ProfileNameIO, types.IOBytes),
			)
		}
	case types.TracerNameIRQTracing:
		if fields.Status == "ready" && trace.ContainerID == "" {
			return BuildDocumentViewURL(
				base,
				&trace.Document,
				ViewPanelContinuousProfiling,
				profiling.ProfileTypeID(profiling.ProfileNameIRQ, profiling.IRQCount),
			)
		}
	case types.TracerNameCPUIdle, types.TracerNameCPUSys:
		switch fields.Tool {
		case types.ProfileToolProfiler:
			if (trace.TracerName == types.TracerNameCPUIdle) != (trace.ContainerID != "") {
				return "", nil
			}
			return BuildDocumentViewURL(
				base,
				&trace.Document,
				ViewPanelContinuousProfiling,
				profiling.ProfileTypeID(profiling.ProfileNameCPU, profiling.CPUTime),
			)
		case types.ProfileToolPerf:
			frames := bytes.TrimSpace(fields.Frames)
			if len(frames) > 2 && frames[0] == '[' && len(bytes.TrimSpace(frames[1:len(frames)-1])) > 0 {
				return BuildDocumentViewURL(base, &trace.Document, ViewPanelPerf, "")
			}
		}
	}

	return "", nil
}

// AutotracingViewFilter selects the dashboard's event rows by upload time.
type AutotracingViewFilter struct {
	TracerName string
	Regions    []string
	Hostnames  []string
	Window     observation.TimeRange
}

// AutotracingViewRow joins a dashboard event row to a ready profile's link.
type AutotracingViewRow struct {
	ID      string `json:"_id"`
	ViewURL string `json:"view_url"`
}

// ListAutotracingViewURLs resolves links for independently stored profiles.
func ListAutotracingViewURLs(ctx context.Context, traces *tracingstore.Store, filter *AutotracingViewFilter) ([]AutotracingViewRow, error) {
	var profileFilter driver.Filter
	switch filter.TracerName {
	case types.TracerNameCPUIdle, types.TracerNameCPUSys:
		profileFilter = driver.Filter{Field: "tracer_data.profile_tool", Op: driver.OpEq, Value: types.ProfileToolProfiler}
	case types.TracerNameDLoad, types.TracerNameIRQTracing, types.TracerNameIOTracing:
		profileFilter = driver.Filter{Field: "tracer_data.profile_status", Op: driver.OpEq, Value: "ready"}
	default:
		return nil, fmt.Errorf("%w: unsupported autotracing flame graph tracer_name %q", ErrInvalidQuery, filter.TracerName)
	}
	rows := make([]AutotracingViewRow, 0)
	base := &url.URL{Path: "/d"}
	err := traces.Search(ctx, &tracingstore.Filter{
		Regions:            filter.Regions,
		Hostnames:          filter.Hostnames,
		Window:             filter.Window,
		ByUploadTime:       true,
		TracerRunType:      types.TracerRunTypeAutotracing,
		TracerNames:        []string{filter.TracerName},
		Extra:              []driver.Filter{profileFilter},
		Limit:              500,
		SkipInvalidRecords: true,
	}, func(batch []*tracingstore.Document) error {
		for _, document := range batch {
			viewURL, err := BuildTraceViewURL(base, document)
			if err != nil && !errors.Is(err, ErrInvalidQuery) {
				return err
			}
			if viewURL != "" {
				// Grafana resolves table links relative to its configured base path.
				rows = append(rows, AutotracingViewRow{ID: document.TracerID, ViewURL: strings.TrimPrefix(viewURL, "/")})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}
