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
	"context"
	"debug/elf"
	"debug/gosym"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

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

func goPCLNSection(file *elf.File) *elf.Section {
	if section := file.Section(".gopclntab"); section != nil {
		return section
	}
	return file.Section(".data.rel.ro.gopclntab")
}

// newGoLineResolver borrows the verified file and its parsed ELF headers.
// Compressed sections need debug/elf's decompressor, not their raw bytes.
func newGoLineResolver(input *os.File, file *elf.File) (addr2line.LineResolver, error) {
	section := goPCLNSection(file)
	if section != nil && section.Flags&elf.SHF_COMPRESSED != 0 {
		return newGoTableResolver(file)
	}

	mapping, err := addr2line.MapELF(input)
	// A large executable can still have a small, readable pclntab.
	if errors.Is(err, addr2line.ErrELFTooLarge) {
		return newGoTableResolver(file)
	}
	if err != nil {
		return nil, err
	}
	reader := &addr2line.GoPCLN{Mapping: mapping}
	if _, err := initGoPCLN(context.Background(), reader, file, section, true); err != nil {
		if closeErr := reader.Close(); closeErr != nil {
			return reader, errors.Join(err, closeErr)
		}
		return nil, err
	}
	return reader, nil
}

// ReadGoPCLN copies pclntab for a snapshot that may outlive the open file.
// Merged or compressed sections use the existing detached table reader.
// Only requested anchors are indexed by name. PC lookup covers all functions.
func ReadGoPCLN(ctx context.Context, file *elf.File, anchors ...string) (*addr2line.GoPCLN, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	section := goPCLNSection(file)
	if section == nil || section.Flags&elf.SHF_COMPRESSED != 0 {
		return nil, errors.ErrUnsupported
	}
	reader := &addr2line.GoPCLN{}
	nfile, err := initGoPCLN(ctx, reader, file, section, false)
	if err != nil {
		return nil, err
	}
	if err := reader.ValidateNames(ctx, nfile, maxGoSymbolNames, anchors); err != nil {
		return nil, err
	}
	return reader, nil
}

func initGoPCLN(ctx context.Context, reader *addr2line.GoPCLN, file *elf.File, section *elf.Section, requireAnchor bool) (uint64, error) {
	data, symbols, err := readPCLN(ctx, file, section, reader.Mapping)
	if err != nil {
		return 0, err
	}
	nfile, err := parsePCLNHeader(data, file.ByteOrder, reader)
	if err != nil {
		return 0, err
	}
	reader.TextStart, err = resolveGoTextStart(ctx, file, section, symbols, reader, requireAnchor)
	if err != nil {
		return 0, err
	}
	if err := reader.ValidateIndex(); err != nil {
		return 0, err
	}
	return nfile, ctx.Err()
}

func newGoTableResolver(file *elf.File) (addr2line.LineResolver, error) {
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

	section := goPCLNSection(file)
	pcln, runtimeSymbols, err := readPCLN(ctx, file, section, nil)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var header addr2line.GoPCLN
	nfile, err := parsePCLNHeader(pcln, file.ByteOrder, &header)
	if err != nil {
		return nil, err
	}
	budget, err := goSymbolBudget(uint64(len(pcln)), uint64(header.FuncCount), nfile)
	if err != nil {
		return nil, err
	}
	if err := header.ValidateNames(ctx, nfile, min(budget, maxGoSymbolNames), nil); err != nil {
		return nil, err
	}
	textStart, err := resolveGoTextStart(ctx, file, section, runtimeSymbols, &header, requireTextAnchor)
	if err != nil {
		return nil, err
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
		{rawBytes, 1},
		// ValidateNames counts the trailing NUL. Reserve another 15 bytes
		// per decoded name for allocator rounding, even for shared names.
		{functions, goSymbolFunctionBytes + 15},
		{files, goSymbolFileBytes + 15},
	} {
		if charge.count > remaining/charge.size {
			return 0, fmt.Errorf("Go symbol metadata exceeds total memory budget")
		}
		remaining -= charge.count * charge.size
	}
	return remaining, nil
}

// Both readers need the same bounded table views. Only gosym constructs
// every function and file, so its allocation budget is checked separately.
func parsePCLNHeader(data []byte, order binary.ByteOrder, header *addr2line.GoPCLN) (uint64, error) {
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
	funcNames, cuTable, fileTable, pcTable, funcTable := word(3), word(4), word(5), word(6), word(7)
	if funcNames < uint64(headerSize) || funcNames > cuTable || cuTable > fileTable ||
		fileTable > pcTable || pcTable > funcTable || funcTable > uint64(len(data)) {
		return 0, fmt.Errorf("Go pclntab table offset is out of bounds")
	}
	functions := data[funcTable:]
	if len(functions) < 16 || nfunc*8+4 > uint64(len(functions)) {
		return 0, fmt.Errorf("Go pclntab function table is truncated")
	}
	header.Order = order
	header.Quantum = data[6]
	header.PointerSize = data[7]
	header.TextStart = textStart
	header.FuncCount = int(nfunc)
	header.FuncNames = data[funcNames:cuTable]
	header.CUTable = data[cuTable:fileTable]
	header.Files = data[fileTable:pcTable]
	header.PCTable = data[pcTable:funcTable]
	header.Functions = functions
	return nfile, nil
}

func resolveGoTextStart(ctx context.Context, file *elf.File, section *elf.Section, symbols []elf.Symbol, header *addr2line.GoPCLN, requireAnchor bool) (uint64, error) {
	start := header.TextStart
	var moduleErr error
	if start == 0 && section != nil {
		start, moduleErr = goModuleTextStart(file, section.Addr, header)
	}
	start, err := goTextStart(ctx, file, start, symbols, requireAnchor)
	if err != nil {
		return 0, errors.Join(err, moduleErr)
	}
	return start, nil
}

// Go 1.26 leaves pcHeader.textStart empty. The linker writes runtime.moduledata
// at the start of .go.module. Read only through its text field and verify that
// the same pclntab describes the module's first and last function boundaries.
func goModuleTextStart(file *elf.File, headerAddr uint64, header *addr2line.GoPCLN) (uint64, error) {
	module := file.Section(".go.module")
	if module == nil {
		return 0, nil
	}

	ptrSize := int(header.PointerSize)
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

	first := uint64(file.ByteOrder.Uint32(header.Functions))
	end := uint64(file.ByteOrder.Uint32(header.Functions[8*header.FuncCount:]))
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
func readPCLN(ctx context.Context, file *elf.File, section *elf.Section, mapping addr2line.ELFMapping) ([]byte, []elf.Symbol, error) {
	if section != nil {
		if section.Size == 0 || section.Type == elf.SHT_NOBITS {
			return nil, nil, fmt.Errorf("Go pclntab section %s has no file data", section.Name)
		}
		if section.Size > maxGoSymbolBytes-goSymbolFixedBytes {
			return nil, nil, fmt.Errorf("Go pclntab exceeds total memory budget")
		}
		if mapping != nil {
			data, err := mapping.SectionBytes(section)
			return data, nil, err
		}
		if section.Flags&elf.SHF_COMPRESSED != 0 || section.ReaderAt == nil {
			data, err := section.Data()
			return data, nil, err
		}
		// Check the advertised extent before allocating a large detached copy.
		var last [1]byte
		if _, err := section.ReadAt(last[:], int64(section.Size)-1); err != nil {
			return nil, nil, fmt.Errorf("read end of %s: %w", section.Name, err)
		}
		data := make([]byte, section.Size)
		_, err := io.ReadFull(section.Open(), data)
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

	data, err := readELFVirtualRange(file, start, end-start, maxGoELFMetadataBytes, mapping)
	return data, runtimeSymbols, err
}
