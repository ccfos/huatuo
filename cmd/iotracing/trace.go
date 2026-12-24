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

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ccfos/huatuo/internal/timeutil"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/types"
)

type traceSession struct {
	cfg     ioConfig
	options ioProfileOptions
	bpfPath string
	filters map[string]any

	object        bpf.BPF
	reader        bpf.PerfEventReader
	stackResolver *ioprofile.StackResolver
	stopReading   context.CancelFunc
	started       time.Time
	stalls        []types.IOScheduleEvent

	diagnostics *types.IOTracingSnapshot
	writeLocal  func(*types.IOTracingSnapshot) error
	writeErr    error
	sampleErr   error
	stopErr     error
}

func (s *traceSession) Start(ctx context.Context) error {
	// Diagnostics and profiling share one object and one set of attachments.
	opts := bpf.LoadOptions{
		ObjectSource: bpf.FromPath(filepath.Base(s.bpfPath), s.bpfPath),
		Constants:    s.filters,
	}
	isProfiling := !s.options.isProfileDisabled
	if isProfiling {
		// The mounted host procfs gives the TGID used by BPF.
		self, err := procfs.Self()
		if err != nil {
			return fmt.Errorf("read iotracing TGID from procfs: %w", err)
		}
		opts.Constants["io_profile_self_pid"] = uint32(self.PID)
		opts.Constants["io_profile_interval_ns"] = uint64(s.options.stackInterval)
		opts.Constants["io_profile_every"] = s.options.stackEvery
		// The shared object reserves one entry per profile map for diagnostics alone.
		opts.Maps = map[string]bpf.MapOptions{
			"stack_map_a":        {ExtraMaxEntries: 16384 - 1},
			"io_inflight":        {ExtraMaxEntries: 32768 - 1},
			"io_representatives": {ExtraMaxEntries: 32768 - 1},
			"io_counts":          {ExtraMaxEntries: 4096 - 1},
		}
	}
	var err error
	s.object, err = bpf.LoadWithOptions(opts)
	if err != nil {
		return fmt.Errorf("load iotracing BPF: %w", err)
	}

	stallCtx, stopReading := context.WithCancel(ctx)
	s.stopReading = stopReading
	if isProfiling {
		s.stackResolver, err = ioprofile.StartStackResolver(ctx, s.object)
		if err != nil {
			return errors.Join(err, s.Stop())
		}
	}

	s.started = time.Now()
	s.reader, err = attachAndEventPipe(stallCtx, s.object, isProfiling)
	if err != nil {
		return errors.Join(err, s.Stop())
	}
	return nil
}

func (s *traceSession) ReadDataLoop(ctx context.Context, _ func(*pipeline.SampleBatch) error) error {
	// Stop only the stall reader here. Stack notifications drain after detachment.
	defer context.AfterFunc(ctx, s.stopReading)()
	fmt.Fprintln(os.Stderr, "iotracing: capture ready")
	var err error
	s.stalls, err = collectStalls(s.reader, s.cfg.maxStack)
	return err
}

func (s *traceSession) Finalize(ctx context.Context, enqueue func(*pipeline.SampleBatch) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.object.Detach(); err != nil {
		return fmt.Errorf("detach bpf: %w", err)
	}

	observed := timeutil.Now()
	processes, err := dumpAndAggregate(s.object, s.cfg, observed.Sub(s.started))
	if err != nil {
		return err
	}

	s.diagnostics = &types.IOTracingSnapshot{
		ObservedTimestamp: observed,
		Processes:         processes,
		StallStacks:       s.stalls,
	}
	if s.writeLocal != nil {
		// A failed SVG export must not prevent delivery of the diagnostics.
		s.writeErr = s.writeLocal(s.diagnostics)
	}
	if s.options.isProfileDisabled {
		return nil
	}

	s.sampleErr = s.enqueueProfile(ctx, enqueue)
	return s.sampleErr
}

func (s *traceSession) Stop() error {
	s.stopReading()
	s.stackResolver.Close()
	var err error
	if s.reader != nil {
		err = s.reader.Close()
	}
	s.stopErr = errors.Join(err, s.object.Close())
	return s.stopErr
}

// collectStalls drains the iodelay perf reader until ctx cancellation
// and returns the most recent maxStack samples in chronological order.
// A ring buffer is used so that long traces don't lose the events that
// are usually most relevant for diagnosis — the ones closest to the end
// of the window.
func collectStalls(reader bpf.PerfEventReader, maxStack uint64) ([]types.IOScheduleEvent, error) {
	var (
		event   bpfScheduleDelay
		ring    []types.IOScheduleEvent
		readErr error
		head    uint64
		count   uint64
	)

	if maxStack > 0 {
		ring = make([]types.IOScheduleEvent, maxStack)
	}

	for {
		if err := reader.ReadInto(&event); err != nil {
			if errors.Is(err, bpf.ErrPerfEventSamplesLost) {
				log.WithError(err).Warn("lost BPF perf event samples")
				continue
			}
			if errors.Is(err, types.ErrExitByCancelCtx) {
				break
			}

			readErr = fmt.Errorf("read event: %w", err)
			break
		}

		if maxStack == 0 {
			continue
		}

		hostname, _ := process.Hostname(int(event.TGID))

		ring[head] = types.IOScheduleEvent{
			Comm:              bytesutil.ToStr(event.Comm[:]),
			ContainerHostname: hostname,
			PID:               event.TGID,
			TID:               event.TID,
			CPU:               event.CPU,
			ScheduleLatencyUS: event.DurationNS / 1000,
			Stack:             symbol.KsymStackStrs(event.Stack[:], symbol.KsymStackMinDepth),
		}

		head = (head + 1) % maxStack
		if count < maxStack {
			count++
		}
	}

	if count < maxStack {
		return ring[:count], readErr
	}

	// Buffer wrapped: head points to the oldest entry. Stitch
	// [head:] + [:head] so output stays oldest-to-newest.
	out := make([]types.IOScheduleEvent, 0, maxStack)
	out = append(out, ring[head:]...)
	out = append(out, ring[:head]...)

	return out, readErr
}

// dumpAndAggregate reads io_source_map after detach and reduces it into
// per-process stats, ordered by total block IO and capped by
// cfg.maxProcess / cfg.maxFilesPerProcess.
func dumpAndAggregate(b bpf.BPF, cfg ioConfig, elapsed time.Duration) ([]types.ProcessFileIOStats, error) {
	iodata, err := b.DumpMapByName(bpfSourceMapName)
	if err != nil {
		return nil, fmt.Errorf("dump %s: %w", bpfSourceMapName, err)
	}

	table := make(ProcessIOTable)

	for _, dataRaw := range iodata {
		var record bpfFilesystemIO

		if err := binary.Read(bytes.NewReader(dataRaw.Value), binary.LittleEndian, &record); err != nil {
			return nil, fmt.Errorf("decode %s entry: %w", bpfSourceMapName, err)
		}

		blkSize := record.BlockWriteBytes + record.BlockReadBytes
		table.Add(record.TGID, &fileEntry{Record: &record, Size: blkSize})
	}

	groups := table.TopN(int(cfg.maxProcess))

	processes := make([]types.ProcessFileIOStats, 0, len(groups))
	for _, g := range groups {
		processes = append(processes, buildProcessFileIOStats(g, cfg, elapsed))
	}

	return processes, nil
}
