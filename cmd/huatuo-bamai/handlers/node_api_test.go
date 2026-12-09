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

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	nodeprofiling "github.com/ccfos/huatuo/internal/nodeagent/profiling"
	nodetracing "github.com/ccfos/huatuo/internal/nodeagent/tracing"
)

func newTestOperationManager(t *testing.T) *operation.Manager {
	t.Helper()
	manager, err := operation.NewManager(operation.Config{
		MaxConcurrent: 1,
		Lifecycle: operation.LifecyclePolicy{
			LaunchTimeout:           time.Second,
			StopGracePeriod:         time.Second,
			FinalizationTimeout:     time.Second,
			TerminalRetentionPeriod: time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("operation.NewManager() error = %v", err)
	}
	t.Cleanup(func() {
		if err := manager.Shutdown(context.Background()); err != nil {
			t.Errorf("operation.Manager.Shutdown() error = %v", err)
		}
	})
	return manager
}

func newTestNodeServices(
	t *testing.T,
	manager *operation.Manager,
) (*nodeprofiling.Service, *nodetracing.Service) {
	t.Helper()
	directory := t.TempDir()
	profilerPath := filepath.Join(directory, "profiler")
	if err := os.WriteFile(profilerPath, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() profiler error = %v", err)
	}
	if err := os.Chmod(profilerPath, 0o700); err != nil {
		t.Fatalf("Chmod() profiler error = %v", err)
	}
	socketPath := filepath.Join(directory, "toolstream.sock")
	profilingService, err := nodeprofiling.NewService(manager, &nodeprofiling.Config{
		ToolBinDir:              directory,
		BPFObjDir:               directory,
		ToolstreamSocketPath:    socketPath,
		AggregationInterval:     time.Second,
		MaxConcurrentProcesses:  1,
		CommandOutputLimitBytes: 1024,
	})
	if err != nil {
		t.Fatalf("profiling.NewService() error = %v", err)
	}
	tracingDir := filepath.Join(directory, "tracing")
	if err := os.MkdirAll(tracingDir, 0o700); err != nil {
		t.Fatalf("MkdirAll() tracing dir error = %v", err)
	}
	tracingCmdPath := filepath.Join(tracingDir, "dropwatch")
	if err := os.WriteFile(tracingCmdPath, []byte("#!/bin/sh\necho '{\"ok\":true}'\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() tracing cmd error = %v", err)
	}
	if err := os.Chmod(tracingCmdPath, 0o700); err != nil {
		t.Fatalf("Chmod() tracing cmd error = %v", err)
	}
	tracingService, err := nodetracing.NewService(manager, &nodetracing.Config{
		BinDir: tracingDir,
	})
	if err != nil {
		t.Fatalf("tracing.NewService() error = %v", err)
	}
	return profilingService, tracingService
}

func newTestNodeAPIHandler(t *testing.T, keepAliveInterval time.Duration) *NodeAPIHandler {
	t.Helper()
	manager := newTestOperationManager(t)
	profilingService, tracingService := newTestNodeServices(t, manager)
	handler, err := NewNodeAPIHandler(&NodeAPIHandlerOptions{
		OperationManager:             manager,
		ProfilingService:             profilingService,
		TracingService:               tracingService,
		CloudEventsService:           newTestCloudEventsService(t, 1),
		EventStreamKeepAliveInterval: keepAliveInterval,
	})
	if err != nil {
		t.Fatalf("NewNodeAPIHandler() error = %v", err)
	}
	return handler
}

func TestNewNodeAPIHandlerRequiresDependencies(t *testing.T) {
	manager := newTestOperationManager(t)
	profilingService, tracingService := newTestNodeServices(t, manager)
	cloudEventsService := newTestCloudEventsService(t, 1)
	tests := []struct {
		name    string
		options *NodeAPIHandlerOptions
	}{
		{name: "missing options"},
		{
			name: "missing operation manager",
			options: &NodeAPIHandlerOptions{
				ProfilingService:             profilingService,
				TracingService:               tracingService,
				CloudEventsService:           cloudEventsService,
				EventStreamKeepAliveInterval: time.Second,
			},
		},
		{
			name: "missing profiling service",
			options: &NodeAPIHandlerOptions{
				OperationManager:             manager,
				TracingService:               tracingService,
				CloudEventsService:           cloudEventsService,
				EventStreamKeepAliveInterval: time.Second,
			},
		},
		{
			name: "missing tracing service",
			options: &NodeAPIHandlerOptions{
				OperationManager:             manager,
				ProfilingService:             profilingService,
				CloudEventsService:           cloudEventsService,
				EventStreamKeepAliveInterval: time.Second,
			},
		},
		{
			name: "missing cloud events service",
			options: &NodeAPIHandlerOptions{
				OperationManager:             manager,
				ProfilingService:             profilingService,
				TracingService:               tracingService,
				EventStreamKeepAliveInterval: time.Second,
			},
		},
		{
			name: "invalid keepalive interval",
			options: &NodeAPIHandlerOptions{
				OperationManager:   manager,
				ProfilingService:   profilingService,
				TracingService:     tracingService,
				CloudEventsService: cloudEventsService,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewNodeAPIHandler(tt.options); err == nil {
				t.Fatal("NewNodeAPIHandler() error = nil")
			}
		})
	}
}

func TestStartOperationReturnsAcceptedOnlyForNewOperation(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)
	body := &nodeapi.StartOperationJSONRequestBody{
		RequestID:       "job-1",
		DurationSeconds: 60,
		Scope:           apiv1.ObservationScopeHost,
		Kind:            nodeapi.OperationKindProfiling,
	}
	language := nodeapi.ProfilingLanguageGo
	spec := nodeapi.ProfilingOperationSpec{
		Type:     nodeapi.ProfilingTypeCPU,
		Language: &language,
		Mode:     nodeapi.ProfilingModeOnCPU,
	}
	if err := body.Spec.FromProfilingOperationSpec(spec); err != nil {
		t.Fatalf("set profiling spec: %v", err)
	}

	got, err := handler.StartOperation(
		t.Context(),
		nodeapi.StartOperationRequestObject{Body: body},
	)
	if err != nil {
		t.Fatalf("StartOperation() error = %v", err)
	}
	if _, ok := got.(nodeapi.StartOperation202JSONResponse); !ok {
		t.Fatalf("StartOperation() response type = %T, want HTTP 202", got)
	}
	got, err = handler.StartOperation(
		t.Context(),
		nodeapi.StartOperationRequestObject{Body: body},
	)
	if err != nil {
		t.Fatalf("idempotent StartOperation() error = %v", err)
	}
	if _, ok := got.(nodeapi.StartOperation200JSONResponse); !ok {
		t.Fatalf("idempotent StartOperation() response type = %T, want HTTP 200", got)
	}
}

func TestStartOperationTracingExecutesAndRejectsMissingCommand(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)

	missing := &nodeapi.StartOperationJSONRequestBody{
		RequestID:       "job-missing",
		DurationSeconds: 60,
		Scope:           apiv1.ObservationScopeHost,
		Kind:            nodeapi.OperationKindTracing,
	}
	if err := missing.Spec.FromTracingOperationSpec(nodeapi.TracingOperationSpec{
		Command: "missing-cmd",
		Args:    []string{},
	}); err != nil {
		t.Fatalf("set tracing spec: %v", err)
	}
	_, err := handler.StartOperation(t.Context(), nodeapi.StartOperationRequestObject{Body: missing})
	var apiErr *response.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != nodeapi.ErrorCodeExecutionEnvironmentUnsupported {
		t.Fatalf("StartOperation(missing) error = %v, want execution_environment_unsupported", err)
	}

	valid := &nodeapi.StartOperationJSONRequestBody{
		RequestID:       "job-tracing",
		DurationSeconds: 60,
		Scope:           apiv1.ObservationScopeHost,
		Kind:            nodeapi.OperationKindTracing,
	}
	if err := valid.Spec.FromTracingOperationSpec(nodeapi.TracingOperationSpec{
		Command: "dropwatch",
		Args:    []string{},
	}); err != nil {
		t.Fatalf("set tracing spec: %v", err)
	}
	got, err := handler.StartOperation(t.Context(), nodeapi.StartOperationRequestObject{Body: valid})
	if err != nil {
		t.Fatalf("StartOperation(valid) error = %v", err)
	}
	if _, ok := got.(nodeapi.StartOperation202JSONResponse); !ok {
		t.Fatalf("StartOperation(valid) response type = %T, want HTTP 202", got)
	}
}

func TestStartOperationRejectsDurationOverflow(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)
	_, err := handler.StartOperation(t.Context(), nodeapi.StartOperationRequestObject{
		Body: &nodeapi.StartOperationJSONRequestBody{
			Kind:            nodeapi.OperationKindProfiling,
			DurationSeconds: int64(^uint64(0) >> 1),
		},
	})
	var apiErr *response.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != apiv1.ErrorCodeInvalidRequest {
		t.Fatalf("StartOperation() error = %v", err)
	}
}

func TestOperationResponseMapsFailureReason(t *testing.T) {
	payload := operationResponse(&operation.Operation{
		RequestID: "job-1",
		Kind:      operation.KindProfiling,
		Status:    operation.StatusTerminal,
		Terminal: &operation.TerminalResult{
			Outcome: operation.OutcomeFailed,
			Reason:  operation.FailureReasonFinalizationTimeout,
			Message: "result stream timed out",
		},
		CreatedAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
	})
	if payload.Data.Status != nodeapi.OperationStatusTerminal || payload.Data.Terminal == nil ||
		payload.Data.Terminal.Outcome != nodeapi.OperationOutcomeFailed ||
		payload.Data.Terminal.Reason == nil ||
		*payload.Data.Terminal.Reason != string(operation.FailureReasonFinalizationTimeout) {
		t.Fatalf("operationResponse() = %+v", payload.Data)
	}

	tracingCompleted := operationResponse(&operation.Operation{
		RequestID: "job-tracing",
		Kind:      operation.KindTracing,
		Status:    operation.StatusTerminal,
		Terminal:  &operation.TerminalResult{Outcome: operation.OutcomeCompleted},
		Result:    json.RawMessage(`{"ok":true}`),
		CreatedAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
	})
	if string(tracingCompleted.Data.Result) != `{"ok":true}` {
		t.Fatalf("tracingCompleted.Data.Result = %q, want %q", tracingCompleted.Data.Result, `{"ok":true}`)
	}

	tracingFailed := operationResponse(&operation.Operation{
		RequestID: "job-tracing-failed",
		Kind:      operation.KindTracing,
		Status:    operation.StatusTerminal,
		Terminal:  &operation.TerminalResult{Outcome: operation.OutcomeFailed, Reason: operation.FailureReasonExecutionFailed},
		Result:    json.RawMessage(`{"ignored":true}`),
		CreatedAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
	})
	if len(tracingFailed.Data.Result) != 0 {
		t.Fatalf("tracingFailed.Data.Result = %q, want empty", tracingFailed.Data.Result)
	}
}

func TestSecondsDurationRejectsNonPositive(t *testing.T) {
	// The node OpenAPI spec declares duration_seconds: minimum 1; the
	// handler must enforce it because the generated strict server does
	// not check body schema constraints.
	for _, bad := range []int64{0, -1, -3600} {
		if _, err := secondsDuration(bad); err == nil {
			t.Fatalf("secondsDuration(%d) error = nil, want rejection", bad)
		}
	}
}

func TestSecondsDurationRejectsOverflow(t *testing.T) {
	if _, err := secondsDuration(int64(^uint64(0) >> 1)); err == nil {
		t.Fatal("secondsDuration(MaxInt64) error = nil")
	}
}
