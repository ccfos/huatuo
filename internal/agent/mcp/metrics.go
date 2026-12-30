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
	// Replay discovery and inherited baseline filters against the selected window.
	replay := *input
	replay.Regions, replay.Names = request.Regions, request.Names
	replay.StepSeconds, replay.MaxSeries = request.StepSeconds, request.MaxSeries
	backend := s.promBackends[route.Prometheus]
	response := QueryMetricsResponse{
		Window:      request.Window,
		StepSeconds: request.StepSeconds,
		Definitions: []MetricDefinition{},
		Series:      []MetricSeries{},
	}
	var issues []QueryIssue
	allNames := len(request.Names) == 0
	discoveryQueries := 0
	discoveryPoints := 0
	if request.Mode == QueryModeTimeSeries {
		series, statuses, err := s.fetchMetricTimeSeries(ctx, backend, &request, limits, 0, "")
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
				return s.finalizeMetricsResponse(ctx, &response, &replay, issues)
			}
		}
		if request.Mode == QueryModeChanges {
			series, statuses, err := s.queryMetricChanges(ctx, backend, &request, metricQueryLimits{
				MaxSeries:           limits.MaxSeries,
				MaxPoints:           limits.MaxPoints - discoveryPoints,
				MaxStatisticQueries: limits.MaxStatisticQueries - discoveryQueries,
			})
			if err != nil {
				return QueryMetricsResponse{}, err
			}
			response.Series = series
			issues = append(issues, statuses...)
		} else {
			used := discoveryQueries
			usedPoints := discoveryPoints
			primary, statuses, err := s.fetchMetricStatistics(ctx, backend, &request, metricStatisticFunctions[:], "/series", limits, &used, &usedPoints, "")
			if err != nil {
				return QueryMetricsResponse{}, err
			}
			response.Series = metricSeriesWithStatistics(primary)
			issues = append(issues, statisticIssues(statuses, response.Series, "", func(seriesIndex, statisticIndex int) string {
				return fmt.Sprintf("/series/%d/statistics/%d", seriesIndex, statisticIndex)
			})...)
			if request.Mode == QueryModeComparison {
				primaryCount := len(response.Series)
				// All queried identities consume the budget, even if no unique pair uses them.
				seriesEmitted := make(map[string]bool, primaryCount)
				for i := range response.Series {
					seriesEmitted[response.Series[i].ID] = true
				}
				for i := range request.Baselines {
					baseline := &request.Baselines[i]
					for windowIndex, window := range baseline.Windows {
						requestPath := fmt.Sprintf("/baselines/%d/windows/%d", i, windowIndex)
						if used >= limits.MaxStatisticQueries || usedPoints >= limits.MaxPoints {
							issue := newQueryIssue("/series", QueryReasonBudgetExceeded)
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
								statuses[j].Path, statuses[j].RequestPath = "/series", requestPath
							}
							issues = append(issues, statuses...)
							if err != nil {
								if ctx.Err() != nil {
									return QueryMetricsResponse{}, ctx.Err()
								}
								issue := queryIssueForError("/series", err)
								issue.RequestPath = requestPath
								issues = append(issues, issue)
								continue
							}
							side.Names = names
						}
						stats, statuses, err := s.fetchMetricStatistics(ctx, backend, &side, metricStatisticFunctions[:], "/series", limits, &used, &usedPoints, "")
						if err != nil {
							if ctx.Err() != nil {
								return QueryMetricsResponse{}, ctx.Err()
							}
							issues = append(issues, statuses...)
							issue := queryIssueForError("/series", err)
							issue.RequestPath = requestPath
							issues = append(issues, issue)
							continue
						}
						baselineSeries := metricSeriesWithStatistics(stats)
						locations, comparisonIssues := compareMetricStatistics(&request, baseline, windowIndex, requestPath, response.Series[:primaryCount], baselineSeries)
						issues = append(issues, comparisonIssues...)
						issues = append(issues, statisticIssues(statuses, baselineSeries, requestPath, func(seriesIndex, statisticIndex int) string {
							location, found := locations[seriesIndex]
							if !found {
								return ""
							}
							return fmt.Sprintf("/series/%d/comparisons/%d/statistic_changes/%d",
								location.seriesIndex, location.comparisonIndex, statisticIndex)
						})...)
						for j := range baselineSeries {
							series := &baselineSeries[j]
							emitted := seriesEmitted[series.ID]
							if _, referenced := locations[j]; referenced && !emitted {
								response.Series = append(response.Series, MetricSeries{
									ID:     series.ID,
									Name:   series.Name,
									Labels: series.Labels,
								})
								emitted = true
							}
							seriesEmitted[series.ID] = emitted
						}
						if len(seriesEmitted) > limits.MaxSeries {
							return QueryMetricsResponse{}, fmt.Errorf("%w: result exceeds max_series=%d across query windows; narrow names or labels", ErrEvaluationLimitExceeded, limits.MaxSeries)
						}
					}
				}
			}
		}
	}
	definitions := map[string]bool{}
	seriesIDs := make(map[string]string, len(response.Series))
	for i := range response.Series {
		series := &response.Series[i]
		key := metricSeriesKey(series.Name, series.Labels)
		if series.ID == "" {
			series.ID = metricSeriesID(key)
		}
		seriesIDs[key] = series.ID
		definitions[series.Name] = true
	}
	if len(seriesIDs) > limits.MaxSeries {
		return QueryMetricsResponse{}, fmt.Errorf("%w: result exceeds max_series=%d across query windows; narrow names or labels", ErrEvaluationLimitExceeded, limits.MaxSeries)
	}
	names := make([]string, 0, len(definitions))
	for name := range definitions {
		names = append(names, name)
	}
	slices.Sort(names)
	knownDefinitions := map[string]bool{}
	for index, name := range names {
		definition := MetricDefinition{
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
		response.Definitions = append(response.Definitions, definition)
		if issue.Reason != QueryReasonUnknown {
			issues = append(issues, issue)
		}
	}
	for i := range response.Series {
		series := &response.Series[i]
		if knownDefinitions[series.Name] {
			continue
		}
		for j := range series.Comparisons {
			changes := series.Comparisons[j].StatisticChanges
			for k := range changes {
				if changes[k].ValueChange != nil {
					changes[k].MissingReason = QueryReasonComparisonIncompatible
					changes[k].ValueChange, changes[k].ValueChangeRatio = nil, nil
				}
			}
		}
	}
	for i := range issues {
		issue := &issues[i]
		if len(issue.Labels) == 0 || issue.Reason == QueryReasonComparisonDataMissing || issue.Reason == QueryReasonComparisonAmbiguous {
			continue
		}
		if id, found := seriesIDs[metricSeriesKey(issue.Name, issue.Labels)]; found {
			issue.SeriesID = id
			issue.Name, issue.Labels = "", nil
		}
	}
	return s.finalizeMetricsResponse(ctx, &response, &replay, issues)
}

func (s *Queries) discoverMetricNames(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest) ([]string, []QueryIssue, error) {
	expression, at, err := statisticsExpression("", request.Filters, "last", request.Window, request.labelMatchers...)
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

func (s *Queries) fetchMetricTimeSeries(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest, limits metricQueryLimits, offset int, expectedSeriesKey string) (_ []MetricSeries, _ []QueryIssue, returnedErr error) {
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
		expression, err := labelSelector(name, request.Filters, request.labelMatchers...)
		if err != nil {
			return nil, nil, err
		}
		isRate := false
		if request.rateScrapeSeconds > 0 && name != "" {
			metadata, err := backend.Metadata(ctx, request.Regions[0], name)
			isRate = err == nil && supportsMetricRate(&metadata)
			if isRate {
				scrape := int64(request.rateScrapeSeconds)
				lookback := max(int64(request.StepSeconds)+scrape, 4*scrape)
				expression = fmt.Sprintf("rate(%s[%ds])", expression, lookback)
			}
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
			issue.Name = name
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
			if isRate && metricName == "" {
				metricName = name
			}
			if metricName == "" {
				return nil, nil, fmt.Errorf("Prometheus selector result omitted metric name")
			}
			// An exact label selector can also match a series with additional labels.
			if expectedSeriesKey != "" && expectedSeriesKey != metricSeriesKey(metricName, labels) {
				continue
			}
			item := MetricSeries{
				Name:   metricName,
				Labels: labels,
				Points: []MetricPoint{},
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

func supportsMetricRate(metadata *mcpstorage.PrometheusMetadataResponse) bool {
	if len(metadata.Definitions) == 0 || len(metadata.Warnings) != 0 || len(metadata.Infos) != 0 {
		return false
	}
	for _, definition := range metadata.Definitions {
		if string(definition.Type) != "counter" {
			return false
		}
	}
	return true
}

func (s *Queries) fetchMetricStatistics(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest, functions []string, path string, limits metricQueryLimits, used, usedPoints *int, expectedSeriesKey string) (_ []metricSeriesStatistics, _ []QueryIssue, returnedErr error) {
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
			expression, at, err := statisticsExpression(name, request.Filters, function, request.Window, request.labelMatchers...)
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
				issue.Name, issue.Function = name, function
				issues = append(issues, issue)
				continue
			}
			completed++
			statuses := prometheusIssues(&result, path)
			for i := range statuses {
				statuses[i].Function = function
				statuses[i].Name = name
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
				key := metricSeriesKey(name, values)
				// Equality matchers also return series with additional labels.
				if expectedSeriesKey != "" && key != expectedSeriesKey {
					continue
				}
				index, found := indexes[key]
				if !found {
					if len(statistics) >= limits.MaxPoints {
						return nil, nil, fmt.Errorf("%w: statistic identities exceed evaluation budget", ErrEvaluationLimitExceeded)
					}
					index = len(statistics)
					indexes[key] = index
					statistics = append(statistics, metricSeriesStatistics{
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
					status.Name, status.Labels = name, values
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

var metricStatisticFunctions = [...]string{"min", "max", "count", "avg", "stddev"}

func metricStatistics(window *metricWindowStatistics) []MetricStatistic {
	var count *float64
	if window.SampleCount != nil {
		value := float64(*window.SampleCount)
		count = &value
	}
	values := [...]*float64{window.Minimum, window.Maximum, count, window.Mean, window.StdDev}
	statistics := make([]MetricStatistic, len(metricStatisticFunctions))
	for i, function := range metricStatisticFunctions {
		stat := &statistics[i]
		stat.Function, stat.Value = function, values[i]
		if stat.Value == nil {
			stat.MissingReason = QueryReasonStatisticsInvalid
		}
	}
	return statistics
}

func metricSeriesWithStatistics(statistics []metricSeriesStatistics) []MetricSeries {
	series := make([]MetricSeries, len(statistics))
	for i := range statistics {
		item := &statistics[i]
		series[i] = MetricSeries{
			ID:         metricSeriesID(metricSeriesKey(item.Name, item.Labels)),
			Name:       item.Name,
			Labels:     item.Labels,
			Statistics: metricStatistics(&item.FullWindow),
		}
	}
	return series
}

func statisticIssues(issues []QueryIssue, series []MetricSeries, requestPath string, statisticPath func(int, int) string) []QueryIssue {
	reported := map[[2]int]bool{}
	var indexes map[string]int
	for i := range issues {
		issue := &issues[i]
		issue.RequestPath = requestPath
		if len(issue.Labels) == 0 {
			continue
		}
		if indexes == nil {
			indexes = make(map[string]int, len(series))
			for j := range series {
				indexes[metricSeriesKey(series[j].Name, series[j].Labels)] = j
			}
		}
		seriesIndex, found := indexes[metricSeriesKey(issue.Name, issue.Labels)]
		statisticIndex := slices.Index(metricStatisticFunctions[:], issue.Function)
		if !found || statisticIndex < 0 {
			continue
		}
		reported[[2]int{seriesIndex, statisticIndex}] = true
		if path := statisticPath(seriesIndex, statisticIndex); path != "" {
			issue.Path = path
			issue.Name, issue.Function, issue.Labels = "", "", nil
		}
	}
	for i := range series {
		item := &series[i]
		for j := range item.Statistics {
			stat := &item.Statistics[j]
			if stat.Value != nil || reported[[2]int{i, j}] {
				continue
			}
			path := statisticPath(i, j)
			if path == "" {
				issue := newQueryIssue("/series", stat.MissingReason)
				issue.Name, issue.Labels, issue.Function, issue.RequestPath = item.Name, item.Labels, stat.Function, requestPath
				issues = append(issues, issue)
			} else {
				issue := newQueryIssue(path, stat.MissingReason)
				issue.RequestPath = requestPath
				issues = append(issues, issue)
			}
		}
	}
	return issues
}

// Keep errors from partial storage responses distinguishable from cancellation.
func fatalMetricError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
