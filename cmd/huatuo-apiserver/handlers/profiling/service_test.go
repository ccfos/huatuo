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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/jobquery"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/storage/driver"
	_ "github.com/ccfos/huatuo/internal/storage/elasticsearch"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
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
	service, err := NewService(&job.Manager{}, nil, config.ProfilingConfig{})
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

func TestFlamegraphViewURLOmittedForMissingStoreOrFailedJob(t *testing.T) {
	service, err := NewService(
		&job.Manager{},
		nil,
		config.ProfilingConfig{DashboardBaseURL: "https://grafana.example/d"},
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
		Spec: testProfileSpec(&profilingdomain.Spec{
			Type: profilingdomain.TypeCPU,
		}),
	}

	resultURL, err := service.FlamegraphViewURL(t.Context(), completed)
	if err != nil {
		t.Fatalf("FlamegraphViewURL() error = %v", err)
	}
	if resultURL != nil {
		t.Fatalf("FlamegraphViewURL() = %q without publication store, want nil", *resultURL)
	}

	failed := *completed
	failed.Status = job.StatusTerminal
	failed.Terminal = &job.TerminalResult{
		Outcome: job.OutcomeFailed,
		Reason:  job.FailureReasonExecutionFailed, Message: "failed",
	}
	if resultURL, err := service.FlamegraphViewURL(t.Context(), &failed); err != nil || resultURL != nil {
		t.Fatalf("failed FlamegraphViewURL() = (%v, %v)", resultURL, err)
	}
}

func TestBuildDashboardURL(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	newJob := func(scope observation.Scope, profileType profilingdomain.Type) *job.Job {
		return &job.Job{
			ID:          "job-1",
			Hostname:    "routing-address",
			Scope:       scope,
			ContainerID: "container+1&debug",
			CreatedAt:   base,
			EndedAt:     base.Add(time.Minute),
			Subtype:     string(profileType),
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
			wantPath:       "/d/huatuo-continuous-profiling",
			wantScopeKey:   "var-hostname",
			wantScopeValue: "node+1&debug",
		},
		{
			name:           "host irq",
			baseURL:        "https://grafana.example/d/",
			input:          newJob(observation.ScopeTypeHost, profilingdomain.TypeIRQ),
			wantPath:       "/d/huatuo-continuous-profiling",
			wantScopeKey:   "var-hostname",
			wantScopeValue: "node+1&debug",
		},
		{
			name:           "container memory",
			baseURL:        "https://grafana.example/d/",
			input:          newJob(observation.ScopeTypeContainer, profilingdomain.TypeMemory),
			wantPath:       "/d/huatuo-continuous-profiling",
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
			name:    "missing profiling subtype",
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
			got := buildDashboardURL(tt.baseURL, tt.input, "example", "node+1&debug", "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds")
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
			if got := query.Get("var-tracer_task_id"); got != "job-1" {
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

func TestNewServiceRequiresJobManager(t *testing.T) {
	_, err := NewService(nil, nil, config.ProfilingConfig{})
	if err == nil || !strings.Contains(err.Error(), "job manager is required") {
		t.Fatalf("NewService() error = %v", err)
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
			want:  jobquery.ErrWindowExceeded,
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

func TestFlamegraphViewURLHidesStorageFailures(t *testing.T) {
	for _, field := range []string{"region", "profile_type"} {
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
				want:   jobquery.ErrWindowExceeded,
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
						response = `{"found":true,"_id":"profiling-publication:d0000000000000000010","_source":{"tracer_task_id":"d0000000000000000010","published_at":"2026-11-01T00:00:00Z"}}`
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
				store, err := profilingstore.NewFromConfig(t.Context(), &profilingstore.Config{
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
				service, err := NewService(&job.Manager{}, store, config.ProfilingConfig{DashboardBaseURL: "https://profiles.example/d"})
				if err != nil {
					t.Fatal(err)
				}
				now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
				result, err := service.FlamegraphViewURL(t.Context(), &job.Job{
					ID:        "d0000000000000000010",
					Status:    job.StatusTerminal,
					Terminal:  &job.TerminalResult{Outcome: job.OutcomeCompleted},
					CreatedAt: now,
					EndedAt:   now.Add(time.Minute),
				})
				if !failedRead.Load() || result != nil || !errors.Is(err, tc.want) {
					t.Fatalf("FlamegraphViewURL()=(%v,%v), fault reached=%v; want %v", result, err, failedRead.Load(), tc.want)
				}
				if errors.Is(err, driver.ErrResultWindowExceeded) || strings.Contains(err.Error(), "private-") {
					t.Fatalf("FlamegraphViewURL exposed backend error: %v", err)
				}
			})
		}
	}
}

func testProfileSpec(input *profilingdomain.Spec) job.Spec {
	spec := *input
	if spec.Type != profilingdomain.TypeIRQ && spec.Language == "" {
		spec.Language = profilingdomain.LanguageGo
	}
	if spec.Mode == "" {
		if spec.Type == profilingdomain.TypeIRQ {
			spec.Mode = profilingdomain.ModeSoftIRQ
		} else {
			spec.Mode = profilingdomain.ModeOnCPU
		}
	}
	data, err := json.Marshal(profilingdomain.ExecutionSpec{
		Spec:            spec,
		DurationSeconds: 60,
	})
	if err != nil {
		panic(err)
	}
	return data
}

func TestCreateRejectsInvalidProfilingCombinationBeforeJobAdmission(t *testing.T) {
	service, err := NewService(&job.Manager{}, nil, config.ProfilingConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		language profilingdomain.Language
		scope    observation.Scope
		want     string
	}{
		{
			name:     "IRQ language",
			language: profilingdomain.LanguageC,
			scope:    observation.ScopeTypeHost,
			want:     "language",
		},
		{
			name:  "IRQ container scope",
			scope: observation.ScopeTypeContainer,
			want:  "scope",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.Create(t.Context(), auth.Principal{ID: "user"}, &CreateInput{
				Hostname:        "node",
				DurationSeconds: 10,
				Scope:           tc.scope,
				ContainerID:     "container",
				Spec: profilingdomain.Spec{
					Type:     profilingdomain.TypeIRQ,
					Mode:     profilingdomain.ModeSoftIRQ,
					Language: tc.language,
				},
			})
			if !errors.Is(err, job.ErrInvalidQuery) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid business request reached Job admission: %v", err)
			}
		})
	}
}
