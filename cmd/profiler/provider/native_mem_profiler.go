// Copyright 2025, 2026 The HuaTuo Authors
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
	"os"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/native_physical_usage.c -o $BPF_DIR/native_physical_usage.o
//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/native_virtual_alloc.c -o $BPF_DIR/native_virtual_alloc.o
//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/native_physical_alloc.c -o $BPF_DIR/native_physical_alloc.o

const (
	programTracePageAlloc     = "trace_page_alloc"
	programTracePageFreeEntry = "trace_page_free_entry"
	programTracePageFree      = "trace_page_free"
	programTraceFolioFree     = "trace_folio_free"

	symbolPageAddNewAnonRmap  = "page_add_new_anon_rmap"
	symbolPageRemoveRmap      = "page_remove_rmap"
	symbolFolioAddNewAnonRmap = "folio_add_new_anon_rmap"
	symbolFolioRemoveRmapPtes = "folio_remove_rmap_ptes"
)

type physicalUsageAttachConfig struct {
	AttachOpts      []bpf.AttachOption
	CountFolioPages bool
}

type memNativeProfiler struct {
	config  Config
	bpf     bpf.BPF
	ringCtx *ringBufferContext

	internalMode profiling.Mode
	probability  uint
	pageSize     int64
}

var hasKprobeFunction = bpf.HasKprobeFunction

func (p *memNativeProfiler) Finalize(ctx context.Context, enqueue func(*pipeline.SampleBatch) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := p.bpf.Detach(); err != nil {
		return fmt.Errorf("stop native sampling: %w", err)
	}

	return p.ringCtx.drainFinalRingBuffers(
		ctx,
		func() any { return &abi.ProfilerEventBase{} },
		enqueue,
		p.convertValueToBytes,
	)
}

func (p *memNativeProfiler) Stop() error {
	var readerErr error
	if p.ringCtx != nil {
		readerErr = p.ringCtx.Close()
		if readerErr == nil {
			p.ringCtx = nil
		}
	}

	err := closeBPF(p.bpf)
	p.bpf = nil

	return errors.Join(readerErr, err)
}

func (p *memNativeProfiler) Start(ctx context.Context) error {
	cfg := &p.config
	if err := validateNativePIDs("memory", cfg.PIDs); err != nil {
		return err
	}

	if err := requireRoot(); err != nil {
		return err
	}

	p.pageSize = int64(os.Getpagesize())

	internalMode, err := resolveMemMode(cfg.Mode)
	if err != nil {
		return err
	}

	p.internalMode = internalMode
	probability, err := resolveProbability(cfg.PhysicalMemoryProbability)
	if err != nil {
		return err
	}

	p.probability = probability

	log.Info("starting native memory profiler mode: ", p.internalMode)

	cgroupCSSRef, err := resolveContainerCgroupCSSRef(cfg, subsystem.SubsystemMemory)
	if err != nil {
		return err
	}

	loadConfig, err := newNativeMemoryBPFLoadConfig(
		p.internalMode,
		cfg.PID(),
		cgroupCSSRef,
		cfg.ThreadGroup,
		p.probability,
	)
	if err != nil {
		return err
	}

	dbg := bpf.NewDbg(cfg.LogBpfDebug)

	b, err := bpf.LoadBPF(loadConfig.ObjectFile, dbg.WithBpfDbg(loadConfig.Constants))
	if err != nil {
		return fmt.Errorf("failed to load bpf: %w", err)
	}

	ringCtx, err := newRingBufferContext(
		b,
		ctx,
		4096*257,
		p.internalMode,
		cfg.KernelLineMode,
	)
	if err != nil {
		readerErr := fmt.Errorf("create native memory event readers: %w", err)
		if closeErr := b.Close(); closeErr != nil {
			return errors.Join(
				readerErr,
				fmt.Errorf("close BPF after reader creation failure: %w", closeErr),
			)
		}

		return readerErr
	}

	if err := b.AttachWithOptions(loadConfig.AttachOpts); err != nil {
		return errors.Join(
			fmt.Errorf("attach native memory probes: %w", err),
			ringCtx.Close(),
			b.Close(),
		)
	}

	p.bpf = b
	p.ringCtx = ringCtx
	log.Info("eBPF attached")

	return nil
}

// nativeMemoryBPFLoadConfig holds the configuration needed to load and attach a BPF program.
type nativeMemoryBPFLoadConfig struct {
	// ObjectFile is the BPF object file name (e.g., "native_virtual_alloc.o").
	ObjectFile string
	// Constants are the constant values to be substituted in the BPF program.
	Constants map[string]any
	// AttachOpts specifies how to attach the BPF program to kernel hooks.
	AttachOpts []bpf.AttachOption
}

// newNativeMemoryBPFLoadConfig creates a BPF load configuration based on the profiler mode.
// It returns the appropriate object file, constants, and attachment options for the given mode.
func newNativeMemoryBPFLoadConfig(
	internalMode profiling.Mode,
	pid int,
	cgroupCSSRef cgroups.CSSRef,
	threadGroup bool,
	probability uint,
) (*nativeMemoryBPFLoadConfig, error) {
	constants := newNativeBPFConstants(pid, cgroupCSSRef, threadGroup)

	switch internalMode {
	case profiling.ModeVirtualAlloc:
		return &nativeMemoryBPFLoadConfig{
			ObjectFile: "native_virtual_alloc.o",
			Constants:  constants,
			AttachOpts: []bpf.AttachOption{
				{
					ProgramName: "trace_mmap",
					Symbol:      "do_mmap",
				},
			},
		}, nil
	case profiling.ModePhysicalUsage:
		attachCfg, err := newPhysicalUsageAttachConfig()
		if err != nil {
			return nil, err
		}

		constants["profiler_sampling_prob"] = uint8(probability)
		constants["profiler_folio_npages"] = attachCfg.CountFolioPages

		return &nativeMemoryBPFLoadConfig{
			ObjectFile: "native_physical_usage.o",
			Constants:  constants,
			AttachOpts: attachCfg.AttachOpts,
		}, nil
	case profiling.ModePhysicalAlloc:
		attachOpt, err := newPhysicalAllocAttachOption()
		if err != nil {
			return nil, err
		}

		constants["profiler_sampling_prob"] = uint8(probability)
		constants["profiler_folio_npages"] = attachOpt.Symbol == symbolFolioAddNewAnonRmap

		return &nativeMemoryBPFLoadConfig{
			ObjectFile: "native_physical_alloc.o",
			Constants:  constants,
			AttachOpts: []bpf.AttachOption{attachOpt},
		}, nil
	}

	return nil, fmt.Errorf("unsupported mem profiler mode: %q", internalMode)
}

func newPhysicalAllocAttachOption() (bpf.AttachOption, error) {
	if hasKprobeFunction(symbolFolioAddNewAnonRmap) {
		return bpf.AttachOption{
			ProgramName: programTracePageAlloc,
			Symbol:      symbolFolioAddNewAnonRmap,
		}, nil
	}

	if hasKprobeFunction(symbolPageAddNewAnonRmap) {
		return bpf.AttachOption{
			ProgramName: programTracePageAlloc,
			Symbol:      symbolPageAddNewAnonRmap,
		}, nil
	}

	return bpf.AttachOption{}, fmt.Errorf("no supported physical alloc kprobe found: tried %s, %s",
		symbolPageAddNewAnonRmap, symbolFolioAddNewAnonRmap)
}

func newPhysicalUsageAttachConfig() (physicalUsageAttachConfig, error) {
	if hasKprobeFunction(symbolFolioAddNewAnonRmap) && hasKprobeFunction(symbolFolioRemoveRmapPtes) {
		return physicalUsageAttachConfig{
			AttachOpts: []bpf.AttachOption{
				{
					ProgramName: programTracePageAlloc,
					Symbol:      symbolFolioAddNewAnonRmap,
				},
				{
					ProgramName: programTraceFolioFree,
					Symbol:      symbolFolioRemoveRmapPtes,
				},
			},
			CountFolioPages: true,
		}, nil
	}

	if hasKprobeFunction(symbolFolioAddNewAnonRmap) && hasKprobeFunction(symbolPageRemoveRmap) {
		return physicalUsageAttachConfig{
			AttachOpts: []bpf.AttachOption{
				{
					ProgramName: programTracePageAlloc,
					Symbol:      symbolFolioAddNewAnonRmap,
				},
				{
					ProgramName: programTracePageFreeEntry,
					Symbol:      symbolPageRemoveRmap,
				},
				{
					ProgramName: programTracePageFree,
					Symbol:      symbolPageRemoveRmap,
				},
			},
		}, nil
	}

	if hasKprobeFunction(symbolPageAddNewAnonRmap) && hasKprobeFunction(symbolPageRemoveRmap) {
		return physicalUsageAttachConfig{
			AttachOpts: []bpf.AttachOption{
				{
					ProgramName: programTracePageAlloc,
					Symbol:      symbolPageAddNewAnonRmap,
				},
				{
					ProgramName: programTracePageFreeEntry,
					Symbol:      symbolPageRemoveRmap,
				},
				{
					ProgramName: programTracePageFree,
					Symbol:      symbolPageRemoveRmap,
				},
			},
		}, nil
	}

	return physicalUsageAttachConfig{}, fmt.Errorf(
		"no supported physical usage kprobe pair found: tried %s/%s, %s/%s, %s/%s",
		symbolFolioAddNewAnonRmap,
		symbolFolioRemoveRmapPtes,
		symbolFolioAddNewAnonRmap,
		symbolPageRemoveRmap,
		symbolPageAddNewAnonRmap,
		symbolPageRemoveRmap,
	)
}

func (p *memNativeProfiler) ReadDataLoop(ctx context.Context, enqueue func(*pipeline.SampleBatch) error) error {
	ringCtx := p.ringCtx
	if ringCtx == nil {
		return errors.New("native memory event readers are not initialized; call Start before ReadDataLoop")
	}

	ticker := time.NewTicker(drainInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}

		err := ringCtx.swapAndDrainRingBuffer(func() any { return &abi.ProfilerEventBase{} }, enqueue, p.convertValueToBytes)
		if err != nil {
			if errors.Is(err, types.ErrExitByCancelCtx) {
				return nil
			}

			return fmt.Errorf("drain native samples: %w", err)
		}
	}
}

func (p *memNativeProfiler) convertValueToBytes(value int64) (int64, error) {
	switch p.internalMode {
	case profiling.ModeVirtualAlloc:
		return value, nil
	case profiling.ModePhysicalUsage:
		return window.ScaleValue(value, p.pageSize)
	case profiling.ModePhysicalAlloc:
		bytes, err := window.ScaleValue(value, p.pageSize)
		if err != nil {
			return 0, err
		}

		bytes, err = window.ScaleValue(bytes, 100)
		if err != nil {
			return 0, err
		}

		if p.probability == 0 {
			return 0, fmt.Errorf("physical memory sampling probability must be positive")
		}

		return bytes / int64(p.probability), nil
	default:
		return 0, fmt.Errorf("unsupported memory mode %q", p.internalMode)
	}
}
