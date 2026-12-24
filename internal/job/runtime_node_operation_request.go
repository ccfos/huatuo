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
	"fmt"
	"time"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
	"github.com/ccfos/huatuo/pkg/profiling"
)

func buildStartOperationRequest(job *Job) (*nodeapi.StartOperationRequest, error) {
	request := &nodeapi.StartOperationRequest{
		RequestID:       job.ID,
		DurationSeconds: int64(job.Duration / time.Second),
		Scope:           apiv1.ObservationScope(job.Scope),
	}
	if job.ContainerID != "" {
		request.ContainerID = &job.ContainerID
	}
	switch job.Kind {
	case KindProfiling:
		spec := job.Spec.Profiling
		profilingSpec := nodeapi.ProfilingOperationSpec{
			Type: nodeapi.ProfilingType(spec.Type),
			Mode: nodeapi.ProfilingMode(spec.Mode),
		}
		if spec.Language != "" {
			language := nodeapi.ProfilingLanguage(spec.Language)
			profilingSpec.Language = &language
		}
		if spec.ResultKind == profiling.ResultRecording {
			kind := nodeapi.ProfilingResultKindRecording
			profilingSpec.ResultKind = &kind
		}
		if spec.BinaryMatchPath != "" {
			profilingSpec.BinaryMatchPath = &spec.BinaryMatchPath
		}
		if spec.HostCPUList != "" {
			profilingSpec.HostCPUList = &spec.HostCPUList
		}
		request.Kind = nodeapi.OperationKindProfiling
		return request, request.Spec.FromProfilingOperationSpec(profilingSpec)
	case KindTracing:
		request.Kind = nodeapi.OperationKindTracing
		return request, request.Spec.FromTracingOperationSpec(nodeapi.TracingOperationSpec{
			Type: nodeapi.TracingType(job.Spec.Tracing.Type),
		})
	default:
		return nil, fmt.Errorf("%w: unsupported Job kind %q", ErrUnsupportedKind, job.Kind)
	}
}
