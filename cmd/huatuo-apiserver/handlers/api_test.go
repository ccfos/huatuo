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

package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/jobquery"
	profilinghandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	tracinghandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/tracing"
	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	"github.com/ccfos/huatuo/internal/job"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestGetReadiness(t *testing.T) {
	response, err := (&APIHandler{}).GetReadiness(
		t.Context(),
		serverapi.GetReadinessRequestObject{},
	)
	if err != nil {
		t.Fatalf("GetReadiness() error = %v", err)
	}
	if _, ok := response.(serverapi.GetReadiness204Response); !ok {
		t.Fatalf("GetReadiness() response = %T, want GetReadiness204Response", response)
	}
}

func TestStartRejectsMissingAuthUsers(t *testing.T) {
	_, err := Start(&ServerOptions{
		ProfilingService: &profilinghandler.Service{},
		TracingService:   &tracinghandler.Service{},
	})
	if err == nil || !strings.Contains(err.Error(), "at least one auth user is required") {
		t.Fatalf("Start() error = %v, want missing auth user error", err)
	}
}

func TestStartRequiresJobServices(t *testing.T) {
	for _, tc := range []struct {
		name      string
		profiling *profilinghandler.Service
		tracing   *tracinghandler.Service
		wantErr   string
	}{
		{
			name:    "missing profiling",
			tracing: &tracinghandler.Service{},
			wantErr: "Profiling service is required",
		},
		{
			name:      "missing tracing",
			profiling: &profilinghandler.Service{},
			wantErr:   "Tracing service is required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Start(&ServerOptions{
				AuthUsers:        []httpserver.UserConfig{{ID: "operator"}},
				ProfilingService: tc.profiling,
				TracingService:   tc.tracing,
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Start() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestMapCommonJobMapsTerminalFailure(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	input := &job.Job{
		ID:               "job-1",
		Hostname:         "node-1",
		ExecutionTimeout: time.Minute,
		Scope:            observation.ScopeTypeHost,
		Status:           job.StatusTerminal,
		CreatedAt:        base,
		UpdatedAt:        base.Add(time.Second),
		EndedAt:          base.Add(time.Minute),
		Terminal: &job.TerminalResult{
			Outcome: job.OutcomeFailed,
			Reason:  job.FailureReasonOperationLost,
			Message: "Node no longer has the Operation",
		},
	}

	got := mapCommonJob(input)
	if got.Status != serverapi.JobStatusTerminal || got.Terminal == nil {
		t.Fatalf("mapCommonJob() = %+v", got)
	}
	if got.Terminal.Outcome != serverapi.JobOutcomeFailed || got.Terminal.Reason == nil ||
		*got.Terminal.Reason != string(job.FailureReasonOperationLost) {
		t.Fatalf("terminal = %+v", got.Terminal)
	}
	if got.EndedAt == nil || !got.EndedAt.Equal(input.EndedAt) {
		t.Fatalf("ended_at = %v", got.EndedAt)
	}
}

func TestMapTracingJobUsesIndependentDomainState(t *testing.T) {
	input := &job.Job{
		ID:               "job-1",
		Kind:             job.KindTracing,
		Hostname:         "node-1",
		ExecutionTimeout: time.Minute,
		Scope:            observation.ScopeTypeHost,
		Status:           job.StatusTerminal,
		Terminal:         &job.TerminalResult{Outcome: job.OutcomeUnknown},
		Spec:             json.RawMessage(`{"cli":"dropwatch","args":["help"]}`),
	}
	got, err := mapTracingJob(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Args) != 1 || got.Args[0] != "help" {
		t.Fatalf("saved job args = %q, want [help]", got.Args)
	}
	if got.Status != serverapi.JobStatusTerminal || got.Terminal == nil ||
		got.Terminal.Outcome != serverapi.JobOutcomeUnknown {
		t.Fatalf("mapTracingJob() = %+v", got)
	}
}

func TestServerAPIErrorMapsStableResultErrors(t *testing.T) {
	tests := []struct {
		err      error
		wantCode apiv1.ErrorCode
	}{
		{err: jobquery.ErrWindowExceeded, wantCode: apiv1.ErrorCodeInvalidRequest},
		{err: jobquery.ErrNotReady, wantCode: serverapi.ErrorCodeResultNotReady},
		{err: profilinghandler.ErrResultNotFound, wantCode: serverapi.ErrorCodeResultNotFound},
		{err: jobquery.ErrUnavailable, wantCode: serverapi.ErrorCodeResultUnavailable},
		{
			err:      errRawResponseTooLarge,
			wantCode: serverapi.ErrorCodeResultTooLarge,
		},
		{
			err:      tracinghandler.ErrResultStoreUnavailable,
			wantCode: apiv1.ErrorCodeServiceUnavailable,
		},
		{err: job.ErrQuotaExceeded, wantCode: serverapi.ErrorCodeQuotaExceeded},
		{err: job.ErrNotFound, wantCode: serverapi.ErrorCodeJobNotFound},
		{err: job.ErrJobNotSupervised, wantCode: apiv1.ErrorCodeServiceUnavailable},
	}
	for _, tt := range tests {
		mapped := serverAPIError(tt.err)
		var apiErr *response.APIError
		if !errors.As(mapped, &apiErr) || apiErr.Code != tt.wantCode {
			t.Fatalf("serverAPIError(%v) = %v, want code %q", tt.err, mapped, tt.wantCode)
		}
	}
}

func TestIRQJobAndCapabilitiesOmitLanguage(t *testing.T) {
	spec := profiling.Spec{
		Type:        profiling.TypeIRQ,
		Mode:        profiling.ModeSoftIRQ,
		HostCPUList: "1",
	}
	source := &job.Job{
		Kind: job.KindProfiling,
		Spec: testProfileSpec(&spec),
	}
	mapped, err := mapProfilingJob(source)
	if err != nil {
		t.Fatal(err)
	}
	if mapped.HostCPUList == nil || *mapped.HostCPUList != "1" {
		t.Fatalf("CPU list missing from response: %+v", mapped)
	}
	data, err := json.Marshal(mapped)
	if err != nil {
		t.Fatal(err)
	}
	if mapped.Language != nil || strings.Contains(string(data), `"language"`) || mapped.Type != serverapi.ProfilingTypeIRQ {
		t.Fatalf("IRQ response = %s", data)
	}
	capabilities := profiling.Capabilities()
	for i := range capabilities {
		capability := &capabilities[i]
		result := profilingCapability(capability)
		if capability.Type == profiling.TypeIRQ && result.Language != nil {
			t.Fatalf("IRQ capability language = %v", result.Language)
		}
		if capability.Type != profiling.TypeIRQ && (result.Language == nil || string(*result.Language) != string(capability.Language)) {
			t.Fatalf("lost language for capability %+v", capability)
		}
	}
}

func TestRawProfileIncludesCommonDroppedSamples(t *testing.T) {
	for _, profileType := range []string{"irqtracing:irq:count:irq:count", "process_cpu:cpu:nanoseconds:cpu:nanoseconds"} {
		t.Run(profileType, func(t *testing.T) {
			source := &profilinghandler.RawProfile{
				ProfileType:    profileType,
				Profile:        &profilev1.Profile{},
				DroppedSamples: map[string]uint64{"collection": 42},
			}
			result, err := rawProfile(source)
			if err != nil {
				t.Fatal(err)
			}
			if result.DroppedSamples == nil || !maps.Equal(*result.DroppedSamples, source.DroppedSamples) {
				t.Fatalf("raw diagnostics = %+v", result.DroppedSamples)
			}
			source.DroppedSamples = nil
			result, err = rawProfile(source)
			if err != nil || result.DroppedSamples != nil {
				t.Fatalf("absent diagnostics = %v, error %v", result.DroppedSamples, err)
			}
		})
	}
}

func TestProfileQueryErrorMapsServiceContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code apiv1.ErrorCode
	}{
		{
			name: "window",
			err:  profilequery.ErrResultWindowExceeded,
			code: apiv1.ErrorCodeInvalidRequest,
		},
		{
			name: "invalid parameters",
			err:  profilequery.ErrInvalidQuery,
			code: apiv1.ErrorCodeInvalidRequest,
		},
		{
			name: "absence",
			err:  profilequery.ErrProfilesAbsent,
			code: serverapi.ErrorCodeResultNotFound,
		},
		{
			name: "timeout",
			err:  profilequery.ErrQueryTimeout,
			code: apiv1.ErrorCodeServiceUnavailable,
		},
		{
			name: "shard",
			err:  profilequery.ErrShardFailure,
			code: apiv1.ErrorCodeServiceUnavailable,
		},
		{
			name: "backend credentials",
			err:  profilequery.ErrBackendAccessDenied,
			code: apiv1.ErrorCodeServiceUnavailable,
		},
		{
			name: "backend unavailable",
			err:  profilequery.ErrBackendUnavailable,
			code: apiv1.ErrorCodeServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := profileQueryError(fmt.Errorf("select profiles: %w", tc.err))
			var apiErr *response.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != tc.code {
				t.Fatalf("profileQueryError() = %v, want %s", err, tc.code)
			}
		})
	}
}

func testProfileSpec(input *profiling.Spec) job.Spec {
	spec := *input
	if spec.Type != profiling.TypeIRQ && spec.Language == "" {
		spec.Language = profiling.LanguageGo
	}
	if spec.Mode == "" {
		if spec.Type == profiling.TypeIRQ {
			spec.Mode = profiling.ModeSoftIRQ
		} else {
			spec.Mode = profiling.ModeOnCPU
		}
	}
	data, err := json.Marshal(profiling.ExecutionSpec{
		Spec:            spec,
		DurationSeconds: 60,
	})
	if err != nil {
		panic(err)
	}
	return data
}

func TestRawResponseEncoding(t *testing.T) {
	timestamp := timeutil.Now()
	event, err := rawTracingEvent(&tracingstore.Document{
		Document: types.Document{
			TracerTaskID: "collection", TracerID: "event",
			StartedTimestamp: &timestamp, ObservedTimestamp: &timestamp,
		},
		TracerData: json.RawMessage(`{"value":9007199254740993,"escaped":"<"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := rawProfile(&profilinghandler.RawProfile{
		TracerTaskID: "collection", TracerID: "window",
		Profile: &profilev1.Profile{StringTable: []string{"<host>", "stack"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for tracerID, item := range map[string]any{"event": &event, "window": &profile} {
		body, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var identity struct {
			TracerTaskID string          `json:"tracer_task_id"`
			TracerID     string          `json:"tracer_id"`
			RequestID    json.RawMessage `json:"request_id"`
		}
		if err := json.Unmarshal(body, &identity); err != nil {
			t.Fatal(err)
		}
		if identity.TracerTaskID != "collection" || identity.TracerID != tracerID || identity.RequestID != nil {
			t.Fatalf("unexpected raw identity for %s: %s", tracerID, body)
		}
	}
	for _, hasMore := range []bool{true, false} {
		for _, count := range []int{0, 1, 2} {
			profiles := serverapi.GetRawProfiles200JSONResponse{Data: serverapi.RawProfilePage{
				HasMore: hasMore, Limit: 20, Offset: 123, Items: []serverapi.RawProfile{},
			}}
			tracing := serverapi.GetRawTracing200JSONResponse{Data: serverapi.RawTracingPage{
				HasMore: hasMore, Limit: 20, Offset: 123, Items: []serverapi.RawTracingEvent{},
			}}
			emptyProfiles, emptyTracing := profiles, tracing
			for range count {
				profiles.Data.Items = append(profiles.Data.Items, profile)
				tracing.Data.Items = append(tracing.Data.Items, event)
			}
			recorder := httptest.NewRecorder()
			if err := profiles.VisitGetRawProfilesResponse(recorder); err != nil {
				t.Fatal(err)
			}
			assertRawPageBoundary(t, &emptyProfiles, profiles.Data.Items, recorder.Body.Len())
			recorder = httptest.NewRecorder()
			if err := tracing.VisitGetRawTracingResponse(recorder); err != nil {
				t.Fatal(err)
			}
			if count > 0 && !strings.Contains(recorder.Body.String(), `"value":9007199254740993`) {
				t.Fatal("lost event precision")
			}
			assertRawPageBoundary(t, &emptyTracing, tracing.Data.Items, recorder.Body.Len())
		}
	}
}

func assertRawPageBoundary[T any](t *testing.T, emptyPage any, items []T, bodyBytes int) {
	t.Helper()
	for _, limit := range []int{1, bodyBytes - 1, bodyBytes, bodyBytes + 1} {
		size := rawPageSize{maxBytes: limit}
		var err error
		for i := range items {
			if err = size.addItem(&items[i]); err != nil {
				break
			}
		}
		if limit == 1 && len(items) > 0 && !errors.Is(err, errRawResponseTooLarge) {
			t.Fatal("oversized item did not stop page consumption")
		}
		if err == nil {
			err = size.checkEnvelope(emptyPage)
		}
		if limit < bodyBytes && !errors.Is(err, errRawResponseTooLarge) || limit >= bodyBytes && err != nil {
			t.Fatalf("%T: body=%d limit=%d error=%v", emptyPage, bodyBytes, limit, err)
		}
	}
}

func TestPageBounds(t *testing.T) {
	for _, defaultLimit := range []int{20, 100} {
		if n, off := pageBounds(nil, nil, defaultLimit); n != defaultLimit || off != 0 {
			t.Fatalf("default page = %d, %d", n, off)
		}
		zero, offset := 0, 3
		if n, off := pageBounds(&zero, &offset, defaultLimit); n != 0 || off != 3 {
			t.Fatalf("explicit page = %d, %d", n, off)
		}
	}
}

func TestGetRawProfilesRejectsInvalidPagination(t *testing.T) {
	// Validation must finish before the service needs a job manager or storage.
	h := &APIHandler{profiling: &profilinghandler.Service{}}
	for _, tc := range []struct {
		name   string
		limit  int
		offset int
	}{
		{name: "zero limit", limit: 0},
		{name: "negative limit", limit: -1},
		{name: "excessive limit", limit: 101},
		{name: "negative offset", limit: 1, offset: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := serverapi.GetRawProfilesRequestObject{RequestID: "job"}
			request.Params.Limit = &tc.limit
			request.Params.Offset = &tc.offset
			_, err := h.GetRawProfiles(t.Context(), request)
			var apiErr *response.APIError
			if !errors.As(err, &apiErr) || apiErr.Code != apiv1.ErrorCodeInvalidRequest {
				t.Fatalf("GetRawProfiles() error = %v, want invalid request", err)
			}
		})
	}
}

func TestJobRawState(t *testing.T) {
	for _, tc := range []struct {
		status   job.Status
		terminal *job.TerminalResult
		want     error
	}{
		{job.StatusPending, nil, jobquery.ErrNotReady},
		{job.StatusRunning, nil, jobquery.ErrNotReady},
		{job.StatusStopping, nil, jobquery.ErrNotReady},
		{job.StatusTerminal, nil, jobquery.ErrUnavailable},
		{job.StatusTerminal, &job.TerminalResult{Outcome: job.OutcomeCompleted}, nil},
		{job.StatusTerminal, &job.TerminalResult{Outcome: job.OutcomeUnknown}, nil},
		{job.StatusTerminal, &job.TerminalResult{Outcome: job.OutcomeFailed}, jobquery.ErrUnavailable},
		{job.StatusTerminal, &job.TerminalResult{Outcome: job.OutcomeStopped}, jobquery.ErrUnavailable},
	} {
		err := jobquery.CheckRawState(&job.Job{Status: tc.status, Terminal: tc.terminal})
		if !errors.Is(err, tc.want) {
			t.Errorf("state %s/%v: got %v, want %v", tc.status, tc.terminal, err, tc.want)
		}
	}
}
