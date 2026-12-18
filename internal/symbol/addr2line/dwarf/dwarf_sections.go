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
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

const (
	maxDWARFSectionSize   = uint64(1) << 30
	maxAbbrevSectionSize  = uint64(64) << 20
	maxArangesSectionSize = uint64(64) << 20
	maxSectionFileBytes   = uint64(2) << 30
)

var errDWARFSectionNotFound = errors.New("addr2line: dwarf section not found")

// ErrMappingBudget indicates a reservation that can fit after other mappings close.
var ErrMappingBudget = errors.New("addr2line: temporary mapping budget exhausted")

// Reader owns one verified ELF and the section mappings used to resolve
// its PCs. Only decompressed sections count against the mapping budget.
// Failed unmaps remain owned until Close succeeds.
type Reader struct {
	budget          *MappingBudget
	expandInline    bool
	closedErr       error
	path            string
	file            *elf.File
	elfMapping      []byte
	units           compileUnitIndex
	lineIndexes     map[uint64]*lineIndex
	indexBytes      int
	sections        map[string][]byte
	sectionMappings [][]byte
	pendingFile     *os.File // Empty named temporary file whose first unlink failed.
}

// Open prepares the DWARF reader from the caller's verified, open ELF.
// The caller retains the file descriptor. If cleanup fails, the returned
// reader accepts only Close until its outstanding mappings are released.
func Open(input *os.File, budget *MappingBudget, expandInline bool) (*Reader, error) {
	if input == nil || budget == nil {
		return nil, errors.New("addr2line: open requires an ELF file and task mapping budget")
	}
	r := &Reader{
		path:         input.Name(),
		budget:       budget,
		expandInline: expandInline,
		sections:     make(map[string][]byte),
	}
	err := r.mapFile(input)
	if err == nil {
		r.units, err = buildCompileUnitIndex(r)
		if err == nil {
			return r, nil
		}
		err = fmt.Errorf("addr2line: index compile units: %w", err)
	}
	if closeErr := r.Close(); closeErr != nil {
		return r, errors.Join(err, closeErr)
	}
	return nil, err
}

func (r *Reader) readSection(name string) ([]byte, error) {
	if data, ok := r.sections[name]; ok {
		return data, nil
	}
	section, size, compressed, err := r.sectionLayout(name)
	if err != nil {
		return nil, err
	}
	var data []byte
	if compressed {
		data, err = r.mapCompressedSection(section, size)
	} else {
		data, err = r.rawSectionBytes(section)
	}
	if err != nil {
		return nil, err
	}
	r.sections[name] = data
	return data, nil
}

// The index needs the uncompressed .debug_info size without decoding the section.
func (r *Reader) sectionLayout(name string) (section *elf.Section, size uint64, compressed bool, err error) {
	suffix, ok := strings.CutPrefix(name, ".debug_")
	if !ok {
		return nil, 0, false, fmt.Errorf("addr2line: invalid dwarf section name %q", name)
	}

	section = r.file.Section(name)
	if section != nil {
		if section.Type == elf.SHT_NOBITS {
			return nil, 0, false, fmt.Errorf("addr2line: section %q has no file data in %q", name, r.path)
		}
		size = section.Size
		compressed = section.Flags&elf.SHF_COMPRESSED != 0
	} else {
		section = r.file.Section(".zdebug_" + suffix)
		if section == nil {
			return nil, 0, false, fmt.Errorf("%w: %s", errDWARFSectionNotFound, name)
		}
		compressed = true
		raw, err := r.rawSectionBytes(section)
		if err != nil {
			return nil, 0, false, err
		}
		if len(raw) < 12 || string(raw[:4]) != "ZLIB" {
			return nil, 0, false, fmt.Errorf("addr2line: GNU compressed section %q has an invalid header", section.Name)
		}
		size = binary.BigEndian.Uint64(raw[4:12])
	}
	if compressed && size == 0 {
		return nil, 0, false, fmt.Errorf("addr2line: dwarf section %q is empty", section.Name)
	}
	// The canonical name fixes the size limit for every lookup, including
	// legacy .zdebug_ sections cached under the same name.
	limit := maxDWARFSectionSize
	switch name {
	case ".debug_abbrev":
		limit = maxAbbrevSectionSize
	case ".debug_aranges":
		limit = maxArangesSectionSize
	}
	if size > limit {
		return nil, 0, false, fmt.Errorf("addr2line: dwarf section %q size %d exceeds limit %d", section.Name, size, limit)
	}
	return section, size, compressed, nil
}

func (r *Reader) mapCompressedSection(section *elf.Section, declaredSize uint64) (data []byte, err error) {
	reader := section.Open()
	if section.Size != declaredSize {
		return nil, fmt.Errorf("addr2line: dwarf section %q reports size %d after declaring %d", section.Name, section.Size, declaredSize)
	}
	if err := r.budget.reserve(declaredSize); err != nil {
		return nil, err
	}
	var temporary *os.File
	defer func() {
		if temporary != nil {
			if closeErr := temporary.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("addr2line: close temporary dwarf section %q: %w", section.Name, closeErr))
			}
		}
		// A temporary-file close can fail after mmap succeeded.
		if err != nil && data != nil {
			if unmapErr := unix.Munmap(data); unmapErr != nil {
				err = errors.Join(err, fmt.Errorf("addr2line: unmap dwarf section %q: %w", section.Name, unmapErr))
			} else {
				data = nil
			}
		}
		if data == nil {
			err = errors.Join(err, r.budget.release(declaredSize))
		} else {
			r.sectionMappings = append(r.sectionMappings, data)
		}
		if err != nil && (data != nil || r.pendingFile != nil) {
			data = nil
			r.closedErr = fmt.Errorf("%w for %q: %w", addr2line.ErrClosed, r.path, err)
			err = r.closedErr
		}
	}()

	temporary, err = os.CreateTemp("", "huatuo-addr2line-dwarf-*")
	if err != nil {
		return nil, fmt.Errorf("addr2line: create temporary dwarf section: %w", err)
	}
	if err := os.Remove(temporary.Name()); err != nil {
		r.pendingFile = temporary
		temporary = nil
		return nil, fmt.Errorf("addr2line: unlink temporary file %q: %w", r.pendingFile.Name(), err)
	}
	written, err := io.CopyN(temporary, reader, int64(declaredSize))
	if err != nil {
		return nil, fmt.Errorf("addr2line: decode dwarf section %q: decoded size %d does not match declared size %d: %w", section.Name, written, declaredSize, err)
	}
	var extra [1]byte
	extraBytes, tailErr := io.ReadFull(reader, extra[:])
	if extraBytes != 0 {
		return nil, fmt.Errorf("addr2line: decode dwarf section %q: decoded data exceeds declared size %d", section.Name, declaredSize)
	}
	if !errors.Is(tailErr, io.EOF) {
		return nil, fmt.Errorf("addr2line: decode dwarf section %q: %w", section.Name, tailErr)
	}

	data, err = unix.Mmap(int(temporary.Fd()), 0, int(declaredSize), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("addr2line: mmap dwarf section %q: %w", section.Name, err)
	}
	return data, nil
}

// Close releases the reader. A failed unmap remains owned for a later retry.
func (r *Reader) Close() error {
	if r.closedErr == nil {
		r.closedErr = addr2line.ErrClosed
	}
	r.sections = nil
	r.units = compileUnitIndex{}
	if r.lineIndexes != nil {
		r.lineIndexes = nil
		r.budget.indexBytes -= r.indexBytes
		r.indexBytes = 0
	}
	var closeErr error
	if f := r.pendingFile; f != nil {
		// Only retry unlink on the same inode. The name may already have been
		// removed or replaced while this close-only reader was retained.
		info, err := f.Stat()
		if err == nil {
			var named os.FileInfo
			named, err = os.Lstat(f.Name())
			if err == nil && os.SameFile(info, named) {
				err = os.Remove(f.Name())
			}
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		}
		if err == nil {
			r.pendingFile = nil
			err = f.Close()
		}
		if err != nil {
			closeErr = fmt.Errorf("addr2line: release named temporary file %q: %w", f.Name(), err)
		}
	}
	remaining := r.sectionMappings[:0]
	for _, mapping := range r.sectionMappings {
		if err := unix.Munmap(mapping); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("addr2line: unmap temporary dwarf section: %w", err))
			remaining = append(remaining, mapping)
			continue
		}
		closeErr = errors.Join(closeErr, r.budget.release(uint64(len(mapping))))
	}
	clear(r.sectionMappings[len(remaining):])
	r.sectionMappings = remaining
	r.file = nil
	if len(r.elfMapping) != 0 {
		if err := unix.Munmap(r.elfMapping); err != nil {
			return errors.Join(closeErr, fmt.Errorf("addr2line: unmap elf %q: %w", r.path, err))
		}
		r.elfMapping = nil
	}
	r.path = ""
	return closeErr
}

// MappingBudget limits temporary mappings and cached line indexes across
// one serial task. Mappings also have a process-wide limit. The zero value
// is ready to use.
type MappingBudget struct {
	used       uint64
	indexBytes int
}

var processMappingBudget struct {
	mu   sync.Mutex
	used uint64
}

func (b *MappingBudget) reserve(size uint64) error {
	const taskLimit = uint64(1) << 30
	global := &processMappingBudget
	global.mu.Lock()
	defer global.mu.Unlock()

	if size > taskLimit {
		return fmt.Errorf("addr2line: temporary section of %d bytes exceeds task limit %d", size, taskLimit)
	}
	if size > taskLimit-b.used {
		return fmt.Errorf("%w: section of %d bytes exceeds remaining task budget %d", ErrMappingBudget, size, taskLimit-b.used)
	}
	if global.used > maxSectionFileBytes || size > maxSectionFileBytes-global.used {
		return fmt.Errorf("%w: section requires %d bytes with %d already used across the process, limit %d",
			ErrMappingBudget, size, global.used, maxSectionFileBytes)
	}
	b.used += size
	global.used += size
	return nil
}

func (b *MappingBudget) release(size uint64) error {
	global := &processMappingBudget
	global.mu.Lock()
	defer global.mu.Unlock()

	if size > b.used {
		return fmt.Errorf("addr2line: releasing %d bytes exceeds task reservation %d", size, b.used)
	}
	if size > global.used {
		return fmt.Errorf("addr2line: release %d temporary dwarf bytes with only %d reserved", size, global.used)
	}
	b.used -= size
	global.used -= size
	return nil
}
