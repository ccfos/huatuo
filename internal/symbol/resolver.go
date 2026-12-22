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

package symbol

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

// LineMode fixes the source information requested for every PC in a task.
type LineMode int

const (
	UserLinesOnly   LineMode = 0
	LinesOnly       LineMode = 1
	LinesWithInline LineMode = 2
)

// Validate checks modes supplied by a command or configuration file.
func (m LineMode) Validate() error {
	switch m {
	case UserLinesOnly, LinesOnly, LinesWithInline:
		return nil
	default:
		return fmt.Errorf("expected 0, 1 or 2, got %d", m)
	}
}

// KernelLinesEnabled reports whether the main kernel requires a vmlinux lookup.
func (m LineMode) KernelLinesEnabled() bool {
	return m == LinesOnly || m == LinesWithInline
}

// ResolvedFrame corresponds to one physical PC. Symbol, when present, is a
// read-only original function. Offset is valid only when Symbol is present.
type ResolvedFrame struct {
	Symbol    *symbol
	Offset    uint64
	SymbolErr error
	LineInfo  addr2line.Result
	LineErr   error
}

// SymbolResolver resolves a stack in one address space and owns its file readers.
type SymbolResolver interface {
	Symbolize(pid uint32, runtimePCs []uint64) ([]ResolvedFrame, error)
	Close() error
}

// Resolver belongs to a single task. Its caller serializes queries and Close.
type Resolver struct {
	kernel    SymbolResolver
	user      SymbolResolver
	closed    bool
	lookupPCs [KsymStackMaxDepth]uint64 // Reused across serialized stack lookups.
}

var (
	ErrLinesDisabled             = errors.New("source lines disabled")
	ErrSampleIdentityUnavailable = errors.New("sampled loading instance unavailable")
	ErrResolverClosed            = errors.New("symbol resolver closed")
)

// New enables user source lines in every mode. Cached process mappings last
// until Close, so PID reuse or a remapped address can lead to stale results.
func New(mode LineMode) *Resolver {
	lineState := &lineResolverState{mode: mode}
	return &Resolver{
		kernel: &kernelSymbolizer{lineState: lineState},
		user: &UsymResolver{
			lineState:       lineState,
			elfSymbolLimits: DefaultELFSymbolLimits(),
		},
	}
}

// Symbolize looks up exact PCs, using PID zero for the kernel and a process PID for user space.
// It preserves physical frame order and duplicates up to the first zero PC.
func (r *Resolver) Symbolize(pid uint32, runtimePCs []uint64) ([]ResolvedFrame, error) {
	if r.closed {
		return nil, ErrResolverClosed
	}
	backend := r.user
	if pid == 0 {
		backend = r.kernel
	}
	if backend == nil {
		return nil, errors.New("symbol: uninitialized resolver")
	}
	return backend.Symbolize(pid, runtimePCs)
}

// SymbolizeStack resolves a leaf-first BPF stack captured without skipping frames.
// The leaf is the sampled PC. Caller return addresses point past the call, so
// look up its last byte while keeping the original PCs for display fallback.
func (r *Resolver) SymbolizeStack(pid uint32, runtimePCs []uint64) ([]ResolvedFrame, error) {
	if len(runtimePCs) < 2 || len(runtimePCs) > len(r.lookupPCs) {
		return r.Symbolize(pid, runtimePCs)
	}
	pcs := r.lookupPCs[:0]
	for i, pc := range runtimePCs {
		if pc == 0 {
			break
		}
		if i > 0 && pc > 1 { // Never turn a caller into the zero terminator.
			pc--
		}
		pcs = append(pcs, pc)
	}
	return r.Symbolize(pid, pcs)
}

func stackPrefix(pcs []uint64) ([]uint64, error) {
	if len(pcs) > KsymStackMaxDepth {
		return nil, fmt.Errorf("symbol: stack depth %d exceeds %d", len(pcs), KsymStackMaxDepth)
	}
	if end := slices.Index(pcs, uint64(0)); end >= 0 {
		return pcs[:end], nil
	}
	return pcs, nil
}

// Close rejects further queries immediately. A subsequent Close retries owners
// that could not release their resources on the previous call.
func (r *Resolver) Close() error {
	r.closed = true
	closeBackend := func(name string, backend SymbolResolver) error {
		if backend == nil {
			return nil
		}
		if err := backend.Close(); err != nil {
			return fmt.Errorf("symbol: close %s resolver: %w", name, err)
		}
		return nil
	}
	return errors.Join(closeBackend("kernel", r.kernel), closeBackend("user", r.user))
}

const maxLineDiagnostics = 4 * maxLineTargets

// Some tools discard their main log or send it to the same stream as profile data.
var sourceLineLog = log.New(os.Stderr)

// Report each failure kind once per PID and target, regardless of PC.
type lineDiagnosticKey struct {
	pid          uint32
	target, kind string
}

func (s *lineResolverState) canReport() bool {
	return len(s.diagnostics) < maxLineDiagnostics
}

func (s *lineResolverState) report(pid uint32, target string, pc uint64, f *ResolvedFrame, mappings sections) {
	if !s.canReport() {
		return
	}
	kind := "source lookup failed"
	reason := f.LineErr
	switch {
	case reason == nil:
		reason = f.LineInfo.Fallback
		if reason == nil || errors.Is(reason, addr2line.ErrNoInlineInfo) {
			return
		}
		kind = "source lookup degraded"
		if s.mode == LinesWithInline {
			kind = "inline lookup degraded"
		}
	case errors.Is(reason, ErrSampleIdentityUnavailable):
		kind = "unverified sample"
	case errors.Is(reason, addr2line.ErrSourceLineNotFound):
		kind = "no source position"
	}

	// Only a reportable failure needs a user mapping lookup.
	if pid != 0 {
		if m := mappings.find(pc); m != nil {
			target = m.Pathname
		}
		if target == "" {
			target = "user mappings"
		}
	}
	key := lineDiagnosticKey{pid: pid, target: target, kind: kind}
	if _, ok := s.diagnostics[key]; ok {
		return
	}
	if s.diagnostics == nil {
		s.diagnostics = make(map[lineDiagnosticKey]struct{})
	}
	s.diagnostics[key] = struct{}{}
	sourceLineLog.Warnf("symbol: %s for %q (pid=%d pc=%#x): %v", key.kind, key.target, key.pid, pc, reason)
	if len(s.diagnostics) == maxLineDiagnostics {
		sourceLineLog.Warn("symbol: source diagnostic limit reached; further messages suppressed")
	}
}
