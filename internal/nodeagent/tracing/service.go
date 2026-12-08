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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unicode/utf8"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

const defaultOutputLimitBytes = 64 << 10

var (
	// ErrInvalidRequest indicates that tracing parameters are inconsistent.
	ErrInvalidRequest = errors.New("node tracing: invalid request")
	// ErrEnvironmentUnsupported indicates that a node prerequisite is missing.
	ErrEnvironmentUnsupported = errors.New("node tracing: environment unsupported")
)

// Config supplies the dedicated tracing command directory and trusted launch environment.
type Config struct {
	BinDir           string
	Env              []string
	OutputLimitBytes int
}

// StartRequest contains one on-demand tracing request.
type StartRequest struct {
	RequestID string
	Spec      tracingdomain.Spec
}

// Service discovers deployed commands and submits node operations.
type Service struct {
	manager *operation.Manager
	config  Config
}

// NewService constructs the tracing protocol service.
func NewService(manager *operation.Manager, config *Config) (*Service, error) {
	if manager == nil || config == nil {
		return nil, errors.New("create node tracing service: operation manager and config are required")
	}
	return &Service{manager: manager, config: *config}, nil
}

// Commands lists deployed executable files in sorted order.
func (s *Service) Commands() ([]string, error) {
	dir, err := s.commandDirectory()
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if tracingdomain.ValidateCommand(entry.Name()) != nil {
			continue
		}
		if info, err := entry.Info(); err == nil && isCommand(info) {
			names = append(names, entry.Name())
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return names, nil
}

// Start delegates process ownership and publication to the operation manager.
func (s *Service) Start(_ context.Context, request *StartRequest) (*operation.Operation, bool, error) {
	if request == nil || request.RequestID == "" {
		return nil, false, fmt.Errorf("%w: request ID is required", ErrInvalidRequest)
	}
	if err := request.Spec.Validate(); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if existing, err := s.manager.GetByID(request.RequestID); err == nil {
		if existing.Kind == operation.KindTracing {
			return existing, false, nil
		}
		return nil, false, operation.ErrRequestIDConflict
	} else if !errors.Is(err, operation.ErrNotFound) {
		return nil, false, err
	}
	path, err := s.commandPath(request.Spec.Command)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrEnvironmentUnsupported, err)
	}
	limit := s.config.OutputLimitBytes
	if limit <= 0 {
		limit = defaultOutputLimitBytes
	}
	process, err := executil.New(executil.Spec{Path: path, Args: request.Spec.Args, Env: s.config.Env, MaxStdoutBytes: limit + 1})
	if err != nil {
		return nil, false, err
	}
	return s.manager.Start(operation.StartRequest{
		RequestID: request.RequestID,
		Kind:      operation.KindTracing,
		Executor:  &executor{process: process, command: request.Spec.Command, limit: limit},
	})
}

func (s *Service) commandDirectory() (string, error) {
	if s.config.BinDir == "" {
		return "", errors.New("tracing command directory is not configured")
	}
	dir, err := filepath.Abs(s.config.BinDir)
	if err != nil {
		return "", err
	}
	// Reject writable ancestors so executables cannot be swapped; sticky parents (e.g. /tmp) are safe.
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() || !operatorOwned(info) || (info.Mode().Perm()&0o022 != 0 && (path == dir || info.Mode()&os.ModeSticky == 0)) {
			return "", fmt.Errorf("tracing path %q must be an operator-owned directory protected from replacement", path)
		}
		if path == filepath.Dir(path) {
			return dir, nil
		}
	}
}

func (s *Service) commandPath(name string) (string, error) {
	dir, err := s.commandDirectory()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if info, err := os.Lstat(path); err != nil {
		return "", err
	} else if !isCommand(info) {
		return "", fmt.Errorf("tracing command %q must be an operator-owned regular executable writable only by its owner", name)
	}
	return path, nil
}

func operatorOwned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || int64(stat.Uid) == int64(os.Geteuid()))
}

func isCommand(info os.FileInfo) bool {
	mode := info.Mode()
	return mode.IsRegular() && mode.Perm()&0o111 != 0 && mode.Perm()&0o022 == 0 && operatorOwned(info)
}

type executor struct {
	process *executil.Process
	command string
	limit   int
}

func (e *executor) Start(ctx context.Context) error { return e.process.Start(ctx) }
func (e *executor) Stop(ctx context.Context) error  { return e.process.Stop(ctx) }

func (e *executor) Wait() error {
	if err := e.process.Wait(); err != nil {
		return fmt.Errorf("run %s: %w: %s", e.command, err, e.process.Stderr())
	}
	return nil
}

func (e *executor) Finalize(ctx context.Context, mode operation.FinalizeMode) (result json.RawMessage, err error) {
	defer func() { err = errors.Join(err, e.process.Close()) }()
	if mode == operation.FinalizeDiscard {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw := e.process.Stdout()
	if len(raw) > e.limit {
		return nil, errors.New("tracing stdout exceeded the capture limit; shorten the capture or narrow the filter")
	}
	raw = bytes.TrimSpace(raw)
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, errors.New("tracing command must write exactly one complete JSON value to stdout")
	}
	// Pre-escape HTML chars so the generated encoder cannot expand a 64 MiB result past the client limit.
	var escaped bytes.Buffer
	json.HTMLEscape(&escaped, raw)
	if escaped.Len() > tracingdomain.MaxOutputBytes {
		return nil, errors.New("tracing stdout exceeded the 64 MiB transport limit")
	}
	return escaped.Bytes(), nil
}
