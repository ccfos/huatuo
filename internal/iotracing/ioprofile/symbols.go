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
	"errors"
	"fmt"
	"slices"
	"strings"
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

type stackTables struct {
	object bpf.BPF
	main   uint32
	backup uint32
}

func newStackTables(object bpf.BPF) stackTables {
	return stackTables{
		object: object,
		main:   object.MapIDByName("stack_map_a"),
		backup: object.MapIDByName("io_stack_backup"),
	}
}

func (s stackTables) trace(id int32) ([bpfmap.StackTraceLen]uint64, error) {
	const backup = int32(abi.IotracingProfileStackIDFallback)
	if id&backup != 0 {
		return bpfmap.ReadStackTrace(s.object, s.backup, uint32(id&^backup))
	}

	return bpfmap.ReadStackTrace(s.object, s.main, uint32(id))
}

type processSymbols struct {
	executable string
	resolver   *symbol.UsymResolver
}

type stackResolver struct {
	processes map[abi.IotracingProfileProcessKey]processSymbols
}

func stackDepth(trace []uint64) int {
	if depth := slices.Index(trace, 0); depth >= 0 {
		return depth
	}

	return len(trace)
}

func stackFrames(trace []uint64, names []string) []types.ProfileFrame {
	frames := make([]types.ProfileFrame, len(trace))
	for i := range frames {
		var name string
		if len(names) != 0 {
			name = names[i]
		}
		if name == "" || name == "unknown" || strings.HasPrefix(name, "unknown ") || strings.HasPrefix(name, "[unknown]/") {
			name = fmt.Sprintf("0x%x", trace[len(trace)-1-i])
		}

		frames[i].Name = name
	}

	return frames
}

func (r *stackResolver) resolveNames(hint abi.IotracingProfileStackEvent, trace []uint64) []string {
	proc, err := procfs.NewProc(int(hint.TGID))
	if err != nil {
		return nil
	}
	stat, err := proc.Stat()
	startTicks := hint.ProcessStartNS / uint64(10*time.Millisecond)
	if err != nil || stat.Starttime != startTicks {
		return nil
	}

	executable, err := proc.Executable()
	if err != nil {
		return nil
	}

	identity := abi.IotracingProfileProcessKey{
		ProcessStartNS: hint.ProcessStartNS,
		TGID:           hint.TGID,
	}
	cache, ok := r.processes[identity]
	if !ok || cache.executable != executable {
		// Exec preserves the process identity but replaces its ELF and mappings.
		cache = processSymbols{
			executable: executable,
			resolver:   symbol.NewUsymResolver(),
		}
		r.processes[identity] = cache
	}

	return cache.resolver.UsymStackStrsReversed(hint.TGID, trace, len(trace))
}

// StackSymbols resolves stack hints while their processes are alive.
type StackSymbols struct {
	reader bpf.PerfEventReader

	// ELF reads must never hold mu or delay releasing the BPF tables.
	mu          sync.Mutex
	tables      stackTables
	frames      map[abi.IotracingProfileStackEvent][]types.ProfileFrame
	isResolving bool
}

// StartStackSymbols starts resolving stack hints before the capture window opens.
func StartStackSymbols(ctx context.Context, object bpf.BPF) (*StackSymbols, error) {
	reader, err := object.EventPipeByName(ctx, "io_stack_events", bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return nil, fmt.Errorf("open IO stack notification reader: %w", err)
	}

	s := &StackSymbols{
		reader: reader,
		tables: newStackTables(object),
		frames: make(map[abi.IotracingProfileStackEvent][]types.ProfileFrame),
	}
	go s.read(ctx)

	return s, nil
}

func (s *StackSymbols) read(ctx context.Context) {
	resolver := &stackResolver{processes: make(map[abi.IotracingProfileProcessKey]processSymbols)}

	var hint abi.IotracingProfileStackEvent
	var lost uint64
	for ctx.Err() == nil {
		err := s.reader.ReadInto(&hint)
		if err == nil {
			if resolveErr := s.resolveHint(resolver, hint); resolveErr != nil {
				log.WithError(resolveErr).Debug("read notified IO stack")
			}
			continue
		}

		var loss *bpf.PerfEventSamplesLostError
		if errors.As(err, &loss) {
			lost += loss.Count
			continue
		}
		if !errors.Is(err, types.ErrExitByCancelCtx) {
			log.WithError(err).Warn("read IO stack notifications; affected stacks may retain raw addresses")
		}

		break
	}
	if lost != 0 {
		log.WithField("count", lost).Warn("lost IO stack notifications; affected stacks may retain raw addresses")
	}
}

func (s *StackSymbols) resolveHint(resolver *stackResolver, hint abi.IotracingProfileStackEvent) error {
	s.mu.Lock()
	if s.tables.object == nil || hint.UserStack < 0 || s.frames[hint] != nil {
		s.mu.Unlock()
		return nil
	}
	trace, err := s.tables.trace(hint.UserStack)
	s.isResolving = err == nil
	s.mu.Unlock()
	if err != nil {
		return err
	}

	addresses := trace[:stackDepth(trace[:])]
	frames := stackFrames(addresses, resolver.resolveNames(hint, addresses))

	s.mu.Lock()
	if s.tables.object != nil {
		s.frames[hint] = frames
	}
	s.isResolving = false
	s.mu.Unlock()

	return nil
}

// Close releases the reader and freezes the cached frames without waiting for ELF reads.
func (s *StackSymbols) Close() {
	if s == nil {
		return
	}

	s.mu.Lock()
	if s.tables.object == nil {
		s.mu.Unlock()
		return
	}
	s.tables.object = nil
	isResolving := s.isResolving
	s.mu.Unlock()

	if err := s.reader.Close(); err != nil {
		log.WithError(err).Warn("close IO stack notification reader")
	}
	if isResolving {
		log.Warn("IO stack symbol resolution still running at capture end; affected stacks retain raw addresses")
	}
}
