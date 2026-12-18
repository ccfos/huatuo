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
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const maxELFFileSize = uint64(4) << 30

func (r *Reader) mapFile(input *os.File) error {
	path := r.path
	info, err := input.Stat()
	if err != nil {
		return fmt.Errorf("addr2line: stat elf %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("addr2line: elf %q is not a regular file", path)
	}
	if info.Size() <= 0 {
		return fmt.Errorf("addr2line: elf %q is empty", path)
	}
	fileSize := uint64(info.Size())
	if fileSize > maxELFFileSize {
		return fmt.Errorf("addr2line: elf %q size %d exceeds limit %d", path, fileSize, maxELFFileSize)
	}
	if uint64(int(fileSize)) != fileSize {
		return fmt.Errorf("addr2line: elf %q size %d exceeds address space", path, fileSize)
	}
	r.elfMapping, err = unix.Mmap(int(input.Fd()), 0, int(fileSize), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return fmt.Errorf("addr2line: mmap elf %q: %w", path, err)
	}
	if err := validateELFMetadata(r.elfMapping); err != nil {
		return fmt.Errorf("addr2line: validate elf %q metadata: %w", path, err)
	}
	r.file, err = elf.NewFile(bytes.NewReader(r.elfMapping))
	if err != nil {
		return fmt.Errorf("addr2line: parse elf %q: %w", path, err)
	}
	for _, section := range r.file.Sections {
		if section.Type == elf.SHT_NOBITS {
			continue
		}
		if _, err := r.rawSectionBytes(section); err != nil {
			return fmt.Errorf("addr2line: validate elf %q: %w", path, err)
		}
	}
	return nil
}

func (r *Reader) rawSectionBytes(section *elf.Section) ([]byte, error) {
	if section.Type == elf.SHT_NOBITS {
		return nil, fmt.Errorf("addr2line: section %q has no file data", section.Name)
	}
	fileSize := uint64(len(r.elfMapping))
	if section.Offset > fileSize || section.FileSize > fileSize-section.Offset {
		return nil, fmt.Errorf(
			"addr2line: section %q range [%#x,%#x) exceeds file size %#x",
			section.Name, section.Offset, section.Offset+section.FileSize, fileSize,
		)
	}
	end := section.Offset + section.FileSize
	return r.elfMapping[section.Offset:end:end], nil
}

// KernelText checks the required line sections and returns the link address and size of .text.
// A separate debug ELF may retain the section header without its code bytes.
func (r *Reader) KernelText() (addr, size uint64, err error) {
	if r.closedErr != nil {
		return 0, 0, r.closedErr
	}

	// These sections are decoded lazily. Reject incomplete candidates before
	// they can hide a usable vmlinux with the same build ID.
	for _, name := range []string{".debug_abbrev", ".debug_line"} {
		_, length, _, err := r.sectionLayout(name)
		if err != nil {
			return 0, 0, err
		}
		if length == 0 {
			return 0, 0, fmt.Errorf("addr2line: section %q has no data in %q", name, r.path)
		}
	}

	const flags = elf.SHF_ALLOC | elf.SHF_EXECINSTR
	for _, sec := range r.file.Sections {
		if sec.Name != ".text" {
			continue
		}
		if size != 0 {
			return 0, 0, fmt.Errorf("addr2line: multiple .text sections in %q", r.path)
		}
		if sec.Flags&flags != flags || sec.Addr == 0 || sec.Size == 0 || sec.Size > ^uint64(0)-sec.Addr {
			return 0, 0, fmt.Errorf("addr2line: invalid executable .text in %q", r.path)
		}
		addr, size = sec.Addr, sec.Size
	}
	if size == 0 {
		return 0, 0, fmt.Errorf("addr2line: missing .text in %q", r.path)
	}
	return addr, size, nil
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

func validateELFMetadata(data []byte) error {
	var header elf.Header64
	if _, err := binary.Decode(data, binary.LittleEndian, &header); err != nil {
		return fmt.Errorf("ELF header is truncated: size %d", len(data))
	}
	ident := header.Ident
	switch {
	case string(ident[:4]) != elf.ELFMAG:
		return fmt.Errorf("invalid ELF magic % x", data[:4])
	case elf.Class(ident[elf.EI_CLASS]) != elf.ELFCLASS64:
		return fmt.Errorf("unsupported class %s", elf.Class(ident[elf.EI_CLASS]))
	case elf.Data(ident[elf.EI_DATA]) != elf.ELFDATA2LSB:
		return fmt.Errorf("unsupported byte order %s", elf.Data(ident[elf.EI_DATA]))
	case elf.Version(ident[elf.EI_VERSION]) != elf.EV_CURRENT:
		return fmt.Errorf("unsupported identifier version %d", ident[elf.EI_VERSION])
	case elf.Type(header.Type) != elf.ET_EXEC && elf.Type(header.Type) != elf.ET_DYN:
		return fmt.Errorf("unsupported type %s", elf.Type(header.Type))
	case elf.Machine(header.Machine) != elf.EM_X86_64:
		return fmt.Errorf("unsupported machine %s", elf.Machine(header.Machine))
	case elf.Version(header.Version) != elf.EV_CURRENT:
		return fmt.Errorf("unsupported header version %d", header.Version)
	case header.Ehsize != elf64HeaderSize:
		return fmt.Errorf("ELF header size %d does not equal %d", header.Ehsize, elf64HeaderSize)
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
