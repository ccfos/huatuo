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
	"encoding/json"
	"errors"
	"slices"
	"time"
)

func classifyQueryError(err error) (QueryReason, bool) {
	switch {
	case errors.Is(err, context.Canceled):
		return QueryReasonCanceled, false
	case errors.Is(err, ErrInvalidArgument):
		return QueryReasonInvalidArgument, false
	case errors.Is(err, ErrUnsupported):
		return QueryReasonUnsupported, false
	case errors.Is(err, ErrOutputLimitExceeded):
		return QueryReasonOutputLimitExceeded, false
	case errors.Is(err, ErrQueryTimeout):
		return QueryReasonTimeout, false
	case errors.Is(err, ErrResultWindowExceeded):
		return QueryReasonResultWindowExceeded, false
	case errors.Is(err, ErrShardFailure):
		return QueryReasonShardFailure, true
	case errors.Is(err, ErrEvaluationLimitExceeded):
		return QueryReasonEvaluationLimitExceeded, false
	case errors.Is(err, ErrBackendAccessDenied):
		return QueryReasonBackendAccessDenied, false
	default:
		return QueryReasonQueryFailed, false
	}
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
	QueryReasonComparisonDataMissing:      {QueryIssueImpactLimitation, "comparison data is missing"},
	QueryReasonComparisonAmbiguous:        {QueryIssueImpactLimitation, "comparison key matches multiple series; specify more labels"},
}

func (r QueryReason) Message() string {
	if definition, ok := queryReasonDefinitions[r]; ok {
		return definition.Help
	}
	switch r {
	case QueryReasonOutputLimitExceeded:
		return "result exceeds MCP.MaxOutputPerQuery; narrow the window or filters, or reduce the page size"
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
	case QueryReasonUnsupported:
		reason = QueryReasonSampleTypeUnsupported
	default:
		reason = QueryReasonExecutionFailed
	}
	issue := newQueryIssue(path, reason)
	issue.Retryable = retryable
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

func newQueryStatus(issues []QueryIssue) QueryStatus {
	result := QueryStatus{Status: QueryStatusOK, QueriedAt: time.Now().UTC()}
	seen := map[string]bool{}
	for i := range issues {
		issue := &issues[i]
		encoded, _ := json.Marshal(issue)
		key := string(encoded)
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
