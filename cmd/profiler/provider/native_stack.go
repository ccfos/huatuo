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

package provider

import (
	"errors"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/pkg/types"
)

// nativeStackResolver borrows map access and the profiler's symbol resolver.
// Callers own caches: A/B drains can cache missing stacks, while off-CPU batches
// retry missing stacks in their live map.
type nativeStackResolver struct {
	bpf                bpf.BPF
	symbols            *symbol.Resolver
	stackMapID         uint32
	fallbackStackMapID uint32
}

// validateStackID reports whether an ID returned by bpf_get_stackid can index a stack map.
// Zero is a valid key; only negative values indicate lookup errors.
func validateStackID(stackID int32) bool {
	return stackID >= 0
}

func (r *nativeStackResolver) resolveKernelFrames(stackID int32) ([]types.ProfileFrame, error) {
	return r.resolveFrames(stackID, 0, true)
}

func (r *nativeStackResolver) resolveUserFrames(stackID int32, pid uint32) ([]types.ProfileFrame, error) {
	return r.resolveFrames(stackID, pid, false)
}

func (r *nativeStackResolver) resolveFrames(stackID int32, pid uint32, kernel bool) ([]types.ProfileFrame, error) {
	if !validateStackID(stackID) {
		return nil, nil
	}

	trace, err := bpfmap.ReadStackTrace(r.bpf, r.stackMapID, uint32(stackID))
	// Only missing IDs can belong to the other retained-memory stack map.
	if r.fallbackStackMapID != 0 && errors.Is(err, bpfmap.ErrStackNotFound) {
		trace, err = bpfmap.ReadStackTrace(r.bpf, r.fallbackStackMapID, uint32(stackID))
	}
	if err != nil {
		return nil, err
	}

	var resolved []symbol.ResolvedFrame
	if kernel || pid != 0 {
		resolved, err = r.symbols.SymbolizeStack(pid, trace[:])
		if err != nil {
			return nil, err
		}
	}
	return symbol.RootFirstProfileFrames(trace[:], resolved, pipeline.MaxSampleFrames, pipeline.MaxBatchTextBytes), nil
}
