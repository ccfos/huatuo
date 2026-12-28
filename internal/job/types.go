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
	"bytes"
	"encoding/json"
	"time"

	"github.com/ccfos/huatuo/pkg/observation"
)

// Kind identifies the service that owns a persistent Job.
type Kind string

const (
	KindProfiling Kind = "profiling"
	KindTracing   Kind = "tracing"
)

// Status identifies a user-facing persistent Job state.
type Status string

const (
	StatusPending  Status = "pending"
	StatusRunning  Status = "running"
	StatusStopping Status = "stopping"
	StatusTerminal Status = "terminal"
)

// Outcome identifies the result of a terminal Job.
type Outcome string

const (
	OutcomeCompleted Outcome = "completed"
	OutcomeFailed    Outcome = "failed"
	OutcomeStopped   Outcome = "stopped"
	OutcomeUnknown   Outcome = "unknown"
)

// FailureReason classifies a failed Job independently of Node errors.
type FailureReason string

const (
	FailureReasonExecutionStartFailed      FailureReason = "execution_start_failed"
	FailureReasonExecutionCapacityExceeded FailureReason = "execution_capacity_exceeded"
	FailureReasonStartTimeout              FailureReason = "start_timeout"
	FailureReasonExecutionFailed           FailureReason = "execution_failed"
	FailureReasonExecutionTimedOut         FailureReason = "execution_timed_out"
	FailureReasonStopTimeout               FailureReason = "stop_timeout"
	FailureReasonNodeUnavailable           FailureReason = "node_unavailable"
	FailureReasonOperationLost             FailureReason = "operation_lost"
	FailureReasonInvalidNodeRequest        FailureReason = "invalid_node_request"
	FailureReasonProtocolError             FailureReason = "protocol_error"
)

// StopReason records the owner and cause of asynchronous Node termination.
type StopReason string

const (
	StopReasonUser StopReason = "user_requested"
	// StopReasonNode preserves an observed node-owned stop until its terminal result.
	StopReasonNode             StopReason = "node_requested"
	StopReasonStartTimeout     StopReason = "start_timeout"
	StopReasonExecutionTimeout StopReason = "execution_timeout"
)

// TerminalResult is the stable result of a terminal Job.
type TerminalResult struct {
	Outcome Outcome       `json:"outcome"`
	Reason  FailureReason `json:"reason,omitempty"`
	Message string        `json:"message,omitempty"`
}

// Spec is an immutable serialized request owned by its business service.
type Spec = json.RawMessage

// ExecutionRequest carries only the data required to start a Node operation.
type ExecutionRequest struct {
	RequestID        string
	Hostname         string
	Kind             Kind
	Scope            observation.Scope
	ContainerID      string
	ExecutionTimeout time.Duration
	Spec             json.RawMessage
}

// OperationSnapshot isolates persistent supervision from the Node wire protocol.
type OperationSnapshot struct {
	RequestID  string
	Kind       Kind
	Status     Status
	Terminal   *TerminalResult
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// Job is the persistent Apiserver lifecycle for one Node request ID.
type Job struct {
	ID               string
	Kind             Kind
	Subtype          string
	UserID           string
	Hostname         string
	ExecutionTimeout time.Duration
	Scope            observation.Scope
	ContainerID      string
	Spec             Spec

	Status    Status
	Terminal  *TerminalResult
	CreatedAt time.Time
	UpdatedAt time.Time
	StartedAt time.Time
	EndedAt   time.Time

	PendingDeadline         time.Time
	ExecutionDeadline       time.Time
	NodeUnavailableDeadline time.Time
	StopDeadline            time.Time
	StopReason              StopReason

	revision int64
}

// CreateRequest contains one independently created user request.
type CreateRequest struct {
	Kind             Kind
	Subtype          string
	UserID           string
	Hostname         string
	ExecutionTimeout time.Duration
	Scope            observation.Scope
	ContainerID      string
	Spec             Spec
}

// Query filters persistent Jobs through derived storage indexes.
type Query struct {
	ID          string
	UserID      string
	IsAdmin     bool
	ContainerID string
	Hostname    string
	Statuses    []Status
	Kinds       []Kind
	Subtypes    []string
	Sort        string
	Limit       int
	Offset      int
	// lastReadID resumes ID-ascending pagination after the previous batch.
	// Empty starts from the beginning; the referenced record is excluded.
	lastReadID string
}

// Page contains one Job page and whether another page is available.
type Page struct {
	Items   []*Job
	HasMore bool
}

func cloneJob(source *Job) *Job {
	if source == nil {
		return nil
	}
	cloned := *source
	cloned.Spec = bytes.Clone(source.Spec)
	if source.Terminal != nil {
		terminal := *source.Terminal
		cloned.Terminal = &terminal
	}
	return &cloned
}

func isTerminal(status Status) bool {
	return status == StatusTerminal
}
