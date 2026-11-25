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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	prommodel "github.com/prometheus/common/model"

	"github.com/ccfos/huatuo/internal/agent/mcp"
	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	internalconfig "github.com/ccfos/huatuo/internal/config"

	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"google.golang.org/protobuf/proto"
)

type stubProfileQueryService struct {
	selectRequest *querierv1.SelectMergeStacktracesRequest
	mergedRequest *querierv1.SelectMergeProfileRequest
	err           error
}

func (s *stubProfileQueryService) SelectMergeStacktraces(
	_ context.Context,
	request *querierv1.SelectMergeStacktracesRequest,
) (*querierv1.SelectMergeStacktracesResponse, error) {
	s.selectRequest = request
	return &querierv1.SelectMergeStacktracesResponse{}, s.err
}

func (s *stubProfileQueryService) SelectMergeProfile(_ context.Context, request *querierv1.SelectMergeProfileRequest) (*profilev1.Profile, error) {
	s.mergedRequest = request
	return &profilev1.Profile{
		Sample: []*profilev1.Sample{{Value: []int64{9007199254740993, 2, 3}}},
	}, s.err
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

func TestGetFlameGraphMetadata(t *testing.T) {
	handler := &APIHandler{profileQuery: &stubProfileQueryService{}}
	for _, tc := range []struct {
		name        string
		profileType string
		admin       bool
		wantKeys    []string
		wantError   string
	}{
		{
			name:        "irq grouping",
			profileType: profiling.ProfileTypeIRQTracingSample,
			admin:       true,
			wantKeys:    []string{"irq_context", "comm", "pid", "irq_vector"},
		},
		{
			name:        "oncpu grouping",
			profileType: profiling.ProfileTypeCpuSample,
			admin:       true,
			wantKeys:    []string{"comm", "pid", "java_entry"},
		},
		{
			name:        "offcpu grouping",
			profileType: profiling.ProfileTypeOffCpuSample,
			admin:       true,
			wantKeys:    []string{"comm", "pid", "offcpu_reason"},
		},
		{
			name:        "Dload grouping",
			profileType: profiling.ProfileTypeDloadSample,
			admin:       true,
			wantKeys:    []string{"stack_scope", "comm", "pid"},
		},
		{
			name:        "memory without grouping",
			profileType: profiling.ProfileTypePhysicalUsage,
			admin:       true,
			wantKeys:    []string{},
		},
		{
			name:        "invalid profile type",
			profileType: "invalid",
			admin:       true,
			wantError:   "invalid_request",
		},
		{
			name:        "administrator required",
			profileType: profiling.ProfileTypeIRQTracingSample,
			wantError:   "permission_denied",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := serverapi.GetFlameGraphMetadataRequestObject{
				Params: serverapi.GetFlameGraphMetadataParams{ProfileType: tc.profileType},
			}
			result, err := handler.GetFlameGraphMetadata(profileQueryContext(t, tc.admin), request)
			if tc.wantError != "" {
				var apiErr *response.APIError
				if !errors.As(err, &apiErr) || string(apiErr.Code) != tc.wantError {
					t.Fatalf("GetFlameGraphMetadata() error = %v, want %s", err, tc.wantError)
				}

				return
			}

			if err != nil {
				t.Fatalf("GetFlameGraphMetadata() error = %v", err)
			}

			metadata, ok := result.(serverapi.GetFlameGraphMetadata200JSONResponse)
			if !ok || metadata.DefaultGroupingLabelKeys == nil || !slices.Equal(metadata.DefaultGroupingLabelKeys, tc.wantKeys) {
				t.Fatalf("GetFlameGraphMetadata() response = %#v, want ordered keys %v", result, tc.wantKeys)
			}
		})
	}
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

func TestSelectMergeProfileKeepsInt64ValuesAndRequiresAdmin(t *testing.T) {
	service := &stubProfileQueryService{}
	handler := &APIHandler{profileQuery: service}
	const payload = `{"profileTypeID":"filesystem_io:bytes:bytes:operations:count","labelSelector":"{scope=\"host\",tracer_id=\"io-1\"}","start":"1200","end":"2400"}`
	body := serverapi.SelectMergeProfileJSONRequestBody(payload)
	request := serverapi.SelectMergeProfileRequestObject{Body: &body}
	if _, err := handler.SelectMergeProfile(profileQueryContext(t, false), request); err == nil || service.mergedRequest != nil {
		t.Fatalf("non-admin profile query reached the service: %v", err)
	}
	result, err := handler.SelectMergeProfile(profileQueryContext(t, true), request)
	if err != nil {
		t.Fatal(err)
	}
	if service.mergedRequest.Start != 1200 || service.mergedRequest.End != 2400 || service.mergedRequest.ProfileTypeID != profiling.ProfileTypeFilesystemIO {
		t.Fatalf("unexpected pprof query: %v", service.mergedRequest)
	}
	out := httptest.NewRecorder()
	if err := result.VisitSelectMergeProfileResponse(out); err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Sample []struct {
			Value []string `json:"value"`
		} `json:"sample"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Sample) != 1 || strings.Join(decoded.Sample[0].Value, ",") != "9007199254740993,2,3" {
		t.Fatalf("expected exact 64-bit values, got %s", out.Body.String())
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
	if !errors.As(err, &apiErr) || apiErr.Code != serverapi.ErrorCodeResultNotFound {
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
		"https://grafana.example/grafana/d?orgId=2",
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

func decodeMetricsView(t *testing.T, raw string) (*url.URL, mcp.QueryMetricsRequest) {
	t.Helper()
	view, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.RawURLEncoding.DecodeString(view.Query().Get("var-request"))
	if err != nil {
		t.Fatal(err)
	}
	var request mcp.QueryMetricsRequest
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	return view, request
}

func TestMCPMetricQueries(t *testing.T) {
	queries, calls := newMCPMetricQueries(t, false, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/query" {
			return false
		}
		at, err := strconv.ParseFloat(r.Form.Get("time"), 64)
		if err != nil {
			t.Error(err)
			return false
		}
		if at >= float64(metricQueryRequest().Window.Start.Unix()) {
			return false
		}
		var value string
		switch {
		case strings.Contains(r.Form.Get("query"), "avg_over_time"):
			value = "10"
		case strings.Contains(r.Form.Get("query"), "stddev_over_time"):
			value = "0"
		default:
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"region":"test","hostname":"node-a","cpu":"0"},"value":[%f,%q]}]}}`, at, value); err != nil {
			t.Error(err)
		}
		return true
	})
	for _, mode := range []mcp.QueryMode{mcp.QueryModeTimeSeries, mcp.QueryModeSummary, mcp.QueryModeChanges, mcp.QueryModeComparison} {
		t.Run(string(mode), func(t *testing.T) {
			request := metricQueryRequest()
			request.Mode = mode
			if mode == mcp.QueryModeComparison {
				request.Baselines = []mcp.BaselineRequest{{
					ID: "before",
					Windows: []mcp.TimeRange{
						{
							Start: request.Window.Start.Add(-time.Hour),
							End:   request.Window.Start.Add(-time.Hour + 4*time.Minute),
						},
						request.Window,
					},
				}}
			}
			response, err := queries.QueryMetrics(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			view, replay := decodeMetricsView(t, response.MetricsViewURL)
			if view.Host != "grafana.example" || view.Path != "/grafana/d/huatuo-mcp-metrics" || view.Query().Get("orgId") != "2" ||
				view.Query().Get("var-mode") != string(mode) ||
				view.Query().Get("from") != strconv.FormatInt(request.Window.Start.UnixMilli(), 10) ||
				view.Query().Get("to") != strconv.FormatInt(request.Window.End.UnixMilli(), 10) {
				t.Fatalf("metrics view URL = %s", view)
			}
			expectedReplay := *request
			expectedReplay.StepSeconds = response.StepSeconds
			expectedReplay.MaxSeries = mcp.DefaultMaxSeries
			if !reflect.DeepEqual(replay, expectedReplay) {
				t.Fatalf("replayed arguments = %+v, want %+v", replay, expectedReplay)
			}
			if response.Window != request.Window || len(response.Series) != 1 ||
				response.Series[0].ID != "GIqQEZR7CAMR2oXDRn1PAg" || response.Series[0].Name != "test_metric" {
				t.Fatalf("window or series identity=%+v", response)
			}
			if len(response.Definitions) != 1 || response.Definitions[0] != (mcp.MetricDefinition{
				Name: "test_metric",
				Help: "Test metric",
				Type: "gauge",
				Unit: "count",
			}) {
				t.Fatalf("definitions=%+v", response.Definitions)
			}
			if mode == mcp.QueryModeTimeSeries {
				if response.QueryStatus.Status != mcp.QueryStatusOK || len(response.QueryStatus.Issues) != 1 || response.QueryStatus.Issues[0].Reason != mcp.QueryReasonSampleTimestampUnavailable || response.QueryStatus.Issues[0].Impact != mcp.QueryIssueImpactLimitation {
					t.Fatalf("timestamp limitation changed status: %+v", response.QueryStatus)
				}
			} else if mode != mcp.QueryModeChanges && (response.QueryStatus.Status != mcp.QueryStatusOK || len(response.QueryStatus.Issues) != 0) {
				t.Fatalf("complete calculation has issues: %+v", response.QueryStatus)
			}
			switch mode {
			case mcp.QueryModeTimeSeries:
				if len(response.Series) != 1 || len(response.Series[0].Points) != 2 || response.Series[0].Points[0].SampleTime != nil {
					t.Fatalf("series=%+v", response.Series)
				}
				request.StepSeconds = 30
				request.Window.Start = request.Window.Start.Add(time.Minute)
				second, err := queries.QueryMetrics(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				if len(second.Series) != 1 || second.Series[0].ID != response.Series[0].ID ||
					second.Window != request.Window || second.StepSeconds != request.StepSeconds {
					t.Fatalf("series ID or evaluation window after query changes: %+v", second)
				}
			case mcp.QueryModeSummary:
				if len(response.Series[0].Statistics) != 5 || len(response.Series[0].Points) != 0 || response.StepSeconds != 0 {
					t.Fatalf("summary=%+v", response)
				}
			case mcp.QueryModeChanges:
				series := &response.Series[0]
				if len(series.StatisticChanges) != 1 || len(series.Statistics) != 5 ||
					series.StatisticChanges[0].Description.RelativeAmplitude < 1.3 {
					t.Fatalf("change series=%+v", series)
				}
			case mcp.QueryModeComparison:
				series := &response.Series[0]
				if len(series.Statistics) != 5 || len(series.Comparisons) != 2 {
					t.Fatalf("comparison series=%+v", series)
				}
				comparison := &series.Comparisons[0]
				if len(comparison.StatisticChanges) != 5 || comparison.BaselineID != "before" ||
					comparison.BaselineWindowIndex != 0 || comparison.BaselineWindow != request.Baselines[0].Windows[0] ||
					comparison.BaselineSeriesID != series.ID {
					t.Fatalf("comparison=%+v", comparison)
				}
				change := &comparison.StatisticChanges[3]
				if change.Function != "avg" || change.PrimaryValue == nil || *change.PrimaryValue != 30 ||
					change.BaselineValue == nil || *change.BaselineValue != 10 ||
					change.ValueChange == nil || *change.ValueChange != 20 || change.ValueChangeRatio == nil ||
					*change.ValueChangeRatio != 2 || change.MissingReason != "" {
					t.Fatalf("average comparison=%+v", change)
				}
				change = &comparison.StatisticChanges[4]
				if change.Function != "stddev" || change.BaselineValue == nil || *change.BaselineValue != 0 ||
					change.ValueChange == nil || *change.ValueChange != 20 || change.ValueChangeRatio != nil ||
					change.MissingReason != mcp.QueryReasonZeroBaseline {
					t.Fatalf("zero baseline comparison=%+v", change)
				}
				change = &series.Comparisons[1].StatisticChanges[3]
				if change.ValueChange == nil || *change.ValueChange != 0 || change.ValueChangeRatio == nil ||
					*change.ValueChangeRatio != 0 || change.MissingReason != "" {
					t.Fatalf("unchanged average comparison=%+v", change)
				}
			}
		})
	}
	t.Run("replay metric discovery", func(t *testing.T) {
		request := metricQueryRequest()
		request.Mode = mcp.QueryModeSummary
		request.Names = nil
		response, err := queries.QueryMetrics(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		_, replay := decodeMetricsView(t, response.MetricsViewURL)
		if len(response.Series) != 1 || len(replay.Names) != 0 {
			t.Fatalf("discovered series = %d, replay metric names = %v", len(response.Series), replay.Names)
		}
	})
	t.Run("omit long metrics view URL", func(t *testing.T) {
		request := metricQueryRequest()
		request.Mode = mcp.QueryModeTimeSeries
		short, err := queries.QueryMetrics(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		decodeMetricsView(t, short.MetricsViewURL)

		value := strings.Repeat("a", 6_100)
		request.Filters = append(request.Filters, mcp.LabelFilter{
			Name:     "description",
			Operator: "eq",
			Values:   []mcp.Value{{Kind: mcp.ValueKindString, String: &value}},
		})
		long, err := queries.QueryMetrics(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if long.MetricsViewURL != "" || long.QueryStatus.Status != short.QueryStatus.Status ||
			!reflect.DeepEqual(long.Series, short.Series) || !reflect.DeepEqual(long.Definitions, short.Definitions) {
			t.Fatalf("long view URL changed query data or status: link length=%d, status=%s, series=%d, definitions=%d",
				len(long.MetricsViewURL), long.QueryStatus.Status, len(long.Series), len(long.Definitions))
		}
	})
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
	if result.QueryStatus.Status != mcp.QueryStatusPartial || len(result.QueryStatus.Issues) == 0 || result.QueryStatus.Issues[0].Reason != mcp.QueryReasonStatisticsInvalid {
		t.Fatalf("annotation lost: %+v", result.QueryStatus)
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
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, mcp.ErrQueryTimeout) {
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
		status      mcp.QueryStatusCode
		impact      mcp.QueryIssueImpact
	}{
		{"definition failure", mcp.QueryModeTimeSeries, true, mcp.QueryReasonDefinitionUnavailable, "/definitions/0", "", mcp.QueryStatusOK, mcp.QueryIssueImpactLimitation},
		{"baseline timeout", mcp.QueryModeComparison, false, mcp.QueryReasonExecutionTimedOut, "/series", "/baselines/0/windows/0", mcp.QueryStatusPartial, mcp.QueryIssueImpactIncomplete},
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
			if result.QueryStatus.Status != tc.status {
				t.Fatalf("query_status=%+v", result.QueryStatus)
			}
			matched := 0
			for i := range result.QueryStatus.Issues {
				issue := &result.QueryStatus.Issues[i]
				if issue.Reason != tc.reason {
					continue
				}
				matched++
				if issue.Path != tc.path || issue.RequestPath != tc.requestPath || issue.Impact != tc.impact {
					t.Fatalf("issue=%+v", issue)
				}
			}
			if matched == 0 {
				t.Fatalf("missing issue: %+v", result.QueryStatus)
			}
			if tc.mode == mcp.QueryModeComparison {
				if len(result.Series) != 1 || len(result.Series[0].Statistics) != 5 || len(result.Series[0].Comparisons) != 1 {
					t.Fatalf("successful primary or second baseline was lost: %+v", result)
				}
				if comparison := &result.Series[0].Comparisons[0]; comparison.BaselineWindowIndex != 1 ||
					comparison.BaselineWindow != request.Window || len(comparison.StatisticChanges) != 5 {
					t.Fatalf("comparison=%+v", comparison)
				}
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
	if result.QueryStatus.Status != mcp.QueryStatusPartial || len(result.Series) == 0 {
		t.Fatalf("result=%+v", result)
	}
	found := false
	for i := range result.QueryStatus.Issues {
		issue := &result.QueryStatus.Issues[i]
		if issue.Reason == mcp.QueryReasonBudgetExceeded {
			found = true
			if issue.Impact != mcp.QueryIssueImpactIncomplete || issue.Path != "/series" {
				t.Fatalf("issue=%+v", issue)
			}
		}
	}
	if !found {
		t.Fatalf("missing budget issue: %+v", result.QueryStatus)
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
	if result.QueryStatus.Status != mcp.QueryStatusPartial || len(result.Series[0].Points) != 2 || len(result.QueryStatus.Issues) != 2 {
		t.Fatalf("invalid samples or deduplication: %+v", result)
	}
	issue := result.QueryStatus.Issues[0]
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
	if result.QueryStatus.Status != mcp.QueryStatusPartial || len(result.QueryStatus.Issues) != 1 ||
		len(result.Series) != 1 || len(result.Series[0].Statistics) != 5 || result.Series[0].Statistics[2].Value != nil {
		t.Fatalf("missing count statistic: %+v", result)
	}
	issue := result.QueryStatus.Issues[0]
	if issue.Path != "/series/0/statistics/2" || issue.Reason != mcp.QueryReasonStatisticsInvalid || issue.Impact != mcp.QueryIssueImpactIncomplete {
		t.Fatalf("issue=%+v", issue)
	}
}

func TestMCPMetricErrorContract(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		errorType string
		want      error
		reason    string
	}{
		{
			name:      "backend timeout",
			status:    http.StatusUnprocessableEntity,
			errorType: "timeout",
			want:      mcp.ErrQueryTimeout,
			reason:    "timeout",
		},
		{
			name:      "backend failure",
			status:    http.StatusUnprocessableEntity,
			errorType: "execution",
			want:      mcp.ErrQueryFailed,
			reason:    "query_failed",
		},
		{
			name:      "generated query rejected",
			status:    http.StatusBadRequest,
			errorType: "bad_data",
			want:      mcp.ErrQueryFailed,
			reason:    "query_failed",
		},
		{
			name:      "backend unauthorized",
			status:    http.StatusUnauthorized,
			errorType: "bad_data",
			want:      mcp.ErrBackendAccessDenied,
			reason:    "backend_access_denied",
		},
		{
			name:      "backend forbidden",
			status:    http.StatusForbidden,
			errorType: "bad_data",
			want:      mcp.ErrBackendAccessDenied,
			reason:    "backend_access_denied",
		},
		{
			name:      "backend canceled",
			status:    http.StatusUnprocessableEntity,
			errorType: "canceled",
			want:      mcp.ErrQueryFailed,
			reason:    "query_failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries, _ := newMCPMetricQueries(t, false, func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if err := json.NewEncoder(w).Encode(map[string]string{
					"status":    "error",
					"errorType": tc.errorType,
					"error":     "private backend address/index diagnostics",
				}); err != nil {
					t.Error(err)
				}
				return true
			})
			_, err := queries.QueryMetrics(t.Context(), metricQueryRequest())
			if !errors.Is(err, tc.want) {
				t.Fatalf("QueryMetrics() error = %v, want %v", err, tc.want)
			}
			var backendErr *prometheusv1.Error
			if errors.As(err, &backendErr) || errors.Is(err, driver.ErrAccessDenied) ||
				errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
				strings.Contains(err.Error(), "private backend") {
				t.Fatalf("backend diagnostics or cancellation identity escaped: %v", err)
			}
			handler := mcp.NewHandler(queries)
			args, err := json.Marshal(metricQueryRequest())
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query_metrics","arguments":%s}}`, args),
			))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var envelope struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if !envelope.Result.IsError || len(envelope.Result.Content) != 1 {
				t.Fatalf("tool error = %s", response.Body.String())
			}
			var failure struct {
				Reason    string `json:"reason"`
				Retryable bool   `json:"retryable"`
			}
			if err := json.Unmarshal([]byte(envelope.Result.Content[0].Text), &failure); err != nil {
				t.Fatal(err)
			}
			if failure.Reason != tc.reason || failure.Retryable || strings.Contains(response.Body.String(), "private backend") {
				t.Fatalf("public error = %s", response.Body.String())
			}
		})
	}
}

func TestMCPMetricEvaluationLimitContract(t *testing.T) {
	queries, _ := newMCPMetricQueries(t, false, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/query_range" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"test_metric","region":"test","cpu":"0"},"values":[]},{"metric":{"__name__":"test_metric","region":"test","cpu":"1"},"values":[]}]}}`)); err != nil {
			t.Error(err)
		}
		return true
	})
	request := metricQueryRequest()
	request.MaxSeries = 1
	_, err := queries.QueryMetrics(t.Context(), request)
	if !errors.Is(err, mcp.ErrEvaluationLimitExceeded) || errors.Is(err, driver.ErrInvalidQuery) || errors.Is(err, mcpstorage.ErrEvaluationLimitExceeded) {
		t.Fatalf("query limit classification = %v", err)
	}
}

func TestMCPStorageErrorContract(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		want      []error
		partial   bool
		paginated bool
	}{
		{
			name:   "result window",
			status: http.StatusBadRequest,
			body:   `{"error":{"type":"illegal_argument_exception","reason":"Result window is too large; index.max_result_window private backend diagnostics"},"status":400}`,
			want:   []error{mcp.ErrResultWindowExceeded},
		},
		{
			name:   "access denied",
			status: http.StatusForbidden,
			body:   `{"error":{"type":"security_exception","reason":"private backend diagnostics"},"status":403}`,
			want:   []error{mcp.ErrBackendAccessDenied},
		},
		{
			name:   "invalid backend query",
			status: http.StatusBadRequest,
			body:   `{"error":{"type":"parsing_exception","reason":"private backend diagnostics"},"status":400}`,
			want:   []error{mcp.ErrQueryFailed},
		},
		{
			name:   "timeout and shard failure",
			status: http.StatusOK,
			body:   `{"timed_out":true,"_shards":{"failed":1},"hits":{"hits":[]}}`,
			want:   []error{mcp.ErrQueryTimeout, mcp.ErrShardFailure},
		},
		{
			name:    "partial timeout and shard failure",
			status:  http.StatusOK,
			partial: true,
		},
		{
			name:      "normal pagination",
			status:    http.StatusOK,
			paginated: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := tc.body
				switch {
				case r.URL.Path == "/":
					body = `{"version":{"number":"8.15.5"}}`
				case r.Method == http.MethodDelete:
					body = `{"succeeded":true,"num_freed":1}`
				default:
					w.WriteHeader(tc.status)
					if tc.partial || tc.paginated {
						source := map[string]any{
							"region": "test", "hostname": "node-a", "tracer_id": "event-a",
							"tracer_type": "event", "tracer_name": "blk_device_health",
							"observed_timestamp": "2026-11-01T00:01:00Z",
							"uploaded_timestamp": "2026-11-01T00:01:00Z",
							"tracer_data":        map[string]any{"type": "block_error"},
						}
						failed := 0
						if tc.partial {
							failed = 1
						}
						payload := map[string]any{
							"timed_out": tc.partial,
							"_shards":   map[string]any{"failed": failed},
							"hits": map[string]any{"hits": []any{
								map[string]any{"_id": "a", "_source": source},
								map[string]any{"_id": "b", "_source": source},
							}},
						}
						if err := json.NewEncoder(w).Encode(payload); err != nil {
							t.Error(err)
						}
						return
					}
				}
				if _, err := w.Write([]byte(body)); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(backend.Close)
			config := mcp.DefaultConfig()
			config.Storage.Elasticsearch = []mcpstorage.ElasticsearchConfig{{
				RegionPattern: "test",
				Address:       backend.URL,
				Index:         "private-index",
				Username:      "test",
				Password:      "test",
			}}
			queries, err := mcp.NewQueries(t.Context(), &config, backend.Client(), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := queries.Close(context.WithoutCancel(t.Context())); err != nil {
					t.Error(err)
				}
			})
			response, err := queries.QueryEvents(t.Context(), &mcp.QueryTracingRequest{
				Object: mcp.ObjectRef{
					Kind: mcp.ObjectKindNode,
					ID:   base64.RawURLEncoding.EncodeToString([]byte(`{"region":"test","hostname":"node-a"}`)),
				},
				Window: metricQueryRequest().Window,
				Page:   mcp.PageRequest{Limit: 1},
			})
			for _, want := range tc.want {
				if !errors.Is(err, want) {
					t.Fatalf("QueryEvents() = %v, want %v", err, want)
				}
			}
			if err != nil {
				for _, backendErr := range []error{driver.ErrQueryTimeout, driver.ErrShardFailure, driver.ErrResultWindowExceeded, driver.ErrAccessDenied} {
					if errors.Is(err, backendErr) {
						t.Fatalf("backend identity escaped: %v", err)
					}
				}
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("backend text escaped: %v", err)
				}
			}
			if tc.partial {
				if err != nil || len(response.Documents) != 1 || response.QueryStatus.Status != mcp.QueryStatusPartial || response.NextCursor != "" || len(response.QueryStatus.Issues) != 2 {
					t.Fatalf("partial response=%+v error=%v", response, err)
				}
				if response.QueryStatus.Issues[0].Reason != mcp.QueryReasonExecutionTimedOut || response.QueryStatus.Issues[1].Reason != mcp.QueryReasonShardFailed || !response.QueryStatus.Issues[1].Retryable {
					t.Fatalf("partial reasons=%+v", response.QueryStatus.Issues)
				}
			}
			if tc.paginated && (err != nil || len(response.Documents) != 1 || response.NextCursor == "" || response.QueryStatus.Status != mcp.QueryStatusOK) {
				t.Fatalf("normal page=%+v error=%v", response, err)
			}
		})
	}
}

func TestMCPOutputLimitMessageUsesPublicReason(t *testing.T) {
	if string(mcp.QueryReasonOutputLimitExceeded) != "output_limit_exceeded" {
		t.Fatalf("output limit reason changed: %q", mcp.QueryReasonOutputLimitExceeded)
	}
	message := mcp.QueryReasonOutputLimitExceeded.Message()
	if !strings.Contains(message, "MCP.MaxOutputPerQuery") || !strings.Contains(message, "narrow") || message == string(mcp.QueryReasonOutputLimitExceeded) {
		t.Fatalf("output limit message is not actionable: %q", message)
	}
}

func TestMCPFilterRejectsInvalidArgumentsBeforeBackendAccess(t *testing.T) {
	queries, calls := newMCPMetricQueries(t, false)
	before := calls.Load()
	invalidFilters := map[string]string{
		"missing operator": `{"name":"hostname","values":[{"kind":"string","string":"node-a"}]}`,
		"unknown operator": `{"name":"hostname","operator":"unknown","values":[{"kind":"string","string":"node-a"}]}`,
		"empty name":       `{"name":"","operator":"eq","values":[{"kind":"string","string":"node-a"}]}`,
		"missing values":   `{"name":"hostname","operator":"eq"}`,
		"empty values":     `{"name":"hostname","operator":"eq","values":[]}`,
		"multiple values":  `{"name":"hostname","operator":"eq","values":[{"kind":"string","string":"node-a"},{"kind":"string","string":"node-b"}]}`,
		"empty string":     `{"name":"hostname","operator":"eq","values":[{"kind":"string","string":""}]}`,
		"integer value":    `{"name":"hostname","operator":"eq","values":[{"kind":"integer","integer":1}]}`,
		"missing string":   `{"name":"hostname","operator":"eq","values":[{"kind":"string"}]}`,
		"missing kind":     `{"name":"hostname","operator":"eq","values":[{"string":"node-a"}]}`,
		"unknown kind":     `{"name":"hostname","operator":"eq","values":[{"kind":"unknown","string":"node-a"}]}`,
		"wrong member":     `{"name":"hostname","operator":"eq","values":[{"kind":"string","integer":1}]}`,
		"extra member":     `{"name":"hostname","operator":"eq","values":[{"kind":"string","string":"node-a","boolean":false}]}`,
	}
	for _, operator := range []string{"ne", "in", "regex", "not_regex", "exists", "not_exists"} {
		invalidFilters[operator] = fmt.Sprintf(`{"name":"hostname","operator":%q,"values":[{"kind":"string","string":"node-a"}]}`, operator)
	}
	for name, raw := range invalidFilters {
		t.Run(name, func(t *testing.T) {
			var filter mcp.LabelFilter
			if err := json.Unmarshal([]byte(raw), &filter); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"metrics", "metric baseline", "events", "traces", "profile", "comparison baseline", "comparison target"} {
				t.Run(path, func(t *testing.T) {
					metric := metricQueryRequest()
					selector := mcp.ProfileSelector{
						Regions: []string{"test"},
						Object: mcp.ObjectRef{
							Kind: mcp.ObjectKindNode,
							ID:   base64.RawURLEncoding.EncodeToString([]byte(`{"region":"test","hostname":"node-a"}`)),
						},
						Window:        metric.Window,
						ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
					}
					var err error
					switch path {
					case "metrics":
						metric.Filters = []mcp.LabelFilter{filter}
						_, err = queries.QueryMetrics(t.Context(), metric)
					case "metric baseline":
						metric.Mode = mcp.QueryModeComparison
						metric.Baselines = []mcp.BaselineRequest{{
							ID:      "before",
							Windows: []mcp.TimeRange{metric.Window},
							Filters: []mcp.LabelFilter{filter},
						}}
						_, err = queries.QueryMetrics(t.Context(), metric)
					case "events", "traces":
						request := &mcp.QueryTracingRequest{
							Object:  selector.Object,
							Window:  metric.Window,
							Filters: []mcp.LabelFilter{filter},
						}
						if path == "events" {
							_, err = queries.QueryEvents(t.Context(), request)
						} else {
							_, err = queries.QueryTraces(t.Context(), request)
						}
					case "profile":
						selector.Filters = []mcp.LabelFilter{filter}
						_, err = queries.QueryProfiles(t.Context(), &mcp.QueryProfilesRequest{Selector: selector})
					case "comparison baseline", "comparison target":
						request := &mcp.CompareProfilesRequest{
							Baseline:      selector,
							Target:        selector,
							Method:        mcp.ProfileComparisonMethodBoth,
							Normalization: mcp.ProfileNormalizationNone,
							MatchBy:       mcp.ProfileMatchByStack,
						}
						if path == "comparison baseline" {
							request.Baseline.Filters = []mcp.LabelFilter{filter}
						} else {
							request.Target.Filters = []mcp.LabelFilter{filter}
						}
						_, err = queries.CompareProfiles(t.Context(), request)
					}
					if !errors.Is(err, mcp.ErrInvalidArgument) {
						t.Fatalf("%s accepted invalid filter or returned another category: %v", path, err)
					}
					if calls.Load() != before {
						t.Fatal("invalid filter reached the query backend")
					}
				})
			}
		})
	}
}

func TestMCPMetricEqualityPreservesLiteralValues(t *testing.T) {
	for _, value := range []string{` Worker.*"\ `, " "} {
		t.Run(value, func(t *testing.T) {
			captured := make(chan string, 1)
			queries, _ := newMCPMetricQueries(t, false, func(_ http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/api/v1/query_range" {
					captured <- r.Form.Get("query")
				}
				return false
			})
			request := metricQueryRequest()
			request.Filters = []mcp.LabelFilter{{
				Name:     "hostname",
				Operator: mcp.FilterOperatorEqual,
				Values: []mcp.Value{{
					Kind:   mcp.ValueKindString,
					String: &value,
				}},
			}}
			request.Window.Start = request.Window.Start.Add(time.Nanosecond)
			response, err := queries.QueryMetrics(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			_, replay := decodeMetricsView(t, response.MetricsViewURL)
			if !reflect.DeepEqual(replay.Filters, request.Filters) || replay.Window != request.Window {
				t.Fatalf("replayed filters or window = %+v", replay)
			}
			want := "hostname=" + strconv.Quote(value)
			select {
			case got := <-captured:
				if !strings.Contains(got, want) {
					t.Fatalf("selector=%q, want literal equality %q", got, want)
				}
			default:
				t.Fatal("metric query did not reach the range endpoint")
			}
		})
	}
}

// newMCPStoredQueries owns the backend protocol and cleanup for stored JSON tests.
func newMCPStoredQueries(
	t *testing.T,
	document *types.Document,
	payload json.RawMessage,
) *mcp.Queries {
	t.Helper()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch {
		case r.URL.Path == "/":
			body = map[string]any{"version": map[string]string{"number": "8.15.5"}}
		case r.Method == http.MethodDelete:
			body = map[string]any{"succeeded": true, "num_freed": 1}
		case r.URL.Path == "/_search/scroll":
			body = map[string]any{
				"_scroll_id": "observation-scroll",
				"hits":       map[string]any{"hits": []any{}},
			}
		default:
			if document == nil {
				t.Errorf("catalog queried stored data: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			source := struct {
				*types.Document
				Payload json.RawMessage `json:"tracer_data"`
			}{
				Document: document,
				Payload:  payload,
			}
			body = map[string]any{
				"_scroll_id": "observation-scroll",
				"hits": map[string]any{"hits": []any{map[string]any{
					"_id":     "observation-a",
					"_source": source,
				}}},
			}
		}

		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(backend.Close)

	config := mcp.DefaultConfig()
	config.Storage.Elasticsearch = []mcpstorage.ElasticsearchConfig{{
		RegionPattern: "test",
		Address:       backend.URL,
		Index:         "observations",
		Username:      "test",
		Password:      "test",
	}}
	queries, err := mcp.NewQueries(t.Context(), &config, backend.Client(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := queries.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})

	return queries
}

func TestMCPStoredObservationCatalog(t *testing.T) {
	queries := newMCPStoredQueries(t, nil, nil)
	catalog, err := queries.SearchObservations(t.Context(), &mcp.SearchObservationsRequest{
		Object: mcp.ObjectRef{
			Kind: mcp.ObjectKindNode,
			ID:   base64.RawURLEncoding.EncodeToString([]byte(`{"region":"test","hostname":"node-a"}`)),
		},
		Window: metricQueryRequest().Window,
		Forms:  []string{types.TracerRunTypeEvent, types.TracerRunTypeAutotracing},
	})
	if err != nil {
		t.Fatal(err)
	}

	definitions := tracing.ObservationDefinitions()
	if len(catalog.Observations) != len(definitions) {
		t.Fatalf("catalog size=%d, want %d", len(catalog.Observations), len(definitions))
	}

	for _, definition := range definitions {
		id := "huatuo.tracing." + definition.RunType + "." + definition.Name + ".v1"
		index := slices.IndexFunc(catalog.Observations, func(item mcp.ObservationDescriptor) bool {
			return item.ID == id
		})
		if index < 0 {
			t.Fatalf("catalog omitted %s", id)
		}

		item := &catalog.Observations[index]
		var selection mcp.QueryTracingRequest
		if err := json.Unmarshal(item.QueryArguments, &selection); err != nil {
			t.Fatal(err)
		}

		tool := "query_events"
		if definition.RunType == types.TracerRunTypeAutotracing {
			tool = "query_traces"
		}

		if item.Form != definition.RunType || item.QueryTool != tool {
			t.Fatalf("catalog classification changed: %+v", item)
		}
		if !slices.Equal(selection.TracerNames, []string{definition.Name}) {
			t.Fatalf("catalog tracer selection=%v", selection.TracerNames)
		}
		if !slices.Equal(selection.TracerTypes, []string{definition.RunType}) {
			t.Fatalf("catalog type selection=%v", selection.TracerTypes)
		}
	}
}

func TestMCPStoredObservationJSON(t *testing.T) {
	for _, tc := range []struct {
		name       string
		runType    string
		payload    string
		corruption string
		wantErr    bool
	}{
		{
			name:    types.TracerNameMemoryOOMKill,
			runType: types.TracerRunTypeEvent,
			payload: `{"counter":18446744073709551615,"future_field":{"value":true}}`,
		},
		{
			name:    types.TracerNameCPUSys,
			runType: types.TracerRunTypeAutotracing,
			payload: `{"counter":18446744073709551615,"stacks":[]}`,
		},
		{
			name:    types.TracerNameSchedBlameExternal,
			runType: types.TracerRunTypeEvent,
			payload: `{"stacks":[]}`,
		},
		{
			name:    "future_array",
			runType: types.TracerRunTypeEvent,
			payload: `[18446744073709551615,{"future_field":true}]`,
		},
		{
			name:    "future_number",
			runType: types.TracerRunTypeAutotracing,
			payload: `18446744073709551615`,
		},
		{
			name:    "future_large_exponent",
			runType: types.TracerRunTypeAutotracing,
			payload: `{"counter":1e400}`,
		},
		{
			name:    "future_integer_digits",
			runType: types.TracerRunTypeEvent,
			payload: `{"counter":` + strings.Repeat("9", 400) + `}`,
		},
		{
			name:    "future_exponent_digits",
			runType: types.TracerRunTypeEvent,
			payload: `1e9999999`,
		},
		{
			name:    "future_payload_metadata",
			runType: types.TracerRunTypeEvent,
			payload: `{"sources":["device-a"],"completeness":{"status":"observed"}}`,
		},
		{
			name:    "invalid_payload",
			runType: types.TracerRunTypeEvent,
			payload: `null`,
			wantErr: true,
		},
		{
			name:       "invalid_region",
			runType:    types.TracerRunTypeEvent,
			payload:    `{}`,
			corruption: "region",
			wantErr:    true,
		},
		{
			name:       "invalid_hostname",
			runType:    types.TracerRunTypeEvent,
			payload:    `{}`,
			corruption: "hostname",
			wantErr:    true,
		},
		{
			name:       "invalid_identity",
			runType:    types.TracerRunTypeAutotracing,
			payload:    `{}`,
			corruption: "identity",
			wantErr:    true,
		},
		{
			name:       "invalid_timestamp",
			runType:    types.TracerRunTypeAutotracing,
			payload:    `{}`,
			corruption: "timestamp",
			wantErr:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			timestamp := timeutil.Timestamp{Time: metricQueryRequest().Window.Start.Add(time.Minute)}
			document := types.Document{
				Metadata: observation.Metadata{
					Region:   "test",
					Hostname: "node-a",
				},
				TracerID:          "observation-a",
				TracerName:        tc.name,
				TracerRunType:     tc.runType,
				UploadedTimestamp: timestamp,
			}
			if tc.runType == types.TracerRunTypeEvent {
				document.ObservedTimestamp = &timestamp
			} else {
				document.StartedTimestamp = &timestamp
			}
			switch tc.corruption {
			case "region":
				document.Region = "other"
			case "hostname":
				document.Hostname = ""
			case "identity":
				document.TracerID = ""
			case "timestamp":
				document.StartedTimestamp = nil
			}

			queries := newMCPStoredQueries(t, &document, json.RawMessage(tc.payload))
			args, err := json.Marshal(mcp.QueryTracingRequest{
				Object: mcp.ObjectRef{
					Kind: mcp.ObjectKindNode,
					ID:   base64.RawURLEncoding.EncodeToString([]byte(`{"region":"test","hostname":"node-a"}`)),
				},
				Window:      metricQueryRequest().Window,
				TracerNames: []string{tc.name},
			})
			if err != nil {
				t.Fatal(err)
			}

			tool := "query_events"
			if tc.runType == types.TracerRunTypeAutotracing {
				tool = "query_traces"
			}

			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
				fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args),
			))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			response := httptest.NewRecorder()
			mcp.NewHandler(queries).ServeHTTP(response, request)

			var envelope struct {
				Error  json.RawMessage `json:"error"`
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
					StructuredContent struct {
						Documents []struct {
							Name      string          `json:"tracer_name"`
							RunType   string          `json:"tracer_type"`
							Payload   json.RawMessage `json:"tracer_data"`
							Timestamp json.RawMessage `json:"timestamp"`
						} `json:"documents"`
						QueryStatus mcp.QueryStatus `json:"query_status"`
					} `json:"structuredContent"`
				} `json:"result"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}

			if response.Code != http.StatusOK || len(envelope.Error) > 0 {
				t.Fatalf("MCP protocol response=%s", response.Body.String())
			}
			if envelope.Result.IsError != tc.wantErr {
				t.Fatalf("MCP observation response=%s", response.Body.String())
			}
			if tc.wantErr {
				if len(envelope.Result.Content) != 1 {
					t.Fatalf("MCP tool error=%s", response.Body.String())
				}

				var failure struct {
					Reason mcp.QueryReason `json:"reason"`
				}
				if err := json.Unmarshal([]byte(envelope.Result.Content[0].Text), &failure); err != nil {
					t.Fatal(err)
				}
				if failure.Reason != mcp.QueryReasonQueryFailed {
					t.Fatalf("invalid stored JSON reason=%s", failure.Reason)
				}

				return
			}

			result := &envelope.Result.StructuredContent
			if result.QueryStatus.Status != mcp.QueryStatusOK || len(result.QueryStatus.Issues) != 0 {
				t.Fatalf("normal stored JSON read is incomplete: %+v", result.QueryStatus)
			}
			if len(envelope.Result.Content) != 0 || len(result.Documents) != 1 {
				t.Fatalf("MCP JSON collections=%s", response.Body.String())
			}

			saved := &result.Documents[0]
			if saved.Name != tc.name || saved.RunType != tc.runType {
				t.Fatalf("stored observation identity=%+v", saved)
			}
			if len(saved.Timestamp) != 0 {
				t.Fatalf("observation contains a duplicate timestamp: %s", saved.Timestamp)
			}
			if string(saved.Payload) != tc.payload {
				t.Fatalf("stored JSON changed: %s", saved.Payload)
			}
		})
	}
}
