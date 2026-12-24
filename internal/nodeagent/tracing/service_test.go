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
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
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

func writeExecutableScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatalf("Chmod(%q) error = %v", path, err)
	}
	return path
}

func waitForTerminal(t *testing.T, manager *operation.Manager, requestID string) *operation.Operation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, err := manager.GetByID(requestID)
		if err == nil && snapshot.Status == operation.StatusTerminal {
			return snapshot
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("operation %q did not reach terminal state", requestID)
	return nil
}

func TestNewServiceValidatesConfig(t *testing.T) {
	manager := newOperationManager(t)
	if _, err := NewService(nil, &Config{BinDir: t.TempDir()}); err == nil {
		t.Fatal("NewService(nil, ...) error = nil")
	}
	if _, err := NewService(manager, nil); err == nil {
		t.Fatal("NewService(manager, nil) error = nil")
	}
	if _, err := NewService(manager, &Config{}); err == nil {
		t.Fatal("NewService(manager, empty) error = nil")
	}
}

func TestStartExecutesCommandAndReturnsJSONResult(t *testing.T) {
	binDir := t.TempDir()
	// Echo the received arguments as JSON to verify direct exec without shell
	// and without injecting duration_seconds.
	writeExecutableScript(t, binDir, "echo-json", "#!/bin/sh\nprintf '{\"argc\":%d,\"arg1\":\"%s\",\"arg2\":\"%s\"}\\n' \"$#\" \"$1\" \"$2\"\n")

	manager := newOperationManager(t)
	service, err := NewService(manager, &Config{BinDir: binDir})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	request := StartRequest{
		RequestID: "job-json",
		Duration:  30 * time.Second,
		Scope:     observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{
			Command: "echo-json",
			Args:    []string{"--flag", "a;b"},
		},
	}
	snapshot, created, err := service.Start(t.Context(), &request)
	if err != nil || !created || snapshot == nil {
		t.Fatalf("Start() = (%+v, %t, %v)", snapshot, created, err)
	}

	terminal := waitForTerminal(t, manager, "job-json")
	if terminal.Terminal == nil || terminal.Terminal.Outcome != operation.OutcomeCompleted {
		t.Fatalf("terminal = %+v, want completed", terminal.Terminal)
	}
	want := `{"argc":2,"arg1":"--flag","arg2":"a;b"}`
	if string(terminal.Result) != want {
		t.Fatalf("terminal.Result = %q, want %q", terminal.Result, want)
	}
}

func TestStartFailsOnInvalidJSONAndTruncatedStdout(t *testing.T) {
	binDir := t.TempDir()
	writeExecutableScript(t, binDir, "bad-json", "#!/bin/sh\necho 'not json'\n")
	writeExecutableScript(t, binDir, "big-json", "#!/bin/sh\nprintf '{\"data\":\"%s\"}\\n' '12345678901234567890'\n")

	manager := newOperationManager(t)
	service, err := NewService(manager, &Config{BinDir: binDir})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	service.maxStdoutBytes = 16

	for _, tc := range []struct {
		id      string
		command string
	}{
		{id: "job-bad-json", command: "bad-json"},
		{id: "job-truncated", command: "big-json"},
	} {
		_, created, err := service.Start(t.Context(), &StartRequest{
			RequestID: tc.id,
			Duration:  30 * time.Second,
			Scope:     observation.ScopeTypeHost,
			Spec:      tracingdomain.Spec{Command: tc.command, Args: []string{}},
		})
		if err != nil || !created {
			t.Fatalf("Start(%s) = (%t, %v)", tc.id, created, err)
		}
		terminal := waitForTerminal(t, manager, tc.id)
		if terminal.Terminal == nil || terminal.Terminal.Outcome != operation.OutcomeFailed ||
			terminal.Terminal.Reason != operation.FailureReasonFinalizationFailed {
			t.Fatalf("terminal(%s) = %+v, want finalization_failed", tc.id, terminal.Terminal)
		}
		if len(terminal.Result) != 0 {
			t.Fatalf("terminal(%s).Result = %q, want empty", tc.id, terminal.Result)
		}
	}
}

func TestStartDiscardsStdoutOnNonZeroExitAndStop(t *testing.T) {
	binDir := t.TempDir()
	writeExecutableScript(t, binDir, "fail-cmd", "#!/bin/sh\necho '{\"ignored\":true}'\necho 'boom' >&2\nexit 2\n")
	writeExecutableScript(t, binDir, "sleep-cmd", "#!/bin/sh\necho '{\"partial\":true}'\nsleep 30\n")

	manager := newOperationManager(t)
	service, err := NewService(manager, &Config{BinDir: binDir})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}

	if _, created, err := service.Start(t.Context(), &StartRequest{
		RequestID: "job-nonzero",
		Duration:  30 * time.Second,
		Scope:     observation.ScopeTypeHost,
		Spec:      tracingdomain.Spec{Command: "fail-cmd", Args: []string{}},
	}); err != nil || !created {
		t.Fatalf("Start(fail-cmd) = (%t, %v)", created, err)
	}
	failed := waitForTerminal(t, manager, "job-nonzero")
	if failed.Terminal == nil || failed.Terminal.Outcome != operation.OutcomeFailed ||
		failed.Terminal.Reason != operation.FailureReasonExecutionFailed {
		t.Fatalf("failed terminal = %+v", failed.Terminal)
	}
	if len(failed.Result) != 0 {
		t.Fatalf("failed Result = %q, want empty", failed.Result)
	}

	if _, created, err := service.Start(t.Context(), &StartRequest{
		RequestID: "job-stop",
		Duration:  30 * time.Second,
		Scope:     observation.ScopeTypeHost,
		Spec:      tracingdomain.Spec{Command: "sleep-cmd", Args: []string{}},
	}); err != nil || !created {
		t.Fatalf("Start(sleep-cmd) = (%t, %v)", created, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := manager.GetByID("job-stop")
		if err == nil && snap.Status == operation.StatusRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := manager.StopByID("job-stop"); err != nil {
		t.Fatalf("StopByID() error = %v", err)
	}
	stopped := waitForTerminal(t, manager, "job-stop")
	if stopped.Terminal == nil || stopped.Terminal.Outcome != operation.OutcomeStopped {
		t.Fatalf("stopped terminal = %+v", stopped.Terminal)
	}
	if len(stopped.Result) != 0 {
		t.Fatalf("stopped Result = %q, want empty", stopped.Result)
	}
}

func TestExecutorIncludesStderrAndExcludesStdoutOnFailure(t *testing.T) {
	binDir := t.TempDir()
	script := writeExecutableScript(t, binDir, "fail-stderr", "#!/bin/sh\necho 'SECRET_STDOUT'\necho 'stderr-reason' >&2\nexit 1\n")
	stdout := newLimitedOutputBuffer(1024)
	process, err := executil.New(executil.Spec{Path: script}, executil.WithStdout(stdout))
	if err != nil {
		t.Fatalf("executil.New() error = %v", err)
	}
	exec := newExecutor(process, stdout)
	if err := exec.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	waitErr := exec.Wait()
	if waitErr == nil || !strings.Contains(waitErr.Error(), "stderr-reason") {
		t.Fatalf("Wait() error = %v, want stderr-reason", waitErr)
	}
	if strings.Contains(waitErr.Error(), "SECRET_STDOUT") {
		t.Fatalf("Wait() error leaked stdout: %v", waitErr)
	}
	if err := exec.Finalize(t.Context(), operation.FinalizeDiscard); err != nil {
		t.Fatalf("Finalize(Discard) error = %v", err)
	}
	if len(exec.Result()) != 0 {
		t.Fatalf("Result() = %q, want empty", exec.Result())
	}
}

func TestStartRejectsInvalidExecutableTargets(t *testing.T) {
	binDir := t.TempDir()
	realTarget := writeExecutableScript(t, t.TempDir(), "real-cmd", "#!/bin/sh\necho '{}'\n")
	if err := os.Symlink(realTarget, filepath.Join(binDir, "symlink-cmd")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "noexec-cmd"), []byte("#!/bin/sh\necho '{}'\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Mkdir(filepath.Join(binDir, "dir-cmd"), 0o700); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}

	service, err := NewService(newOperationManager(t), &Config{BinDir: binDir})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	for _, cmd := range []string{"missing-cmd", "symlink-cmd", "noexec-cmd", "dir-cmd"} {
		t.Run(cmd, func(t *testing.T) {
			_, created, err := service.Start(t.Context(), &StartRequest{
				RequestID: "job-" + cmd,
				Duration:  time.Minute,
				Scope:     observation.ScopeTypeHost,
				Spec:      tracingdomain.Spec{Command: cmd, Args: []string{}},
			})
			if !errors.Is(err, ErrEnvironmentUnsupported) || created {
				t.Fatalf("Start(%s) = (%t, %v), want ErrEnvironmentUnsupported", cmd, created, err)
			}
		})
	}
}

func TestStartRejectsUnsupportedScopeBeforeAvailability(t *testing.T) {
	service, err := NewService(newOperationManager(t), &Config{BinDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	_, _, err = service.Start(t.Context(), &StartRequest{
		RequestID:   "job-1",
		Duration:    time.Minute,
		Scope:       observation.ScopeTypeContainer,
		ContainerID: "container-1",
		Spec: tracingdomain.Spec{
			Command: "dropwatch",
			Args:    []string{},
		},
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Start() error = %v, want ErrInvalidRequest", err)
	}
}

func TestStartRejectsNilRequest(t *testing.T) {
	service, err := NewService(newOperationManager(t), &Config{BinDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	if _, _, err := service.Start(t.Context(), nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Start() error = %v, want ErrInvalidRequest", err)
	}
}
