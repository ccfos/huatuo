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
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
)

// GrafanaMetricsPath is the read-only data source for the metric dashboards.
const GrafanaMetricsPath = "/v1/grafana/metrics"

const grafanaInsufficientSamples = " · Insufficient raw samples to locate the change"

type grafanaMetricsInput struct {
	Request       string         `json:"request"`
	View          string         `json:"view"`
	Mode          QueryMode      `json:"mode"`
	Window        TimeRange      `json:"window"`
	Metric        string         `json:"metric"`
	Series        string         `json:"series"`
	Node          string         `json:"node"`
	Scope         string         `json:"scope"`
	ContainerHost string         `json:"container_hostname"`
	Step          string         `json:"step"`
	Display       string         `json:"display"`
	Scrape        map[string]int `json:"scrape_seconds"`

	stepSeconds int
}

type grafanaMetricOption struct {
	Text  string `json:"text"`
	Value string `json:"value"`
}

type grafanaMetricPoint struct {
	Time   time.Time `json:"time"`
	Series string    `json:"series"`
	Value  *float64  `json:"value"`
}

type grafanaMetricStatistics struct {
	Series string
	Min    *float64
	Max    *float64
	Avg    *float64
}

type grafanaMetricAnnotation struct {
	Time    time.Time `json:"time"`
	TimeEnd time.Time `json:"timeEnd"`
	Text    string    `json:"text"`
}

type grafanaMetricComparisonPoint struct {
	Time       time.Time
	Baseline   *float64
	Current    *float64
	Difference *float64
}

type grafanaMetricsData struct {
	Rows        any                       `json:"rows"`
	Annotations []grafanaMetricAnnotation `json:"annotations,omitempty"`
	Status      QueryStatus               `json:"query_status"`
}

// NewGrafanaMetricsHandler adapts query_metrics links to Grafana's native panels.
func NewGrafanaMetricsHandler(queries *Queries) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input grafanaMetricsInput
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*maxMetricsViewURLBytes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
			http.Error(w, "invalid Grafana metrics request", http.StatusBadRequest)
			return
		}
		data, err := queries.grafanaMetrics(r.Context(), &input)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, ErrInvalidArgument):
				status = http.StatusBadRequest
			case errors.Is(err, ErrOutputLimitExceeded), errors.Is(err, ErrEvaluationLimitExceeded):
				status = http.StatusUnprocessableEntity
			case errors.Is(err, ErrQueryTimeout), errors.Is(err, context.DeadlineExceeded):
				status = http.StatusGatewayTimeout
			}
			reason, _ := classifyQueryError(err)
			message := reason.Message()
			if status == http.StatusBadRequest {
				message = err.Error()
			}
			http.Error(w, message, status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(data)
	})
}

func (s *Queries) grafanaMetrics(ctx context.Context, input *grafanaMetricsInput) (_ grafanaMetricsData, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	data := grafanaMetricsData{Rows: []any{}, Status: newQueryStatus(nil)}
	if input.Request == "" {
		return data, nil
	}
	if len(input.Request) > maxMetricsViewURLBytes {
		return data, invalid("Grafana metric link exceeds the request limit")
	}
	raw, err := base64.RawURLEncoding.DecodeString(input.Request)
	if err != nil {
		return data, invalid("invalid Grafana metric link encoding")
	}
	var request QueryMetricsRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		return data, invalid("invalid Grafana metric link arguments")
	}
	if !input.Window.Start.IsZero() || !input.Window.End.IsZero() {
		// Preserve the original precision when the Grafana URL rounds to milliseconds.
		if input.Window.Start.UnixMilli() != request.Window.Start.UnixMilli() ||
			input.Window.End.UnixMilli() != request.Window.End.UnixMilli() {
			request.Window = input.Window
		}
	}
	input.stepSeconds = request.StepSeconds
	if input.Step != "" {
		step, err := strconv.Atoi(input.Step)
		if err != nil || step <= 0 {
			return data, invalid("step must be a positive number of seconds")
		}
		input.stepSeconds = step
	}
	if input.Mode != "" {
		request.Mode = input.Mode
	}
	request.Baselines = nil
	if request.Mode == QueryModeComparison {
		request.Baselines = []BaselineRequest{{
			ID: "previous_window",
			Windows: []TimeRange{{
				Start: request.Window.Start.Add(-request.Window.End.Sub(request.Window.Start)),
				End:   request.Window.Start,
			}},
		}}
	}
	if request.Mode == QueryModeComparison || request.Mode == QueryModeChanges {
		if input.Series == "__all" {
			input.Series = ""
		} else {
			input.Series, _, _ = strings.Cut(input.Series, ",")
		}
	}
	if request.Mode == QueryModeTimeSeries || request.Mode == QueryModeChanges {
		request.StepSeconds = input.stepSeconds
	} else {
		request.StepSeconds = 0
	}
	if input.View == "annotations" && request.Mode != QueryModeChanges {
		return data, nil
	}
	if err := input.applyLabelFilters(&request); err != nil {
		return data, err
	}
	if input.Metric != "" && input.View != "panels" && input.View != "display" {
		if len(request.Names) != 0 && !slices.Contains(request.Names, input.Metric) {
			return data, invalid("metric is outside the Grafana link")
		}
		request.Names = []string{input.Metric}
	}
	if (input.View == "plot" || input.View == "unit") && input.Display == "Rate" && grafanaRateMode(request.Mode) {
		validated, err := s.prepareMetricsRequest(&request)
		if err != nil {
			return data, err
		}
		scrape := input.Scrape[validated.Regions[0]]
		if scrape < 0 || scrape > int(MaxQueryTimeRange/time.Second) {
			return data, invalid("invalid rate scrape interval")
		}
		request.rateScrapeSeconds = scrape
	}
	switch input.View {
	case "region", "nodes", "container_hostnames":
		data.Rows, err = s.grafanaLabelOptions(ctx, &request, input)
	case "steps":
		seconds, err := s.grafanaStepOptions(&request, input)
		if err != nil {
			return data, err
		}
		data.Rows = seconds
	case "display":
		data.Rows, err = s.grafanaDisplayOptions(ctx, &request, input)
	case "unit":
		unit, err := s.grafanaMetricUnit(ctx, &request)
		if err != nil {
			return data, err
		}
		// The tooltip-only field uses a separate scale so it cannot expand the visible range.
		difference := "suffix: Δ"
		switch unit {
		case "percent":
			difference = "suffix: pp"
		case "bytes":
			difference = "suffix: B"
		case "s", "ms":
			difference = "suffix: " + unit
		case "binBps":
			difference = "suffix: B/s"
		case "suffix: /s":
			difference = "suffix: units/s"
		}
		data.Rows = []map[string]string{{"unit": unit, "difference": difference}}
	case "annotations":
		if request.Mode == QueryModeChanges && input.Metric != "" {
			data, err = s.grafanaMetricsQuery(ctx, &request, input)
		}
	case "metrics", "panels", "plot":
		data, err = s.grafanaMetricsQuery(ctx, &request, input)
	default:
		return data, invalid("unknown Grafana metrics view")
	}
	if err != nil {
		return data, err
	}
	return data, s.checkOutput(ctx, &data)
}

func grafanaRateMode(mode QueryMode) bool {
	return mode == QueryModeTimeSeries || mode == QueryModeComparison
}

func (s *Queries) grafanaDisplayOptions(ctx context.Context, request *QueryMetricsRequest, input *grafanaMetricsInput) ([]grafanaMetricOption, error) {
	raw := []grafanaMetricOption{{Text: "Raw", Value: "Raw"}}
	if !grafanaRateMode(request.Mode) || input.Metric == "" {
		return raw, nil
	}
	validated, err := s.prepareMetricsRequest(request)
	if err != nil {
		return nil, err
	}
	region := validated.Regions[0]
	scrape := input.Scrape[region]
	if scrape <= 0 || scrape > int(MaxQueryTimeRange/time.Second) {
		return raw, nil
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	route, err := s.storage.Resolve(StorageKindPrometheus, region)
	if err != nil {
		return nil, err
	}
	backend := s.promBackends[route.Prometheus]
	for name := range strings.SplitSeq(input.Metric, ",") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !metricNamePattern.MatchString(name) || (len(validated.Names) > 0 && !slices.Contains(validated.Names, name)) {
			continue
		}
		metadata, err := backend.Metadata(ctx, region, name)
		if err == nil && supportsMetricRate(&metadata) {
			return []grafanaMetricOption{
				{Text: "Raw · Cumulative", Value: "Raw"},
				{Text: "Rate · per second", Value: "Rate"},
			}, nil
		}
	}
	return raw, ctx.Err()
}

func (s *Queries) grafanaStepOptions(request *QueryMetricsRequest, input *grafanaMetricsInput) ([]grafanaMetricOption, error) {
	validated, err := s.prepareMetricsRequest(request)
	if err != nil {
		return nil, err
	}
	seconds := input.stepSeconds
	if validated.Mode == QueryModeComparison {
		seconds = grafanaComparisonStep(&validated, input)
	}
	if seconds == 0 {
		seconds = DefaultStepSeconds
	}
	step := strconv.Itoa(seconds)
	return []grafanaMetricOption{{Text: step, Value: step}}, nil
}

func (s *Queries) grafanaMetricUnit(ctx context.Context, request *QueryMetricsRequest) (string, error) {
	validated, err := s.prepareMetricsRequest(request)
	if err != nil || len(validated.Names) != 1 {
		return "none", err
	}
	name := validated.Names[0]
	if name == "huatuo_bamai_cpu_util_total" {
		return "percent", nil
	}
	unit := "none"
	switch {
	case strings.HasSuffix(name, "_percent"):
		unit = "percent"
	case strings.HasSuffix(name, "_bytes"):
		unit = "bytes"
	}
	if unit != "none" && validated.rateScrapeSeconds == 0 {
		return unit, nil
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return "none", err
	}
	defer done()
	route, err := s.storage.Resolve(StorageKindPrometheus, validated.Regions[0])
	if err != nil {
		return "none", err
	}
	metadata, err := s.promBackends[route.Prometheus].Metadata(ctx, validated.Regions[0], name)
	if err != nil || len(metadata.Definitions) == 0 {
		return unit, ctx.Err()
	}
	first := metadata.Definitions[0]
	for _, definition := range metadata.Definitions[1:] {
		if definition != first {
			return unit, nil
		}
	}
	if validated.rateScrapeSeconds > 0 && supportsMetricRate(&metadata) {
		if unit == "bytes" || first.Unit == "bytes" || strings.HasSuffix(name, "_bytes_total") {
			return "binBps", nil
		}
		return "suffix: /s", nil
	}
	switch first.Unit {
	case "percent", "bytes":
		return first.Unit, nil
	case "seconds":
		return "s", nil
	case "milliseconds":
		return "ms", nil
	}
	if strings.HasSuffix(name, "_bytes_total") && string(first.Type) == "counter" {
		return "bytes", nil
	}
	if strings.HasSuffix(name, "_seconds") {
		return "s", nil
	}
	return unit, nil
}

func (s *Queries) grafanaMetricsQuery(ctx context.Context, request *QueryMetricsRequest, input *grafanaMetricsInput) (grafanaMetricsData, error) {
	data := grafanaMetricsData{Rows: []any{}, Status: newQueryStatus(nil)}
	mode := request.Mode
	if (input.View == "metrics" || input.View == "panels") && len(request.Names) != 0 {
		validated, err := s.prepareMetricsRequest(request)
		if err != nil {
			return data, err
		}
		options := make([]grafanaMetricOption, 0, len(validated.Names))
		for _, name := range validated.Names {
			options = append(options, grafanaMetricOption{Value: name, Text: name})
		}
		data.Rows = grafanaPanelOptions(options, input)
		return data, nil
	}
	if input.View == "plot" && mode == QueryModeComparison {
		return s.grafanaComparison(ctx, request, input)
	}
	if input.View == "plot" && mode == QueryModeSummary {
		return s.grafanaSummary(ctx, request, input)
	}
	if input.View != "plot" && input.View != "annotations" && mode != QueryModeTimeSeries {
		// Selection only needs identities in the main window, not statistics or baseline queries.
		request.Mode, request.Baselines = QueryModeTimeSeries, nil
		request.StepSeconds = input.stepSeconds
	}
	response, err := s.QueryMetrics(ctx, request)
	if err != nil {
		return data, err
	}
	data.Status = response.QueryStatus
	switch input.View {
	case "metrics", "panels":
		options := make([]grafanaMetricOption, 0, len(response.Definitions))
		for _, definition := range response.Definitions {
			options = append(options, grafanaMetricOption{Value: definition.Name, Text: definition.Name})
		}
		data.Rows = grafanaPanelOptions(options, input)
	case "plot", "annotations":
		rows, annotations := grafanaMetricRows(&response, mode, input.Series)
		if mode == QueryModeChanges && len(annotations) == 0 {
			annotations = s.grafanaChangesWithinCoverage(ctx, request, &response, input.Series)
			if len(annotations) > 0 {
				points := rows.([]grafanaMetricPoint)
				for i := range points {
					points[i].Series = strings.TrimSuffix(points[i].Series, grafanaInsufficientSamples)
				}
				rows = points
			}
		}
		data.Annotations = annotations
		if input.View == "plot" {
			data.Rows = rows
			if mode == QueryModeChanges && len(annotations) > 0 {
				points := append(rows.([]grafanaMetricPoint), grafanaChangeRegionPoints(response.Window, annotations)...)
				slices.SortStableFunc(points, func(left, right grafanaMetricPoint) int {
					return left.Time.Compare(right.Time)
				})
				data.Rows = points
			}
		}
	}
	return data, nil
}

func (s *Queries) grafanaChangesWithinCoverage(ctx context.Context, request *QueryMetricsRequest, response *QueryMetricsResponse, selection string) []grafanaMetricAnnotation {
	for i := range response.Series {
		series := &response.Series[i]
		if (selection == "" && i != 0) || (selection != "" && grafanaSeriesScope(series) != selection) {
			continue
		}
		for j := range series.StatisticChanges {
			if series.StatisticChanges[j].Description.MissingReasons["intervals"] != QueryReasonSampleCountInsufficient {
				continue
			}
			window, ok := s.grafanaCoveredWindow(ctx, response.Window, series)
			if !ok {
				return nil
			}
			retry := *request
			retry.Window = window
			retry.Names = []string{series.Name}
			retry.Filters = exactLabels(series.Labels)
			retry.MaxSeries = 1
			covered, err := s.QueryMetrics(ctx, &retry)
			if err != nil {
				return nil
			}
			_, annotations := grafanaMetricRows(&covered, QueryModeChanges, selection)
			for k := range annotations {
				annotations[k].Text += " · Analysis limited to sample-covered time"
			}
			return annotations
		}
	}
	return nil
}

func (s *Queries) grafanaCoveredWindow(ctx context.Context, window TimeRange, series *MetricSeries) (TimeRange, bool) {
	start, end, err := millisecondWindow(window)
	if err != nil {
		return window, false
	}
	selector, err := labelSelector(series.Name, exactLabels(series.Labels))
	if err != nil {
		return window, false
	}
	region := series.Labels["region"]
	route, err := s.storage.Resolve(StorageKindPrometheus, region)
	if err != nil {
		return window, false
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return window, false
	}
	defer done()
	duration := end.Sub(start) + time.Millisecond
	samples, err := s.promBackends[route.Prometheus].QuerySamples(ctx, mcpstorage.PrometheusQueryRequest{
		Region:     region,
		Expression: selector + "[" + strconv.FormatInt(duration.Milliseconds(), 10) + "ms]",
		Time:       end,
		MaxSeries:  1,
	}, DefaultMaxPoints)
	if err != nil || len(samples.Warnings) != 0 || len(samples.Infos) != 0 {
		return window, false
	}
	matrix := samples.Value.(model.Matrix)
	if len(matrix) != 1 || len(matrix[0].Histograms) != 0 ||
		int64(len(matrix[0].Values)/s.changePolicy.SegmentCount) < s.changePolicy.MinSegmentSamples ||
		metricSeriesID(metricSeriesKey(series.Name, seriesLabels(matrix[0].Metric))) != series.ID {
		return window, false
	}
	values := matrix[0].Values
	first, last := values[0].Timestamp.Time(), values[len(values)-1].Timestamp.Time()
	segment := window.End.Sub(window.Start) / time.Duration(s.changePolicy.SegmentCount)
	covered := window
	// Trim only completely uncovered edge segments; the detector still checks for gaps inside.
	if !first.Before(window.Start.Add(segment)) {
		covered.Start = first
	}
	if last.Before(window.End.Add(-segment)) {
		covered.End = last.Add(time.Millisecond)
	}
	return covered, covered != window
}

func grafanaChangeRegionPoints(window TimeRange, annotations []grafanaMetricAnnotation) []grafanaMetricPoint {
	intervals := make([]TimeRange, 0, len(annotations))
	for i := range annotations {
		start, end := annotations[i].Time, annotations[i].TimeEnd
		if start.Before(window.Start) {
			start = window.Start
		}
		if end.After(window.End) {
			end = window.End
		}
		if start.Before(end) {
			intervals = append(intervals, TimeRange{Start: start, End: end})
		}
	}
	if len(intervals) == 0 {
		return nil
	}
	slices.SortFunc(intervals, func(left, right TimeRange) int {
		return left.Start.Compare(right.Start)
	})
	merged := intervals[:1]
	for _, interval := range intervals[1:] {
		last := &merged[len(merged)-1]
		if interval.Start.After(last.End) {
			merged = append(merged, interval)
		} else if interval.End.After(last.End) {
			last.End = interval.End
		}
	}
	// An independent 0–1 scale lets the native area fill span the plot.
	const series = "Change region fill"
	zero, one := 0.0, 1.0
	points := make([]grafanaMetricPoint, 0, 2*len(merged)+1)
	if window.Start.Before(merged[0].Start) {
		points = append(points, grafanaMetricPoint{Time: window.Start, Series: series, Value: &zero})
	}
	for _, interval := range merged {
		points = append(points,
			grafanaMetricPoint{Time: interval.Start, Series: series, Value: &one},
			grafanaMetricPoint{Time: interval.End, Series: series, Value: &zero})
	}
	return points
}

func grafanaPanelOptions(options []grafanaMetricOption, input *grafanaMetricsInput) []grafanaMetricOption {
	if input.View != "panels" {
		return options
	}
	if input.Metric != "" && input.Metric != "__all" {
		names := strings.Split(input.Metric, ",")
		options = slices.DeleteFunc(options, func(item grafanaMetricOption) bool {
			return !slices.Contains(names, item.Value)
		})
	}
	if input.Mode == QueryModeChanges && len(options) > 1 {
		options = options[:1]
	}
	return options
}

func grafanaSeriesScope(series *MetricSeries) string {
	// The native dashboard can repeat panels for multiple metrics. One selector
	// chooses the same label set across panels, while MCP IDs also name the metric.
	return metricSeriesID(metricSeriesKey("", series.Labels))
}

func grafanaSeriesLabels(series []MetricSeries) []string {
	counts := make(map[string]int, len(series))
	for i := range series {
		counts[series[i].Labels["hostname"]]++
	}
	labels := make([]string, len(series))
	for i := range series {
		item := &series[i]
		name := item.Labels["hostname"]
		if name != "" && counts[name] == 1 {
			labels[i] = name
			continue
		}
		keys := make([]string, 0, len(item.Labels))
		for key := range item.Labels {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, key+"="+item.Labels[key])
		}
		labels[i] = strings.Join(parts, ", ")
		if labels[i] == "" {
			labels[i] = item.Name
		}
	}
	return labels
}

func grafanaMetricRows(response *QueryMetricsResponse, mode QueryMode, selection string) (any, []grafanaMetricAnnotation) {
	selected := strings.Split(selection, ",")
	labels := grafanaSeriesLabels(response.Series)
	points := []grafanaMetricPoint{}
	statistics := []grafanaMetricStatistics{}
	var annotations []grafanaMetricAnnotation
	for i := range response.Series {
		series := &response.Series[i]
		if (mode == QueryModeChanges && selection == "" && i > 0) ||
			(selection != "" && selection != "__all" && !slices.Contains(selected, grafanaSeriesScope(series))) {
			continue
		}
		if mode == QueryModeSummary {
			row := grafanaMetricStatistics{Series: labels[i]}
			for _, stat := range series.Statistics {
				switch stat.Function {
				case "min":
					row.Min = stat.Value
				case "max":
					row.Max = stat.Value
				case "avg":
					row.Avg = stat.Value
				}
			}
			statistics = append(statistics, row)
			continue
		}
		label := labels[i]
		for j := range series.StatisticChanges {
			description := &series.StatisticChanges[j].Description
			if description.MissingReasons["intervals"] == QueryReasonSampleCountInsufficient {
				label += grafanaInsufficientSamples
				break
			}
		}
		for _, point := range series.Points {
			points = append(points, grafanaMetricPoint{Time: point.Time, Series: label, Value: point.Value})
		}
		for j := range series.StatisticChanges {
			change := &series.StatisticChanges[j].Description
			patterns := make([]string, len(change.Patterns))
			for k, pattern := range change.Patterns {
				patterns[k] = strings.ReplaceAll(string(pattern), "_", " ")
			}
			for _, window := range change.Intervals {
				text := strings.Join(patterns, ", ") + " · " + window.End.Sub(window.Start).String()
				if change.Amplitude != nil {
					text += fmt.Sprintf(" · Window amplitude: %.4g", *change.Amplitude)
				}
				annotations = append(annotations, grafanaMetricAnnotation{Time: window.Start, TimeEnd: window.End, Text: text})
			}
		}
	}
	if mode == QueryModeSummary {
		return statistics, nil
	}
	slices.SortStableFunc(points, func(left, right grafanaMetricPoint) int {
		return left.Time.Compare(right.Time)
	})
	return points, annotations
}

func (s *Queries) grafanaSummary(ctx context.Context, request *QueryMetricsRequest, input *grafanaMetricsInput) (grafanaMetricsData, error) {
	data := grafanaMetricsData{Rows: []grafanaMetricPoint{}}
	summary, err := s.QueryMetrics(ctx, request)
	if err != nil {
		return data, err
	}
	plot := *request
	plot.Mode, plot.StepSeconds = QueryModeTimeSeries, input.stepSeconds
	curves, err := s.QueryMetrics(ctx, &plot)
	if err != nil {
		return data, err
	}
	rows, _ := grafanaMetricRows(&curves, QueryModeTimeSeries, input.Series)
	points := rows.([]grafanaMetricPoint)
	rows, _ = grafanaMetricRows(&summary, QueryModeSummary, input.Series)
	statistics := rows.([]grafanaMetricStatistics)
	for _, row := range statistics {
		for _, reference := range []struct {
			name  string
			value *float64
		}{{"Average", row.Avg}, {"Minimum", row.Min}, {"Maximum", row.Max}} {
			if reference.value == nil {
				continue
			}
			name := reference.name + " · " + row.Series
			points = append(points, grafanaMetricPoint{Time: summary.Window.Start, Series: name, Value: reference.value},
				grafanaMetricPoint{Time: summary.Window.End, Series: name, Value: reference.value})
		}
	}
	slices.SortStableFunc(points, func(left, right grafanaMetricPoint) int {
		return left.Time.Compare(right.Time)
	})
	data.Rows = points
	data.Status = newQueryStatus(append(summary.QueryStatus.Issues, curves.QueryStatus.Issues...))
	return data, nil
}

func grafanaComparisonStep(request *QueryMetricsRequest, input *grafanaMetricsInput) int {
	if input.stepSeconds > 0 {
		return input.stepSeconds
	}
	scrape := input.Scrape[request.Regions[0]]
	// Use the scrape cadence when the default step leaves fewer than two points.
	if scrape > 0 && scrape < DefaultStepSeconds && request.Window.End.Sub(request.Window.Start) <= DefaultStepSeconds*time.Second {
		return scrape
	}
	return DefaultStepSeconds
}

func (s *Queries) grafanaComparison(ctx context.Context, request *QueryMetricsRequest, input *grafanaMetricsInput) (grafanaMetricsData, error) {
	data := grafanaMetricsData{Rows: []grafanaMetricPoint{}}
	validated, err := s.prepareMetricsRequest(request)
	if err != nil {
		return data, err
	}
	baseline := &validated.Baselines[0]
	primary := validated
	primary.Mode, primary.Baselines = QueryModeTimeSeries, nil
	primary.StepSeconds = grafanaComparisonStep(&validated, input)
	current, err := s.QueryMetrics(ctx, &primary)
	if err != nil {
		return data, err
	}
	base := primary
	base.Window, base.Filters = baseline.Windows[0], baseline.Filters
	previous, err := s.QueryMetrics(ctx, &base)
	if err != nil {
		return data, err
	}
	_, issues := compareMetricStatistics(&validated, baseline, 0, "", current.Series, previous.Series)
	issues = append(issues, current.QueryStatus.Issues...)
	issues = append(issues, previous.QueryStatus.Issues...)
	data.Status = newQueryStatus(issues)
	for i := range current.Series {
		series := &current.Series[i]
		if (input.Series == "" && i != 0) || (input.Series != "" && input.Series != grafanaSeriesScope(series)) {
			continue
		}
		if len(series.Comparisons) == 0 || series.Comparisons[0].BaselineSeriesID == "" {
			data.Rows = grafanaComparisonRows(grafanaAlignedPoints(series.Points, nil, current.Window, previous.Window))
			return data, nil
		}
		for j := range previous.Series {
			other := &previous.Series[j]
			if other.ID == series.Comparisons[0].BaselineSeriesID {
				data.Rows = grafanaComparisonRows(grafanaAlignedPoints(series.Points, other.Points, current.Window, previous.Window))
				return data, nil
			}
		}
	}
	return data, nil
}

func grafanaComparisonRows(paired []grafanaMetricComparisonPoint) []grafanaMetricPoint {
	points := make([]grafanaMetricPoint, 0, 3*len(paired))
	for i := range paired {
		row := &paired[i]
		for _, series := range []struct {
			name  string
			value *float64
		}{{"Current", row.Current}, {"Baseline", row.Baseline}, {"Difference", row.Difference}} {
			if series.value != nil {
				points = append(points, grafanaMetricPoint{Time: row.Time, Series: series.name, Value: series.value})
			}
		}
	}
	return points
}

func grafanaAlignedPoints(current, baseline []MetricPoint, currentWindow, baselineWindow TimeRange) []grafanaMetricComparisonPoint {
	currentStart, _, _ := millisecondWindow(currentWindow)
	baselineStart, _, _ := millisecondWindow(baselineWindow)
	rows := make(map[int64]grafanaMetricComparisonPoint, max(len(current), len(baseline)))
	for _, point := range current {
		offset := point.Time.UnixMilli() - currentStart.UnixMilli()
		rows[offset] = grafanaMetricComparisonPoint{Time: point.Time, Current: point.Value}
	}
	for _, point := range baseline {
		offset := point.Time.UnixMilli() - baselineStart.UnixMilli()
		row := rows[offset]
		row.Baseline = point.Value
		if row.Current != nil && row.Baseline != nil {
			difference := *row.Current - *row.Baseline
			if !math.IsInf(difference, 0) && !math.IsNaN(difference) {
				row.Difference = &difference
			}
		}
		rows[offset] = row
	}
	ordered := make([]grafanaMetricComparisonPoint, 0, len(rows))
	for offset, row := range rows {
		row.Time = currentStart.Add(time.Duration(offset) * time.Millisecond)
		ordered = append(ordered, row)
	}
	slices.SortFunc(ordered, func(a, b grafanaMetricComparisonPoint) int {
		return a.Time.Compare(b.Time)
	})
	return ordered
}
