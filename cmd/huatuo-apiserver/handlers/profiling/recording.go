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
	"math"
	"sync"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/profiling/perfetto"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
)

// Bound concurrent reads and decoded hits as well as encoded trace size.
const (
	maxRecordingReads = 2
	// Allow one more pair of jobs to absorb a brief dashboard refresh burst.
	maxWaitingRecordings = 2
	recordingWaitTimeout = 500 * time.Millisecond
	// Bound pending requests as well as the two active calculations. Four
	// dashboards can each request a series and a flame graph for one task.
	maxRecordingUsers    = 8
	recordingReadTimeout = 30 * time.Second
)

// ErrRecordingTooLarge indicates that a published recording exceeds the read budget.
var ErrRecordingTooLarge = errors.New("profiling recording exceeds the read limit")

func (s *Service) recordingJob(ctx context.Context, principal auth.Principal, requestID string) (*job.Job, error) {
	currentJob, err := s.Get(ctx, principal, requestID)
	if err != nil {
		return nil, err
	}
	// The Job store validates the native OnCPU capability when decoding the spec.
	spec := currentJob.Spec.Profiling
	if spec == nil || spec.ResultKind != profilingdomain.ResultRecording {
		return nil, ErrResultNotFound
	}
	return currentJob, nil
}

func missingPublication(currentJob *job.Job) error {
	if currentJob.Status != job.StatusTerminal {
		return ErrResultNotReady
	}
	return fmt.Errorf("%w: profiling result %q has no publication marker", ErrResultNotFound, currentJob.ID)
}

// PublishedRecording verifies a recording without consulting the summary store.
func (s *Service) PublishedRecording(ctx context.Context, principal auth.Principal, requestID string) ([]byte, error) {
	currentJob, err := s.recordingJob(ctx, principal, requestID)
	if err != nil {
		return nil, err
	}
	// Downloads own their returned bytes. They count against the same load
	// budget without retaining the encoded buffer for selection requests.
	if s.recordings == nil || !s.recordings.reserve() {
		return nil, ErrResultStoreUnavailable
	}
	defer func() { <-s.recordings.loads }()
	readCtx, cancel := context.WithTimeout(ctx, recordingReadTimeout)
	defer cancel()
	data, _, err := s.recordings.read(readCtx, currentJob.ID)
	return data, recordingError(ctx, currentJob, err)
}

// RecordingFlameGraph selects hits within the same read budget as the trace.
func (s *Service) RecordingFlameGraph(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
	selection profilequery.OnCPUSelection,
) (*querierv1.SelectMergeStacktracesResponse, error) {
	if err := selection.Validate(); err != nil {
		return nil, err
	}
	var result *querierv1.SelectMergeStacktracesResponse
	selectHits := func(readCtx context.Context, recording *oncpu.Recording) error {
		var err error
		result, err = profilequery.SelectOnCPU(readCtx, recording, selection)
		return err
	}
	err := s.withRecordingSelection(ctx, principal, requestID, selectHits)
	return result, err
}

// RecordingLabels uses the same Job authorization and bounded read as a graph.
func (s *Service) RecordingLabels(ctx context.Context, principal auth.Principal, id string, selection profilequery.OnCPUSelection, name string) ([]string, error) {
	if err := selection.Validate(); err != nil {
		return nil, err
	}
	var values []string
	err := s.withRecordingSelection(ctx, principal, id, func(ctx context.Context, recording *oncpu.Recording) error {
		var err error
		values, err = profilequery.OnCPULabelValues(ctx, recording, selection, name)
		return err
	})
	return values, err
}

// RecordingSeries selects the same hits as the flame graph for Grafana's time axis.
func (s *Service) RecordingSeries(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
	selection profilequery.OnCPUSelection,
	step float64,
) (*querierv1.SelectSeriesResponse, error) {
	if err := selection.Validate(); err != nil {
		return nil, err
	}
	if err := profilequery.ValidateSeriesStep(step); err != nil {
		return nil, err
	}
	var result *querierv1.SelectSeriesResponse
	selectHits := func(readCtx context.Context, recording *oncpu.Recording) error {
		var err error
		result, err = profilequery.SelectOnCPUSeries(readCtx, recording, selection, step)
		return err
	}
	err := s.withRecordingSelection(ctx, principal, requestID, selectHits)
	return result, err
}

// A failed or stopped task may have published before losing its reply.
func (s *Service) recordingURL(ctx context.Context, j *job.Job) *string {
	if s.recordings == nil {
		return nil
	}
	if s.dashboardBaseURL == "" {
		return nil
	}
	info, err := s.recordings.source.OnCPUInfo(ctx, j.ID)
	if errors.Is(err, profilingstore.ErrRecordingNotPublished) {
		return nil
	}
	if err != nil {
		// Keep task status available during a transient storage outage.
		log.WithError(err).WithField("request_id", j.ID).Warn("check OnCPU recording publication")
		return nil
	}
	// A query uses a half-open millisecond range. Include an exact end hit
	// without overflowing the nanosecond conversion in the query layer.
	const ms = int64(time.Millisecond)
	bounds := info.TimeRange
	if bounds == nil || bounds.EndUnixNS/ms >= math.MaxInt64/ms {
		return nil
	}
	return buildDashboardURL(s.dashboardBaseURL, j, &profilequery.Selector{DocumentFilter: profilingstore.Filter{
		Region: info.Region, Hostname: info.Hostname, ProfileType: profilequery.OnCPURecordingView,
		StartTime: time.UnixMilli(bounds.StartUnixNS / ms), EndTime: time.UnixMilli(bounds.EndUnixNS/ms + 1),
	}})
}

func (s *Service) withRecordingSelection(
	ctx context.Context,
	principal auth.Principal,
	requestID string,
	selectHits func(context.Context, *oncpu.Recording) error,
) error {
	// Check the current Job even when a different caller already loaded it.
	currentJob, err := s.recordingJob(ctx, principal, requestID)
	if err != nil {
		return err
	}
	if s.recordings == nil {
		return ErrResultStoreUnavailable
	}
	queryCtx, cancel := context.WithTimeout(ctx, recordingReadTimeout)
	defer cancel()
	err = s.recordings.selectHits(queryCtx, currentJob.ID, selectHits)
	return recordingError(ctx, currentJob, err)
}

func recordingError(ctx context.Context, currentJob *job.Job, err error) error {
	switch {
	case err == nil, errors.Is(err, profilequery.ErrOutsideRecording),
		errors.Is(err, profilequery.ErrClockUncertain), errors.Is(err, profilequery.ErrInvalidQuery):
		return err
	case errors.Is(err, ErrResultStoreUnavailable):
		return ErrResultStoreUnavailable
	case errors.Is(err, profilingstore.ErrRecordingNotPublished):
		return missingPublication(currentJob)
	case errors.Is(err, profilingstore.ErrRecordingTooLarge), errors.Is(err, perfetto.ErrTooManyHits):
		return ErrRecordingTooLarge
	default:
		return normalizeResultStoreError(ctx, currentJob.ID, err)
	}
}

type recordingSource interface {
	SearchOnCPU(ctx context.Context, filter *profilingstore.Filter, visit func([]profilingstore.RecordingInfo) error) error
	OnCPUInfo(ctx context.Context, taskID string) (*profilingstore.RecordingInfo, error)
	ReadOnCPU(ctx context.Context, taskID string, maxBytes int64) ([]byte, error)
}

type recordingReader struct {
	source     recordingSource
	loads      chan struct{}
	selections chan struct{}

	mu      sync.Mutex
	active  map[string]*recordingLoad
	waiting int
}

type recordingLoad struct {
	users  int // protected by recordingReader.mu
	cancel context.CancelFunc
	ready  chan struct{}

	// Immutable after ready closes.
	recording *oncpu.Recording
	err       error
}

func newRecordingReader(source recordingSource) *recordingReader {
	return &recordingReader{
		source:     source,
		loads:      make(chan struct{}, maxRecordingReads),
		selections: make(chan struct{}, maxRecordingReads),
		active:     make(map[string]*recordingLoad),
	}
}

func (r *recordingReader) reserve() bool {
	select {
	case r.loads <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *recordingReader) read(ctx context.Context, id string) ([]byte, *oncpu.Recording, error) {
	data, err := r.source.ReadOnCPU(ctx, id, profilingdomain.MaxRecordingBytes)
	if err != nil {
		return nil, nil, err
	}
	recording, err := perfetto.DecodeOnCPU(ctx, data, profilingdomain.MaxRecordingHits)
	if err != nil {
		return nil, nil, err
	}
	if recording.TaskID != id {
		return nil, nil, errors.New("recording task ID mismatch")
	}
	return data, recording, nil
}

func (r *recordingReader) selectHits(ctx context.Context, id string, selectHits func(context.Context, *oncpu.Recording) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	load := r.join(ctx, id)
	if load == nil {
		return ErrResultStoreUnavailable
	}
	defer r.leave(id, load)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-load.ready:
		if load.err != nil {
			return load.err
		}
	}
	// Sharing the input must not allow unbounded concurrent aggregations.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r.selections <- struct{}{}:
		defer func() { <-r.selections }()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return selectHits(ctx, load.recording)
}

func (r *recordingReader) join(ctx context.Context, id string) *recordingLoad {
	r.mu.Lock()
	defer r.mu.Unlock()

	// A Job has one create-only OnCPU publication in this store.
	if load := r.active[id]; load != nil {
		if load.users >= maxRecordingUsers {
			return nil
		}
		load.users++
		return load
	}
	reserved := r.reserve()
	if !reserved {
		if r.waiting >= maxWaitingRecordings {
			return nil
		}
		r.waiting++
	}

	// The first caller can disconnect while another panel still needs the load.
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordingReadTimeout)
	load := &recordingLoad{users: 1, ready: make(chan struct{}), cancel: cancel}
	r.active[id] = load
	go r.load(loadCtx, id, load, reserved)
	return load
}

func (r *recordingReader) load(ctx context.Context, id string, load *recordingLoad, reserved bool) {
	defer load.cancel()
	if !reserved {
		// Both panels share this wait and its deadline. Leave the mutex free
		// so other selections can finish and release their slots.
		select {
		case r.loads <- struct{}{}:
			reserved = true
		case <-ctx.Done():
		case <-time.After(recordingWaitTimeout):
		}
		r.mu.Lock()
		r.waiting--
		r.mu.Unlock()
	}

	switch {
	case !reserved:
		load.err = ErrResultStoreUnavailable
	case ctx.Err() != nil:
		load.err = ctx.Err()
	default:
		_, load.recording, load.err = r.read(ctx, id)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	close(load.ready)
	if load.users > 0 && load.err != nil {
		// A retry need not wait for callers to observe the failure.
		delete(r.active, id)
	}
	if reserved && (load.users == 0 || load.err != nil) {
		<-r.loads
	}
}

func (r *recordingReader) leave(id string, load *recordingLoad) {
	r.mu.Lock()
	defer r.mu.Unlock()
	load.users--
	if load.users != 0 || r.active[id] != load {
		return
	}

	delete(r.active, id)
	select {
	case <-load.ready:
		<-r.loads
	default:
		// Keep the slot until the storage call or decoder has actually stopped.
		load.cancel()
	}
}
