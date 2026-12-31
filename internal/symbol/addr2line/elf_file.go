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
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"unsafe"

	"golang.org/x/sys/unix"
)

const maxELFFileSize = uint64(4) << 30

// ErrELFTooLarge allows callers with a bounded section reader to skip mmap.
var ErrELFTooLarge = errors.New("ELF exceeds mapping limit")

// ErrMappingFault means an ELF mapping became unreadable and must be closed.
var ErrMappingFault = errors.New("addr2line: fault reading mapped ELF")

// ELFMapping owns a read-only mapping. The caller keeps ownership of the file.
type ELFMapping []byte

// RecoverReadFault must be deferred with debug.SetPanicOnFault(true) as its
// first argument. Truncation can invalidate mapped pages even with MAP_PRIVATE.
// Only the goroutine reading this mapping changes its fault handling.
func (m ELFMapping) RecoverReadFault(previous bool, err *error) { //nolint:gocritic // Recovery must update the caller's named error result.
	debug.SetPanicOnFault(previous)
	value := recover()
	if value == nil {
		return
	}
	fault, ok := value.(interface {
		runtime.Error
		Addr() uintptr
	})
	if !ok || len(m) == 0 {
		panic(value)
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(m)))
	addr := fault.Addr()
	if addr < start || addr-start >= uintptr(len(m)) {
		panic(value)
	}
	*err = fmt.Errorf("%w at file offset %#x", ErrMappingFault, addr-start)
}

// MapELF maps a regular file without parsing its ELF headers a second time.
func MapELF(input *os.File) (ELFMapping, error) {
	path := input.Name()
	info, err := input.Stat()
	if err != nil {
		return nil, fmt.Errorf("addr2line: stat elf %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("addr2line: elf %q is not a regular file", path)
	}
	if info.Size() <= 0 {
		return nil, fmt.Errorf("addr2line: elf %q is empty", path)
	}
	fileSize := uint64(info.Size())
	if fileSize > maxELFFileSize {
		return nil, fmt.Errorf("addr2line: %q size %d: %w of %d", path, fileSize, ErrELFTooLarge, maxELFFileSize)
	}
	if uint64(int(fileSize)) != fileSize {
		return nil, fmt.Errorf("addr2line: %q size %d: %w for address space", path, fileSize, ErrELFTooLarge)
	}
	data, err := unix.Mmap(int(input.Fd()), 0, int(fileSize), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("addr2line: mmap elf %q: %w", path, err)
	}
	return data, nil
}

// Close leaves the mapping available for retry if unmapping fails.
func (m *ELFMapping) Close() error {
	if len(*m) == 0 {
		return nil
	}
	if err := unix.Munmap(*m); err != nil {
		return fmt.Errorf("unmap ELF: %w", err)
	}
	*m = nil
	return nil
}

// SectionBytes returns the raw on-disk bytes, valid until Close.
func (m ELFMapping) SectionBytes(section *elf.Section) ([]byte, error) {
	if section.Type == elf.SHT_NOBITS {
		return nil, fmt.Errorf("addr2line: section %q has no file data", section.Name)
	}
	fileSize := uint64(len(m))
	if section.Offset > fileSize || section.FileSize > fileSize-section.Offset {
		return nil, fmt.Errorf(
			"addr2line: section %q range [%#x,%#x) exceeds file size %#x",
			section.Name, section.Offset, section.Offset+section.FileSize, fileSize,
		)
	}
	end := section.Offset + section.FileSize
	return m[section.Offset:end:end], nil
}

const (
	elf64HeaderSize            = 64
	elf64ProgramHeaderSize     = 56
	elf64SectionHeaderSize     = 64
	maxELFProgramHeaders       = 4_096
	maxELFProgramHeaderBytes   = uint64(1) << 20
	maxELFSections             = 65_279
	maxELFSectionHeaderBytes   = uint64(8) << 20
	maxELFSectionNameTableSize = uint64(16) << 20
	maxELFSectionNameBytes     = uint64(4) << 20
)

func validateELFHeader(header *elf.Header64) error {
	ident := header.Ident
	switch {
	case string(ident[:4]) != elf.ELFMAG:
		return fmt.Errorf("invalid ELF magic % x", ident[:4])
	case elf.Class(ident[elf.EI_CLASS]) != elf.ELFCLASS64:
		return fmt.Errorf("unsupported class %s", elf.Class(ident[elf.EI_CLASS]))
	case elf.Data(ident[elf.EI_DATA]) != elf.ELFDATA2LSB:
		return fmt.Errorf("unsupported byte order %s", elf.Data(ident[elf.EI_DATA]))
	case elf.Version(ident[elf.EI_VERSION]) != elf.EV_CURRENT:
		return fmt.Errorf("unsupported identifier version %d", ident[elf.EI_VERSION])
	case elf.Machine(header.Machine) != elf.EM_X86_64:
		return fmt.Errorf("unsupported machine %s", elf.Machine(header.Machine))
	case elf.Version(header.Version) != elf.EV_CURRENT:
		return fmt.Errorf("unsupported header version %d", header.Version)
	case header.Ehsize != elf64HeaderSize:
		return fmt.Errorf("ELF header size %d does not equal %d", header.Ehsize, elf64HeaderSize)
	}
	return nil
}

func validateELFMetadata(data []byte) error {
	var header elf.Header64
	if _, err := binary.Decode(data, binary.LittleEndian, &header); err != nil {
		return fmt.Errorf("ELF header is truncated: size %d", len(data))
	}
	if err := validateELFHeader(&header); err != nil {
		return err
	}
	if typ := elf.Type(header.Type); typ != elf.ET_EXEC && typ != elf.ET_DYN {
		return fmt.Errorf("unsupported type %s", typ)
	}

	fileSize := uint64(len(data))
	checkTable := func(name string, offset uint64, count, entrySize, minimum uint16, limit uint64) error {
		if entrySize < minimum {
			return fmt.Errorf("%s header size %d is shorter than %d", name, entrySize, minimum)
		}
		size := uint64(count) * uint64(entrySize)
		if size > limit {
			return fmt.Errorf("%s header bytes %d exceed limit %d", name, size, limit)
		}
		if offset > fileSize || size > fileSize-offset {
			return fmt.Errorf("%s header table exceeds file size %#x", name, fileSize)
		}
		return nil
	}
	if header.Phnum > maxELFProgramHeaders {
		return fmt.Errorf("program header count %d exceeds limit %d", header.Phnum, maxELFProgramHeaders)
	}
	if header.Phnum != 0 {
		if header.Phoff == 0 {
			return errors.New("program headers are present without a program header table")
		}
		if err := checkTable("program", header.Phoff, header.Phnum, header.Phentsize,
			elf64ProgramHeaderSize, maxELFProgramHeaderBytes); err != nil {
			return err
		}
	}

	if header.Shoff != 0 && header.Shnum == 0 {
		return errors.New("extended ELF section counts are unsupported")
	}
	if header.Shoff == 0 && header.Shnum != 0 {
		return errors.New("section count is non-zero without a section table")
	}
	if header.Shnum > maxELFSections {
		return fmt.Errorf("section count %d exceeds limit %d", header.Shnum, maxELFSections)
	}
	if header.Shnum == 0 {
		return nil
	}
	if err := checkTable("section", header.Shoff, header.Shnum, header.Shentsize,
		elf64SectionHeaderSize, maxELFSectionHeaderBytes); err != nil {
		return err
	}
	if elf.SectionIndex(header.Shstrndx) == elf.SHN_XINDEX {
		return errors.New("extended ELF section-name indexes are unsupported")
	}
	if header.Shstrndx == 0 {
		return nil
	}
	if header.Shstrndx >= header.Shnum {
		return fmt.Errorf("section-name table index %d exceeds section count %d", header.Shstrndx, header.Shnum)
	}

	var nameTable elf.Section64
	sectionEntrySize := uint64(header.Shentsize)
	namesHeader := header.Shoff + uint64(header.Shstrndx)*sectionEntrySize
	if _, err := binary.Decode(data[namesHeader:], binary.LittleEndian, &nameTable); err != nil {
		return fmt.Errorf("decode section-name table header: %w", err)
	}
	if elf.SectionType(nameTable.Type) != elf.SHT_STRTAB {
		return errors.New("section-name table is not a string table")
	}
	if elf.SectionFlag(nameTable.Flags)&elf.SHF_COMPRESSED != 0 {
		return errors.New("compressed ELF section-name tables are unsupported")
	}
	if nameTable.Size > maxELFSectionNameTableSize {
		return fmt.Errorf("section-name table size %d exceeds limit %d", nameTable.Size, maxELFSectionNameTableSize)
	}
	if nameTable.Off > fileSize || nameTable.Size > fileSize-nameTable.Off {
		return fmt.Errorf("section-name table exceeds file size %#x", fileSize)
	}
	names := data[nameTable.Off : nameTable.Off+nameTable.Size]
	var totalNameBytes uint64
	for index := uint64(0); index < uint64(header.Shnum); index++ {
		offset := header.Shoff + index*sectionEntrySize
		nameOffset := uint64(binary.LittleEndian.Uint32(data[offset : offset+4]))
		if nameOffset >= nameTable.Size {
			return fmt.Errorf("section %d name offset %#x exceeds table size %#x", index, nameOffset, nameTable.Size)
		}
		nameLength := bytes.IndexByte(names[nameOffset:], 0)
		if nameLength < 0 {
			return fmt.Errorf("section %d name at offset %#x is not terminated", index, nameOffset)
		}
		totalNameBytes += uint64(nameLength)
		if totalNameBytes > maxELFSectionNameBytes {
			return fmt.Errorf("section names require %d bytes; limit is %d", totalNameBytes, maxELFSectionNameBytes)
		}
	}
	return nil
}
