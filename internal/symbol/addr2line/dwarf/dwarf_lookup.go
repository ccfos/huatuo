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

package dwarf

import (
	"cmp"
	"debug/dwarf"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxCompileUnitSize = uint64(64) << 20
	maxLineTableSize   = uint64(64) << 20
	maxSourcePathSize  = 4 << 10
)

var errConflictingSourcePositions = errors.New("addr2line: conflicting source positions")

// Resolve looks up a link-time PC.
func (r *Reader) Resolve(pc uint64) (addr2line.SourceLineResult, error) {
	if r.closedErr != nil {
		return addr2line.SourceLineResult{}, r.closedErr
	}
	var candidates [maxCompileUnitCandidates]uint64
	unitOffsets, err := r.units.find(pc, &candidates)
	if err != nil {
		return addr2line.SourceLineResult{}, err
	}
	var selected addr2line.SourceLineResult
	var position types.ProfileFrame
	var firstErr error
	var matches int
	var budget queryBudget
	for _, unitOffset := range unitOffsets {
		result, err := r.resolveUnit(unitOffset, pc, &budget)
		switch {
		case r.closedErr != nil:
			return addr2line.SourceLineResult{}, r.closedErr
		case errors.Is(err, errConflictingSourcePositions):
			return addr2line.SourceLineResult{}, err
		case err != nil:
			if firstErr == nil && !errors.Is(err, addr2line.ErrSourceLineNotFound) {
				firstErr = err
			}
			continue
		case firstErr == nil && result.Fallback != nil && !errors.Is(result.Fallback, addr2line.ErrNoInlineInfo):
			firstErr = result.Fallback
		}
		// Ambiguous attribution can only retain an independent file and line.
		if line := result.Frames[0]; line.File != "" {
			line.Name = ""
			if position.File != "" && line != position {
				return addr2line.SourceLineResult{}, fmt.Errorf("%w for pc %#x", errConflictingSourcePositions, pc)
			}
			position = line
		}
		matches++
		selected = result
	}
	if matches > 1 {
		firstErr = errors.Join(firstErr, fmt.Errorf("addr2line: multiple compile units describe pc %#x", pc))
	}
	if firstErr != nil {
		if position.File == "" {
			return addr2line.SourceLineResult{}, firstErr
		}
		return addr2line.SourceLineResult{Frames: []types.ProfileFrame{position}, Fallback: firstErr}, nil
	}
	if matches == 0 {
		return addr2line.SourceLineResult{}, fmt.Errorf("addr2line: pc %#x: %w", pc, addr2line.ErrSourceLineNotFound)
	}
	return selected, nil
}

func (r *Reader) prepareUnit(offset uint64) (*compileUnit, error) {
	info, err := r.readSection(".debug_info")
	if err != nil {
		return nil, err
	}
	unit, err := dwarfUnitAt(info, offset, maxCompileUnitSize)
	if err != nil {
		return nil, err
	}
	abbrevOffset := unit.fields.fixed(unit.offsetSize)
	addrSize := int(unit.fields.fixed(1))
	if unit.fields.err != nil {
		return nil, unit.fields.err
	}
	if addrSize != 4 && addrSize != 8 {
		return nil, fmt.Errorf("unsupported CU address width %d", addrSize)
	}
	abbrev, err := r.readSection(".debug_abbrev")
	if err != nil {
		return nil, err
	}
	str, err := r.readSection(".debug_str")
	if err != nil && !errors.Is(err, errDWARFSectionNotFound) {
		return nil, err
	}
	if abbrevOffset >= uint64(len(abbrev)) {
		return nil, errors.New("addr2line: CU abbreviation offset outside section")
	}
	codes, err := readAbbreviations(abbrev[abbrevOffset:])
	if err != nil {
		return nil, err
	}
	return &compileUnit{
		reader: r, offset: offset, info: unit.data, str: str, abbrev: abbrev, codes: codes,
		addrSize: addrSize, offsetSize: unit.offsetSize, version: unit.version,
		body: len(unit.data) - len(unit.fields.data),
	}, nil
}

func (r *Reader) resolveUnit(unitOffset, pc uint64, b *queryBudget) (addr2line.SourceLineResult, error) {
	u, err := r.prepareUnit(unitOffset)
	if err != nil {
		return addr2line.SourceLineResult{}, fmt.Errorf("addr2line: prepare CU %#x: %w", unitOffset, err)
	}
	c := inputCursor{data: u.info[u.body:]}
	var root codeDIE
	if err := u.readDIE(&c, b, &root); err != nil {
		return addr2line.SourceLineResult{}, err
	}
	if root.code == nil || root.code.tag != dwarf.TagCompileUnit {
		return addr2line.SourceLineResult{}, fmt.Errorf("addr2line: offset %#x is not a compile unit", unitOffset)
	}
	location, files, lineErr := u.sourcePosition(&root, pc, b)
	if !r.expandInline {
		if lineErr != nil {
			return addr2line.SourceLineResult{}, lineErr
		}
		return addr2line.SourceLineResult{Frames: []types.ProfileFrame{location}}, nil
	}
	if lineErr != nil && !errors.Is(lineErr, addr2line.ErrSourceLineNotFound) {
		return addr2line.SourceLineResult{}, lineErr
	}
	frames, err := u.inlineFrames(c, &root, pc, location, files, b)
	if err != nil {
		if lineErr == nil {
			return addr2line.SourceLineResult{Frames: []types.ProfileFrame{location}, Fallback: err}, nil
		}
		if errors.Is(err, addr2line.ErrNoInlineInfo) {
			return addr2line.SourceLineResult{}, lineErr
		}
		return addr2line.SourceLineResult{}, err
	}
	for _, frame := range frames {
		if frame != (types.ProfileFrame{}) {
			return addr2line.SourceLineResult{Frames: frames, FullChain: true}, nil
		}
	}
	return addr2line.SourceLineResult{}, addr2line.ErrSourceLineNotFound
}

// Source positions and name attribution are independent. Retain the file table
// for inline call sites even when the innermost PC has no row of its own.
func (u *compileUnit) sourcePosition(root *codeDIE, pc uint64, budget *queryBudget) (types.ProfileFrame, *lineFiles, error) {
	if root.stmt.form == 0 {
		return types.ProfileFrame{}, nil, addr2line.ErrSourceLineNotFound
	}
	if !root.stmt.sectionOffset() {
		return types.ProfileFrame{}, nil, errors.New("addr2line: invalid DW_AT_stmt_list encoding")
	}
	lineData, err := u.reader.readSection(".debug_line")
	if errors.Is(err, errDWARFSectionNotFound) {
		return types.ProfileFrame{}, nil, addr2line.ErrSourceLineNotFound
	}
	if err != nil {
		return types.ProfileFrame{}, nil, err
	}
	table, err := dwarfUnitAt(lineData, root.stmt.n, maxLineTableSize)
	if err != nil {
		return types.ProfileFrame{}, nil, err
	}
	compDir := string(root.compDir)
	idx, err := u.indexLines(&table, compDir, budget)
	if err != nil {
		return types.ProfileFrame{}, nil, fmt.Errorf("addr2line: validate line program in CU %#x: %w", u.offset, err)
	}
	if idx != nil {
		location, err := idx.lookup(table.data, pc)
		return location, &idx.lineFiles, err
	}
	// Use the standard reader for dynamic file tables, DOS paths, or
	// programs whose number of disjoint ranges exceeds the index bound.
	data, err := dwarf.New(u.abbrev, nil, nil, u.info, lineData, nil, nil, u.str)
	if err != nil {
		return types.ProfileFrame{}, nil, fmt.Errorf("addr2line: decode CU %#x: %w", u.offset, err)
	}
	unit := dwarf.Entry{Offset: dwarf.Offset(root.offset), Tag: dwarf.TagCompileUnit, Field: []dwarf.Field{
		{Attr: dwarf.AttrStmtList, Val: int64(root.stmt.n)}, {Attr: dwarf.AttrCompDir, Val: compDir},
	}}
	lines, err := data.LineReader(&unit)
	if err != nil {
		return types.ProfileFrame{}, nil, fmt.Errorf("addr2line: read line program in CU %#x: %w", u.offset, err)
	}
	location, err := lookupStandardLine(lines, u.offset, pc)
	return location, &lineFiles{standard: lines.Files()}, err
}

func lookupStandardLine(lines *dwarf.LineReader, unitOffset, pc uint64) (types.ProfileFrame, error) {
	// Linkers can place separate sequences in a CU in any address order.
	// Each row covers the half-open interval up to the next row in its own sequence.
	var match types.ProfileFrame
	next := dwarf.LineEntry{EndSequence: true}
	for {
		previous := next
		err := lines.Next(&next)
		if errors.Is(err, io.EOF) {
			if !previous.EndSequence {
				return types.ProfileFrame{}, fmt.Errorf("addr2line: unterminated line sequence in CU %#x", unitOffset)
			}
			break
		}
		if err != nil {
			return types.ProfileFrame{}, fmt.Errorf("addr2line: read line for pc %#x in CU %#x: %w", pc, unitOffset, err)
		}
		if previous.EndSequence {
			continue
		}
		if next.Address < previous.Address {
			return types.ProfileFrame{}, fmt.Errorf("addr2line: decreasing address within line sequence in CU %#x", unitOffset)
		}
		if pc < previous.Address || pc >= next.Address || previous.File == nil || previous.File.Name == "" || previous.Line <= 0 {
			continue
		}
		candidate := types.ProfileFrame{File: previous.File.Name, Line: int64(previous.Line)}
		if match.File != "" && match != candidate {
			return types.ProfileFrame{}, fmt.Errorf("%w for pc %#x in CU %#x", errConflictingSourcePositions, pc, unitOffset)
		}
		match = candidate
	}
	if match.File == "" {
		return types.ProfileFrame{}, addr2line.ErrSourceLineNotFound
	}
	if len(match.File) > maxSourcePathSize {
		return types.ProfileFrame{}, fmt.Errorf("addr2line: source path length %d exceeds limit %d", len(match.File), maxSourcePathSize)
	}
	return match, nil
}

const (
	maxCompileUnits          = 262_144
	maxCompileUnitRanges     = 1_048_576
	maxCompileUnitCandidates = 64
)

type compileUnitRange struct {
	low        uint64
	high       uint64
	unitOffset uint64
}

type compileUnitIndex struct {
	ranges        []compileUnitRange
	prefixMaxHigh []uint64
}

func buildCompileUnitIndex(source *Reader) (compileUnitIndex, error) {
	data, err := source.readSection(".debug_aranges")
	if err != nil {
		if errors.Is(err, errDWARFSectionNotFound) {
			return compileUnitIndex{}, fmt.Errorf("addr2line: .debug_aranges is required: %w", err)
		}
		return compileUnitIndex{}, err
	}
	ranges, err := parseDebugAranges(data)
	if err != nil {
		return compileUnitIndex{}, err
	}
	_, infoSize, _, err := source.sectionLayout(".debug_info")
	if err != nil {
		return compileUnitIndex{}, err
	}

	for _, unitRange := range ranges {
		if unitRange.unitOffset >= infoSize {
			return compileUnitIndex{}, fmt.Errorf("addr2line: compile unit offset %#x exceeds .debug_info size %#x",
				unitRange.unitOffset, infoSize)
		}
	}

	slices.SortFunc(ranges, func(a, b compileUnitRange) int {
		return cmp.Or(cmp.Compare(a.low, b.low), cmp.Compare(a.high, b.high), cmp.Compare(a.unitOffset, b.unitOffset))
	})
	ranges = slices.Compact(ranges)
	if len(ranges)*2 < cap(ranges) {
		ranges = slices.Clone(ranges)
	}

	index := compileUnitIndex{ranges: ranges, prefixMaxHigh: make([]uint64, len(ranges))}
	var maxHigh uint64
	for i, unitRange := range ranges {
		maxHigh = max(maxHigh, unitRange.high)
		index.prefixMaxHigh[i] = maxHigh
	}
	return index, nil
}

func (i *compileUnitIndex) find(pc uint64, candidates *[maxCompileUnitCandidates]uint64) ([]uint64, error) {
	end := sort.Search(len(i.ranges), func(j int) bool { return i.ranges[j].low > pc })
	// Scan only ranges starting at or before pc. Fill backwards so overlapping
	// ranges keep the last hit per CU in index order.
	start := len(candidates)
	for j := end - 1; j >= 0 && i.prefixMaxHigh[j] > pc; j-- {
		r := i.ranges[j]
		if pc >= r.high || slices.Contains(candidates[start:], r.unitOffset) {
			continue
		}
		if start == 0 {
			return nil, fmt.Errorf("addr2line: pc %#x matches more than %d compile units", pc, maxCompileUnitCandidates)
		}
		start--
		candidates[start] = r.unitOffset
	}
	return candidates[start:], nil
}

func parseDebugAranges(data []byte) ([]compileUnitRange, error) {
	ranges := make([]compileUnitRange, 0, min(len(data)/16, maxCompileUnitRanges))
	units := make(map[uint64]struct{}, min(len(data)/32, maxCompileUnits))
	for offset := 0; offset < len(data); {
		set, err := dwarfUnitAt(data, uint64(offset), maxArangesSectionSize)
		if err != nil {
			return nil, fmt.Errorf("addr2line: parse aranges set at %#x: %w", offset, err)
		}
		c := set.fields
		unitOffset := c.fixed(set.offsetSize)
		addrSize, segmentSize := int(c.fixed(1)), c.fixed(1)
		if c.err != nil || set.version != 2 || (addrSize != 4 && addrSize != 8) || segmentSize != 0 {
			return nil, fmt.Errorf("addr2line: invalid aranges header at %#x (version %d, address size %d, segment size %d)", offset, set.version, addrSize, segmentSize)
		}
		if _, seen := units[unitOffset]; !seen {
			if len(units) >= maxCompileUnits {
				return nil, fmt.Errorf("addr2line: compile unit count exceeds limit %d", maxCompileUnits)
			}
			units[unitOffset] = struct{}{}
		}

		// Tuples are aligned relative to the beginning of this set, including its length.
		tupleSize := 2 * addrSize
		headerBytes := len(set.data) - len(c.data)
		padding := (tupleSize - headerBytes%tupleSize) % tupleSize
		c.take(uint64(padding))
		if c.err != nil || len(c.data)%tupleSize != 0 {
			return nil, fmt.Errorf("addr2line: truncated aranges padding or tuple at %#x", offset)
		}
		for {
			if len(c.data) == 0 {
				return nil, fmt.Errorf("addr2line: aranges set at %#x has no terminator", offset)
			}
			low, length := c.fixed(addrSize), c.fixed(addrSize)
			if low == 0 && length == 0 {
				if len(c.data) != 0 {
					return nil, fmt.Errorf("addr2line: aranges set at %#x has data after its terminator", offset)
				}
				break
			}
			if length == 0 || length > ^uint64(0)-low {
				return nil, fmt.Errorf("addr2line: invalid aranges range [%#x,+%#x) in set at %#x", low, length, offset)
			}
			if len(ranges) >= maxCompileUnitRanges {
				return nil, fmt.Errorf("addr2line: compile unit range count exceeds limit %d", maxCompileUnitRanges)
			}
			ranges = append(ranges, compileUnitRange{low: low, high: low + length, unitOffset: unitOffset})
		}
		offset += len(set.data)
	}
	if len(ranges) == 0 {
		return nil, errors.New("addr2line: .debug_aranges contains no address ranges")
	}
	return ranges, nil
}
