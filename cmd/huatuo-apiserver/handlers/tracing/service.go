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
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/jobquery"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
)

var ErrResultStoreUnavailable = errors.New("tracing result store is unavailable")

// CreateInput contains transport-independent Tracing Job parameters.
type CreateInput struct {
	Hostname                string
	ExecutionTimeoutSeconds int64
	Scope                   observation.Scope
	ContainerID             string
	Spec                    tracingdomain.Spec
}

// Service owns Tracing authorization, validation, and Job commands.
type Service struct {
	jobs    *job.Manager
	results *tracingstore.Store
	cfg     config.TracingConfig
}

// NewService constructs the Tracing application service.
func NewService(jobs *job.Manager, results *tracingstore.Store, cfg config.TracingConfig) (*Service, error) {
	if jobs == nil {
		return nil, errors.New("create Tracing service: Job Manager is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("create Tracing service: %w", err)
	}
	cfg.Tools = slices.Clone(cfg.Tools)
	return &Service{
		jobs:    jobs,
		results: results,
		cfg:     cfg,
	}, nil
}

// Create validates and persists one independent Tracing Job.
func (s *Service) Create(
	ctx context.Context,
	principal auth.Principal,
	input *CreateInput,
) (*job.Job, error) {
	if err := validateCreateInput(input); err != nil {
		return nil, fmt.Errorf("%w: %w", job.ErrInvalidQuery, err)
	}
	if err := input.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", job.ErrInvalidQuery, err)
	}
	if err := observation.ValidateScope(input.Scope, input.ContainerID); err != nil {
		return nil, fmt.Errorf("%w: %w", job.ErrInvalidQuery, err)
	}
	if err := s.cfg.CheckTool(input.Spec.Cli); err != nil {
		return nil, fmt.Errorf("%w: %w", job.ErrInvalidQuery, err)
	}
	encoded, err := json.Marshal(input.Spec)
	if err != nil {
		return nil, err
	}
	return s.jobs.Create(ctx, &job.CreateRequest{
		UserID:           principal.ID,
		Hostname:         input.Hostname,
		ExecutionTimeout: time.Duration(input.ExecutionTimeoutSeconds) * time.Second,
		Kind:             job.KindTracing,
		Subtype:          input.Spec.Cli,
		Scope:            input.Scope,
		ContainerID:      input.ContainerID,
		Spec:             encoded,
	})
}

// Get returns one authorized Tracing Job.
func (s *Service) Get(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
) (*job.Job, error) {
	currentJob, err := s.jobs.Get(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if currentJob.Kind != job.KindTracing {
		return nil, job.ErrNotFound
	}
	if !principal.IsAdmin && currentJob.UserID != principal.ID {
		return nil, auth.ErrPermissionDenied
	}
	return currentJob, nil
}

// List returns one authorized Tracing Job page.
func (s *Service) List(
	ctx context.Context,
	principal auth.Principal,
	limit int,
	offset int,
) (*job.Page, error) {
	return s.jobs.ListPage(ctx, &job.Query{
		UserID:  principal.ID,
		IsAdmin: principal.IsAdmin,
		Kinds:   []job.Kind{job.KindTracing},
		Sort:    "-created_at",
		Limit:   limit,
		Offset:  offset,
	})
}

// Stop persists a user stop intent and returns the resulting Job snapshot.
func (s *Service) Stop(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
) (*job.Job, error) {
	if _, err := s.Get(ctx, principal, requestID); err != nil {
		return nil, err
	}
	return s.jobs.Stop(ctx, requestID)
}

// ReadRaw visits the task's visible events and reports whether another event exists.
func (s *Service) ReadRaw(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
	limit, offset, batchSize int,
	consume func(*tracingstore.Document) error,
) (bool, error) {
	if limit <= 0 || limit > 100 || offset < 0 {
		return false, job.ErrInvalidQuery
	}
	current, err := s.Get(ctx, principal, requestID)
	if err != nil {
		return false, err
	}
	if err := jobquery.CheckRawState(current); err != nil {
		return false, err
	}
	if s.results == nil {
		return false, ErrResultStoreUnavailable
	}
	var consumeErr error
	hasMore, err := s.results.SearchTask(ctx, current.ID, limit, offset, batchSize, func(batch []*tracingstore.Document) error {
		for _, document := range batch {
			consumeErr = consume(document)
			if consumeErr != nil {
				return consumeErr
			}
		}
		return nil
	})
	if consumeErr != nil {
		return false, consumeErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		log.WithError(err).WithField("request_id", requestID).Warn("tracing raw query failed")
		if errors.Is(err, driver.ErrResultWindowExceeded) {
			return false, jobquery.ErrWindowExceeded
		}
		return false, ErrResultStoreUnavailable
	}
	return hasMore, nil
}

func validateCreateInput(input *CreateInput) error {
	if input == nil {
		return errors.New("tracing request is required")
	}
	if input.Hostname == "" || strings.TrimSpace(input.Hostname) != input.Hostname {
		return errors.New("hostname must be a non-empty trimmed value")
	}
	if input.ExecutionTimeoutSeconds <= 0 || input.ExecutionTimeoutSeconds > math.MaxInt64/int64(time.Second) {
		return errors.New("execution_timeout_seconds is outside the supported range")
	}
	return nil
}
