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
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
	tracingService, err := nodetracing.NewService(manager, &nodetracing.Config{
		ToolBinDir:           directory,
		ToolstreamSocketPath: socketPath,
		LoadPolicy:           func() nodetracing.Policy { return nodetracing.Policy{} },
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

func TestNodeOperationRequestIDRoundTrip(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)
	client, err := nodeapi.NewClientWithResponses(startNodeAPIServer(t, handler),
		nodeapi.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Bearer node-secret")
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}

	body := nodeapi.StartOperationJSONRequestBody{
		ExecutionTimeoutSeconds: 60,
		Scope:                   apiv1.ObservationScopeHost,
		Kind:                    nodeapi.OperationKindProfiling,
	}
	language := nodeapi.ProfilingLanguageGo
	spec := nodeapi.ProfilingOperationSpec{
		DurationSeconds: 30,
		Type:            nodeapi.ProfilingTypeCPU,
		Language:        &language,
		Mode:            nodeapi.ProfilingModeOnCPU,
	}
	if err := body.Spec.FromProfilingOperationSpec(spec); err != nil {
		t.Fatalf("set profiling spec: %v", err)
	}

	for _, id := range []string{"nightly/12", "d00000000/0000000010"} {
		body.RequestID = id
		rejected, err := client.StartOperationWithResponse(t.Context(), body)
		if err != nil {
			t.Fatal(err)
		}
		if rejected.JSON400 == nil || rejected.JSON400.Error.Code != apiv1.ErrorCodeInvalidRequest {
			t.Fatalf("start %q: HTTP %d %s, want 400 invalid_request", id, rejected.StatusCode(), rejected.Body)
		}
		if _, err := handler.operationManager.GetByID(id); !errors.Is(err, operation.ErrNotFound) {
			t.Fatalf("lookup of rejected ID %q: got %v, want ErrNotFound", id, err)
		}
	}

	const id = "0000000000000000000g"
	body.RequestID = id
	created, err := client.StartOperationWithResponse(t.Context(), body)
	if err != nil {
		t.Fatal(err)
	}
	if created.JSON202 == nil || created.JSON202.Data.RequestID != id {
		t.Fatalf("start %q: HTTP %d %s, want 202 with the same ID", id, created.StatusCode(), created.Body)
	}

	replayed, err := client.StartOperationWithResponse(t.Context(), body)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.JSON200 == nil || replayed.JSON200.Data.RequestID != id {
		t.Fatalf("repeat start %q: HTTP %d %s, want 200 with the same ID", id, replayed.StatusCode(), replayed.Body)
	}

	found, err := client.GetOperationWithResponse(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if found.JSON200 == nil || found.JSON200.Data.RequestID != id {
		t.Fatalf("get %q: HTTP %d %s, want 200 with the same ID", id, found.StatusCode(), found.Body)
	}

	stopped, err := client.StopOperationWithResponse(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture process may have already exited when the stop arrives.
	snapshot := stopped.JSON202
	if snapshot == nil {
		snapshot = stopped.JSON200
	}
	if snapshot == nil || snapshot.Data.RequestID != id {
		t.Fatalf("stop %q: HTTP %d %s, want 200 or 202 with the same ID", id, stopped.StatusCode(), stopped.Body)
	}
}

func TestStartOperationTracingRejectsDisabledCLI(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)
	body := &nodeapi.StartOperationJSONRequestBody{
		RequestID:               "d0000000000000000010",
		ExecutionTimeoutSeconds: 60,
		Scope:                   apiv1.ObservationScopeHost,
		Kind:                    nodeapi.OperationKindTracing,
	}
	if err := body.Spec.FromTracingOperationSpec(nodeapi.TracingOperationSpec{
		Cli:  "dropwatch",
		Args: []string{},
	}); err != nil {
		t.Fatalf("set tracing spec: %v", err)
	}
	_, err := handler.StartOperation(t.Context(), nodeapi.StartOperationRequestObject{Body: body})
	var apiErr *response.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != nodeapi.ErrorCodeExecutionEnvironmentUnsupported {
		t.Fatalf("StartOperation() error = %v", err)
	}
}

func TestStartOperationRejectsReservedRequestID(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)
	for _, kind := range []nodeapi.OperationKind{nodeapi.OperationKindProfiling, nodeapi.OperationKindTracing} {
		_, err := handler.StartOperation(t.Context(), nodeapi.StartOperationRequestObject{
			Body: &nodeapi.StartOperationJSONRequestBody{Kind: kind, RequestID: "all", ExecutionTimeoutSeconds: 60},
		})
		var apiErr *response.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != apiv1.ErrorCodeInvalidRequest || !strings.Contains(apiErr.Message, "request_id") {
			t.Fatalf("StartOperation(%s) error = %v", kind, err)
		}
	}
	if _, err := handler.operationManager.GetByID("all"); !errors.Is(err, operation.ErrNotFound) {
		t.Fatalf("GetByID after rejection: %v", err)
	}
}

func TestStartOperationRejectsDurationOverflow(t *testing.T) {
	handler := newTestNodeAPIHandler(t, time.Second)
	_, err := handler.StartOperation(t.Context(), nodeapi.StartOperationRequestObject{
		Body: &nodeapi.StartOperationJSONRequestBody{
			RequestID:               "d0000000000000000010",
			Kind:                    nodeapi.OperationKindProfiling,
			ExecutionTimeoutSeconds: int64(^uint64(0) >> 1),
		},
	})
	var apiErr *response.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != apiv1.ErrorCodeInvalidRequest {
		t.Fatalf("StartOperation() error = %v", err)
	}
}

func TestOperationResponseMapsFailureReason(t *testing.T) {
	payload := operationResponse(&operation.Operation{
		RequestID: "d0000000000000000010",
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
