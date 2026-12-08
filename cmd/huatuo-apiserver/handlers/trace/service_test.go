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

package trace

import (
	"errors"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

func TestCreateValidationAtServiceBoundary(t *testing.T) {
	if _, err := NewService(&job.Manager{}, 0); err == nil {
		t.Fatal("NewService() with zero timeout must fail")
	}
	service, err := NewService(&job.Manager{}, 5*time.Minute)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	for _, input := range []*CreateInput{
		nil,
		{Hostname: " node-1 ", Spec: tracingdomain.Spec{Command: "dropwatch", Args: []string{}}},
		{Hostname: "node-1", Spec: tracingdomain.Spec{Command: "../bad", Args: []string{}}},
		{Hostname: "node-1", Spec: tracingdomain.Spec{Command: "dropwatch"}},
	} {
		if _, err := service.Create(t.Context(), auth.Principal{}, input); !errors.Is(err, job.ErrInvalidQuery) {
			t.Fatalf("Create(%+v) error = %v, want ErrInvalidQuery", input, err)
		}
	}
}

func TestNormalizePage(t *testing.T) {
	limit, offset := NormalizePage(nil, nil)
	if limit != 100 || offset != 0 {
		t.Fatalf("NormalizePage(nil, nil) = (%d, %d)", limit, offset)
	}
	zero := 0
	limit, offset = NormalizePage(&zero, &zero)
	if limit != 0 || offset != 0 {
		t.Fatalf("NormalizePage(0, 0) = (%d, %d)", limit, offset)
	}
}
