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

package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
)

type memoryStore struct {
	mu sync.Mutex

	jobs     map[string]*Job
	saves    []*Job
	saveHook func(*Job, int64) error
}

func newMemoryStore(jobs ...*Job) *memoryStore {
	store := &memoryStore{jobs: make(map[string]*Job)}
	for _, job := range jobs {
		store.jobs[job.ID] = cloneJob(job)
	}
	return store
}

func (s *memoryStore) Get(_ context.Context, jobID string) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	storedJob, ok := s.jobs[jobID]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneJob(storedJob), nil
}

func (s *memoryStore) Create(_ context.Context, job *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[job.ID]; ok {
		return ErrAlreadyExists
	}
	s.jobs[job.ID] = cloneJob(job)
	return nil
}

func (s *memoryStore) Save(_ context.Context, job *Job) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.jobs[job.ID]
	if !ok {
		return nil, ErrNotFound
	}
	expectedRevision := job.revision
	if current.revision != expectedRevision {
		return nil, ErrConflict
	}
	persisted := cloneJob(job)
	persisted.revision++
	if s.saveHook != nil {
		if err := s.saveHook(cloneJob(persisted), expectedRevision); err != nil {
			return nil, err
		}
	}
	s.jobs[job.ID] = cloneJob(persisted)
	s.saves = append(s.saves, cloneJob(persisted))
	return cloneJob(persisted), nil
}

func (s *memoryStore) List(_ context.Context, query *Query) ([]*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobs := make([]*Job, 0, len(s.jobs))
	for _, storedJob := range s.jobs {
		if query != nil && storedJob.ID <= query.lastReadID {
			continue
		}
		if query != nil && len(query.Statuses) != 0 {
			matched := false
			for _, status := range query.Statuses {
				matched = matched || storedJob.Status == status
			}
			if !matched {
				continue
			}
		}
		jobs = append(jobs, cloneJob(storedJob))
	}
	if query == nil {
		return jobs, nil
	}
	if query.Sort == storageKeyFieldID {
		sort.Slice(jobs, func(i, j int) bool { return jobs[i].ID < jobs[j].ID })
	}
	start := min(query.Offset, len(jobs))
	end := len(jobs)
	end = start + min(query.Limit, end-start)
	return jobs[start:end], nil
}

func (s *memoryStore) DeleteTerminalBefore(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

func (s *memoryStore) Ping(context.Context) error {
	return nil
}

func (s *memoryStore) Close() error {
	return nil
}

type stubNodeClient struct {
	startOperation func(context.Context, *ExecutionRequest) (*OperationSnapshot, error)
	getOperation   func(context.Context, string, string) (*OperationSnapshot, error)
	stopOperation  func(context.Context, string, string) (*OperationSnapshot, error)
}

func (s *stubNodeClient) StartOperation(
	ctx context.Context,
	request *ExecutionRequest,
) (*OperationSnapshot, error) {
	if s.startOperation != nil {
		return s.startOperation(ctx, request)
	}
	return operation(request.RequestID, StatusPending), nil
}

func (s *stubNodeClient) GetOperation(
	ctx context.Context,
	host string,
	requestID string,
) (*OperationSnapshot, error) {
	if s.getOperation != nil {
		return s.getOperation(ctx, host, requestID)
	}
	return operation(requestID, StatusPending), nil
}

func (s *stubNodeClient) StopOperation(
	ctx context.Context,
	host string,
	requestID string,
) (*OperationSnapshot, error) {
	if s.stopOperation != nil {
		return s.stopOperation(ctx, host, requestID)
	}
	return terminalOperation(requestID, OutcomeStopped), nil
}

func testManager(store Store, client NodeClient) *Manager {
	return newManagerWithStore(store, client, &ManagerConfig{
		ProfilingPolicy:            Policy{MaxJobsPerHost: 2, MaxTotalJobs: 2},
		TracingPolicy:              Policy{MaxJobsPerHost: 2, MaxTotalJobs: 2},
		StatusPollInterval:         time.Hour,
		PendingTimeout:             time.Minute,
		CompletionGracePeriod:      time.Minute,
		NodeUnavailableGracePeriod: time.Minute,
		JobRetentionPeriod:         time.Hour,
	})
}

func testRuntime(manager *Manager, job *Job) *runtime {
	return newRuntime(job, false, &manager.runtimeDeps)
}

func setManagerNow(manager *Manager, now func() time.Time) {
	manager.runtimeDeps.now = now
}

func testJob(id string, status Status, now time.Time) *Job {
	job := &Job{
		ID:               id,
		Kind:             KindProfiling,
		Subtype:          "cpu",
		UserID:           "user-1",
		Hostname:         "node-1",
		ExecutionTimeout: time.Minute,
		Scope:            observation.ScopeTypeHost,
		Spec: testProfilingSpec(&profiling.Spec{
			Type:     profiling.TypeCPU,
			Language: profiling.LanguageGo,
			Mode:     profiling.ModeOnCPU,
		}),
		Status:    status,
		CreatedAt: now,
		UpdatedAt: now,
		revision:  1,
	}
	if isTerminal(status) {
		job.EndedAt = now
		switch status {
		case Status("completed"):
			job.Terminal = &TerminalResult{Outcome: OutcomeCompleted}
		case StatusTerminal:
			job.Terminal = &TerminalResult{Outcome: OutcomeCompleted}
		case Status("failed"):
			job.Terminal = &TerminalResult{
				Outcome: OutcomeFailed,
				Reason:  FailureReasonExecutionFailed, Message: "failed",
			}
		case Status("stopped"):
			job.Terminal = &TerminalResult{Outcome: OutcomeStopped}
		case Status("outcome_unknown"):
			job.Terminal = &TerminalResult{Outcome: OutcomeUnknown}
		}
	}
	return job
}

func testCreateRequest() *CreateRequest {
	return &CreateRequest{
		Kind:             KindProfiling,
		Subtype:          "cpu",
		UserID:           "user-1",
		Hostname:         "node-1",
		ExecutionTimeout: time.Minute,
		Scope:            observation.ScopeTypeHost,
		Spec: testProfilingSpec(&profiling.Spec{
			Type:     profiling.TypeCPU,
			Language: profiling.LanguageGo,
			Mode:     profiling.ModeOnCPU,
		}),
	}
}

func operation(requestID string, status Status) *OperationSnapshot {
	return &OperationSnapshot{
		RequestID: requestID,
		Status:    status,
		Kind:      KindProfiling,
		StartedAt: ptr(time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)),
		CreatedAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
	}
}

func terminalOperation(requestID string, outcome Outcome) *OperationSnapshot {
	return &OperationSnapshot{
		RequestID: requestID,
		Kind:      KindProfiling,
		Status:    StatusTerminal,
		Terminal:  &TerminalResult{Outcome: outcome},
		CreatedAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
	}
}

func TestManagerCreateClassifiesInvalidRequest(t *testing.T) {
	manager := testManager(newMemoryStore(), &stubNodeClient{})

	if _, err := manager.Create(t.Context(), nil); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("Create(nil) error = %v, want ErrInvalidQuery", err)
	}
}

func TestManagerCreateTreatsEachRequestAsIndependent(t *testing.T) {
	release := make(chan struct{})
	nodeClient := &stubNodeClient{startOperation: func(
		context.Context,

		*ExecutionRequest,
	) (*OperationSnapshot, error) {
		<-release
		return nil, &ExecutionError{
			Reason:  FailureReasonNodeUnavailable,
			Message: "Node unavailable",
		}
	}}
	manager := testManager(newMemoryStore(), nodeClient)

	request := testCreateRequest()
	request.Spec = testProfilingSpec(&profiling.Spec{
		Type:        profiling.TypeCPU,
		Language:    profiling.LanguageGo,
		Mode:        profiling.ModeOnCPU,
		HostCPUList: "3,1-3",
	})
	first, err := manager.Create(t.Context(), request)
	if err != nil {
		t.Fatalf("first Create() error = %v", err)
	}
	if string(first.Spec) != string(request.Spec) {
		t.Fatal("Job changed its business specification")
	}
	parsedID, err := uuid.Parse(first.ID)
	if err != nil {
		t.Fatalf("parse first Create() ID %q: %v", first.ID, err)
	}
	if parsedID.String() != first.ID {
		t.Fatalf("first Create() ID = %q, want canonical UUID", first.ID)
	}
	second, err := manager.Create(t.Context(), testCreateRequest())
	if err != nil {
		t.Fatalf("second Create() error = %v", err)
	}
	if first.ID == second.ID {
		t.Fatalf("independent Create() IDs are both %q", first.ID)
	}
	if _, err := manager.Create(t.Context(), testCreateRequest()); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("third Create() error = %v, want ErrQuotaExceeded", err)
	}

	close(release)
	if err := manager.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestManagerListPageUsesLookahead(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	manager := testManager(newMemoryStore(
		testJob("job-1", StatusTerminal, now),
		testJob("job-2", StatusTerminal, now),
	), &stubNodeClient{})

	first, err := manager.ListPage(t.Context(), &Query{Limit: 1})
	if err != nil {
		t.Fatalf("ListPage() first page error = %v", err)
	}
	if len(first.Items) != 1 || !first.HasMore {
		t.Fatalf("ListPage() first page = (%d items, has_more=%t)", len(first.Items), first.HasMore)
	}

	last, err := manager.ListPage(t.Context(), &Query{Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("ListPage() last page error = %v", err)
	}
	if len(last.Items) != 1 || last.HasMore {
		t.Fatalf("ListPage() last page = (%d items, has_more=%t)", len(last.Items), last.HasMore)
	}
}

func TestManagerShutdownCancelsBlockedSupervisor(t *testing.T) {
	started := make(chan struct{})
	client := &stubNodeClient{startOperation: func(
		ctx context.Context,
		_ *ExecutionRequest,
	) (*OperationSnapshot, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	manager := testManager(newMemoryStore(), client)

	if _, err := manager.Create(t.Context(), testCreateRequest()); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("supervisor did not start the Node request")
	}

	shutdownCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := manager.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestManagerCreateRejectsJobAfterShutdown(t *testing.T) {
	manager := testManager(newMemoryStore(), &stubNodeClient{})
	if err := manager.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	_, err := manager.Create(t.Context(), testCreateRequest())
	if !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("Create() error = %v, want ErrShuttingDown", err)
	}
}

func TestManagerStopBeforeDispatchPersistsUserIntent(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	pendingJob := testJob("job-1", StatusPending, now)
	store := newMemoryStore(pendingJob)
	manager := testManager(store, &stubNodeClient{})
	setManagerNow(manager, func() time.Time { return now.Add(time.Second) })
	runtime := testRuntime(manager, pendingJob)
	manager.mu.Lock()
	manager.registerLocked(runtime)
	manager.mu.Unlock()

	stopped, err := manager.Stop(t.Context(), pendingJob.ID)
	if err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if stopped.Status != StatusTerminal || stopped.Terminal == nil || stopped.Terminal.Outcome != OutcomeStopped {
		t.Fatalf("Stop() status = %q, want terminal/stopped", stopped.Status)
	}
	got, err := store.Get(t.Context(), pendingJob.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.Status != StatusTerminal || got.Terminal == nil || got.Terminal.Outcome != OutcomeStopped || got.StopReason != StopReasonUser {
		t.Fatalf("stopped Job = (%q, %q)", got.Status, got.StopReason)
	}
	if got.EndedAt.IsZero() {
		t.Fatal("stopped Job did not retain the terminal timestamp")
	}
}

func TestManagerStopRejectsActiveJobWithoutRuntime(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	activeJob := testJob("job-1", StatusPending, now)
	manager := testManager(newMemoryStore(activeJob), &stubNodeClient{})

	_, err := manager.Stop(t.Context(), activeJob.ID)
	if !errors.Is(err, ErrJobNotSupervised) {
		t.Fatalf("Stop() error = %v, want ErrJobNotSupervised", err)
	}
	if errors.Is(err, ErrPersistence) {
		t.Fatalf("Stop() error = %v, must not be ErrPersistence", err)
	}
}

type recoveringStore struct {
	*memoryStore
	pages     int
	listHook  func(context.Context, int) error
	closeHook func()
}

func (s *recoveringStore) List(ctx context.Context, query *Query) ([]*Job, error) {
	s.pages++
	if s.listHook != nil {
		if err := s.listHook(ctx, s.pages); err != nil {
			return nil, err
		}
	}
	jobs, err := s.memoryStore.List(ctx, query)
	if err != nil {
		return nil, err
	}
	// Completed Jobs disappear from the next query while recovery is in progress.
	s.mu.Lock()
	for _, job := range jobs {
		s.jobs[job.ID].Status = StatusTerminal
	}
	s.mu.Unlock()
	return jobs, nil
}

func (s *recoveringStore) Close() error {
	if s.closeHook != nil {
		s.closeHook()
	}
	return s.memoryStore.Close()
}

func TestManagerRecoversAllBatchesWhileStatusesChange(t *testing.T) {
	const count = 2001
	jobs := make([]*Job, 0, count)
	for i := 0; i < count; i++ {
		jobs = append(jobs, testJob(fmt.Sprintf("job-%05d", i), StatusRunning, time.Now()))
	}
	store := &recoveringStore{memoryStore: newMemoryStore(jobs...)}
	started := make(chan context.Context, 1)
	client := &stubNodeClient{getOperation: func(ctx context.Context, _, _ string) (*OperationSnapshot, error) {
		select {
		case started <- ctx:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	manager := testManager(store, client)
	manager.runtimeDeps.policy.statusPollInterval = time.Millisecond
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	startupCtx, cancelStartup := context.WithCancel(t.Context())
	defer cancelStartup()
	if err := manager.start(startupCtx); err != nil {
		t.Fatal(err)
	}
	cancelStartup()
	if got := manager.recoveredJobs.Load(); got != count {
		t.Fatalf("recovered=%d, want %d", got, count)
	}
	if store.pages != 3 {
		t.Fatalf("read %d batches, want 3", store.pages)
	}
	select {
	case ctx := <-started:
		if err := ctx.Err(); err != nil {
			t.Errorf("recovered supervisor canceled with startup context: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("no recovered supervisor started a Node request")
	}
}

func TestManagerListPageZeroDoesNotReadProbe(t *testing.T) {
	store := &recoveringStore{memoryStore: newMemoryStore(testJob("job-1", StatusRunning, time.Now()))}
	manager := testManager(store, &stubNodeClient{})
	page, err := manager.ListPage(t.Context(), &Query{Limit: 0})
	if !errors.Is(err, ErrInvalidQuery) || page != nil || store.pages != 0 {
		t.Fatalf("page=%+v error=%v reads=%d", page, err, store.pages)
	}
}

func TestManagerRecoveryFailureDrainsSupervisorsBeforeClosingStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	jobs := make([]*Job, jobBatchSize)
	for i := range jobs {
		jobs[i] = testJob(fmt.Sprintf("job-%05d", i), StatusRunning, time.Now())
	}
	started := make(chan struct{})
	var startOnce sync.Once
	client := &stubNodeClient{getOperation: func(ctx context.Context, _, _ string) (*OperationSnapshot, error) {
		startOnce.Do(func() { close(started) })
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	listErr := errors.New("second recovery batch failed")
	store := &recoveringStore{
		memoryStore: newMemoryStore(jobs...),
		listHook: func(ctx context.Context, page int) error {
			if page != 2 {
				return nil
			}
			// Fail with a Node request in flight and no usable startup context for rollback.
			select {
			case <-started:
				cancel()
				return listErr
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	manager := testManager(store, client)
	manager.runtimeDeps.policy.statusPollInterval = time.Millisecond
	activeAtClose := make(chan int, 2)
	store.closeHook = func() {
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		activeAtClose <- len(manager.active)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})

	if err := manager.start(ctx); !errors.Is(err, listErr) || store.pages != 2 {
		t.Fatalf("start() error = %v after %d batches, want %v after 2 batches", err, store.pages, listErr)
	}
	select {
	case active := <-activeAtClose:
		if active != 0 {
			t.Errorf("store closed with %d active supervisors, want 0", active)
		}
	default:
		t.Error("start() returned before closing the store")
	}
	if active := manager.Stats().Active; len(active) != 0 {
		t.Errorf("active jobs after recovery failure = %v, want none", active)
	}
}

func testProfilingSpec(spec *profiling.Spec) Spec {
	data, err := json.Marshal(profiling.ExecutionSpec{
		Spec:            *spec,
		DurationSeconds: 60,
	})
	if err != nil {
		panic(err)
	}
	return data
}

func ptr[T any](value T) *T { return &value }
