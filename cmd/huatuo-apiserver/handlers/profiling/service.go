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
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/log"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
)

const (
	defaultRawProfilePageSize = 20
	// Bound decoded profiles retained before response-size validation.
	maxRawProfilePageSize = 100
)

var (
	// ErrResultNotReady indicates that the Profiling Job is still active.
	ErrResultNotReady = errors.New("profiling result is not ready")
	// ErrResultNotFound indicates that no durable publication marker exists.
	ErrResultNotFound = errors.New("profiling result is not found")
	// ErrResultUnavailable indicates that the Job cannot provide a complete result.
	ErrResultUnavailable = errors.New("profiling result is unavailable")
	// ErrResultWindowExceeded requires a narrower result page or selection.
	ErrResultWindowExceeded = errors.New("profiling result window exceeded")
	// ErrResultStoreUnavailable indicates that result storage could not serve a query.
	ErrResultStoreUnavailable = errors.New("profiling result store is unavailable")
)

// Config contains Profiling response configuration.
type Config struct {
	DashboardBaseURL string
}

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
	Hostname          string
	Region            string
	UploadedTimestamp time.Time
	StartedTimestamp  time.Time
	ContainerID       string
	ContainerHostname string
	ContainerType     string
	ContainerQoS      string
	ProfileType       string
	Profile           *profilev1.Profile
	DroppedSamples    map[string]uint64
}

// RawProfilePage contains one page of published profiling windows.
type RawProfilePage struct {
	Items   []*RawProfile
	Limit   int
	Offset  int
	HasMore bool
}

// Service owns Profiling authorization, validation, Job commands, and result access.
type Service struct {
	jobs             *job.Manager
	profileStore     *profilingstore.Store
	recordings       *recordingReader
	dashboardBaseURL string
}

// NewService constructs the Profiling application service.
func NewService(
	jobs *job.Manager,
	profileStore *profilingstore.Store,
	recordings *profilingstore.RecordingStore,
	config Config,
) (*Service, error) {
	if jobs == nil {
		return nil, errors.New("create profiling service: job manager is required")
	}

	service := &Service{
		jobs:             jobs,
		profileStore:     profileStore,
		dashboardBaseURL: config.DashboardBaseURL,
	}
	if recordings != nil {
		service.recordings = newRecordingReader(recordings)
	}
	return service, nil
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
	// A recording has no usable summary fallback when reads are disabled.
	if input.Spec.ResultKind == profilingdomain.ResultRecording && s.recordings == nil {
		return nil, ErrResultStoreUnavailable
	}
	return s.jobs.Create(ctx, &job.CreateRequest{
		UserID:      principal.ID,
		Hostname:    input.Hostname,
		Duration:    time.Duration(input.DurationSeconds) * time.Second,
		Scope:       input.Scope,
		ContainerID: input.ContainerID,
		Spec:        job.Spec{Profiling: &input.Spec},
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

// RawProfiles returns an authorized page of published result records.
func (s *Service) RawProfiles(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
	limit int,
	offset int,
) (*RawProfilePage, error) {
	if limit <= 0 || limit > maxRawProfilePageSize || offset < 0 {
		return nil, fmt.Errorf(
			"%w: raw profile limit must be between 1 and %d and offset must be non-negative",
			job.ErrInvalidQuery,
			maxRawProfilePageSize,
		)
	}
	currentJob, err := s.Get(ctx, principal, requestID)
	if err != nil {
		return nil, err
	}
	if spec := currentJob.Spec.Profiling; spec != nil && spec.ResultKind == profilingdomain.ResultRecording {
		return nil, ErrResultNotFound
	}
	switch currentJob.Status {
	case job.StatusPending, job.StatusRunning, job.StatusStopping:
		return nil, ErrResultNotReady
	case job.StatusTerminal:
		if currentJob.Terminal == nil {
			return nil, ErrResultUnavailable
		}
		switch currentJob.Terminal.Outcome {
		case job.OutcomeStopped, job.OutcomeFailed:
			return nil, ErrResultUnavailable
		case job.OutcomeCompleted, job.OutcomeUnknown:
		default:
			return nil, fmt.Errorf("unsupported Job outcome %q", currentJob.Terminal.Outcome)
		}
	default:
		return nil, fmt.Errorf("unsupported Job status %q", currentJob.Status)
	}
	if s.profileStore == nil {
		return nil, ErrResultUnavailable
	}
	published, err := s.isPublished(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if !published {
		return nil, fmt.Errorf(
			"%w: profiling result %q has no publication marker",
			ErrResultNotFound,
			requestID,
		)
	}

	documents, err := s.profileStore.ListByTracerID(ctx, requestID, limit+1, offset)
	if err != nil {
		return nil, normalizeResultStoreError(ctx, requestID, err)
	}
	hasMore := len(documents) > limit
	if hasMore {
		documents = documents[:limit]
	}
	items := make([]*RawProfile, 0, len(documents))
	for _, document := range documents {
		var droppedSamples map[string]uint64
		if document.ProfileData.Metrics != nil {
			droppedSamples = maps.Clone(document.ProfileData.Metrics.DroppedSamples)
		}
		items = append(items, &RawProfile{
			Hostname:          document.Hostname,
			Region:            document.Region,
			UploadedTimestamp: document.UploadedTimestamp.Time,
			StartedTimestamp:  document.StartedTimestamp.Time,
			ContainerID:       document.ContainerID,
			ContainerHostname: document.ContainerHostname,
			ContainerType:     document.ContainerType,
			ContainerQoS:      document.ContainerQoS,
			ProfileType:       document.ProfileData.ProfileType,
			Profile:           document.ProfileData.Profile,
			DroppedSamples:    droppedSamples,
		})
	}
	return &RawProfilePage{
		Items:   items,
		Limit:   limit,
		Offset:  offset,
		HasMore: hasMore,
	}, nil
}

// Capabilities returns the versioned static Profiling capability table.
func (*Service) Capabilities() []profilingdomain.Capability {
	return profilingdomain.Capabilities()
}

// ResultURL returns a Job-scoped dashboard URL only for published results.
func (s *Service) ResultURL(
	ctx context.Context,
	resultJob *job.Job,
) (*string, error) {
	if s.dashboardBaseURL == "" || resultJob == nil || resultJob.EndedAt.IsZero() {
		return nil, nil
	}
	if resultJob.Status != job.StatusTerminal || resultJob.Terminal == nil {
		return nil, nil
	}
	if spec := resultJob.Spec.Profiling; spec != nil && spec.ResultKind == profilingdomain.ResultRecording {
		return s.recordingURL(ctx, resultJob), nil
	}
	if resultJob.Terminal.Outcome != job.OutcomeCompleted && resultJob.Terminal.Outcome != job.OutcomeUnknown {
		return nil, nil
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
	// A Job may route to an IP or alias. Match the labels actually indexed
	// by the Agent, without downloading a potentially large profile.
	filter := &profilingstore.Filter{ID: resultJob.ID, Limit: 1}
	regions, err := s.profileStore.UploadedValues(ctx, filter, "region")
	if err != nil {
		return nil, normalizeResultStoreError(ctx, resultJob.ID, err)
	}
	hosts, err := s.profileStore.UploadedValues(ctx, filter, "hostname")
	if err != nil {
		return nil, normalizeResultStoreError(ctx, resultJob.ID, err)
	}
	profileTypes, err := s.profileStore.UploadedValues(ctx, filter, "profile_type")
	if err != nil {
		return nil, normalizeResultStoreError(ctx, resultJob.ID, err)
	}
	if len(regions) == 0 || len(hosts) == 0 || len(profileTypes) == 0 {
		return nil, nil
	}
	return buildDashboardURL(s.dashboardBaseURL, resultJob, &profilequery.Selector{DocumentFilter: profilingstore.Filter{
		Region: regions[0], Hostname: hosts[0], ProfileType: profileTypes[0],
		StartTime: resultJob.CreatedAt, EndTime: resultJob.EndedAt.Add(time.Second),
	}}), nil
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
		return ErrResultWindowExceeded
	}

	return ErrResultStoreUnavailable
}

func buildDashboardURL(baseURL string, resultJob *job.Job, selection *profilequery.Selector) *string {
	if baseURL == "" || resultJob == nil || resultJob.Spec.Profiling == nil {
		return nil
	}
	switch resultJob.Spec.Profiling.Type {
	case profilingdomain.TypeCPU, profilingdomain.TypeMemory, profilingdomain.TypeIRQ:
	default:
		return nil
	}
	selection.DocumentFilter.TracerID = resultJob.ID
	selection.DocumentFilter.Scope = resultJob.Scope
	selection.DocumentFilter.ContainerID = resultJob.ContainerID
	viewURL, err := profilequery.BuildViewURL(baseURL, profilequery.ViewPanelContinuousProfiling, selection)
	if err != nil || viewURL == "" {
		return nil
	}
	return &viewURL
}

// NormalizePage applies the public pagination defaults.
func NormalizePage(limit, offset *int) (int, int) {
	normalizedLimit := httpserver.DefaultListLimit
	if limit != nil {
		normalizedLimit = *limit
	}
	normalizedOffset := 0
	if offset != nil {
		normalizedOffset = *offset
	}
	return normalizedLimit, normalizedOffset
}

// NormalizeRawProfilePage applies the raw Profile pagination defaults.
func NormalizeRawProfilePage(limit, offset *int) (int, int) {
	normalizedLimit := defaultRawProfilePageSize
	if limit != nil {
		normalizedLimit = *limit
	}
	normalizedOffset := 0
	if offset != nil {
		normalizedOffset = *offset
	}
	return normalizedLimit, normalizedOffset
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
