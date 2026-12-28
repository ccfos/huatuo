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

// Package profiling adapts typed profiling requests to Node operations.
package profiling

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
)

var (
	// ErrInvalidRequest indicates that profiling parameters are inconsistent.
	ErrInvalidRequest = errors.New("node profiling: invalid request")
	// ErrEnvironmentUnsupported indicates that this node cannot run a valid request.
	ErrEnvironmentUnsupported = errors.New("node profiling: environment unsupported")
)

// Config contains Node-local profiler implementation settings.
type Config struct {
	ToolBinDir           string
	BPFObjDir            string
	ToolstreamSocketPath string
	// ToolDir is the shared root of external profiling tools.
	ToolDir                 string
	AggregationInterval     time.Duration
	MaxConcurrentProcesses  int
	CommandOutputLimitBytes int
}

// StartRequest contains one validated profiling operation request.
type StartRequest struct {
	RequestID        string               `json:"request_id"`
	Duration         time.Duration        `json:"duration"`
	ExecutionTimeout time.Duration        `json:"execution_timeout"`
	Scope            observation.Scope    `json:"scope"`
	ContainerID      string               `json:"container_id"`
	Spec             profilingdomain.Spec `json:"spec"`
}

// Service validates profiling requests and delegates lifecycle ownership.
type Service struct {
	manager *operation.Manager
	config  Config
}

// NewService constructs a profiling service without starting tools.
func NewService(manager *operation.Manager, config *Config) (*Service, error) {
	if manager == nil {
		return nil, errors.New("create node profiling service: operation manager is required")
	}
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	return &Service{manager: manager, config: *config}, nil
}

// Start validates the node environment before registering an operation.
func (s *Service) Start(
	ctx context.Context,
	request *StartRequest,
) (operationSnapshot *operation.Operation, created bool, err error) {
	if err := validateRequest(request); err != nil {
		return nil, false, err
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, false, err
	}
	fingerprint := sha256.Sum256(encoded)
	if existing, err := s.manager.Resolve(request.RequestID, operation.KindProfiling, fingerprint); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, operation.ErrNotFound) {
		return nil, false, err
	}
	if err := validateEnvironment(request, &s.config); err != nil {
		return nil, false, err
	}

	commandSpec, err := buildCommand(request, &s.config)
	if err != nil {
		return nil, false, err
	}
	process, err := executil.New(commandSpec)
	if err != nil {
		return nil, false, fmt.Errorf("%w: build profiling tool process: %w", ErrInvalidRequest, err)
	}

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return s.manager.Start(&operation.StartRequest{
		RequestID:          request.RequestID,
		Kind:               operation.KindProfiling,
		Executor:           &nodeagent.Process{Command: process},
		ExecutionTimeout:   request.ExecutionTimeout,
		RequestFingerprint: fingerprint,
	})
}
