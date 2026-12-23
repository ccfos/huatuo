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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	profilinghandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/httpserver/response"
	"github.com/ccfos/huatuo/internal/job"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"

	"github.com/gin-gonic/gin"
	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
)

func TestJobRequestContextSurvivesGinReuse(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	owner := auth.WithPrincipal(ctx, auth.Principal{ID: "owner"})
	c := &gin.Context{Request: httptest.NewRequestWithContext(owner, http.MethodGet, "/", http.NoBody)}
	saved, principal := jobRequestContext(c)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	cancel()
	user, ok := auth.PrincipalFromContext(saved)
	if !ok || user.ID != "owner" || principal.ID != "owner" || !errors.Is(saved.Err(), context.Canceled) {
		t.Fatalf("lost request context after Gin reuse: %v, %v, %v", user, principal, saved.Err())
	}
}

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
	_, err := Start(&ServerOptions{JobManager: &job.Manager{}})
	if err == nil || !strings.Contains(err.Error(), "at least one auth user is required") {
		t.Fatalf("Start() error = %v, want missing auth user error", err)
	}
}

func TestMapCommonJobMapsTerminalFailure(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	input := &job.Job{
		ID:        "job-1",
		Hostname:  "node-1",
		Duration:  time.Minute,
		Scope:     observation.ScopeTypeHost,
		Status:    job.StatusTerminal,
		CreatedAt: base,
		UpdatedAt: base.Add(time.Second),
		EndedAt:   base.Add(time.Minute),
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
		ID:       "job-1",
		Kind:     job.KindTracing,
		Hostname: "node-1",
		Duration: time.Minute,
		Scope:    observation.ScopeTypeHost,
		Status:   job.StatusTerminal,
		Terminal: &job.TerminalResult{Outcome: job.OutcomeUnknown},
		Spec: job.Spec{Tracing: &tracingdomain.Spec{
			Type: tracingdomain.TypeNetworkingDrop,
		}},
	}
	got := mapTracingJob(input)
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
		{err: profilinghandler.ErrResultWindowExceeded, wantCode: apiv1.ErrorCodeInvalidRequest},
		{err: profilinghandler.ErrResultNotReady, wantCode: serverapi.ErrorCodeResultNotReady},
		{err: profilinghandler.ErrResultNotFound, wantCode: serverapi.ErrorCodeResultNotFound},
		{err: profilinghandler.ErrResultUnavailable, wantCode: serverapi.ErrorCodeResultUnavailable},
		{err: profilinghandler.ErrRecordingTooLarge, wantCode: serverapi.ErrorCodeResultTooLarge},
		{err: profilinghandler.ErrResultStoreUnavailable, wantCode: apiv1.ErrorCodeServiceUnavailable},
		{err: errRawProfileResponseTooLarge, wantCode: serverapi.ErrorCodeResultTooLarge},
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

func TestRawProfilesRejectsOversizedEncodedPage(t *testing.T) {
	_, err := rawProfiles([]*profilinghandler.RawProfile{{
		Profile: &profilev1.Profile{StringTable: []string{"profile payload"}},
	}}, 1)
	if !errors.Is(err, errRawProfileResponseTooLarge) {
		t.Fatalf("rawProfiles() error = %v, want ErrResponseTooLarge", err)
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
		Spec: job.Spec{Profiling: &spec},
	}
	mapped := mapProfilingJob(source)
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
	for _, profileType := range []string{profiling.ProfileTypeIRQTracingSample, profiling.ProfileTypeCpuSample} {
		t.Run(profileType, func(t *testing.T) {
			source := &profilinghandler.RawProfile{
				ProfileType:    profileType,
				Profile:        &profilev1.Profile{},
				DroppedSamples: map[string]uint64{"collection": 42},
			}
			result, _, err := rawProfile(source)
			if err != nil {
				t.Fatal(err)
			}
			if result.DroppedSamples == nil || !maps.Equal(*result.DroppedSamples, source.DroppedSamples) {
				t.Fatalf("raw diagnostics = %+v", result.DroppedSamples)
			}
			source.DroppedSamples = nil
			result, _, err = rawProfile(source)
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

func TestRecordingIntent(t *testing.T) {
	spec := &profiling.Spec{Type: profiling.TypeCPU, Language: profiling.LanguageGo, Mode: profiling.ModeOnCPU}
	source := &job.Job{Kind: job.KindProfiling, Spec: job.Spec{Profiling: spec}}
	if got := mapProfilingJob(source); got.ResultKind == nil || *got.ResultKind != serverapi.ProfilingResultKindSummary || got.ResultURL != nil {
		t.Fatalf("legacy job = %+v", got)
	}
	spec.ResultKind = profiling.ResultRecording
	if got := mapProfilingJob(source); got.ResultKind == nil || *got.ResultKind != serverapi.ProfilingResultKindRecording {
		t.Fatalf("missing intent: %+v", got)
	}
}

func TestParseRecordingSelector(t *testing.T) {
	const id = "d51728b1-8bb5-41cf-930c-198f76408408"
	const exact = `{id="` + id + `"}`
	if got, filters, err := parseRecordingSelector(profiling.ProfileTypeCpuSample, exact); err != nil || got != id || len(filters) != 0 {
		t.Fatalf("selector = %q %v, %v", got, filters, err)
	}
	const filtered = `{comm="yes",id="` + id + `",cpu="0",pid="37"}`
	got, filters, err := parseRecordingSelector(profiling.ProfileTypeCpuSample, filtered)
	if err != nil || got != id || !maps.Equal(filters, map[string]string{"comm": "yes", "cpu": "0", "pid": "37"}) {
		t.Fatalf("selector = %q %v, %v", got, filters, err)
	}
	for _, sel := range []string{
		"", "{}", `{id="job-1"}`, strings.ToUpper(exact), strings.Replace(exact, "=", "=~", 1),
		`{comm="yes"}`, `{id="` + id + `",id="` + id + `"}`,
		`{id="` + id + `",cpu="0",cpu="1"}`, `{id="` + id + `",pid=~".*"}`,
	} {
		if _, _, err := parseRecordingSelector(profiling.ProfileTypeCpuSample, sel); err == nil {
			t.Errorf("accepted selector %q", sel)
		}
	}
	if _, _, err := parseRecordingSelector("offcpu", exact); err == nil {
		t.Fatal("accepted unrelated profile type")
	}
}
