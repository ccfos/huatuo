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
}

type BaselineRequest struct {
	ID      string        `json:"id"`
	Windows []TimeRange   `json:"windows"`
	Regions []string      `json:"regions,omitempty"`
	Filters []LabelFilter `json:"filters,omitempty"`
}

type QueryMetricsResponse struct {
	Definitions []MetricDefinition `json:"definitions"`
	Series      []MetricSeries     `json:"series"`
	Statistics  []MetricStatistic  `json:"statistics"`
	Changes     []MetricChange     `json:"changes"`
	Comparisons []MetricComparison `json:"comparisons"`
	Meta        ResponseMeta       `json:"meta"`
}

type MetricDefinition struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Help string `json:"help"`
	Type string `json:"type"`
	Unit string `json:"unit"`
}

type MetricSeries struct {
	ID          string              `json:"id"`
	MetricID    string              `json:"metric_id"`
	Help        string              `json:"help"`
	Unit        string              `json:"unit"`
	SampleType  string              `json:"sample_type"`
	Objects     []ObjectAssociation `json:"objects"`
	Labels      map[string]string   `json:"labels"`
	Window      TimeRange           `json:"window"`
	StepSeconds int                 `json:"step_seconds"`
	Points      []MetricPoint       `json:"points"`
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
	MetricID string              `json:"metric_id"`
	Objects  []ObjectAssociation `json:"objects"`
	Labels   map[string]string   `json:"labels"`
	Window   TimeRange           `json:"window"`
	Function string              `json:"function"`
	Quantile *float64            `json:"quantile,omitempty"`
	Unit     string              `json:"unit"`
	Value    *float64            `json:"value,omitempty"`
	Reason   QueryReason         `json:"reason,omitempty"`
}

type MetricComparison struct {
	BaselineID  string          `json:"baseline_id"`
	Target      MetricStatistic `json:"target"`
	Baseline    MetricStatistic `json:"baseline"`
	Method      string          `json:"method"`
	Comparable  bool            `json:"comparable"`
	Reason      QueryReason     `json:"reason,omitempty"`
	Delta       *float64        `json:"delta,omitempty"`
	ChangeRatio *float64        `json:"change_ratio,omitempty"`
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
	SeriesID             string                  `json:"series_id"`
	MetricID             string                  `json:"metric_id"`
	Region               string                  `json:"region"`
	Labels               map[string]string       `json:"labels"`
	Window               TimeRange               `json:"window"`
	Description          MetricChangeDescription `json:"description"`
	PolicyVersion        string                  `json:"policy_version"`
	MinRelativeAmplitude float64                 `json:"min_relative_amplitude"`
}

type MetricChangeDescription struct {
	SampleCount int64    `json:"sample_count"`
	Minimum     float64  `json:"minimum"`
	Maximum     float64  `json:"maximum"`
	Mean        *float64 `json:"mean,omitempty"`
	StdDev      *float64 `json:"stddev,omitempty"`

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
