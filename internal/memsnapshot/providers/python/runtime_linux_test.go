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

package python

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/memsnapshot"
)

func TestInspectModuleSymbolOverflow(t *testing.T) {
	const bias = uint64(0x10000)
	const names = "\x00_PyRuntime\x00Py_Version\x00"
	for _, tc := range []struct {
		name    string
		runtime uint64
		version uint64
		wantErr string
	}{
		{"ordinary", 0x1000, 0x2000, ""},
		{"runtime overflow", ^uint64(0) - bias + 0x1001, 0x2000, "_PyRuntime"},
		{"version overflow", 0x1000, ^uint64(0) - bias + 0x2001, "Py_Version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A minimal shared ELF keeps the test independent of an installed Python.
			header := elf.Header64{
				Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64),
				Version: 1, Ehsize: 64, Phoff: 64, Phentsize: 56, Phnum: 1,
				Shoff: 120, Shentsize: 64, Shnum: 3,
			}
			copy(header.Ident[:], "\x7fELF\x02\x01\x01")
			var data bytes.Buffer
			for _, value := range []any{
				header,
				elf.Prog64{
					Type:   uint32(elf.PT_LOAD),
					Flags:  uint32(elf.PF_R),
					Filesz: 384 + uint64(len(names)),
					Memsz:  384 + uint64(len(names)),
				},
				elf.Section64{},
				elf.Section64{Type: uint32(elf.SHT_STRTAB), Off: 384, Size: uint64(len(names))},
				elf.Section64{Type: uint32(elf.SHT_DYNSYM), Off: 312, Size: 72, Link: 1, Entsize: 24},
				elf.Sym64{},
				elf.Sym64{Name: 1, Shndx: 1, Value: tc.runtime},
				elf.Sym64{Name: 12, Shndx: 1, Value: tc.version},
			} {
				if err := binary.Write(&data, binary.LittleEndian, value); err != nil {
					t.Fatal(err)
				}
			}
			data.WriteString(names)
			path := filepath.Join(t.TempDir(), "libpython3.12.so")
			if err := os.WriteFile(path, data.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			var stat unix.Stat_t
			if err := unix.Stat(path, &stat); err != nil {
				t.Fatal(err)
			}
			raw := sparseMemory{}
			// Valid bytes at a wrapped address must not hide relocation overflow.
			raw.put32(bias+tc.version, 3<<24|12<<16)
			memory := &countingMemory{memoryReader: raw, reads: make(map[uint64]int)}
			target, err := inspectModule(context.Background(), path,
				[]memsnapshot.ProcMap{{
					Start: bias, End: bias + 0x10000, Inode: stat.Ino,
					DevMajor: unix.Major(stat.Dev), DevMinor: unix.Minor(stat.Dev),
				}}, memory)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr+" address overflows") {
					t.Fatalf("error=%v, want %s overflow rejection", err, tc.wantErr)
				}
				if len(memory.reads) != 0 {
					t.Fatalf("read target memory before rejecting overflow: %v", memory.reads)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if target.runtimeAddress != bias+tc.runtime || target.version.minor != 12 {
				t.Fatalf("unexpected relocated runtime: %+v", target)
			}
		})
	}
}

func TestDiscoverRuntimeSymbolErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		offset    uint64
		wantError bool
		reason    string
	}{
		{"read failure", 4096, true, "EOF"},
		{"no runtime symbol", 256, false, "no mapped module exports _PyRuntime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only the symbol table varies, so failures must survive runtime discovery.
			header := elf.Header64{
				Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64),
				Version: 1, Ehsize: 64, Shoff: 64, Shentsize: 64, Shnum: 3,
			}
			copy(header.Ident[:], "\x7fELF\x02\x01\x01")
			var data bytes.Buffer
			for _, value := range []any{
				header,
				elf.Section64{},
				elf.Section64{Type: uint32(elf.SHT_STRTAB), Off: 280, Size: 1},
				elf.Section64{Type: uint32(elf.SHT_DYNSYM), Off: tc.offset, Size: 24, Link: 1, Entsize: 24},
				elf.Sym64{},
				uint8(0),
			} {
				if err := binary.Write(&data, binary.LittleEndian, value); err != nil {
					t.Fatal(err)
				}
			}
			procRoot := t.TempDir()
			pidRoot := filepath.Join(procRoot, "42")
			if err := os.Mkdir(pidRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(procRoot, "python")
			if err := os.WriteFile(path, data.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path, filepath.Join(pidRoot, "exe")); err != nil {
				t.Fatal(err)
			}
			var stat unix.Stat_t
			if err := unix.Stat(path, &stat); err != nil {
				t.Fatal(err)
			}
			maps := fmt.Sprintf("10000-20000 r--p 00000000 %x:%x %d %s\n", unix.Major(stat.Dev), unix.Minor(stat.Dev), stat.Ino, path)
			if err := os.WriteFile(filepath.Join(pidRoot, "maps"), []byte(maps), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := discoverRuntime(context.Background(), procRoot, 42, nil)
			result, snapshotErr := snapshotResult(nil, err)
			if tc.wantError {
				if !errors.Is(snapshotErr, io.EOF) {
					t.Fatalf("original ELF read error lost: %v", snapshotErr)
				}
				if result != nil || snapshotErr == nil || !errors.Is(snapshotErr, err) ||
					!strings.Contains(snapshotErr.Error(), tc.reason) {
					t.Fatalf("snapshot = %+v, %v, want discovery error containing %q", result, snapshotErr, tc.reason)
				}
				return
			}
			if snapshotErr != nil || result == nil || result.Status != memsnapshot.SnapshotStatusUnavailable ||
				!strings.Contains(result.StatusReason, tc.reason) {
				t.Fatalf("snapshot = %+v, %v, want unavailable containing %q", result, snapshotErr, tc.reason)
			}
		})
	}
}

type countingMemory struct {
	memoryReader
	reads map[uint64]int
}

func (m *countingMemory) read(address uint64, size int) ([]byte, error) {
	m.reads[address]++
	return m.memoryReader.read(address, size)
}

func TestInspectModuleMappedVersion(t *testing.T) {
	const names = "\x00_PyRuntime\x00Py_Version\x00"
	for _, tc := range []struct {
		name          string
		mappedPath    string
		versionSymbol bool
		wantMinor     int
		wantErr       bool
	}{
		{"executable", "/usr/bin/python3.10", false, 10, false},
		{"deleted executable", "/usr/bin/python3.10 (deleted)", false, 10, false},
		{"library", "/usr/lib/libpython3.9.so.1.0", false, 9, false},
		{"unversioned mapping", "/usr/bin/python3", false, 0, true},
		{"symbol takes precedence", "/usr/bin/python3.10", true, 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The opened procfs path has no version; only the mapping retains it.
			fd, err := unix.MemfdCreate("exe", unix.MFD_CLOEXEC)
			if err != nil {
				t.Fatal(err)
			}
			module := os.NewFile(uintptr(fd), "exe")
			defer module.Close()
			header := elf.Header64{
				Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64),
				Version: 1, Ehsize: 64, Shoff: 64, Shentsize: 64, Shnum: 3,
			}
			copy(header.Ident[:], "\x7fELF\x02\x01\x01")
			versionSection := uint16(elf.SHN_UNDEF)
			if tc.versionSymbol {
				versionSection = 1
			}
			var data bytes.Buffer
			for _, value := range []any{
				header,
				elf.Section64{},
				elf.Section64{Type: uint32(elf.SHT_STRTAB), Off: 328, Size: uint64(len(names))},
				elf.Section64{Type: uint32(elf.SHT_DYNSYM), Off: 256, Size: 72, Link: 1, Entsize: 24},
				elf.Sym64{},
				elf.Sym64{Name: 1, Shndx: 1, Value: 0x1000},
				elf.Sym64{Name: 12, Shndx: versionSection, Value: 0x2000},
			} {
				if err := binary.Write(&data, binary.LittleEndian, value); err != nil {
					t.Fatal(err)
				}
			}
			data.WriteString(names)
			if _, err := module.Write(data.Bytes()); err != nil {
				t.Fatal(err)
			}
			var stat unix.Stat_t
			if err := unix.Fstat(fd, &stat); err != nil {
				t.Fatal(err)
			}
			memory := sparseMemory{}
			memory.put32(0x2000, 3<<24|12<<16)
			target, err := inspectModule(t.Context(), fmt.Sprintf("/proc/self/fd/%d", fd),
				[]memsnapshot.ProcMap{{
					Start: 0x1000, End: 0x3000, Inode: stat.Ino,
					DevMajor: unix.Major(stat.Dev), DevMinor: unix.Minor(stat.Dev),
					Path: tc.mappedPath,
				}}, memory)
			if tc.wantErr {
				if !errors.Is(err, errUnsupportedRuntime) {
					t.Fatalf("error = %v, want unsupported runtime", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if target.version.minor != tc.wantMinor || target.runtimeAddress != 0x1000 {
				t.Fatalf("runtime = %+v, want Python 3.%d at 0x1000", target, tc.wantMinor)
			}
		})
	}
}
