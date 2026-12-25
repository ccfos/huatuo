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
	"sort"

	"github.com/ccfos/huatuo/pkg/types"
)

// GoLineResolver looks up link-time PCs in a prepared Go function table.
type GoLineResolver struct {
	table *gosym.Table
}

// NewGoLineResolver uses a table built with the verified Go text address.
func NewGoLineResolver(table *gosym.Table) *GoLineResolver {
	return &GoLineResolver{table: table}
}

func (r *GoLineResolver) Resolve(pc uint64) (SourceLineResult, error) {
	if r.table == nil {
		return SourceLineResult{}, ErrClosed
	}
	file, line, fn := r.table.PCToLine(pc)
	if fn == nil {
		return SourceLineResult{}, fmt.Errorf("Go pc %#x: %w", pc, ErrSourceLineNotFound)
	}
	var frame types.ProfileFrame
	if fn.Sym != nil {
		frame.Name = fn.Name
	}
	return goPosition(pc, frame, file, line)
}

func goPosition(pc uint64, frame types.ProfileFrame, file string, line int) (SourceLineResult, error) {
	// A stripped binary may have a usable name only in pclntab.
	if file == "" || line <= 0 {
		var result SourceLineResult
		if frame.Name != "" {
			result.Frames = []types.ProfileFrame{frame}
		}
		return result, fmt.Errorf("Go pc %#x: pclntab has no reliable file and line: %w", pc, ErrSourceLineNotFound)
	}
	frame.File, frame.Line = file, int64(line)
	return SourceLineResult{Frames: []types.ProfileFrame{frame}, Fallback: ErrNoInlineInfo}, nil
}

func (r *GoLineResolver) Close() error {
	r.table = nil
	return nil
}

const (
	// MaxGoNameBytes bounds each function name and file path decoded from pclntab.
	MaxGoNameBytes = 4 << 10
	// Limit the work a single PC can demand from a malformed line program.
	maxGoPCSteps = 1 << 16
)

// GoPCLN holds bounded views into one Go 1.18+ pclntab. The function index
// stores pairs of text-relative PCs and record offsets, followed by an end PC.
// The ELF loader fills these views and validates the index before publishing
// the reader. They must remain immutable until Close.
type GoPCLN struct {
	Mapping     ELFMapping
	Order       binary.ByteOrder
	TextStart   uint64
	Quantum     byte
	PointerSize byte
	FuncCount   int

	FuncNames []byte
	CUTable   []byte
	Files     []byte
	PCTable   []byte
	Functions []byte
	anchors   map[string]int
}

func (r *GoPCLN) entry(i int) uint32 {
	return r.Order.Uint32(r.Functions[8*i:])
}

// ValidateIndex establishes the ordering required for binary search. Function
// records, PC programs and strings remain untouched until a lookup hits them.
func (r *GoPCLN) ValidateIndex() error {
	if r.FuncCount <= 0 || r.FuncCount > (len(r.Functions)-4)/8 || r.Order == nil {
		return errors.New("invalid Go function index")
	}
	prev := r.entry(0)
	for i := 1; i <= r.FuncCount; i++ {
		next := r.entry(i)
		if next <= prev {
			return fmt.Errorf("unordered Go function index at %d", i)
		}
		prev = next
	}
	if uint64(prev) > math.MaxUint64-r.TextStart {
		return errors.New("Go text range overflows")
	}
	return nil
}

func (r *GoPCLN) Close() error {
	*r = GoPCLN{Mapping: r.Mapping}
	return r.Mapping.Close()
}

func (r *GoPCLN) functionIndex(pc uint64) int {
	offset := pc - r.TextStart
	if r.Functions == nil || pc < r.TextStart || offset < uint64(r.entry(0)) || offset >= uint64(r.entry(r.FuncCount)) {
		return -1
	}
	return sort.Search(r.FuncCount, func(i int) bool { return uint64(r.entry(i+1)) > offset })
}

func (r *GoPCLN) functionRecord(i int) ([]byte, []byte, error) {
	record := r.Order.Uint32(r.Functions[i*8+4:])
	// The first nine 32-bit fields through _func.cuOffset are shared by
	// Go 1.18+ on both pointer widths.
	if record < uint32(8*r.FuncCount+4) || uint64(record)+36 > uint64(len(r.Functions)) {
		return nil, nil, fmt.Errorf("Go function %d record %#x out of bounds", i, record)
	}
	fn := r.Functions[record:]
	if r.Order.Uint32(fn) != r.entry(i) {
		return nil, nil, fmt.Errorf("Go function %d entry disagrees with index", i)
	}
	name, err := goString(r.FuncNames, r.Order.Uint32(fn[4:]))
	if err != nil {
		return nil, nil, fmt.Errorf("Go function %d name: %w", i, err)
	}
	return fn, name, nil
}

// ValidateNames checks detached metadata before a snapshot can use it.
// Count every reference, including repeated offsets, to bound decoding work.
func (r *GoPCLN) ValidateNames(ctx context.Context, fileCount, remaining uint64, anchors []string) error {
	if len(anchors) > 0 {
		r.anchors = make(map[string]int, len(anchors))
		for _, name := range anchors {
			r.anchors[name] = -1
		}
	}
	for i := range r.FuncCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, name, err := r.functionRecord(i)
		if err != nil {
			return err
		}
		if uint64(len(name)+1) > remaining {
			return errors.New("Go pclntab names exceed safety limit")
		}
		remaining -= uint64(len(name) + 1)
		if index, ok := r.anchors[string(name)]; ok && index < 0 {
			r.anchors[string(name)] = i
		}
	}
	var offset uint32
	for i := range fileCount {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := goString(r.Files, offset)
		if err != nil {
			return fmt.Errorf("Go file %d name: %w", i, err)
		}
		if uint64(len(name)+1) > remaining {
			return errors.New("Go pclntab names exceed safety limit")
		}
		remaining -= uint64(len(name) + 1)
		offset += uint32(len(name) + 1)
	}
	return ctx.Err()
}

// LookupFunc returns a runtime anchor selected during ValidateNames.
func (r *GoPCLN) LookupFunc(name string) *gosym.Func {
	if i, ok := r.anchors[name]; ok && i >= 0 {
		return r.symbol(i, name)
	}
	return nil
}

// PCToFunc returns the name and address range of the function containing pc.
func (r *GoPCLN) PCToFunc(pc uint64) *gosym.Func {
	i := r.functionIndex(pc)
	if i < 0 {
		return nil
	}
	_, name, err := r.functionRecord(i)
	if err != nil {
		return nil
	}
	return r.symbol(i, string(name))
}

func (r *GoPCLN) symbol(i int, name string) *gosym.Func {
	return &gosym.Func{
		Entry: r.TextStart + uint64(r.entry(i)),
		End:   r.TextStart + uint64(r.entry(i+1)),
		Sym:   &gosym.Sym{Name: name},
	}
}

func (r *GoPCLN) Resolve(pc uint64) (SourceLineResult, error) {
	if r.Functions == nil {
		return SourceLineResult{}, ErrClosed
	}
	i := r.functionIndex(pc)
	if i < 0 {
		return SourceLineResult{}, fmt.Errorf("Go pc %#x: %w", pc, ErrSourceLineNotFound)
	}
	fn, name, err := r.functionRecord(i)
	if err != nil {
		return SourceLineResult{}, err
	}
	frame := types.ProfileFrame{Name: string(name)}
	file, line, err := r.position(fn, pc-r.TextStart-uint64(r.entry(i)))
	if err != nil {
		return SourceLineResult{Frames: []types.ProfileFrame{frame}}, fmt.Errorf("Go pc %#x: %w", pc, err)
	}
	return goPosition(pc, frame, file, line)
}

func (r *GoPCLN) position(fn []byte, delta uint64) (string, int, error) {
	index, err := r.pcValue(r.Order.Uint32(fn[20:]), delta)
	if err != nil || index < 0 {
		return "", 0, err
	}
	// File numbers are relative to the function's compilation unit.
	slot := 4 * (uint64(r.Order.Uint32(fn[32:])) + uint64(index))
	if slot+4 > uint64(len(r.CUTable)) {
		return "", 0, errors.New("Go file index out of bounds")
	}
	off := r.Order.Uint32(r.CUTable[slot:])
	if off == math.MaxUint32 {
		return "", 0, nil
	}
	file, err := goString(r.Files, off)
	if err != nil {
		return "", 0, fmt.Errorf("Go file name: %w", err)
	}
	line, err := r.pcValue(r.Order.Uint32(fn[24:]), delta)
	return string(file), line, err
}

// PC programs alternate signed value deltas and unsigned instruction spans.
// Offset zero denotes a missing program (runtime.pcvalue). Reading from
// the start of the table can attribute unrelated lines to cgo stubs.
func (r *GoPCLN) pcValue(off uint32, delta uint64) (int, error) {
	if off == 0 {
		return -1, nil
	}
	if uint64(off) >= uint64(len(r.PCTable)) {
		return 0, errors.New("Go PC table offset out of bounds")
	}
	data := r.PCTable[off:]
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
		width := span * uint64(r.Quantum)
		if delta < width {
			return int(value), nil
		}
		delta -= width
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
