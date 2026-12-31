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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

const (
	// Copied tables validate every function and file name, including NULs
	// and repeated references. Allow growth beyond the 15.4 MiB observed
	// on a large Go service. This caps scan work without reserving memory.
	maxPCLNNameScanBytes = 32 << 20
	// Bound the uncompressed table even when mapped. Copies can stay live
	// per reader, so check concurrent readers before raising the 64 MiB
	// allowance. Reserve 4 KiB for reader state.
	maxPCLNTableBytes = (64 << 20) - (4 << 10)
)

func isGoELF(file *elf.File) bool {
	// External linking may merge pclntab into another section. readPCLN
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

// GoSymtab holds the filtered static symbols from a single snapshot's ELF.
// A completed scan can have no matches, or fail before returning any.
type GoSymtab struct {
	Symbols []elf.Symbol
	Err     error
}

// ReadGoSymtab includes runtime.text in the caller's lookup. External linking
// can merge pclntab into another section, so also collect its bounds in that case.
func ReadGoSymtab(ctx context.Context, file *elf.File, wanted func(string) bool) *GoSymtab {
	merged := goPCLNSection(file) == nil
	symtab := &GoSymtab{}
	symtab.Symbols, symtab.Err = ReadELFSymbols(ctx, file, elf.SHT_SYMTAB,
		MaxGoNameToAddrBytes, func(name string) bool {
			return name == "runtime.text" ||
				(merged && (name == "runtime.pclntab" || name == "runtime.epclntab")) ||
				(wanted != nil && wanted(name))
		})
	return symtab
}

// newGoLineResolver borrows the verified file and its parsed ELF headers.
// Compressed sections need debug/elf's decompressor, not their raw bytes.
func newGoLineResolver(input *os.File, file *elf.File) (addr2line.LineResolver, error) {
	section := goPCLNSection(file)
	if section != nil && section.Flags&elf.SHF_COMPRESSED != 0 {
		return newDetachedGoResolver(file, section)
	}

	mapping, err := addr2line.MapELF(input)
	// A large executable can still have a small, readable pclntab.
	if errors.Is(err, addr2line.ErrELFTooLarge) {
		return newDetachedGoResolver(file, section)
	}
	if err != nil {
		return nil, err
	}
	reader := addr2line.NewGoPCLN(mapping)
	if err := initGoPCLN(context.Background(), reader, file, section, mapping, true, nil); err != nil {
		if closeErr := reader.Close(); closeErr != nil {
			return reader, errors.Join(err, closeErr)
		}
		return nil, err
	}
	return reader, nil
}

// ReadGoPCLN copies pclntab for a snapshot that may outlive the open file.
// Pass the ReadGoSymtab result for this file, or nil to look up symbols on demand.
// Only requested anchors are indexed by name. PC lookup covers all functions.
func ReadGoPCLN(ctx context.Context, file *elf.File, symtab *GoSymtab, anchors ...string) (*addr2line.GoPCLN, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reader := &addr2line.GoPCLN{}
	if err := initGoPCLN(ctx, reader, file, goPCLNSection(file), nil, false, symtab, anchors...); err != nil {
		return nil, err
	}
	return reader, nil
}

// newDetachedGoResolver reads only pclntab when the ELF cannot be mapped or
// the section needs decompression. Live profiles still require a text anchor.
func newDetachedGoResolver(file *elf.File, section *elf.Section) (addr2line.LineResolver, error) {
	reader := &addr2line.GoPCLN{}
	if err := initGoPCLN(context.Background(), reader, file, section, nil, true, nil); err != nil {
		return nil, fmt.Errorf("read Go pclntab: %w", err)
	}
	return reader, nil
}

func initGoPCLN(ctx context.Context, reader *addr2line.GoPCLN, file *elf.File, section *elf.Section,
	mapping addr2line.ELFMapping, requireAnchor bool, symtab *GoSymtab, anchors ...string,
) (err error) {
	if len(mapping) != 0 {
		defer mapping.RecoverReadFault(debug.SetPanicOnFault(true), &err)
	}
	if section == nil && symtab == nil {
		symtab = ReadGoSymtab(ctx, file, nil)
	}

	data, err := readPCLN(ctx, file, section, mapping, symtab)
	if err != nil {
		return err
	}
	header, err := reader.ParseHeader(data, file.ByteOrder)
	if err != nil {
		return err
	}
	textStart, err := resolveGoTextStart(ctx, file, section, symtab, header, requireAnchor)
	if err != nil {
		return err
	}
	if err := reader.InitIndex(textStart); err != nil {
		return err
	}
	if mapping != nil {
		return ctx.Err()
	}
	return reader.ValidateNames(ctx, header.FileCount, maxPCLNNameScanBytes, anchors)
}

func resolveGoTextStart(ctx context.Context, file *elf.File, section *elf.Section, symtab *GoSymtab,
	header addr2line.GoPCLNHeader, requireAnchor bool,
) (uint64, error) {
	start := header.TextStart
	var moduleErr error
	if start == 0 && section != nil {
		start, moduleErr = goModuleTextStart(file, section.Addr, header)
	}
	start, err := goTextStart(ctx, file, start, symtab, requireAnchor)
	if err != nil {
		return 0, errors.Join(err, moduleErr)
	}
	return start, nil
}

// Go 1.26 leaves pcHeader.textStart empty. The linker writes runtime.moduledata
// at the start of .go.module. Read only through its text field and verify that
// the same pclntab describes the module's first and last function boundaries.
func goModuleTextStart(file *elf.File, headerAddr uint64, header addr2line.GoPCLNHeader) (uint64, error) {
	module := file.Section(".go.module")
	if module == nil {
		return 0, nil
	}

	ptrSize := header.PointerSize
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

	minPC, maxPC, text := word(20), word(21), word(textWord)
	if text == 0 || text > minPC || minPC >= maxPC || minPC-text != header.FirstOffset || maxPC-text != header.EndOffset {
		return 0, errors.New(".go.module text range disagrees with Go pclntab")
	}

	return text, nil
}

// External linking can put C startup code before runtime.text. The Go function
// offsets are relative to runtime.text, even when it lies inside ELF .text.
func goTextStart(ctx context.Context, file *elf.File, start uint64, symtab *GoSymtab, requireAnchor bool) (uint64, error) {
	if start == 0 {
		if symtab == nil {
			symtab = ReadGoSymtab(ctx, file, nil)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}

		for i := range symtab.Symbols {
			sym := &symtab.Symbols[i]
			if sym.Name != "runtime.text" || sym.Section == elf.SHN_UNDEF {
				continue
			}
			if start != 0 && start != sym.Value {
				return 0, fmt.Errorf("conflicting runtime.text addresses %#x and %#x", start, sym.Value)
			}
			start = sym.Value
		}
		if start == 0 {
			// Snapshot readers accept the executable section as a last resort.
			// Live profiles require a verified anchor.
			section := file.Section(".text")
			if !requireAnchor && section != nil && section.Flags&elf.SHF_EXECINSTR != 0 && section.Size > 0 {
				start = section.Addr
			} else if symtab.Err != nil && !errors.Is(symtab.Err, elf.ErrNoSymbols) {
				return 0, fmt.Errorf("read Go text anchor: %w", symtab.Err)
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

func goWord(data []byte, order binary.ByteOrder, ptrSize, index int) uint64 {
	if ptrSize == 4 {
		return uint64(order.Uint32(data[index*ptrSize:]))
	}

	return order.Uint64(data[index*ptrSize:])
}

// Without a dedicated section the same ELF scan supplies the pclntab bounds
// and any runtime.text candidates needed if its header lacks a text address.
func readPCLN(ctx context.Context, file *elf.File, section *elf.Section,
	mapping addr2line.ELFMapping, symtab *GoSymtab,
) ([]byte, error) {
	if section != nil {
		if section.Size == 0 || section.Type == elf.SHT_NOBITS {
			return nil, fmt.Errorf("Go pclntab section %s has no file data", section.Name)
		}
		if section.Size > maxPCLNTableBytes {
			return nil, fmt.Errorf("Go pclntab size %d exceeds %d bytes", section.Size, maxPCLNTableBytes)
		}
		if mapping != nil {
			return mapping.SectionBytes(section)
		}
		if section.Flags&elf.SHF_COMPRESSED != 0 || section.ReaderAt == nil {
			return section.Data()
		}
		// Check the advertised extent before allocating a large detached copy.
		var last [1]byte
		if _, err := section.ReadAt(last[:], int64(section.Size)-1); err != nil {
			return nil, fmt.Errorf("read end of %s: %w", section.Name, err)
		}
		data := make([]byte, section.Size)
		_, err := io.ReadFull(section.Open(), data)
		return data, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if symtab.Err != nil {
		return nil, fmt.Errorf("read ELF symbols: %w", symtab.Err)
	}

	var start, end uint64
	var startFound, endFound bool
	for i := range symtab.Symbols {
		sym := &symtab.Symbols[i]
		switch sym.Name {
		case "runtime.pclntab":
			start, startFound = sym.Value, true
		case "runtime.epclntab":
			end, endFound = sym.Value, true
		}
	}
	if !startFound || !endFound {
		return nil, fmt.Errorf("Go pclntab section and runtime symbol range not found")
	}
	if end <= start {
		return nil, fmt.Errorf("invalid pclntab range %#x-%#x", start, end)
	}
	if end-start > maxPCLNTableBytes {
		return nil, fmt.Errorf("Go pclntab range of %d bytes exceeds %d bytes", end-start, maxPCLNTableBytes)
	}

	return readELFVirtualRange(file, start, end-start, maxPCLNTableBytes, mapping)
}
