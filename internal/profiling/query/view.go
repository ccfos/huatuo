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
	"net/url"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/ccfos/huatuo/pkg/observation"
)

type ViewPanel string

const (
	ViewPanelPerf                ViewPanel = "autotracing-flame-redirect"
	ViewPanelContinuousProfiling ViewPanel = "continuous-profiling"
)

// BuildViewURL encodes a selection for the given Grafana dashboard.
// Empty output means that no page or exact representation is available.
func BuildViewURL(baseURL string, panel ViewPanel, selector *Selector) (string, error) {
	if baseURL == "" || selector == nil {
		return "", nil
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse profile view URL: %w", err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("profile view URL requires an HTTP or HTTPS host")
	}
	if parsed.Path == "" || parsed.Path == "/" {
		parsed = parsed.JoinPath("d")
	}
	values := parsed.Query()
	switch panel {
	case ViewPanelPerf:
		if selector.DocumentFilter.TracerID == "" {
			return "", nil
		}
		values.Set("var-id", selector.DocumentFilter.TracerID)
	case ViewPanelContinuousProfiling:
		if !setContinuousProfilingViewParams(values, selector) {
			return "", nil
		}
	default:
		return "", fmt.Errorf("unknown profile view panel %q", panel)
	}
	view := parsed.JoinPath(string(panel))
	view.RawQuery = values.Encode()
	return view.String(), nil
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
		id = filter.ID
	}
	if id == "" {
		id = "$__all"
	}
	values.Set("var-task_id", id)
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
