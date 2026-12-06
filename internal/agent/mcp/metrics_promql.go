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
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
)

var (
	metricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelNamePattern  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

func finite(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }

func labelSelector(name string, filters []LabelFilter, matchers ...labels.Matcher) (string, error) {
	if name != "" && !metricNamePattern.MatchString(name) {
		return "", invalid("invalid exact metric name %q", name)
	}
	parts := []string{}
	for i := range filters {
		filter := &filters[i]
		if !labelNamePattern.MatchString(filter.Name) || filter.Name == "__name__" {
			return "", invalid("invalid label name %q", filter.Name)
		}
		value, err := parseLabelFilterValue(filter)
		if err != nil {
			return "", err
		}
		parts = append(parts, filter.Name+"="+strconv.Quote(value))
	}
	for i := range matchers {
		parts = append(parts, matchers[i].String())
	}
	if name == "" {
		parts = append(parts, `__name__!=""`)
	}
	slices.Sort(parts)
	return name + "{" + strings.Join(parts, ",") + "}", nil
}

// Prometheus range selectors exclude their left endpoint and include evaluation
// time. Convert the public half-open interval on the millisecond sample axis.
func millisecondWindow(window TimeRange) (time.Time, time.Time, error) {
	start := window.Start.Truncate(time.Millisecond)
	if start.Before(window.Start) {
		start = start.Add(time.Millisecond)
	}
	end := window.End.Truncate(time.Millisecond)
	if end.Before(window.End) {
		end = end.Add(time.Millisecond)
	}
	end = end.Add(-time.Millisecond)
	if end.Before(start) {
		return time.Time{}, time.Time{}, invalid("window contains no millisecond sample timestamp")
	}
	return start, end, nil
}

func statisticsExpression(name string, filters []LabelFilter, function string, window TimeRange, matchers ...labels.Matcher) (string, time.Time, error) {
	switch function {
	case "min", "max", "count", "avg", "stddev", "last":
	default:
		return "", time.Time{}, invalid("unsupported statistic %q", function)
	}
	selector, err := labelSelector(name, filters, matchers...)
	if err != nil {
		return "", time.Time{}, err
	}
	start, end, err := millisecondWindow(window)
	if err != nil {
		return "", time.Time{}, err
	}
	duration := end.Sub(start) + time.Millisecond
	return function + "_over_time(" + selector + "[" + strconv.FormatInt(duration.Milliseconds(), 10) + "ms])", end, nil
}

func seriesLabels(metric model.Metric) map[string]string {
	result := make(map[string]string, len(metric))
	for name, value := range metric {
		if name != model.MetricNameLabel {
			result[string(name)] = string(value)
		}
	}
	return result
}

func metricSeriesKey(name string, labels map[string]string) string {
	// JSON sorts map keys and escapes values, retaining collision-free identity.
	// The encoded key names are part of the stable series ID.
	data, _ := json.Marshal(struct {
		Name   string            `json:"metric_id"`
		Labels map[string]string `json:"labels"`
	}{
		Name:   name,
		Labels: labels,
	})
	return string(data)
}

func metricSeriesID(seriesKey string) string {
	sum := sha256.Sum256([]byte(seriesKey))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

func exactLabels(values map[string]string) []LabelFilter {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	result := make([]LabelFilter, 0, len(names))
	for _, name := range names {
		value := values[name]
		result = append(result, LabelFilter{
			Name:     name,
			Operator: FilterOperatorEqual,
			Values: []Value{{
				Kind:   ValueKindString,
				String: &value,
			}},
		})
	}
	return result
}

func (s *Queries) prepareMetricsRequest(input *QueryMetricsRequest) (QueryMetricsRequest, error) {
	request := *input
	switch request.Mode {
	case QueryModeTimeSeries, QueryModeChanges, QueryModeComparison, QueryModeSummary:
	default:
		return QueryMetricsRequest{}, invalid("mode must be time_series, changes, comparison, or summary")
	}
	if err := s.validateQueryWindow(request.Window); err != nil {
		return QueryMetricsRequest{}, err
	}
	if _, err := labelSelector("", request.Filters); err != nil {
		return QueryMetricsRequest{}, err
	}
	regions := slices.Clone(request.Regions)
	for i := range request.Filters {
		filter := &request.Filters[i]
		if filter.Name == "region" {
			value, err := parseLabelFilterValue(filter)
			if err != nil {
				return QueryMetricsRequest{}, err
			}
			regions = append(regions, value)
		}
	}
	region, err := requireSingleRegion(regions)
	if err != nil {
		return QueryMetricsRequest{}, err
	}
	request.Regions = []string{region}
	request.Filters = cloneLabelFilters(request.Filters)
	request.Filters = append(request.Filters, LabelFilter{
		Name:     "region",
		Operator: FilterOperatorEqual,
		Values: []Value{{
			Kind:   ValueKindString,
			String: &region,
		}},
	})
	request.Names, err = normalizedStrings(request.Names)
	if err != nil {
		return QueryMetricsRequest{}, err
	}
	for _, name := range request.Names {
		if !metricNamePattern.MatchString(name) {
			return QueryMetricsRequest{}, invalid("invalid exact metric name %q", name)
		}
	}
	if request.MaxSeries < 0 {
		return QueryMetricsRequest{}, invalid("max_series must be positive")
	}
	if request.MaxSeries == 0 {
		request.MaxSeries = DefaultMaxSeries
	}
	if request.Mode == QueryModeTimeSeries || request.Mode == QueryModeChanges {
		if request.StepSeconds < 0 {
			return QueryMetricsRequest{}, invalid("step_seconds must be positive")
		}
		if request.StepSeconds == 0 {
			request.StepSeconds = DefaultStepSeconds
		}
		if int64(request.StepSeconds) > math.MaxInt64/int64(time.Second) {
			return QueryMetricsRequest{}, invalid("step_seconds overflows duration")
		}
	} else if request.StepSeconds != 0 {
		return QueryMetricsRequest{}, invalid("step_seconds is only valid for time_series or changes")
	}
	if request.Mode == QueryModeComparison && len(request.Baselines) == 0 {
		return QueryMetricsRequest{}, invalid("comparison requires at least one baseline")
	}
	if request.Mode != QueryModeComparison && len(request.Baselines) != 0 {
		return QueryMetricsRequest{}, invalid("baselines are only valid for comparison")
	}
	request.Baselines = slices.Clone(request.Baselines)
	seen := map[string]bool{}
	for i := range request.Baselines {
		baseline := &request.Baselines[i]
		if baseline.ID == "" || seen[baseline.ID] || len(baseline.Windows) == 0 {
			return QueryMetricsRequest{}, invalid("baseline ids must be nonempty and unique, with nonempty windows")
		}
		seen[baseline.ID] = true
		if _, err := requireSingleRegion(append(slices.Clone(baseline.Regions), region)); err != nil {
			return QueryMetricsRequest{}, err
		}
		baseline.Regions = []string{region}
		if len(baseline.Filters) == 0 {
			baseline.Filters = cloneLabelFilters(request.Filters)
		}
		if _, err := labelSelector("", baseline.Filters); err != nil {
			return QueryMetricsRequest{}, err
		}
		if err := validateRegionLabels(region, baseline.Filters); err != nil {
			return QueryMetricsRequest{}, err
		}
		baseline.Filters = append(cloneLabelFilters(baseline.Filters), LabelFilter{
			Name:     "region",
			Operator: FilterOperatorEqual,
			Values: []Value{{
				Kind:   ValueKindString,
				String: &region,
			}},
		})
		for _, window := range baseline.Windows {
			if err := s.validateQueryWindow(window); err != nil {
				return QueryMetricsRequest{}, fmt.Errorf("baseline %q: %w", baseline.ID, err)
			}
		}
	}
	return request, nil
}

func cloneLabelFilters(filters []LabelFilter) []LabelFilter {
	result := slices.Clone(filters)
	for i := range result {
		result[i].Values = slices.Clone(result[i].Values)
		for j := range result[i].Values {
			value := &result[i].Values[j]
			if value.String != nil {
				text := *value.String
				value.String = &text
			}
		}
	}
	return result
}

func validateRegionLabels(region string, filters []LabelFilter) error {
	for i := range filters {
		filter := &filters[i]
		if filter.Name != "region" {
			continue
		}
		value, err := parseLabelFilterValue(filter)
		if err != nil {
			return err
		}
		if value != region {
			return invalid("region label conditions conflict with resolved region")
		}
	}
	return nil
}
