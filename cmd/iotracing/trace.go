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
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/types"
)

// runTrace loads the BPF object, attaches probes for cfg.durationSecond
// seconds, then dumps and aggregates io_source_map. The duration timeout
// and signal handler are scoped to this call so the BPF object is always
// detached and closed before returning.
func runTrace(ctx context.Context, bpfPath string, cfg ioConfig, filters map[string]any, resolver *symbol.Resolver) (*types.IOTracingSnapshot, error) {
	bpfBytes, err := os.ReadFile(bpfPath)
	if err != nil {
		return nil, fmt.Errorf("read bpf object: %w", err)
	}

	b, err := bpf.LoadBPFFromBytes(filepath.Base(bpfPath), bpfBytes, filters)
	if err != nil {
		return nil, fmt.Errorf("load bpf: %w", err)
	}
	defer b.Close()

	captureCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	signalCtx, signalCancel := signal.NotifyContext(
		captureCtx,
		syscall.SIGHUP,
		syscall.SIGQUIT,
		syscall.SIGINT,
		syscall.SIGTERM,
	)
	defer signalCancel()

	// Earlier hooks can account IO while the remaining hooks are attaching.
	started := time.Now()
	reader, err := attachAndEventPipe(signalCtx, b)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	// Probe setup must not consume the requested capture window.
	timer := time.AfterFunc(time.Duration(cfg.durationSecond)*time.Second, cancel)
	defer timer.Stop()

	// Loading can outlast a short workload; signal only after the reader and probes are ready.
	fmt.Fprintln(os.Stderr, "iotracing: capture ready")

	return collectReport(b, reader, cfg, started, resolver)
}

// Detach before dumping so partial output includes a stable final IO snapshot.
func collectReport(b bpf.BPF, reader bpf.PerfEventReader, cfg ioConfig, started time.Time, resolver *symbol.Resolver) (*types.IOTracingSnapshot, error) {
	stalls, collectErr := collectStalls(reader, cfg.maxStack, resolver)

	if err := b.Detach(); err != nil {
		return nil, fmt.Errorf("detach bpf: %w", err)
	}

	// The configured deadline is not the sample duration after an early exit.
	elapsed := time.Since(started)
	processes, err := dumpAndAggregate(b, cfg, elapsed)
	if err != nil {
		return nil, err
	}

	snapshot := &types.IOTracingSnapshot{Processes: processes, StallStacks: stalls}
	if collectErr != nil {
		snapshot.FailureReason = types.IOTracingFailureReader
	}
	return snapshot, collectErr
}

// Keep the most recent stalls in chronological order, including on read errors.
// A zero limit still drains the reader until cancellation.
func collectStalls(reader bpf.PerfEventReader, maxStack uint64, resolver *symbol.Resolver) ([]types.IOScheduleEvent, error) {
	var event bpfScheduleDelay
	var readErr error
	ring := make([]types.IOScheduleEvent, 0, maxStack)
	head := 0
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

		pcs := bpf.SampledStack(event.Stack[:], int64(event.StackSize))
		resolved, err := resolver.Symbolize(0, pcs)
		if err != nil {
			readErr = fmt.Errorf("symbolize I/O stall: %w", err)
			break
		}
		stack, locations := symbol.EventStack(pcs, resolved)
		hostname, _ := process.Hostname(int(event.TGID))

		if len(ring) < cap(ring) {
			ring = ring[:len(ring)+1]
		}
		ring[head] = types.IOScheduleEvent{
			Comm:              bytesutil.ToStr(event.Comm[:]),
			ContainerHostname: hostname,
			PID:               event.TGID,
			TID:               event.TID,
			CPU:               event.CPU,
			ScheduleLatencyUS: event.DurationNS / 1000,
			Stack:             stack,
			StackLocations:    locations,
		}

		head = (head + 1) % cap(ring)
	}

	if len(ring) < cap(ring) || head == 0 {
		return ring, readErr
	}
	// Once the ring wraps, head points at the oldest stall.
	return slices.Concat(ring[head:], ring[:head]), readErr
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
