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
	"slices"
	"time"

	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"

	"github.com/ccfos/huatuo/internal/storage/driver"
)

// QueryError is an actionable public failure; backend diagnostics remain in Cause.
type QueryError struct {
	Reason    QueryReason `json:"reason"`
	Retryable bool        `json:"retryable"`
	Message   string      `json:"message"`
	Cause     error       `json:"-"`
}

func (e *QueryError) Error() string { return string(e.Reason) + ": " + e.Message }
func (e *QueryError) Unwrap() error { return e.Cause }
func invalid(format string, args ...any) error {
	return &QueryError{
		Reason:  "invalid_argument",
		Message: fmt.Sprintf(format, args...),
	}
}

func unsupported(format string, args ...any) error {
	return &QueryError{
		Reason:  "unsupported",
		Message: fmt.Sprintf(format, args...),
	}
}

func classifyQueryError(err error) (QueryReason, bool) {
	switch {
	case errors.Is(err, driver.ErrUnsupported):
		return "unsupported", false
	case errors.Is(err, driver.ErrResultWindowExceeded):
		return QueryReasonResultWindowExceeded, false
	case errors.Is(err, context.Canceled):
		return QueryReasonCanceled, false
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, driver.ErrQueryTimeout):
		return QueryReasonTimeout, false
	case errors.Is(err, driver.ErrShardFailure):
		return QueryReasonShardFailure, true
	case errors.Is(err, driver.ErrInvalidQuery):
		return QueryReasonEvaluationLimitExceeded, false
	case errors.Is(err, driver.ErrAccessDenied):
		return QueryReasonBackendAccessDenied, false
	}
	var queryErr *QueryError
	if errors.As(err, &queryErr) {
		return queryErr.Reason, queryErr.Retryable
	}
	return QueryReasonQueryFailed, false
}

type queryReasonDefinition struct {
	Impact QueryIssueImpact
	Help   string
}

// This catalog is the source of truth for issue severity, documentation, and schema enums.
var queryReasonDefinitions = map[QueryReason]queryReasonDefinition{
	QueryReasonExecutionTimedOut:          {QueryIssueImpactIncomplete, "subquery deadline exceeded; narrow the window or filters"},
	QueryReasonExecutionFailed:            {QueryIssueImpactIncomplete, "subquery failed; check server diagnostics"},
	QueryReasonBudgetExceeded:             {QueryIssueImpactIncomplete, "internal query budget exhausted; narrow the window, names, or filters"},
	QueryReasonShardFailed:                {QueryIssueImpactIncomplete, "one or more storage shards failed"},
	QueryReasonResultWindowExceeded:       {QueryIssueImpactIncomplete, "storage result window exceeded; narrow the window or filters"},
	QueryReasonSampleCountInsufficient:    {QueryIssueImpactIncomplete, "too few valid samples for the requested calculation"},
	QueryReasonStatisticsInvalid:          {QueryIssueImpactIncomplete, "required statistics are missing, non-finite, or inconsistent"},
	QueryReasonSampleTypeUnsupported:      {QueryIssueImpactIncomplete, "sample type cannot be processed by this query"},
	QueryReasonSampleLossDetected:         {QueryIssueImpactIncomplete, "collector reported lost samples"},
	QueryReasonSampleTimestampUnavailable: {QueryIssueImpactLimitation, "original sample timestamp cannot be reliably paired with the evaluation value"},
	QueryReasonDefinitionUnavailable:      {QueryIssueImpactLimitation, "definition metadata is unavailable or ambiguous"},
	QueryReasonStackFrameUnresolved:       {QueryIssueImpactLimitation, "some stack frames could not be resolved to symbols"},
}

func (r QueryReason) Message() string {
	if definition, ok := queryReasonDefinitions[r]; ok {
		return definition.Help
	}
	switch r {
	case QueryReasonComparisonDataMissing:
		return "comparison data is missing"
	case QueryReasonComparisonAmbiguous:
		return "comparison key matches multiple series; specify more labels"
	case QueryReasonComparisonIncompatible:
		return "sample types, units, or functions differ"
	case QueryReasonZeroBaseline:
		return "zero baseline does not support a change ratio"
	case QueryReasonEvaluationLimitExceeded:
		return "evaluation budget exceeded; narrow the query"
	case QueryReasonTimeout:
		return "query deadline exceeded"
	case QueryReasonCanceled:
		return "query canceled"
	case QueryReasonShardFailure:
		return "one or more storage shards failed"
	case QueryReasonBackendAccessDenied:
		return "backend access denied; check server credentials"
	case QueryReasonQueryFailed:
		return "backend query failed"
	default:
		return string(r)
	}
}

func newQueryIssue(path string, reason QueryReason) QueryIssue {
	return QueryIssue{Path: path, Reason: reason, Impact: queryReasonDefinitions[reason].Impact}
}

func queryIssueForError(path string, err error) QueryIssue {
	reason, retryable := classifyQueryError(err)
	switch reason {
	case QueryReasonTimeout:
		reason = QueryReasonExecutionTimedOut
	case QueryReasonShardFailure:
		reason = QueryReasonShardFailed
	case QueryReasonEvaluationLimitExceeded:
		reason = QueryReasonBudgetExceeded
	case QueryReasonResultWindowExceeded:
	case "unsupported":
		reason = QueryReasonSampleTypeUnsupported
	default:
		reason = QueryReasonExecutionFailed
	}
	var prometheusErr *prometheusv1.Error
	if errors.As(err, &prometheusErr) && prometheusErr.Type == prometheusv1.ErrTimeout {
		reason = QueryReasonExecutionTimedOut
	}
	issue := newQueryIssue(path, reason)
	issue.Retryable, issue.Cause = retryable, err
	return issue
}

func queryIssueEnums() (reasons, impacts []any) {
	names := make([]string, 0, len(queryReasonDefinitions))
	impactSet := map[string]bool{}
	for reason, definition := range queryReasonDefinitions {
		names = append(names, string(reason))
		impactSet[string(definition.Impact)] = true
	}
	slices.Sort(names)
	for _, name := range names {
		reasons = append(reasons, name)
	}
	names = names[:0]
	for impact := range impactSet {
		names = append(names, impact)
	}
	slices.Sort(names)
	for _, name := range names {
		impacts = append(impacts, name)
	}
	return reasons, impacts
}

func responseMeta(issues []QueryIssue) ResponseMeta {
	result := ResponseMeta{Status: QueryStatusOK, QueriedAt: time.Now().UTC()}
	seen := map[QueryIssue]bool{}
	for i := range issues {
		issue := &issues[i]
		// Backend diagnostics may hold non-comparable values; only public fields
		// define duplicate issues, and the first diagnostic remains available.
		key := *issue
		key.Cause = nil
		if seen[key] {
			continue
		}
		seen[key] = true
		result.Issues = append(result.Issues, *issue)
		if issue.Impact == QueryIssueImpactIncomplete {
			result.Status = QueryStatusPartial
		}
	}
	return result
}
