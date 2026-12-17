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
	"bufio"
	"cmp"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ianlancetaylor/demangle"
	promprocfs "github.com/prometheus/procfs"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/procfs"
)

type outType uint8

const (
	outTypeString outType = iota
	outTypeBytes
)

type stackFrames struct {
	strings []string
	bytes   [][]byte
}

var errELFSymbolLimit = errors.New("ELF symbol resource limit exceeded")

// ELFSymbolLimits bounds resources used while parsing one ELF.
// MaxMetadataBytes covers symbol metadata and cumulative string decompression.
// Allocations made by debug/elf while opening the file are outside these limits.
// MaxSymbolAndCacheCount also caps retained exact-PC results.
type ELFSymbolLimits struct {
	MaxMetadataBytes       uint64
	MaxSymbolAndCacheCount uint64
	MaxNameBytes           uint64
	MaxNameLength          uint64
}

// DefaultELFSymbolLimits returns the default per-ELF symbol parsing limits.
func DefaultELFSymbolLimits() ELFSymbolLimits {
	return ELFSymbolLimits{
		MaxMetadataBytes:       16 << 20,
		MaxSymbolAndCacheCount: 500_000,
		MaxNameBytes:           16 << 20,
		MaxNameLength:          1 << 20,
	}
}

// symbol is the unified symbol descriptor shared by all resolvers.
type symbol struct {
	Addr   uint64
	Size   uint64 // 0 = unknown (kernel symbols)
	Name   string
	Module string
}

func (s symbol) String() string {
	return fmt.Sprintf("{Addr: %x Name: %s Module: %s}", s.Addr, s.Name, s.Module)
}

// symbols is a symbol slice sorted by Addr ascending.
type (
	symbols  []*symbol
	sections []*procfs.ProcMap
)

var (
	// Tasks share one immutable mount list. A failed discovery can be retried.
	mountsMu     sync.Mutex
	mounts       []string
	mountsInited bool
)

func (syms symbols) sort() {
	sort.Slice(syms, func(i, j int) bool { return syms[i].Addr < syms[j].Addr })
}

// failFrame returns a diagnostic frame string for unresolvable addresses.
// Format: "[unknown reason {path}]"
func failFrame(reason, path string) string {
	if reason == "" && path == "" {
		return "unknown"
	}

	return "unknown " + reason + path
}

func symbolCovers(addr, size, key uint64) bool {
	if key < addr {
		return false
	}
	if size == 0 {
		return key == addr
	}
	return size <= math.MaxUint64-addr && key < addr+size
}

func (secs sections) sort() {
	sort.Slice(secs, func(i, j int) bool { return secs[i].StartAddr < secs[j].StartAddr })
}

// find returns the section containing addr from a start-sorted slice, or nil.
func (secs sections) find(addr uint64) *procfs.ProcMap {
	idx := searchFloorIndex(len(secs), func(i int) bool { return uint64(secs[i].StartAddr) > addr })
	if idx < 0 || idx >= len(secs) {
		return nil
	}
	if s := secs[idx]; s.Pathname != "" && addr >= uint64(s.StartAddr) && addr < uint64(s.EndAddr) {
		return s
	}
	return nil
}

// resolveStack resolves frames in forward order over the valid stack prefix
// ([0:firstZero], or full slice if no zero terminator exists).
func resolveStack(stack []uint64, resolve func(addr uint64) string, out ...outType) stackFrames {
	mode := outTypeString
	if len(out) > 0 {
		mode = out[0]
	}
	frames := stackFrames{
		strings: []string{},
		bytes:   [][]byte{},
	}
	if mode == outTypeBytes {
		frames.bytes = make([][]byte, 0, len(stack))
	} else {
		frames.strings = make([]string, 0, len(stack))
	}
	valid := len(stack)
	for i, addr := range stack {
		if addr == 0 {
			valid = i
			break
		}
	}

	for i := 0; i < valid; i++ {
		addr := stack[i]
		name := resolve(addr)
		if name == "" {
			name = failFrame("", "")
		}
		if mode == outTypeBytes {
			frames.bytes = append(frames.bytes, []byte(name))
		} else {
			frames.strings = append(frames.strings, name)
		}
	}
	return frames
}

// searchFloorIndex returns the index of the largest item that is <= key.
// The callback should return true when item[index] > key.
func searchFloorIndex(n int, isGreater func(index int) bool) int {
	if n == 0 {
		return -1
	}
	return sort.Search(n, isGreater) - 1
}

// floorSym returns the last symbol with Addr <= key, or nil.
func (syms symbols) floorSym(key uint64) *symbol {
	idx := searchFloorIndex(len(syms), func(i int) bool { return syms[i].Addr > key })
	if idx < 0 || idx >= len(syms) {
		return nil
	}
	return syms[idx]
}

// parseKallsymsLine parses one /proc/kallsyms line into a symbol.
// It returns a zero symbol and false if the line is not a text symbol.
func parseKallsymsLine(line string) (*symbol, bool) {
	words := strings.Fields(line)
	if len(words) != 3 && len(words) != 4 {
		return &symbol{}, false
	}
	if words[1] != "T" && words[1] != "t" && words[1] != "R" {
		return &symbol{}, false
	}

	addr, err := strconv.ParseUint(words[0], 16, 64)
	if err != nil {
		return &symbol{}, false
	}
	module := "[kernel]"
	if len(words) == 4 {
		module = words[3]
	}
	return &symbol{Addr: addr, Name: words[2], Module: module}, true
}

// scanKallsyms reads path and returns all text symbols as an unsorted symbols.
func scanKallsyms(path string, capacity int) (symbols, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	defer f.Close()

	syms := make(symbols, 0, capacity)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if sym, ok := parseKallsymsLine(scanner.Text()); ok {
			syms = append(syms, sym)
		}
	}
	return syms, scanner.Err()
}

type elfSymbolTable struct {
	name string
	typ  elf.SectionType
}

const maxELFSymbolNameBufferSize = 4096

type elfSymbolParseState struct {
	limits        ELFSymbolLimits
	metadataBytes uint64
	symbolCount   uint64
	nameBytes     uint64
	indexes       map[elfSectionKey][]elfSymbolCandidate
	names         map[elfSectionKey]map[uint32]string
}

type elfSectionKey struct {
	typ    elf.SectionType //nolint:unused // used implicitly via map key equality; never accessed by name
	offset uint64          //nolint:unused // used implicitly via map key equality; never accessed by name
	size   uint64          //nolint:unused // used implicitly via map key equality; never accessed by name
}

type elfSymbolCandidate struct {
	nameOffset uint32
	value      uint64
	size       uint64
}

// A batch keeps its aggregate diagnostic for parsing callers. A frame needs
// only errors from sources and names that could have supplied its own PC.
type elfBatchError struct {
	error
	byPC map[uint64]error
}

func (e *elfBatchError) Unwrap() error { return e.error }

func elfErrorForPC(err error, pc uint64) error {
	if err == nil {
		return nil
	}
	var batch *elfBatchError
	if errors.As(err, &batch) {
		return batch.byPC[pc]
	}
	return err
}

// elfSymbolsForPCsWithState materializes requested names within the cache lifetime budget.
func elfSymbolsForPCsWithState(f *elf.File, pcs []uint64, state *elfSymbolParseState) (map[uint64]*symbol, error) {
	if len(pcs) == 0 {
		return nil, nil
	}
	var parseErrors []error
	var byPC map[uint64]error
	lookup := func(source elfSymbolTable, query []uint64) map[uint64]*symbol {
		found, err := state.parseSource(f, source, query...)
		if err == nil || errors.Is(err, elf.ErrNoSymbols) {
			return found
		}
		parseErrors = append(parseErrors, fmt.Errorf("%s: %w", source.name, err))
		if byPC == nil {
			byPC = make(map[uint64]error)
		}
		for _, pc := range query {
			if cause := elfErrorForPC(err, pc); cause != nil {
				byPC[pc] = errors.Join(byPC[pc], fmt.Errorf("%s: %w", source.name, cause))
			}
		}
		return found
	}

	matches := lookup(elfSymbolTable{name: "symtab", typ: elf.SHT_SYMTAB}, pcs)
	dynamic := elfSymbolTable{name: "dynsym", typ: elf.SHT_DYNSYM}
	if len(matches) == 0 {
		matches = lookup(dynamic, pcs)
	} else if len(matches) < len(pcs) {
		// Only a partial match needs a private slice of unresolved PCs.
		missing := slices.DeleteFunc(slices.Clone(pcs), func(pc uint64) bool { return matches[pc] != nil })
		if len(missing) > 0 {
			maps.Copy(matches, lookup(dynamic, missing))
		}
	}
	if matches == nil {
		matches = make(map[uint64]*symbol)
	}
	if len(parseErrors) > 0 {
		return matches, &elfBatchError{error: errors.Join(parseErrors...), byPC: byPC}
	}
	return matches, nil
}

func newELFSymbolParseState(limits ELFSymbolLimits) *elfSymbolParseState {
	return &elfSymbolParseState{
		limits:  limits,
		indexes: make(map[elfSectionKey][]elfSymbolCandidate),
		names:   make(map[elfSectionKey]map[uint32]string),
	}
}

func (state *elfSymbolParseState) parseSource(f *elf.File, source elfSymbolTable, pcs ...uint64) (map[uint64]*symbol, error) {
	section, stringsSection, err := elfSymbolTableSections(f, source)
	if err != nil {
		return nil, err
	}

	// Open updates legacy .zdebug sizes before budget checks and cache keys.
	stringsSection.Open()
	section.Open()
	sectionID := sectionKey(section)
	index, indexed := state.indexes[sectionID]
	var symbolCount uint64
	if !indexed {
		var symbolSize uint64
		symbolSize, symbolCount, err = state.checkSymbolLimits(f, section)
		if err != nil {
			return nil, err
		}
		// Do not use File.Symbols or File.DynamicSymbols here. debug/elf
		// expands every symbol name before callers can filter by type, so
		// repeated offsets can multiply a bounded string table into unbounded
		// allocations.
		index, err = buildELFSymbolIndex(f, section, symbolSize)
		if err != nil {
			return nil, err
		}
		// Decompression shares the metadata budget with the pending index.
		state.metadataBytes += section.Size
	}

	result, nameBytes, pendingNamesByOffset, err := materializeELFSymbolCandidates(stringsSection, index, pcs, state)
	if err != nil && len(result) == 0 {
		// Roll back only the pending index. Decompression work is already spent.
		if !indexed {
			state.metadataBytes -= section.Size
		}
		return nil, err
	}
	if !indexed {
		state.indexes[sectionID] = index
		state.symbolCount += symbolCount
	}
	state.nameBytes += nameBytes
	stringsID := sectionKey(stringsSection)
	if cached := state.names[stringsID]; cached != nil {
		maps.Copy(cached, pendingNamesByOffset)
	} else {
		state.names[stringsID] = pendingNamesByOffset
	}
	return result, err
}

func elfSymbolTableSections(f *elf.File, source elfSymbolTable) (*elf.Section, *elf.Section, error) {
	section := f.SectionByType(source.typ)
	if section == nil {
		return nil, nil, elf.ErrNoSymbols
	}
	if section.Link == 0 || section.Link >= uint32(len(f.Sections)) {
		return nil, nil, fmt.Errorf("symbol section has invalid string table link %d", section.Link)
	}
	stringsSection := f.Sections[section.Link]
	if stringsSection.Type != elf.SHT_STRTAB {
		return nil, nil, fmt.Errorf("symbol section links to %s instead of SHT_STRTAB", stringsSection.Type)
	}
	return section, stringsSection, nil
}

func (state *elfSymbolParseState) checkSymbolLimits(f *elf.File, section *elf.Section) (symbolSize, symbolCount uint64, err error) {
	switch f.Class {
	case elf.ELFCLASS32:
		symbolSize = elf.Sym32Size
	case elf.ELFCLASS64:
		symbolSize = elf.Sym64Size
	default:
		return 0, 0, fmt.Errorf("unsupported ELF class %s", f.Class)
	}

	if section.Size == 0 || section.Size%symbolSize != 0 {
		return 0, 0, fmt.Errorf("symbol section size %d is not a non-zero multiple of %d", section.Size, symbolSize)
	}
	// The first symbol is the required all-zero entry and is not returned.
	symbolCount = section.Size/symbolSize - 1
	limit := state.limits.MaxSymbolAndCacheCount
	remainingSymbols := limit - min(state.symbolCount, limit)
	if state.symbolCount > limit || symbolCount > remainingSymbols {
		return 0, 0, fmt.Errorf("%w: %d symbols exceed the remaining limit of %d", errELFSymbolLimit, symbolCount, remainingSymbols)
	}
	remainingMetadata := state.limits.MaxMetadataBytes - state.metadataBytes
	if section.Size > remainingMetadata {
		return 0, 0, fmt.Errorf("%w: metadata exceeds the remaining %d-byte limit", errELFSymbolLimit, remainingMetadata)
	}
	return symbolSize, symbolCount, nil
}

// The caller validates the section against the parsing budget before allocating.
func buildELFSymbolIndex(f *elf.File, section *elf.Section, symbolSize uint64) ([]elfSymbolCandidate, error) {
	reader := section.Open()
	// A symbol record is at most 24 bytes; the buffer fits whole ELF32 and
	// ELF64 records without keeping the original table beside the index.
	var buffer [24 * 1024]byte
	infoOffset := 4
	if f.Class == elf.ELFCLASS32 {
		infoOffset = 12
	}
	var index []elfSymbolCandidate
	for offset := uint64(0); offset < section.Size; {
		data := buffer[:min(section.Size-offset, uint64(len(buffer)))]
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, fmt.Errorf("load symbol section: %w", err)
		}
		start := uint64(0)
		if offset == 0 {
			// Skip the null record once, not the first record of each chunk.
			start = symbolSize
		}
		for position := start; position < uint64(len(data)); position += symbolSize {
			entry := data[position : position+symbolSize]
			if elf.ST_TYPE(entry[infoOffset]) != elf.STT_FUNC {
				continue
			}
			if len(index) == cap(index) {
				// Grow with discovered functions, not all remaining records.
				// Start with at most one chunk and never reserve more entries
				// than the validated table can still contribute.
				remaining := (section.Size - offset - position) / symbolSize
				capacity := min(max(uint64(len(buffer))/symbolSize, 2*uint64(cap(index))), uint64(len(index))+remaining)
				grown := make([]elfSymbolCandidate, len(index), capacity)
				copy(grown, index)
				index = grown
			}
			candidate := elfSymbolCandidate{nameOffset: f.ByteOrder.Uint32(entry[:4])}
			if f.Class == elf.ELFCLASS32 {
				candidate.value = uint64(f.ByteOrder.Uint32(entry[4:8]))
				candidate.size = uint64(f.ByteOrder.Uint32(entry[8:12]))
			} else {
				candidate.value = f.ByteOrder.Uint64(entry[8:16])
				candidate.size = f.ByteOrder.Uint64(entry[16:24])
			}
			index = append(index, candidate)
		}
		offset += uint64(len(data))
	}
	slices.SortStableFunc(index, func(a, b elfSymbolCandidate) int {
		return cmp.Compare(a.value, b.value)
	})
	return index, nil
}

func materializeELFSymbolCandidates(stringsSection *elf.Section, index []elfSymbolCandidate, pcs []uint64, state *elfSymbolParseState) (map[uint64]*symbol, uint64, map[uint32]string, error) {
	cachedNames := state.names[sectionKey(stringsSection)]
	pendingNamesByOffset := make(map[uint32]string)
	var nameBytes uint64
	var nameErrors []error
	var byPC map[uint64]error
	result := make(map[uint64]*symbol, len(pcs))
	for _, pc := range pcs {
		i := searchFloorIndex(len(index), func(i int) bool { return index[i].value > pc })
		if i < 0 || !symbolCovers(index[i].value, index[i].size, pc) {
			continue
		}
		matched := index[i]
		name, ok := cachedNames[matched.nameOffset]
		if !ok {
			name, ok = pendingNamesByOffset[matched.nameOffset]
		}
		if !ok {
			var charge uint64
			var err error
			name, charge, err = state.resolveCandidateName(stringsSection, matched.nameOffset, nameBytes)
			if err != nil {
				if errors.Is(err, errELFTotalNameBudget) {
					return nil, 0, nil, err
				}
				if byPC == nil {
					byPC = make(map[uint64]error)
				}
				byPC[pc] = err
				nameErrors = append(nameErrors, fmt.Errorf("name for PC %#x: %w", pc, err))
				continue
			}
			// Cache display names at the source offset. Different PCs within the
			// same function share its decoded name within the file's byte budget.
			pendingNamesByOffset[matched.nameOffset] = name
			nameBytes += charge
		}
		if name != "" {
			result[pc] = &symbol{Addr: matched.value, Size: matched.size, Name: name}
		}
	}
	if len(nameErrors) > 0 {
		return result, nameBytes, pendingNamesByOffset, &elfBatchError{error: errors.Join(nameErrors...), byPC: byPC}
	}
	return result, nameBytes, pendingNamesByOffset, nil
}

var errELFTotalNameBudget = errors.New("batch exceeds remaining ELF name bytes")

func (state *elfSymbolParseState) resolveCandidateName(
	stringsSection *elf.Section, nameOffset uint32, nameBytes uint64,
) (string, uint64, error) {
	reader := stringsSection.Open()
	if uint64(nameOffset) >= stringsSection.Size {
		return "", 0, fmt.Errorf("symbol name offset %d exceeds string table size %d", nameOffset, stringsSection.Size)
	}
	remainingNameBytes := state.limits.MaxNameBytes - state.nameBytes - nameBytes
	if isCompressedELFSection(stringsSection) {
		remainingWork := state.limits.MaxMetadataBytes - state.metadataBytes
		if stringsSection.Size > remainingWork {
			return "", 0, fmt.Errorf("%w: expanded string table exceeds the remaining %d-byte metadata budget", errELFSymbolLimit, remainingWork)
		}
		// Charge before seeking: decoder read-ahead consumes work even when
		// the name read fails, so this charge is not rolled back.
		state.metadataBytes += stringsSection.Size
	}
	limit := state.limits.MaxNameLength
	batchLimited := limit == 0 || remainingNameBytes < limit
	if batchLimited {
		limit = remainingNameBytes
	}
	raw, err := readELFSymbolName(reader, stringsSection.Size, nameOffset, limit)
	if err != nil {
		// Exhausting the shared budget rejects the source, not just this PC.
		if batchLimited && errors.Is(err, errELFSymbolLimit) {
			err = fmt.Errorf("%w: %w", errELFTotalNameBudget, err)
		}
		return "", 0, err
	}
	name := demangleSymbolName(raw, limit)
	return name, uint64(max(len(raw), len(name))), nil
}

func isCompressedELFSection(section *elf.Section) bool {
	return section.Flags&elf.SHF_COMPRESSED != 0 || strings.HasPrefix(section.Name, ".zdebug")
}

func readELFSymbolName(reader io.ReadSeeker, size uint64, offset uint32, limit uint64) (string, error) {
	if limit >= math.MaxInt64 {
		return "", fmt.Errorf("%w: symbol name limit is too large", errELFSymbolLimit)
	}
	if _, err := reader.Seek(int64(offset), io.SeekStart); err != nil {
		return "", fmt.Errorf("seek symbol name at offset %d: %w", offset, err)
	}
	available := size - uint64(offset)
	readLimit := min(available, limit+1)
	bufferSize := int(min(readLimit, maxELFSymbolNameBufferSize))
	name, err := bufio.NewReaderSize(io.LimitReader(reader, int64(readLimit)), bufferSize).ReadBytes(0)
	if len(name) > 0 && name[len(name)-1] == 0 {
		return string(name[:len(name)-1]), nil
	}
	if uint64(len(name)) > limit {
		return "", fmt.Errorf("%w: symbol name at offset %d exceeds the %d-byte limit", errELFSymbolLimit, offset, limit)
	}
	return "", fmt.Errorf("symbol name at offset %d is not NUL-terminated: %w", offset, err)
}

func sectionKey(section *elf.Section) elfSectionKey {
	return elfSectionKey{typ: section.Type, offset: section.Offset, size: section.Size}
}

// demangleSymbolName returns name unchanged when it is not a mangled C++/Rust symbol.
func demangleSymbolName(name string, limit uint64) string {
	// Ask for one byte beyond the allowed result so a truncated demangling
	// can never look like the complete name. Retain the original in that case.
	power := min(30, max(1, bits.Len64(limit)))
	display := demangle.Filter(name, demangle.NoRust, demangle.MaxLength(power))
	if uint64(len(display)) > limit || len(display) >= 1<<power {
		return name
	}
	return display
}

func isLibPath(path string) bool {
	// Only absolute paths can refer to an ELF. Exclude pseudo-files as well.
	switch path {
	case "//anon", "/dev/zero", "/anon_hugepage", "/SYSV":
		return false
	}
	return strings.HasPrefix(path, "/")
}

// parseMaps reads /proc/<pid>/maps and returns raw proc maps.
func parseMaps(pid uint32) (sections, error) {
	proc, err := procfs.NewProc(int(pid))
	if err != nil {
		return nil, err
	}
	return proc.ProcMaps()
}

func xfsMountPoints() ([]string, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, err
	}

	mountInfo, err := fs.GetMounts()
	if err != nil {
		return nil, err
	}

	if inContainer, _ := process.IsInContainer(os.Getpid()); inContainer {
		if host, err := fs.GetProcMounts(1); err == nil {
			if points := uniqueXfsMounts(host); len(points) > 0 {
				log.Infof("symbol: discovered %d host xfs mount(s): %v", len(points), points)
				return points, nil
			}
		}
	}
	return uniqueXfsMounts(mountInfo), nil
}

// Preserve mount order because matchXfsMount returns the first matching prefix.
func uniqueXfsMounts(mountInfo []*promprocfs.MountInfo) []string {
	points := make([]string, 0, len(mountInfo))
	seen := make(map[string]bool, len(mountInfo))
	for _, mount := range mountInfo {
		if mount == nil || mount.FSType != "xfs" {
			continue
		}
		point := filepath.Clean(mount.MountPoint)
		if !seen[point] {
			points = append(points, point)
			seen[point] = true
		}
	}
	return points
}

func initXfsMounts() error {
	mountsMu.Lock()
	defer mountsMu.Unlock()
	if mountsInited {
		return nil
	}

	xfsMounts, err := xfsMountPoints()
	if err != nil {
		return err
	}

	mounts = xfsMounts
	mountsInited = true
	log.Infof("symbol: discovered %d xfs mount(s): %v", len(mounts), mounts)
	return nil
}

func matchXfsMount(path string, xfsMounts []string) string {
	for _, mount := range xfsMounts {
		if path == mount || strings.HasPrefix(path, strings.TrimRight(mount, "/")+"/") {
			return mount
		}
	}

	// Paths outside known XFS mounts need no XFS discriminator in the ELF cache key.
	return ""
}

func lowerDirFromMountInfo(pid uint32) (string, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return "", err
	}

	mountInfo, err := fs.GetProcMounts(int(pid))
	if err != nil {
		return "", err
	}

	for _, mount := range mountInfo {
		if mount == nil || mount.FSType != "overlay" {
			continue
		}

		if lowerDir := mount.SuperOptions["lowerdir"]; lowerDir != "" {
			last := strings.LastIndexByte(lowerDir, ':') + 1
			return filepath.Clean(lowerDir[last:]), nil
		}
	}

	return "", fmt.Errorf("lowerdir not found for pid %d", pid)
}

// FormatStackLines formats a stack trace (newline-separated addresses)
// and writes it to w with frame indices.
func FormatStackLines(w io.Writer, stack string) error {
	i := 0
	for _, frame := range strings.Split(strings.TrimRight(stack, "\n"), "\n") {
		if frame == "" {
			continue
		}
		if _, err := fmt.Fprintf(w, "\t#%-2d  %s\n", i, frame); err != nil {
			return err
		}
		i++
	}
	return nil
}
