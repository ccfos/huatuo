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

// Package tracing implements the Node on-demand tracing service boundary.
package tracing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

var (
	// ErrInvalidRequest indicates malformed business or scope parameters.
	ErrInvalidRequest = errors.New("node tracing: invalid request")
	// ErrEnvironmentUnsupported indicates that admission or a tool requirement failed.
	ErrEnvironmentUnsupported = errors.New("node tracing: execution unavailable")
)

// Config contains resolved process dependencies, not a second set of defaults.
type Config struct {
	ToolBinDir           string
	ToolstreamSocketPath string
	LoadPolicy           func() Policy
}

// StartRequest describes a CLI and its independently enforced execution budget.
type StartRequest struct {
	RequestID        string             `json:"request_id"`
	ExecutionTimeout time.Duration      `json:"execution_timeout"`
	Scope            observation.Scope  `json:"scope"`
	ContainerID      string             `json:"container_id"`
	Spec             tracingdomain.Spec `json:"spec"`
}

// Service owns node-local CLI admission and command construction.
type Service struct {
	manager *operation.Manager
	config  Config
}

func NewService(manager *operation.Manager, config *Config) (*Service, error) {
	if manager == nil || config == nil || config.LoadPolicy == nil || config.ToolBinDir == "" || config.ToolstreamSocketPath == "" {
		return nil, errors.New("create node tracing service: manager, toolstream socket, tool directory and policy source are required")
	}
	return &Service{
		manager: manager,
		config:  *config,
	}, nil
}

func (s *Service) Start(ctx context.Context, request *StartRequest) (*operation.Operation, bool, error) {
	if err := validateRequest(request); err != nil {
		return nil, false, err
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, false, fmt.Errorf("encode CLI request identity: %w", err)
	}
	fingerprint := sha256.Sum256(encoded)
	if existing, err := s.manager.Resolve(request.RequestID, operation.KindTracing, fingerprint); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, operation.ErrNotFound) {
		return nil, false, err
	}
	policy := s.config.LoadPolicy()
	if err := policy.Validate(); err != nil {
		return nil, false, fmt.Errorf("%w: invalid node CLI policy: %w", ErrEnvironmentUnsupported, err)
	}
	if err := policy.CheckTool(request.Spec.Cli); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrEnvironmentUnsupported, err)
	}

	command, err := s.buildCommand(request)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	process, err := executil.New(command)
	if err != nil {
		return nil, false, fmt.Errorf("%w: create CLI process: %w", ErrInvalidRequest, err)
	}
	return s.manager.Start(&operation.StartRequest{
		RequestID:          request.RequestID,
		Kind:               operation.KindTracing,
		RequestFingerprint: fingerprint,
		ExecutionTimeout:   request.ExecutionTimeout,
		Executor:           &nodeagent.Process{Command: process},
	})
}

func validateRequest(request *StartRequest) error {
	if request == nil || request.RequestID == "" || request.ExecutionTimeout <= 0 {
		return fmt.Errorf("%w: request, identity and positive execution timeout are required", ErrInvalidRequest)
	}
	if err := observation.ValidateScope(request.Scope, request.ContainerID); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if request.Scope != observation.ScopeTypeHost {
		return fmt.Errorf("%w: CLI tracing currently supports only host scope", ErrInvalidRequest)
	}
	if err := request.Spec.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return nil
}

func (s *Service) buildCommand(request *StartRequest) (executil.Spec, error) {
	if err := validateToolArgs(request.Spec.Args); err != nil {
		return executil.Spec{}, err
	}
	path, err := resolveToolExecutable(s.config.ToolBinDir, request.Spec.Cli)
	if err != nil {
		return executil.Spec{}, err
	}
	args := []string{
		"--tracer-type", types.TracerRunTypeTracing,
		"--" + toolcli.SyncModeFlagName, "sync",
		"--" + toolcli.FormatFlag, string(output.Stream),
		"--" + toolcli.PathFlag, s.config.ToolstreamSocketPath,
		"--tracer-task-id", request.RequestID,
	}
	return executil.Spec{
		Path: path,
		Args: append(args, request.Spec.Args...),
	}, nil
}

func validateToolArgs(args []string) error {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(arg, "=")
		if name == "--" || !strings.HasPrefix(name, "--") {
			return fmt.Errorf("%w: short flags are not accepted in managed CLI arguments", ErrInvalidRequest)
		}
		switch name {
		case "--" + toolcli.SyncModeFlagName, "--output", "--" + toolcli.FormatFlag, "--" + toolcli.PathFlag, "--output-storage", "--output-file",
			"--tracer-task-id", "--tracer-type", "--tracer-started-timestamp", "--container-id", "--pid",
			"--bpf-path", "--bpf-dir", "--bpf-path-dir", "--tool-path", "--config", "--config-dir",
			"--" + toolcli.LogFileFlagName, "--" + toolcli.LogSizeFlagName, "--pprof-addr", "--enable-pprof", "--tui":
			return fmt.Errorf("%w: argument %s is managed by the node", ErrInvalidRequest, name)
		}
	}
	return nil
}

func resolveToolExecutable(dir, name string) (string, error) {
	binary := filepath.Join(dir, name)
	resolved, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return "", fmt.Errorf("%w: resolve CLI %q: %w", ErrEnvironmentUnsupported, name, err)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("%w: resolve tool directory: %w", ErrEnvironmentUnsupported, err)
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: CLI escapes the tool directory", ErrEnvironmentUnsupported)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%w: CLI %q must be an executable regular file", ErrEnvironmentUnsupported, name)
	}
	return resolved, nil
}
