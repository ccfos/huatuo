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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/ccfos/huatuo/internal/grafana"
)

// Leave room for the rest of the HTTP request line on the path to Grafana.
const maxMetricsViewURLBytes = 8_000

func buildMetricsViewURL(base *url.URL, request *QueryMetricsRequest) (string, error) {
	var uid string
	switch request.Mode {
	case QueryModeTimeSeries:
		uid = "huatuo-mcp-metrics-time-series"
	case QueryModeSummary:
		uid = "huatuo-mcp-metrics-summary"
	case QueryModeChanges:
		uid = "huatuo-mcp-metrics-changes"
	case QueryModeComparison:
		uid = "huatuo-mcp-metrics-comparison"
	default:
		return "", fmt.Errorf("unknown metrics dashboard mode %q", request.Mode)
	}
	data, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("encode metrics dashboard query: %w", err)
	}
	params := base.Query()
	params.Set("from", strconv.FormatInt(request.Window.Start.UnixMilli(), 10))
	params.Set("to", strconv.FormatInt(request.Window.End.UnixMilli(), 10))
	params.Set("var-request", base64.RawURLEncoding.EncodeToString(data))
	view := grafana.DashboardURL(base, uid, params)
	if len(view) > maxMetricsViewURLBytes {
		return "", nil
	}
	return view, nil
}

func (s *Queries) finalizeMetricsResponse(ctx context.Context, response *QueryMetricsResponse, request *QueryMetricsRequest, issues []QueryIssue) (QueryMetricsResponse, error) {
	response.QueryStatus = newQueryStatus(issues)
	if base, err := grafana.ParseDashboardBaseURL(s.dashboardBaseURL); err == nil && base != nil {
		response.MetricsViewURL, _ = buildMetricsViewURL(base, request)
	}

	err := s.checkOutput(ctx, response)
	if response.MetricsViewURL != "" && errors.Is(err, ErrOutputLimitExceeded) {
		response.MetricsViewURL = ""
		err = s.checkOutput(ctx, response)
	}
	if err != nil {
		return QueryMetricsResponse{}, err
	}
	return *response, nil
}
