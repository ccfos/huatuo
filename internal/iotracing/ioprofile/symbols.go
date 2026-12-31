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

// Resolve new IO stacks while their processes are still available.
package ioprofile

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/pkg/types"
)

func sameProcess(pid uint32, startNS uint64) bool {
	proc, err := procfs.NewProc(int(pid))
	if err != nil {
		return false
	}
	stat, err := proc.Stat()
	return err == nil && stat.Starttime == startNS/uint64(10*time.Millisecond)
}

// StackResolver resolves stack events while their processes are alive.
type StackResolver struct {
	reader bpf.PerfEventRawReader
	done   chan struct{}

	// ELF reads must never hold mu or delay releasing the stack map.
	mu         sync.Mutex
	bpf        bpf.BPF
	stackMapID uint32
	frames     map[abi.IotracingProfileStackEvent][]types.ProfileFrame
}

// StartStackResolver starts resolving stack events before the capture window opens.
func StartStackResolver(ctx context.Context, object bpf.BPF) (*StackResolver, error) {
	reader, err := object.RawEventPipeByName(ctx, "io_stack_events", bpf.PerfEventReaderOptions{
		PerCPUBufferBytes: bpf.DefaultPerfEventBufferBytes,
		WatermarkBytes:    1,
	})
	if err != nil {
		return nil, fmt.Errorf("open IO stack notification reader: %w", err)
	}

	s := &StackResolver{
		reader:     reader,
		done:       make(chan struct{}),
		bpf:        object,
		stackMapID: object.MapIDByName("stack_map_a"),
		frames:     make(map[abi.IotracingProfileStackEvent][]types.ProfileFrame),
	}
	go s.readStackEvents(ctx)

	return s, nil
}

func (s *StackResolver) readStackEvents(ctx context.Context) {
	defer close(s.done)
	resolver := symbol.NewResolver(symbol.KernelLinesDisabled)
	defer func() {
		if err := resolver.Close(); err != nil {
			log.WithError(err).Warn("close IO stack resolver")
		}
	}()
	var record bpf.PerfEventRawRecord
	var event abi.IotracingProfileStackEvent
	for ctx.Err() == nil {
		if err := s.reader.ReadRawInto(&record); err != nil {
			if !errors.Is(err, bpf.ErrPerfEventReaderFlushed) && !errors.Is(err, types.ErrExitByCancelCtx) {
				log.WithError(err).Warn("read IO stack notifications; affected stacks may retain raw addresses")
			}
			return
		}
		if record.LostSamples != 0 {
			log.Warnf("lost %d IO stack notifications; affected stacks may retain raw addresses", record.LostSamples)
			continue
		}
		if _, err := binary.Decode(record.RawSample, binary.NativeEndian, &event); err != nil {
			log.WithError(err).Warn("decode IO stack notification; retaining raw addresses")
			continue
		}
		if err := s.resolveUserStack(resolver, event); err != nil {
			log.WithError(err).Debug("read notified IO stack")
		}
	}
}

// Probes are detached. Drain queued hints, but leave the output budget for
// diagnostics if a procfs or ELF read stalls.
func (s *StackResolver) drain(ctx context.Context) {
	if s == nil {
		return
	}
	defer s.Close()
	if err := s.reader.Flush(); err != nil {
		log.WithError(err).Warn("flush IO stack notifications; affected stacks may retain raw addresses")
		return
	}
	select {
	case <-s.done:
	case <-ctx.Done():
	case <-time.After(100 * time.Millisecond):
		log.Warn("IO symbol lookup timed out after 100ms; retaining raw addresses for unresolved stacks")
	}
}

func (s *StackResolver) resolveUserStack(resolver *symbol.Resolver, event abi.IotracingProfileStackEvent) error {
	s.mu.Lock()
	if s.bpf == nil || event.UserStack < 0 || s.frames[event] != nil {
		s.mu.Unlock()
		return nil
	}
	trace, err := bpfmap.ReadStackTrace(s.bpf, s.stackMapID, uint32(event.UserStack))
	s.mu.Unlock()
	if err != nil {
		return err
	}

	var frames []types.ProfileFrame
	if event.TGID != 0 && sameProcess(event.TGID, event.ProcessStartNS) {
		stack := resolver.Symbolize(event.TGID, trace[:])
		if stack.Err != nil {
			return stack.Err
		}
		frames = stack.FormatBatchFrames()
	} else {
		frames = bpfmap.StackFrames(trace[:], nil)
	}

	s.mu.Lock()
	if s.bpf != nil {
		s.frames[event] = frames
	}
	s.mu.Unlock()

	return nil
}

// Close releases the reader and freezes the cached frames without waiting for ELF reads.
func (s *StackResolver) Close() {
	if s == nil {
		return
	}

	s.mu.Lock()
	if s.bpf == nil {
		s.mu.Unlock()
		return
	}
	s.bpf = nil
	s.mu.Unlock()

	if err := s.reader.Close(); err != nil {
		log.WithError(err).Warn("close IO stack notification reader")
	}
}
