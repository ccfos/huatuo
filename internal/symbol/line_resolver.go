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

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

const (
	maxLineReaders     = 16
	maxUserLineReaders = maxLineReaders - 2 // Reserve vmlinux and one temporary reader.
)

// All readers in a task share resource limits.
type lineResolverState struct {
	mappings    addr2line.MappingBudget
	readerSlots int
	// Set only when a reader faults, never when replaying its saved error.
	newMappingFault bool
}

type fileLineResolver struct {
	reader    addr2line.LineResolver
	lineState *lineResolverState
	initErr   error
	closed    bool
}

// All over-budget opens share this resolver because it owns no resources.
var readerLimitResolver = &fileLineResolver{initErr: errors.New("symbol: task line reader limit reached")}

// Retry a transient failure on the next stack only. Even a failed open
// must retain its reader when cleanup is still pending.
func (r *fileLineResolver) shouldRetryOpen() bool {
	if r.reader != nil || r.closed || r.initErr == nil {
		return false
	}
	if r == readerLimitResolver || errors.Is(r.initErr, addr2line.ErrMappingBudget) {
		return true
	}
	for _, cause := range []error{
		unix.EAGAIN, unix.EINTR, unix.EBUSY, unix.ETIMEDOUT, unix.EIO, unix.ESTALE,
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
	if s.readerSlots >= maxLineReaders {
		return readerLimitResolver
	}

	// Reserve before opening because a failed open can still return a reader
	// with live mappings. A negative result alone needs no backend slot.
	s.readerSlots++
	reader, err := open()
	resolver := &fileLineResolver{
		reader:    reader,
		lineState: s,
	}
	if reader == nil {
		s.readerSlots--
		resolver.lineState = nil
	}
	switch {
	case err != nil:
		if errors.Is(err, addr2line.ErrMappingFault) {
			s.newMappingFault = true
		}
		resolver.initErr = fmt.Errorf("symbol: open source lines for %q: %w", target, err)
	case reader == nil:
		resolver.initErr = fmt.Errorf("symbol: no line reader for %q", target)
	}
	return resolver
}

// Decide ownership after the first group of PCs. A failed reader may still
// own mappings, and a permanent miss should not trigger repeated opens.
func (r *UsymResolver) cacheOrCloseUserLines(entry *elfCache, lines *fileLineResolver) error {
	if lines.shouldRetryOpen() {
		return nil
	}

	if lines.initErr == nil && r.lineState.readerSlots > maxUserLineReaders {
		victim := r.userLineVictim(entry)
		if victim == entry {
			return r.closeLineResolver(entry.file, lines)
		}
		if victim != nil {
			old := victim.lineResolver
			victim.lineResolver = nil
			if err := r.closeLineResolver(victim.file, old); err != nil {
				// The failed unmap still occupies its slot until Close retries it.
				return errors.Join(err, r.closeLineResolver(entry.file, lines))
			}
		}
	}

	entry.lineResolver = lines
	return nil
}

// The ELF LRU already orders readers. Only scan it on overflow, counting
// pending unmaps against the user budget but excluding the kernel reader.
func (r *UsymResolver) userLineVictim(entry *elfCache) *elfCache {
	if r.files == nil {
		return entry
	}

	var oldest *elfCache
	var cached bool
	occupied := len(r.pendingCloseResolvers)
	for _, id := range r.files.Keys() {
		value, _ := r.files.Peek(id)
		file := value.(*elfCache)
		if file == entry {
			cached = true
			continue
		}

		lines := file.lineResolver
		if lines == nil || lines.reader == nil {
			continue
		}
		occupied++
		if oldest == nil && lines.initErr == nil {
			oldest = file
		}
	}

	if !cached {
		return entry
	}
	if occupied < maxUserLineReaders {
		return nil
	}
	if oldest == nil {
		return entry
	}
	return oldest
}

func (r *fileLineResolver) resolve(pc uint64) (addr2line.SourceLines, error) {
	if r.initErr != nil {
		return addr2line.SourceLines{}, r.initErr
	}
	if r.closed {
		return addr2line.SourceLines{}, ErrResolverClosed
	}
	result, err := r.reader.Resolve(pc)
	if errors.Is(err, addr2line.ErrMappingFault) {
		// No subsequent PC can safely use this reader. A failed close keeps
		// its slot and owner so task cleanup can retry the unmap.
		r.lineState.newMappingFault = true
		r.initErr = errors.Join(err, r.close())
		return addr2line.SourceLines{}, r.initErr
	}
	if errors.Is(err, addr2line.ErrClosed) {
		// A closed reader cannot serve subsequent PCs, even if it returned a partial result.
		r.initErr = err
		return addr2line.SourceLines{}, err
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
	r.lineState.readerSlots--
	r.lineState = nil
	return nil
}

// A missing debug file in one search path must not mask another path's
// permission, I/O or budget error. All causes must be ordinary misses.
func isSourceInfoMissing(err error) bool {
	switch cause := err.(type) { //nolint:errorlint // Inspect every branch of joined errors.
	case *userSymbolError:
		// An unreadable maps file may still leave a non-PIE symbol.
		return false
	case interface{ Unwrap() []error }:
		causes := cause.Unwrap()
		for _, e := range causes {
			if !isSourceInfoMissing(e) {
				return false
			}
		}
		return len(causes) > 0
	case interface{ Unwrap() error }:
		return isSourceInfoMissing(cause.Unwrap())
	default:
		return errors.Is(err, addr2line.ErrSourceLineNotFound) || errors.Is(err, os.ErrNotExist)
	}
}
