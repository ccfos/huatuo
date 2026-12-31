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

package tracing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

func newOperationManager(t *testing.T) *operation.Manager {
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
			t.Errorf("Shutdown() error = %v", err)
		}
	})
	return manager
}

func newTestService(t *testing.T, names []string) *Service {
	t.Helper()
	dir := t.TempDir()
	//nolint:gosec // Executable fixtures are confined to a private test directory.
	if err := os.WriteFile(filepath.Join(dir, "dropwatch"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(newOperationManager(t), &Config{
		ToolBinDir:           dir,
		ToolstreamSocketPath: filepath.Join(dir, "output.sock"),
		LoadPolicy: func() Policy {
			return Policy{Tools: names}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestStartRejectsDisabledCLI(t *testing.T) {
	service := newTestService(t, nil)
	_, created, err := service.Start(t.Context(), &StartRequest{
		RequestID:        "job",
		ExecutionTimeout: time.Second,
		Scope:            observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{
			Cli:  "dropwatch",
			Args: []string{},
		},
	})
	if created || !errors.Is(err, ErrEnvironmentUnsupported) {
		t.Fatalf("Start() = %t,%v", created, err)
	}
}

func TestStartRejectsPerf(t *testing.T) {
	for _, tools := range [][]string{nil, {"perf"}, {"*"}} {
		service := newTestService(t, tools)
		_, created, err := service.Start(t.Context(), &StartRequest{
			RequestID:        "perf-job",
			ExecutionTimeout: time.Second,
			Scope:            observation.ScopeTypeHost,
			Spec: tracingdomain.Spec{
				Cli:  "perf",
				Args: []string{},
			},
		})
		if created || !errors.Is(err, ErrEnvironmentUnsupported) || !strings.Contains(err.Error(), "perf is not supported") {
			t.Errorf("Start(perf) with Tracing.Tools=%q: created=%t, err=%v", tools, created, err)
		}
	}
}

func TestStartRejectsContainerScope(t *testing.T) {
	service := newTestService(t, []string{"dropwatch"})
	_, created, err := service.Start(t.Context(), &StartRequest{
		RequestID:        "job",
		ExecutionTimeout: time.Second,
		Scope:            observation.ScopeTypeContainer,
		ContainerID:      "container",
		Spec: tracingdomain.Spec{
			Cli:  "dropwatch",
			Args: []string{},
		},
	})
	if created || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("container scope accepted: %t, %v", created, err)
	}
}

func TestStartUsesToolExitStatus(t *testing.T) {
	service := newTestService(t, []string{"dropwatch"})
	snapshot, created, err := service.Start(t.Context(), &StartRequest{
		RequestID:        "job",
		ExecutionTimeout: time.Second,
		Scope:            observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{
			Cli:  "dropwatch",
			Args: []string{},
		},
	})
	if !created || err != nil {
		t.Fatalf("Start() = %t,%v", created, err)
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for snapshot.Status != operation.StatusTerminal {
		select {
		case <-ticker.C:
			snapshot, err = service.manager.GetByID("job")
			if err != nil {
				t.Fatal(err)
			}
		case <-deadline.C:
			t.Fatal("CLI did not finish")
		}
	}
	if snapshot.Terminal.Outcome != operation.OutcomeCompleted {
		t.Fatalf("successful CLI did not complete: %+v", snapshot)
	}
}

func TestManagedArgumentsCannotOverrideNode(t *testing.T) {
	service := newTestService(t, []string{"dropwatch"})
	for _, args := range [][]string{{"--tracer-started-timestamp=2026-01-01T00:00:00Z"}, {"--tracer-started-timestamp", "2026-01-01T00:00:00Z"}, {"--tracer-type=event"}, {"--tracer-type", "autotracing"}, {"--output-sync-mode=async"}, {"--output-sync-mode", "async"}, {"--"}, {"--output-format=text"}, {"--output-path=/tmp/other"}, {"--bpf-path", "/tmp/other"}, {"--bpf-path-dir=/tmp"}, {"--config=/tmp/other"}, {"--container-id", "abc"}, {"--container-id=abc"}, {"--log-file", "run.log"}, {"--log-size=1"}, {"--version"}, {"help"}, {"h"}, {"--h=true"}, {"--v"}, {"-o", "/tmp/other"}} {
		_, _, err := service.Start(t.Context(), &StartRequest{
			RequestID:        "job",
			ExecutionTimeout: time.Second,
			Scope:            observation.ScopeTypeHost,
			Spec: tracingdomain.Spec{
				Cli:  "dropwatch",
				Args: args,
			},
		})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("Start(%v) error = %v", args, err)
		}
	}
	if _, err := service.manager.GetByID("job"); !errors.Is(err, operation.ErrNotFound) {
		t.Fatalf("rejected request registered an operation: %v", err)
	}
	if _, _, err := service.Start(t.Context(), nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil request: %v", err)
	}
}

func TestBuildCommandPassesThroughToolArguments(t *testing.T) {
	service := newTestService(t, []string{"*"})
	for _, name := range []string{"tcpshark", "custom-tool"} {
		path := filepath.Join(service.config.ToolBinDir, name)
		//nolint:gosec // Executable fixtures are confined to a private test directory.
		if err := os.WriteFile(path, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{nil, {"--with-dropwatch"}, {"--with-dropwatch=false", "--filter", "tcp port 80"}} {
			cmd, err := service.buildCommand(&StartRequest{RequestID: "task", Spec: tracingdomain.Spec{Cli: name, Args: args}})
			if err != nil {
				t.Fatal(err)
			}
			want := append([]string{"--tracer-type", "tracing", "--output-sync-mode", "sync", "--output-format", "stream", "--output-path", service.config.ToolstreamSocketPath, "--tracer-task-id", "task"}, args...)
			if cmd.Path != path || !slices.Equal(cmd.Args, want) {
				t.Fatalf("buildCommand(%s,%q) = %+v, want %s %q", name, args, cmd, path, want)
			}
		}
	}
}

func TestPolicyAdmission(t *testing.T) {
	for _, tc := range []struct {
		names          []string
		valid, allowed bool
	}{
		{nil, true, false},
		{[]string{"Dropwatch"}, true, false},
		{[]string{"dropwatch"}, true, true},
		{[]string{"*"}, true, true},
		{[]string{"dropwatch", "*"}, false, false},
		{[]string{"../dropwatch"}, false, false},
	} {
		p := Policy{Tools: tc.names}
		if err := p.Validate(); (err == nil) != tc.valid {
			t.Errorf("Validate(%v) = %v", tc.names, err)
		}
		if !tc.valid {
			continue
		}
		if err := p.CheckTool("dropwatch"); (err == nil) != tc.allowed {
			t.Errorf("CheckTool(dropwatch) with %v = %v, want allowed=%t", tc.names, err, tc.allowed)
		}
	}
}

func TestStartResolvesAcceptedRequestAfterToolsChange(t *testing.T) {
	service := newTestService(t, []string{"dropwatch"})
	request := &StartRequest{
		RequestID: "existing", ExecutionTimeout: time.Second, Scope: observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{Cli: "dropwatch", Args: []string{}},
	}
	if _, created, err := service.Start(t.Context(), request); !created || err != nil {
		t.Fatalf("first Start() = %t, %v", created, err)
	}
	service.config.LoadPolicy = func() Policy { return Policy{} }
	if _, created, err := service.Start(t.Context(), request); created || err != nil {
		t.Fatalf("repeated Start() = %t, %v", created, err)
	}
	request.RequestID = "new"
	if _, created, err := service.Start(t.Context(), request); created || !errors.Is(err, ErrEnvironmentUnsupported) {
		t.Fatalf("new Start() = %t, %v", created, err)
	}
}
