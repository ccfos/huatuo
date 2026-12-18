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
	reader            LineResolver
	results           *simplelru.LRU
	cachedResultBytes uint64
	lineState         *lineResolverState
	initErr           error // Includes terminal failures during lazy section initialization.
	closed            bool
}

type cachedLine struct {
	result  addr2line.Result
	missing bool
	bytes   uint64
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
	default:
		// NewLRU only fails for a nonpositive size.
		resolver.results, _ = simplelru.NewLRU(maxFileResultEntries, func(_, value any) {
			n := value.(cachedLine).bytes
			resolver.cachedResultBytes -= n
			s.resultBytes -= n
		})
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
	if value, ok := r.results.Get(pc); ok {
		cached := value.(cachedLine)
		if cached.missing {
			return addr2line.Result{}, fmt.Errorf("symbol: PC %#x: %w", pc, addr2line.ErrSourceLineNotFound)
		}
		cached.result.Frames = slices.Clone(cached.result.Frames)
		return cached.result, nil
	}

	result, err := r.reader.Resolve(pc)
	switch {
	case errors.Is(err, addr2line.ErrClosed):
		// Lazy initialization left cleanup work on this reader. Cached hits
		// and misses must stop with the same cause as future backend queries.
		r.initErr = err
		r.dropResults()
		return addr2line.Result{}, err
	case errors.Is(err, addr2line.ErrSourceLineNotFound) && len(result.Frames) == 0:
		r.cache(pc, cachedLine{missing: true})
	case err == nil:
		lineOnly := r.lineState.mode != LinesWithInline && result.Fallback == nil
		if lineOnly || result.FullChain || errors.Is(result.Fallback, addr2line.ErrNoInlineInfo) {
			r.cache(pc, cachedLine{result: result})
		}
	}
	return result, err
}

func (r *cachedLineResolver) cache(pc uint64, value cachedLine) {
	// Charge the key, LRU/map bookkeeping, result and independently owned
	// frame slice, including string bytes. This estimate does not measure RSS.
	value.bytes = 192
	for _, frame := range value.result.Frames {
		value.bytes += 48 + uint64(len(frame.File)) + uint64(len(frame.Name))
	}
	if value.bytes > maxFileResultBytes {
		return
	}
	for r.cachedResultBytes+value.bytes > maxFileResultBytes ||
		r.lineState.resultBytes+value.bytes > maxTaskResultBytes {
		if _, _, ok := r.results.RemoveOldest(); !ok {
			return
		}
	}

	// Callers may edit a returned frame for display.
	value.result.Frames = slices.Clone(value.result.Frames)
	r.results.Add(pc, value)
	r.cachedResultBytes += value.bytes
	r.lineState.resultBytes += value.bytes
}

// The eviction callback only accounts for bytes. Dropping the entire LRU
// releases its charge at once, independently of any reader close retry.
func (r *cachedLineResolver) dropResults() {
	r.lineState.resultBytes -= r.cachedResultBytes
	r.cachedResultBytes = 0
	r.results = nil
}

func (r *cachedLineResolver) close() error {
	if r == nil || r.reader == nil {
		return nil
	}
	r.closed = true
	r.dropResults()
	if err := r.reader.Close(); err != nil {
		return err
	}
	r.reader = nil
	r.lineState.targets--
	r.lineState = nil
	return nil
}
