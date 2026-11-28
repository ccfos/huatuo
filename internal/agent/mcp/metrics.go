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
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/prometheus/common/model"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	"github.com/ccfos/huatuo/internal/log"
)

type metricQueryLimits struct {
	MaxSeries           int
	MaxPoints           int
	MaxStatisticQueries int
}

type metricWindowStatistics struct {
	Window      TimeRange
	SampleCount *int64
	Minimum     *float64
	Maximum     *float64
	Mean        *float64
	StdDev      *float64
}

type metricSeriesStatistics struct {
	Region     string
	Name       string
	Labels     map[string]string
	FullWindow metricWindowStatistics
	Segments   []metricWindowStatistics
}

func resolveMetricQueryLimits(request *QueryMetricsRequest) (metricQueryLimits, error) {
	if request.MaxSeries <= 0 {
		return metricQueryLimits{}, invalid("max_series must be positive")
	}
	return metricQueryLimits{
		MaxSeries:           request.MaxSeries,
		MaxPoints:           DefaultMaxPoints,
		MaxStatisticQueries: DefaultMaxStatisticQueries,
	}, nil
}

func (s *Queries) QueryMetrics(ctx context.Context, input *QueryMetricsRequest) (_ QueryMetricsResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return QueryMetricsResponse{}, invalid("request is required")
	}
	request := *input
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return QueryMetricsResponse{}, err
	}
	defer done()
	request, err = s.prepareMetricsRequest(&request)
	if err != nil {
		return QueryMetricsResponse{}, err
	}
	limits, err := resolveMetricQueryLimits(&request)
	if err != nil {
		return QueryMetricsResponse{}, err
	}
	route, err := s.storage.Resolve(StorageKindPrometheus, request.Regions[0])
	if err != nil {
		return QueryMetricsResponse{}, err
	}
	backend := s.promBackends[route.Prometheus]
	response := QueryMetricsResponse{
		Definitions: []MetricDefinition{},
		Series:      []MetricSeries{},
		Statistics:  []MetricStatistic{},
		Changes:     []MetricChange{},
		Comparisons: []MetricComparison{},
	}
	var issues []QueryIssue
	allNames := len(request.Names) == 0
	discoveryQueries := 0
	discoveryPoints := 0
	if request.Mode == QueryModeTimeSeries {
		series, statuses, err := s.fetchMetricTimeSeries(ctx, backend, &request, limits, 0)
		if err != nil {
			return QueryMetricsResponse{}, err
		}
		response.Series = series
		issues = append(issues, statuses...)
	} else {
		if len(request.Names) == 0 {
			names, statuses, err := s.discoverMetricNames(ctx, backend, &request)
			if err != nil {
				return QueryMetricsResponse{}, err
			}
			request.Names = names
			discoveryQueries++
			discoveryPoints += len(names)
			issues = append(issues, statuses...)
			// Empty discovery is a completed empty read, never an unscoped selector.
			if len(names) == 0 && request.Mode != QueryModeComparison {
				response.Meta = responseMeta(issues)
				return response, s.checkOutput(ctx, response)
			}
		}
		if request.Mode == QueryModeChanges {
			changes, series, statuses, err := s.queryMetricChanges(ctx, backend, &request, metricQueryLimits{
				MaxSeries:           limits.MaxSeries,
				MaxPoints:           limits.MaxPoints - discoveryPoints,
				MaxStatisticQueries: limits.MaxStatisticQueries - discoveryQueries,
			})
			if err != nil {
				return QueryMetricsResponse{}, err
			}
			response.Changes, response.Series = changes, series
			issues = append(issues, statuses...)
		} else {
			functions := []string{"min", "max", "count", "avg", "stddev"}
			used := discoveryQueries
			usedPoints := discoveryPoints
			target, statuses, err := s.fetchMetricStatistics(ctx, backend, &request, functions, "/statistics", limits, &used, &usedPoints)
			if err != nil {
				return QueryMetricsResponse{}, err
			}
			issues = append(issues, statuses...)
			response.Statistics = statisticsResponse(&request, target, functions)
			if request.Mode == QueryModeComparison {
				for i := range request.Baselines {
					baseline := &request.Baselines[i]
					for windowIndex, window := range baseline.Windows {
						requestPath := fmt.Sprintf("/baselines/%d/windows/%d", i, windowIndex)
						if used >= limits.MaxStatisticQueries || usedPoints >= limits.MaxPoints {
							issue := newQueryIssue("/comparisons", QueryReasonBudgetExceeded)
							issue.RequestPath = requestPath
							issues = append(issues, issue)
							continue
						}
						side := request
						side.Window = window
						side.Filters = baseline.Filters
						side.Baselines = nil
						if allNames {
							side.Names = nil
							names, statuses, err := s.discoverMetricNames(ctx, backend, &side)
							used++
							usedPoints += len(names)
							for j := range statuses {
								statuses[j].Path, statuses[j].RequestPath = "/comparisons", requestPath
							}
							issues = append(issues, statuses...)
							if err != nil {
								if ctx.Err() != nil {
									return QueryMetricsResponse{}, ctx.Err()
								}
								issue := queryIssueForError("/comparisons", err)
								issue.RequestPath = requestPath
								issues = append(issues, issue)
								continue
							}
							side.Names = names
						}
						stats, statuses, err := s.fetchMetricStatistics(ctx, backend, &side, functions, "/comparisons", limits, &used, &usedPoints)
						for j := range statuses {
							statuses[j].RequestPath = requestPath
						}
						issues = append(issues, statuses...)
						if err != nil {
							if ctx.Err() != nil {
								return QueryMetricsResponse{}, ctx.Err()
							}
							issue := queryIssueForError("/comparisons", err)
							issue.RequestPath = requestPath
							issues = append(issues, issue)
							continue
						}
						baselineValues := statisticsResponse(&side, stats, functions)
						response.Statistics = append(response.Statistics, baselineValues...)
						comparisons := compareMetricStatistics(&request, baseline, window, statisticsResponse(&request, target, functions), baselineValues)
						response.Comparisons = append(response.Comparisons, comparisons...)
					}
				}
			}
		}
	}
	// Enforce the distinct identity budget across statistics, comparison sides,
	// and time series instead of resetting it for each window.
	identities := map[string]bool{}
	definitions := map[string]bool{}
	for i := range response.Series {
		series := &response.Series[i]
		identities[series.ID] = true
		definitions[series.MetricID] = true
	}
	for i := range response.Statistics {
		stat := &response.Statistics[i]
		identities[metricIdentity(request.Regions[0], stat.MetricID, stat.Labels)] = true
		definitions[stat.MetricID] = true
	}
	for i := range response.Changes {
		identities[response.Changes[i].SeriesID] = true
		definitions[response.Changes[i].MetricID] = true
	}
	if len(identities) > limits.MaxSeries {
		return QueryMetricsResponse{}, fmt.Errorf("%w: result exceeds max_series=%d across query windows; narrow names or labels", ErrEvaluationLimitExceeded, limits.MaxSeries)
	}
	names := make([]string, 0, len(definitions))
	for name := range definitions {
		names = append(names, name)
	}
	slices.Sort(names)
	knownDefinitions := map[string]bool{}
	definitionsByName := map[string]MetricDefinition{}
	for index, name := range names {
		definition := MetricDefinition{
			ID:   name,
			Name: name,
			Type: "unknown",
		}
		issue := newQueryIssue(fmt.Sprintf("/definitions/%d", index), QueryReasonDefinitionUnavailable)
		if index < DefaultMaxStatisticQueries {
			metadata, err := backend.Metadata(ctx, request.Regions[0], name)
			err = normalizePrometheusError(ctx, "metadata", request.Regions[0], err)
			if err != nil {
				if ctx.Err() != nil {
					return QueryMetricsResponse{}, ctx.Err()
				}
				_, issue.Retryable = classifyQueryError(err)
			} else if len(metadata.Definitions) > 0 && len(metadata.Warnings) == 0 && len(metadata.Infos) == 0 {
				first := metadata.Definitions[0]
				compatible := true
				for _, other := range metadata.Definitions[1:] {
					if other != first {
						compatible = false
					}
				}
				if compatible && first.Type != "" {
					definition.Type, definition.Help, definition.Unit = string(first.Type), first.Help, first.Unit
					knownDefinitions[name] = true
					issue.Reason = QueryReasonUnknown
				}
			}
		} else {
			issue = newQueryIssue(issue.Path, QueryReasonBudgetExceeded)
		}
		definitionsByName[name] = definition
		response.Definitions = append(response.Definitions, definition)
		if issue.Reason != QueryReasonUnknown {
			issues = append(issues, issue)
		}
	}
	for i := range response.Series {
		definition := definitionsByName[response.Series[i].MetricID]
		response.Series[i].Help, response.Series[i].Unit = definition.Help, definition.Unit
	}
	for i := range response.Statistics {
		stat := &response.Statistics[i]
		stat.Unit = definitionsByName[stat.MetricID].Unit
		if stat.Value == nil && stat.Reason == QueryReasonStatisticsInvalid {
			issues = append(issues, newQueryIssue(fmt.Sprintf("/statistics/%d", i), QueryReasonStatisticsInvalid))
		}
	}
	for i := range response.Comparisons {
		comparison := &response.Comparisons[i]
		comparison.Target.Unit = definitionsByName[comparison.Target.MetricID].Unit
		comparison.Baseline.Unit = definitionsByName[comparison.Baseline.MetricID].Unit
		if comparison.Comparable && (!knownDefinitions[comparison.Target.MetricID] || !knownDefinitions[comparison.Baseline.MetricID]) {
			comparison.Comparable = false
			comparison.Reason = QueryReasonComparisonIncompatible
			comparison.Delta, comparison.ChangeRatio = nil, nil
		}
	}
	response.Meta = responseMeta(issues)
	if err := s.checkOutput(ctx, response); err != nil {
		return QueryMetricsResponse{}, err
	}
	return response, nil
}

func (s *Queries) discoverMetricNames(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest) ([]string, []QueryIssue, error) {
	expression, at, err := statisticsExpression("", request.Filters, "last", request.Window)
	if err != nil {
		return nil, nil, err
	}
	result, err := backend.Query(ctx, mcpstorage.PrometheusQueryRequest{
		Region:     request.Regions[0],
		Expression: "count by (__name__) (" + expression + ")",
		Time:       at,
		MaxSeries:  DefaultMaxStatisticQueries,
	})
	err = normalizePrometheusError(ctx, "discover metric names", request.Regions[0], err)
	if err != nil {
		return nil, nil, err
	}
	names := []string{}
	for _, sample := range result.Value.(model.Vector) {
		name := string(sample.Metric[model.MetricNameLabel])
		if !metricNamePattern.MatchString(name) {
			return nil, nil, fmt.Errorf("Prometheus discovery omitted an exact metric name")
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names), prometheusIssues(&result, "/definitions"), nil
}

func prometheusIssues(response *mcpstorage.PrometheusQueryResponse, path string) []QueryIssue {
	if len(response.Warnings) == 0 && len(response.Infos) == 0 {
		return nil
	}
	issue := newQueryIssue(path, QueryReasonStatisticsInvalid)
	// Annotations can identify omitted or altered values. Retain diagnostics
	// internally without exposing backend addresses or raw error text.
	log.WithField("warnings", response.Warnings).WithField("infos", response.Infos).Warn("metric backend returned query annotations")
	return []QueryIssue{issue}
}

func (s *Queries) fetchMetricTimeSeries(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest, limits metricQueryLimits, offset int) (_ []MetricSeries, _ []QueryIssue, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	names := request.Names
	if len(names) == 0 {
		names = []string{""}
	}
	start, end, err := millisecondWindow(request.Window)
	if err != nil {
		return nil, nil, err
	}
	series := []MetricSeries{}
	var issues []QueryIssue
	points := 0
	completed := 0
	var firstErr error
	for _, name := range names {
		expression, err := labelSelector(name, request.Filters)
		if err != nil {
			return nil, nil, err
		}
		result, err := backend.QueryRange(ctx, &mcpstorage.PrometheusRangeQueryRequest{
			Region:     request.Regions[0],
			Expression: expression,
			Start:      start,
			End:        end,
			Step:       time.Duration(request.StepSeconds) * time.Second,
			MaxSeries:  limits.MaxSeries,
			MaxPoints:  limits.MaxPoints - points,
		})
		err = normalizePrometheusError(ctx, "query metric series", request.Regions[0], err)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if firstErr == nil {
				firstErr = err
			}
			issue := queryIssueForError("/series", err)
			issue.MetricID = name
			issues = append(issues, issue)
			continue
		}
		completed++
		issues = append(issues, prometheusIssues(&result, "/series")...)
		for _, stream := range result.Value.(model.Matrix) {
			labels := seriesLabels(stream.Metric)
			if labels["region"] != request.Regions[0] {
				return nil, nil, fmt.Errorf("Prometheus result region does not match query region")
			}
			metricName := string(stream.Metric[model.MetricNameLabel])
			if metricName == "" {
				return nil, nil, fmt.Errorf("Prometheus selector result omitted metric name")
			}
			item := MetricSeries{
				ID:          metricIdentity(request.Regions[0], metricName, labels),
				MetricID:    metricName,
				SampleType:  "float",
				Labels:      labels,
				Objects:     []ObjectAssociation{},
				Window:      request.Window,
				StepSeconds: request.StepSeconds,
				Points:      []MetricPoint{},
			}
			for _, sample := range stream.Values {
				value := float64(sample.Value)
				point := MetricPoint{Time: sample.Timestamp.Time()}
				if finite(value) {
					point.Value = &value
				} else {
					point.MissingReason = QueryReasonStatisticsInvalid
					issues = append(issues, newQueryIssue(fmt.Sprintf("/series/%d", offset+len(series)), QueryReasonStatisticsInvalid))
				}
				// Independent timestamp queries cannot prove atomic sample/value pairing.
				item.Points = append(item.Points, point)
			}
			if len(stream.Histograms) > 0 {
				item.SampleType = "histogram"
				for _, sample := range stream.Histograms {
					item.Points = append(item.Points, MetricPoint{
						Time:          sample.Timestamp.Time(),
						MissingReason: QueryReasonSampleTypeUnsupported,
					})
				}
				issues = append(issues, newQueryIssue(fmt.Sprintf("/series/%d", offset+len(series)), QueryReasonSampleTypeUnsupported))
			}
			slices.SortFunc(item.Points, func(a, b MetricPoint) int { return a.Time.Compare(b.Time) })
			points += len(item.Points)
			series = append(series, item)
		}
	}
	if completed == 0 && firstErr != nil {
		return nil, nil, firstErr
	}
	if len(series) > 0 {
		issues = append(issues, newQueryIssue("/series", QueryReasonSampleTimestampUnavailable))
	}
	if len(series) > limits.MaxSeries {
		return nil, nil, fmt.Errorf("%w: result exceeds max_series=%d; narrow metric names or labels", ErrEvaluationLimitExceeded, limits.MaxSeries)
	}
	return series, issues, ctx.Err()
}

func (s *Queries) fetchMetricStatistics(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest, functions []string, path string, limits metricQueryLimits, used, usedPoints *int) (_ []metricSeriesStatistics, _ []QueryIssue, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	var statistics []metricSeriesStatistics
	indexes := map[string]int{}
	var issues []QueryIssue
	completed := 0
	var firstErr error
	for _, name := range request.Names {
		for _, function := range functions {
			if *used >= limits.MaxStatisticQueries || *usedPoints >= limits.MaxPoints {
				issues = append(issues, newQueryIssue(path, QueryReasonBudgetExceeded))
				if completed == 0 && firstErr != nil {
					return nil, nil, firstErr
				}
				return statistics, issues, nil
			}
			expression, at, err := statisticsExpression(name, request.Filters, function, request.Window)
			if err != nil {
				return nil, nil, err
			}
			*used++
			result, err := backend.Query(ctx, mcpstorage.PrometheusQueryRequest{
				Region:     request.Regions[0],
				Expression: expression,
				Time:       at,
				// Screening cannot discard unchanged series before evaluating amplitude.
				MaxSeries: limits.MaxPoints - *usedPoints,
			})
			err = normalizePrometheusError(ctx, "query metric statistics", request.Regions[0], err)
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				if firstErr == nil {
					firstErr = err
				}
				issue := queryIssueForError(path, err)
				issue.MetricID, issue.Function = name, function
				issues = append(issues, issue)
				continue
			}
			completed++
			statuses := prometheusIssues(&result, path)
			for i := range statuses {
				statuses[i].Function = function
				statuses[i].MetricID = name
			}
			issues = append(issues, statuses...)
			*usedPoints += len(result.Value.(model.Vector))
			for _, sample := range result.Value.(model.Vector) {
				if len(result.Warnings) > 0 || len(result.Infos) > 0 {
					continue
				}
				values := seriesLabels(sample.Metric)
				if values["region"] != request.Regions[0] {
					return nil, nil, fmt.Errorf("Prometheus statistics region does not match query region")
				}
				key := metricIdentity(request.Regions[0], name, values)
				index, found := indexes[key]
				if !found {
					if len(statistics) >= limits.MaxPoints {
						return nil, nil, fmt.Errorf("%w: statistic identities exceed evaluation budget", ErrEvaluationLimitExceeded)
					}
					index = len(statistics)
					indexes[key] = index
					statistics = append(statistics, metricSeriesStatistics{
						Region:     request.Regions[0],
						Name:       name,
						Labels:     values,
						FullWindow: metricWindowStatistics{Window: request.Window},
					})
				}
				value := float64(sample.Value)
				if sample.Histogram != nil || !finite(value) || function == "stddev" && value < 0 {
					reason := QueryReasonStatisticsInvalid
					if sample.Histogram != nil {
						reason = QueryReasonSampleTypeUnsupported
					}
					status := newQueryIssue(path, reason)
					status.SeriesID = key
					status.Function = function
					issues = append(issues, status)
					continue
				}
				stats := &statistics[index].FullWindow
				switch function {
				case "min":
					stats.Minimum = &value
				case "max":
					stats.Maximum = &value
				case "avg":
					stats.Mean = &value
				case "stddev":
					stats.StdDev = &value
				case "count":
					if value >= 0 && value < math.MaxInt64 && value == math.Trunc(value) {
						count := int64(value)
						stats.SampleCount = &count
					}
				}
			}
		}
	}
	if completed == 0 && firstErr != nil {
		return nil, nil, firstErr
	}
	return statistics, issues, nil
}

func statisticsResponse(request *QueryMetricsRequest, statistics []metricSeriesStatistics, functions []string) []MetricStatistic {
	result := []MetricStatistic{}
	for i := range statistics {
		item := &statistics[i]
		for _, function := range functions {
			var value *float64
			switch function {
			case "min":
				value = item.FullWindow.Minimum
			case "max":
				value = item.FullWindow.Maximum
			case "avg":
				value = item.FullWindow.Mean
			case "stddev":
				value = item.FullWindow.StdDev
			case "count":
				if item.FullWindow.SampleCount != nil {
					count := float64(*item.FullWindow.SampleCount)
					value = &count
				}
			}
			reason := QueryReason("")
			if value == nil {
				reason = QueryReasonStatisticsInvalid
			}
			result = append(result, MetricStatistic{
				MetricID: item.Name,
				Objects:  []ObjectAssociation{},
				Labels:   item.Labels,
				Window:   request.Window,
				Function: function,
				Value:    value,
				Reason:   reason,
			})
		}
	}
	return result
}

// Keep errors from partial storage responses distinguishable from cancellation.
func fatalMetricError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
