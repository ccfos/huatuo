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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/profiling/perfetto"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/storage/driver"
	_ "github.com/ccfos/huatuo/internal/storage/elasticsearch"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestValidateCreateInput(t *testing.T) {
	valid := CreateInput{
		Hostname:        "node-1",
		DurationSeconds: 60,
		Scope:           observation.ScopeTypeHost,
		Spec: profilingdomain.Spec{
			Type:     profilingdomain.TypeCPU,
			Language: profilingdomain.LanguageGo,
			Mode:     profilingdomain.ModeOnCPU,
		},
	}
	tests := []struct {
		name    string
		mutate  func(*CreateInput)
		wantErr string
	}{
		{name: "valid"},
		{
			name: "untrimmed hostname",
			mutate: func(input *CreateInput) {
				input.Hostname = " node-1"
			},
			wantErr: "hostname",
		},
		{name: "minimum positive duration", mutate: func(input *CreateInput) { input.DurationSeconds = 1 }},
		{
			name: "zero duration",
			mutate: func(input *CreateInput) {
				input.DurationSeconds = 0
			},
			wantErr: "duration_seconds",
		},
		{
			name: "negative duration",
			mutate: func(input *CreateInput) {
				input.DurationSeconds = -1
			},
			wantErr: "duration_seconds",
		},
		{
			name: "overflowing duration",
			mutate: func(input *CreateInput) {
				input.DurationSeconds = math.MaxInt64
			},
			wantErr: "duration_seconds",
		},
		{
			name: "non-positive duration",
			mutate: func(input *CreateInput) {
				input.DurationSeconds = 0
			},
			wantErr: "duration_seconds",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := valid
			if tt.mutate != nil {
				tt.mutate(&input)
			}
			err := validateCreateInput(&input)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("validateCreateInput() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("validateCreateInput() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestCreateRejectsInvalidDurationAtServiceBoundary(t *testing.T) {
	service, err := NewService(&job.Manager{}, nil, nil, Config{})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	input := &CreateInput{
		Hostname:        "node-1",
		DurationSeconds: 0,
		Scope:           observation.ScopeTypeHost,
		Spec: profilingdomain.Spec{
			Type:     profilingdomain.TypeCPU,
			Language: profilingdomain.LanguageGo,
			Mode:     profilingdomain.ModeOnCPU,
		},
	}
	_, err = service.Create(t.Context(), auth.Principal{}, input)
	if !errors.Is(err, job.ErrInvalidQuery) {
		t.Fatalf("Create() error = %v, want ErrInvalidQuery", err)
	}
}

func TestRecordingRequiresConfiguredReader(t *testing.T) {
	s := &Service{}
	input := &CreateInput{
		Hostname: "node-1", DurationSeconds: 5, Scope: observation.ScopeTypeHost,
		Spec: profilingdomain.Spec{
			Type: profilingdomain.TypeCPU, Language: profilingdomain.LanguageC,
			Mode: profilingdomain.ModeOnCPU, ResultKind: profilingdomain.ResultRecording,
		},
	}
	if _, err := s.Create(t.Context(), auth.Principal{}, input); !errors.Is(err, ErrResultStoreUnavailable) {
		t.Fatalf("recording without reader: %v", err)
	}
}

func TestPublishedResultsMissingMarker(t *testing.T) {
	for _, status := range []job.Status{job.StatusPending, job.StatusRunning, job.StatusStopping, job.StatusTerminal} {
		want := ErrResultNotReady
		if status == job.StatusTerminal {
			want = ErrResultNotFound
		}
		if err := missingPublication(&job.Job{ID: "job-1", Status: status}); !errors.Is(err, want) {
			t.Errorf("%s: missing publication = %v, want %v", status, err, want)
		}
	}
}

func TestResultURLRequiresPublishedCompleteResult(t *testing.T) {
	service, err := NewService(
		&job.Manager{},
		nil,
		nil,
		Config{DashboardBaseURL: "https://grafana.example/d"},
	)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	completed := &job.Job{
		ID:        "job-1",
		Kind:      job.KindProfiling,
		Hostname:  "node+1&debug",
		Scope:     observation.ScopeTypeHost,
		Status:    job.StatusTerminal,
		Terminal:  &job.TerminalResult{Outcome: job.OutcomeCompleted},
		CreatedAt: base,
		EndedAt:   base.Add(time.Minute),
		Spec: job.Spec{Profiling: &profilingdomain.Spec{
			Type: profilingdomain.TypeCPU,
		}},
	}

	resultURL, err := service.ResultURL(t.Context(), completed)
	if err != nil {
		t.Fatalf("ResultURL() error = %v", err)
	}
	if resultURL != nil {
		t.Fatalf("ResultURL() = %q without publication store, want nil", *resultURL)
	}

	failed := *completed
	failed.Status = job.StatusTerminal
	failed.Terminal = &job.TerminalResult{
		Outcome: job.OutcomeFailed,
		Reason:  job.FailureReasonExecutionFailed, Message: "failed",
	}
	if resultURL, err := service.ResultURL(t.Context(), &failed); err != nil || resultURL != nil {
		t.Fatalf("failed ResultURL() = (%v, %v)", resultURL, err)
	}
}

func TestBuildDashboardURL(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	newJob := func(scope observation.Scope, profileType profilingdomain.Type) *job.Job {
		return &job.Job{
			ID:          "job-1",
			Hostname:    "127.0.0.1",
			Scope:       scope,
			ContainerID: "container+1&debug",
			CreatedAt:   base,
			EndedAt:     base.Add(time.Minute),
			Spec: job.Spec{Profiling: &profilingdomain.Spec{
				Type: profileType,
			}},
		}
	}
	tests := []struct {
		name           string
		baseURL        string
		input          *job.Job
		wantPath       string
		wantScopeKey   string
		wantScopeValue string
	}{
		{
			name:           "host cpu",
			baseURL:        "https://grafana.example/d/",
			input:          newJob(observation.ScopeTypeHost, profilingdomain.TypeCPU),
			wantPath:       "/d/continuous-profiling",
			wantScopeKey:   "var-hostname",
			wantScopeValue: "node+1&debug",
		},
		{
			name:           "host irq",
			baseURL:        "https://grafana.example/d/",
			input:          newJob(observation.ScopeTypeHost, profilingdomain.TypeIRQ),
			wantPath:       "/d/continuous-profiling",
			wantScopeKey:   "var-hostname",
			wantScopeValue: "node+1&debug",
		},
		{
			name:           "container memory",
			baseURL:        "https://grafana.example/d/",
			input:          newJob(observation.ScopeTypeContainer, profilingdomain.TypeMemory),
			wantPath:       "/d/continuous-profiling",
			wantScopeKey:   "var-container_id",
			wantScopeValue: "container+1&debug",
		},
		{
			name:    "missing base url",
			input:   newJob(observation.ScopeTypeHost, profilingdomain.TypeCPU),
			baseURL: "",
		},
		{
			name:    "missing job",
			baseURL: "https://grafana.example/d",
		},
		{
			name:    "missing profiling spec",
			baseURL: "https://grafana.example/d",
			input:   &job.Job{},
		},
		{
			name:    "unsupported scope",
			baseURL: "https://grafana.example/d",
			input:   newJob(observation.ScopeTypeUnknown, profilingdomain.TypeCPU),
		},
		{
			name:    "unsupported profile type",
			baseURL: "https://grafana.example/d",
			input:   newJob(observation.ScopeTypeHost, profilingdomain.TypeLock),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildDashboardURL(tt.baseURL, tt.input, &profilequery.Selector{DocumentFilter: profilingstore.Filter{
				Region: "example", Hostname: "node+1&debug", ProfileType: profilingdomain.ProfileTypeOffCpuSample,
				StartTime: base, EndTime: base.Add(time.Minute + time.Second),
			}})
			if tt.wantPath == "" {
				if got != nil {
					t.Fatalf("buildDashboardURL() = %q, want nil", *got)
				}
				return
			}
			if got == nil {
				t.Fatal("buildDashboardURL() = nil, want URL")
			}
			parsed, err := url.Parse(*got)
			if err != nil {
				t.Fatalf("url.Parse(%q) error = %v", *got, err)
			}
			if parsed.Path != tt.wantPath {
				t.Fatalf("buildDashboardURL() path = %q, want %q", parsed.Path, tt.wantPath)
			}
			query := parsed.Query()
			if query.Get("var-region") != "example" || query.Get("var-type") != "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds" {
				t.Fatalf("result metadata missing from URL: %v", query)
			}
			wantScope := "NOT _exists_:container_id"
			if tt.input.Scope == observation.ScopeTypeContainer {
				wantScope = "_exists_:container_id"
			}
			if query.Get("var-scope") != wantScope {
				t.Fatalf("scope = %q, want %q", query.Get("var-scope"), wantScope)
			}
			if got := query.Get(tt.wantScopeKey); got != tt.wantScopeValue {
				t.Errorf("buildDashboardURL() scope = %q, want %q", got, tt.wantScopeValue)
			}
			if got := query.Get("var-task_id"); got != "job-1" {
				t.Errorf("buildDashboardURL() tracer ID = %q, want %q", got, "job-1")
			}
			if got := query.Get("from"); got != "1787572800000" {
				t.Errorf("buildDashboardURL() from = %q", got)
			}
			if got := query.Get("to"); got != "1787572861000" {
				t.Errorf("buildDashboardURL() to = %q", got)
			}
		})
	}
}

func TestNormalizePage(t *testing.T) {
	limit, offset := NormalizePage(nil, nil)
	if limit != 100 || offset != 0 {
		t.Fatalf("NormalizePage(nil, nil) = (%d, %d)", limit, offset)
	}
	customLimit, customOffset := 25, 50
	limit, offset = NormalizePage(&customLimit, &customOffset)
	if limit != customLimit || offset != customOffset {
		t.Fatalf("NormalizePage(custom) = (%d, %d)", limit, offset)
	}
}

func TestNewServiceRequiresJobManager(t *testing.T) {
	_, err := NewService(nil, nil, nil, Config{})
	if err == nil || !strings.Contains(err.Error(), "job manager is required") {
		t.Fatalf("NewService() error = %v", err)
	}
}

func TestNormalizePagePreservesExplicitZero(t *testing.T) {
	zero := 0
	limit, offset := NormalizePage(&zero, &zero)
	if limit != 0 || offset != 0 {
		t.Fatalf("explicit zero normalized to limit=%d offset=%d", limit, offset)
	}
}

func TestNormalizeResultStoreErrorHidesBackend(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cause, want error
	}{
		{
			name:  "window",
			cause: driver.ErrResultWindowExceeded,
			want:  ErrResultWindowExceeded,
		},
		{
			name:  "other storage failure",
			cause: driver.ErrInvalidQuery,
			want:  ErrResultStoreUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := fmt.Errorf("private-index: private backend diagnostics: %w", tc.cause)
			err := normalizeResultStoreError(t.Context(), "request-a", cause)
			if !errors.Is(err, tc.want) || errors.Is(err, tc.cause) || strings.Contains(err.Error(), "private") {
				t.Fatalf("result error=%v", err)
			}
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := normalizeResultStoreError(ctx, "request-a", driver.ErrQueryTimeout); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled result query=%v", err)
	}
}

func TestResultURLHidesStorageFailures(t *testing.T) {
	for _, field := range []string{"region", "hostname", "profile_type"} {
		backendField := field
		if field == "profile_type" {
			backendField = "profile_data.profile_type"
		}

		for _, tc := range []struct {
			name   string
			status int
			body   string
			want   error
		}{
			{
				name:   "window",
				status: http.StatusBadRequest,
				body:   `{"error":{"type":"illegal_argument_exception","reason":"Result window is too large; index.max_result_window private-backend-diagnostics"},"status":400}`,
				want:   ErrResultWindowExceeded,
			},
			{
				name:   "unavailable",
				status: http.StatusInternalServerError,
				body:   `{"error":{"type":"search_exception","reason":"private-backend-diagnostics"},"status":500}`,
				want:   ErrResultStoreUnavailable,
			},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				var failedRead atomic.Bool
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					var response string
					switch {
					case r.URL.Path == "/":
						response = `{"version":{"number":"8.15.5"}}`
					case strings.Contains(r.URL.Path, "/_doc/"):
						response = `{"found":true,"_id":"profiling-publication:job-a","_source":{"request_id":"job-a","published_at":"2026-11-01T00:00:00Z"}}`
					case strings.HasSuffix(r.URL.Path, "/_search"):
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							http.Error(w, "read request", http.StatusBadRequest)
							return
						}
						if bytes.Contains(body, []byte(`"`+backendField+`.keyword"`)) {
							failedRead.Store(true)
							w.WriteHeader(tc.status)
							response = tc.body
						} else {
							response = `{"timed_out":false,"_shards":{"failed":0},"aggregations":{"terms":{"buckets":[{"key":"test","doc_count":1}]}}}`
						}
					default:
						t.Errorf("unexpected backend request: %s", r.URL.Path)
						http.Error(w, "unexpected request", http.StatusBadRequest)
						return
					}
					if _, err := w.Write([]byte(response)); err != nil {
						t.Error(err)
					}
				}))
				t.Cleanup(backend.Close)
				store, err := profilingstore.NewFromConfig(t.Context(), profilingstore.Config{
					Addresses: []string{backend.URL},
					Index:     "private-index",
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := store.Close(context.WithoutCancel(t.Context())); err != nil {
						t.Error(err)
					}
				})
				service, err := NewService(&job.Manager{}, store, nil, Config{DashboardBaseURL: "https://profiles.example/d"})
				if err != nil {
					t.Fatal(err)
				}
				now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
				result, err := service.ResultURL(t.Context(), &job.Job{
					ID:        "job-a",
					Status:    job.StatusTerminal,
					Terminal:  &job.TerminalResult{Outcome: job.OutcomeCompleted},
					CreatedAt: now,
					EndedAt:   now.Add(time.Minute),
				})
				if !failedRead.Load() || result != nil || !errors.Is(err, tc.want) {
					t.Fatalf("ResultURL()=(%v,%v), fault reached=%v; want %v", result, err, failedRead.Load(), tc.want)
				}
				if errors.Is(err, driver.ErrResultWindowExceeded) || strings.Contains(err.Error(), "private-") {
					t.Fatalf("ResultURL exposed backend error: %v", err)
				}
			})
		}
	}
}

func TestRecordingURL(t *testing.T) {
	task := &job.Job{
		ID: "task", Scope: observation.ScopeTypeHost, CreatedAt: time.Unix(100, 0), EndedAt: time.Unix(103, 0),
		Status: job.StatusTerminal, Terminal: &job.TerminalResult{},
		Spec: job.Spec{Profiling: &profilingdomain.Spec{Type: profilingdomain.TypeCPU, ResultKind: profilingdomain.ResultRecording}},
	}
	source := &publicationSource{bounds: &profilingdomain.RecordingTimeRange{StartUnixNS: 14_000_000_001, EndUnixNS: 17_000_000_000}}
	s := &Service{dashboardBaseURL: "https://grafana.example/team/d", recordings: newRecordingReader(source)}
	for _, outcome := range []job.Outcome{job.OutcomeCompleted, job.OutcomeFailed, job.OutcomeStopped, job.OutcomeUnknown} {
		task.Terminal.Outcome = outcome
		for _, published := range []bool{false, true} {
			source.published = published
			source.checked = ""
			got, err := s.ResultURL(t.Context(), task)
			if err != nil || source.checked != task.ID || (got != nil) != published ||
				(got != nil && *got != "https://grafana.example/team/d/continuous-profiling?from=14000&orgId=1&to=17001&var-container_id=%24__all&var-hostname=node&var-region=test&var-scope=NOT+_exists_%3Acontainer_id&var-task_id=task&var-type=native.oncpu") {
				t.Fatalf("outcome=%s published=%v, URL=%v, err=%v", outcome, published, got, err)
			}
		}
	}
	source.bounds = nil
	if got, err := s.ResultURL(t.Context(), task); err != nil || got != nil {
		t.Fatalf("recording without reliable wall time: %v, %v", got, err)
	}
	source.err = context.DeadlineExceeded
	if got, err := s.ResultURL(t.Context(), task); err != nil || got != nil {
		t.Fatalf("publication unavailable: %v, %v", got, err)
	}
	source.checked = ""
	task.EndedAt = time.Time{}
	if got, err := s.ResultURL(t.Context(), task); err != nil || got != nil || source.checked != "" {
		t.Fatalf("unfinished task: %v, %v, checked=%s", got, err, source.checked)
	}
}

func TestRecordingURLCoversCapture(t *testing.T) {
	const second = 1_000_000_000
	meta := oncpu.Metadata{
		TaskID: "task", HostID: "node", BootID: "boot", StartNS: second, EndNS: 6 * second,
		Clocks: []oncpu.ClockSnapshot{
			{MonotonicNS: second, RealtimeBeforeNS: 101 * second, RealtimeAfterNS: 101 * second},
			{MonotonicNS: 6 * second, RealtimeBeforeNS: 106 * second, RealtimeAfterNS: 106 * second},
		},
	}
	hits := make([]oncpu.Hit, 500)
	for i := range hits {
		frame := "middle"
		if i < 100 {
			frame = "first"
		} else if i >= 400 {
			frame = "last"
		}
		hits[i] = oncpu.Hit{
			KernelObservedNS: uint64(1005+10*i) * 1_000_000, Count: 1, PID: 1, TID: 1, Comm: "worker",
			UserFrames: []types.ProfileFrame{{Name: frame}},
		}
	}
	var body bytes.Buffer
	enc, err := perfetto.NewOnCPUEncoder(&body, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := enc.WriteBatch(hits, 0); err != nil {
		t.Fatal(err)
	}
	if err := enc.Finish(&meta); err != nil {
		t.Fatal(err)
	}
	recording, err := perfetto.DecodeOnCPU(t.Context(), body.Bytes(), profilingdomain.MaxRecordingHits)
	if err != nil {
		t.Fatal(err)
	}
	source := &publicationSource{published: true, bounds: meta.UnixTimeRange()}
	s := &Service{dashboardBaseURL: "https://grafana.example/d", recordings: newRecordingReader(source)}
	for _, shift := range []int64{0, -3, 3, -8} {
		task := &job.Job{
			ID: meta.TaskID, Scope: observation.ScopeTypeHost, CreatedAt: time.Unix(100+shift, 0), EndedAt: time.Unix(107+shift, 0),
			Status: job.StatusTerminal, Terminal: &job.TerminalResult{},
			Spec: job.Spec{Profiling: &profilingdomain.Spec{Type: profilingdomain.TypeCPU, ResultKind: profilingdomain.ResultRecording}},
		}
		link, err := s.ResultURL(t.Context(), task)
		if err != nil || link == nil {
			t.Fatalf("shift %d: missing URL: %v", shift, err)
		}
		u, err := url.Parse(*link)
		if err != nil {
			t.Fatal(err)
		}
		start, err := strconv.ParseInt(u.Query().Get("from"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		end, err := strconv.ParseInt(u.Query().Get("to"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		graph, err := profilequery.SelectOnCPU(t.Context(), recording, profilequery.OnCPUSelection{TimeBasis: "unix_ms", Start: start, End: end})
		if err != nil {
			t.Errorf("shift %d: %v", shift, err)
			continue
		}
		g := graph.Flamegraph
		if g.Total != 5*second || !slices.Contains(g.Names, "first") || !slices.Contains(g.Names, "last") {
			t.Errorf("shift %d: total=%d, stacks=%v", shift, g.Total, g.Names)
		}
	}
	sel := profilequery.OnCPUSelection{TimeBasis: "unix_ms", Start: 101000, End: 101020}
	graph, err := profilequery.SelectOnCPU(t.Context(), recording, sel)
	if err != nil || graph.Flamegraph.Total != 20_000_000 || slices.Contains(graph.Flamegraph.Names, "last") {
		t.Fatalf("manual selection: %v, %v", graph, err)
	}
}

type publicationSource struct {
	bounds *profilingdomain.RecordingTimeRange
	recordingReadFunc
	checked   string
	published bool
	err       error
}

func (s *publicationSource) OnCPUInfo(_ context.Context, id string) (*profilingstore.RecordingInfo, error) {
	s.checked = id
	if !s.published {
		return nil, profilingstore.ErrRecordingNotPublished
	}
	return &profilingstore.RecordingInfo{TaskID: id, Region: "test", Hostname: "node", TimeRange: s.bounds}, s.err
}

// Hold reads and calculations independently so overlaps do not depend on timing.
type recordingReadFunc func(context.Context, string) ([]byte, error)

func (recordingReadFunc) SearchOnCPU(context.Context, *profilingstore.Filter, func([]profilingstore.RecordingInfo) error) error {
	panic("direct lookup must not scan publications")
}

func (recordingReadFunc) OnCPUInfo(context.Context, string) (*profilingstore.RecordingInfo, error) {
	panic("selection should load the recording directly")
}

func (f recordingReadFunc) ReadOnCPU(ctx context.Context, taskID string, maxBytes int64) ([]byte, error) {
	if maxBytes != profilingdomain.MaxRecordingBytes {
		return nil, fmt.Errorf("unexpected read limit %d", maxBytes)
	}
	return f(ctx, taskID)
}

func emptyRecording(id string) ([]byte, error) {
	meta := oncpu.Metadata{TaskID: id, HostID: "node", BootID: "boot", EndNS: 10}
	var data bytes.Buffer
	encoder, err := perfetto.NewOnCPUEncoder(&data, 100)
	if err != nil {
		return nil, err
	}
	if err := encoder.Finish(&meta); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func TestRecordingSharesLoadUntilLastSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := make(chan struct{})
		var reads int
		reader := newRecordingReader(recordingReadFunc(func(ctx context.Context, id string) ([]byte, error) {
			reads++
			select {
			case <-start:
				return emptyRecording(id)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}))
		first, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 3)
		entered := make(chan *oncpu.Recording, 3)
		finish := make(chan struct{})
		hold := func(_ context.Context, rec *oncpu.Recording) error {
			entered <- rec
			<-finish
			return nil
		}
		go func() { done <- reader.selectHits(first, "job", hold) }()
		synctest.Wait()
		go func() { done <- reader.selectHits(t.Context(), "job", hold) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller got %v", err)
		}
		close(start)
		rec := <-entered
		// Join after decoding, while the first selection still uses the data.
		go func() { done <- reader.selectHits(t.Context(), "job", hold) }()
		if next := <-entered; next != rec || reads != 1 {
			t.Fatalf("overlap decoded another recording, reads=%d", reads)
		}
		close(finish)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if err := reader.selectHits(t.Context(), "job", hold); err != nil {
			t.Fatal(err)
		}
		if <-entered == rec || reads != 2 || len(reader.loads) != 0 {
			t.Fatalf("unexpected reuse after both selections ended, reads=%d", reads)
		}
	})
}

func TestRecordingAbandonedLoadKeepsBudgetUntilStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopped := make(chan struct{})
		exit := make(chan struct{})
		reader := newRecordingReader(recordingReadFunc(func(ctx context.Context, id string) ([]byte, error) {
			if id == "abandoned" {
				<-ctx.Done()
				close(stopped)
				<-exit
				return nil, ctx.Err()
			}
			return emptyRecording(id)
		}))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 2)
		consume := func(context.Context, *oncpu.Recording) error { return nil }
		for range 2 {
			go func() { done <- reader.selectHits(ctx, "abandoned", consume) }()
		}
		synctest.Wait()
		cancel()
		for range 2 {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled selection got %v", err)
			}
		}
		<-stopped
		if !reader.reserve() {
			t.Fatal("missing second slot for a download")
		}
		err := reader.selectHits(t.Context(), "other", consume)
		if !errors.Is(err, ErrResultStoreUnavailable) {
			t.Fatalf("abandoned read still running, got %v", err)
		}
		close(exit)
		synctest.Wait()
		if err := reader.selectHits(t.Context(), "other", consume); err != nil {
			t.Fatal(err)
		}
		<-reader.loads
		if len(reader.active) != 0 || len(reader.loads) != 0 {
			t.Fatal("abandoned read retained after completion")
		}
	})
}

func TestRecordingSelectionLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := newRecordingReader(recordingReadFunc(func(_ context.Context, id string) ([]byte, error) {
			return emptyRecording(id)
		}))
		done := make(chan error, maxRecordingUsers)
		finish := make(chan struct{})
		var entered atomic.Int32
		hold := func(context.Context, *oncpu.Recording) error {
			entered.Add(1)
			<-finish
			return nil
		}
		for range maxRecordingUsers - 1 {
			go func() { done <- reader.selectHits(t.Context(), "job", hold) }()
		}
		synctest.Wait()
		waiter, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { done <- reader.selectHits(waiter, "job", hold) }()
		synctest.Wait()
		if got := entered.Load(); got != maxRecordingReads {
			t.Fatalf("running %d selections", got)
		}
		if err := reader.selectHits(t.Context(), "job", hold); !errors.Is(err, ErrResultStoreUnavailable) {
			t.Fatalf("excess selection got %v", err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter got %v", err)
		}
		close(finish)
		for range maxRecordingUsers - 1 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if got := entered.Load(); got != maxRecordingUsers-1 {
			t.Fatalf("completed %d selections", got)
		}
	})
}

func TestRecordingFailureAndTimeoutAllowRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		reader := newRecordingReader(recordingReadFunc(func(ctx context.Context, id string) ([]byte, error) {
			calls++
			switch calls {
			case 1:
				<-ctx.Done()
				return nil, ctx.Err()
			case 2:
				return nil, profilingstore.ErrRecordingNotPublished
			default:
				return emptyRecording(id)
			}
		}))
		consume := func(context.Context, *oncpu.Recording) error { return nil }
		for _, want := range []error{context.DeadlineExceeded, profilingstore.ErrRecordingNotPublished, nil} {
			if err := reader.selectHits(t.Context(), "job", consume); !errors.Is(err, want) {
				t.Fatalf("read %d got %v, want %v", calls, err, want)
			}
		}
	})
}

func TestRecordingWaitSharesSlotAndCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads atomic.Int32
		reader := newRecordingReader(recordingReadFunc(func(_ context.Context, id string) ([]byte, error) {
			reads.Add(1)
			return emptyRecording(id)
		}))
		// Keep both slots occupied until the two dashboards are waiting.
		reader.reserve()
		reader.reserve()
		selectHits := func(context.Context, *oncpu.Recording) error { return nil }
		first, cancelFirst := context.WithCancel(t.Context())
		defer cancelFirst()
		other, cancelOther := context.WithCancel(t.Context())
		defer cancelOther()
		done := make(chan error, 3)
		go func() { done <- reader.selectHits(first, "shared", selectHits) }()
		synctest.Wait()
		go func() { done <- reader.selectHits(t.Context(), "shared", selectHits) }()
		go func() { done <- reader.selectHits(other, "abandoned", selectHits) }()
		synctest.Wait()
		start := time.Now()
		err := reader.selectHits(t.Context(), "overflow", selectHits)
		if !errors.Is(err, ErrResultStoreUnavailable) || !time.Now().Equal(start) {
			t.Fatalf("full queue got %v after %s", err, time.Since(start))
		}
		cancelFirst()
		cancelOther()
		for range 2 {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled waiter got %v", err)
			}
		}
		synctest.Wait()
		if reader.waiting != 1 || reads.Load() != 0 {
			t.Fatalf("waiting=%d reads=%d", reader.waiting, reads.Load())
		}
		<-reader.loads
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if reader.waiting != 0 || len(reader.loads) != 1 || reads.Load() != 1 {
			t.Fatalf("waiting=%d slots=%d reads=%d", reader.waiting, len(reader.loads), reads.Load())
		}
		<-reader.loads
	})
}

func TestRecordingWaitDeadlineIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := newRecordingReader(recordingReadFunc(func(_ context.Context, id string) ([]byte, error) {
			return emptyRecording(id)
		}))
		reader.reserve()
		reader.reserve()
		selectHits := func(context.Context, *oncpu.Recording) error { return nil }
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- reader.selectHits(t.Context(), "job", selectHits) }()
		synctest.Wait()
		time.Sleep(recordingWaitTimeout / 2)
		second := reader.selectHits(t.Context(), "job", selectHits)
		if first := <-done; !errors.Is(first, ErrResultStoreUnavailable) || !errors.Is(second, ErrResultStoreUnavailable) {
			t.Fatalf("first=%v second=%v", first, second)
		}
		if elapsed := time.Since(start); elapsed != recordingWaitTimeout {
			t.Fatalf("late join changed wait to %s", elapsed)
		}
		if reader.waiting != 0 || len(reader.active) != 0 || len(reader.loads) != maxRecordingReads {
			t.Fatal("timed out job retained a wait or released another load's slot")
		}
		<-reader.loads
		if err := reader.selectHits(t.Context(), "job", selectHits); err != nil {
			t.Fatalf("retry after timeout: %v", err)
		}
		<-reader.loads
	})
}
