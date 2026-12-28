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
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

func TestValidateCreateInput(t *testing.T) {
	valid := CreateInput{
		Hostname:                "node-1",
		ExecutionTimeoutSeconds: 60,
		Scope:                   observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{
			Cli:  "dropwatch",
			Args: []string{},
		},
	}
	tests := []struct {
		name    string
		mutate  func(*CreateInput)
		wantErr string
	}{
		{name: "valid"},
		{
			name: "overflowing duration",
			mutate: func(input *CreateInput) {
				input.ExecutionTimeoutSeconds = math.MaxInt64
			},
			wantErr: "execution_timeout_seconds",
		},
		{
			name:   "minimum positive duration",
			mutate: func(input *CreateInput) { input.ExecutionTimeoutSeconds = 1 },
		},
		{
			name: "zero duration",
			mutate: func(input *CreateInput) {
				input.ExecutionTimeoutSeconds = 0
			},
			wantErr: "execution_timeout_seconds",
		},
		{
			name: "negative duration",
			mutate: func(input *CreateInput) {
				input.ExecutionTimeoutSeconds = -1
			},
			wantErr: "execution_timeout_seconds",
		},
		{
			name: "non-positive duration",
			mutate: func(input *CreateInput) {
				input.ExecutionTimeoutSeconds = -1
			},
			wantErr: "execution_timeout_seconds",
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
	service, err := NewService(&job.Manager{}, nil, config.TracingConfig{})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	_, err = service.Create(t.Context(), auth.Principal{}, &CreateInput{
		Hostname:                "node-1",
		ExecutionTimeoutSeconds: 0,
		Scope:                   observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{
			Cli:  "dropwatch",
			Args: []string{},
		},
	})
	if !errors.Is(err, job.ErrInvalidQuery) {
		t.Fatalf("Create() error = %v, want ErrInvalidQuery", err)
	}
}

func TestCreateReservesProfilingCLIs(t *testing.T) {
	service, err := NewService(&job.Manager{}, nil, config.TracingConfig{Tools: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, cli := range []string{"profiler", "irqtracing"} {
		t.Run(cli, func(t *testing.T) {
			created, err := service.Create(t.Context(), auth.Principal{IsAdmin: true}, &CreateInput{
				Hostname:                "node-1",
				ExecutionTimeoutSeconds: 60,
				Scope:                   observation.ScopeTypeHost,
				Spec: tracingdomain.Spec{
					Cli:  cli,
					Args: []string{},
				},
			})
			if created != nil || !errors.Is(err, job.ErrInvalidQuery) || !strings.Contains(err.Error(), "must use /v1/profiling") {
				t.Fatalf("Create(%q) = (%v, %v), want invalid request for the disabled CLI", cli, created, err)
			}
		})
	}
}

func TestServiceCopiesTracingTools(t *testing.T) {
	tools := []string{"custom-cli"}
	service, err := NewService(&job.Manager{}, nil, config.TracingConfig{Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	tools[0] = "dropwatch"
	created, err := service.Create(t.Context(), auth.Principal{}, &CreateInput{
		Hostname:                "node-1",
		ExecutionTimeoutSeconds: 60,
		Scope:                   observation.ScopeTypeHost,
		Spec: tracingdomain.Spec{
			Cli:  "dropwatch",
			Args: []string{},
		},
	})
	if created != nil || !errors.Is(err, job.ErrInvalidQuery) {
		t.Fatalf("caller mutation changed the admission policy: (%v, %v)", created, err)
	}
	if _, err := NewService(&job.Manager{}, nil, config.TracingConfig{Tools: []string{"../tool"}}); err == nil {
		t.Fatal("invalid tool name accepted")
	}
}
