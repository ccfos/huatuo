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
	"errors"
	"fmt"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	defaultAggregationInterval = 10 * time.Second
	// Bound queued bursts to 16 batches; sample data is allocated by providers.
	pipelineQueueCapacity = 16
)

// ErrAggregation distinguishes a rejected sample from a failed output.
var ErrAggregation = errors.New("aggregate sample")

type queuedBatch struct {
	batch      *SampleBatch
	enqueuedAt time.Time
}

// Pipeline is a single-use processor. Run exclusively owns aggregation and output.
// The caller stops and waits for the producer before closing input.
type Pipeline struct {
	tracerStartedUnixNano int64
	formatter             profilefmt.Formatter
	aggregationMode       AggregationMode
	aggregationInterval   time.Duration
	tracerTaskID          string
	containerID           string
	profileType           string
	sampleTypes           []types.SampleType

	queue chan queuedBatch

	aggregator     *aggregation.Aggregator
	windowStart    time.Time
	droppedSamples map[string]uint64
}

// NewPipeline requires configuration validated by the runner before collection.
func NewPipeline(config *PipelineConfig) *Pipeline {
	interval := config.AggregationInterval
	if interval == 0 {
		interval = defaultAggregationInterval
	}

	tracerStartedUnixNano := config.TracerStartedUnixNano
	if tracerStartedUnixNano == 0 {
		tracerStartedUnixNano = time.Now().UnixNano()
	}

	sampleTypes := config.SampleTypes
	if len(sampleTypes) == 0 {
		// The runner validates ProfileType before constructing the pipeline.
		primary, _ := window.PrimarySampleType(config.ProfileType, nil)
		sampleTypes = []types.SampleType{primary}
	}

	p := &Pipeline{
		tracerStartedUnixNano: tracerStartedUnixNano,
		formatter:             config.Formatter,
		aggregationMode:       config.AggregationMode,
		aggregationInterval:   interval,
		tracerTaskID:          config.TracerTaskID,
		containerID:           config.ContainerID,
		profileType:           config.ProfileType,
		sampleTypes:           sampleTypes,
		queue:                 make(chan queuedBatch, pipelineQueueCapacity),
		aggregator:            aggregation.New(),
	}

	return p
}

// Enqueue returning nil transfers ownership of the batch to the pipeline.
// It waits for queue space or context cancellation so bursts do not lose samples.
// Errors leave the entire batch with the caller. The caller must cancel ctx if
// the consumer exits before input is closed.
// The producer must finish all Enqueue calls before Close.
func (p *Pipeline) Enqueue(ctx context.Context, batch *SampleBatch) error {
	if err := validateBatch(batch); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	item := queuedBatch{
		batch:      batch,
		enqueuedAt: time.Now(),
	}
	select {
	case p.queue <- item:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close closes input after the producer has exited. It must be called exactly once.
// It does not wait for Run or close the formatter.
func (p *Pipeline) Close() { close(p.queue) }

// Run processes batches synchronously until input is drained, processing fails,
// or ctx is canceled. The caller invokes Run exactly once and owns completion
// and cleanup of the formatter after Run returns.
func (p *Pipeline) Run(ctx context.Context) error {
	var tick <-chan time.Time
	if p.aggregationMode == AggregationModeStreaming {
		ticker := time.NewTicker(p.aggregationInterval)
		defer ticker.Stop()
		tick = ticker.C
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case item, ok := <-p.queue:
			if !ok {
				return p.snapshot(ctx, time.Now())
			}

			if err := p.consumeBatch(ctx, item); err != nil {
				return err
			}
		case <-tick:
			if err := p.snapshot(ctx, time.Now()); err != nil {
				return err
			}
		}
	}
}

func (p *Pipeline) consumeBatch(ctx context.Context, item queuedBatch) error {
	batch := item.batch
	dropped := batch.DroppedSamples[types.DropReasonCollection]
	if len(batch.Samples) == 0 && dropped == 0 {
		return nil
	}

	if p.windowStart.IsZero() {
		p.windowStart = item.enqueuedAt
	}

	if dropped != 0 {
		if p.droppedSamples == nil {
			p.droppedSamples = make(map[string]uint64, 1)
		}

		p.droppedSamples[types.DropReasonCollection] += dropped
	}

	for i := range batch.Samples {
		if err := ctx.Err(); err != nil {
			return err
		}

		if n := len(batch.Samples[i].Value); n != len(p.sampleTypes) {
			return fmt.Errorf(
				"%w %d has %d values, want %d",
				ErrAggregation,
				i,
				n,
				len(p.sampleTypes),
			)
		}
		if err := p.aggregator.Add(&batch.Samples[i]); err != nil {
			return fmt.Errorf("%w %d: %w", ErrAggregation, i, err)
		}
	}

	return nil
}

func (p *Pipeline) snapshot(ctx context.Context, end time.Time) error {
	remote := p.formatter.Name() == output.Stream
	// Remote storage currently needs live totals; future snapshot destinations
	// can reuse this state while local summary formats continue receiving deltas.
	retain := p.profileType == profiling.ProfileTypePhysicalUsage && remote
	if !retain && p.aggregator.Empty() && len(p.droppedSamples) == 0 {
		return nil
	}

	start := p.windowStart
	if start.IsZero() {
		start = end
	}

	if len(p.droppedSamples) > 0 {
		if p.profileType == profiling.ProfileTypePhysicalUsage {
			return fmt.Errorf("physical usage collection lost samples: %v", p.droppedSamples)
		}

		log.WithField("tracer_task_id", p.tracerTaskID).
			WithField("dropped_samples", p.droppedSamples).
			Warn("profiling samples dropped; profile is incomplete")
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	sealed := types.AggregationWindow{
		TracerStartedUnixNano: p.tracerStartedUnixNano,
		ContainerID:           p.containerID,
		ProfileType:           p.profileType,
		SampleTypes:           p.sampleTypes,
		DroppedSamples:        p.droppedSamples,
	}
	if retain {
		sealed.Aggregated = p.aggregator.CopyProfile()
		sealed.Aggregated.TimeNanos = end.UnixNano()
		if err := profilefmt.ClampNegativeSamples(ctx, p.tracerTaskID, &sealed.Aggregated); err != nil {
			return err
		}
	} else {
		sealed.Aggregated = p.aggregator.Drain()
		sealed.Aggregated.TimeNanos = start.UnixNano()
		sealed.Aggregated.DurationNanos = end.Sub(start).Nanoseconds()
	}
	p.windowStart = time.Time{}
	p.droppedSamples = nil

	outputCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if remote {
		sealed.TracerID = observation.NewID()
	}
	// Single-metric formats render the profile's primary metric.
	w := &sealed
	if format := p.formatter.Name(); len(p.sampleTypes) > 1 &&
		format != output.JSON && format != output.Stream {
		var err error
		w, err = window.SelectMetric(w, p.profileType)
		if err != nil {
			return err
		}
	}
	return p.formatter.Add(outputCtx, w)
}
