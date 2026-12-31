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
	"fmt"
	"io"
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
