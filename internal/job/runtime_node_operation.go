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
	"fmt"
	"time"
)

func (r *runtime) startOperation(ctx context.Context) (*OperationSnapshot, error) {
	job, err := r.saveOperationStartDeadline(ctx)
	if err != nil {
		return nil, err
	}
	return r.dependencies.nodeClient.StartOperation(ctx, &ExecutionRequest{
		RequestID:        job.ID,
		Hostname:         job.Hostname,
		Kind:             job.Kind,
		Scope:            job.Scope,
		ContainerID:      job.ContainerID,
		ExecutionTimeout: job.ExecutionTimeout,
		Spec:             job.Spec,
	})
}

func (r *runtime) saveOperationStartDeadline(ctx context.Context) (*Job, error) {
	if err := r.acquireTransition(ctx); err != nil {
		return nil, err
	}
	defer r.releaseTransition()

	r.mu.Lock()
	current := r.job
	if current.Status != StatusPending || !current.PendingDeadline.IsZero() {
		r.mu.Unlock()
		return nil, fmt.Errorf("%w: Job %q cannot start an Operation", ErrConflict, current.ID)
	}
	now := r.dependencies.now()
	updated := cloneJob(current)
	updated.PendingDeadline = now.Add(r.dependencies.policy.pendingTimeout)
	updated.UpdatedAt = now
	r.mu.Unlock()
	if err := r.saveTransition(ctx, updated); err != nil {
		if errors.Is(err, ErrConflict) {
			return nil, fmt.Errorf(
				"%w: persist Operation start deadline for Job %q: %w",
				ErrConflict,
				current.ID,
				err,
			)
		}
		return nil, fmt.Errorf(
			"%w: persist Operation start deadline for Job %q: %w",
			ErrPersistence,
			current.ID,
			err,
		)
	}
	return updated, nil
}

func (r *runtime) reconcileOperation(
	ctx context.Context,
	operation *OperationSnapshot,
) (bool, error) {
	terminal, shouldStop, err := r.applyOperationSnapshot(ctx, operation)
	if err != nil || terminal || !shouldStop {
		return terminal, err
	}

	snapshot := r.snapshot()
	stoppedOperation, err := r.dependencies.nodeClient.StopOperation(
		ctx,
		snapshot.Hostname,
		snapshot.ID,
	)
	if err != nil {
		return r.reconcileJobWithError(ctx, err)
	}
	terminal, _, err = r.applyOperationSnapshot(ctx, stoppedOperation)
	return terminal, err
}

// applyOperationSnapshot persists the Node state and reports whether the Node still needs a stop request.
func (r *runtime) applyOperationSnapshot(
	ctx context.Context,
	operation *OperationSnapshot,
) (terminal, shouldStop bool, err error) {
	var violation string
	switch {
	case operation.Kind != r.kind:
		violation = fmt.Sprintf("node operation kind %q does not match job kind %q", operation.Kind, r.kind)
	case operation.Status == StatusTerminal && operation.FinishedAt != nil && operation.FinishedAt.IsZero():
		violation = "terminal operation contains a zero finished_at"
	}
	if violation != "" {
		terminal, err := r.reconcileJobWithError(ctx, &ExecutionError{
			Reason: FailureReasonProtocolError, Message: violation,
		})
		return terminal, false, err
	}
	if err := r.acquireTransition(ctx); err != nil {
		return false, false, err
	}
	defer r.releaseTransition()

	r.mu.Lock()
	current := r.job
	if isTerminal(current.Status) {
		r.mu.Unlock()
		return true, false, nil
	}
	now := r.dependencies.now()
	updated := cloneJob(current)
	changed := !updated.NodeUnavailableDeadline.IsZero()
	if changed {
		updated.NodeUnavailableDeadline = time.Time{}
		updated.UpdatedAt = now
	}
	switch operation.Status {
	case StatusPending:
		if current.Status == StatusRunning {
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonProtocolError,
				Message: "Node Operation regressed from running to pending",
			}, now)
			changed = true
		} else if current.Status == StatusPending && !now.Before(current.PendingDeadline) {
			setStopping(
				updated,
				StopReasonStartTimeout,
				now,
				r.dependencies.policy.completionGracePeriod,
			)
			changed = true
		}
	case StatusRunning:
		if operation.StartedAt == nil || operation.StartedAt.IsZero() {
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonProtocolError,
				Message: "running operation requires started_at",
			}, now)
			changed = true
			break
		}
		if current.Status == StatusPending {
			updated.Status = StatusRunning
			updated.StartedAt = *operation.StartedAt
			updated.ExecutionDeadline = updated.StartedAt.Add(current.ExecutionTimeout).Add(
				r.dependencies.policy.completionGracePeriod,
			)
			updated.UpdatedAt = now
			changed = true
		} else if current.Status == StatusRunning && !now.Before(current.ExecutionDeadline) {
			setStopping(
				updated,
				StopReasonExecutionTimeout,
				now,
				r.dependencies.policy.completionGracePeriod,
			)
			changed = true
		}
	case StatusStopping:
		if current.Status != StatusStopping {
			// Nodes enforce deadlines independently of this controller. Wait
			// for their terminal result instead of replacing it with a protocol error.
			setStopping(updated, StopReasonNode, now, r.dependencies.policy.completionGracePeriod)
			changed = true
		} else if !now.Before(current.StopDeadline) {
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonStopTimeout,
				Message: "Node Operation did not stop before the Job stop deadline",
			}, now)
			changed = true
		}
	case StatusTerminal:
		if operation.Terminal == nil {
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonProtocolError,
				Message: "terminal Node Operation did not include terminal details",
			}, now)
			changed = true
			break
		}
		switch operation.Terminal.Outcome {
		case OutcomeCompleted:
			if current.StopReason != "" {
				setTerminal(updated, terminalResultForStop(current.StopReason), now)
			} else {
				setTerminal(updated, &TerminalResult{Outcome: OutcomeCompleted}, now)
			}
		case OutcomeFailed:
			reason := operation.Terminal.Reason
			if !isValidFailureReason(reason) {
				reason = FailureReasonProtocolError
			}
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  reason,
				Message: operation.Terminal.Message,
			}, now)
		case OutcomeStopped:
			setTerminal(updated, terminalResultForStop(current.StopReason), now)
		default:
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonProtocolError,
				Message: "Node returned an unsupported terminal outcome",
			}, now)
		}
		if operation.FinishedAt != nil {
			updated.EndedAt = *operation.FinishedAt
		}
		changed = true
	default:
		setTerminal(updated, &TerminalResult{
			Outcome: OutcomeFailed,
			Reason:  FailureReasonProtocolError,
			Message: "Node returned an unsupported Operation status",
		}, now)
		changed = true
	}

	if operation.StartedAt != nil && !operation.StartedAt.IsZero() && updated.StartedAt.IsZero() {
		updated.StartedAt = *operation.StartedAt
		updated.ExecutionDeadline = updated.StartedAt.Add(current.ExecutionTimeout).Add(r.dependencies.policy.completionGracePeriod)
		changed = true
	}

	if updated.Status == StatusStopping &&
		(operation.Status == StatusPending ||
			operation.Status == StatusRunning) {
		if !now.Before(updated.StopDeadline) {
			setTerminal(updated, &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonStopTimeout,
				Message: "Node Operation did not stop before the Job stop deadline",
			}, now)
			changed = true
		} else {
			shouldStop = true
		}
	}

	r.mu.Unlock()
	if changed {
		if err := r.saveTransition(ctx, updated); err != nil {
			if errors.Is(err, ErrConflict) {
				return false, false, fmt.Errorf("%w: reconcile Job %q: %w", ErrConflict, current.ID, err)
			}
			return false, false, fmt.Errorf(
				"%w: reconcile Job %q: %w",
				ErrPersistence,
				current.ID,
				err,
			)
		}
	}
	return isTerminal(updated.Status), shouldStop, nil
}

func terminalResultForStop(reason StopReason) *TerminalResult {
	switch reason {
	case StopReasonUser:
		return &TerminalResult{Outcome: OutcomeStopped}
	case StopReasonNode:
		return &TerminalResult{
			Outcome: OutcomeFailed,
			Reason:  FailureReasonExecutionFailed,
			Message: "Node stopped the Operation",
		}
	case StopReasonStartTimeout:
		return &TerminalResult{
			Outcome: OutcomeFailed,
			Reason:  FailureReasonStartTimeout,
			Message: "Node Operation did not start before the Job pending deadline",
		}
	case StopReasonExecutionTimeout:
		return &TerminalResult{
			Outcome: OutcomeFailed,
			Reason:  FailureReasonExecutionTimedOut,
			Message: "Node Operation exceeded the Job execution deadline",
		}
	default:
		return &TerminalResult{
			Outcome: OutcomeFailed,
			Reason:  FailureReasonExecutionFailed,
			Message: "Node Operation stopped without a persisted Job stop reason",
		}
	}
}
