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

package job

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

func TestCloneJobDoesNotAliasNestedState(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	source := testJob("job-1", StatusTerminal, now)
	source.Terminal = &TerminalResult{
		Outcome: OutcomeFailed,
		Reason:  FailureReasonExecutionFailed,
		Message: "failed",
	}
	cloned := cloneJob(source)
	cloned.Spec.Profiling.Mode = profiling.ModeOffCPU
	cloned.Terminal.Message = "changed"

	if source.Spec.Profiling.Mode != profiling.ModeOnCPU {
		t.Fatalf("source profiling mode = %q", source.Spec.Profiling.Mode)
	}
	if source.Terminal.Message != "failed" {
		t.Fatalf("source terminal message = %q", source.Terminal.Message)
	}

	tracingSource := &Job{
		ID:       "tracing-job-1",
		Kind:     KindTracing,
		UserID:   "user-1",
		Hostname: "node-1",
		Duration: time.Minute,
		Scope:    observation.ScopeTypeHost,
		Spec: Spec{Tracing: &tracingdomain.Spec{
			Command: "dropwatch",
			Args:    []string{"--limit", "10"},
		}},
		Status:        StatusTerminal,
		Terminal:      &TerminalResult{Outcome: OutcomeCompleted},
		TracingResult: json.RawMessage(`{"ok":true}`),
		CreatedAt:     now,
		UpdatedAt:     now,
		EndedAt:       now,
		revision:      1,
	}
	tracingCloned := cloneJob(tracingSource)
	tracingCloned.Spec.Tracing.Args[0] = "--mutated"
	tracingCloned.TracingResult[0] = 'X'
	if tracingSource.Spec.Tracing.Args[0] != "--limit" {
		t.Fatalf("source tracing args = %v", tracingSource.Spec.Tracing.Args)
	}
	if string(tracingSource.TracingResult) != `{"ok":true}` {
		t.Fatalf("source tracing result = %q", tracingSource.TracingResult)
	}
}
