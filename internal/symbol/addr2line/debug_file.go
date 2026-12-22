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
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/procfs/sysfs"
)

const maxELFNoteBytes = 1 << 20

var errNoBuildID = errors.New("GNU build ID absent")

// collectBuildID rejects conflicting GNU notes, including notes in overlapping ELF views.
func collectBuildID(data []byte, order binary.ByteOrder, align uint64, id *[]byte) error {
	align = max(align, 4)
	if align != 4 && align != 8 {
		return fmt.Errorf("unsupported ELF note alignment %d", align)
	}
	for len(data) != 0 {
		if len(data) < 12 {
			return errors.New("truncated ELF note header")
		}
		nameEnd := 12 + uint64(order.Uint32(data))
		descStart := (nameEnd + align - 1) &^ (align - 1)
		descEnd := descStart + uint64(order.Uint32(data[4:]))
		next := (descEnd + align - 1) &^ (align - 1)
		if next > uint64(len(data)) {
			return errors.New("truncated ELF note payload")
		}
		if order.Uint32(data[8:]) == 3 && string(data[12:nameEnd]) == "GNU\x00" {
			desc := data[descStart:descEnd]
			if len(desc) == 0 || len(desc) > 64 {
				return fmt.Errorf("invalid GNU build ID length %d", len(desc))
			}
			if *id == nil {
				*id = bytes.Clone(desc)
			} else if !bytes.Equal(*id, desc) {
				return errors.New("conflicting GNU build IDs")
			}
		}
		data = data[next:]
	}
	return nil
}

// readFileBuildID reads only fixed-size headers and bounded note data. In particular
// locating a separate debug file does not require decoding its section-name table.
func readFileBuildID(fd *os.File, typ elf.Type) ([]byte, error) {
	info, err := fd.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular ELF file")
	}
	var hdr elf.Header64
	sr := io.NewSectionReader(fd, 0, 1<<63-1)
	if err := binary.Read(sr, binary.LittleEndian, &hdr); err != nil {
		return nil, err
	}
	if string(hdr.Ident[:4]) != elf.ELFMAG || elf.Class(hdr.Ident[elf.EI_CLASS]) != elf.ELFCLASS64 ||
		elf.Data(hdr.Ident[elf.EI_DATA]) != elf.ELFDATA2LSB || elf.Machine(hdr.Machine) != elf.EM_X86_64 ||
		elf.Version(hdr.Ident[elf.EI_VERSION]) != elf.EV_CURRENT || elf.Version(hdr.Version) != elf.EV_CURRENT ||
		hdr.Ehsize != uint16(binary.Size(hdr)) {
		return nil, errors.New("expected a little-endian x86-64 ELF")
	}
	actual := elf.Type(hdr.Type)
	if typ == elf.ET_NONE {
		if actual != elf.ET_EXEC && actual != elf.ET_DYN {
			return nil, fmt.Errorf("unsupported kernel ELF type %s", actual)
		}
	} else if actual != typ {
		return nil, fmt.Errorf("ELF type %s differs from expected %s", actual, typ)
	}
	if hdr.Phnum > 4096 || hdr.Shnum >= uint16(elf.SHN_LORESERVE) {
		return nil, errors.New("ELF header count exceeds supported range")
	}

	var id []byte
	remaining := uint64(maxELFNoteBytes)
	readNotes := func(offset, size, align uint64) error {
		if size > remaining || offset > 1<<63-1-size {
			return errors.New("ELF notes exceed the read budget or file offset range")
		}
		remaining -= size
		buf := make([]byte, int(size))
		if _, err := fd.ReadAt(buf, int64(offset)); err != nil {
			return err
		}
		return collectBuildID(buf, binary.LittleEndian, align, &id)
	}

	err = scanNoteHeaders(fd, hdr.Phoff, hdr.Phnum, hdr.Phentsize, func(p elf.Prog64) error {
		if elf.ProgType(p.Type) == elf.PT_NOTE && p.Filesz > 0 {
			return readNotes(p.Off, p.Filesz, p.Align)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = scanNoteHeaders(fd, hdr.Shoff, hdr.Shnum, hdr.Shentsize, func(s elf.Section64) error {
		if elf.SectionType(s.Type) != elf.SHT_NOTE {
			return nil
		}
		if elf.SectionFlag(s.Flags)&elf.SHF_COMPRESSED != 0 {
			return errors.New("compressed ELF notes are unsupported")
		}
		return readNotes(s.Off, s.Size, s.Addralign)
	})
	if err != nil {
		return nil, err
	}
	if id == nil {
		return nil, errNoBuildID
	}
	return id, nil
}

// The caller bounds both counts. Decode one record at a time from the raw
// table without loading section names or keeping a second, decoded table.
func scanNoteHeaders[T elf.Prog64 | elf.Section64](fd *os.File, offset uint64, count, entrySize uint16, visit func(T) error) error {
	if count == 0 {
		if offset != 0 {
			return errors.New("extended or inconsistent ELF table count")
		}
		return nil
	}
	var header T
	size := uint64(count) * uint64(entrySize)
	if int(entrySize) != binary.Size(header) || offset == 0 || offset > 1<<63-1-size {
		return errors.New("invalid ELF header table layout")
	}
	buf := make([]byte, size)
	if _, err := fd.ReadAt(buf, int64(offset)); err != nil {
		return err
	}
	for len(buf) != 0 {
		n, err := binary.Decode(buf, binary.LittleEndian, &header)
		if err != nil {
			return err
		}
		if err := visit(header); err != nil {
			return err
		}
		buf = buf[n:]
	}
	return nil
}

// OpenMatchingDebugFile opens a debug ELF with the expected GNU build ID and type.
// For vmlinux, elf.ET_NONE accepts both ET_EXEC and ET_DYN. The caller closes the file.
func OpenMatchingDebugFile(path string, id []byte, typ elf.Type) (*os.File, error) {
	// O_NONBLOCK lets a malformed local candidate (such as a FIFO) fail promptly.
	fd, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	got, err := readFileBuildID(fd, typ)
	if err == nil && !bytes.Equal(got, id) {
		err = fmt.Errorf("GNU build ID %x differs from expected %x", got, id)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("validate debug ELF %q: %w", path, err), fd.Close())
	}
	return fd, nil
}

func buildIDDebugPath(id []byte) string {
	return fmt.Sprintf("/usr/lib/debug/.build-id/%02x/%x.debug", id[0], id[1:])
}

// SelectUserDebugFile uses runELF, the ELF view of runFD, to look for a nonempty
// .debug_info or .zdebug_info section. If neither is present, it opens a matching
// debug ELF. The caller validates DWARF and closes only the separately opened file.
func SelectUserDebugFile(runFD *os.File, runELF *elf.File) (*os.File, error) {
	for _, name := range []string{".debug_info", ".zdebug_info"} {
		if s := runELF.Section(name); s != nil && s.Type == elf.SHT_PROGBITS && s.Size != 0 {
			return runFD, nil
		}
	}
	id, err := readFileBuildID(runFD, runELF.Type)
	if err != nil {
		return nil, fmt.Errorf("read build ID of running ELF %q: %w", runFD.Name(), err)
	}
	return OpenMatchingDebugFile(buildIDDebugPath(id), id, runELF.Type)
}

// KernelDebugCandidates returns the running kernel's GNU build ID and candidate
// vmlinux paths in lookup order. Each candidate still needs a build ID check.
func KernelDebugCandidates() ([]byte, []string, error) {
	id, err := readSysfsBuildID(sysfs.Path("kernel", "notes"))
	if err != nil {
		return nil, nil, err
	}
	paths := []string{buildIDDebugPath(id)}
	var uts unix.Utsname
	if err := unix.Uname(&uts); err == nil {
		release := unix.ByteSliceToString(uts.Release[:])
		if release != "" && filepath.Base(release) == release && release != "." && release != ".." {
			paths = append(paths, filepath.Join("/usr/lib/debug/boot", "vmlinux-"+release),
				filepath.Join("/usr/lib/debug/lib/modules", release, "vmlinux"))
		}
	}

	return id, paths, nil
}

func readSysfsBuildID(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxELFNoteBytes+1))
	if err := errors.Join(readErr, f.Close()); err != nil {
		return nil, fmt.Errorf("read notes %q: %w", path, err)
	}
	if len(data) > maxELFNoteBytes {
		return nil, fmt.Errorf("notes %q exceed %d bytes", path, maxELFNoteBytes)
	}
	var id []byte
	if err := collectBuildID(data, binary.NativeEndian, 4, &id); err != nil {
		return nil, fmt.Errorf("read notes %q: %w", path, err)
	}
	if id == nil {
		return nil, fmt.Errorf("read notes %q: %w", path, errNoBuildID)
	}
	return id, nil
}
