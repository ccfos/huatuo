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
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxOnCPUStacks     = 4096
	maxOnCPUStackBytes = 4 << 20
)

// On-CPU stack maps retain their entries for the task and do not use
// BPF_F_REUSE_STACKID. The same ID in the other ring can name a different stack.
type onCPUStackKey struct {
	mapID   uint32 //nolint:unused // Stack IDs are local to each BPF map.
	pid     uint32 //nolint:unused // Separates processes and kernel stacks in the cache.
	stackID int32  //nolint:unused // Compared as part of the stack cache key.
}

// One task drains both rings serially. Cached frames are read-only.
type onCPUStackCache struct {
	stacks map[onCPUStackKey][]types.ProfileFrame
	bytes  int
}

func (c *onCPUStackCache) store(key onCPUStackKey, pcCount int, resolved []symbol.ResolvedFrame, frames []types.ProfileFrame) {
	if len(c.stacks) >= maxOnCPUStacks {
		return
	}
	if pcCount == 0 || len(resolved) != pcCount || len(frames) < pcCount {
		return
	}
	for i := range resolved {
		if !resolved[i].IsCacheable() {
			return
		}
	}
	// Charge 128 bytes per map entry and 40 per ProfileFrame on 64-bit
	// targets, including spare slice capacity. This is an estimate, not RSS.
	size := 128 + cap(frames)*40
	for i := range frames {
		size += len(frames[i].Name) + len(frames[i].File)
	}
	if size > maxOnCPUStackBytes-c.bytes {
		return
	}
	c.stacks[key] = frames
	c.bytes += size
}

// nativeStackResolver borrows map access and the profiler's symbol resolver.
// Callers own caches: A/B drains can cache missing stacks, while off-CPU batches
// retry missing stacks in their live map.
type nativeStackResolver struct {
	bpf                bpf.BPF
	symbols            *symbol.Resolver
	cache              *onCPUStackCache
	stackMapID         uint32
	fallbackStackMapID uint32
}

// validateStackID reports whether an ID returned by bpf_get_stackid can index a stack map.
// Zero is a valid key; only negative values indicate lookup errors.
func validateStackID(stackID int32) bool {
	return stackID >= 0
}

func (r *nativeStackResolver) resolveKernelFrames(stackID int32) ([]types.ProfileFrame, error) {
	return r.resolveFrames(stackID, 0)
}

func (r *nativeStackResolver) resolveUserFrames(stackID int32, pid uint32) ([]types.ProfileFrame, error) {
	if pid == 0 && validateStackID(stackID) {
		trace, err := r.readStack(stackID)
		if err != nil {
			return nil, err
		}
		return symbol.ResolvedStack{PCs: trace[:]}.ProfileStack(), nil
	}
	return r.resolveFrames(stackID, pid)
}

func (r *nativeStackResolver) resolveFrames(stackID int32, pid uint32) ([]types.ProfileFrame, error) {
	if !validateStackID(stackID) {
		return nil, nil
	}

	key := onCPUStackKey{mapID: r.stackMapID, pid: pid, stackID: stackID}
	if r.cache != nil {
		if frames, ok := r.cache.stacks[key]; ok {
			return frames, nil
		}
	}

	trace, err := r.readStack(stackID)
	if err != nil {
		return nil, err
	}

	result := r.symbols.Symbolize(pid, trace[:])
	resolved, err := result.Frames()
	if err != nil {
		return nil, err
	}
	frames := result.ProfileStack()
	if r.cache != nil {
		r.cache.store(key, len(result.PCs), resolved, frames)
	}
	return frames, nil
}

func (r *nativeStackResolver) readStack(stackID int32) ([bpfmap.StackTraceLen]uint64, error) {
	trace, err := bpfmap.ReadStackTrace(r.bpf, r.stackMapID, uint32(stackID))
	// Only missing IDs can belong to the other retained-memory stack map.
	if r.fallbackStackMapID != 0 && errors.Is(err, bpfmap.ErrStackNotFound) {
		trace, err = bpfmap.ReadStackTrace(r.bpf, r.fallbackStackMapID, uint32(stackID))
	}
	return trace, err
}
