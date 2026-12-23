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

import "slices"

type metricComparisonMatches struct {
	name     string
	labels   map[string]string
	primary  []int
	baseline []int
}

type metricComparisonLocation struct {
	seriesIndex     int
	comparisonIndex int
}

func compareMetricStatistics(request *QueryMetricsRequest, baseline *BaselineRequest, windowIndex int, requestPath string, primary, baselines []MetricSeries) (map[int]metricComparisonLocation, []QueryIssue) {
	tags := map[string]bool{"region": true}
	for _, label := range request.Filters {
		tags[label.Name] = true
	}
	for _, label := range baseline.Filters {
		tags[label.Name] = true
	}
	groups := make(map[string]*metricComparisonMatches)
	groupFor := func(series *MetricSeries) *metricComparisonMatches {
		labels := make(map[string]string, len(tags))
		for tag := range tags {
			if value, ok := series.Labels[tag]; ok {
				labels[tag] = value
			}
		}
		key := metricSeriesKey(series.Name, labels)
		group := groups[key]
		if group == nil {
			group = &metricComparisonMatches{
				name:   series.Name,
				labels: labels,
			}
			groups[key] = group
		}
		return group
	}
	for i := range primary {
		group := groupFor(&primary[i])
		group.primary = append(group.primary, i)
	}
	for i := range baselines {
		group := groupFor(&baselines[i])
		group.baseline = append(group.baseline, i)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	locations := make(map[int]metricComparisonLocation)
	var issues []QueryIssue
	for _, key := range keys {
		group := groups[key]
		reason := QueryReasonUnknown
		switch {
		case len(group.primary) > 1 || len(group.baseline) > 1:
			reason = QueryReasonComparisonAmbiguous
		case len(group.primary) == 0 || len(group.baseline) == 0:
			reason = QueryReasonComparisonDataMissing
		}
		if len(group.primary) != 1 {
			issue := newQueryIssue("/series", reason)
			issue.Name, issue.Labels, issue.RequestPath = group.name, group.labels, requestPath
			issues = append(issues, issue)
			continue
		}

		seriesIndex := group.primary[0]
		series := &primary[seriesIndex]
		comparison := MetricComparison{
			BaselineID:          baseline.ID,
			BaselineWindowIndex: windowIndex,
			BaselineWindow:      baseline.Windows[windowIndex],
			StatisticChanges:    make([]MetricStatisticChange, len(series.Statistics)),
		}
		var baselineStats []MetricStatistic
		if len(group.baseline) == 1 {
			baselineIndex := group.baseline[0]
			comparison.BaselineSeriesID = baselines[baselineIndex].ID
			baselineStats = baselines[baselineIndex].Statistics
			locations[baselineIndex] = metricComparisonLocation{
				seriesIndex:     seriesIndex,
				comparisonIndex: len(series.Comparisons),
			}
		}
		for i := range series.Statistics {
			primaryStat := &series.Statistics[i]
			var baselineValue *float64
			if baselineStats != nil {
				baselineValue = baselineStats[i].Value
			}
			comparison.StatisticChanges[i] = compareMetricStatistic(primaryStat, baselineValue, reason)
		}
		series.Comparisons = append(series.Comparisons, comparison)
	}
	return locations, issues
}

func compareMetricStatistic(primary *MetricStatistic, baselineValue *float64, reason QueryReason) MetricStatisticChange {
	change := MetricStatisticChange{
		Function:      primary.Function,
		PrimaryValue:  primary.Value,
		BaselineValue: baselineValue,
		MissingReason: reason,
	}
	switch {
	case reason != QueryReasonUnknown:
		return change
	case primary.Value == nil || baselineValue == nil:
		change.MissingReason = QueryReasonComparisonDataMissing
		return change
	}

	delta := *primary.Value - *baselineValue
	if !finite(delta) {
		change.MissingReason = QueryReasonStatisticsInvalid
		return change
	}
	change.ValueChange = &delta
	if *baselineValue == 0 {
		change.MissingReason = QueryReasonZeroBaseline
		return change
	}
	ratio := delta / *baselineValue
	if !finite(ratio) {
		change.MissingReason = QueryReasonStatisticsInvalid
		return change
	}
	change.ValueChangeRatio = &ratio
	return change
}
