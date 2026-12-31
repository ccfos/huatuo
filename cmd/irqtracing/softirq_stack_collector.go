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

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	profile "github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	sourceRateLimitConstant = "source_rate_limit"
	victimRateLimitConstant = "victim_rate_limit"
)

// The CLI validates collection settings before constructing a collector.
type collector struct {
	bpfPath                  string
	kernelLineMode           symbol.KernelLineMode
	cpuID                    int32
	maxEventsPerSecondPerCPU uint64
	requireProfile           bool
	resolver                 *symbol.Resolver
	bpfObj                   bpf.BPF
}

// newIRQProfiler binds one IRQ collection to the common runner.
func newIRQProfiler(c *collector) *profile.ProfilerMeta {
	return &profile.ProfilerMeta{
		ToolName:        irqTracingToolName,
		Description:     "softirq profiling",
		Impl:            c,
		AggregationMode: pipeline.AggregationModeOneShot,
		AggregationConfig: pipeline.AggregationConfig{
			ProfileName: profiling.ProfileNameIRQ,
			SampleTypes: []types.SampleType{profiling.IRQCount},
		},
	}
}

func readBPFObjectFile(path string) (_ []byte, returnErr error) {
	// Open without waiting for a writer if the path resolves to a FIFO.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q must be a regular file", path)
	}
	return io.ReadAll(file)
}

func (c *collector) Start(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}

	data, err := readBPFObjectFile(c.bpfPath)
	if err != nil {
		return fmt.Errorf("read IRQ BPF object: %w", err)
	}

	if err := context.Cause(ctx); err != nil {
		return err
	}

	object, err := bpf.LoadWithOptions(bpf.LoadOptions{
		ObjectSource: bpf.FromReader(fmt.Sprintf("irqtracing_%d.o", time.Now().UnixNano()), bytes.NewReader(data)),
		Constants:    irqTracingBPFConstants(c.cpuID, c.maxEventsPerSecondPerCPU),
	})
	if err != nil {
		return fmt.Errorf("load IRQ BPF: %w", err)
	}

	if err := context.Cause(ctx); err != nil {
		return errors.Join(err, object.Close())
	}

	if err := object.AttachWithOptions([]bpf.AttachOption{
		{
			ProgramName: "probe_softirq_raise",
			Symbol:      "irq/softirq_raise",
		},
		{
			ProgramName: "probe_softirq_entry",
			Symbol:      "irq/softirq_entry",
		},
	}); err != nil {
		return errors.Join(fmt.Errorf("attach IRQ probes: %w", err), object.Close())
	}

	c.resolver = symbol.NewResolver(c.kernelLineMode)
	c.bpfObj = object

	return nil
}

func (c *collector) ReadDataLoop(ctx context.Context, _ func(*pipeline.SampleBatch) error) error {
	<-ctx.Done()
	if !profile.IsNormalStop(ctx) {
		return fmt.Errorf("IRQ collection stopped: %w", context.Cause(ctx))
	}

	return nil
}

func (c *collector) Finalize(ctx context.Context, enqueue func(*pipeline.SampleBatch) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	hasSamples := false
	deliver := func(batch *pipeline.SampleBatch) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		hasSamples = hasSamples || len(batch.Samples) > 0
		return enqueue(batch)
	}

	dropped, err := detachAndReadDroppedSamples(c.bpfObj)
	if err != nil {
		return err
	}

	if err := enqueueIRQStacks(c.bpfObj, c.resolver, deliver); err != nil {
		return fmt.Errorf("decode IRQ stacks: %w", err)
	}
	if c.requireProfile && !hasSamples && dropped == 0 {
		return errors.New("no IRQ profile window to publish")
	}

	return deliver(&pipeline.SampleBatch{DroppedSamples: map[string]uint64{types.DropReasonCollection: dropped}})
}

func (c *collector) Stop() error {
	var err error
	if c.bpfObj != nil {
		err = c.bpfObj.Close()
		c.bpfObj = nil
	}

	if c.resolver != nil {
		closeErr := c.resolver.Close()
		if closeErr == nil {
			c.resolver = nil
		}
		err = errors.Join(err, closeErr)
	}
	return err
}

func irqTracingBPFConstants(cpuID int32, maxEventsPerSecondPerCPU uint64) map[string]any {
	constants := map[string]any{"target_cpu": cpuID}
	if maxEventsPerSecondPerCPU != 0 {
		constants[sourceRateLimitConstant] = uint32(maxEventsPerSecondPerCPU/2 + maxEventsPerSecondPerCPU%2)
		constants[victimRateLimitConstant] = uint32(maxEventsPerSecondPerCPU / 2)
	}

	return constants
}
