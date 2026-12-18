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

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/prometheus/client_golang/api"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/ccfos/huatuo/internal/storage/driver"
)

// ErrEvaluationLimitExceeded indicates that a metric query exceeded an explicit budget.
var ErrEvaluationLimitExceeded = errors.New("metric query evaluation limit exceeded")

type PrometheusBackend struct {
	regionPattern *regexp.Regexp
	api           prometheusv1.API
}

type PrometheusQueryRequest struct {
	Region     string
	Expression string
	Time       time.Time
	MaxSeries  int
}

type PrometheusRangeQueryRequest struct {
	Region     string
	Expression string
	Start      time.Time
	End        time.Time
	Step       time.Duration
	MaxSeries  int
	MaxPoints  int
}

type PrometheusQueryResponse struct {
	Region   string
	Value    model.Value
	Warnings []string
	Infos    []string
}

// The pinned API client exposes warnings but drops infos; collect the same
// response's infos before handing the unchanged bytes to its normal decoder.
type (
	queryHintsKey   struct{}
	queryHints      struct{ infos, warnings []string }
	annotatedClient struct{ api.Client }
)

func (c *annotatedClient) Do(ctx context.Context, request *http.Request) (*http.Response, []byte, error) {
	response, body, err := c.Client.Do(ctx, request)
	if err != nil {
		return response, body, err
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return response, body, fmt.Errorf("Prometheus HTTP status %d: %w", response.StatusCode, driver.ErrAccessDenied)
	}
	if hints, ok := ctx.Value(queryHintsKey{}).(*queryHints); ok {
		var envelope struct {
			Infos    []string `json:"infos"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			return response, body, fmt.Errorf("decode Prometheus response envelope: %w", err)
		}
		hints.infos = append(hints.infos, envelope.Infos...)
		hints.warnings = append(hints.warnings, envelope.Warnings...)
	}
	return response, body, nil
}

func NewPrometheusBackend(config PrometheusConfig, client *http.Client) (*PrometheusBackend, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("Prometheus HTTP client is required")
	}
	c, err := api.NewClient(api.Config{
		Address: config.Address,
		Client:  client,
	})
	if err != nil {
		return nil, fmt.Errorf("create Prometheus client: %w", err)
	}
	return &PrometheusBackend{
		regionPattern: regexp.MustCompile("^(?:" + config.RegionPattern + ")$"),
		api:           prometheusv1.NewAPI(&annotatedClient{Client: c}),
	}, nil
}

func (b *PrometheusBackend) MatchesRegion(region string) bool {
	return region != "" && b.regionPattern.MatchString(region)
}

func (b *PrometheusBackend) prepareExpression(region, expression string) (string, error) {
	if !b.MatchesRegion(region) {
		return "", fmt.Errorf("Prometheus source does not match the concrete region")
	}
	if expression == "" {
		return "", fmt.Errorf("Prometheus expression is required")
	}
	expr, err := parser.ParseExpr(expression)
	if err != nil {
		return "", fmt.Errorf("parse Prometheus expression: %w", err)
	}
	var scopeErr error
	selectors := 0
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		selector, ok := node.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		selectors++
		for _, matcher := range selector.LabelMatchers {
			if matcher.Name == "region" && !matcher.Matches(region) {
				scopeErr = fmt.Errorf("Prometheus region matcher conflicts with request region")
			}
		}
		matcher, err := labels.NewMatcher(labels.MatchEqual, "region", region)
		if err != nil {
			return err
		}
		selector.LabelMatchers = append(selector.LabelMatchers, matcher)
		return nil
	})
	if scopeErr != nil {
		return "", scopeErr
	}
	if selectors == 0 {
		return "", fmt.Errorf("Prometheus expression must select region-scoped data")
	}
	return expr.String(), nil
}

func prometheusOptions(ctx context.Context) []prometheusv1.Option {
	if deadline, ok := ctx.Deadline(); ok {
		// Older Prometheus servers reject Go's fractional-second duration strings.
		// Whole seconds stay within the remaining deadline; shorter calls rely on ctx.
		remaining := time.Until(deadline).Truncate(time.Second)
		if remaining > 0 {
			return []prometheusv1.Option{prometheusv1.WithTimeout(remaining)}
		}
	}
	return nil
}

func (b *PrometheusBackend) Query(ctx context.Context, request PrometheusQueryRequest) (PrometheusQueryResponse, error) {
	response, err := b.queryInstant(ctx, request)
	if err != nil {
		return PrometheusQueryResponse{}, err
	}
	vector, ok := response.Value.(model.Vector)
	if !ok {
		return PrometheusQueryResponse{}, fmt.Errorf("Prometheus instant query requires a vector result")
	}
	if len(vector) > request.MaxSeries {
		return PrometheusQueryResponse{}, fmt.Errorf("%w: Prometheus series exceed %d; narrow names or labels", ErrEvaluationLimitExceeded, request.MaxSeries)
	}
	return response, nil
}

// QuerySamples reads a range selector at one evaluation time, preserving the sample timestamps.
func (b *PrometheusBackend) QuerySamples(ctx context.Context, request PrometheusQueryRequest, maxPoints int) (PrometheusQueryResponse, error) {
	if maxPoints <= 0 {
		return PrometheusQueryResponse{}, fmt.Errorf("Prometheus sample query requires a positive point limit")
	}
	response, err := b.queryInstant(ctx, request)
	if err != nil {
		return PrometheusQueryResponse{}, err
	}
	if err := validateMatrix(response.Value, request.MaxSeries, maxPoints); err != nil {
		return PrometheusQueryResponse{}, err
	}
	return response, nil
}

func (b *PrometheusBackend) queryInstant(ctx context.Context, request PrometheusQueryRequest) (PrometheusQueryResponse, error) {
	if request.Time.IsZero() || request.MaxSeries <= 0 {
		return PrometheusQueryResponse{}, fmt.Errorf("Prometheus query requires an explicit time and positive series limit")
	}
	expression, err := b.prepareExpression(request.Region, request.Expression)
	if err != nil {
		return PrometheusQueryResponse{}, err
	}
	hints := &queryHints{}
	ctx = context.WithValue(ctx, queryHintsKey{}, hints)
	value, warnings, err := b.api.Query(ctx, expression, request.Time, prometheusOptions(ctx)...)
	if err != nil {
		return PrometheusQueryResponse{}, fmt.Errorf("query Prometheus: %w", err)
	}
	return PrometheusQueryResponse{
		Region:   request.Region,
		Value:    value,
		Warnings: warnings,
		Infos:    hints.infos,
	}, ctx.Err()
}

func (b *PrometheusBackend) QueryRange(ctx context.Context, request *PrometheusRangeQueryRequest) (PrometheusQueryResponse, error) {
	if request.Start.IsZero() || request.End.IsZero() || request.End.Before(request.Start) || request.Step <= 0 || request.MaxSeries <= 0 || request.MaxPoints <= 0 {
		return PrometheusQueryResponse{}, fmt.Errorf("Prometheus range requires explicit ordered times and positive step, series, and point limits")
	}
	if request.End.Sub(request.Start)/request.Step >= time.Duration(request.MaxPoints) {
		return PrometheusQueryResponse{}, fmt.Errorf("%w: Prometheus evaluation grid exceeds %d points; increase step", ErrEvaluationLimitExceeded, request.MaxPoints)
	}
	expression, err := b.prepareExpression(request.Region, request.Expression)
	if err != nil {
		return PrometheusQueryResponse{}, err
	}
	hints := &queryHints{}
	ctx = context.WithValue(ctx, queryHintsKey{}, hints)
	value, warnings, err := b.api.QueryRange(ctx, expression, prometheusv1.Range{
		Start: request.Start,
		End:   request.End,
		Step:  request.Step,
	}, prometheusOptions(ctx)...)
	if err != nil {
		return PrometheusQueryResponse{}, fmt.Errorf("query Prometheus range: %w", err)
	}
	if err := validateMatrix(value, request.MaxSeries, request.MaxPoints); err != nil {
		return PrometheusQueryResponse{}, err
	}
	return PrometheusQueryResponse{
		Region:   request.Region,
		Value:    value,
		Warnings: warnings,
		Infos:    hints.infos,
	}, ctx.Err()
}

func validateMatrix(value model.Value, maxSeries, maxPoints int) error {
	matrix, ok := value.(model.Matrix)
	if !ok {
		return fmt.Errorf("Prometheus query requires a matrix result")
	}
	if len(matrix) > maxSeries {
		return fmt.Errorf("%w: Prometheus series exceed %d; narrow names or labels", ErrEvaluationLimitExceeded, maxSeries)
	}
	points := 0
	for _, series := range matrix {
		count := len(series.Values) + len(series.Histograms)
		if count > maxPoints-points {
			return fmt.Errorf("%w: Prometheus result exceeds %d points; narrow the time range or increase step", ErrEvaluationLimitExceeded, maxPoints)
		}
		points += count
	}
	return nil
}

// PrometheusMetadataResponse describes definitions of an already selected name.
// Metadata has no region labels; selection must precede this lookup.
type PrometheusMetadataResponse struct {
	Definitions []prometheusv1.Metadata
	Warnings    []string
	Infos       []string
}

func (b *PrometheusBackend) Metadata(ctx context.Context, region, name string) (PrometheusMetadataResponse, error) {
	if !b.MatchesRegion(region) || name == "" {
		return PrometheusMetadataResponse{}, fmt.Errorf("Prometheus metadata requires a selected name and matching concrete region")
	}
	hints := &queryHints{}
	ctx = context.WithValue(ctx, queryHintsKey{}, hints)
	definitions, err := b.api.Metadata(ctx, name, "1")
	if err != nil {
		return PrometheusMetadataResponse{}, fmt.Errorf("query Prometheus metadata: %w", err)
	}
	return PrometheusMetadataResponse{
		Definitions: definitions[name],
		Warnings:    hints.warnings,
		Infos:       hints.infos,
	}, ctx.Err()
}
