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

	"github.com/ccfos/huatuo/pkg/observation"
)

type ObjectKind string

type ObjectRef struct {
	Kind ObjectKind `json:"kind"`
	ID   string     `json:"id"`
}

type ObjectScope map[string]string

type Object struct {
	Ref        ObjectRef        `json:"ref"`
	Scope      ObjectScope      `json:"scope"`
	Attributes map[string]Value `json:"attributes,omitempty"`
}

type ObjectAssociation struct {
	Object ObjectRef `json:"object"`
	Role   string    `json:"role"`
}

type TimeRange = observation.TimeRange

type Validity struct {
	At    *time.Time `json:"at,omitempty"`
	Start *time.Time `json:"start,omitempty"`
	End   *time.Time `json:"end,omitempty"`
}

type PageRequest struct {
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type Value struct {
	Kind     ValueKind `json:"kind"`
	String   *string   `json:"string,omitempty"`
	Integer  *int64    `json:"integer,omitempty"`
	Number   *float64  `json:"number,omitempty"`
	Boolean  *bool     `json:"boolean,omitempty"`
	Strings  *[]string `json:"strings,omitempty"`
	Integers *[]int64  `json:"integers,omitempty"`
}

type NamedValue struct {
	Name          string `json:"name"`
	Help          string `json:"help"`
	Unit          string `json:"unit,omitempty"`
	Value         *Value `json:"value,omitempty"`
	UnknownReason string `json:"unknown_reason,omitempty"`
}

type LabelDefinition = observation.LabelDefinition

type LabelFilter struct {
	Name     string         `json:"name"`
	Operator FilterOperator `json:"operator"`
	Values   []Value        `json:"values"`
}

type QueryStatus string

const (
	QueryStatusUnknown QueryStatus = ""
	QueryStatusOK      QueryStatus = "ok"
	QueryStatusPartial QueryStatus = "partial"
)

type QueryIssueImpact string

const (
	QueryIssueImpactUnknown    QueryIssueImpact = ""
	QueryIssueImpactIncomplete QueryIssueImpact = "incomplete"
	QueryIssueImpactLimitation QueryIssueImpact = "limitation"
)

type QueryReason string

const (
	QueryReasonUnknown                    QueryReason = ""
	QueryReasonExecutionTimedOut          QueryReason = "execution_timed_out"
	QueryReasonExecutionFailed            QueryReason = "execution_failed"
	QueryReasonBudgetExceeded             QueryReason = "budget_exceeded"
	QueryReasonShardFailed                QueryReason = "shard_failed"
	QueryReasonResultWindowExceeded       QueryReason = "result_window_exceeded"
	QueryReasonSampleCountInsufficient    QueryReason = "sample_count_insufficient"
	QueryReasonStatisticsInvalid          QueryReason = "statistics_invalid"
	QueryReasonSampleTypeUnsupported      QueryReason = "sample_type_unsupported"
	QueryReasonSampleLossDetected         QueryReason = "sample_loss_detected"
	QueryReasonSampleTimestampUnavailable QueryReason = "sample_timestamp_unavailable"
	QueryReasonDefinitionUnavailable      QueryReason = "definition_unavailable"
	QueryReasonStackFrameUnresolved       QueryReason = "stack_frame_unresolved"

	// Comparison outcomes belong to the affected comparison, not meta.issues.
	QueryReasonComparisonDataMissing  QueryReason = "comparison_data_missing"
	QueryReasonComparisonAmbiguous    QueryReason = "comparison_ambiguous"
	QueryReasonComparisonIncompatible QueryReason = "comparison_incompatible"
	QueryReasonZeroBaseline           QueryReason = "zero_baseline"

	// Tool failures retain their public error codes.
	QueryReasonInvalidArgument         QueryReason = "invalid_argument"
	QueryReasonUnsupported             QueryReason = "unsupported"
	QueryReasonOutputLimitExceeded     QueryReason = "output_limit_exceeded"
	QueryReasonEvaluationLimitExceeded QueryReason = "evaluation_limit_exceeded"
	QueryReasonTimeout                 QueryReason = "timeout"
	QueryReasonCanceled                QueryReason = "cancelled" //nolint:misspell // Public protocol spelling.
	QueryReasonShardFailure            QueryReason = "shard_failure"
	QueryReasonBackendAccessDenied     QueryReason = "backend_access_denied"
	QueryReasonQueryFailed             QueryReason = "query_failed"
)

type ResponseMeta struct {
	Status    QueryStatus  `json:"status"`
	QueriedAt time.Time    `json:"queried_at"`
	Issues    []QueryIssue `json:"issues,omitempty"`
}

// QueryIssue identifies an affected output with a JSON Pointer. Optional target
// identifiers locate missing results that cannot be addressed by an item path.
type QueryIssue struct {
	Path        string           `json:"path"`
	Reason      QueryReason      `json:"reason"`
	Impact      QueryIssueImpact `json:"impact"`
	Retryable   bool             `json:"retryable,omitempty"`
	MetricID    string           `json:"metric_id,omitempty"`
	SeriesID    string           `json:"series_id,omitempty"`
	Function    string           `json:"function,omitempty"`
	RequestPath string           `json:"request_path,omitempty"`
}

// ValueKind selects the single populated member of Value.
type ValueKind string

const (
	ValueKindUnknown  ValueKind = ""
	ValueKindString   ValueKind = "string"
	ValueKindInteger  ValueKind = "integer"
	ValueKindNumber   ValueKind = "number"
	ValueKindBoolean  ValueKind = "boolean"
	ValueKindStrings  ValueKind = "strings"
	ValueKindIntegers ValueKind = "integers"
)

type FilterOperator string

const (
	FilterOperatorUnknown   FilterOperator = ""
	FilterOperatorEqual     FilterOperator = "eq"
	FilterOperatorNotEqual  FilterOperator = "ne"
	FilterOperatorIn        FilterOperator = "in"
	FilterOperatorRegex     FilterOperator = "regex"
	FilterOperatorNotRegex  FilterOperator = "not_regex"
	FilterOperatorExists    FilterOperator = "exists"
	FilterOperatorNotExists FilterOperator = "not_exists"
)

type ProfileSortBy string

const (
	ProfileSortByUnknown ProfileSortBy = ""
	ProfileSortBySelf    ProfileSortBy = "self"
	ProfileSortByTotal   ProfileSortBy = "total"
)

type ProfileComparisonMethod string

const (
	ProfileComparisonMethodUnknown  ProfileComparisonMethod = ""
	ProfileComparisonMethodAbsolute ProfileComparisonMethod = "absolute"
	ProfileComparisonMethodRelative ProfileComparisonMethod = "relative"
	ProfileComparisonMethodBoth     ProfileComparisonMethod = "both"
)

type ProfileNormalization string

const (
	ProfileNormalizationUnknown ProfileNormalization = ""
	ProfileNormalizationNone    ProfileNormalization = "none"
	ProfileNormalizationTotal   ProfileNormalization = "total"
)

type ProfileMatchBy string

const (
	ProfileMatchByUnknown ProfileMatchBy = ""
	ProfileMatchByStack   ProfileMatchBy = "stack"
)

type RelationDirection string

const (
	RelationDirectionUnknown  RelationDirection = ""
	RelationDirectionIncoming RelationDirection = "incoming"
	RelationDirectionOutgoing RelationDirection = "outgoing"
	RelationDirectionBoth     RelationDirection = "both"
)
