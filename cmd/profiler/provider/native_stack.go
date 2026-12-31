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

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxOnCPUStacks     = 4096
	maxOnCPUStackBytes = 4 << 20
)

type stackKey struct {
	pid     uint32
	stackID int32
}

type batchCacheAction uint8

const (
	cacheInBatch batchCacheAction = iota
	skipBatchCache
	invalidateBatchCache
)

// apply invalidates both batch caches on a new fault and reports whether
// the caller may store the current stack under its usual missing-ID policy.
func (a batchCacheAction) apply(user map[stackKey][]types.ProfileFrame, kernel map[int32][]types.ProfileFrame) bool {
	if a == invalidateBatchCache {
		clear(user)
		clear(kernel)
	}
	return a == cacheInBatch
}

// On-CPU never reuses stack IDs within a map, but A and B can have the same ID.
// Both rings share the task's entry and byte limits. Cached frames are read-only.
type onCPUStackCache struct {
	stacks [2]map[stackKey][]types.ProfileFrame
	bytes  int
}

// nativeStackResolver borrows map access and the profiler's symbol resolver.
// Callers own caches: A/B drains can cache missing stacks, while off-CPU batches
// retry missing stacks in their live map.
type nativeStackResolver struct {
	bpf                bpf.BPF
	resolver           *symbol.Resolver
	cache              *onCPUStackCache
	ringIndex          int
	stackMapID         uint32
	fallbackStackMapID uint32
}

// validateStackID reports whether an ID returned by bpf_get_stackid can index a stack map.
// Zero is a valid key; only negative values indicate lookup errors.
func validateStackID(stackID int32) bool {
	return stackID >= 0
}

func (r *nativeStackResolver) resolveKernelFrames(stackID int32) (frames []types.ProfileFrame, action batchCacheAction, err error) {
	return r.resolveFrames(stackKey{stackID: stackID})
}

func (r *nativeStackResolver) resolveUserFrames(key stackKey) (frames []types.ProfileFrame, action batchCacheAction, err error) {
	if key.pid == 0 && validateStackID(key.stackID) {
		trace, err := r.readStack(key.stackID)
		if err != nil {
			return nil, cacheInBatch, err
		}
		return symbol.ResolvedStack{PCs: trace[:]}.FormatBatchFrames(), cacheInBatch, nil
	}
	return r.resolveFrames(key)
}

func (r *nativeStackResolver) resolveFrames(key stackKey) (frames []types.ProfileFrame, action batchCacheAction, err error) {
	if !validateStackID(key.stackID) {
		return nil, cacheInBatch, nil
	}

	if r.cache != nil {
		if frames, ok := r.cache.stacks[r.ringIndex][key]; ok {
			return frames, cacheInBatch, nil
		}
	}

	trace, err := r.readStack(key.stackID)
	if err != nil {
		return nil, cacheInBatch, err
	}

	result := r.resolver.Symbolize(key.pid, trace[:])
	if result.Err != nil {
		return nil, cacheInBatch, result.Err
	}
	frames = result.FormatBatchFrames()
	action = r.updateCache(key, result, frames)
	return frames, action, nil
}

// Even when cross-drain caching is disabled or full, a mapping fault in
// any frame invalidates positions cached for other stack IDs in the batch.
func (r *nativeStackResolver) updateCache(key stackKey, stack symbol.ResolvedStack, frames []types.ProfileFrame) batchCacheAction {
	c := r.cache
	if stack.NewMappingFault {
		if c != nil {
			*c = onCPUStackCache{}
		}
		return invalidateBatchCache
	}

	pcCount := len(stack.PCs)
	cacheable := c != nil && len(c.stacks[0])+len(c.stacks[1]) < maxOnCPUStacks &&
		pcCount > 0 && len(stack.Frames) == pcCount && len(frames) >= pcCount
	for i := range stack.Frames {
		f := &stack.Frames[i]
		if f.HasMappingFault() {
			return skipBatchCache
		}
		cacheable = cacheable && f.IsCacheable()
	}
	if !cacheable {
		return cacheInBatch
	}

	// Charge 128 bytes per map entry and 40 per ProfileFrame on 64-bit
	// targets, including spare slice capacity. This is an estimate, not RSS.
	size := 128 + cap(frames)*40
	for i := range frames {
		size += len(frames[i].Name) + len(frames[i].File)
	}
	if size > maxOnCPUStackBytes-c.bytes {
		return cacheInBatch
	}
	if c.stacks[r.ringIndex] == nil {
		c.stacks[r.ringIndex] = make(map[stackKey][]types.ProfileFrame)
	}
	c.stacks[r.ringIndex][key] = frames
	c.bytes += size
	return cacheInBatch
}

func (r *nativeStackResolver) readStack(stackID int32) ([unix.PERF_MAX_STACK_DEPTH]uint64, error) {
	trace, err := bpfmap.ReadStackTrace(r.bpf, r.stackMapID, uint32(stackID))
	// Only missing IDs can belong to the other retained-memory stack map.
	if r.fallbackStackMapID != 0 && errors.Is(err, bpfmap.ErrStackNotFound) {
		trace, err = bpfmap.ReadStackTrace(r.bpf, r.fallbackStackMapID, uint32(stackID))
	}
	return trace, err
}
