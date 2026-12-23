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
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
)

type metricChangePolicy struct {
	Version                 string
	MinRelativeAmplitude    float64
	SegmentCount            int
	MinWindowSamples        int64
	MinSegmentSamples       int64
	MinDirectionConsistency float64
	MinJumpConcentration    float64
	MaxResidualRatio        float64
	MinExcursionFraction    float64
}

func defaultMetricChangePolicy() metricChangePolicy {
	return metricChangePolicy{
		Version:                 "raw-amplitude-v1",
		MinRelativeAmplitude:    0.2,
		SegmentCount:            8,
		MinWindowSamples:        2,
		MinSegmentSamples:       1,
		MinDirectionConsistency: 0.8,
		MinJumpConcentration:    0.7,
		MaxResidualRatio:        0.2,
		MinExcursionFraction:    0.5,
	}
}

func (p *metricChangePolicy) validate() error {
	if p.Version == "" || !finite(p.MinRelativeAmplitude) || p.MinRelativeAmplitude <= 0 || p.MinRelativeAmplitude > 2 || p.SegmentCount < 2 || p.SegmentCount > 32 || p.MinWindowSamples < 2 || p.MinSegmentSamples < 1 {
		return fmt.Errorf("invalid metric change policy version, amplitude, segments, or sample support")
	}
	for _, value := range []float64{p.MinDirectionConsistency, p.MinJumpConcentration, p.MinExcursionFraction} {
		if !finite(value) || value <= 0 || value > 1 {
			return fmt.Errorf("invalid metric change policy fraction")
		}
	}
	if !finite(p.MaxResidualRatio) || p.MaxResidualRatio < 0 || p.MaxResidualRatio >= 1 {
		return fmt.Errorf("invalid metric change policy residual ratio")
	}
	return nil
}

type changedMetricSeries struct {
	SeriesKey         string
	Name              string
	Statistics        metricSeriesStatistics
	Amplitude         *float64
	RelativeAmplitude float64
}

func selectChangedMetricSeries(statistics []metricSeriesStatistics, policy *metricChangePolicy) ([]changedMetricSeries, []QueryIssue) {
	var changed []changedMetricSeries
	var issues []QueryIssue
	for i := range statistics {
		item := &statistics[i]
		stats := &item.FullWindow
		reason := QueryReason("")
		if stats.SampleCount == nil || stats.Minimum == nil || stats.Maximum == nil || *stats.Minimum > *stats.Maximum {
			reason = QueryReasonStatisticsInvalid
		} else if *stats.SampleCount < policy.MinWindowSamples {
			reason = QueryReasonSampleCountInsufficient
		}
		if reason != "" {
			issue := newQueryIssue("/series", reason)
			issue.Name, issue.Labels = item.Name, item.Labels
			issues = append(issues, issue)
			continue
		}
		lo, hi := *stats.Minimum, *stats.Maximum
		scale := math.Max(math.Abs(lo), math.Abs(hi))
		relative := 0.0
		if scale > 0 {
			relative = 2 * (hi/scale - lo/scale) / (math.Abs(hi/scale) + math.Abs(lo/scale))
		}
		if relative < policy.MinRelativeAmplitude {
			continue
		}
		amplitude := hi - lo
		var amplitudeValue *float64
		if finite(amplitude) {
			amplitudeValue = &amplitude
		}
		changed = append(changed, changedMetricSeries{
			SeriesKey:         metricSeriesKey(item.Name, item.Labels),
			Name:              item.Name,
			Statistics:        *item,
			Amplitude:         amplitudeValue,
			RelativeAmplitude: relative,
		})
	}
	return changed, issues
}

func computeMetricChangeDescription(changed *changedMetricSeries, supplement *metricSeriesStatistics, policy *metricChangePolicy) MetricChangeDescription {
	stats := &changed.Statistics.FullWindow
	result := MetricChangeDescription{
		Amplitude:         changed.Amplitude,
		RelativeAmplitude: changed.RelativeAmplitude,
		Patterns:          []MetricChangePattern{},
		MissingReasons:    map[string]QueryReason{},
	}
	if changed.Amplitude == nil {
		result.MissingReasons["amplitude"] = QueryReasonStatisticsInvalid
	}
	if supplement == nil {
		return result
	}
	if len(supplement.Segments) != policy.SegmentCount {
		result.MissingReasons["patterns"] = QueryReasonSampleCountInsufficient
		result.MissingReasons["intervals"] = QueryReasonSampleCountInsufficient
		return result
	}
	for i := range supplement.Segments {
		segment := &supplement.Segments[i]
		result.Segments = append(result.Segments, segment.Window)
		if segment.Minimum != nil && segment.Maximum != nil && segment.Mean != nil && (*segment.Minimum > *segment.Maximum || *segment.Mean < *segment.Minimum || *segment.Mean > *segment.Maximum || *segment.Minimum < *stats.Minimum || *segment.Maximum > *stats.Maximum) {
			result.MissingReasons["patterns"] = QueryReasonStatisticsInvalid
			result.MissingReasons["intervals"] = QueryReasonStatisticsInvalid
			return result
		}
		if segment.SampleCount == nil || *segment.SampleCount < policy.MinSegmentSamples || segment.Minimum == nil || segment.Maximum == nil || segment.Mean == nil {
			result.MissingReasons["patterns"] = QueryReasonSampleCountInsufficient
			result.MissingReasons["intervals"] = QueryReasonSampleCountInsufficient
			return result
		}
	}
	scale := math.Max(math.Abs(*stats.Minimum), math.Abs(*stats.Maximum))
	if scale == 0 {
		return result
	}
	amplitude := *stats.Maximum/scale - *stats.Minimum/scale
	first := *supplement.Segments[0].Mean / scale
	last := *supplement.Segments[len(supplement.Segments)-1].Mean / scale
	delta := last - first
	originalDelta := delta * scale
	if finite(originalDelta) {
		result.EndpointMeanDelta = &originalDelta
	} else {
		result.MissingReasons["endpoint_mean_delta"] = QueryReasonStatisticsInvalid
	}
	sameDirection, totalDiff, largestDiff := 0, 0.0, 0.0
	jumpIndex := 0
	for i := 1; i < len(supplement.Segments); i++ {
		diff := *supplement.Segments[i].Mean/scale - *supplement.Segments[i-1].Mean/scale
		if diff > 0 && delta > 0 || diff < 0 && delta < 0 {
			sameDirection++
		}
		totalDiff += math.Abs(diff)
		if math.Abs(diff) > math.Abs(largestDiff) {
			largestDiff, jumpIndex = diff, i
		}
	}
	consistency := float64(sameDirection) / float64(len(supplement.Segments)-1)
	concentration := 0.0
	if totalDiff > 0 {
		concentration = math.Abs(largestDiff) / totalDiff
	}
	residual := 0.0
	if amplitude > 0 {
		residual = math.Abs(delta) / amplitude
	}
	result.DirectionConsistency, result.JumpConcentration, result.ResidualRatio = &consistency, &concentration, &residual
	if consistency >= policy.MinDirectionConsistency && residual >= 1-policy.MaxResidualRatio {
		pattern := MetricChangePatternTrendUp
		if delta < 0 {
			pattern = MetricChangePatternTrendDown
		}
		result.Patterns = append(result.Patterns, pattern)
		result.Intervals = append(result.Intervals, stats.Window)
	}
	if concentration >= policy.MinJumpConcentration {
		pattern := MetricChangePatternJumpUp
		if largestDiff < 0 {
			pattern = MetricChangePatternJumpDown
		}
		result.Patterns = append(result.Patterns, pattern)
		result.Intervals = append(result.Intervals, TimeRange{
			Start: supplement.Segments[jumpIndex-1].Window.Start,
			End:   supplement.Segments[jumpIndex].Window.End,
		})
	}
	background := first/2 + last/2
	excursions, positive, negative := 0, false, false
	previous, endpoints := false, false
	var intervals []TimeRange
	for i := range supplement.Segments {
		segment := &supplement.Segments[i]
		hi, lo := *segment.Maximum/scale-background, *segment.Minimum/scale-background
		deviates := math.Max(math.Abs(hi), math.Abs(lo)) >= policy.MinExcursionFraction*amplitude
		if i == 0 || i == len(supplement.Segments)-1 {
			endpoints = endpoints || deviates
		}
		if deviates {
			if !previous {
				excursions++
				intervals = append(intervals, segment.Window)
			} else {
				intervals[len(intervals)-1].End = segment.Window.End
			}
			positive = positive || hi >= policy.MinExcursionFraction*amplitude
			negative = negative || -lo >= policy.MinExcursionFraction*amplitude
		}
		previous = deviates
	}
	if residual <= policy.MaxResidualRatio && !endpoints && excursions > 0 {
		if excursions > 1 {
			result.Patterns = append(result.Patterns, MetricChangePatternFluctuation)
		} else if positive != negative {
			if positive {
				result.Patterns = append(result.Patterns, MetricChangePatternPulseUp)
			} else {
				result.Patterns = append(result.Patterns, MetricChangePatternPulseDown)
			}
		}
		result.Intervals = append(result.Intervals, intervals...)
	}
	return result
}

func (s *Queries) queryMetricChanges(ctx context.Context, backend *mcpstorage.PrometheusBackend, request *QueryMetricsRequest, limits metricQueryLimits) ([]MetricSeries, []QueryIssue, error) {
	used := 0
	screenedPoints := 0
	screened, issues, err := s.fetchMetricStatistics(ctx, backend, request, metricStatisticFunctions[:3], "/series", limits, &used, &screenedPoints)
	if err != nil {
		return nil, nil, err
	}
	changed, statuses := selectChangedMetricSeries(screened, &s.changePolicy)
	issues = append(issues, statuses...)
	if len(changed) == 0 {
		return []MetricSeries{}, issues, nil
	}
	if len(changed) > limits.MaxSeries {
		changed = changed[:limits.MaxSeries]
		status := newQueryIssue("/series", QueryReasonBudgetExceeded)
		issues = append(issues, status)
	}
	series := make([]MetricSeries, len(changed))
	for i := range changed {
		series[i] = MetricSeries{
			Name:   changed[i].Name,
			Labels: changed[i].Statistics.Labels,
		}
	}
	var seriesIssues []QueryIssue
	statisticReadIssues := make([][]QueryIssue, len(changed))
	descriptionIssues := make([][]QueryIssue, len(changed))
	var seriesErr error
	supplements := make([]metricSeriesStatistics, len(changed))
	hasSupplement := make([]bool, len(changed))
	// Each branch owns its results and counters. The task slot remains held until
	// both branches exit, including cancellation and backend scroll cleanup.
	var group sync.WaitGroup
	group.Add(2)
	remainingPoints := max(0, limits.MaxPoints-screenedPoints)
	seriesPoints := remainingPoints / 2
	descriptionPoints := remainingPoints - seriesPoints
	descriptionLimits := limits
	descriptionLimits.MaxPoints = descriptionPoints
	go func() {
		defer group.Done()
		points := 0
		for i := range changed {
			if ctx.Err() != nil {
				seriesErr = ctx.Err()
				return
			}
			side := *request
			side.Names = []string{changed[i].Name}
			side.Filters = exactLabels(changed[i].Statistics.Labels)
			branchLimits := limits
			branchLimits.MaxPoints = seriesPoints - points
			if branchLimits.MaxPoints <= 0 {
				issue := newQueryIssue(fmt.Sprintf("/series/%d", i), QueryReasonBudgetExceeded)
				issue.Name, issue.Labels = changed[i].Name, changed[i].Statistics.Labels
				seriesIssues = append(seriesIssues, issue)
				return
			}
			values, statuses, err := s.fetchMetricTimeSeries(ctx, backend, &side, branchLimits, i, changed[i].SeriesKey)
			for j := range statuses {
				status := &statuses[j]
				if status.Path != "/series" {
					continue
				}
				status.Path = fmt.Sprintf("/series/%d", i)
				status.Name, status.Labels = changed[i].Name, changed[i].Statistics.Labels
			}
			seriesIssues = append(seriesIssues, statuses...)
			if err != nil {
				seriesErr = err
				status := queryIssueForError(fmt.Sprintf("/series/%d", i), err)
				status.Name, status.Labels = changed[i].Name, changed[i].Statistics.Labels
				seriesIssues = append(seriesIssues, status)
				return
			}
			if len(values) != 0 {
				points += len(values[0].Points)
				series[i].Points = values[0].Points
			}
		}
	}()
	go func() {
		defer group.Done()
		usedPoints := 0
		for i := range changed {
			if ctx.Err() != nil {
				return
			}
			side := *request
			side.Names = []string{changed[i].Name}
			side.Filters = exactLabels(changed[i].Statistics.Labels)
			statisticPath := fmt.Sprintf("/series/%d/statistics", i)
			stats, statuses, err := s.fetchMetricStatistics(ctx, backend, &side, metricStatisticFunctions[3:], statisticPath, descriptionLimits, &used, &usedPoints)
			statisticReadIssues[i] = statuses
			if err != nil {
				statisticReadIssues[i] = append(statisticReadIssues[i], queryIssueForError(statisticPath, err))
				continue
			}
			if len(stats) != 1 || metricSeriesKey(stats[0].Name, stats[0].Labels) != changed[i].SeriesKey {
				continue
			}
			supplements[i] = stats[0]
			hasSupplement[i] = true
			path := fmt.Sprintf("/series/%d/statistic_changes/0/description", i)
			duration := request.Window.End.Sub(request.Window.Start)
			for segmentIndex := 0; segmentIndex < s.changePolicy.SegmentCount; segmentIndex++ {
				segment := side
				segment.Window = TimeRange{
					Start: request.Window.Start.Add(duration * time.Duration(segmentIndex) / time.Duration(s.changePolicy.SegmentCount)),
					End:   request.Window.Start.Add(duration * time.Duration(segmentIndex+1) / time.Duration(s.changePolicy.SegmentCount)),
				}
				parts, statuses, err := s.fetchMetricStatistics(ctx, backend, &segment, []string{"count", "avg", "min", "max"}, path, descriptionLimits, &used, &usedPoints)
				descriptionIssues[i] = append(descriptionIssues[i], statuses...)
				if err != nil {
					descriptionIssues[i] = append(descriptionIssues[i], queryIssueForError(path, err))
					break
				}
				if len(parts) != 1 || metricSeriesKey(parts[0].Name, parts[0].Labels) != changed[i].SeriesKey {
					break
				}
				supplements[i].Segments = append(supplements[i].Segments, parts[0].FullWindow)
			}
		}
	}()
	group.Wait()
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if fatalMetricError(seriesErr) {
		return nil, nil, seriesErr
	}
	issues = append(issues, seriesIssues...)
	for i := range changed {
		var supplement *metricSeriesStatistics
		window := changed[i].Statistics.FullWindow
		if hasSupplement[i] {
			supplement = &supplements[i]
			window.Mean, window.StdDev = supplement.FullWindow.Mean, supplement.FullWindow.StdDev
		}
		series[i].Statistics = metricStatistics(&window)
		for j := range series[i].Statistics {
			stat := &series[i].Statistics[j]
			if stat.Value != nil {
				continue
			}
			reported := false
			for k := range statisticReadIssues[i] {
				status := &statisticReadIssues[i][k]
				if status.Function == "" || status.Function == stat.Function {
					stat.MissingReason = status.Reason
					reported = true
					break
				}
			}
			if !reported {
				issues = append(issues, newQueryIssue(fmt.Sprintf("/series/%d/statistics/%d", i, j), stat.MissingReason))
			}
		}
		issues = append(issues, statisticReadIssues[i]...)

		description := computeMetricChangeDescription(&changed[i], supplement, &s.changePolicy)
		readReason := QueryReason("")
		if supplement == nil && len(statisticReadIssues[i]) != 0 {
			readReason = statisticReadIssues[i][0].Reason
		}
		for j := range descriptionIssues[i] {
			issue := &descriptionIssues[i][j]
			issue.Name, issue.Labels = "", nil
			if readReason == "" {
				readReason = issue.Reason
			}
		}
		if supplement == nil {
			reason := readReason
			if reason == "" {
				reason = QueryReasonStatisticsInvalid
			}
			for _, field := range []string{"patterns", "intervals"} {
				description.MissingReasons[field] = reason
			}
		} else if readReason != "" {
			for field := range description.MissingReasons {
				if field != "amplitude" {
					description.MissingReasons[field] = readReason
				}
			}
		}
		reasons := []QueryReason{}
		for _, reason := range description.MissingReasons {
			if reason != readReason {
				reasons = append(reasons, reason)
			}
		}
		slices.Sort(reasons)
		reasons = slices.Compact(reasons)
		for _, reason := range reasons {
			status := newQueryIssue(fmt.Sprintf("/series/%d/statistic_changes/0/description", i), reason)
			issues = append(issues, status)
		}
		series[i].StatisticChanges = []MetricChange{{
			Description:          description,
			PolicyVersion:        s.changePolicy.Version,
			MinRelativeAmplitude: s.changePolicy.MinRelativeAmplitude,
		}}
		issues = append(issues, descriptionIssues[i]...)
	}
	return series, issues, nil
}
