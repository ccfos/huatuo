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

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	prommodel "github.com/prometheus/common/model"

	"github.com/ccfos/huatuo/internal/agent/mcp"
	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	internalconfig "github.com/ccfos/huatuo/internal/config"

	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"google.golang.org/protobuf/proto"
)

type stubProfileQueryService struct {
	selectRequest *querierv1.SelectMergeStacktracesRequest
	err           error
}

func (s *stubProfileQueryService) SelectMergeStacktraces(
	_ context.Context,
	request *querierv1.SelectMergeStacktracesRequest,
) (*querierv1.SelectMergeStacktracesResponse, error) {
	s.selectRequest = request
	return &querierv1.SelectMergeStacktracesResponse{}, s.err
}

func (*stubProfileQueryService) ProfileTypes(
	context.Context,
	*querierv1.ProfileTypesRequest,
) (*querierv1.ProfileTypesResponse, error) {
	return &querierv1.ProfileTypesResponse{}, nil
}

func (*stubProfileQueryService) LabelNames(
	context.Context,
	*typesv1.LabelNamesRequest,
) (*typesv1.LabelNamesResponse, error) {
	return &typesv1.LabelNamesResponse{}, nil
}

func (*stubProfileQueryService) LabelValues(
	context.Context,
	*typesv1.LabelValuesRequest,
) (*typesv1.LabelValuesResponse, error) {
	return &typesv1.LabelValuesResponse{}, nil
}

func profileQueryContext(t *testing.T, isAdmin bool) context.Context {
	t.Helper()
	return auth.WithPrincipal(t.Context(), auth.Principal{
		ID:      "user-1",
		IsAdmin: isAdmin,
	})
}

func TestSelectMergeStacktracesUsesStrictProtobufContract(t *testing.T) {
	service := &stubProfileQueryService{}
	handler := &APIHandler{profileQuery: service}
	body, err := proto.Marshal(&querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
		LabelSelector: `{scope="host",hostname="node-1"}`,
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	result, err := handler.SelectMergeStacktraces(
		profileQueryContext(t, true),
		serverapi.SelectMergeStacktracesRequestObject{Body: bytes.NewReader(body)},
	)
	if err != nil {
		t.Fatalf("SelectMergeStacktraces() error = %v", err)
	}
	if _, ok := result.(serverapi.SelectMergeStacktraces200ApplicationProtoResponse); !ok {
		t.Fatalf("SelectMergeStacktraces() response = %T", result)
	}
	if service.selectRequest == nil || service.selectRequest.LabelSelector != `{scope="host",hostname="node-1"}` {
		t.Fatalf("profile query request = %+v", service.selectRequest)
	}
}

func TestSelectMergeStacktracesRequiresAdmin(t *testing.T) {
	handler := &APIHandler{profileQuery: &stubProfileQueryService{}}
	_, err := handler.SelectMergeStacktraces(
		profileQueryContext(t, false),
		serverapi.SelectMergeStacktracesRequestObject{Body: bytes.NewReader(nil)},
	)
	var apiErr *response.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "permission_denied" {
		t.Fatalf("SelectMergeStacktraces() error = %v", err)
	}
}

func TestSelectMergeStacktracesMapsProfileAbsence(t *testing.T) {
	handler := &APIHandler{profileQuery: &stubProfileQueryService{
		err: profilequery.ErrProfilesAbsent,
	}}
	_, err := handler.SelectMergeStacktraces(
		profileQueryContext(t, true),
		serverapi.SelectMergeStacktracesRequestObject{Body: bytes.NewReader(nil)},
	)
	var apiErr *response.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "not_found" {
		t.Fatalf("SelectMergeStacktraces() error = %v", err)
	}
}

func newMCPMetricQueries(t *testing.T, annotate bool, interceptors ...func(http.ResponseWriter, *http.Request) bool) (*mcp.Queries, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		for _, intercept := range interceptors {
			if intercept(w, r) {
				return
			}
		}
		if timeout := r.Form.Get("timeout"); timeout != "" {
			if _, err := prommodel.ParseDuration(timeout); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				if _, err := w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"invalid timeout duration"}`)); err != nil {
					t.Error(err)
				}
				return
			}
		}
		if r.URL.Path == "/api/v1/metadata" {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data": map[string]any{"test_metric": []any{map[string]string{
					"type": "gauge",
					"help": "Test metric",
					"unit": "count",
				}}},
			}); err != nil {
				t.Error(err)
			}
			return
		}
		expression := r.Form.Get("query")
		if !strings.Contains(expression, `region="test"`) {
			t.Errorf("unscoped PromQL: %s", expression)
		}
		metric := map[string]string{
			"__name__": "test_metric",
			"region":   "test",
			"hostname": "node-a",
			"cpu":      "0",
		}
		value := 30.0
		switch {
		case strings.Contains(expression, "min_over_time"):
			value = 10
		case strings.Contains(expression, "max_over_time"):
			value = 50
		case strings.Contains(expression, "count_over_time"):
			value = 8
		case strings.Contains(expression, "stddev_over_time"):
			value = 20
		}
		item := map[string]any{"metric": metric}
		resultType := "vector"
		if r.URL.Path == "/api/v1/query_range" {
			start, err := strconv.ParseFloat(r.Form.Get("start"), 64)
			if err != nil {
				t.Error(err)
			}
			item["values"] = []any{[]any{start, "10"}, []any{start + 60, "50"}}
			resultType = "matrix"
		} else {
			if !strings.Contains(expression, "group by") && !strings.Contains(expression, "count by") {
				delete(metric, "__name__")
			}
			item["value"] = []any{float64(time.Now().Unix()), strconv.FormatFloat(value, 'g', -1, 64)}
		}
		envelope := map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": resultType,
				"result":     []any{item},
			},
		}
		if annotate {
			envelope["infos"] = []string{"test annotation"}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(envelope); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(backend.Close)
	config := mcp.DefaultConfig()
	config.Storage.Prometheus = []mcpstorage.PrometheusConfig{{
		RegionPattern: "test",
		Address:       backend.URL,
	}}
	queries, err := mcp.NewQueries(
		t.Context(),
		&config,
		backend.Client(),
		"",
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := queries.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	return queries, calls
}

func metricQueryRequest() *mcp.QueryMetricsRequest {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return &mcp.QueryMetricsRequest{
		Regions: []string{"test"},
		Names:   []string{"test_metric"},
		Window: mcp.TimeRange{
			Start: start,
			End:   start.Add(8 * time.Minute),
		},
		Mode: mcp.QueryModeTimeSeries,
	}
}

func TestMCPMetricQueries(t *testing.T) {
	queries, calls := newMCPMetricQueries(t, false)
	for _, mode := range []mcp.QueryMode{mcp.QueryModeTimeSeries, mcp.QueryModeSummary, mcp.QueryModeChanges, mcp.QueryModeComparison} {
		t.Run(string(mode), func(t *testing.T) {
			request := metricQueryRequest()
			request.Mode = mode
			if mode == mcp.QueryModeComparison {
				request.Baselines = []mcp.BaselineRequest{{
					ID: "before",
					Windows: []mcp.TimeRange{{
						Start: request.Window.Start.Add(-time.Hour),
						End:   request.Window.Start.Add(-time.Hour + 4*time.Minute),
					}},
				}}
			}
			response, err := queries.QueryMetrics(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			if mode == mcp.QueryModeTimeSeries {
				if response.Meta.Status != mcp.QueryStatusOK || len(response.Meta.Issues) != 1 || response.Meta.Issues[0].Reason != mcp.QueryReasonSampleTimestampUnavailable || response.Meta.Issues[0].Impact != mcp.QueryIssueImpactLimitation {
					t.Fatalf("timestamp limitation changed status: %+v", response.Meta)
				}
			} else if mode != mcp.QueryModeChanges && (response.Meta.Status != mcp.QueryStatusOK || len(response.Meta.Issues) != 0) {
				t.Fatalf("complete calculation has issues: %+v", response.Meta)
			}
			switch mode {
			case mcp.QueryModeTimeSeries:
				if len(response.Series) != 1 || len(response.Series[0].Points) != 2 || response.Series[0].Points[0].SampleTime != nil {
					t.Fatalf("series=%+v", response.Series)
				}
			case mcp.QueryModeSummary:
				if len(response.Statistics) != 5 || len(response.Series) != 0 {
					t.Fatalf("statistics=%+v", response.Statistics)
				}
			case mcp.QueryModeChanges:
				if len(response.Changes) != 1 || len(response.Series) != 1 || response.Changes[0].Description.RelativeAmplitude < 1.3 {
					t.Fatalf("changes=%+v", response.Changes)
				}
			case mcp.QueryModeComparison:
				if len(response.Comparisons) != 5 || !response.Comparisons[0].Comparable {
					t.Fatalf("comparisons=%+v", response.Comparisons)
				}
			}
		})
	}
	before := calls.Load()
	for _, tc := range []struct {
		name   string
		mutate func(*mcp.QueryMetricsRequest)
	}{
		{"empty mode", func(r *mcp.QueryMetricsRequest) { r.Mode = "" }},
		{"multiple regions", func(r *mcp.QueryMetricsRequest) { r.Regions = append(r.Regions, "other") }},
		{"long window", func(r *mcp.QueryMetricsRequest) { r.Window.End = r.Window.Start.Add(12*time.Hour + time.Nanosecond) }},
		{"label injection", func(r *mcp.QueryMetricsRequest) {
			value := "x"
			r.Filters = []mcp.LabelFilter{{
				Name:     `hostname"}`,
				Operator: "eq",
				Values: []mcp.Value{{
					Kind:   mcp.ValueKindString,
					String: &value,
				}},
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := metricQueryRequest()
			tc.mutate(request)
			if _, err := queries.QueryMetrics(t.Context(), request); err == nil {
				t.Fatal("invalid request accepted")
			}
		})
	}
	if calls.Load() != before {
		t.Fatal("invalid request accessed backend")
	}
}

func TestMCPRetainsAnnotations(t *testing.T) {
	queries, _ := newMCPMetricQueries(t, true)
	result, err := queries.QueryMetrics(t.Context(), metricQueryRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.Meta.Status != mcp.QueryStatusPartial || result.Meta.Issues[0].Cause == nil {
		t.Fatalf("annotation lost: %+v", result.Meta)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("test annotation")) || bytes.Contains(raw, []byte("Cause")) {
		t.Fatal("internal diagnostics leaked")
	}
}

func TestMCPProtocolToolsAndSchemas(t *testing.T) {
	queries, _ := newMCPMetricQueries(t, false)
	server := httptest.NewServer(mcp.NewHandler(queries))
	defer server.Close()
	client := sdk.NewClient(&sdk.Implementation{
		Name:    "test",
		Version: "v1",
	}, nil)
	session, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{
		Endpoint:   server.URL,
		HTTPClient: server.Client(),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if tool.InputSchema == nil || tool.OutputSchema == nil {
			t.Fatalf("missing schema: %s", tool.Name)
		}
		if tool.Name == "query_metrics" {
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(schema, []byte(`"filters"`)) || bytes.Contains(schema, []byte(`"labels"`)) {
				t.Fatalf("metric schema retained the old label input: %s", schema)
			}
		}
		raw, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"Cause", "sources", "completeness", "coverage_known", "metric_scope"} {
			if bytes.Contains(raw, []byte(`"`+field+`"`)) {
				t.Fatalf("obsolete or internal field %s exposed in %s", field, tool.Name)
			}
		}
		for _, reason := range []string{"execution_timed_out", "execution_failed", "budget_exceeded", "shard_failed", "result_window_exceeded", "sample_count_insufficient", "statistics_invalid", "sample_type_unsupported", "sample_loss_detected", "sample_timestamp_unavailable", "definition_unavailable", "stack_frame_unresolved"} {
			if !bytes.Contains(raw, []byte(`"`+reason+`"`)) {
				t.Fatalf("issue reason %s missing from %s schema", reason, tool.Name)
			}
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"query_metrics", "search_objects", "search_observations"}) {
		t.Fatalf("tools=%v", names)
	}
	result, err := session.CallTool(t.Context(), &sdk.CallToolParams{
		Name:      "query_metrics",
		Arguments: metricQueryRequest(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || result.StructuredContent == nil || len(result.Content) != 0 {
		t.Fatalf("tool result=%+v", result)
	}
	result, err = session.CallTool(t.Context(), &sdk.CallToolParams{
		Name:      "query_metrics",
		Arguments: map[string]any{"mode": "invented"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || result.StructuredContent != nil || len(result.Content) != 1 {
		t.Fatalf("invalid query mode result=%+v", result)
	}
	text, ok := result.Content[0].(*sdk.TextContent)
	if !ok || text.Text == "" {
		t.Fatalf("missing tool error text: %+v", result.Content)
	}
	window := metricQueryRequest().Window
	lookup, err := session.CallTool(t.Context(), &sdk.CallToolParams{
		Name: "search_objects",
		Arguments: map[string]any{
			"regions": []string{"test"},
			"window":  window,
			"query":   "node-a",
		},
	})
	if err != nil || lookup.IsError {
		t.Fatalf("object discovery with omitted page/scope: result=%+v error=%v", lookup, err)
	}
	objects, err := queries.SearchObjects(t.Context(), &mcp.SearchObjectsRequest{
		Regions: []string{"test"},
		Kinds:   []mcp.ObjectKind{mcp.ObjectKindNode},
		Window:  &window,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(objects.Objects) != 1 {
		t.Fatalf("objects=%+v", objects)
	}
}

func TestMCPTimeoutWaitsForBackend(t *testing.T) {
	entered, exited := make(chan struct{}), make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		close(entered)
		<-r.Context().Done()
		close(exited)
	}))
	defer backend.Close()
	config := mcp.DefaultConfig()
	config.ToolTimeout = internalconfig.Duration(50 * time.Millisecond)
	config.Storage.Prometheus = []mcpstorage.PrometheusConfig{{
		RegionPattern: "test",
		Address:       backend.URL,
	}}
	queries, err := mcp.NewQueries(
		t.Context(),
		&config,
		backend.Client(),
		"",
	)
	if err != nil {
		t.Fatal(err)
	}
	defer queries.Close(context.WithoutCancel(t.Context()))
	completed := make(chan error, 1)
	go func() { _, err := queries.QueryMetrics(t.Context(), metricQueryRequest()); completed <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("backend did not start")
	}
	select {
	case err := <-completed:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("query did not honor timeout")
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("backend request remained active after timeout")
	}
}

func TestMCPMetricIssueTargets(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        mcp.QueryMode
		metadata    bool
		reason      mcp.QueryReason
		path        string
		requestPath string
		status      mcp.QueryStatus
		impact      mcp.QueryIssueImpact
	}{
		{"definition failure", mcp.QueryModeTimeSeries, true, mcp.QueryReasonDefinitionUnavailable, "/definitions/0", "", mcp.QueryStatusOK, mcp.QueryIssueImpactLimitation},
		{"baseline timeout", mcp.QueryModeComparison, false, mcp.QueryReasonExecutionTimedOut, "/comparisons", "/baselines/0/windows/0", mcp.QueryStatusPartial, mcp.QueryIssueImpactIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries, _ := newMCPMetricQueries(t, false, func(w http.ResponseWriter, r *http.Request) bool {
				fail := tc.metadata && r.URL.Path == "/api/v1/metadata"
				if !tc.metadata && r.URL.Path == "/api/v1/query" {
					at, err := strconv.ParseFloat(r.Form.Get("time"), 64)
					if err != nil {
						t.Error(err)
					}
					fail = at < float64(metricQueryRequest().Window.Start.Unix())
				}
				if !fail {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				if _, err := w.Write([]byte(`{"status":"error","errorType":"timeout","error":"private backend diagnostics"}`)); err != nil {
					t.Error(err)
				}
				return true
			})
			request := metricQueryRequest()
			request.Mode = tc.mode
			if tc.mode == mcp.QueryModeComparison {
				request.Baselines = []mcp.BaselineRequest{{ID: "before", Windows: []mcp.TimeRange{{Start: request.Window.Start.Add(-time.Hour), End: request.Window.End.Add(-time.Hour)}, request.Window}}}
			}
			result, err := queries.QueryMetrics(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			if result.Meta.Status != tc.status {
				t.Fatalf("meta=%+v", result.Meta)
			}
			matched := 0
			for i := range result.Meta.Issues {
				issue := &result.Meta.Issues[i]
				if issue.Reason != tc.reason {
					continue
				}
				matched++
				if issue.Path != tc.path || issue.RequestPath != tc.requestPath || issue.Impact != tc.impact || issue.Cause == nil {
					t.Fatalf("issue=%+v", issue)
				}
			}
			if matched == 0 {
				t.Fatalf("missing issue: %+v", result.Meta)
			}
			if tc.mode == mcp.QueryModeComparison && (len(result.Statistics) != 10 || len(result.Comparisons) != 5) {
				t.Fatalf("successful target or second baseline was lost: %+v", result)
			}
			raw, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{`"sources"`, `"completeness"`, `private backend diagnostics`} {
				if bytes.Contains(raw, []byte(field)) {
					t.Fatalf("redundant or private data: %s", raw)
				}
			}
		})
	}
}

func TestMCPMetricBudgetIssue(t *testing.T) {
	queries, _ := newMCPMetricQueries(t, false)
	request := metricQueryRequest()
	request.Mode = mcp.QueryModeSummary
	// Five calculations per metric exhaust the shared 128-query budget.
	for i := 0; i < 26; i++ {
		request.Names = append(request.Names, "budget_metric_"+strconv.Itoa(i))
	}
	result, err := queries.QueryMetrics(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Meta.Status != mcp.QueryStatusPartial || len(result.Statistics) == 0 {
		t.Fatalf("result=%+v", result)
	}
	found := false
	for i := range result.Meta.Issues {
		issue := &result.Meta.Issues[i]
		if issue.Reason == mcp.QueryReasonBudgetExceeded {
			found = true
			if issue.Impact != mcp.QueryIssueImpactIncomplete || issue.Path != "/statistics" {
				t.Fatalf("issue=%+v", issue)
			}
		}
	}
	if !found {
		t.Fatalf("missing budget issue: %+v", result.Meta)
	}
}

func TestMCPIssueDeduplication(t *testing.T) {
	queries, _ := newMCPMetricQueries(t, false, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/query_range" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"test_metric","region":"test"},"values":[[1793491200,"NaN"],[1793491260,"NaN"]]}]}}`)); err != nil {
			t.Error(err)
		}
		return true
	})
	result, err := queries.QueryMetrics(t.Context(), metricQueryRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.Meta.Status != mcp.QueryStatusPartial || len(result.Series[0].Points) != 2 || len(result.Meta.Issues) != 2 {
		t.Fatalf("invalid samples or deduplication: %+v", result)
	}
	issue := result.Meta.Issues[0]
	if issue.Path != "/series/0" || issue.Reason != mcp.QueryReasonStatisticsInvalid || issue.Impact != mcp.QueryIssueImpactIncomplete {
		t.Fatalf("issue=%+v", issue)
	}
}

func TestMCPMissingStatisticIsPartial(t *testing.T) {
	queries, _ := newMCPMetricQueries(t, false, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/query" || !strings.Contains(r.Form.Get("query"), "count_over_time") {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`)); err != nil {
			t.Error(err)
		}
		return true
	})
	request := metricQueryRequest()
	request.Mode = mcp.QueryModeSummary
	result, err := queries.QueryMetrics(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Meta.Status != mcp.QueryStatusPartial || len(result.Meta.Issues) != 1 || len(result.Statistics) != 5 || result.Statistics[2].Value != nil {
		t.Fatalf("missing count statistic: %+v", result)
	}
	issue := result.Meta.Issues[0]
	if issue.Path != "/statistics/2" || issue.Reason != mcp.QueryReasonStatisticsInvalid || issue.Impact != mcp.QueryIssueImpactIncomplete {
		t.Fatalf("issue=%+v", issue)
	}
}
