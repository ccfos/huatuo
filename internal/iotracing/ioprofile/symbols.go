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

type stackResolver struct {
	tables    stackTables
	processes map[abi.IotracingProfileProcessKey]*symbol.UsymResolver
	frames    map[abi.IotracingProfileStackEvent][]types.ProfileFrame
}

func newStackResolver(object bpf.BPF) *stackResolver {
	return &stackResolver{
		tables:    newStackTables(object),
		processes: make(map[abi.IotracingProfileProcessKey]*symbol.UsymResolver),
		frames:    make(map[abi.IotracingProfileStackEvent][]types.ProfileFrame),
	}
}

func (r *stackResolver) resolve(hint abi.IotracingProfileStackEvent) ([]types.ProfileFrame, error) {
	if hint.UserStack < 0 {
		return nil, nil
	}
	if frames, ok := r.frames[hint]; ok {
		return frames, nil
	}

	trace, err := r.tables.trace(hint.UserStack)
	if err != nil {
		return nil, err
	}

	depth := slices.Index(trace[:], 0)
	if depth < 0 {
		depth = len(trace)
	}
	names := r.resolveNames(hint, trace[:depth])
	frames := make([]types.ProfileFrame, depth)
	for i := range frames {
		var name string
		if len(names) != 0 {
			name = names[i]
		}
		if name == "" || name == "unknown" || strings.HasPrefix(name, "unknown ") || strings.HasPrefix(name, "[unknown]/") {
			name = fmt.Sprintf("0x%x", trace[depth-1-i])
		}

		frames[i].Name = name
	}
	r.frames[hint] = frames

	return frames, nil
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

	identity := abi.IotracingProfileProcessKey{
		ProcessStartNS: hint.ProcessStartNS,
		TGID:           hint.TGID,
	}
	resolver := r.processes[identity]
	if resolver == nil {
		// Inodes can coincide across file systems. Restrict each ELF cache to
		// the process whose mappings were used for symbolization.
		resolver = symbol.NewUsymResolver()
		r.processes[identity] = resolver
	}

	return resolver.UsymStackStrsReversed(hint.TGID, trace, len(trace))
}

// StackSymbols accepts new stacks during capture. Close joins the reader
// before the same cache is used to build the final profile.
type StackSymbols struct {
	reader   bpf.PerfEventReader
	done     chan struct{}
	resolver *stackResolver
}

// StartStackSymbols starts resolving stack hints before the capture window opens.
func StartStackSymbols(ctx context.Context, object bpf.BPF) (*StackSymbols, error) {
	reader, err := object.EventPipeByName(ctx, "io_stack_events", bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return nil, fmt.Errorf("open IO stack notification reader: %w", err)
	}

	s := &StackSymbols{
		reader:   reader,
		done:     make(chan struct{}),
		resolver: newStackResolver(object),
	}
	go s.read(ctx)

	return s, nil
}

func (s *StackSymbols) read(ctx context.Context) {
	defer close(s.done)

	var hint abi.IotracingProfileStackEvent
	var lost uint64
	for ctx.Err() == nil {
		err := s.reader.ReadInto(&hint)
		if err == nil {
			if _, resolveErr := s.resolver.resolve(hint); resolveErr != nil {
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

// Close stops the hint reader and waits until it no longer updates the cache.
func (s *StackSymbols) Close() {
	if s == nil || s.done == nil {
		return
	}

	if err := s.reader.Close(); err != nil {
		log.WithError(err).Warn("close IO stack notification reader")
	}
	<-s.done
	s.done = nil
}
