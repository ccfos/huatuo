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
	"debug/elf"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const maxELFFileSize = uint64(4) << 30

// ErrELFTooLarge allows callers with a bounded section reader to skip mmap.
var ErrELFTooLarge = errors.New("ELF exceeds mapping limit")

// ELFMapping owns a read-only mapping. The caller keeps ownership of the file.
type ELFMapping []byte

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
