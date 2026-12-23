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

package pipeline

import (
	"context"
	"fmt"
	"strconv"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

// OnCPUBatch holds native hits before they are projected onto the window's
// grouping labels. Folded CPU profiles have weights but no individual hits.
type OnCPUBatch struct {
	DroppedSamples map[string]uint64
	FrequencyHz    int
	Hits           []oncpu.Hit
}

// OnCPUHitTextSize budgets the original window labels even though they are now
// constructed after dequeue. Decimal lengths include CPU zero.
func OnCPUHitTextSize(h *oncpu.Hit) (int, error) {
	var digits [10]byte
	size := len(types.ProfileLabelComm) + len(types.ProfileLabelPID) + len(types.ProfileLabelCPU)
	size += len(strconv.AppendUint(digits[:0], uint64(h.PID), 10))
	size += len(strconv.AppendUint(digits[:0], uint64(h.CPU), 10))
	if len(h.Comm) > MaxBatchTextBytes-size {
		return 0, fmt.Errorf("profiling sample text exceeds %d bytes", MaxBatchTextBytes)
	}
	return frameTextSize(h.UserFrames, h.KernelFrames, size+len(h.Comm))
}

func (b *OnCPUBatch) counts() (int, uint64) {
	return len(b.Hits), b.DroppedSamples[types.DropReasonCollection]
}

func (b *OnCPUBatch) validate() error { return b.Validate() }

// Validate checks the batch before either output queues it.
func (b *OnCPUBatch) Validate() error {
	if b == nil {
		return fmt.Errorf("profiling OnCPU batch is required")
	}
	// Loss reports and empty deliveries have no weights to convert.
	if len(b.Hits) != 0 {
		if _, err := oncpu.PeriodNS(b.FrequencyHz); err != nil {
			return err
		}
	}
	return validateSamples(b.Hits, b.DroppedSamples, OnCPUHitTextSize)
}

func NewOnCPUPipeline(config *PipelineConfig) (*Pipeline[*OnCPUBatch], error) {
	if config.ProfileType != profiling.ProfileTypeCpuSample {
		return nil, fmt.Errorf("native OnCPU hits require the CPU sample profile type")
	}
	return newPipeline(config, aggregateOnCPU), nil
}

func aggregateOnCPU(ctx context.Context, aggregator *aggregation.Aggregator, batch *OnCPUBatch) error {
	periodNS, err := oncpu.PeriodNS(batch.FrequencyHz)
	if err != nil {
		return err
	}
	for i := range batch.Hits {
		if err := ctx.Err(); err != nil {
			return err
		}

		hit := &batch.Hits[i]
		weight, err := window.ScaleValue(hit.Count, periodNS)
		if err != nil {
			return fmt.Errorf("scale OnCPU hit %d: %w", i, err)
		}
		if err := hit.AddTo(aggregator, weight); err != nil {
			return fmt.Errorf("aggregate OnCPU hit %d: %w", i, err)
		}
	}
	return nil
}
