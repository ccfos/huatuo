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
	"slices"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

const (
	maxCachedPCs     = 32 << 10
	maxCachedPCBytes = 16 << 20
)

// ResolvedFrame corresponds to one physical PC. Symbol, when present, is a
// read-only original function. Offset is relative to that function and uses
// the sampled PC for kernel symbols and the lookup PC for user symbols.
type ResolvedFrame struct {
	Symbol    *symbol
	Offset    uint64
	SymbolErr error
	LineInfo  addr2line.SourceLines
	LineErr   error
}

// HasMappingFault reports whether previously cached results from the
// same mapping must also be discarded.
func (f *ResolvedFrame) HasMappingFault() bool {
	return f.LineErr != nil && errors.Is(f.LineErr, addr2line.ErrMappingFault)
}

// IsCacheable reports whether a later sample can reuse this frame
// without hiding a failed lookup or an unverified mapping.
func (f *ResolvedFrame) IsCacheable() bool {
	if f.SymbolErr != nil {
		// A verified ELF may have no symbol for the PC, even with a Go line.
		failure := f.userSymbolFailure()
		if failure == nil || !failure.hasELFPC || failure.cause != nil {
			return false
		}
	} else if f.Symbol == nil || f.Symbol.Name == "" {
		return false
	}
	//nolint:errorlint // A joined error may also contain an I/O failure.
	if f.LineErr == ErrLinesDisabled {
		return f.Symbol != nil && f.Symbol.Module != ""
	}
	return f.LineInfo.IsCacheable() && (f.LineErr == nil || isSourceInfoMissing(f.LineErr))
}

// SymbolResolver looks up instructions and displays the corresponding sampled
// addresses. Both slices have the same nonzero length.
type SymbolResolver interface {
	symbolize(pid uint32, lookupPCs, sampledPCs []uint64) ([]ResolvedFrame, error)
	Close() error
}

// Resolver belongs to a single task. Its caller serializes queries and Close.
type Resolver struct {
	kernel    SymbolResolver
	user      SymbolResolver
	closed    bool
	lineState *lineResolverState

	// Reuse the buffer for adjusted caller PCs without changing the sampled stack.
	adjustedPCs [unix.PERF_MAX_STACK_DEPTH]uint64
}

var (
	ErrLinesDisabled             = errors.New("source lines disabled")
	ErrSampleIdentityUnavailable = errors.New("sampled loading instance unavailable")
	ErrResolverClosed            = errors.New("symbol resolver closed")
)

// NewResolver always requests native user inline frames and Go source lines.
// A stack with unmapped PCs can trigger one more maps read to find new libraries.
// Known mappings last until Close, so PID reuse or remapping can yield stale results.
func NewResolver(mode KernelLineMode) *Resolver {
	lineState := &lineResolverState{}
	userBudget := pcCacheBudget{
		entries: maxCachedPCs,
		bytes:   maxCachedPCBytes,
	}
	var kernelBudget pcCacheBudget
	if mode.KernelLinesEnabled() {
		// Two 60 s On-CPU runs cached 5,851 and 5,540 kernel PCs. Reserve
		// 8,192 slots so user ELFs cannot exhaust them. Long chains may hit
		// the byte limit first. Allocate only on the first successful lookup.
		kernelBudget.entries = maxCachedPCs / 4
		kernelBudget.bytes = maxCachedPCBytes / 4
		userBudget.entries -= kernelBudget.entries
		userBudget.bytes -= kernelBudget.bytes
	}

	return &Resolver{
		lineState: lineState,
		user: &UsymResolver{
			lineState:        lineState,
			pcBudget:         userBudget,
			addrToNameLimits: defaultELFAddrToNameLimits(),
		},
		kernel: &kernelSymbolizer{
			mode:      mode,
			lineState: lineState,
			pcBudget:  kernelBudget,
		},
	}
}

// Each ELF owns one link-time PC namespace. User ELFs share the remaining
// user budget, while vmlinux has its own share of the same task limit.
type pcCacheBudget struct {
	entries int
	bytes   int
}

type pcCache struct {
	frames map[uint64]ResolvedFrame
	bytes  int
}

func (c *pcCache) lookup(pc uint64) (ResolvedFrame, bool) {
	frame, ok := c.frames[pc]
	if ok {
		frame.LineInfo.Frames = slices.Clone(frame.LineInfo.Frames)
	}
	return frame, ok
}

func (c *pcCache) add(pc uint64, frame *ResolvedFrame, remaining *pcCacheBudget) {
	if remaining.entries == 0 || frame.LineErr != nil || len(frame.LineInfo.Frames) == 0 || !frame.IsCacheable() {
		return
	}
	if _, ok := c.frames[pc]; ok {
		return
	}

	// Estimate the map slot, symbol or miss record and 40 bytes per source frame on 64-bit hosts.
	size := 256 + 40*len(frame.LineInfo.Frames)
	if frame.Symbol != nil {
		size += len(frame.Symbol.Name) + len(frame.Symbol.Module)
	} else if failure := frame.userSymbolFailure(); failure != nil {
		size += len(failure.path)
	}
	for _, line := range frame.LineInfo.Frames {
		size += len(line.Name) + len(line.File)
	}
	if size > remaining.bytes {
		return
	}

	if c.frames == nil {
		c.frames = make(map[uint64]ResolvedFrame)
	}
	// Callers can edit their source frames. Strings and original symbols are immutable.
	cached := *frame
	cached.LineInfo.Frames = slices.Clone(frame.LineInfo.Frames)
	c.frames[pc] = cached
	c.bytes += size
	remaining.bytes -= size
	remaining.entries--
}

func (c *pcCache) release(remaining *pcCacheBudget) {
	remaining.entries += len(c.frames)
	remaining.bytes += c.bytes
	*c = pcCache{}
}

// ResolvedStack borrows the original PCs for display. Keep them unchanged
// until the stack has been formatted. Err reports a whole-stack failure.
type ResolvedStack struct {
	PCs    []uint64
	Frames []ResolvedFrame // Leaf-first physical frames, indexed like PCs.
	Err    error
	// NewMappingFault invalidates previously cached stacks. Later lookups
	// on the retired reader keep its error without invalidating other stacks.
	NewMappingFault bool
}

// Symbolize resolves a leaf-first BPF stack up to the first zero PC.
// Pass the byte count returned by bpf_get_stack to ignore unused buffer slots.
// Nonpositive counts yield an empty stack. Omit the count for stack map lookups.
// PID zero selects the kernel. The first PC is the sampled instruction.
// Caller PCs are return addresses, so look up the last byte of each call
// without changing the original addresses used for display.
func (r *Resolver) Symbolize(pid uint32, pcs []uint64, byteCount ...int64) ResolvedStack {
	if len(byteCount) > 1 {
		return ResolvedStack{Err: fmt.Errorf("symbol: expected at most one stack byte count, got %d", len(byteCount))}
	}

	if len(byteCount) == 1 {
		if byteCount[0] <= 0 {
			pcs = nil
		} else {
			pcs = pcs[:min(int64(len(pcs)), byteCount[0]/8)]
		}
	}

	stack := ResolvedStack{PCs: pcs[:min(len(pcs), unix.PERF_MAX_STACK_DEPTH)]}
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

	if len(pcs) > unix.PERF_MAX_STACK_DEPTH {
		stack.Err = fmt.Errorf("symbol: stack depth %d exceeds %d", len(pcs), unix.PERF_MAX_STACK_DEPTH)
		return stack
	}
	lookup := r.adjustedPCs[:0]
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
		r.lineState.newMappingFault = false
		stack.Frames, stack.Err = backend.symbolize(pid, lookup, stack.PCs)
		stack.NewMappingFault = r.lineState.newMappingFault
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
