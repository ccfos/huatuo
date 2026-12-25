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

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

// ResolvedFrame corresponds to one physical PC. Symbol, when present, is a
// read-only original function. Offset is valid only when Symbol is present.
type ResolvedFrame struct {
	Symbol    *symbol
	Offset    uint64
	SymbolErr error
	LineInfo  addr2line.SourceLineResult
	LineErr   error
}

// SymbolResolver looks up exact instruction PCs in a validated, nonempty slice.
type SymbolResolver interface {
	symbolize(pid uint32, pcs []uint64) ([]ResolvedFrame, error)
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

// NewResolver enables user source lines in every mode. Cached process mappings last
// until Close, so PID reuse or a remapped address can lead to stale results.
func NewResolver(mode LineMode) *Resolver {
	lineState := &lineResolverState{mode: mode}
	return &Resolver{
		user: &UsymResolver{
			lineState:       lineState,
			elfSymbolLimits: DefaultELFSymbolLimits(),
		},
		kernel: &kernelSymbolizer{lineState: lineState},
	}
}

// ResolvedStack borrows the original PCs for display. Keep them unchanged
// until the stack has been formatted. Err reports a whole-stack failure.
type ResolvedStack struct {
	PCs    []uint64
	frames []ResolvedFrame
	Err    error
}

// Frames returns the leaf-first physical frames for custom output and caching.
func (s ResolvedStack) Frames() ([]ResolvedFrame, error) {
	return s.frames, s.Err
}

// Symbolize resolves a leaf-first BPF stack up to the first zero PC.
// PID zero selects the kernel. The first PC is the sampled instruction.
// Caller PCs are return addresses, so look up the last byte of each call
// without changing the original addresses used for display.
func (r *Resolver) Symbolize(pid uint32, pcs []uint64) ResolvedStack {
	stack := ResolvedStack{PCs: pcs[:min(len(pcs), KsymStackMaxDepth)]}
	if r.closed {
		stack.Err = ErrResolverClosed
		return stack
	}
	backend := r.user
	if pid == 0 {
		backend = r.kernel
	}
	if backend == nil {
		stack.Err = errors.New("symbol: uninitialized resolver")
		return stack
	}

	if len(pcs) > KsymStackMaxDepth {
		stack.Err = fmt.Errorf("symbol: stack depth %d exceeds %d", len(pcs), KsymStackMaxDepth)
		return stack
	}
	lookup := r.lookupPCs[:0]
	for i, pc := range pcs {
		if pc == 0 {
			break
		}
		if i > 0 && pc > 1 { // Never turn a caller into the zero terminator.
			pc--
		}
		lookup = append(lookup, pc)
	}
	stack.PCs = pcs[:len(lookup)]
	if len(lookup) != 0 {
		stack.frames, stack.Err = backend.symbolize(pid, lookup)
	}
	return stack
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
