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

package profiling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/jobquery"
	"github.com/ccfos/huatuo/internal/grafana"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/log"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/utils/cpuutil"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

// The raw endpoint accepts at most 100 requested windows.
const maxRawProfilePageSize = 100

var (
	// ErrResultNotFound indicates that no durable publication marker exists.
	ErrResultNotFound = errors.New("profiling result is not found")
	// ErrResultStoreUnavailable indicates that result storage could not serve a query.
	ErrResultStoreUnavailable = errors.New("profiling result store is unavailable")
)

// CreateInput contains transport-independent Profiling Job parameters.
type CreateInput struct {
	Hostname        string
	DurationSeconds int64
	Scope           observation.Scope
	ContainerID     string
	Spec            profilingdomain.Spec
}

// RawProfile is one stored profiling window without storage implementation fields.
type RawProfile struct {
	FlamegraphViewURL *string
	TracerTaskID      string
	TracerID          string
	TracerName        string
	Hostname          string
	Region            string
	UploadedTimestamp time.Time
	StartedTimestamp  time.Time
	ObservedTimestamp time.Time
	ContainerID       string
	ContainerHostname string
	ContainerType     string
	ContainerQoS      string
	ProfileType       string
	Profile           *profilev1.Profile
	DroppedSamples    map[string]uint64
}

// Service owns Profiling authorization, validation, Job commands, and result access.
type Service struct {
	jobs         *job.Manager
	profileStore *profilingstore.Store
	cfg          config.ProfilingConfig
}

// NewService constructs the Profiling application service.
func NewService(
	jobs *job.Manager,
	profileStore *profilingstore.Store,
	cfg config.ProfilingConfig,
) (*Service, error) {
	if jobs == nil {
		return nil, errors.New("create profiling service: job manager is required")
	}

	return &Service{
		jobs:         jobs,
		profileStore: profileStore,
		cfg:          cfg,
	}, nil
}

// Create validates and persists one independent Profiling Job.
func (s *Service) Create(
	ctx context.Context,
	principal auth.Principal,
	input *CreateInput,
) (*job.Job, error) {
	if err := validateCreateInput(input); err != nil {
		return nil, fmt.Errorf("%w: %w", job.ErrInvalidQuery, err)
	}
	copied := input.Spec
	normalized, err := cpuutil.NormalizeList(copied.HostCPUList)
	if err != nil {
		return nil, fmt.Errorf("%w: host_cpu_list: %w", job.ErrInvalidQuery, err)
	}
	copied.HostCPUList = normalized
	if err := copied.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", job.ErrInvalidQuery, err)
	}
	if !profilingdomain.SupportsScope(copied.Language, copied.Type, input.Scope) {
		return nil, fmt.Errorf("%w: scope %q is not supported for profiling type %q and language %q", job.ErrInvalidQuery, input.Scope, copied.Type, copied.Language)
	}
	encoded, err := json.Marshal(profilingdomain.ExecutionSpec{
		Spec:            copied,
		DurationSeconds: input.DurationSeconds,
	})
	if err != nil {
		return nil, err
	}
	duration := time.Duration(input.DurationSeconds) * time.Second
	if s.cfg.ExecutionGrace < 0 || duration > time.Duration(math.MaxInt64)-s.cfg.ExecutionGrace {
		return nil, fmt.Errorf("%w: profiling execution budget is out of range", job.ErrInvalidQuery)
	}
	return s.jobs.Create(ctx, &job.CreateRequest{
		UserID:           principal.ID,
		Hostname:         input.Hostname,
		ExecutionTimeout: duration + s.cfg.ExecutionGrace,
		Kind:             job.KindProfiling,
		Subtype:          string(copied.Type),
		Scope:            input.Scope,
		ContainerID:      input.ContainerID,
		Spec:             encoded,
	})
}

// Get returns one authorized Profiling Job.
func (s *Service) Get(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
) (*job.Job, error) {
	currentJob, err := s.jobs.Get(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if currentJob.Kind != job.KindProfiling {
		return nil, job.ErrNotFound
	}
	if !principal.IsAdmin && currentJob.UserID != principal.ID {
		return nil, auth.ErrPermissionDenied
	}
	return currentJob, nil
}

// List returns one authorized Profiling Job page.
func (s *Service) List(
	ctx context.Context,
	principal auth.Principal,
	limit int,
	offset int,
) (*job.Page, error) {
	return s.jobs.ListPage(ctx, &job.Query{
		UserID:  principal.ID,
		IsAdmin: principal.IsAdmin,
		Kinds:   []job.Kind{job.KindProfiling},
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

// ReadRaw visits published profiling windows and reports whether another window exists.
func (s *Service) ReadRaw(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
	limit, offset, batchSize int,
	consume func(*RawProfile) error,
) (bool, error) {
	if limit <= 0 || limit > maxRawProfilePageSize || offset < 0 {
		return false, fmt.Errorf(
			"%w: raw profile limit must be between 1 and %d and offset must be non-negative",
			job.ErrInvalidQuery,
			maxRawProfilePageSize,
		)
	}
	currentJob, err := s.Get(ctx, principal, requestID)
	if err != nil {
		return false, err
	}
	if err := jobquery.CheckRawState(currentJob); err != nil {
		return false, err
	}
	if s.profileStore == nil {
		return false, ErrResultStoreUnavailable
	}
	published, err := s.isPublished(ctx, requestID)
	if err != nil {
		return false, err
	}
	if !published {
		return false, fmt.Errorf(
			"%w: profiling result %q has no publication marker",
			ErrResultNotFound,
			requestID,
		)
	}

	dashboard, err := grafana.ParseDashboardBaseURL(s.cfg.DashboardBaseURL)
	if err != nil {
		log.WithError(err).Warn("cannot build profiling window links")
	}
	var consumeErr error
	hasMore, err := s.profileStore.SearchPage(ctx, &profilingstore.Filter{
		TracerTaskID: currentJob.ID,
		Limit:        limit,
		Offset:       offset,
		BatchSize:    batchSize,
	}, func(batch []*profilingstore.Document) error {
		for _, document := range batch {
			var droppedSamples map[string]uint64
			if document.ProfileData.Metrics != nil {
				droppedSamples = maps.Clone(document.ProfileData.Metrics.DroppedSamples)
			}
			primary := document.ProfileData.ProfileTypes[0]
			var windowURL *string
			view, err := profilequery.BuildDocumentViewURL(
				dashboard,
				&document.Document,
				profilequery.ViewPanelContinuousProfiling,
				primary,
			)
			if err == nil && view != "" {
				windowURL = &view
			}
			consumeErr = consume(&RawProfile{
				FlamegraphViewURL: windowURL,
				TracerTaskID:      document.TracerTaskID,
				TracerID:          document.TracerID,
				TracerName:        document.TracerName,
				Hostname:          document.Hostname,
				Region:            document.Region,
				UploadedTimestamp: document.UploadedTimestamp.Time,
				StartedTimestamp:  document.StartedTimestamp.Time,
				ObservedTimestamp: document.ObservedTimestamp.Time,
				ContainerID:       document.ContainerID,
				ContainerHostname: document.ContainerHostname,
				ContainerType:     document.ContainerType,
				ContainerQoS:      document.ContainerQoS,
				ProfileType:       primary,
				Profile:           document.ProfileData.Profile,
				DroppedSamples:    droppedSamples,
			})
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
		return false, normalizeResultStoreError(ctx, requestID, err)
	}
	return hasMore, nil
}

// Capabilities returns the versioned static Profiling capability table.
func (*Service) Capabilities() []profilingdomain.Capability {
	return profilingdomain.Capabilities()
}

// FlamegraphViewURL returns a Job-scoped dashboard URL only for published results.
func (s *Service) FlamegraphViewURL(
	ctx context.Context,
	resultJob *job.Job,
) (*string, error) {
	if s.cfg.DashboardBaseURL == "" || resultJob == nil || resultJob.EndedAt.IsZero() {
		return nil, nil
	}
	if err := jobquery.CheckRawState(resultJob); err != nil {
		if errors.Is(err, jobquery.ErrUnavailable) || errors.Is(err, jobquery.ErrNotReady) {
			return nil, nil
		}
		return nil, err
	}
	if s.profileStore == nil {
		return nil, nil
	}
	published, err := s.isPublished(ctx, resultJob.ID)
	if err != nil {
		return nil, err
	}
	if !published {
		return nil, nil
	}
	filter := &profilingstore.Filter{
		TracerTaskID: resultJob.ID,
		Limit:        1,
	}
	regions, err := s.profileStore.Values(ctx, filter, "region")
	if err != nil {
		return nil, normalizeResultStoreError(ctx, resultJob.ID, err)
	}
	profileTypes, err := s.profileStore.Values(ctx, filter, "profile_type")
	if err != nil {
		return nil, normalizeResultStoreError(ctx, resultJob.ID, err)
	}
	hostnames, err := s.profileStore.Values(ctx, filter, "hostname")
	if err != nil {
		return nil, normalizeResultStoreError(ctx, resultJob.ID, err)
	}
	if len(regions) == 0 || len(profileTypes) == 0 || len(hostnames) == 0 {
		return nil, nil
	}

	return buildDashboardURL(s.cfg.DashboardBaseURL, resultJob, regions[0], hostnames[0], profileTypes[0]), nil
}

func (s *Service) isPublished(ctx context.Context, requestID string) (bool, error) {
	published, err := s.profileStore.IsCommitted(ctx, requestID)
	if err != nil {
		return false, normalizeResultStoreError(ctx, requestID, err)
	}
	return published, nil
}

func normalizeResultStoreError(ctx context.Context, requestID string, err error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	log.WithError(err).WithField("request_id", requestID).Warn("profiling result query failed")

	if errors.Is(err, driver.ErrResultWindowExceeded) {
		return jobquery.ErrWindowExceeded
	}

	return ErrResultStoreUnavailable
}

func buildDashboardURL(baseURL string, resultJob *job.Job, region, hostname, profileType string) *string {
	if baseURL == "" || resultJob == nil {
		return nil
	}
	switch profilingdomain.Type(resultJob.Subtype) {
	case profilingdomain.TypeCPU, profilingdomain.TypeMemory, profilingdomain.TypeIRQ:
	default:
		return nil
	}
	selection := &profilequery.Selector{DocumentFilter: profilingstore.Filter{
		Region:       region,
		Hostname:     hostname,
		TracerTaskID: resultJob.ID,
		Scope:        resultJob.Scope,
		ContainerID:  resultJob.ContainerID,
		ProfileType:  profileType,
		StartTime:    resultJob.CreatedAt,
		EndTime:      resultJob.EndedAt.Add(time.Second),
	}}
	viewURL, err := profilequery.BuildViewURL(baseURL, profilequery.ViewPanelContinuousProfiling, selection)
	if err != nil || viewURL == "" {
		return nil
	}
	return &viewURL
}

func validateCreateInput(input *CreateInput) error {
	if input == nil {
		return errors.New("profiling input is required")
	}
	if input.Hostname == "" || strings.TrimSpace(input.Hostname) != input.Hostname {
		return errors.New("hostname must be a non-empty trimmed value")
	}
	if input.DurationSeconds <= 0 || input.DurationSeconds > math.MaxInt64/int64(time.Second) {
		return errors.New("duration_seconds is outside the supported range")
	}
	return nil
}
