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
	"debug/dwarf"
	"errors"
	"fmt"
	"math"
	"path"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxLineDirectories  = 4096
	maxLineFiles        = 16384
	maxLineInstructions = 1 << 20
	maxLinePathBytes    = 8 << 20
)

// Keep file offsets into the mapped header. Most CUs list hundreds of
// included files but only a handful of paths are needed for a single PC.
type lineFiles struct {
	header      []byte
	directories []lineDirectory
	offsets     []uint32
	standard    []*dwarf.LineFile
}

type lineDirectory struct {
	name      string
	pathBytes int // upper bound before path normalization
}

func (f *lineFiles) name(index uint64) string {
	if index == 0 {
		return ""
	}
	if f.standard != nil {
		if index >= uint64(len(f.standard)) || f.standard[index] == nil {
			return ""
		}
		return f.standard[index].Name
	}
	if index > uint64(len(f.offsets)) {
		return ""
	}
	c := inputCursor{data: f.header[f.offsets[index-1]:]}
	file := c.cstring()
	dir := c.uleb()
	if c.err != nil || len(file) == 0 || dir >= uint64(len(f.directories)) {
		return ""
	}
	return joinLinePath(f.directories[dir].name, file)
}

func joinLinePath(dir string, file []byte) string {
	if dir == "" || file[0] == '/' {
		return string(file)
	}
	return path.Join(dir, string(file))
}

// debug/dwarf also understands drive letters and UNC paths. Delegate
// those tables instead of reproducing its platform-specific joining rules.
func nonUnixPath(name []byte) bool {
	if len(name) < 2 {
		return len(name) == 1 && name[0] == '\\'
	}
	return name[0] == '\\' || name[1] == ':' || (name[0] == '/' && (name[1] == '/' || name[1] == '\\'))
}

type lineProgram struct {
	*lineIndex
	budget *queryBudget

	lineState
	emit, end   bool
	useStandard bool
}

// A block starts immediately after a row, with the registers needed to
// resume decoding. Addresses are ordered only within a sequence.
type lineState struct {
	address uint64
	line    int64
	offset  uint32
	file    uint16
	opIndex uint8
}

type lineBlock struct {
	lineState
	end uint64
}

// One index per compilation unit. All borrowed slices expire with the
// reader's section mappings. No query budget or cursor survives a lookup.
type lineIndex struct {
	lineFiles
	blocks                  []lineBlock
	instructions, pathBytes int
	addrSize                int
	minInsn, maxOps         uint64
	lineBase                int64
	lineRange               int
	operands                []byte
}

const (
	rowsPerBlock      = 128
	maxLineBlocks     = 4096
	maxIndexBytes     = 4 << 20 // per open image
	maxTaskIndexBytes = 8 << 20
)

func (u *compileUnit) indexLines(table *dwarfUnit, compDir string, budget *queryBudget) (*lineIndex, error) {
	r := u.reader
	// Charge even on a hit. With less headroom, run the validator to
	// fail at the same instruction as an uncached multi-CU lookup.
	if idx := r.lineIndexes[u.offset]; idx != nil &&
		idx.instructions <= maxLineInstructions-budget.instructions &&
		idx.pathBytes <= maxLinePathBytes-budget.pathBytes {
		budget.instructions += idx.instructions
		budget.pathBytes += idx.pathBytes
		return idx, nil
	}
	c := table.fields
	header := c.take(c.fixed(table.offsetSize))
	if c.err != nil {
		return nil, c.err
	}
	startInstructions, startBytes := budget.instructions, budget.pathBytes
	idx := &lineIndex{addrSize: u.addrSize}
	idx.header = header
	p := lineProgram{lineIndex: idx, budget: budget}
	if err := p.readHeader(&inputCursor{data: header}, table.version, compDir); err != nil {
		return nil, fmt.Errorf("DWARF line header: %w", err)
	}
	if err := p.scan(c, len(table.data)); err != nil {
		return nil, err
	}
	if p.useStandard || len(idx.blocks) > maxLineBlocks {
		return nil, nil
	}
	idx.instructions = budget.instructions - startInstructions
	idx.pathBytes = budget.pathBytes - startBytes
	// Charge slice capacity, owned names, and a conservative allowance
	// for the index and its map entry. Excess tables remain queryable.
	size := 320 + cap(idx.blocks)*32 + cap(idx.offsets)*4 + cap(idx.directories)*24
	for _, dir := range idx.directories {
		size += len(dir.name)
	}
	if size <= maxIndexBytes-r.indexBytes && size <= maxTaskIndexBytes-r.budget.indexBytes {
		if r.lineIndexes == nil {
			r.lineIndexes = make(map[uint64]*lineIndex)
		}
		r.lineIndexes[u.offset] = idx
		r.indexBytes += size
		r.budget.indexBytes += size
	}
	return idx, nil
}

func (p *lineProgram) scan(c inputCursor, size int) error {
	p.lineState = lineState{line: 1, file: 1}
	var block lineBlock
	var prev uint64
	rows := 0
	for len(c.data) != 0 {
		if p.budget.instructions >= maxLineInstructions {
			return errors.New("DWARF line program instruction budget exceeded")
		}
		p.budget.instructions++
		offset := size - len(c.data)
		if err := p.readInstruction(&c); err != nil {
			return fmt.Errorf("DWARF line program offset %#x: %w", offset, err)
		}
		if !p.emit {
			continue
		}
		if rows != 0 && p.address < prev {
			return errors.New("decreasing address within line sequence")
		}
		if rows == rowsPerBlock || p.end {
			if rows != 0 && p.address > block.address && len(p.blocks) <= maxLineBlocks {
				block.end = p.address
				p.blocks = append(p.blocks, block)
			}
			rows = 0
		}
		if p.end {
			p.lineState = lineState{line: 1, file: 1}
			continue
		}
		if rows == 0 {
			block.lineState = p.lineState
			block.offset = uint32(size - len(c.data))
		}
		rows++
		prev = p.address
	}
	if rows != 0 {
		return errors.New("unterminated line sequence")
	}
	return nil
}

// A CU can contain overlapping sequences in any order. Check every
// covering block, including ones after the first match.
func (idx *lineIndex) lookup(data []byte, pc uint64) (types.ProfileFrame, error) {
	var match types.ProfileFrame
	remaining := idx.instructions
	for i := range idx.blocks {
		block := &idx.blocks[i]
		if pc < block.address || pc >= block.end {
			continue
		}
		p := lineProgram{lineIndex: idx, lineState: block.lineState}
		if uint64(block.offset) >= uint64(len(data)) {
			return types.ProfileFrame{}, errors.New("DWARF line block outside table")
		}
		c := inputCursor{data: data[block.offset:]}
		row := p.lineState
		for {
			// Indexed blocks are disjoint in the instruction stream. They
			// cannot consume more instructions than the original program.
			if remaining == 0 {
				return types.ProfileFrame{}, errors.New("DWARF line replay exceeds validated program")
			}
			remaining--
			if err := p.readInstruction(&c); err != nil {
				return types.ProfileFrame{}, err
			}
			if !p.emit {
				continue
			}
			if p.address > pc {
				break
			}
			if p.end || p.address < row.address {
				return types.ProfileFrame{}, errors.New("DWARF line block changed after validation")
			}
			row = p.lineState
		}
		if row.line <= 0 || row.file == 0 {
			continue
		}
		candidate := types.ProfileFrame{File: idx.name(uint64(row.file)), Line: row.line}
		if candidate.File == "" {
			continue
		}
		if match.File != "" && match != candidate {
			return types.ProfileFrame{}, fmt.Errorf("%w for pc %#x", errConflictingSourcePositions, pc)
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

func (p *lineProgram) readHeader(c *inputCursor, version uint8, compDir string) error {
	p.minInsn = c.fixed(1)
	p.maxOps = 1
	if version == 4 {
		p.maxOps = c.fixed(1)
	}
	c.fixed(1) // default_is_stmt
	p.lineBase = int64(int8(c.fixed(1)))
	p.lineRange = int(c.fixed(1))
	opcodeBase := c.fixed(1)
	if c.err != nil {
		return c.err
	}
	if p.minInsn == 0 || p.maxOps == 0 || p.lineRange == 0 || opcodeBase == 0 {
		return errors.New("invalid zero line machine parameter")
	}
	p.operands = c.take(opcodeBase - 1)
	if c.err != nil {
		return c.err
	}
	if len(compDir) > maxSourcePathSize || len(compDir) > maxLinePathBytes-p.budget.pathBytes {
		return errors.New("compilation directory exceeds DWARF path budget")
	}
	p.budget.pathBytes += len(compDir)
	// Match the standard reader's operand counts for known opcodes.
	// DW_LNS_set_column and DW_LNS_fixed_advance_pc have no enforced count.
	for i, n := range [...]int{0, 1, 1, 1, -1, 0, 0, 0, -1, 0, 0, 1} {
		if i < len(p.operands) && n >= 0 && int(p.operands[i]) != n {
			return fmt.Errorf("invalid operand count for line opcode %d", i+1)
		}
	}
	p.useStandard = nonUnixPath([]byte(compDir))
	p.directories = []lineDirectory{{compDir, len(compDir)}}
	// Both lists end with an empty string. A malformed name also ends the
	// scan, with the decode error retained by the cursor.
	for name := c.cstring(); len(name) != 0; name = c.cstring() {
		if len(p.directories) >= maxLineDirectories {
			return errors.New("too many DWARF line directories")
		}
		length, err := p.chargePath(name, len(compDir))
		if err != nil {
			return err
		}
		p.directories = append(p.directories, lineDirectory{joinLinePath(compDir, name), length})
	}
	for name := c.cstring(); len(name) != 0; name = c.cstring() {
		if err := p.readFile(c, name); err != nil {
			return err
		}
	}
	return c.err
}

// debug/dwarf copies the raw name and may join it to its directory. Count
// the encoded name and possible normalization copies. Go 1.24 path.Join
// builds a byte buffer and string; Clean can build another pair.
func (p *lineProgram) chargePath(name []byte, directoryLen int) (int, error) {
	p.useStandard = p.useStandard || nonUnixPath(name)
	joined := len(name)
	charge := joined
	if len(name) > 1 && (name[0] == '/' || name[0] == '\\') && (name[1] == '/' || name[1] == '\\') {
		// debug/dwarf normalizes separators when checking a UNC drive.
		charge += len(name)
	}
	if directoryLen != 0 && name[0] != '/' {
		joined += directoryLen + 1
		charge += 4 * joined
	}
	if joined > maxSourcePathSize || charge > maxLinePathBytes-p.budget.pathBytes {
		return 0, errors.New("DWARF line path budget exceeded")
	}
	p.budget.pathBytes += charge
	return joined, nil
}

func (p *lineProgram) readFile(c *inputCursor, name []byte) error {
	// Only static entries are referenced by their header offsets.
	var offset uint32
	if !p.useStandard {
		offset = uint32(len(p.header) - len(c.data) - len(name) - 1)
	}
	dir := c.uleb()
	c.uleb() // modification time
	length := c.uleb()
	if c.err != nil {
		return c.err
	}
	if len(name) == 0 || dir >= uint64(len(p.directories)) || length > math.MaxInt {
		return errors.New("invalid DWARF line file entry")
	}
	if len(p.offsets) >= maxLineFiles {
		return errors.New("too many DWARF line files")
	}
	if _, err := p.chargePath(name, p.directories[dir].pathBytes); err != nil {
		return err
	}
	p.offsets = append(p.offsets, offset)
	return nil
}

func (p *lineProgram) readInstruction(c *inputCursor) error {
	p.emit, p.end = false, false
	if len(c.data) == 0 {
		return errors.New("truncated DWARF line program")
	}
	op := int(c.data[0])
	c.data = c.data[1:]
	opcodeBase := len(p.operands) + 1
	if op >= opcodeBase {
		p.emit = true
		adjusted := op - opcodeBase
		if err := p.advancePC(uint64(adjusted / p.lineRange)); err != nil {
			return err
		}
		return p.advanceLine(p.lineBase + int64(adjusted%p.lineRange))
	}
	var err error
	switch op {
	case 0:
		payload := inputCursor{data: c.take(c.uleb())}
		if c.err != nil {
			return c.err
		}
		return p.extendedInstruction(&payload)
	case 1: // DW_LNS_copy
		p.emit = true
	case 6, 7, 10, 11: // Flags.
	case 2: // DW_LNS_advance_pc
		err = p.advancePC(c.uleb())
	case 3: // DW_LNS_advance_line
		err = p.advanceLine(c.sleb())
	case 4: // DW_LNS_set_file
		index := c.uleb()
		if index > uint64(len(p.offsets)) {
			return fmt.Errorf("invalid DWARF line file index %d", index)
		}
		p.file = uint16(index)
	case 5, 12: // DW_LNS_set_column, DW_LNS_set_isa
		if c.uleb() > math.MaxInt {
			return errors.New("DWARF line register operand overflows int")
		}
	case 8: // DW_LNS_const_add_pc
		return p.advancePC(uint64((255 - opcodeBase) / p.lineRange))
	case 9: // DW_LNS_fixed_advance_pc
		err = p.addAddress(c.fixed(2))
	default:
		for range p.operands[op-1] {
			c.uleb()
		}
	}
	if err != nil {
		return err
	}
	return c.err
}

func (p *lineProgram) extendedInstruction(c *inputCursor) error {
	switch c.fixed(1) {
	case 1: // DW_LNE_end_sequence
		p.emit, p.end = true, true
	case 2: // DW_LNE_set_address
		p.address = c.fixed(p.addrSize)
	case 3: // DW_LNE_define_file
		if p.budget == nil {
			return errors.New("unexpected file definition during indexed line lookup")
		}
		p.useStandard = true
		name := c.cstring()
		if err := p.readFile(c, name); err != nil {
			return err
		}
	case 4: // DW_LNE_set_discriminator
		if c.uleb() > math.MaxInt {
			return errors.New("DWARF line discriminator overflows int")
		}
	default:
		// Unrecognized extended opcodes are skipped by their declared length.
		return c.err
	}
	if c.err != nil {
		return c.err
	}
	if len(c.data) != 0 {
		return errors.New("DWARF extended line opcode length mismatch")
	}
	return nil
}

func (p *lineProgram) advancePC(delta uint64) error {
	// LineReader advances OpIndex and multiplies the step as signed ints.
	if p.maxOps == 1 && p.minInsn == 1 && delta <= math.MaxInt {
		return p.addAddress(delta)
	}
	if delta > math.MaxInt-uint64(p.opIndex) {
		return errors.New("DWARF line operation index overflows int")
	}
	index := uint64(p.opIndex) + delta
	steps := index / p.maxOps
	if steps > math.MaxInt/p.minInsn {
		return errors.New("DWARF line instruction step overflows int")
	}
	p.opIndex = uint8(index % p.maxOps)
	return p.addAddress(steps * p.minInsn)
}

func (p *lineProgram) addAddress(delta uint64) error {
	limit := uint64(math.MaxUint64)
	if p.addrSize == 4 {
		limit = math.MaxUint32
	}
	if delta > limit-p.address {
		return errors.New("DWARF line address overflow")
	}
	p.address += delta
	return nil
}

func (p *lineProgram) advanceLine(delta int64) error {
	if (delta > 0 && p.line > math.MaxInt-delta) || (delta < 0 && p.line < math.MinInt-delta) {
		return errors.New("DWARF source line number overflow")
	}
	p.line += delta
	return nil
}
