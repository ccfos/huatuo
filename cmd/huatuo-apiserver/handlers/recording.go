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
	"context"
	"fmt"
	"net/http"
	"strconv"

	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/profiling"

	"github.com/google/uuid"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"google.golang.org/protobuf/proto"
)

func parseRecordingSelector(profileType, selector string) (string, map[string]string, error) {
	matchers, err := parser.ParseMetricSelector(selector)
	if profileType != profiling.ProfileTypeCpuSample || err != nil {
		return "", nil, response.ErrInvalidRequest.WithMessage("require a native CPU profile and an exact job selector")
	}
	var id string
	filters := make(map[string]string)
	for _, m := range matchers {
		if m.Type != labels.MatchEqual {
			return "", nil, response.ErrInvalidRequest.WithMessage("only exact recording labels are supported")
		}
		if m.Name == "id" {
			parsed, err := uuid.Parse(m.Value)
			if err != nil || parsed.String() != m.Value || id != "" {
				return "", nil, response.ErrInvalidRequest.WithMessage("require one canonical job UUID")
			}
			id = m.Value
			continue
		}
		if _, ok := filters[m.Name]; ok {
			return "", nil, response.ErrInvalidRequest.WithMessage("duplicate recording label")
		}
		filters[m.Name] = m.Value
	}
	if id == "" {
		return "", nil, response.ErrInvalidRequest.WithMessage("missing recording job UUID")
	}
	return id, filters, nil
}

func (h *APIHandler) recordingLabels(c *httpserver.Context) error {
	q := c.Request().URL.Query()
	start, e1 := strconv.ParseInt(q.Get("start"), 10, 64)
	end, e2 := strconv.ParseInt(q.Get("end"), 10, 64)
	if e1 != nil || e2 != nil {
		return response.ErrInvalidRequest.WithMessage("require a range in Unix milliseconds")
	}
	id, filters, err := parseRecordingSelector(profiling.ProfileTypeCpuSample, q.Get("query"))
	if err != nil {
		return err
	}
	ctx, user := jobRequestContext(c.Request().Context())
	values, err := h.profiling.RecordingLabels(ctx, user, id, profilequery.OnCPUSelection{TimeBasis: "unix_ms", Start: start, End: end, Labels: filters}, q.Get("label"))
	if err != nil {
		return serverAPIError(err)
	}
	c.JSON(http.StatusOK, values)
	return nil
}

// SelectRecordingStacktraces handles the built-in Grafana Pyroscope profile query.
func (h *APIHandler) SelectRecordingStacktraces(
	ctx context.Context,
	request serverapi.SelectRecordingStacktracesRequestObject,
) (serverapi.SelectRecordingStacktracesResponseObject, error) {
	var req querierv1.SelectMergeStacktracesRequest
	if err := readProtobufRequest(request.Body, &req); err != nil {
		return nil, err
	}
	id, filters, err := parseRecordingSelector(req.ProfileTypeID, req.LabelSelector)
	if err != nil {
		return nil, err
	}
	ctx, principal := jobRequestContext(ctx)
	graph, err := h.profiling.RecordingFlameGraph(ctx, principal, id, profilequery.OnCPUSelection{
		TimeBasis: "unix_ms", Start: req.Start, End: req.End, MaxNodes: req.GetMaxNodes(), Labels: filters,
	})
	if err != nil {
		return nil, serverAPIError(err)
	}
	data, err := proto.Marshal(graph)
	if err != nil {
		return nil, fmt.Errorf("encode recording flame graph: %w", err)
	}
	return serverapi.SelectRecordingStacktraces200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}

// SelectRecordingSeries supplies the time series used to select a shorter interval.
func (h *APIHandler) SelectRecordingSeries(
	ctx context.Context,
	request serverapi.SelectRecordingSeriesRequestObject,
) (serverapi.SelectRecordingSeriesResponseObject, error) {
	var req querierv1.SelectSeriesRequest
	if err := readProtobufRequest(request.Body, &req); err != nil {
		return nil, err
	}
	id, filters, err := parseRecordingSelector(req.ProfileTypeID, req.LabelSelector)
	if err != nil {
		return nil, err
	}
	if len(req.GroupBy) != 0 || req.GetAggregation() != typesv1.TimeSeriesAggregationType_TIME_SERIES_AGGREGATION_TYPE_SUM {
		return nil, response.ErrInvalidRequest.WithMessage("only ungrouped recorded CPU sums are supported")
	}
	ctx, principal := jobRequestContext(ctx)
	series, err := h.profiling.RecordingSeries(ctx, principal, id, profilequery.OnCPUSelection{
		TimeBasis: "unix_ms", Start: req.Start, End: req.End, Labels: filters,
	}, req.Step)
	if err != nil {
		return nil, serverAPIError(err)
	}
	data, err := proto.Marshal(series)
	if err != nil {
		return nil, fmt.Errorf("encode recording series: %w", err)
	}
	return serverapi.SelectRecordingSeries200ApplicationProtoResponse{
		ProtobufResponseApplicationProtoResponse: protobufResponse(data),
	}, nil
}
