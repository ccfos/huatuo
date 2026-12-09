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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

var (
	// ErrInvalidRequest indicates that tracing parameters are inconsistent.
	ErrInvalidRequest = errors.New("node tracing: invalid request")
	// ErrEnvironmentUnsupported indicates that the requested tracing command cannot run on this node.
	ErrEnvironmentUnsupported = errors.New("node tracing: environment unsupported")
)

// Config contains Node-local tracing execution settings.
type Config struct {
	BinDir string
}

// StartRequest contains one on-demand tracing request.
type StartRequest struct {
	RequestID   string
	Duration    time.Duration
	Scope       observation.Scope
	ContainerID string
	Spec        tracingdomain.Spec
}

// Service validates tracing requests and delegates execution lifecycle to Manager.
type Service struct {
	manager        *operation.Manager
	config         Config
	maxStdoutBytes int
}

// NewService constructs the tracing protocol service.
func NewService(manager *operation.Manager, config *Config) (*Service, error) {
	if manager == nil {
		return nil, errors.New("create node tracing service: operation manager is required")
	}
	if config == nil || config.BinDir == "" {
		return nil, errors.New("create node tracing service: tracing binary directory is required")
	}
	return &Service{
		manager:        manager,
		config:         *config,
		maxStdoutBytes: maxStdoutBytes,
	}, nil
}

// Start validates the request and executable before registering a tracing operation.
func (s *Service) Start(
	_ context.Context,
	request *StartRequest,
) (operationSnapshot *operation.Operation, created bool, err error) {
	if err := validateRequest(request); err != nil {
		return nil, false, err
	}
	if existing, err := s.manager.GetByID(request.RequestID); err == nil {
		if existing.Kind == operation.KindTracing {
			return existing, false, nil
		}
		return nil, false, operation.ErrRequestIDConflict
	} else if !errors.Is(err, operation.ErrNotFound) {
		return nil, false, err
	}

	targetPath := filepath.Join(s.config.BinDir, request.Spec.Command)
	if err := validateExecutable(targetPath); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrEnvironmentUnsupported, err)
	}

	stdout := newLimitedOutputBuffer(s.maxStdoutBytes)
	process, err := executil.New(executil.Spec{
		Path: targetPath,
		Args: request.Spec.Args,
	}, executil.WithStdout(stdout))
	if err != nil {
		return nil, false, fmt.Errorf("%w: build tracing command process: %w", ErrInvalidRequest, err)
	}

	snapshot, created, err := s.manager.Start(operation.StartRequest{
		RequestID: request.RequestID,
		Kind:      operation.KindTracing,
		Executor:  newExecutor(process, stdout),
	})
	if err != nil || !created {
		_ = process.Close()
	}
	return snapshot, created, err
}

func validateRequest(request *StartRequest) error {
	if request == nil {
		return fmt.Errorf("%w: request is required", ErrInvalidRequest)
	}
	if err := observation.ValidateScope(request.Scope, request.ContainerID); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if err := request.Spec.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if request.Scope != observation.ScopeTypeHost {
		return fmt.Errorf(
			"%w: scope %q is not supported for tracing",
			ErrInvalidRequest,
			request.Scope,
		)
	}
	return nil
}

func validateExecutable(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("tracing command %q is unavailable: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("tracing command %q must not be a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("tracing command %q is not a regular file", path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("tracing command %q has no execute permission", path)
	}
	return nil
}
