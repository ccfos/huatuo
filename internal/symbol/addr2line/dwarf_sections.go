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
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"sync"
)

// DWARFReader owns the backing bytes of data until Close.
type DWARFReader struct {
	data         *dwarf.Data
	mapping      ELFMapping
	text         *elf.Section
	hasLines     bool
	expandInline bool
	budget       *MappingBudget
	copied       uint64
}

// NewDWARFReader borrows input only during initialization. A non-nil reader
// returned with an error still owns a mapping and must be closed again.
func NewDWARFReader(input *os.File, budget *MappingBudget, expandInline bool) (*DWARFReader, error) {
	if input == nil || budget == nil {
		return nil, errors.New("DWARF requires an ELF file and copy budget")
	}
	mapping, err := MapELF(input)
	if err != nil {
		return nil, err
	}
	r := &DWARFReader{
		mapping:      mapping,
		budget:       budget,
		expandInline: expandInline,
	}
	if err := r.load(); err != nil {
		err = fmt.Errorf("load DWARF from %q: %w", input.Name(), err)
		if closeErr := r.Close(); closeErr != nil {
			return r, errors.Join(err, closeErr)
		}
		return nil, err
	}
	return r, nil
}

func (r *DWARFReader) load() (err error) {
	defer r.mapping.RecoverReadFault(debug.SetPanicOnFault(true), &err)
	if err := validateELFMetadata(r.mapping); err != nil {
		return err
	}
	f, err := elf.NewFile(bytes.NewReader(r.mapping))
	if err != nil {
		return err
	}
	var copied, relocationBytes, relocationCount uint64
	var fallback bool
	sections := make(map[string][]byte)
	for _, s := range f.Sections {
		if s.Name == ".text" {
			if r.text != nil {
				return errors.New("multiple .text sections")
			}
			r.text = s
		}
		isRelocation := s.Type == elf.SHT_REL || s.Type == elf.SHT_RELA //nolint:misspell // Standard ELF section type with explicit addends.
		if f.Type != elf.ET_EXEC && isRelocation && uint64(s.Info) < uint64(len(f.Sections)) {
			target := f.Sections[s.Info].Name
			if strings.HasPrefix(target, ".debug_") || strings.HasPrefix(target, ".zdebug_") {
				if _, err := r.mapping.SectionBytes(s); err != nil {
					return err
				}
				if strings.HasPrefix(s.Name, ".zdebug") {
					return fmt.Errorf("cannot bound legacy compressed relocation section %q", s.Name)
				}
				if s.Size > maxTaskCopyBytes {
					return fmt.Errorf("%s exceeds relocation limit", s.Name)
				}
				relocationBytes += s.Size
				relocationCount++
				fallback = true
			}
		}
		name := s.Name
		legacy := strings.HasPrefix(name, ".zdebug_")
		if !legacy && !strings.HasPrefix(name, ".debug_") {
			continue
		}
		raw, err := r.mapping.SectionBytes(s)
		if err != nil {
			return err
		}
		size := s.Size
		if legacy {
			if len(raw) < 12 || string(raw[:4]) != "ZLIB" {
				return fmt.Errorf("invalid %s compression header", name)
			}
			size = binary.BigEndian.Uint64(raw[4:12])
			name = ".debug_" + strings.TrimPrefix(name, ".zdebug_")
		}
		if legacy || s.Flags&elf.SHF_COMPRESSED != 0 {
			fallback = true
		}
		if size > maxTaskCopyBytes || name == ".debug_abbrev" && size > 64<<20 {
			return fmt.Errorf("%s exceeds DWARF section limit", name)
		}
		copied += size
		if len(raw) > 0 && size > 0 {
			sections[name] = raw
		}
	}
	r.hasLines = sections[".debug_line"] != nil
	for _, name := range []string{".debug_abbrev", ".debug_info"} {
		if sections[name] == nil {
			return fmt.Errorf("missing or empty %s", name)
		}
	}
	// Only debug/elf can apply file-specific relocations. Its DWARF method
	// copies the sections, so account for their expanded sizes before loading.
	if fallback {
		return r.loadCopiedSections(f, copied, relocationBytes, relocationCount)
	}
	r.data, err = dwarf.New(sections[".debug_abbrev"], nil, nil, sections[".debug_info"], sections[".debug_line"], nil, sections[".debug_ranges"], sections[".debug_str"])
	if err != nil {
		return err
	}
	for _, name := range []string{".debug_addr", ".debug_line_str", ".debug_str_offsets", ".debug_rnglists"} {
		if err := r.data.AddSection(name, sections[name]); err != nil {
			return err
		}
	}
	// DWARF 4 permits multiple independent type units in separate sections.
	for i, s := range f.Sections {
		if s.Name == ".debug_types" {
			raw, err := r.mapping.SectionBytes(s)
			if err != nil {
				return err
			}
			if err := r.data.AddTypes(fmt.Sprintf("types-%d", i), raw); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *DWARFReader) loadCopiedSections(f *elf.File, copied, relocationBytes, relocationCount uint64) error {
	if err := r.budget.reserve(copied + relocationBytes); err != nil {
		return err
	}
	r.copied = copied + relocationBytes
	if relocationCount != 0 {
		limit := (maxTaskCopyBytes - r.copied) / relocationCount
		perCopy, err := r.mapping.relocationSymbolBytes(f, limit)
		if err != nil {
			return err
		}
		if perCopy > limit {
			return fmt.Errorf("DWARF relocation symbols exceed task limit of %d bytes per copy", limit)
		}
		symbolBytes := perCopy * relocationCount
		if err := r.budget.reserve(symbolBytes); err != nil {
			return err
		}
		r.copied += symbolBytes
	}
	var err error
	r.data, err = f.DWARF()
	// Only the debug sections remain referenced after relocation.
	if r.copied > copied {
		if releaseErr := r.budget.release(r.copied - copied); releaseErr != nil {
			return errors.Join(err, releaseErr)
		}
		r.copied = copied
	}
	return err
}

// debug/elf reads both tables and builds []elf.Symbol for every relocation
// section. Count duplicate names separately and stop once the limit is exceeded.
func (m ELFMapping) relocationSymbolBytes(f *elf.File, limit uint64) (uint64, error) {
	sym := f.SectionByType(elf.SHT_SYMTAB)
	if sym == nil || sym.Size < elf.Sym64Size || sym.Size%elf.Sym64Size != 0 || sym.Entsize != elf.Sym64Size {
		return 0, errors.New("missing or invalid ELF64 symbol table for DWARF relocation")
	}
	if sym.Link == 0 || uint64(sym.Link) >= uint64(len(f.Sections)) {
		return 0, errors.New("invalid DWARF relocation string table link")
	}
	str := f.Sections[sym.Link]
	if str.Type != elf.SHT_STRTAB || str.Size == 0 {
		return 0, errors.New("invalid DWARF relocation string table")
	}
	for _, s := range []*elf.Section{sym, str} {
		if s.Flags&elf.SHF_COMPRESSED != 0 || strings.HasPrefix(s.Name, ".zdebug") {
			return 0, fmt.Errorf("cannot bound compressed relocation table %q", s.Name)
		}
	}
	symbols, err := m.SectionBytes(sym)
	if err != nil {
		return 0, err
	}
	names, err := m.SectionBytes(str)
	if err != nil {
		return 0, err
	}

	if names[0] != 0 || names[len(names)-1] != 0 {
		return 0, errors.New("invalid DWARF relocation string table delimiters")
	}

	// Skip the null symbol. Charge for each decoded elf.Symbol and allocation
	// overhead before adding its name. Bound each copy before multiplying.
	const bytesPerSymbol = 128
	needed := uint64(len(symbols)) + uint64(len(names))
	symbols = symbols[elf.Sym64Size:]
	needed += uint64(len(symbols)/elf.Sym64Size) * bytesPerSymbol
	if needed > limit {
		return needed, nil
	}
	for ; len(symbols) > 0; symbols = symbols[elf.Sym64Size:] {
		offset := f.ByteOrder.Uint32(symbols)
		if uint64(offset) >= uint64(len(names)) {
			return 0, errors.New("invalid DWARF relocation symbol name offset")
		}
		name := names[offset:]
		end := min(uint64(len(name)), limit-needed+1)
		n := bytes.IndexByte(name[:end], 0)
		if n < 0 {
			return needed + end, nil
		}
		needed += uint64(n)
	}
	return needed, nil
}

// KernelText returns the executable link range, including for separate debug ELFs.
func (r *DWARFReader) KernelText() (uint64, uint64, error) {
	if r.data == nil {
		return 0, 0, ErrClosed
	}
	if !r.hasLines {
		return 0, 0, errors.New("vmlinux has no .debug_line")
	}
	s := r.text
	const flags = elf.SHF_ALLOC | elf.SHF_EXECINSTR
	if s == nil || s.Flags&flags != flags || s.Addr == 0 || s.Size == 0 || s.Size > ^uint64(0)-s.Addr {
		return 0, 0, errors.New("invalid executable .text")
	}
	return s.Addr, s.Size, nil
}

func (r *DWARFReader) Close() error {
	r.data = nil
	r.text = nil
	if r.copied != 0 {
		if err := r.budget.release(r.copied); err != nil {
			return err
		}
		r.copied = 0
	}
	return r.mapping.Close()
}

const (
	maxProcessCopyBytes = uint64(2) << 30
	maxTaskCopyBytes    = uint64(1) << 30
)

// ErrMappingBudget marks a retryable shortage of space for copied DWARF sections.
var ErrMappingBudget = errors.New("addr2line: DWARF copy budget exhausted")

// MappingBudget limits copied sections within one serialized resolver task.
type MappingBudget struct {
	used uint64
}

var processMappingBudget struct {
	mu   sync.Mutex
	used uint64
}

func (b *MappingBudget) reserve(size uint64) error {
	global := &processMappingBudget
	global.mu.Lock()
	defer global.mu.Unlock()

	if size > maxTaskCopyBytes {
		return fmt.Errorf("addr2line: copied section of %d bytes exceeds task limit %d", size, maxTaskCopyBytes)
	}
	if size > maxTaskCopyBytes-b.used {
		return fmt.Errorf("%w: section of %d bytes exceeds remaining task budget %d", ErrMappingBudget, size, maxTaskCopyBytes-b.used)
	}
	if global.used > maxProcessCopyBytes || size > maxProcessCopyBytes-global.used {
		return fmt.Errorf("%w: section requires %d bytes with %d already used across the process, limit %d",
			ErrMappingBudget, size, global.used, maxProcessCopyBytes)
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
		return fmt.Errorf("addr2line: release %d copied DWARF bytes with only %d reserved", size, global.used)
	}
	b.used -= size
	global.used -= size
	return nil
}
