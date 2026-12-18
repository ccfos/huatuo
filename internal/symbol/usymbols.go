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
	processes       map[uint32]*processMappings
	mappingCount    int
	files           map[elfIdentity]*elfCache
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
	index   int
	mapping *procfs.ProcMap
	queryPC uint64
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

// Each PID verifies its first use of a backing file. The task then owns
// one descriptor and one ELF view for all processes mapping that image.
func (r *UsymResolver) mappedELF(p *processMappings, key cacheKey, m *procfs.ProcMap) (*elfCache, error) {
	if entry := p.files[key]; entry != nil {
		return entry, nil
	}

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
			return nil, errors.Join(err, mapErr)
		}
	}

	id := elfIdentity{
		cacheKey: key,
		ctime:    stat.Ctim,
		size:     stat.Size,
	}
	if entry := r.files[id]; entry != nil {
		if err := file.Close(); err != nil {
			return nil, err
		}
		p.files[id.cacheKey] = entry
		return entry, nil
	}

	entry, err := r.prepareELF(file, id.size)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if len(r.files) < maxOpenUserELFs {
		r.files[id] = entry
		p.files[id.cacheKey] = entry
	}

	return entry, nil
}

func (r *UsymResolver) resolveMappedFile(p *processMappings, key cacheKey, group []mappedFrame, pcs []uint64, frames []ResolvedFrame) {
	m := group[0].mapping
	missReason, loadReason, displayPath := "lib-no-sym", "lib-load-fail", m.Pathname
	if m.Pathname == p.exePath {
		missReason, loadReason, displayPath = "elf-no-sym", "elf-load-fail", ""
	}

	entry, err := r.mappedELF(p, key, m)
	if err != nil {
		for _, q := range group {
			setUserFailure(&frames[q.index], loadReason, displayPath, err)
		}
		return
	}

	r.resolveELFGroup(entry, m.Pathname, missReason, displayPath, group, pcs, frames)
	if p.files[key] != nil {
		return
	}

	// Above the descriptor limit, only this stack uses the image.
	if err := r.releaseELF(entry); err != nil {
		for _, q := range group {
			f := &frames[q.index]
			f.LineErr = errors.Join(f.LineErr, err)
		}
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
				group = append(group, mappedFrame{index: i})
				break
			}
		}
	}
	if len(group) != 0 {
		r.resolveELFGroup(entry, exePath, "elf-no-sym", "", group, pcs, frames)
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

func (r *UsymResolver) resolveELFGroup(entry *elfCache, path, missReason, displayPath string, group []mappedFrame, pcs []uint64, frames []ResolvedFrame) {
	var misses []uint64
	seen := make(map[uint64]bool)
	linesWanted := false
	for i := range group {
		q := &group[i]
		f := &frames[q.index]
		pc := pcs[q.index]
		if q.mapping != nil {
			var err error
			pc, err = entry.linkPC(q.mapping, pc)
			if err != nil {
				setUserFailure(f, missReason, displayPath, err)
				continue
			}
		}
		q.queryPC = pc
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
	page := uint64(os.Getpagesize())
	if m.Offset < 0 || uint64(m.StartAddr)%page != 0 || uint64(m.Offset)%page != 0 {
		return 0, fmt.Errorf("invalid map offset or alignment for %#x", runtimePC)
	}
	delta := runtimePC - uint64(m.StartAddr)
	if delta > math.MaxUint64-uint64(m.Offset) {
		return 0, fmt.Errorf("map file offset overflows for %#x", runtimePC)
	}
	offset := uint64(m.Offset) + delta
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
