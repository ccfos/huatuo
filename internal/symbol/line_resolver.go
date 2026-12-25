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

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/internal/symbol/addr2line/dwarf"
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

const (
	maxLineTargets     = 16
	maxLineDiagnostics = 4 * maxLineTargets
)

// All readers in a task share the same lookup mode and resource limits.
type lineResolverState struct {
	mode        LineMode
	mappings    dwarf.MappingBudget
	targets     int
	diagnostics map[lineDiagnosticKey]struct{}
}

type fileLineResolver struct {
	reader    addr2line.LineResolver
	lineState *lineResolverState
	initErr   error // Includes terminal failures during lazy section initialization.
	closed    bool
}

// All over-budget opens share this resolver because it owns no resources.
var targetLimitResolver = &fileLineResolver{initErr: errors.New("symbol: task line target limit reached")}

// Retry a transient failure on the next stack only. Even a failed open
// must retain its reader when cleanup is still pending.
func (r *fileLineResolver) shouldRetryOpen() bool {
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
func (s *lineResolverState) open(target string, open func() (addr2line.LineResolver, error)) *fileLineResolver {
	if s.targets >= maxLineTargets {
		return targetLimitResolver
	}

	// Reserve before opening because a failed open can still return a reader
	// with live mappings. A negative result alone needs no backend slot.
	s.targets++
	reader, err := open()
	resolver := &fileLineResolver{reader: reader, lineState: s}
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

func (r *fileLineResolver) resolve(pc uint64) (addr2line.SourceLineResult, error) {
	if r.initErr != nil {
		return addr2line.SourceLineResult{}, r.initErr
	}
	if r.closed {
		return addr2line.SourceLineResult{}, ErrResolverClosed
	}
	result, err := r.reader.Resolve(pc)
	if errors.Is(err, addr2line.ErrClosed) {
		// Lazy initialization failed with cleanup still pending.
		r.initErr = err
		return addr2line.SourceLineResult{}, err
	}
	return result, err
}

func (r *fileLineResolver) close() error {
	if r == nil || r.reader == nil {
		return nil
	}
	r.closed = true
	if err := r.reader.Close(); err != nil {
		return err
	}
	r.reader = nil
	r.lineState.targets--
	r.lineState = nil
	return nil
}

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

func (s *lineResolverState) report(pid uint32, target string, pc uint64, f *ResolvedFrame) {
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

	if pid != 0 && target == "" {
		target = "user mappings"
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
