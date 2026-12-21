// Copyright 2025-2026 The HuaTuo Authors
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
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/internal/symbol/addr2line/dwarf"
)

// Limit retained snapshots and descriptors without evicting an earlier
// process from the task. Larger workloads can still resolve uncached stacks.
const (
	maxCachedProcesses = 256
	maxCachedMappings  = 32 << 10
	// Reserve one reader for vmlinux and one for uncached ELF groups.
	maxOpenUserELFs = maxLineTargets - 2
)

type cacheKey struct {
	device   uint64
	inode    uint64
	mountKey string //nolint:unused // Distinguishes XFS mounts in map key comparisons.
}

// Different PIDs may share an ELF only after each has opened the mapped file.
type elfIdentity struct {
	cacheKey
	ctime syscall.Timespec //nolint:unused // Part of the map key for the opened file version.
	size  int64
}

type processMappings struct {
	dir      string
	exePath  string
	mappings sections
	keys     map[*procfs.ProcMap]cacheKey
	files    map[cacheKey]*elfCache
}

type elfCache struct {
	file           *os.File
	image          *elf.File
	loads          []elf.ProgHeader
	state          *elfSymbolParseState
	symbolsByELFPC map[uint64]*symbol
	lines          *cachedLineResolver
}

// UsymResolver assumes that PIDs, mappings and their files remain stable
// for one task. Calls are serial. Close releases all task-owned resources.
type UsymResolver struct {
	processes    map[uint32]*processMappings
	mappingCount int
	files        map[elfIdentity]*elfCache
	// All temporary files share one result LRU within the task's byte budget.
	temporaryCache  lineCache
	pendingLines    []*cachedLineResolver
	elfSymbolLimits ELFSymbolLimits
	lineState       *lineResolverState
	closed          bool
}

type userSymbolError struct {
	reason, path string
	cause        error
}

func (e *userSymbolError) Error() string {
	label := failFrame(e.reason, e.path)
	if e.cause != nil {
		return label + ": " + e.cause.Error()
	}
	return label
}

func (e *userSymbolError) Unwrap() error { return e.cause }

type mappedFrame struct {
	index      int
	mapping    *procfs.ProcMap
	fileOffset uint64
	queryPC    uint64
}

// File offsets are shared across mappings even when ASLR changes the runtime PC.
type userPC struct {
	image      elfIdentity
	fileOffset uint64 //nolint:unused // Part of the cache key for the mapped PC.
}

// A successful snapshot lasts until Close. Never cache a failed read:
// the process may not have finished setting up its executable mappings.
func (r *UsymResolver) processMappings(pid uint32) (*processMappings, error) {
	if p := r.processes[pid]; p != nil {
		return p, nil
	}

	pidDir := procfs.Path(strconv.FormatUint(uint64(pid), 10))
	// The link is a hint. openMappedFile verifies the file against maps.
	exe, _ := os.Readlink(filepath.Join(pidDir, "exe"))
	mappings, err := parseMaps(pid)
	p := &processMappings{
		dir:      pidDir,
		exePath:  exe,
		mappings: mappings,
	}
	if err != nil {
		return p, err
	}
	if len(mappings) == 0 {
		return p, fmt.Errorf("PID %d has no mappings", pid)
	}

	p.keys = make(map[*procfs.ProcMap]cacheKey)
	p.files = make(map[cacheKey]*elfCache)
	if len(r.processes) < maxCachedProcesses && len(mappings) <= maxCachedMappings-r.mappingCount {
		r.processes[pid] = p
		r.mappingCount += len(mappings)
	}

	return p, nil
}

// Symbolize uses the first successful mapping snapshot for each cached PID.
func (r *UsymResolver) Symbolize(pid uint32, pcs []uint64) ([]ResolvedFrame, error) {
	if r.closed {
		return nil, ErrResolverClosed
	}
	if pid == 0 {
		return nil, errors.New("symbol: a user stack requires a nonzero PID")
	}
	pcs, err := stackPrefix(pcs)
	if err != nil || len(pcs) == 0 {
		return nil, err
	}
	// Kernel-only tasks do not need any user caches.
	if r.processes == nil {
		r.processes = make(map[uint32]*processMappings)
		r.files = make(map[elfIdentity]*elfCache)
	}

	frames := make([]ResolvedFrame, len(pcs))
	p, err := r.processMappings(pid)
	if r.lineState.canReport() {
		defer func() {
			for i, pc := range pcs {
				r.lineState.report(pid, p.exePath, pc, &frames[i], p.mappings)
			}
		}()
	}
	if err != nil {
		reason := "procmap-fail"
		if p.exePath == "" {
			reason = "elf-load-fail"
		}
		for i := range frames {
			if p.exePath == "" {
				frames[i].LineErr = ErrSampleIdentityUnavailable
			}
			setUserFailure(&frames[i], reason, "", err)
		}
		if p.exePath != "" {
			r.resolveUnmappedExecutable(p.dir, p.exePath, pcs, frames)
		}

		return frames, nil
	}

	groups := make(map[cacheKey][]mappedFrame)
	var fileOrder []cacheKey
	for i, pc := range pcs {
		m := p.mappings.find(pc)
		if m == nil {
			setUserFailure(&frames[i], "proc-unmapped", "", fmt.Errorf("PID %d PC %#x has no file mapping", pid, pc))
			continue
		}
		if !isLibPath(m.Pathname) || m.Perms == nil || !m.Perms.Execute || m.Inode == 0 {
			setUserFailure(&frames[i], "non-lib", m.Pathname, errors.New("missing executable file mapping"))
			continue
		}
		key, ok := p.keys[m]
		if !ok {
			mount, err := mountKeyForPID(pid, m.Pathname)
			if err != nil {
				setUserFailure(&frames[i], "elf-load-fail", m.Pathname, err)
				continue
			}
			key = cacheKey{
				device:   m.Dev,
				inode:    m.Inode,
				mountKey: mount,
			}
			p.keys[m] = key
		}
		group := groups[key]
		if len(group) == 0 {
			fileOrder = append(fileOrder, key)
		}
		groups[key] = append(group, mappedFrame{
			index:   i,
			mapping: m,
		})
	}
	// Admit files in their first appearance in the stack.
	for _, key := range fileOrder {
		r.resolveMappedFile(p, key, groups[key], pcs, frames)
	}

	return frames, nil
}

func setUserFailure(f *ResolvedFrame, reason, path string, cause error) {
	f.SymbolErr = &userSymbolError{
		reason: reason,
		path:   path,
		cause:  cause,
	}
	if f.LineErr == nil {
		f.LineErr = f.SymbolErr
	}
}

func (p *processMappings) openELF(key cacheKey, m *procfs.ProcMap) (*os.File, elfIdentity, error) {
	path := filepath.Join(p.dir, "root", m.Pathname)
	if m.Pathname == p.exePath {
		path = filepath.Join(p.dir, "exe")
	}
	file, stat, err := openMappedFile(path, key)
	if err != nil {
		// map_files also identifies deleted files and paths containing spaces.
		mapPath := filepath.Join(p.dir, "map_files", fmt.Sprintf("%x-%x", m.StartAddr, m.EndAddr))
		var mapErr error
		file, stat, mapErr = openMappedFile(mapPath, key)
		if mapErr != nil {
			return nil, elfIdentity{}, errors.Join(err, mapErr)
		}
	}

	return file, elfIdentity{
		cacheKey: key,
		ctime:    stat.Ctim,
		size:     stat.Size,
	}, nil
}

func (r *UsymResolver) resolveMappedFile(p *processMappings, key cacheKey, group []mappedFrame, pcs []uint64, frames []ResolvedFrame) {
	m := group[0].mapping
	missReason, loadReason, displayPath := "lib-no-sym", "lib-load-fail", m.Pathname
	if m.Pathname == p.exePath {
		missReason, loadReason, displayPath = "elf-no-sym", "elf-load-fail", ""
	}

	// Each PID must verify the backing file before sharing another PID's results.
	entry := p.files[key]
	work := group
	var temporaryID *elfIdentity
	if entry == nil {
		fail := func(queries []mappedFrame, err error) {
			for _, q := range queries {
				setUserFailure(&frames[q.index], loadReason, displayPath, err)
			}
		}

		file, id, err := p.openELF(key, m)
		if err != nil {
			fail(group, err)
			return
		}

		entry = r.files[id]
		if entry == nil && len(r.files) >= maxOpenUserELFs {
			temporaryID = &id
			work = r.uncachedFrames(id, group, pcs, frames, missReason, displayPath)
			if len(work) == 0 {
				joinELFCloseError(group, frames, file.Close())
				return
			}
		}

		if entry == nil {
			entry, err = r.prepareELF(file, id.size)
			if err != nil {
				fail(work, err)
				joinELFCloseError(group, frames, file.Close())
				return
			}
		} else if err := file.Close(); err != nil {
			fail(group, err)
			return
		}

		if temporaryID == nil {
			r.files[id] = entry
			p.files[key] = entry
		}
	}

	for i := range work {
		q := &work[i]
		pc := pcs[q.index]
		var err error
		if temporaryID != nil {
			q.queryPC, err = entry.linkAddress(q.fileOffset, pc)
		} else {
			q.queryPC, err = entry.linkPC(q.mapping, pc)
		}
		if err != nil {
			setUserFailure(&frames[q.index], missReason, displayPath, err)
		}
	}

	r.resolveELFGroup(entry, m.Pathname, missReason, displayPath, work, frames)
	if temporaryID != nil {
		r.releaseTemporaryELF(entry, *temporaryID, group, work, frames)
	}
}

func joinELFCloseError(group []mappedFrame, frames []ResolvedFrame, err error) {
	if err == nil {
		return
	}
	for _, q := range group {
		f := &frames[q.index]
		f.LineErr = errors.Join(f.LineErr, err)
	}
}

// Keep misses in stack order at the front, preserving every index for close errors.
func (r *UsymResolver) uncachedFrames(id elfIdentity, group []mappedFrame, pcs []uint64, frames []ResolvedFrame, missReason, displayPath string) []mappedFrame {
	n := 0
	for i, q := range group {
		f := &frames[q.index]
		offset, err := mappingFileOffset(q.mapping, pcs[q.index])
		if err != nil {
			setUserFailure(f, missReason, displayPath, err)
			continue
		}

		cached, ok := r.temporaryCache.lookup(userPC{
			image:      id,
			fileOffset: offset,
		})
		if !ok {
			q.fileOffset = offset
			group[i], group[n] = group[n], q
			n++
			continue
		}

		f.Symbol, f.Offset, f.LineInfo = cached.symbol, cached.symbolOffset, cached.result
		if f.Symbol == nil {
			f.SymbolErr = &userSymbolError{
				reason: missReason,
				path:   displayPath,
			}
		}
	}

	return group[:n]
}

func (r *UsymResolver) releaseTemporaryELF(entry *elfCache, id elfIdentity, group, misses []mappedFrame, frames []ResolvedFrame) {
	if err := r.releaseELF(entry); err != nil {
		joinELFCloseError(group, frames, err)
		return
	}
	// A terminal reader error invalidates even its earlier hits on this stack.
	if entry.lines != nil && entry.lines.initErr != nil {
		return
	}

	for _, q := range misses {
		f := &frames[q.index]
		if f.LineErr != nil || !r.lineState.cacheable(f.LineInfo) {
			continue
		}
		// A stripped Go executable can provide a name and line without an ELF symbol.
		if f.SymbolErr != nil {
			var miss *userSymbolError
			if !errors.As(f.SymbolErr, &miss) || miss.cause != nil {
				continue
			}
		}

		key := userPC{
			image:      id,
			fileOffset: q.fileOffset,
		}
		r.temporaryCache.cache(r.lineState, key, &cachedLine{
			result:       f.LineInfo,
			symbol:       f.Symbol,
			symbolOffset: f.Offset,
		})
	}
}

// If maps is unavailable, an ordinary non-PIE executable still has fixed
// link-time addresses. Preserve its original symbols, keeping the maps
// failure on the line result because the executable mapping was not verified.
func (r *UsymResolver) resolveUnmappedExecutable(pidDir, exePath string, pcs []uint64, frames []ResolvedFrame) {
	path := filepath.Join(pidDir, "exe")
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	entry, err := r.prepareELF(file, info.Size())
	if err != nil || entry.image.Type != elf.ET_EXEC {
		return
	}

	var group []mappedFrame
	for i, pc := range pcs {
		for _, load := range entry.loads {
			if pc >= load.Vaddr && pc-load.Vaddr < load.Filesz {
				frames[i].SymbolErr = nil
				group = append(group, mappedFrame{
					index:   i,
					queryPC: pc,
				})
				break
			}
		}
	}
	if len(group) != 0 {
		r.resolveELFGroup(entry, exePath, "elf-no-sym", "", group, frames)
	}
}

func (r *UsymResolver) prepareELF(file *os.File, size int64) (*elfCache, error) {
	image, err := elf.NewFile(file)
	if err != nil {
		return nil, err
	}
	if image.Type != elf.ET_EXEC && image.Type != elf.ET_DYN {
		return nil, fmt.Errorf("unsupported ELF type %s", image.Type)
	}
	entry := &elfCache{
		file:           file,
		image:          image,
		state:          newELFSymbolParseState(r.elfSymbolLimits),
		symbolsByELFPC: make(map[uint64]*symbol),
	}
	for _, p := range image.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && p.Off <= uint64(size) && p.Filesz <= uint64(size)-p.Off && p.Filesz <= p.Memsz {
			entry.loads = append(entry.loads, p.ProgHeader)
		}
	}
	return entry, nil
}

func (r *UsymResolver) resolveELFGroup(entry *elfCache, path, missReason, displayPath string, group []mappedFrame, frames []ResolvedFrame) {
	var misses []uint64
	seen := make(map[uint64]bool)
	linesWanted := false
	for _, q := range group {
		f := &frames[q.index]
		if f.SymbolErr != nil {
			continue
		}

		pc := q.queryPC
		linesWanted = linesWanted || f.LineErr == nil
		f.Symbol = entry.symbolsByELFPC[pc]
		if f.Symbol == nil && !seen[pc] {
			misses = append(misses, pc)
			seen[pc] = true
		}
	}
	lines := entry.lines
	if linesWanted && lines == nil {
		lines = r.lineState.open(path, func() (LineResolver, error) {
			return r.openUserLines(entry.file, entry.image)
		})
		if !lines.retryOpen() {
			entry.lines = lines
		}
	}

	var err error
	var matches map[uint64]*symbol
	if len(misses) > 0 {
		matches, err = elfSymbolsForPCsWithState(entry.image, misses, entry.state)
	}

	for _, q := range group {
		f := &frames[q.index]
		if f.SymbolErr != nil {
			continue
		}

		pc := q.queryPC
		if f.Symbol == nil {
			f.Symbol = matches[pc]
			cause := elfErrorForPC(err, pc)
			switch {
			case f.Symbol == nil:
				f.SymbolErr = &userSymbolError{
					reason: missReason,
					path:   displayPath,
					cause:  cause,
				}
			case cause != nil:
				// Keep the dynamic name, but retry the failed symbol table on the next stack.
				f.SymbolErr = fmt.Errorf("resolve symbol in %q at PC %#x: %w", path, pc, cause)
			case uint64(len(entry.symbolsByELFPC)) < r.elfSymbolLimits.MaxSymbolAndCacheCount:
				entry.symbolsByELFPC[pc] = f.Symbol
			}
		}
		if f.Symbol != nil {
			f.Offset = pc - f.Symbol.Addr
		}
		if f.LineErr == nil {
			f.LineInfo, f.LineErr = lines.resolve(pc)
			if f.LineErr != nil {
				f.LineErr = fmt.Errorf("source line %q PC %#x: %w", path, pc, f.LineErr)
			}
		}
	}
}

func openMappedFile(path string, key cacheKey) (*os.File, *syscall.Stat_t, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && info.Mode().IsRegular() && st.Dev == key.device && st.Ino == key.inode {
			return f, st, nil
		}
		err = fmt.Errorf("%q does not match mapped device %#x inode %d", path, key.device, key.inode)
	}
	f.Close()
	return nil, nil, err
}

func (e *elfCache) linkPC(m *procfs.ProcMap, runtimePC uint64) (uint64, error) {
	offset, err := mappingFileOffset(m, runtimePC)
	if err != nil {
		return 0, err
	}
	return e.linkAddress(offset, runtimePC)
}

func mappingFileOffset(m *procfs.ProcMap, runtimePC uint64) (uint64, error) {
	page := uint64(os.Getpagesize())
	if m.Offset < 0 || uint64(m.StartAddr)%page != 0 || uint64(m.Offset)%page != 0 {
		return 0, fmt.Errorf("invalid map offset or alignment for %#x", runtimePC)
	}
	delta := runtimePC - uint64(m.StartAddr)
	if delta > math.MaxUint64-uint64(m.Offset) {
		return 0, fmt.Errorf("map file offset overflows for %#x", runtimePC)
	}
	return uint64(m.Offset) + delta, nil
}

func (e *elfCache) linkAddress(offset, runtimePC uint64) (uint64, error) {
	page := uint64(os.Getpagesize())
	var pc uint64
	found := false
	for _, p := range e.loads {
		if p.Off%page != p.Vaddr%page || offset < p.Off || offset-p.Off >= p.Filesz {
			continue
		}
		within := offset - p.Off
		if within > math.MaxUint64-p.Vaddr {
			return 0, fmt.Errorf("ELF address overflows for %#x", runtimePC)
		}
		candidate := p.Vaddr + within
		if found && pc != candidate {
			return 0, fmt.Errorf("ambiguous executable PT_LOAD for %#x", runtimePC)
		}
		pc, found = candidate, true
	}
	if !found {
		return 0, fmt.Errorf("no executable PT_LOAD covers file offset %#x", offset)
	}
	return pc, nil
}

func isGoELF(file *elf.File) bool {
	// External linking may merge pclntab into another section. ReadGoTable
	// can still locate it using Go's runtime symbol bounds in that file.
	for _, section := range file.Sections {
		switch section.Name {
		case ".gopclntab", ".data.rel.ro.gopclntab", ".go.buildinfo", ".note.go.buildid":
			return true
		}
	}
	return false
}

func openGoLineResolver(file *elf.File) (LineResolver, error) {
	table, err := readGoTable(context.Background(), file, true)
	if err != nil {
		return nil, fmt.Errorf("read Go pclntab: %w", err)
	}
	if len(table.Funcs) == 0 {
		return nil, errors.New("Go pclntab contains no usable functions")
	}
	return addr2line.NewGoLineResolver(table), nil
}

func (r *UsymResolver) openUserLines(file *os.File, image *elf.File) (LineResolver, error) {
	if isGoELF(image) {
		return openGoLineResolver(image)
	}
	debugFile, err := selectUserDebugFile(file, image)
	if err != nil {
		return nil, err
	}
	if debugFile != file {
		defer debugFile.Close()
	}
	reader, err := dwarf.Open(debugFile, &r.lineState.mappings, r.lineState.mode == LinesWithInline)
	if reader == nil {
		return nil, err
	}
	return reader, err
}

func mountKeyForPID(pid uint32, hostPath string) (string, error) {
	if err := initXfsMounts(); err != nil || len(mounts) < 2 {
		return "", err
	}
	inContainer, err := process.IsInContainer(int(pid))
	if err != nil {
		return "", err
	}
	if inContainer {
		hostPath, err = lowerDirFromMountInfo(pid)
		if err != nil {
			return "", err
		}
	}
	return matchXfsMount(hostPath, mounts), nil
}

// A failed unmap retains the reader for retry. A closed file descriptor
// must never be closed again, even if Close reported an error.
func (r *UsymResolver) releaseELF(entry *elfCache) error {
	err := entry.lines.close()
	if err != nil {
		r.pendingLines = append(r.pendingLines, entry.lines)
		err = fmt.Errorf("close source lines for %q: %w", entry.file.Name(), err)
	}

	return errors.Join(err, entry.file.Close())
}

// Close releases this task's descriptors and retries failed unmaps.
func (r *UsymResolver) Close() error {
	r.closed = true
	r.processes = nil
	if r.temporaryCache.results != nil {
		r.temporaryCache.dropResults(r.lineState)
	}
	var result error
	pending := r.pendingLines
	r.pendingLines = nil
	for _, lines := range pending {
		if err := lines.close(); err != nil {
			r.pendingLines = append(r.pendingLines, lines)
			result = errors.Join(result, err)
		}
	}

	for _, entry := range r.files {
		if err := r.releaseELF(entry); err != nil {
			result = errors.Join(result, err)
		}
	}
	r.files = nil

	return result
}
