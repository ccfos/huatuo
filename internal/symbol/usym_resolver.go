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
	"bufio"
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/hashicorp/golang-lru/simplelru"
	promprocfs "github.com/prometheus/procfs"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

// Limit retained snapshots and descriptors without evicting an earlier
// process from the task. Larger workloads can still resolve uncached stacks.
const (
	maxCachedProcesses = 256
	maxCachedMappings  = 32 << 10
	maxOpenUserELFs    = 64
)

// Use the device from maps so containers sharing a backing file can reuse one ELF.
type elfIdentity struct {
	device uint64           //nolint:unused // Compared as part of the ELF cache key.
	inode  uint64           //nolint:unused // Compared as part of the ELF cache key.
	ctime  syscall.Timespec //nolint:unused // Compared as part of the ELF cache key.
	size   int64
}

type processIdentity struct {
	startTime    uint64
	hasStartTime bool // A start tick of zero is valid.
	exe          os.FileInfo
}

func (id *processIdentity) conflicts(other *processIdentity) bool {
	return (id.hasStartTime && other.hasStartTime && id.startTime != other.startTime) ||
		(id.exe != nil && other.exe != nil && !os.SameFile(id.exe, other.exe))
}

type processMappings struct {
	dir      string
	exePath  string
	identity *processIdentity
	mappings memoryMappings
	// An evicted ELF must not stay reachable through a process snapshot.
	files map[*procfs.ProcMap]elfIdentity
}

type elfCache struct {
	file         *os.File
	image        *elf.File
	loadSegments []elf.ProgHeader
	state        *elfSymbolParseState
	lineResolver *fileLineResolver
	pcCache      pcCache
}

// UsymResolver retains known mappings for one task and can discover newly
// loaded files in gaps. Calls are serial. Close releases all task-owned resources.
type UsymResolver struct {
	processes    map[uint32]*processMappings
	mappingCount int
	firstGroup   [unix.PERF_MAX_STACK_DEPTH]mappedPC
	pcBudget     pcCacheBudget

	files                 *simplelru.LRU // elfIdentity → *elfCache
	fileCloseErr          error
	pendingCloseResolvers []*fileLineResolver
	addrToNameLimits      elfAddrToNameLimits
	lineState             *lineResolverState
}

// Keep the address with the lookup failure so successful frames pay no
// extra storage for a path and an ELF PC.
type userSymbolError struct {
	reason, path string
	cause        error
	elfPC        uint64
	hasELFPC     bool // The lookup PC was verified, even if its ELF address is zero.
	useRuntimePC bool // The return address could not be translated for display.
}

func (e *userSymbolError) Error() string {
	label := "unknown"
	if e.reason != "" || e.path != "" {
		label += " " + e.reason + e.path
	}
	if e.cause != nil {
		return label + ": " + e.cause.Error()
	}
	return label
}

func (e *userSymbolError) Unwrap() error { return e.cause }

// A partial symbol hit may carry a different error alongside a usable name.
func (f *ResolvedFrame) userSymbolFailure() *userSymbolError {
	//nolint:errorlint // Only a direct lookup failure identifies this frame's mapping.
	failure, _ := f.SymbolErr.(*userSymbolError)
	return failure
}

type mappedPC struct {
	index   int
	mapping *procfs.ProcMap
	elfPC   uint64
}

// Only a verified mapping makes the ELF PC safe to display. A non-PIE
// lookup without maps can still provide a name.
func (pc mappedPC) symbolLookupError(reason string, cause error) *userSymbolError {
	failure := &userSymbolError{
		reason: reason,
		cause:  cause,
	}
	if pc.mapping != nil {
		failure.path = pc.mapping.Pathname
		failure.elfPC = pc.elfPC
		failure.hasELFPC = true
	}

	return failure
}

// Either field can expose a change even when the other read fails.
func (p *processMappings) readIdentity(proc procfs.Proc, procErr error) (*processIdentity, error) {
	id := &processIdentity{}
	if procErr == nil {
		stat, err := proc.Stat()
		id.startTime, id.hasStartTime = stat.Starttime, err == nil
		procErr = err
	}
	exe, exeErr := os.Stat(filepath.Join(p.dir, "exe"))
	id.exe = exe
	return id, errors.Join(procErr, exeErr)
}

// A first snapshot is usable on its own even if stat or exe is inaccessible.
// Combining snapshots requires the same process and executable across both reads.
func (p *processMappings) readMaps(pid uint32) (memoryMappings, error) {
	proc, procErr := procfs.NewProc(int(pid))
	before, beforeErr := p.readIdentity(proc, procErr)
	if p.identity != nil {
		if p.identity.conflicts(before) {
			err := fmt.Errorf("PID %d or executable changed since the first maps read: %w", pid, ErrSampleIdentityUnavailable)
			return nil, errors.Join(err, beforeErr)
		}
		if beforeErr != nil {
			return nil, beforeErr
		}
	}
	mappings, mapsErr := parseMaps(pid)
	if mapsErr == nil && len(mappings) == 0 {
		mapsErr = fmt.Errorf("PID %d has no mappings", pid)
	}
	after, afterErr := p.readIdentity(proc, procErr)
	if before.conflicts(after) {
		err := fmt.Errorf("PID %d or executable changed while reading maps: %w", pid, ErrSampleIdentityUnavailable)
		return nil, errors.Join(err, beforeErr, mapsErr, afterErr)
	}
	if p.identity != nil && afterErr != nil {
		return nil, errors.Join(mapsErr, afterErr)
	}
	if p.identity == nil && beforeErr == nil && afterErr == nil && mapsErr == nil {
		p.identity = before
	}
	return mappings, mapsErr
}

// Never cache a failed read: the process may still be setting up its mappings.
func (r *UsymResolver) loadProcessMappings(pid uint32) (*processMappings, error) {
	pidDir := procfs.Path(strconv.FormatUint(uint64(pid), 10))
	// The link is a hint. openMappedFile verifies the file against maps.
	exe, _ := os.Readlink(filepath.Join(pidDir, "exe"))
	p := &processMappings{
		dir:     pidDir,
		exePath: exe,
	}
	mappings, err := p.readMaps(pid)
	if err != nil {
		return p, err
	}

	p.mappings = mappings
	p.files = make(map[*procfs.ProcMap]elfIdentity)
	if len(r.processes) < maxCachedProcesses && len(mappings) <= maxCachedMappings-r.mappingCount {
		r.processes[pid] = p
		r.mappingCount += len(mappings)
	}

	return p, nil
}

// Only add executable ranges needed by this stack. The entire range must
// fit between old mappings, including anonymous ones. Keep the old pointers
// because they identify verified files in p.files.
func (r *UsymResolver) addMissingMappings(pid uint32, p *processMappings, pcs []uint64) error {
	current, err := p.readMaps(pid)
	if err != nil {
		return err
	}
	for _, pc := range pcs {
		if r.mappingCount >= maxCachedMappings {
			break
		}
		m := current.find(pc)
		if !isExecutableFile(m) {
			continue
		}
		i := sort.Search(len(p.mappings), func(i int) bool { return p.mappings[i].EndAddr > m.StartAddr })
		if i < len(p.mappings) && p.mappings[i].StartAddr < m.EndAddr {
			continue
		}
		p.mappings = slices.Insert(p.mappings, i, m)
		r.mappingCount++
	}
	return nil
}

func (r *UsymResolver) symbolize(pid uint32, lookupPCs, sampledPCs []uint64) ([]ResolvedFrame, error) {
	// Kernel-only tasks do not need any user caches.
	if r.processes == nil {
		files, err := simplelru.NewLRU(maxOpenUserELFs, r.evictELF)
		if err != nil {
			return nil, fmt.Errorf("create user ELF cache: %w", err)
		}
		r.files = files
		r.processes = make(map[uint32]*processMappings)
	}

	frames := make([]ResolvedFrame, len(lookupPCs))
	p := r.processes[pid]
	canDiscover := p != nil && p.identity != nil && r.mappingCount < maxCachedMappings
	var err error
	if p == nil {
		p, err = r.loadProcessMappings(pid)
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
			setFrameResolutionError(&frames[i], reason, "", err)
		}
		// A known exec race makes even fixed link addresses ambiguous.
		if p.exePath != "" && !errors.Is(err, ErrSampleIdentityUnavailable) {
			r.resolveUnmappedExecutable(p.dir, p.exePath, lookupPCs, frames)
		}

		return frames, nil
	}

	// A failed identity check can abandon a partially grouped stack.
	defer clear(r.firstGroup[:len(lookupPCs)])
	// Verify each mapping before sharing an ELF, even when two paths have the same device and inode.
	groups := make(map[*procfs.ProcMap][]mappedPC)
	var order [4]*procfs.ProcMap
	mappingOrder := order[:0]
	var discoveryErr error
	for i, pc := range lookupPCs {
		m := p.mappings.find(pc)
		if m == nil && canDiscover {
			canDiscover = false
			discoveryErr = r.addMissingMappings(pid, p, lookupPCs[i:])
			if errors.Is(discoveryErr, ErrSampleIdentityUnavailable) {
				// No frame in this stack can safely use the old process's mappings.
				failure := &userSymbolError{
					reason: "procmap-fail",
					cause:  discoveryErr,
				}
				for j := range frames {
					frames[j] = ResolvedFrame{
						SymbolErr: failure,
						LineErr:   failure,
					}
				}
				return frames, nil
			}
			m = p.mappings.find(pc)
		}
		if m == nil && discoveryErr != nil {
			setFrameResolutionError(&frames[i], "proc-unmapped", "", fmt.Errorf("PID %d PC %#x rereading maps: %w", pid, pc, discoveryErr))
			continue
		}
		if m == nil || m.Pathname == "" {
			setFrameResolutionError(&frames[i], "proc-unmapped", "", fmt.Errorf("PID %d PC %#x has no file mapping", pid, pc))
			continue
		}
		if !isExecutableFile(m) {
			setFrameResolutionError(&frames[i], "non-lib", m.Pathname, errors.New("missing executable file mapping"))
			continue
		}
		group := groups[m]
		if len(group) == 0 {
			if len(mappingOrder) == 0 {
				group = r.firstGroup[:0]
			}
			mappingOrder = append(mappingOrder, m)
		}
		groups[m] = append(group, mappedPC{
			index:   i,
			mapping: m,
		})
	}
	// Admit files in their first appearance in the stack.
	for _, m := range mappingOrder {
		r.resolveMappedFile(p, groups[m], lookupPCs, sampledPCs, frames)
	}
	return frames, nil
}

// Mapping or ELF setup failed before either lookup could run. Preserve
// a more specific source error if the caller already supplied one.
func setFrameResolutionError(f *ResolvedFrame, reason, path string, cause error) {
	f.SymbolErr = &userSymbolError{
		reason: reason,
		path:   path,
		cause:  cause,
	}
	if f.LineErr == nil {
		f.LineErr = f.SymbolErr
	}
}

func (p *processMappings) openELF(m *procfs.ProcMap) (*os.File, elfIdentity, error) {
	path := filepath.Join(p.dir, "root", m.Pathname)
	if m.Pathname == p.exePath {
		path = filepath.Join(p.dir, "exe")
	}
	file, stat, err := openMappedFile(path, m, false)
	if err != nil {
		// map_files also identifies deleted files and paths containing spaces.
		mapPath := filepath.Join(p.dir, "map_files", fmt.Sprintf("%x-%x", m.StartAddr, m.EndAddr))
		var mapErr error
		file, stat, mapErr = openMappedFile(mapPath, m, true)
		if mapErr != nil {
			return nil, elfIdentity{}, errors.Join(err, mapErr)
		}
	}

	return file, elfIdentity{
		device: m.Dev,
		inode:  stat.Ino,
		ctime:  stat.Ctim,
		size:   stat.Size,
	}, nil
}

// A mapping keeps only its verified identity. The task LRU owns the file.
// A cleanup failure after a load error belongs to LineErr alone.
func (r *UsymResolver) mappedELF(p *processMappings, m *procfs.ProcMap) (entry *elfCache, loadErr, closeErr error) {
	previous, verified := p.files[m]
	if verified {
		if cached, ok := r.files.Get(previous); ok {
			return cached.(*elfCache), nil, nil
		}
	}

	file, id, err := p.openELF(m)
	if err != nil {
		return nil, err, nil
	}
	// Another mapping may have cached this identity. Skip a known miss after eviction.
	if !verified || id != previous {
		if cached, ok := r.files.Get(id); ok {
			if err := file.Close(); err != nil {
				return nil, err, nil
			}
			p.files[m] = id
			return cached.(*elfCache), nil, nil
		}
	}

	entry, err = r.prepareELF(file, id.size)
	if err != nil {
		return nil, err, file.Close()
	}
	r.files.Add(id, entry)
	p.files[m] = id
	return entry, nil, nil
}

func (r *UsymResolver) resolveMappedFile(p *processMappings, group []mappedPC, lookupPCs, sampledPCs []uint64, frames []ResolvedFrame) {
	m := group[0].mapping
	symbolErrorReason, loadErrorReason := "lib-no-sym", "lib-load-fail"
	if m.Pathname == p.exePath {
		symbolErrorReason, loadErrorReason = "elf-no-sym", "elf-load-fail"
	}

	entry, loadErr, closeErr := r.mappedELF(p, m)
	if loadErr != nil {
		for _, mapped := range group {
			setFrameResolutionError(&frames[mapped.index], loadErrorReason, mapped.mapping.Pathname, loadErr)
		}
		joinELFCloseError(group, frames, closeErr)
		return
	}

	// Successful frames outlive their reader, but a known reader failure
	// must remain visible even for a previously resolved PC.
	cached := entry.pcCache
	lines := entry.lineResolver
	if (lines == nil && r.lineState.readerSlots >= maxLineReaders) ||
		(lines != nil && (lines.closed || lines.initErr != nil)) {
		cached = pcCache{}
	}

	// A cached lookup can be a leaf or a caller and can use another path.
	// Keep the cached error immutable and adapt only the returned frame.
	setDisplayAddress := func(mapped mappedPC) {
		i := mapped.index
		failure := frames[i].userSymbolFailure()
		if failure == nil || !failure.hasELFPC {
			return
		}
		if sampledPCs[i] == lookupPCs[i] && failure.path == m.Pathname && failure.reason == symbolErrorReason {
			return
		}
		display := mapped.symbolLookupError(symbolErrorReason, failure.cause)
		if sampledPCs[i] != lookupPCs[i] {
			// The return address can fall outside this mapping or across a gap in PT_LOAD.
			pc, err := entry.runtimeToELFPC(m, sampledPCs[i])
			if err == nil && mapped.elfPC != math.MaxUint64 && pc == mapped.elfPC+1 {
				display.elfPC = pc
			} else {
				display.useRuntimePC = true
			}
		}
		frames[i].SymbolErr = display
	}

	misses := group[:0]
	for _, mapped := range group {
		var err error
		mapped.elfPC, err = entry.runtimeToELFPC(mapped.mapping, lookupPCs[mapped.index])
		if err != nil {
			setFrameResolutionError(&frames[mapped.index], symbolErrorReason, mapped.mapping.Pathname, err)
		} else if frame, ok := cached.lookup(mapped.elfPC); ok {
			frames[mapped.index] = frame
			setDisplayAddress(mapped)
			continue
		}
		misses = append(misses, mapped)
	}

	if len(misses) == 0 {
		return
	}

	// A fault in either the resident or temporary reader invalidates the
	// ELF's PC cache, including successful lookups from this group.
	fault := r.resolveELFGroup(entry, m.Pathname, symbolErrorReason, misses, frames)
	if fault {
		entry.pcCache.release(&r.pcBudget)
	}
	for _, mapped := range misses {
		if !fault {
			entry.pcCache.add(mapped.elfPC, &frames[mapped.index], &r.pcBudget)
		}
		setDisplayAddress(mapped)
	}
}

func joinELFCloseError(group []mappedPC, frames []ResolvedFrame, err error) {
	if err == nil {
		return
	}
	for _, mapped := range group {
		f := &frames[mapped.index]
		f.LineErr = errors.Join(f.LineErr, err)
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
	defer r.closeELFFile(file)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	entry, err := r.prepareELF(file, info.Size())
	if err != nil || entry.image.Type != elf.ET_EXEC {
		return
	}

	var group []mappedPC
	for i, pc := range pcs {
		for _, load := range entry.loadSegments {
			if pc >= load.Vaddr && pc-load.Vaddr < load.Filesz {
				frames[i].SymbolErr = nil
				group = append(group, mappedPC{
					index: i,
					elfPC: pc,
				})
				break
			}
		}
	}
	if len(group) != 0 {
		r.resolveELFGroup(entry, exePath, "elf-no-sym", group, frames)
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
		file:  file,
		image: image,
		state: newELFSymbolParseState(r.addrToNameLimits),
	}
	for _, p := range image.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && p.Off <= uint64(size) && p.Filesz <= uint64(size)-p.Off && p.Filesz <= p.Memsz {
			entry.loadSegments = append(entry.loadSegments, p.ProgHeader)
		}
	}
	return entry, nil
}

func (r *UsymResolver) resolveELFGroup(entry *elfCache, path, symbolErrorReason string, group []mappedPC, frames []ResolvedFrame) (mappingFault bool) {
	elfPCs := make([]uint64, 0, len(group))
	// A queued PC has no frame until a lookup provides a reusable source result.
	lineFrame := make(map[uint64]*ResolvedFrame)
	needSourceLines := false
	for _, mapped := range group {
		f := &frames[mapped.index]
		if f.SymbolErr != nil {
			continue
		}

		elfPC := mapped.elfPC
		needSourceLines = needSourceLines || f.LineErr == nil
		if _, ok := lineFrame[elfPC]; !ok {
			elfPCs = append(elfPCs, elfPC)
			lineFrame[elfPC] = nil
		}
	}
	lineResolver := entry.lineResolver
	if needSourceLines && lineResolver == nil {
		if isGoELF(entry.image) {
			lineResolver = r.lineState.open(path, func() (addr2line.LineResolver, error) {
				return newGoLineResolver(entry.file, entry.image)
			})
		} else {
			lineResolver = r.openUserDWARF(path, entry)
		}
	}

	var native []mappedPC
	matches, err := elfSymbolsForPCsWithState(entry.image, elfPCs, entry.state)
	for _, mapped := range group {
		f := &frames[mapped.index]
		if f.SymbolErr != nil {
			continue
		}

		elfPC := mapped.elfPC
		f.Symbol = matches[elfPC]
		cause := elfErrorForPC(err, elfPC)
		if f.Symbol == nil {
			// A missing ELF symbol does not rule out a Go or DWARF source line.
			f.SymbolErr = mapped.symbolLookupError(symbolErrorReason, cause)
		} else {
			f.Offset = elfPC - f.Symbol.Addr
			if cause != nil {
				// Keep a dynamic name even if the regular symbol table failed.
				f.SymbolErr = fmt.Errorf("resolve symbol in %q at PC %#x: %w", path, elfPC, cause)
			}
		}

		if f.LineErr == nil {
			lineResolver.resolveUserLine(path, elfPC, f, lineFrame)
		}
		if f.HasMappingFault() {
			mappingFault = true
		} else if errors.Is(f.LineErr, addr2line.ErrOutsideGoText) {
			native = append(native, mapped)
		}
	}

	// Finish admitting the Go reader before borrowing the temporary slot
	// for native code in the same ELF. A Go function without lines keeps its name.
	var closeErr error
	if lineResolver != nil && entry.lineResolver == nil {
		closeErr = r.cacheOrCloseUserLines(entry, lineResolver)
	}
	if len(native) != 0 {
		lines := r.openUserDWARF(path, entry)
		clear(lineFrame)
		for _, mapped := range native {
			f := &frames[mapped.index]
			lines.resolveUserLine(path, mapped.elfPC, f, lineFrame)
			mappingFault = mappingFault || f.HasMappingFault()
		}
		joinELFCloseError(native, frames, r.closeLineResolver(entry.file, lines))
	}
	joinELFCloseError(group, frames, closeErr)
	return mappingFault
}

func (r *fileLineResolver) resolveUserLine(path string, pc uint64, f *ResolvedFrame, previous map[uint64]*ResolvedFrame) {
	if hit := previous[pc]; hit != nil && !r.closed {
		f.LineInfo, f.LineErr = hit.LineInfo, hit.LineErr
		f.LineInfo.Frames = slices.Clone(hit.LineInfo.Frames)
		return
	}

	f.LineInfo, f.LineErr = r.resolve(pc)
	if f.LineErr != nil {
		f.LineErr = fmt.Errorf("source line %q PC %#x: %w", path, pc, f.LineErr)
		if !isSourceInfoMissing(f.LineErr) {
			return
		}
	} else if len(f.LineInfo.Frames) == 0 {
		return
	}
	if f.LineInfo.IsCacheable() {
		previous[pc] = f
	}
}

func openMappedFile(path string, m *procfs.ProcMap, fromMapFiles bool) (*os.File, *syscall.Stat_t, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Ino != m.Inode {
		f.Close()
		return nil, nil, fmt.Errorf("%q does not match mapped inode %d", path, m.Inode)
	}
	if st.Dev == m.Dev {
		return f, st, nil
	}

	// maps can report the backing device while fstat sees OverlayFS.
	// Only map_files ties the opened file to this address range.
	if fromMapFiles {
		var fs unix.Statfs_t
		if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("stat filesystem for %q: %w", path, err)
		}
		if fs.Type == unix.OVERLAYFS_SUPER_MAGIC {
			return f, st, nil
		}
	}
	f.Close()
	return nil, nil, fmt.Errorf("%q device %#x does not match mapped device %#x inode %d", path, st.Dev, m.Dev, m.Inode)
}

func (e *elfCache) runtimeToELFPC(m *procfs.ProcMap, runtimePC uint64) (uint64, error) {
	if runtimePC < uint64(m.StartAddr) || runtimePC >= uint64(m.EndAddr) {
		return 0, fmt.Errorf("PC %#x outside mapping [%#x, %#x)", runtimePC, m.StartAddr, m.EndAddr)
	}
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
	for _, p := range e.loadSegments {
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

func (r *UsymResolver) openUserDWARF(path string, entry *elfCache) *fileLineResolver {
	return r.lineState.open(path, func() (addr2line.LineResolver, error) {
		debugFile, err := addr2line.SelectUserDebugFile(entry.file, entry.image)
		if err != nil {
			return nil, err
		}
		if debugFile != entry.file {
			defer r.closeELFFile(debugFile)
		}
		reader, err := addr2line.NewDWARFReader(debugFile, &r.lineState.mappings, true)
		if reader == nil {
			return nil, err
		}
		return reader, err
	})
}

// Retry failed unmaps at task close, independently of the ELF descriptor.
func (r *UsymResolver) closeLineResolver(file *os.File, lines *fileLineResolver) error {
	if err := lines.close(); err != nil {
		r.pendingCloseResolvers = append(r.pendingCloseResolvers, lines)
		return fmt.Errorf("close source lines for %q: %w", file.Name(), err)
	}
	return nil
}

func (r *UsymResolver) evictELF(_, value any) {
	entry := value.(*elfCache)
	entry.pcCache.release(&r.pcBudget)
	_ = r.closeLineResolver(entry.file, entry.lineResolver)
	r.closeELFFile(entry.file)
}

// Unlike a failed unmap, a descriptor close cannot be retried.
// Preserve the first failure for the task's Close.
func (r *UsymResolver) closeELFFile(file *os.File) {
	if err := file.Close(); err != nil && r.fileCloseErr == nil {
		r.fileCloseErr = err
	}
}

// Close releases this task's descriptors and retries failed unmaps.
func (r *UsymResolver) Close() error {
	r.processes = nil
	if r.files != nil {
		r.files.Purge()
		r.files = nil
	}
	result := r.fileCloseErr
	r.fileCloseErr = nil
	pending := r.pendingCloseResolvers
	r.pendingCloseResolvers = nil
	for _, lineResolver := range pending {
		if err := lineResolver.close(); err != nil {
			r.pendingCloseResolvers = append(r.pendingCloseResolvers, lineResolver)
			result = errors.Join(result, err)
		}
	}

	return result
}

// memoryMappings contains the process mappings in ascending address order.
type memoryMappings []*procfs.ProcMap

// find includes anonymous mappings so only actual gaps trigger another maps read.
func (maps memoryMappings) find(addr uint64) *procfs.ProcMap {
	idx := searchFloorIndex(len(maps), func(i int) bool { return uint64(maps[i].StartAddr) > addr })
	if idx < 0 || idx >= len(maps) {
		return nil
	}
	if s := maps[idx]; addr >= uint64(s.StartAddr) && addr < uint64(s.EndAddr) {
		return s
	}
	return nil
}

func isExecutableFile(m *procfs.ProcMap) bool {
	return m != nil && m.Perms != nil && m.Perms.Execute && m.Inode != 0 && isMappedFilePath(m.Pathname)
}

func isMappedFilePath(path string) bool {
	// Only absolute paths can refer to an ELF. Exclude pseudo-files as well.
	switch path {
	case "//anon", "/dev/zero", "/anon_hugepage", "/SYSV":
		return false
	}
	return strings.HasPrefix(path, "/")
}

// ProcMaps rejoins whitespace-separated fields, which can change the name
// used to open a mapped file. Keep the pathname from the same snapshot.
func parseMaps(pid uint32) (memoryMappings, error) {
	path := procfs.Path(strconv.FormatUint(uint64(pid), 10), "maps")
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var mappings memoryMappings
	scanner := bufio.NewScanner(file)
	scanner.Split(scanMapsLine)
	for scanner.Scan() {
		mapping, err := parseMemoryMapping(scanner.Text())
		if err != nil {
			return nil, fmt.Errorf("parse %s line %d: %w", path, len(mappings)+1, err)
		}
		mappings = append(mappings, mapping)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s line %d: %w", path, len(mappings)+1, err)
	}

	return mappings, nil
}

// A carriage return before the terminating LF belongs to the pathname.
func scanMapsLine(data []byte, atEOF bool) (int, []byte, error) {
	if end := bytes.IndexByte(data, '\n'); end >= 0 {
		return end + 1, data[:end], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}

	return 0, nil, nil
}

func parseMemoryMapping(line string) (*procfs.ProcMap, error) {
	var fields [5]string
	for i := range fields {
		line = strings.TrimLeft(line, " \t")
		if line == "" {
			return nil, fmt.Errorf("%w: truncated mapping", promprocfs.ErrFileParse)
		}
		end := strings.IndexAny(line, " \t")
		if end < 0 {
			end = len(line)
		}
		fields[i], line = line[:end], line[end:]
	}

	lo, hi, ok := strings.Cut(fields[0], "-")
	if !ok {
		return nil, fmt.Errorf("%w: invalid address range %q", promprocfs.ErrFileParse, fields[0])
	}
	start, err := strconv.ParseUint(lo, 16, strconv.IntSize)
	if err != nil {
		return nil, fmt.Errorf("start address: %w", err)
	}
	end, err := strconv.ParseUint(hi, 16, strconv.IntSize)
	if err != nil {
		return nil, fmt.Errorf("end address: %w", err)
	}
	if start >= end {
		return nil, fmt.Errorf("%w: invalid address range %q", promprocfs.ErrFileParse, fields[0])
	}

	perms := fields[1]
	if len(perms) < 4 {
		return nil, fmt.Errorf("%w: invalid permissions %q", promprocfs.ErrFileParse, perms)
	}
	offset, err := strconv.ParseUint(fields[2], 16, 63)
	if err != nil {
		return nil, fmt.Errorf("file offset: %w", err)
	}

	majorText, minorText, ok := strings.Cut(fields[3], ":")
	if !ok {
		return nil, fmt.Errorf("%w: invalid device %q", promprocfs.ErrFileParse, fields[3])
	}
	major, err := strconv.ParseUint(majorText, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("device major: %w", err)
	}
	minor, err := strconv.ParseUint(minorText, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("device minor: %w", err)
	}
	inode, err := strconv.ParseUint(fields[4], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("inode: %w", err)
	}

	return &procfs.ProcMap{
		StartAddr: uintptr(start),
		EndAddr:   uintptr(end),
		Perms: &promprocfs.ProcMapPermissions{
			Read:    strings.Contains(perms, "r"),
			Write:   strings.Contains(perms, "w"),
			Execute: strings.Contains(perms, "x"),
			Private: strings.Contains(perms, "p"),
			Shared:  strings.Contains(perms, "s"),
		},
		Offset:   int64(offset),
		Dev:      unix.Mkdev(uint32(major), uint32(minor)),
		Inode:    inode,
		Pathname: strings.TrimLeft(line, " \t"),
	}, nil
}
