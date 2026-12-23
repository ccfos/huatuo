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
	"context"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

// Bind the event decoder and both delivery paths before the first ring swap.
// The A/B reader only owns synchronization and loss accounting.
type ringOutput struct {
	newEvent      func() any
	enqueueEvents func(*nativeSampleProcessor, []any) error
	enqueueLoss   func(uint64) error
}

func onCPUEvents(frequencyHz int, enqueue func(*pipeline.OnCPUBatch) error) ringOutput {
	return ringOutput{
		newEvent: func() any { return &abi.ProfilerOnCPUEvent{} },
		enqueueEvents: func(p *nativeSampleProcessor, events []any) error {
			return p.enqueueOnCPU(events, frequencyHz, enqueue)
		},
		enqueueLoss: func(n uint64) error {
			return enqueue(&pipeline.OnCPUBatch{DroppedSamples: map[string]uint64{types.DropReasonCollection: n}})
		},
	}
}

func memoryEvents(enqueue func(*pipeline.SampleBatch) error, convert func(int64) (int64, error)) ringOutput {
	return ringOutput{
		newEvent: func() any { return &abi.ProfilerEventBase{} },
		enqueueEvents: func(p *nativeSampleProcessor, events []any) error {
			return p.enqueueSamples(events, convert, enqueue)
		},
		enqueueLoss: func(n uint64) error {
			return enqueue(&pipeline.SampleBatch{DroppedSamples: map[string]uint64{types.DropReasonCollection: n}})
		},
	}
}

func finalDelivery[B pipeline.Batch](ctx context.Context, enqueue func(B) error) func(B) error {
	return func(batch B) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return enqueue(batch)
	}
}

type userStackCacheKey struct {
	PID     uint32
	StackID int32
}

func nativeProcessLabels(pid uint32, comm string) []types.ProfileLabel {
	return []types.ProfileLabel{types.ProfileStringLabel(types.ProfileLabelComm, comm), types.ProfilePIDLabel(pid)}
}

// nativeSampleProcessor owns caches only for the lifetime of one drained ring.
type nativeSampleProcessor struct {
	mode        profiling.Mode
	stacks      nativeStackResolver
	kernelCache map[int32][]types.ProfileFrame
	userCache   map[userStackCacheKey][]types.ProfileFrame
}

func (p *nativeSampleProcessor) enqueueSamples(
	events []any,
	convert func(int64) (int64, error),
	enqueue func(*pipeline.SampleBatch) error,
) error {
	var builder pipeline.BatchBuilder
	if p.mode == profiling.ModePhysicalUsage {
		samples, err := compactRetainedEvents(events, convert)
		if err != nil {
			return err
		}

		for i := range samples {
			sample := &samples[i]
			if err := p.appendMemorySample(&builder, &sample.source, sample.valueBytes, enqueue); err != nil {
				return err
			}
		}

		return builder.Flush(enqueue)
	}

	for _, record := range events {
		base, ok := record.(*abi.ProfilerEventBase)
		if !ok || base == nil {
			return fmt.Errorf("unexpected native memory event %T", record)
		}

		value, err := convert(base.Value)
		if err != nil {
			return err
		}

		if err := p.appendMemorySample(&builder, base, value, enqueue); err != nil {
			return err
		}
	}

	return builder.Flush(enqueue)
}

// Resolve stack IDs while their frozen ring still owns the corresponding map.
// The frame slices remain read-only across all batches using this cache.
func (p *nativeSampleProcessor) enqueueOnCPU(
	events []any,
	frequencyHz int,
	enqueue func(*pipeline.OnCPUBatch) error,
) error {
	var hits []oncpu.Hit
	textBytes := 0
	for i, record := range events {
		event, ok := record.(*abi.ProfilerOnCPUEvent)
		if !ok || event == nil {
			return fmt.Errorf("unexpected native OnCPU event %T", record)
		}

		user, kernel, err := p.resolveFrames(&event.Base)
		if err != nil {
			return err
		}
		hit := oncpu.Hit{
			KernelObservedNS: event.KernelObservedNS,
			CPU:              event.CPU,
			PID:              uint32(event.Base.PIDTGID >> 32),
			TID:              uint32(event.Base.PIDTGID),
			Comm:             taskCommString(event.Base.Comm),
			UserFrames:       user,
			KernelFrames:     kernel,
			Count:            event.Base.Value,
		}
		size, err := pipeline.OnCPUHitTextSize(&hit)
		if err != nil {
			return err
		}
		if len(hits) == pipeline.MaxBatchSamples || size > pipeline.MaxBatchTextBytes-textBytes {
			if err := enqueue(&pipeline.OnCPUBatch{FrequencyHz: frequencyHz, Hits: hits}); err != nil {
				return err
			}
			hits = nil
			textBytes = 0
		}
		if hits == nil {
			hits = make([]oncpu.Hit, 0, min(len(events)-i, pipeline.MaxBatchSamples))
		}
		hits = append(hits, hit)
		textBytes += size
	}
	if len(hits) == 0 {
		return nil
	}
	return enqueue(&pipeline.OnCPUBatch{FrequencyHz: frequencyHz, Hits: hits})
}

func (p *nativeSampleProcessor) appendMemorySample(
	builder *pipeline.BatchBuilder,
	base *abi.ProfilerEventBase,
	value int64,
	enqueue func(*pipeline.SampleBatch) error,
) error {
	user, kernel, err := p.resolveFrames(base)
	if err != nil {
		return err
	}
	labels := nativeProcessLabels(uint32(base.PIDTGID>>32), taskCommString(base.Comm))
	labels, err = types.NormalizeLabels(labels)
	if err != nil {
		return err
	}

	sample := aggregation.Sample{
		UserFrames:   user,
		KernelFrames: kernel,
		Labels:       labels,
		Value:        value,
	}

	return builder.Append(&sample, enqueue)
}

func (p *nativeSampleProcessor) resolveFrames(base *abi.ProfilerEventBase) ([]types.ProfileFrame, []types.ProfileFrame, error) {
	pid := uint32(base.PIDTGID >> 32)
	userKey := userStackCacheKey{
		PID:     pid,
		StackID: base.Userstack,
	}
	// Missing IDs preserve the sample weight; malformed data and I/O failures abort collection.
	user, ok := p.userCache[userKey]
	if !ok {
		var err error
		user, err = p.stacks.resolveUserFrames(base.Userstack, pid)
		if err != nil && !errors.Is(err, bpfmap.ErrStackNotFound) {
			return nil, nil, err
		}

		p.userCache[userKey] = user
	}

	kernel, ok := p.kernelCache[base.Kernstack]
	if !ok {
		var err error
		kernel, err = p.stacks.resolveKernelFrames(base.Kernstack)
		if err != nil && !errors.Is(err, bpfmap.ErrStackNotFound) {
			return nil, nil, err
		}

		p.kernelCache[base.Kernstack] = kernel
	}

	return user, kernel, nil
}
