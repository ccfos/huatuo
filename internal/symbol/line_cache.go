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

	"github.com/hashicorp/golang-lru/simplelru"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/internal/symbol/addr2line/dwarf"
)

const (
	maxLineTargets       = 16
	maxLineDiagnostics   = 4 * maxLineTargets
	maxFileResultEntries = 4096
	maxFileResultBytes   = 2 << 20
	maxTaskResultBytes   = 8 << 20
)

// LineResolver owns one prepared file. PCs use its link-time address space.
type LineResolver interface {
	Resolve(queryPC uint64) (addr2line.Result, error)
	Close() error
}

// All readers in a task share the same lookup mode and resource limits.
type lineResolverState struct {
	mode        LineMode
	mappings    dwarf.MappingBudget
	targets     int
	resultBytes uint64
	diagnostics map[lineDiagnosticKey]struct{}
}

// Some tools discard their main log or send it to the same stream as profile data.
var sourceLineLog = log.New(os.Stderr)

// Multiple PCs in the same unavailable image should produce only one warning.
type lineDiagnosticKey struct {
	pid          uint32
	target, kind string
}

type cachedLineResolver struct {
	reader LineResolver
	lineCache
	lineState *lineResolverState
	initErr   error // Includes terminal failures during lazy section initialization.
	closed    bool
}

// Results can outlive a reader when an ELF is opened for just one stack.
type lineCache struct {
	results           *simplelru.LRU
	cachedResultBytes uint64
}

type cachedLine struct {
	result       addr2line.Result
	symbol       *symbol
	symbolOffset uint64
	missing      bool
	bytes        uint64
}

// All over-budget opens share this resolver because it owns no resources.
var targetLimitResolver = &cachedLineResolver{initErr: errors.New("symbol: task line target limit reached")}

// Retry a transient failure on the next stack only. Even a failed open
// must retain its reader when cleanup is still pending.
func (r *cachedLineResolver) retryOpen() bool {
	if r.reader != nil || r.initErr == nil {
		return false
	}
	if r == targetLimitResolver || errors.Is(r.initErr, dwarf.ErrMappingBudget) {
		return true
	}
	for _, cause := range []error{
		unix.EAGAIN, unix.EINTR, unix.EBUSY, unix.ETIMEDOUT,
		unix.EMFILE, unix.ENFILE, unix.ENOMEM, unix.ENOSPC, unix.EDQUOT,
	} {
		if errors.Is(r.initErr, cause) {
			return true
		}
	}
	return false
}

// open must return an owner alongside an error if its cleanup is incomplete.
// The caller stores the returned resolver in the target until release succeeds.
func (s *lineResolverState) open(target string, open func() (LineResolver, error)) *cachedLineResolver {
	if s.targets >= maxLineTargets {
		return targetLimitResolver
	}

	// Reserve before opening because a failed open can still return a reader
	// with live mappings. A negative result alone needs no backend slot.
	s.targets++
	reader, err := open()
	resolver := &cachedLineResolver{reader: reader, lineState: s}
	if reader == nil {
		s.targets--
		resolver.lineState = nil
	}
	switch {
	case err != nil:
		resolver.initErr = fmt.Errorf("symbol: open source lines for %q: %w", target, err)
	case reader == nil:
		resolver.initErr = fmt.Errorf("symbol: no line reader for %q", target)
	}
	return resolver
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

func (r *cachedLineResolver) resolve(pc uint64) (addr2line.Result, error) {
	if r.initErr != nil {
		return addr2line.Result{}, r.initErr
	}
	if r.closed {
		return addr2line.Result{}, ErrResolverClosed
	}
	if cached, ok := r.lookup(pc); ok {
		if cached.missing {
			return addr2line.Result{}, fmt.Errorf("symbol: PC %#x: %w", pc, addr2line.ErrSourceLineNotFound)
		}
		return cached.result, nil
	}

	result, err := r.reader.Resolve(pc)
	switch {
	case errors.Is(err, addr2line.ErrClosed):
		// Lazy initialization left cleanup work on this reader. Cached hits
		// and misses must stop with the same cause as future backend queries.
		r.initErr = err
		r.dropResults(r.lineState)
		return addr2line.Result{}, err
	case errors.Is(err, addr2line.ErrSourceLineNotFound) && len(result.Frames) == 0:
		r.cache(r.lineState, pc, &cachedLine{missing: true})
	case err == nil && r.lineState.cacheable(result):
		r.cache(r.lineState, pc, &cachedLine{result: result})
	}
	return result, err
}

func (s *lineResolverState) cacheable(result addr2line.Result) bool {
	lineOnly := s.mode != LinesWithInline && result.Fallback == nil
	return lineOnly || result.FullChain || errors.Is(result.Fallback, addr2line.ErrNoInlineInfo)
}

func (r *lineCache) lookup(key any) (cachedLine, bool) {
	if r.results == nil {
		return cachedLine{}, false
	}
	value, ok := r.results.Get(key)
	if !ok {
		return cachedLine{}, false
	}
	cached := value.(cachedLine)
	cached.result.Frames = slices.Clone(cached.result.Frames)
	return cached, true
}

func (r *lineCache) cache(state *lineResolverState, key any, input *cachedLine) {
	// A stack can publish the same PC twice. LRU.Add replaces an existing
	// value without calling the eviction callback to refund its charge.
	if r.results != nil && r.results.Contains(key) {
		return
	}

	if r.results == nil {
		r.results, _ = simplelru.NewLRU(maxFileResultEntries, func(_, value any) {
			n := value.(cachedLine).bytes
			r.cachedResultBytes -= n
			state.resultBytes -= n
		})
	}
	// Charge the key, LRU/map bookkeeping, result and independently owned
	// frame slice, including string bytes. This estimate does not measure RSS.
	value := *input
	value.bytes = 208
	if pc, ok := key.(userPC); ok {
		value.bytes += 64 + uint64(len(pc.image.mountKey))
	}
	if sym := value.symbol; sym != nil {
		value.bytes += 48 + uint64(len(sym.Name)+len(sym.Module))
	}
	for _, frame := range value.result.Frames {
		value.bytes += 48 + uint64(len(frame.File)) + uint64(len(frame.Name))
	}
	// Evicting this entire cache cannot reclaim another reader's bytes.
	otherBytes := state.resultBytes - r.cachedResultBytes
	if value.bytes > maxFileResultBytes || otherBytes+value.bytes > maxTaskResultBytes {
		return
	}
	for r.cachedResultBytes+value.bytes > maxFileResultBytes ||
		state.resultBytes+value.bytes > maxTaskResultBytes {
		if _, _, ok := r.results.RemoveOldest(); !ok {
			return
		}
	}

	// Callers may edit a returned frame for display.
	value.result.Frames = slices.Clone(value.result.Frames)
	r.results.Add(key, value)
	r.cachedResultBytes += value.bytes
	state.resultBytes += value.bytes
}

// The eviction callback only accounts for bytes. Dropping the entire LRU
// releases its charge at once, independently of any reader close retry.
func (r *lineCache) dropResults(state *lineResolverState) {
	state.resultBytes -= r.cachedResultBytes
	r.cachedResultBytes = 0
	r.results = nil
}

func (r *cachedLineResolver) close() error {
	if r == nil || r.reader == nil {
		return nil
	}
	r.closed = true
	r.dropResults(r.lineState)
	if err := r.reader.Close(); err != nil {
		return err
	}
	r.reader = nil
	r.lineState.targets--
	r.lineState = nil
	return nil
}
