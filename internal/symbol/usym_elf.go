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
	"bytes"
	"cmp"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/ianlancetaylor/demangle"
)

const (
	// MaxGoNameToAddrBytes leaves room for large statically linked programs.
	// A lookup can copy both .symtab and .strtab to find one runtime address.
	MaxGoNameToAddrBytes = 64 << 20
	// MaxDynamicNameToAddrBytes is for Java and Python snapshots. They
	// only scan .dynsym and its strings, typically much smaller than .symtab.
	MaxDynamicNameToAddrBytes = 32 << 20

	// Cap short-name scans independently of bytes. Runtime queries keep
	// few results (24 observed for HotSpot), but duplicates count separately.
	maxNameToAddrEntries = 1 << 20
	maxNameToAddrMatches = 4096
	// Unrelated mangled names over 4 KiB turn up before filtering. Allow
	// up to 8 KiB including the NUL without copying a larger string table.
	maxNameToAddrScanWindowBytes = 8 << 10
)

// ReadELFSymbols scans a full symbol table and its strings to locate the
// runtime symbols selected by wanted. GNU symbol versions are ignored.
//
// maxLookupBytes covers both tables and the estimated cost of matches.
// It separately limits bytes scanned across all names, including repeats.
// A limit failure rejects the lookup, even if some matches were found.
func ReadELFSymbols(ctx context.Context, file *elf.File, typ elf.SectionType,
	maxLookupBytes uint64, wanted func(string) bool,
) ([]elf.Symbol, error) {
	section := file.SectionByType(typ)
	if section == nil {
		return nil, elf.ErrNoSymbols
	}
	entrySize := uint64(elf.Sym64Size)
	if file.Class == elf.ELFCLASS32 {
		entrySize = elf.Sym32Size
	} else if file.Class != elf.ELFCLASS64 {
		return nil, fmt.Errorf("unsupported ELF symbol class")
	}
	// Count the null entry for the full table read.
	if entries := section.Size / entrySize; entries > maxNameToAddrEntries {
		return nil, fmt.Errorf("%s has %d entries, limit %d", typ, entries, maxNameToAddrEntries)
	}
	if section.Size%entrySize != 0 ||
		section.Entsize != entrySize || uint64(section.Link) >= uint64(len(file.Sections)) {
		return nil, fmt.Errorf("invalid or oversized ELF symbol table")
	}
	names := file.Sections[section.Link]
	if names.Type != elf.SHT_STRTAB {
		return nil, fmt.Errorf("ELF symbols do not link to a string table")
	}
	remainingLookupBytes := maxLookupBytes
	for _, table := range []*elf.Section{section, names} {
		if isCompressedELFSection(table) {
			return nil, fmt.Errorf("cannot scan compressed ELF section %q for runtime symbols", table.Name)
		}
		if table.Size > remainingLookupBytes {
			return nil, fmt.Errorf("%s and its string table exceed %d bytes", typ, maxLookupBytes)
		}
		remainingLookupBytes -= table.Size
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := section.Data()
	if err != nil {
		return nil, err
	}
	stringsData, err := names.Data()
	if err != nil {
		return nil, err
	}
	var result []elf.Symbol
	remainingNameScanBytes := maxLookupBytes
	for offset := entrySize; offset < uint64(len(data)); offset += entrySize {
		if offset/entrySize%128 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		raw := data[offset : offset+entrySize]
		nameOffset := uint64(file.ByteOrder.Uint32(raw[:4]))
		if nameOffset >= uint64(len(stringsData)) {
			return nil, fmt.Errorf("invalid ELF symbol name offset")
		}
		window := stringsData[nameOffset:]
		window = window[:min(len(window), maxNameToAddrScanWindowBytes)]
		length := bytes.IndexByte(window, 0)
		if length < 0 {
			return nil, fmt.Errorf("%s symbol at name offset %d has no NUL within %d bytes", typ, nameOffset, len(window))
		}
		if uint64(length+1) > remainingNameScanBytes {
			return nil, fmt.Errorf("%s name scan exceeds %d bytes", typ, maxLookupBytes)
		}
		remainingNameScanBytes -= uint64(length + 1)
		name := string(window[:length])
		if !wanted(name) {
			continue
		}
		// Charge the name plus an allowance for the symbol and slice growth.
		estimatedSymbolBytes := uint64(length + 128)
		if len(result) >= maxNameToAddrMatches {
			return nil, fmt.Errorf("%s lookup exceeds %d matching symbols", typ, maxNameToAddrMatches)
		}
		if estimatedSymbolBytes > remainingLookupBytes {
			return nil, fmt.Errorf("%s tables and matches exceed %d bytes", typ, maxLookupBytes)
		}
		remainingLookupBytes -= estimatedSymbolBytes
		symbol := elf.Symbol{Name: name}
		if file.Class == elf.ELFCLASS64 {
			symbol.Info, symbol.Other = raw[4], raw[5]
			symbol.Section = elf.SectionIndex(file.ByteOrder.Uint16(raw[6:8]))
			symbol.Value, symbol.Size = file.ByteOrder.Uint64(raw[8:16]), file.ByteOrder.Uint64(raw[16:24])
		} else {
			symbol.Value, symbol.Size = uint64(file.ByteOrder.Uint32(raw[4:8])), uint64(file.ByteOrder.Uint32(raw[8:12]))
			symbol.Info, symbol.Other = raw[12], raw[13]
			symbol.Section = elf.SectionIndex(file.ByteOrder.Uint16(raw[14:16]))
		}
		result = append(result, symbol)
	}
	return result, ctx.Err()
}

// ReadELFVirtualRange reads a bounded, file-backed virtual address range.
func ReadELFVirtualRange(file *elf.File, address, size, maxBytes uint64) ([]byte, error) {
	return readELFVirtualRange(file, address, size, maxBytes, nil)
}

func readELFVirtualRange(file *elf.File, address, size, maxBytes uint64, mapping []byte) ([]byte, error) {
	if size > maxBytes {
		return nil, fmt.Errorf("ELF virtual range exceeds metadata safety limit")
	}
	for _, program := range file.Progs {
		if program.Type != elf.PT_LOAD || address < program.Vaddr || size > program.Filesz ||
			address-program.Vaddr > program.Filesz-size {
			continue
		}
		if mapping != nil {
			delta := address - program.Vaddr
			if program.Off > uint64(len(mapping)) || program.Filesz > uint64(len(mapping))-program.Off {
				return nil, fmt.Errorf("ELF load segment at %#x exceeds mapped file", program.Off)
			}
			start := program.Off + delta
			return mapping[start : start+size : start+size], nil
		}
		reader := program.Open()
		if _, err := reader.Seek(int64(address-program.Vaddr), io.SeekStart); err != nil {
			return nil, fmt.Errorf("seek ELF segment: %w", err)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, fmt.Errorf("read ELF segment: %w", err)
		}
		return data, nil
	}
	return nil, fmt.Errorf("virtual range %#x-%#x is not file-backed", address, address+size)
}

var errELFSymbolLimit = errors.New("ELF symbol resource limit exceeded")

// elfAddrToNameLimits applies across PC lookups for one ELF. Count all
// non-null table entries toward indexing, but charge only the names used
// by sampled PCs. Each string offset costs the larger of its raw and
// displayed lengths. These limits do not measure heap usage or RSS.
type elfAddrToNameLimits struct {
	maxMetadataBytes   uint64
	maxTableEntries    uint64
	maxTotalNameBytes  uint64
	maxSingleNameBytes uint64
}

// Allow for both symbol tables (383k entries and 9 MiB combined in a
// large Envoy build). String decompression also consumes metadata bytes.
// Limit individual names so one expansion cannot exhaust the entire pool.
func defaultELFAddrToNameLimits() elfAddrToNameLimits {
	return elfAddrToNameLimits{
		maxMetadataBytes:   16 << 20,
		maxTableEntries:    500_000,
		maxTotalNameBytes:  16 << 20,
		maxSingleNameBytes: 1 << 20,
	}
}

type elfSymbolTable struct {
	name string
	typ  elf.SectionType
}

type elfSymbolParseState struct {
	limits        elfAddrToNameLimits
	metadataBytes uint64
	symbolCount   uint64
	nameBytes     uint64
	indexes       map[elfSectionKey][]elfSymbolCandidate
	names         map[elfSectionKey]map[uint32]string
	nameReader    bufio.Reader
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

	matches := lookup(elfSymbolTable{
		name: "symtab",
		typ:  elf.SHT_SYMTAB,
	}, pcs)
	dynamic := elfSymbolTable{
		name: "dynsym",
		typ:  elf.SHT_DYNSYM,
	}
	if len(matches) == 0 {
		matches = lookup(dynamic, pcs)
	} else if len(matches) < len(pcs) {
		// Only a partial match needs a private slice of unresolved PCs.
		missing := slices.DeleteFunc(slices.Clone(pcs), func(pc uint64) bool { return matches[pc] != nil })
		if len(missing) > 0 {
			maps.Copy(matches, lookup(dynamic, missing))
		}
	}
	if len(parseErrors) > 0 {
		return matches, &elfBatchError{
			error: errors.Join(parseErrors...),
			byPC:  byPC,
		}
	}
	return matches, nil
}

func newELFSymbolParseState(limits elfAddrToNameLimits) *elfSymbolParseState {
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
	limit := state.limits.maxTableEntries
	remainingSymbols := limit - min(state.symbolCount, limit)
	if state.symbolCount > limit || symbolCount > remainingSymbols {
		return 0, 0, fmt.Errorf("%w: %d symbols exceed the remaining limit of %d", errELFSymbolLimit, symbolCount, remainingSymbols)
	}
	remainingMetadata := state.limits.maxMetadataBytes - state.metadataBytes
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
	chunkEntries := uint64(len(buffer)) / symbolSize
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
				// Fewer copies on large tables. Cap growth at the number of
				// functions the remaining records could still contribute.
				remaining := (section.Size - offset - position) / symbolSize
				capacity := min(max(chunkEntries, 4*uint64(cap(index))), uint64(len(index))+remaining)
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
	// Sparse tables should retain at most one chunk or twice the function count.
	if cap(index) > max(int(chunkEntries), 2*len(index)) {
		index = slices.Clone(index)
	}
	slices.SortStableFunc(index, func(a, b elfSymbolCandidate) int {
		return cmp.Compare(a.value, b.value)
	})
	return index, nil
}

func materializeELFSymbolCandidates(stringsSection *elf.Section, index []elfSymbolCandidate, pcs []uint64, state *elfSymbolParseState) (map[uint64]*symbol, uint64, map[uint32]string, error) {
	cachedNames := state.names[sectionKey(stringsSection)]
	var pendingNamesByOffset map[uint32]string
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
			if pendingNamesByOffset == nil {
				pendingNamesByOffset = make(map[uint32]string)
			}
			pendingNamesByOffset[matched.nameOffset] = name
			nameBytes += charge
		}
		if name != "" {
			result[pc] = &symbol{
				Addr: matched.value,
				Size: matched.size,
				Name: name,
			}
		}
	}
	if len(nameErrors) > 0 {
		return result, nameBytes, pendingNamesByOffset, &elfBatchError{
			error: errors.Join(nameErrors...),
			byPC:  byPC,
		}
	}
	return result, nameBytes, pendingNamesByOffset, nil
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

var errELFTotalNameBudget = errors.New("batch exceeds remaining ELF name bytes")

func (state *elfSymbolParseState) resolveCandidateName(
	stringsSection *elf.Section, nameOffset uint32, nameBytes uint64,
) (string, uint64, error) {
	reader := stringsSection.Open()
	if uint64(nameOffset) >= stringsSection.Size {
		return "", 0, fmt.Errorf("symbol name offset %d exceeds string table size %d", nameOffset, stringsSection.Size)
	}
	remainingNameBytes := state.limits.maxTotalNameBytes - state.nameBytes - nameBytes
	if isCompressedELFSection(stringsSection) {
		remainingWork := state.limits.maxMetadataBytes - state.metadataBytes
		if stringsSection.Size > remainingWork {
			return "", 0, fmt.Errorf("%w: expanded string table exceeds the remaining %d-byte metadata budget", errELFSymbolLimit, remainingWork)
		}
		// Charge before seeking: decoder read-ahead consumes work even when
		// the name read fails, so this charge is not rolled back.
		state.metadataBytes += stringsSection.Size
	}
	limit := state.limits.maxSingleNameBytes
	batchLimited := limit == 0 || remainingNameBytes < limit
	if batchLimited {
		limit = remainingNameBytes
	}
	raw, err := state.readELFSymbolName(reader, stringsSection.Size, nameOffset, limit)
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

func (state *elfSymbolParseState) readELFSymbolName(reader io.ReadSeeker, size uint64, offset uint32, limit uint64) (string, error) {
	if limit >= math.MaxInt64 {
		return "", fmt.Errorf("%w: symbol name limit is too large", errELFSymbolLimit)
	}
	if _, err := reader.Seek(int64(offset), io.SeekStart); err != nil {
		return "", fmt.Errorf("seek symbol name at offset %d: %w", offset, err)
	}
	available := size - uint64(offset)
	readLimit := min(available, limit+1)
	state.nameReader.Reset(io.LimitReader(reader, int64(readLimit)))
	name, err := state.nameReader.ReadString(0)
	state.nameReader.Reset(nil) // Keep the buffer, release the section reader.
	if name != "" && name[len(name)-1] == 0 {
		return name[:len(name)-1], nil
	}
	if uint64(len(name)) > limit {
		return "", fmt.Errorf("%w: symbol name at offset %d exceeds the %d-byte limit", errELFSymbolLimit, offset, limit)
	}
	return "", fmt.Errorf("symbol name at offset %d is not NUL-terminated: %w", offset, err)
}

func sectionKey(section *elf.Section) elfSectionKey {
	return elfSectionKey{
		typ:    section.Type,
		offset: section.Offset,
		size:   section.Size,
	}
}

// demangleSymbolName keeps the original name if the display name would be truncated.
func demangleSymbolName(name string, limit uint64) string {
	// A name at the demangler's power-of-two limit may be truncated.
	power := min(30, max(1, bits.Len64(limit)))
	display := demangle.Filter(name, demangle.NoRust, demangle.MaxLength(power))
	if uint64(len(display)) > limit || len(display) >= 1<<power {
		return name
	}
	return display
}
