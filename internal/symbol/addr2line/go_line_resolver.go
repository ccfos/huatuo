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

package addr2line

import (
	"bytes"
	"context"
	"debug/gosym"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"sort"

	"github.com/ccfos/huatuo/pkg/types"
)

const (
	// MaxGoNameBytes bounds each function name and file path decoded from pclntab.
	MaxGoNameBytes = 4 << 10
	// Limit the work a single PC can demand from a malformed line program.
	maxGoPCSteps = 1 << 16
)

// ErrOutsideGoText marks a PC outside the pclntab function range. Native
// code in the same ELF may have DWARF even when Go cannot describe it.
var ErrOutsideGoText = fmt.Errorf("PC outside Go function table: %w", ErrSourceLineNotFound)

// GoPCLN holds bounded views into one Go 1.16+ pclntab.
// The underlying bytes must remain immutable until Close.
type GoPCLN struct {
	mapping     ELFMapping
	order       binary.ByteOrder
	pcBase      uint64 // Zero for absolute PCs, runtime.text for relative entries.
	quantum     byte
	absolutePCs bool
	funcCount   int

	funcNames []byte
	cuTable   []byte
	files     []byte
	pcTable   []byte
	// Each index pair contains a function entry and its metadata offset.
	// The last entry gives the exclusive end PC without a metadata offset.
	funcTable     []byte
	funcFieldSize int
	anchors       map[string]int
}

// NewGoPCLN takes ownership of mapping even if loading the section later fails.
// A zero GoPCLN is ready to parse a detached copy.
func NewGoPCLN(mapping ELFMapping) *GoPCLN {
	return &GoPCLN{mapping: mapping}
}

// GoPCLNHeader describes the code range for ELF validation. Offsets are
// relative to runtime.text, or the first absolute PC on Go 1.16 and 1.17.
type GoPCLNHeader struct {
	TextStart   uint64
	PointerSize int
	FirstOffset uint64
	EndOffset   uint64
	FileCount   uint64
}

// ParseHeader checks Go 1.16+ table bounds without scanning function records.
// Call InitIndex with the verified text address before looking up PCs.
func (r *GoPCLN) ParseHeader(data []byte, order binary.ByteOrder) (GoPCLNHeader, error) {
	// Short names still require one check per record. Bound both counts
	// independently, leaving room above the 163k functions seen in pilot-discovery.
	const maxPCLNEntryCount = 1 << 18

	if r.funcTable != nil {
		return GoPCLNHeader{}, errors.New("Go pclntab already loaded")
	}
	if len(data) < 8 {
		return GoPCLNHeader{}, errors.New("Go pclntab header is truncated")
	}
	if order == nil {
		return GoPCLNHeader{}, errors.New("missing Go pclntab byte order")
	}

	const go116Magic = 0xfffffffa
	magic := order.Uint32(data)
	ptrSize := int(data[7])
	var namesWord, fieldSize int
	switch magic {
	case go116Magic:
		// Go 1.16 and 1.17 have no textStart word. Both index fields are uintptr.
		namesWord, fieldSize = 2, ptrSize
	case 0xfffffff0, 0xfffffff1: // Go 1.18+ uses 32-bit offsets on both pointer widths.
		namesWord, fieldSize = 3, 4
	default:
		return GoPCLNHeader{}, fmt.Errorf("unsupported Go pclntab magic %#x", magic)
	}

	if ptrSize != 4 && ptrSize != 8 {
		return GoPCLNHeader{}, fmt.Errorf("unsupported Go pclntab pointer size %d", ptrSize)
	}
	headerSize := 8 + (namesWord+5)*ptrSize
	if len(data) < headerSize || data[4] != 0 || data[5] != 0 ||
		(data[6] != 1 && data[6] != 2 && data[6] != 4) {
		return GoPCLNHeader{}, errors.New("invalid Go pclntab header")
	}

	word := func(index int) uint64 {
		return goUint(data[8+index*ptrSize:], order, ptrSize)
	}
	nfunc, nfile := word(0), word(1)
	if nfunc == 0 || nfunc > maxPCLNEntryCount || nfile > maxPCLNEntryCount {
		return GoPCLNHeader{}, fmt.Errorf("invalid Go pclntab counts: %d functions, %d files, limit %d each", nfunc, nfile, maxPCLNEntryCount)
	}

	funcNames, cuTable, fileTable := word(namesWord), word(namesWord+1), word(namesWord+2)
	pcTable, funcTableOffset := word(namesWord+3), word(namesWord+4)
	if funcNames < uint64(headerSize) || funcNames > cuTable || cuTable > fileTable ||
		fileTable > pcTable || pcTable > funcTableOffset || funcTableOffset > uint64(len(data)) {
		return GoPCLNHeader{}, errors.New("Go pclntab table offset is out of bounds")
	}
	funcTable := data[funcTableOffset:]
	if len(funcTable) < 16 || (2*nfunc+1)*uint64(fieldSize) > uint64(len(funcTable)) {
		return GoPCLNHeader{}, errors.New("Go pclntab function table is truncated")
	}

	first := goUint(funcTable, order, fieldSize)
	end := goUint(funcTable[2*int(nfunc)*fieldSize:], order, fieldSize)
	header := GoPCLNHeader{
		PointerSize: ptrSize,
		FileCount:   nfile,
	}
	if magic == go116Magic {
		// The ELF loader can verify the first linked PC even in a stripped PIE.
		if first == 0 || end <= first {
			return GoPCLNHeader{}, errors.New("invalid absolute Go function range")
		}
		header.TextStart = first
		header.EndOffset = end - first
	} else {
		header.TextStart = word(2)
		header.FirstOffset = first
		header.EndOffset = end
	}

	r.order = order
	r.quantum = data[6]
	r.absolutePCs = magic == go116Magic
	r.funcCount = int(nfunc)
	r.funcNames = data[funcNames:cuTable]
	r.cuTable = data[cuTable:fileTable]
	r.files = data[fileTable:pcTable]
	r.pcTable = data[pcTable:funcTableOffset]
	r.funcTable = funcTable
	r.funcFieldSize = fieldSize

	return header, nil
}

func goUint(data []byte, order binary.ByteOrder, size int) uint64 {
	if size == 4 {
		return uint64(order.Uint32(data))
	}
	return order.Uint64(data)
}

func (r *GoPCLN) funcEntry(i int) uint64 {
	return goUint(r.funcTable[2*i*r.funcFieldSize:], r.order, r.funcFieldSize)
}

// InitIndex sets the verified text base after checking index order. Function
// records, PC programs and strings remain untouched until a lookup hits them.
func (r *GoPCLN) InitIndex(textStart uint64) error {
	if r.funcTable == nil {
		return errors.New("invalid Go function index")
	}
	if r.absolutePCs {
		// The index already contains link-time PCs. Do not add the anchor again.
		textStart = 0
	}

	prev := r.funcEntry(0)
	for i := 1; i <= r.funcCount; i++ {
		next := r.funcEntry(i)
		if next <= prev {
			return fmt.Errorf("unordered Go function index at %d", i)
		}
		prev = next
	}
	if prev > math.MaxUint64-textStart {
		return errors.New("Go text range overflows")
	}

	r.pcBase = textStart
	return nil
}

func (r *GoPCLN) Close() error {
	*r = GoPCLN{mapping: r.mapping}
	return r.mapping.Close()
}

func (r *GoPCLN) findFuncIndex(pc uint64) int {
	offset := pc - r.pcBase
	if r.funcTable == nil || pc < r.pcBase ||
		offset < r.funcEntry(0) || offset >= r.funcEntry(r.funcCount) {
		return -1
	}
	return sort.Search(r.funcCount, func(i int) bool { return r.funcEntry(i+1) > offset })
}

func (r *GoPCLN) readFuncMetadata(i int) ([]byte, []byte, error) {
	width := r.funcFieldSize
	funcOffset := goUint(r.funcTable[(2*i+1)*width:], r.order, width)
	// After the entry PC, the eight fields through cuOffset are uint32 in
	// both layouts. Subtract the untrusted offset only after bounding it.
	indexSize := uint64((2*r.funcCount + 1) * width)
	tableSize := uint64(len(r.funcTable))
	if funcOffset < indexSize || funcOffset > tableSize || tableSize-funcOffset < uint64(width+32) {
		return nil, nil, fmt.Errorf("Go function %d record %#x out of bounds", i, funcOffset)
	}
	record := r.funcTable[funcOffset:]
	if goUint(record, r.order, width) != r.funcEntry(i) {
		return nil, nil, fmt.Errorf("Go function %d entry disagrees with index", i)
	}
	fields := record[width:]
	name, err := goString(r.funcNames, r.order.Uint32(fields))
	if err != nil {
		return nil, nil, fmt.Errorf("Go function %d name: %w", i, err)
	}
	return fields, name, nil
}

// ValidateNames checks function and file names in a copied pclntab.
// Each reference consumes the name length plus its terminating NUL, even
// when several functions share the same name offset.
func (r *GoPCLN) ValidateNames(ctx context.Context, fileCount, remainingNameScanBytes uint64, anchors []string) error {
	if len(anchors) > 0 {
		r.anchors = make(map[string]int, len(anchors))
		for _, name := range anchors {
			r.anchors[name] = -1
		}
	}
	for i := range r.funcCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, name, err := r.readFuncMetadata(i)
		if err != nil {
			return err
		}
		if uint64(len(name)+1) > remainingNameScanBytes {
			return fmt.Errorf("Go function %d name exceeds remaining scan budget of %d bytes", i, remainingNameScanBytes)
		}
		remainingNameScanBytes -= uint64(len(name) + 1)
		if index, ok := r.anchors[string(name)]; ok && index < 0 {
			r.anchors[string(name)] = i
		}
	}
	var offset uint32
	for i := range fileCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := goString(r.files, offset)
		if err != nil {
			return fmt.Errorf("Go file %d name: %w", i, err)
		}
		if uint64(len(name)+1) > remainingNameScanBytes {
			return fmt.Errorf("Go file %d name exceeds remaining scan budget of %d bytes", i, remainingNameScanBytes)
		}
		remainingNameScanBytes -= uint64(len(name) + 1)
		offset += uint32(len(name) + 1)
	}
	return ctx.Err()
}

// LookupFunc returns a runtime anchor selected during ValidateNames.
func (r *GoPCLN) LookupFunc(name string) *gosym.Func {
	if i, ok := r.anchors[name]; ok && i >= 0 {
		return r.newFuncSymbol(i, name)
	}
	return nil
}

// PCToFunc returns the name and address range of the function containing pc.
func (r *GoPCLN) PCToFunc(pc uint64) *gosym.Func {
	i := r.findFuncIndex(pc)
	if i < 0 {
		return nil
	}
	_, name, err := r.readFuncMetadata(i)
	if err != nil {
		return nil
	}
	return r.newFuncSymbol(i, string(name))
}

func (r *GoPCLN) newFuncSymbol(i int, name string) *gosym.Func {
	return &gosym.Func{
		Entry: r.pcBase + r.funcEntry(i),
		End:   r.pcBase + r.funcEntry(i+1),
		Sym:   &gosym.Sym{Name: name},
	}
}

func (r *GoPCLN) Resolve(pc uint64) (_ SourceLines, err error) {
	if r.funcTable == nil {
		return SourceLines{}, ErrClosed
	}
	if len(r.mapping) != 0 {
		defer r.mapping.RecoverReadFault(debug.SetPanicOnFault(true), &err)
	}
	i := r.findFuncIndex(pc)
	if i < 0 {
		return SourceLines{}, fmt.Errorf("Go pc %#x: %w", pc, ErrOutsideGoText)
	}
	fields, name, err := r.readFuncMetadata(i)
	if err != nil {
		return SourceLines{}, err
	}
	frame := types.ProfileFrame{Name: string(name)}
	pcOffset := pc - r.pcBase - r.funcEntry(i)
	file, line, err := r.sourcePosition(fields, pcOffset)
	if err != nil {
		return SourceLines{Frames: []types.ProfileFrame{frame}}, fmt.Errorf("Go pc %#x: %w", pc, err)
	}
	// A stripped binary may have a usable name only in pclntab.
	if file == "" || line <= 0 {
		var result SourceLines
		if frame.Name != "" {
			result.Frames = []types.ProfileFrame{frame}
		}
		return result, fmt.Errorf("Go pc %#x: pclntab has no reliable file and line: %w", pc, ErrSourceLineNotFound)
	}
	frame.File, frame.Line = file, int64(line)
	return SourceLines{
		Frames:   []types.ProfileFrame{frame},
		Fallback: ErrNoInlineInfo,
	}, nil
}

func (r *GoPCLN) sourcePosition(fields []byte, pcOffset uint64) (string, int, error) {
	index, err := r.decodePCValue(r.order.Uint32(fields[16:]), pcOffset)
	if err != nil || index < 0 {
		return "", 0, err
	}
	// File numbers are relative to the function's compilation unit.
	slot := 4 * (uint64(r.order.Uint32(fields[28:])) + uint64(index))
	if slot+4 > uint64(len(r.cuTable)) {
		return "", 0, errors.New("Go file index out of bounds")
	}
	off := r.order.Uint32(r.cuTable[slot:])
	if off == math.MaxUint32 {
		return "", 0, nil
	}
	file, err := goString(r.files, off)
	if err != nil {
		return "", 0, fmt.Errorf("Go file name: %w", err)
	}
	line, err := r.decodePCValue(r.order.Uint32(fields[20:]), pcOffset)
	return string(file), line, err
}

// PC programs alternate signed value deltas and unsigned instruction spans.
// Offset zero denotes a missing program (runtime.pcvalue). Reading from
// the start of the table can attribute unrelated lines to cgo stubs.
func (r *GoPCLN) decodePCValue(off uint32, pcOffset uint64) (int, error) {
	if off == 0 {
		return -1, nil
	}
	if uint64(off) >= uint64(len(r.pcTable)) {
		return 0, errors.New("Go PC table offset out of bounds")
	}
	data := r.pcTable[off:]
	value := int64(-1)
	for step := 0; step < maxGoPCSteps; step++ {
		change, n := binary.Varint(data)
		if n <= 0 || n > 5 || change < math.MinInt32 || change > math.MaxInt32 {
			return 0, errors.New("invalid Go PC value delta")
		}
		if step > 0 && change == 0 {
			return -1, nil
		}
		value += change
		data = data[n:]
		span, n := binary.Uvarint(data)
		if n <= 0 || span == 0 || span > math.MaxUint32 || value < math.MinInt32 || value > math.MaxInt32 {
			return 0, errors.New("invalid Go PC range")
		}
		width := span * uint64(r.quantum)
		if pcOffset < width {
			return int(value), nil
		}
		pcOffset -= width
		data = data[n:]
	}
	return 0, errors.New("Go PC program exceeds lookup budget")
}

// The caller must copy any name that outlives the ELF mapping.
func goString(table []byte, off uint32) ([]byte, error) {
	if uint64(off) >= uint64(len(table)) {
		return nil, errors.New("Go string offset out of bounds")
	}
	tail := table[off:]
	n := bytes.IndexByte(tail[:min(len(tail), MaxGoNameBytes+1)], 0)
	if n < 0 {
		return nil, errors.New("unterminated or oversized Go string")
	}
	return tail[:n], nil
}
