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
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeStartOperationReturnsContextCancellation(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	pendingJob := testJob("job-1", StatusPending, now)
	manager := testManager(newMemoryStore(pendingJob), &stubNodeClient{})
	runtime := testRuntime(manager, pendingJob)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := runtime.startOperation(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("startOperation() error = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrShuttingDown) {
		t.Fatalf("startOperation() error = %v, must not be ErrShuttingDown", err)
	}
}

func TestRuntimeStartOperationPersistsDeadlineBeforeNodeCall(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	pendingJob := testJob("job-1", StatusPending, now)
	store := newMemoryStore(pendingJob)
	manager := testManager(store, nil)
	setManagerNow(manager, func() time.Time { return now })
	var deadlinePersisted atomic.Bool
	store.saveHook = func(saved *Job, expectedRevision int64) error {
		if expectedRevision != 1 {
			t.Fatalf("Save() expected revision = %d, want 1", expectedRevision)
		}
		if saved.revision != 2 {
			t.Fatalf("Save() revision = %d, want 2", saved.revision)
		}
		if saved.PendingDeadline.IsZero() {
			t.Fatal("Save() did not contain the Operation start deadline")
		}
		deadlinePersisted.Store(true)
		return nil
	}
	manager.runtimeDeps.nodeClient = &stubNodeClient{startOperation: func(
		_ context.Context,

		request *ExecutionRequest,
	) (*OperationSnapshot, error) {
		if !deadlinePersisted.Load() {
			t.Fatal("StartOperation() ran before the Operation start deadline was durable")
		}
		return operation(request.RequestID, StatusPending), nil
	}}
	runtime := testRuntime(manager, pendingJob)

	got, err := runtime.startOperation(t.Context())
	if err != nil {
		t.Fatalf("startOperation() error = %v", err)
	}
	if got.RequestID != pendingJob.ID {
		t.Fatalf("startOperation() request ID = %q, want %q", got.RequestID, pendingJob.ID)
	}
}

func TestRuntimeExecutionTimeoutStopsThenFailsJob(t *testing.T) {
	started := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	now := started.Add(5 * time.Second)
	pending := testJob("job-1", StatusPending, started.Add(-time.Second))
	pending.ExecutionTimeout = 70 * time.Second
	store := newMemoryStore(pending)
	var stopCalls atomic.Int32
	client := &stubNodeClient{stopOperation: func(
		_ context.Context,
		_ string,
		requestID string,
	) (*OperationSnapshot, error) {
		stopCalls.Add(1)
		return terminalOperation(requestID, OutcomeStopped), nil
	}}
	manager := testManager(store, client)
	setManagerNow(manager, func() time.Time { return now })
	runtime := testRuntime(manager, pending)
	running := operation(pending.ID, StatusRunning)
	running.StartedAt = &started
	if terminal, err := runtime.reconcileOperation(t.Context(), running); err != nil || terminal {
		t.Fatalf("first running snapshot: terminal=%t, err=%v", terminal, err)
	}
	deadline := started.Add(130 * time.Second)
	if got := runtime.snapshot().ExecutionDeadline; !got.Equal(deadline) {
		t.Fatalf("execution deadline = %v, want %v", got, deadline)
	}
	now = deadline.Add(-time.Nanosecond)
	if terminal, err := runtime.reconcileOperation(t.Context(), running); err != nil || terminal || stopCalls.Load() != 0 {
		t.Fatalf("before controller deadline: terminal=%t, stops=%d, err=%v", terminal, stopCalls.Load(), err)
	}

	now = deadline
	terminal, err := runtime.reconcileOperation(t.Context(), running)
	if err != nil || !terminal {
		t.Fatalf("reconcileOperation() = (%t, %v)", terminal, err)
	}
	got := runtime.snapshot()
	if got.Status != StatusTerminal || got.Terminal == nil || got.Terminal.Outcome != OutcomeFailed ||
		got.Terminal.Reason != FailureReasonExecutionTimedOut {
		t.Fatalf("timed-out Job = (%q, %+v)", got.Status, got.Terminal)
	}
	if stopCalls.Load() != 1 {
		t.Fatalf("StopOperation() calls = %d, want 1", stopCalls.Load())
	}
}

func TestRuntimePreservesNodeExecutionTimeout(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	started := now.Add(-70 * time.Second)
	current := testJob("job-1", StatusPending, started.Add(-time.Second))
	current.ExecutionTimeout = 70 * time.Second
	manager := testManager(newMemoryStore(current), &stubNodeClient{})
	setManagerNow(manager, func() time.Time { return now })
	runtime := testRuntime(manager, current)
	stopping := operation(current.ID, StatusStopping)
	stopping.StartedAt = &started
	terminal, err := runtime.reconcileOperation(t.Context(), stopping)
	if err != nil || terminal {
		t.Fatalf("node stop was prematurely terminal: %t, %v", terminal, err)
	}
	observed := runtime.snapshot()
	if observed.Status != StatusStopping || observed.StopReason != StopReasonNode || !observed.StartedAt.Equal(started) {
		t.Fatalf("node stop was not preserved: %+v", observed)
	}
	if !observed.ExecutionDeadline.Equal(started.Add(130*time.Second)) || !observed.StopDeadline.Equal(now.Add(time.Minute)) {
		t.Fatalf("node start %v, stop observed %v: execution deadline %v, stop deadline %v",
			started, now, observed.ExecutionDeadline, observed.StopDeadline)
	}
	completed := terminalOperation(current.ID, OutcomeFailed)
	completed.Terminal.Reason = FailureReasonExecutionTimedOut
	completed.Terminal.Message = "execution exceeded its timeout"
	completed.StartedAt = &started
	terminal, err = runtime.reconcileOperation(t.Context(), completed)
	observed = runtime.snapshot()
	if err != nil || !terminal || observed.Terminal.Reason != FailureReasonExecutionTimedOut {
		t.Fatalf("node deadline lost: %+v, %v", observed, err)
	}
}

func TestRuntimePersistsProtocolFailureForMissingStartTime(t *testing.T) {
	for _, started := range []*time.Time{nil, new(time.Time)} {
		pending := testJob("job-1", StatusPending, time.Now())
		store := newMemoryStore(pending)
		runtime := testRuntime(testManager(store, &stubNodeClient{}), pending)
		running := operation(pending.ID, StatusRunning)
		running.StartedAt = started
		terminal, err := runtime.reconcileOperation(t.Context(), running)
		if !terminal || err != nil {
			t.Fatalf("reconcile running with started_at=%v: terminal=%t, err=%v", started, terminal, err)
		}
		got, err := store.Get(t.Context(), pending.ID)
		if err != nil || got.Status != StatusTerminal || got.Terminal == nil ||
			got.Terminal.Outcome != OutcomeFailed || got.Terminal.Reason != FailureReasonProtocolError ||
			!got.StartedAt.IsZero() || !got.ExecutionDeadline.IsZero() {
			t.Fatalf("stored Job = (%+v, %v)", got, err)
		}
	}
}

func TestRuntimePersistsTerminalSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)
	finished := now.Add(-time.Second)
	completed := TerminalResult{Outcome: OutcomeCompleted}
	failed := TerminalResult{Outcome: OutcomeFailed, Reason: FailureReasonExecutionTimedOut, Message: "tool exceeded its deadline"}
	for _, tt := range []struct {
		name         string
		jobKind      Kind
		nodeKind     Kind
		finishedAt   *time.Time
		nodeTerminal TerminalResult
		wantTerminal TerminalResult
		wantEnd      time.Time
	}{
		{"missing finish", KindProfiling, KindProfiling, nil, completed, completed, now},
		{"node finish", KindTracing, KindTracing, &finished, completed, completed, finished},
		{"node failure", KindTracing, KindTracing, nil, failed, failed, now},
		{"empty failure reason", KindTracing, KindTracing, nil, TerminalResult{
			Outcome: OutcomeFailed, Message: "node omitted failure reason",
		}, TerminalResult{
			Outcome: OutcomeFailed, Reason: FailureReasonProtocolError, Message: "node omitted failure reason",
		}, now},
		{"unsupported failure reason", KindProfiling, KindProfiling, &finished, TerminalResult{
			Outcome: OutcomeFailed, Reason: FailureReason("unsupported_reason"), Message: "unexpected reason",
		}, TerminalResult{
			Outcome: OutcomeFailed, Reason: FailureReasonProtocolError, Message: "unexpected reason",
		}, finished},
		{"zero finish", KindProfiling, KindProfiling, new(time.Time), failed, TerminalResult{
			Outcome: OutcomeFailed, Reason: FailureReasonProtocolError, Message: "terminal operation contains a zero finished_at",
		}, now},
		{"profiling got tracing", KindProfiling, KindTracing, &finished, completed, TerminalResult{
			Outcome: OutcomeFailed, Reason: FailureReasonProtocolError, Message: `node operation kind "tracing" does not match job kind "profiling"`,
		}, now},
		{"tracing got profiling", KindTracing, KindProfiling, &finished, completed, TerminalResult{
			Outcome: OutcomeFailed, Reason: FailureReasonProtocolError, Message: `node operation kind "profiling" does not match job kind "tracing"`,
		}, now},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := openTestStore(t)
			current := testJob("job-1", StatusPending, now.Add(-time.Minute))
			if tt.jobKind == KindTracing {
				current.Kind, current.Subtype, current.Spec = KindTracing, "dropwatch", Spec(`{"cli":"dropwatch"}`)
			}
			if err := store.Create(t.Context(), current); err != nil {
				t.Fatal(err)
			}
			manager := testManager(store, &stubNodeClient{})
			setManagerNow(manager, func() time.Time { return now })
			op := &OperationSnapshot{
				RequestID: current.ID, Kind: tt.nodeKind, Status: StatusTerminal,
				Terminal: &tt.nodeTerminal, FinishedAt: tt.finishedAt,
			}
			terminal, err := testRuntime(manager, current).reconcileOperation(t.Context(), op)
			if err != nil || !terminal {
				t.Fatalf("reconcileOperation() = (%t, %v)", terminal, err)
			}
			got, err := store.Get(t.Context(), current.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != StatusTerminal || got.Terminal == nil || *got.Terminal != tt.wantTerminal ||
				!got.EndedAt.Equal(tt.wantEnd) || !got.UpdatedAt.Equal(now) {
				t.Fatalf("stored status=%s terminal=%+v ended=%v updated=%v", got.Status, got.Terminal, got.EndedAt, got.UpdatedAt)
			}
		})
	}
}
