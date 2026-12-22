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
	"bytes"
	"context"
	"debug/elf"
	"debug/gosym"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

const (
	maxGoELFMetadataBytes = 64 << 20
	maxGoELFSymbols       = 1 << 20
)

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

// ReadGoTable reads and validates Go function metadata without taking ownership of file.
// Returned tables contain link-time PCs; callers own relocation and return-PC handling.
func ReadGoTable(ctx context.Context, file *elf.File) (*gosym.Table, error) {
	return readGoTable(ctx, file, false)
}

func readGoTable(ctx context.Context, file *elf.File, requireTextAnchor bool) (*gosym.Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	section := file.Section(".gopclntab")
	if section == nil {
		section = file.Section(".data.rel.ro.gopclntab")
	}

	pcln, runtimeSymbols, err := readPCLN(ctx, file, section)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	textStart, err := validatePCLN(ctx, pcln, file.ByteOrder)
	if err != nil {
		return nil, err
	}

	var moduleErr error
	if textStart == 0 && section != nil {
		textStart, moduleErr = goModuleTextStart(file, section.Addr, pcln)
	}

	textStart, err = goTextStart(ctx, file, textStart, runtimeSymbols, requireTextAnchor)
	if err != nil {
		return nil, errors.Join(err, moduleErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Supported Go releases (1.18+) keep symbols in pclntab. Do not parse
	// obsolete .gosymtab records, whose names can expand during decoding.
	table, err := gosym.NewTable(nil, gosym.NewLineTable(pcln, textStart))
	if err != nil {
		return nil, fmt.Errorf("parse Go symbol table: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return table, nil
}

const (
	maxGoSymbolEntries = 1 << 18
	maxGoSymbolNames   = 16 << 20
	maxGoSymbolName    = 4 << 10
	maxGoSymbolBytes   = 64 << 20
	// Include Func/Sym storage, name/file maps (including growth), and
	// fixed parser state. These are conservative charges, not an RSS cap.
	goSymbolFunctionBytes = 256
	goSymbolFileBytes     = 256
	goSymbolFixedBytes    = 4 << 10
)

func goSymbolBudget(rawBytes, functions, files uint64) (uint64, error) {
	remaining := uint64(maxGoSymbolBytes - goSymbolFixedBytes)
	for _, charge := range []struct{ count, size uint64 }{
		{rawBytes, 1}, {functions, goSymbolFunctionBytes}, {files, goSymbolFileBytes},
	} {
		if charge.count > remaining/charge.size {
			return 0, fmt.Errorf("Go symbol metadata exceeds total memory budget")
		}
		remaining -= charge.count * charge.size
	}
	return remaining, nil
}

// File-byte limits alone do not bound gosym's count-driven allocations or
// overlapping names. Validate the supported layout before invoking the parser.
func validatePCLN(ctx context.Context, data []byte, order binary.ByteOrder) (uint64, error) {
	textStart, err := pclnTextStart(data, order)
	if err != nil {
		return 0, err
	}
	ptrSize := int(data[7])
	headerSize := 8 + 8*ptrSize
	if len(data) < headerSize || data[4] != 0 || data[5] != 0 ||
		(data[6] != 1 && data[6] != 2 && data[6] != 4) {
		return 0, fmt.Errorf("invalid Go pclntab header")
	}
	word := func(index int) uint64 { return goWord(data[8:], order, ptrSize, index) }
	nfunc, nfile := word(0), word(1)
	if nfunc == 0 || nfunc > maxGoSymbolEntries || nfile > maxGoSymbolEntries {
		return 0, fmt.Errorf("Go pclntab function/file count exceeds safety limit")
	}
	budget, err := goSymbolBudget(uint64(len(data)), nfunc, nfile)
	if err != nil {
		return 0, err
	}
	funcNames, cuTable, fileTable, pcTable, funcTable := word(3), word(4), word(5), word(6), word(7)
	if funcNames < uint64(headerSize) || funcNames > cuTable || cuTable > fileTable ||
		fileTable > pcTable || pcTable > funcTable || funcTable > uint64(len(data)) {
		return 0, fmt.Errorf("Go pclntab table offset is out of bounds")
	}
	functions := data[funcTable:]
	if len(functions) < 16 || nfunc*8+4 > uint64(len(functions)) {
		return 0, fmt.Errorf("Go pclntab function table is truncated")
	}
	names := data[funcNames:cuTable]
	remaining := maxGoSymbolNames
	checkName := func(table []byte, offset uint64) (int, error) {
		if offset >= uint64(len(table)) {
			return 0, fmt.Errorf("Go pclntab name offset is out of bounds")
		}
		tail := table[offset:]
		size := bytes.IndexByte(tail[:min(len(tail), maxGoSymbolName+1)], 0)
		if size < 0 || size+1 > remaining {
			return 0, fmt.Errorf("Go pclntab names exceed safety limit")
		}
		remaining -= size + 1
		// Charge each decoded name, even when offsets overlap, with room
		// for allocator rounding of short strings.
		charge := uint64(size + 16)
		if charge > budget {
			return 0, fmt.Errorf("Go symbol metadata exceeds total memory budget")
		}
		budget -= charge
		return size + 1, nil
	}
	for index := range nfunc {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		offset := uint64(order.Uint32(functions[index*8+4:]))
		if offset < nfunc*8+4 || offset > uint64(len(functions))-16 {
			return 0, fmt.Errorf("Go pclntab function record is out of bounds")
		}
		if _, err := checkName(names, uint64(order.Uint32(functions[offset+4:]))); err != nil {
			return 0, err
		}
	}
	files := data[fileTable:pcTable]
	position := uint64(0)
	for range nfile {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		size, err := checkName(files, position)
		if err != nil {
			return 0, err
		}
		position += uint64(size)
	}
	return textStart, nil
}

// Go 1.26 leaves pcHeader.textStart empty. The linker writes runtime.moduledata
// at the start of .go.module. Read only through its text field and verify that
// the same pclntab describes the module's first and last function boundaries.
func goModuleTextStart(file *elf.File, headerAddr uint64, pcln []byte) (uint64, error) {
	module := file.Section(".go.module")
	if module == nil {
		return 0, nil
	}

	ptrSize := int(pcln[7])
	const textWord = 22 // pcHeader, six slices, findfunctab, minpc and maxpc
	var prefix [(textWord + 1) * 8]byte
	size := (textWord + 1) * ptrSize
	if (ptrSize == 4 && file.Class != elf.ELFCLASS32) || (ptrSize == 8 && file.Class != elf.ELFCLASS64) {
		return 0, errors.New("Go pclntab pointer size disagrees with ELF class")
	}

	if module.Type != elf.SHT_PROGBITS || module.Flags&(elf.SHF_ALLOC|elf.SHF_COMPRESSED) != elf.SHF_ALLOC ||
		module.Size < uint64(size) {
		return 0, errors.New("invalid .go.module section layout")
	}

	if _, err := module.ReadAt(prefix[:size], 0); err != nil {
		return 0, fmt.Errorf("read .go.module: %w", err)
	}

	word := func(index int) uint64 { return goWord(prefix[:], file.ByteOrder, ptrSize, index) }
	if headerAddr == 0 || word(0) != headerAddr {
		return 0, errors.New(".go.module does not reference the Go pclntab header")
	}

	// validatePCLN checked the function table and its final sentinel offset.
	nfunc := goWord(pcln[8:], file.ByteOrder, ptrSize, 0)
	funcTable := goWord(pcln[8:], file.ByteOrder, ptrSize, 7)
	first := uint64(file.ByteOrder.Uint32(pcln[funcTable:]))
	end := uint64(file.ByteOrder.Uint32(pcln[funcTable+8*nfunc:]))
	minPC, maxPC, text := word(20), word(21), word(textWord)
	if text == 0 || text > minPC || minPC >= maxPC || minPC-text != first || maxPC-text != end {
		return 0, errors.New(".go.module text range disagrees with Go pclntab")
	}

	return text, nil
}

// External linking can put C startup code before runtime.text. The Go function
// offsets are relative to runtime.text, even when it lies inside ELF .text.
func goTextStart(ctx context.Context, file *elf.File, start uint64, runtimeSymbols []elf.Symbol, requireAnchor bool) (uint64, error) {
	if start == 0 {
		var err error
		if runtimeSymbols == nil {
			runtimeSymbols, err = ReadELFSymbols(ctx, file, elf.SHT_SYMTAB, maxGoELFMetadataBytes, maxGoELFSymbols,
				func(name string) bool { return name == "runtime.text" })
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}

		for i := range runtimeSymbols {
			sym := &runtimeSymbols[i]
			if sym.Name != "runtime.text" || sym.Section == elf.SHN_UNDEF {
				continue
			}
			if start != 0 && start != sym.Value {
				return 0, fmt.Errorf("conflicting runtime.text addresses %#x and %#x", start, sym.Value)
			}
			start = sym.Value
		}
		if start == 0 {
			// Preserve the existing ReadGoTable fallback for symbol-only
			// consumers. Source attribution requires a verified anchor.
			section := file.Section(".text")
			if !requireAnchor && section != nil && section.Flags&elf.SHF_EXECINSTR != 0 && section.Size > 0 {
				start = section.Addr
			} else if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
				return 0, fmt.Errorf("read Go text anchor: %w", err)
			} else {
				return 0, errors.New("Go text anchor missing from pclntab, .go.module and ELF symbols")
			}
		}
	}
	for _, p := range file.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && start >= p.Vaddr && start-p.Vaddr < p.Filesz {
			return start, nil
		}
	}
	return 0, fmt.Errorf("Go text anchor %#x is outside executable load segments", start)
}

func pclnTextStart(pcln []byte, byteOrder binary.ByteOrder) (uint64, error) {
	if len(pcln) < 8 {
		return 0, fmt.Errorf("Go pclntab header is truncated")
	}
	switch magic := byteOrder.Uint32(pcln[:4]); magic {
	case 0xfffffff0, 0xfffffff1:
		// Go 1.18-1.19 emit 0xfffffff0 and Go 1.20+ emit 0xfffffff1; the
		// pcHeader fields used below are identical for both.
	default:
		return 0, fmt.Errorf("unsupported Go pclntab magic %#x", magic)
	}
	pointerSize := int(pcln[7])
	if pointerSize != 4 && pointerSize != 8 {
		return 0, fmt.Errorf("unsupported Go pclntab pointer size %d", pointerSize)
	}
	// pcHeader contains nfunc and nfiles before textStart.
	offset := 8 + 2*pointerSize
	if len(pcln) < offset+pointerSize {
		return 0, fmt.Errorf("Go pclntab pcHeader is truncated")
	}
	return goWord(pcln[8:], byteOrder, pointerSize, 2), nil
}

func goWord(data []byte, order binary.ByteOrder, ptrSize, index int) uint64 {
	if ptrSize == 4 {
		return uint64(order.Uint32(data[index*ptrSize:]))
	}

	return order.Uint64(data[index*ptrSize:])
}

// Without a dedicated section the same ELF scan supplies the pclntab bounds
// and any runtime.text candidates needed if its header lacks a text address.
func readPCLN(ctx context.Context, file *elf.File, section *elf.Section) ([]byte, []elf.Symbol, error) {
	if section != nil {
		if section.Size > maxGoSymbolBytes-goSymbolFixedBytes {
			return nil, nil, fmt.Errorf("Go pclntab exceeds total memory budget")
		}
		data, err := section.Data()
		return data, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	runtimeSymbols, err := ReadELFSymbols(ctx, file, elf.SHT_SYMTAB,
		maxGoELFMetadataBytes, maxGoELFSymbols, func(name string) bool {
			return name == "runtime.pclntab" || name == "runtime.epclntab" || name == "runtime.text"
		})
	if err != nil {
		return nil, nil, fmt.Errorf("read ELF symbols: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var start, end uint64
	var startFound, endFound bool
	for i := range runtimeSymbols {
		sym := &runtimeSymbols[i]
		switch sym.Name {
		case "runtime.pclntab":
			start, startFound = sym.Value, true
		case "runtime.epclntab":
			end, endFound = sym.Value, true
		}
	}
	if !startFound || !endFound {
		return nil, nil, fmt.Errorf("Go pclntab section and runtime symbol range not found")
	}
	if end <= start {
		return nil, nil, fmt.Errorf("invalid pclntab range %#x-%#x", start, end)
	}
	if end-start > maxGoSymbolBytes-goSymbolFixedBytes {
		return nil, nil, fmt.Errorf("Go pclntab exceeds total memory budget")
	}

	data, err := ReadELFVirtualRange(file, start, end-start, maxGoELFMetadataBytes)
	return data, runtimeSymbols, err
}
