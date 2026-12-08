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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

func TestServiceDiscoveryAndExecution(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeScript := func(name, body string, mode os.FileMode) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil || os.Chmod(p, mode) != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	writeScript("ok", "#!/bin/sh\nprintf '{\"v\":\"<tag>\"}'\n", 0o755)
	writeScript("large", "#!/bin/sh\nprintf '{\"a\":\"01234567890123456789\"}'\n", 0o755)
	writeScript("invalid", "#!/bin/sh\nprintf '{} {}'\n", 0o755)
	writeScript("writable", "#!/bin/sh\necho '{}'\n", 0o775)
	if err := os.Symlink(filepath.Join(dir, "ok"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	manager, err := operation.NewManager(operation.Config{
		MaxConcurrent: 2,
		Lifecycle:     operation.LifecyclePolicy{LaunchTimeout: time.Second, StopGracePeriod: time.Second, FinalizationTimeout: time.Second, TerminalRetentionPeriod: time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	service, err := NewService(manager, &Config{BinDir: dir, OutputLimitBytes: 16})
	if err != nil {
		t.Fatal(err)
	}
	if cmds, err := service.Commands(); err != nil || !slices.Equal(cmds, []string{"invalid", "large", "ok"}) {
		t.Fatalf("Commands() = (%v, %v)", cmds, err)
	}
	if _, _, err := service.Start(t.Context(), nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Start(nil) = %v, want ErrInvalidRequest", err)
	}
	if _, _, err := service.Start(t.Context(), &StartRequest{RequestID: "bad-link", Spec: tracingdomain.Spec{Command: "link", Args: []string{}}}); !errors.Is(err, ErrEnvironmentUnsupported) {
		t.Fatalf("Start(symlink) = %v, want ErrEnvironmentUnsupported", err)
	}

	for _, tc := range []struct {
		cmd  string
		want operation.Outcome
	}{{"ok", operation.OutcomeCompleted}, {"large", operation.OutcomeFailed}, {"invalid", operation.OutcomeFailed}} {
		if _, _, err := service.Start(t.Context(), &StartRequest{RequestID: tc.cmd, Spec: tracingdomain.Spec{Command: tc.cmd, Args: []string{}}}); err != nil {
			t.Fatalf("Start(%s) = %v", tc.cmd, err)
		}
		var op *operation.Operation
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if cur, err := manager.GetByID(tc.cmd); err == nil && cur.Status == operation.StatusTerminal {
				op = cur
				break
			}
		}
		if op == nil || op.Terminal.Outcome != tc.want {
			t.Fatalf("%s: op = %+v, want %s", tc.cmd, op, tc.want)
		}
		if tc.want == operation.OutcomeCompleted {
			var decoded map[string]string
			if err := json.Unmarshal(op.Result, &decoded); err != nil || decoded["v"] != "<tag>" {
				t.Fatalf("result = %s, err = %v", op.Result, err)
			}
		} else if op.Result != nil {
			t.Fatalf("%s must not publish result: %q", tc.cmd, op.Result)
		}
	}
}
