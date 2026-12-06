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
	"time"

	"github.com/prometheus/prometheus/model/labels"
)

type QueryMode string

const (
	QueryModeTimeSeries QueryMode = "time_series"
	QueryModeChanges    QueryMode = "changes"
	QueryModeComparison QueryMode = "comparison"
	QueryModeSummary    QueryMode = "summary"
)

type QueryMetricsRequest struct {
	Regions []string      `json:"regions,omitempty"`
	Names   []string      `json:"names,omitempty"`
	Window  TimeRange     `json:"window"`
	Filters []LabelFilter `json:"filters,omitempty"`

	Mode      QueryMode         `json:"mode"`
	Baselines []BaselineRequest `json:"baselines,omitempty"`

	StepSeconds int `json:"step_seconds,omitempty"`
	MaxSeries   int `json:"max_series,omitempty"`

	rateScrapeSeconds int
	labelMatchers     []labels.Matcher
}

type BaselineRequest struct {
	ID      string        `json:"id"`
	Windows []TimeRange   `json:"windows"`
	Regions []string      `json:"regions,omitempty"`
	Filters []LabelFilter `json:"filters,omitempty"`
}

type QueryMetricsResponse struct {
	Window         TimeRange          `json:"window"`
	StepSeconds    int                `json:"step_seconds,omitempty"`
	Definitions    []MetricDefinition `json:"definitions"`
	Series         []MetricSeries     `json:"series"`
	MetricsViewURL string             `json:"metrics_view_url,omitempty"`
	QueryStatus    QueryStatus        `json:"query_status"`
}

type MetricDefinition struct {
	Name string `json:"name"`
	Help string `json:"help"`
	Type string `json:"type"`
	Unit string `json:"unit"`
}

type MetricSeries struct {
	ID               string             `json:"id"`
	Name             string             `json:"name"`
	Labels           map[string]string  `json:"labels"`
	Points           []MetricPoint      `json:"points,omitempty"`
	Statistics       []MetricStatistic  `json:"statistics,omitempty"`
	StatisticChanges []MetricChange     `json:"statistic_changes,omitempty"`
	Comparisons      []MetricComparison `json:"comparisons,omitempty"`
}

type MetricPoint struct {
	Time          time.Time   `json:"time"`
	SampleTime    *time.Time  `json:"sample_time,omitempty"`
	Value         *float64    `json:"value,omitempty"`
	Histogram     *Histogram  `json:"histogram,omitempty"`
	MissingReason QueryReason `json:"missing_reason,omitempty"`
}

type Histogram struct {
	Count   uint64            `json:"count"`
	Sum     *float64          `json:"sum,omitempty"`
	Buckets []HistogramBucket `json:"buckets"`
}

type HistogramBucket struct {
	UpperBound      string `json:"upper_bound"`
	CumulativeCount uint64 `json:"cumulative_count"`
}

type MetricStatistic struct {
	Function      string      `json:"function"`
	Value         *float64    `json:"value,omitempty"`
	MissingReason QueryReason `json:"missing_reason,omitempty"`
}

type MetricComparison struct {
	BaselineID          string                  `json:"baseline_id"`
	BaselineWindowIndex int                     `json:"baseline_window_index"`
	BaselineWindow      TimeRange               `json:"baseline_window"`
	BaselineSeriesID    string                  `json:"baseline_series_id,omitempty"`
	StatisticChanges    []MetricStatisticChange `json:"statistic_changes"`
}

type MetricStatisticChange struct {
	Function         string      `json:"function"`
	BaselineValue    *float64    `json:"baseline_value,omitempty"`
	PrimaryValue     *float64    `json:"primary_value,omitempty"`
	ValueChange      *float64    `json:"value_change,omitempty"`
	ValueChangeRatio *float64    `json:"value_change_ratio,omitempty"`
	MissingReason    QueryReason `json:"missing_reason,omitempty"`
}

type MetricChangePattern string

const (
	MetricChangePatternTrendUp     MetricChangePattern = "trend_up"
	MetricChangePatternTrendDown   MetricChangePattern = "trend_down"
	MetricChangePatternJumpUp      MetricChangePattern = "jump_up"
	MetricChangePatternJumpDown    MetricChangePattern = "jump_down"
	MetricChangePatternPulseUp     MetricChangePattern = "pulse_up"
	MetricChangePatternPulseDown   MetricChangePattern = "pulse_down"
	MetricChangePatternFluctuation MetricChangePattern = "fluctuation"
)

type MetricChange struct {
	Description          MetricChangeDescription `json:"description"`
	PolicyVersion        string                  `json:"policy_version"`
	MinRelativeAmplitude float64                 `json:"min_relative_amplitude"`
}

type MetricChangeDescription struct {
	Amplitude         *float64 `json:"amplitude,omitempty"`
	RelativeAmplitude float64  `json:"relative_amplitude"`

	EndpointMeanDelta    *float64              `json:"endpoint_mean_delta,omitempty"`
	DirectionConsistency *float64              `json:"direction_consistency,omitempty"`
	JumpConcentration    *float64              `json:"jump_concentration,omitempty"`
	ResidualRatio        *float64              `json:"residual_ratio,omitempty"`
	Patterns             []MetricChangePattern `json:"patterns"`

	Segments       []TimeRange            `json:"segments,omitempty"`
	Intervals      []TimeRange            `json:"intervals,omitempty"`
	MissingReasons map[string]QueryReason `json:"missing_reasons,omitempty"`
}
