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
	"encoding/json"
	"slices"
)

func compareMetricStatistics(request *QueryMetricsRequest, baseline *BaselineRequest, window TimeRange, targets, baselines []MetricStatistic) []MetricComparison {
	tags := map[string]bool{"region": true}
	for _, label := range request.Filters {
		tags[label.Name] = true
	}
	for _, label := range baseline.Filters {
		tags[label.Name] = true
	}
	key := func(stat *MetricStatistic) string {
		values := map[string]string{}
		for tag := range tags {
			if value, ok := stat.Labels[tag]; ok {
				values[tag] = value
			}
		}
		data, _ := json.Marshal(struct {
			Metric   string            `json:"metric"`
			Function string            `json:"function"`
			Labels   map[string]string `json:"labels"`
		}{
			Metric:   stat.MetricID,
			Function: stat.Function,
			Labels:   values,
		})
		return string(data)
	}
	targetIndex := map[string][]int{}
	baselineIndex := map[string][]int{}
	keys := map[string]bool{}
	for i := range targets {
		k := key(&targets[i])
		targetIndex[k] = append(targetIndex[k], i)
		keys[k] = true
	}
	for i := range baselines {
		k := key(&baselines[i])
		baselineIndex[k] = append(baselineIndex[k], i)
		keys[k] = true
	}
	sortedKeys := make([]string, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	slices.Sort(sortedKeys)
	result := make([]MetricComparison, 0, len(keys))
	for _, k := range sortedKeys {
		targetMatches, baselineMatches := targetIndex[k], baselineIndex[k]
		item := MetricComparison{
			BaselineID: baseline.ID,
			Method:     "per_window_raw_statistics",
			Target: MetricStatistic{
				Objects: []ObjectAssociation{},
				Labels:  map[string]string{},
				Window:  request.Window,
				Reason:  QueryReasonComparisonDataMissing,
			},
			Baseline: MetricStatistic{
				Objects: []ObjectAssociation{},
				Labels:  map[string]string{},
				Window:  window,
				Reason:  QueryReasonComparisonDataMissing,
			},
		}
		if len(targetMatches) == 1 {
			item.Target = targets[targetMatches[0]]
		}
		if len(baselineMatches) == 1 {
			item.Baseline = baselines[baselineMatches[0]]
		}
		switch {
		case len(targetMatches) > 1 || len(baselineMatches) > 1:
			item.Reason = QueryReasonComparisonAmbiguous
		case len(targetMatches) == 0 || len(baselineMatches) == 0:
			item.Reason = QueryReasonComparisonDataMissing
		case item.Target.Value == nil || item.Baseline.Value == nil:
			item.Reason = QueryReasonComparisonDataMissing
		case item.Target.Unit != item.Baseline.Unit || item.Target.Function != item.Baseline.Function:
			item.Reason = QueryReasonComparisonIncompatible
		default:
			delta := *item.Target.Value - *item.Baseline.Value
			if !finite(delta) {
				item.Reason = QueryReasonStatisticsInvalid
				break
			}
			item.Comparable = true
			item.Delta = &delta
			if *item.Baseline.Value == 0 {
				item.Reason = QueryReasonZeroBaseline
			} else {
				ratio := delta / *item.Baseline.Value
				if finite(ratio) {
					item.ChangeRatio = &ratio
				} else {
					item.Reason = QueryReasonStatisticsInvalid
				}
			}
		}
		result = append(result, item)
	}
	return result
}
