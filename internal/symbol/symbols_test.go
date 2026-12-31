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
	"bufio"
	"bytes"
	"cmp"
	"compress/zlib"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

func setupTempProcRoot(t *testing.T) string {
	t.Helper()
	tmpRoot := t.TempDir()
	originalPrefix := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(tmpRoot)
	t.Cleanup(func() { procfs.RootPrefix(originalPrefix) })
	return tmpRoot
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func newTestResolver(t *testing.T, mode KernelLineMode) *Resolver {
	t.Helper()
	r := NewResolver(mode)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})

	return r
}

func TestKernelLineMode(t *testing.T) {
	for _, mode := range []KernelLineMode{-1, 0, 1, 2, 3} {
		if err := mode.Validate(); (err == nil) != (mode >= 0 && mode <= 2) {
			t.Errorf("mode %d validation: %v", mode, err)
		}
		if mode.KernelLinesEnabled() != (mode == 1 || mode == 2) {
			t.Errorf("mode %d kernel lines: %t", mode, mode.KernelLinesEnabled())
		}
	}
}

func TestFormatFramesByPCPreservesPCsOnFailure(t *testing.T) {
	r := NewResolver(KernelLinesDisabled)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	stack := r.Symbolize(0, []uint64{0x10, 0x20, 0, 0x30})
	want := [][]types.ProfileFrame{{{Name: "0x10"}}, {{Name: "0x20"}}}
	if got := stack.FormatFramesByPC(); !errors.Is(stack.Err, ErrResolverClosed) || !reflect.DeepEqual(got, want) {
		t.Fatalf("closed resolver returned %v, %v", got, stack.Err)
	}
}

func TestFormatFramesByPCPreservesPhysicalFrames(t *testing.T) {
	stack := ResolvedStack{
		PCs:    []uint64{1, 2, 3},
		Frames: make([]ResolvedFrame, 3),
	}
	stack.Frames[0].Symbol = &symbol{Name: "no_lines"}
	stack.Frames[1].Symbol = &symbol{Name: "outer"}
	stack.Frames[1].LineInfo.Frames = []types.ProfileFrame{
		{
			Name: "leaf",
			File: "leaf.c",
			Line: 7,
		},
		{
			Name: "alias",
			File: "main.c",
			Line: 10,
		},
	}
	locations := stack.FormatFramesByPC()
	want := [][]types.ProfileFrame{
		{{Name: "no_lines"}},
		{{
			Name: "leaf",
			File: "leaf.c",
			Line: 7,
		}, {
			Name: "outer",
			File: "main.c",
			Line: 10,
		}},
		{{Name: "0x3"}},
	}
	if !reflect.DeepEqual(locations, want) || stack.Frames[1].LineInfo.Frames[1].Name != "alias" {
		t.Fatalf("event frames = %+v, source = %+v", locations, stack.Frames[1].LineInfo.Frames)
	}
	var output bytes.Buffer
	if err := WriteStackLocations(&output, locations); err != nil {
		t.Fatal(err)
	}
	const text = "\t#0   no_lines\n\t#1   outer\n\t#2   0x3\n" +
		"\t  #1 \"leaf\" \"leaf.c\":7\n\t  #1 \"outer\" \"main.c\":10\n"
	if output.String() != text {
		t.Errorf("printed stack = %q, want %q", output.String(), text)
	}
}

func TestFormatAllFramesPreservesInlineFramesBeyondBatchLimits(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		pcs, depth, pathBytes int
	}{
		{
			name:      "text",
			pcs:       20,
			depth:     38,
			pathBytes: 1024,
		},
		{
			name:      "frames",
			pcs:       65,
			depth:     64,
			pathBytes: 8,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := strings.Repeat("x", tc.pathBytes)
			stack := ResolvedStack{
				PCs:    make([]uint64, tc.pcs),
				Frames: make([]ResolvedFrame, tc.pcs),
			}
			for i := range stack.PCs {
				stack.PCs[i] = uint64(i + 1)
				chain := make([]types.ProfileFrame, tc.depth)
				for j := range chain {
					chain[j] = types.ProfileFrame{
						Name: "work",
						File: path,
						Line: int64(i*tc.depth + j + 1),
					}
				}
				stack.Frames[i].LineInfo = addr2line.SourceLines{
					Frames:    chain,
					FullChain: true,
				}
			}

			profile := stack.FormatBatchFrames()
			size := 0
			for _, frame := range profile {
				size += len(frame.Name) + len(frame.File)
			}
			total := tc.pcs * tc.depth
			if len(profile) < tc.pcs || len(profile) >= total || len(profile) > types.MaxProfileSampleFrames || size > types.MaxProfileBatchTextBytes/2 {
				t.Fatalf("profile retained %d of %d frames with %d text bytes", len(profile), total, size)
			}

			expanded := stack.FormatAllFrames()
			if len(expanded) != total {
				t.Fatalf("expanded %d frames, want %d", len(expanded), total)
			}
			for i, frame := range expanded {
				if frame.Line != int64(total-i) || frame.Name != "work" || frame.File != path {
					t.Fatalf("frame %d: got %q line %d, want work line %d with original path", i, frame.Name, frame.Line, total-i)
				}
			}
		})
	}
}

func TestFormatFramesReservesPhysicalPCs(t *testing.T) {
	pcs := []uint64{1, 2, 3, 0, 4}
	frames := make([]ResolvedFrame, 3)
	frames[0].Symbol = &symbol{Name: "outer"}
	frames[0].LineInfo.Frames = []types.ProfileFrame{
		{
			Name: "leaf",
			File: "main.c",
			Line: 4,
		},
		{
			Name: "outer",
			File: "main.c",
			Line: 9,
		},
	}
	frames[1].Symbol = &symbol{Name: strings.Repeat("x", 1<<20)}

	want := []types.ProfileFrame{
		{Name: "0x3"},
		{Name: "0x2"},
		{
			Name: "outer",
			File: "main.c",
			Line: 4,
		},
	}
	if got := formatFrames(pcs, frames, 3, 1<<20); !slices.Equal(got, want) {
		t.Errorf("limited frames = %+v, want %+v", got, want)
	}

	want = []types.ProfileFrame{
		{Name: "0x3"},
		{Name: "0x2"},
		{
			Name: "outer",
			File: "main.c",
			Line: 9,
		},
		{
			Name: "leaf",
			File: "main.c",
			Line: 4,
		},
	}
	if got := formatFrames(pcs, frames, 4, 1<<20); !slices.Equal(got, want) {
		t.Errorf("expanded frames = %+v, want %+v", got, want)
	}
}

func TestFormatFramesKernelTextBudget(t *testing.T) {
	pcs := []uint64{1, math.MaxUint64}
	frames := make([]ResolvedFrame, len(pcs))
	frames[0].Symbol = &symbol{
		Name:   "func",
		Module: "[kernel]",
	}
	frames[0].LineInfo.Frames = []types.ProfileFrame{{
		File: "a.c",
		Line: 4,
	}}
	frames[1].SymbolErr = errKernelSymbolNotFound

	// The first frame needs 19 bytes and the kernel address needs 18.
	want := []types.ProfileFrame{
		{Name: "0xffffffffffffffff"},
		{
			Name: "func/+0 [kernel]",
			File: "a.c",
			Line: 4,
		},
	}
	if got := formatFrames(pcs, frames, 2, 256+2*40); !slices.Equal(got, want) {
		t.Errorf("kernel frames = %+v, want %+v", got, want)
	}

	// A load error also falls back to a bare kernel address. The complete
	// inline chain fits in the remaining 22 bytes.
	leaf := types.ProfileFrame{
		Name: "in",
		File: "b",
		Line: 9,
	}
	frames[0].LineInfo.Frames = []types.ProfileFrame{leaf, want[1]}
	frames[1].SymbolErr = os.ErrPermission
	want = append(want, leaf)
	if got := formatFrames(pcs, frames, 3, 256+2*40); !slices.Equal(got, want) {
		t.Errorf("inline kernel frames = %+v, want %+v", got, want)
	}
}

func TestFormatFramesUserTextBudget(t *testing.T) {
	pcs := []uint64{1, 2, math.MaxUint64 - 1, math.MaxUint64}
	frames := make([]ResolvedFrame, 3)
	frames[0].Symbol = &symbol{Name: strings.Repeat("f", 19)}
	frames[1].SymbolErr = &userSymbolError{
		elfPC:    math.MaxUint64,
		hasELFPC: true,
	}
	frames[2].SymbolErr = &userSymbolError{reason: "proc-unmapped"}

	// The last PC has no resolver result. Its label still counts.
	want := []types.ProfileFrame{
		{Name: "PC 0xffffffffffffffff"},
		{Name: "PC 0xfffffffffffffffe"},
		{Name: "ELF 0xffffffffffffffff"},
		{Name: frames[0].Symbol.Name},
	}
	const budget = 19 + 22 + 21 + 21
	if got := formatFrames(pcs, frames, 4, 256+2*budget); !slices.Equal(got, want) {
		t.Errorf("user frames = %+v, want %+v", got, want)
	}
	want[3].Name = "0x1"
	if got := formatFrames(pcs, frames, 4, 256+2*(budget-1)); !slices.Equal(got, want) {
		t.Errorf("limited user frames = %+v, want %+v", got, want)
	}
}

func writeKallsymsFixture(t *testing.T, lines []string) string {
	t.Helper()
	fixturePath := filepath.Join(t.TempDir(), "kallsyms")
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	mustWriteFile(t, fixturePath, content)
	return fixturePath
}

func TestSymbolString(t *testing.T) {
	sym := symbol{
		Addr:   0xffffffff81000000,
		Name:   "kernel_sched_tick",
		Module: "[kernel]",
	}
	if got := sym.String(); !strings.Contains(got, sym.Name) || !strings.Contains(got, sym.Module) {
		t.Errorf("String() = %q, want both %q and %q", got, sym.Name, sym.Module)
	}
}

func TestSymbolCovers(t *testing.T) {
	for _, tt := range []struct {
		name           string
		addr, size, pc uint64
		want           bool
	}{
		{
			name: "zero-sized symbol matches only its address",
			addr: 0x1000,
			pc:   0x1000,
			want: true,
		},
		{
			name: "zero-sized symbol excludes higher addresses",
			addr: 0x1000,
			pc:   0x1800,
		},
		{
			name: "last instruction",
			addr: 0x2000,
			size: 0x100,
			pc:   0x20ff,
			want: true,
		},
		{
			name: "exclusive end",
			addr: 0x2000,
			size: 0x100,
			pc:   0x2100,
		},
		{
			name: "overflowing end",
			addr: math.MaxUint64 - 0x100,
			size: 0x200,
			pc:   math.MaxUint64,
		},
		{
			name: "below start",
			addr: 0x1000,
			size: 0x100,
			pc:   0x500,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := symbolCovers(tt.addr, tt.size, tt.pc); got != tt.want {
				t.Errorf("symbolCovers(%#x, %#x, %#x) = %t, want %t", tt.addr, tt.size, tt.pc, got, tt.want)
			}
		})
	}
}

func TestELFLinkPC(t *testing.T) {
	// The executable mapping starts one page into the load segment.
	mapping := &procfs.ProcMap{
		StartAddr: testLoadBase,
		EndAddr:   testLoadBase + uintptr(testPageSize),
		Offset:    int64(testMapOffset + testPageSize),
	}
	load := elf.ProgHeader{
		Off:    testMapOffset,
		Vaddr:  0x400000,
		Filesz: testPageSize + 0x100,
	}
	image := elfCache{loadSegments: []elf.ProgHeader{load}}
	want := load.Vaddr + testPageSize + 7
	if pc, err := image.runtimeToELFPC(mapping, testLoadBase+7); err != nil || pc != want {
		t.Fatalf("link PC = %#x, %v, want %#x", pc, err, want)
	}
	// A return address can still be within PT_LOAD but past the mapping.
	mapping.EndAddr = testLoadBase + 7
	if pc, err := image.runtimeToELFPC(mapping, testLoadBase+7); err == nil {
		t.Errorf("PC past the mapping resolved to %#x", pc)
	}
	mapping.EndAddr = testLoadBase + uintptr(testPageSize)
	if pc, err := image.runtimeToELFPC(mapping, testLoadBase+0x100); err == nil {
		t.Errorf("PC past the file-backed range resolved to %#x", pc)
	}

	load.Vaddr += testPageSize
	image.loadSegments = append(image.loadSegments, load)
	if pc, err := image.runtimeToELFPC(mapping, testLoadBase+7); err == nil {
		t.Errorf("ambiguous load segments resolved to %#x", pc)
	}
}

func TestSectionsFind(t *testing.T) {
	text := &procfs.ProcMap{
		Pathname:  ".text",
		StartAddr: 0x1000,
		EndAddr:   0x2000,
	}
	library := &procfs.ProcMap{
		Pathname:  "/usr/lib/libpthread.so",
		StartAddr: 0x5000,
		EndAddr:   0x6000,
	}
	anonymous := &procfs.ProcMap{
		StartAddr: 0x7000,
		EndAddr:   0x7100,
	}
	mappings := memoryMappings{text, library, anonymous}

	for pc, want := range map[uint64]*procfs.ProcMap{
		0x1000: text,
		0x2000: nil, // End address is exclusive.
		0x3000: nil, // Gap between mappings.
		0x5800: library,
		0x7001: anonymous, // Occupied even without a pathname.
	} {
		t.Run(fmt.Sprintf("%#x", pc), func(t *testing.T) {
			if got := mappings.find(pc); !reflect.DeepEqual(got, want) {
				t.Errorf("find(%#x) = %+v, want %+v", pc, got, want)
			}
		})
	}
}

func TestSymbolsFloorSym(t *testing.T) {
	entry := &symbol{
		Addr: 0x1000,
		Name: "kernel_entry",
	}
	tick := &symbol{
		Addr: 0x2000,
		Name: "kernel_sched_tick",
	}
	open := &symbol{
		Addr: 0x3000,
		Name: "do_sys_open",
	}
	table := symbols{open, entry, tick}
	table.sort()
	for i, want := range []uint64{0x1000, 0x2000, 0x3000} {
		if got := table[i].Addr; got != want {
			t.Fatalf("symbol %d starts at %#x, want %#x", i, got, want)
		}
	}

	for pc, want := range map[uint64]*symbol{
		0x0fff: nil,
		0x1000: entry,
		0x2000: tick,
		0x2400: tick,
		0x9000: open,
	} {
		t.Run(fmt.Sprintf("%#x", pc), func(t *testing.T) {
			if got := table.floorSym(pc); !reflect.DeepEqual(got, want) {
				t.Errorf("floorSym(%#x) = %v, want %v", pc, got, want)
			}
		})
	}

	var empty symbols
	if got := empty.floorSym(0x1000); got != nil {
		t.Errorf("empty floorSym: got %+v, want nil", got)
	}
}

func TestParseKernelSymbol(t *testing.T) {
	tests := []struct {
		name       string
		record     string
		wantOK     bool
		wantAddr   uint64
		wantName   string
		wantModule string
	}{
		{
			name:       "global-text-symbol",
			record:     "ffffffff81000000 T kernel_sched_tick",
			wantOK:     true,
			wantAddr:   0xffffffff81000000,
			wantName:   "kernel_sched_tick",
			wantModule: "[kernel]",
		},
		{
			name:       "module-local-text-symbol",
			record:     "ffffffffc0100000 t nf_conntrack_in [nf_conntrack]",
			wantOK:     true,
			wantAddr:   0xffffffffc0100000,
			wantName:   "nf_conntrack_in",
			wantModule: "[nf_conntrack]",
		},
		{
			name:   "data-symbol-rejected",
			record: "ffffffff81200000 D kernel_percpu_data",
			wantOK: false,
		},
		{
			name:   "malformed-address-rejected",
			record: "ZZZZZZZZ T kernel_bad_addr",
			wantOK: false,
		},
		{
			name:   "too-few-fields-rejected",
			record: "ffffffff81000000 T",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseKernelSymbol(tt.record)
			if ok != tt.wantOK {
				t.Fatalf("parseKernelSymbol(%q): ok=%v, want %v", tt.record, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if got.Addr != tt.wantAddr || got.Name != tt.wantName || got.Module != tt.wantModule {
				t.Errorf("parseKernelSymbol(%q): got %+v, want Addr=0x%x Name=%q Module=%q", tt.record, got, tt.wantAddr, tt.wantName, tt.wantModule)
			}
		})
	}
}

func TestScanKallsyms(t *testing.T) {
	// File order must survive filtering, even if addresses are out of order.
	path := writeKallsymsFixture(t, []string{
		"ffffffffc0100000 t nf_conntrack_in [nf_conntrack]",
		"ffffffff81100000 D kernel_percpu_data",
		"ffffffff81000000 T kernel_sched_tick",
		"ffffffff81200000 R __start_rodata",
	})
	want := symbols{
		{
			Addr:   0xffffffffc0100000,
			Name:   "nf_conntrack_in",
			Module: "[nf_conntrack]",
		},
		{
			Addr:   0xffffffff81000000,
			Name:   "kernel_sched_tick",
			Module: "[kernel]",
		},
		{
			Addr:   0xffffffff81200000,
			Name:   "__start_rodata",
			Module: "[kernel]",
		},
	}
	if got, err := scanKallsyms(path, 16); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("scanKallsyms = %v, %v, want %v", got, err, want)
	}

	if got, err := scanKallsyms(writeKallsymsFixture(t, nil), 16); err != nil || len(got) != 0 {
		t.Errorf("empty kallsyms = %v, %v, want no symbols", got, err)
	}
}

func TestScanKallsymsNotFound(t *testing.T) {
	_, err := scanKallsyms("/proc/kallsyms-huatuo-not-found", 16)
	if err == nil {
		t.Errorf("scanKallsyms not-found: got nil error, want non-nil")
	}
}

func matchedName(match *symbol) string {
	if match == nil {
		return ""
	}
	return match.Name
}

func TestReadELFSymbolsLongNameBeforeTarget(t *testing.T) {
	// The lookup must pass an unrelated mangled name before finding target.
	for _, size := range []int{4612, maxNameToAddrScanWindowBytes, maxNameToAddrScanWindowBytes + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			image := readELFFixture(t, "symbols64.elf")
			symtab := openELFFixture(t, image).SectionByType(elf.SHT_SYMTAB)
			order := binary.LittleEndian
			// Replace the linked string table and point the second symbol at target.
			names := "\x00" + strings.Repeat("x", size-1) + "\x00target\x00"
			header := order.Uint64(image[40:]) + uint64(symtab.Link)*uint64(order.Uint16(image[58:]))
			order.PutUint64(image[header+24:], uint64(len(image)))
			order.PutUint64(image[header+32:], uint64(len(names)))
			order.PutUint32(image[symtab.Offset+2*elf.Sym64Size:], uint32(size+1))
			file := openELFFixture(t, append(image, names...))

			got, err := ReadELFSymbols(t.Context(), file, elf.SHT_SYMTAB, MaxGoNameToAddrBytes,
				func(name string) bool { return name == "target" })
			if size > maxNameToAddrScanWindowBytes {
				if err == nil || len(got) != 0 {
					t.Fatalf("accepted oversized name, got %v, err %v", got, err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].Name != "target" || got[0].Value != 0x1010 {
				t.Fatalf("lookup after %d bytes got %v, err %v", size, got, err)
			}
		})
	}
}

func TestELFSymbolNameBudget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		secondOffset uint32
		firstType    elf.SymType
		nameLimit    uint64
		batches      [][]uint64
		want         []string
		wantLimit    bool
	}{
		{"shared-offset", 1, elf.STT_FUNC, 16, [][]uint64{{0x1001, 0x1011}}, []string{"target", "target"}, false},
		{"distinct-offsets", 8, elf.STT_FUNC, 16, [][]uint64{{0x1001, 0x1011}}, nil, true},
		{"filtered-symbol", 8, elf.STT_OBJECT, 16, [][]uint64{{0x1001, 0x1011}}, []string{"", "otherx"}, false},
		{"single-name-too-long", 1, elf.STT_FUNC, 5, [][]uint64{{0x1001}}, nil, true},
		{"shared-across-calls", 1, elf.STT_FUNC, 16, [][]uint64{{0x1001}, {0x1011}}, []string{"target", "target"}, false},
		{"distinct-across-calls", 8, elf.STT_FUNC, 16, [][]uint64{{0x1001}, {0x1011}}, []string{"target"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := readELFFixture(t, "symbols64.elf")
			f := openELFFixture(t, image)
			offset := f.SectionByType(elf.SHT_SYMTAB).Offset + elf.Sym64Size
			image[offset+4] = byte(tc.firstType)
			binary.LittleEndian.PutUint32(image[offset+elf.Sym64Size:], tc.secondOffset)
			f.SectionByType(elf.SHT_DYNSYM).Type = elf.SHT_NULL
			limits := defaultELFAddrToNameLimits()
			limits.maxTotalNameBytes = uint64(len("target"))
			limits.maxSingleNameBytes = tc.nameLimit
			state := newELFSymbolParseState(limits)
			var names []string
			for i, pcs := range tc.batches {
				got, err := elfSymbolsForPCsWithState(f, pcs, state)
				if tc.wantLimit && i == len(tc.batches)-1 {
					if !errors.Is(err, errELFSymbolLimit) || len(got) != 0 {
						t.Fatalf("got %v, %v; want rejected source", got, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, pc := range pcs {
					names = append(names, matchedName(got[pc]))
				}
			}
			if !slices.Equal(names, tc.want) {
				t.Fatalf("got %v, want %v", names, tc.want)
			}
			if state.nameBytes > limits.maxTotalNameBytes {
				t.Fatal("name budget exceeded")
			}
			if len(names) > 0 && state.nameBytes != uint64(len("target")) {
				t.Fatalf("charged %d bytes, want one distinct name", state.nameBytes)
			}
		})
	}
}

func TestELFSymbolSources(t *testing.T) {
	t.Run("empty-PCs", func(t *testing.T) {
		got, err := elfSymbolsForPCsWithState(nil, nil, nil)
		if err != nil || len(got) != 0 {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	for _, tc := range []struct {
		name           string
		dynamicStart   uint64
		missingDynamic bool
		pcs            []uint64
		want           []string
	}{
		{"prefer-symtab", 0x1000, false, []uint64{0x1009}, []string{"target"}},
		{"same-start-fallback", 0x1000, false, []uint64{0x1009, 0x1020}, []string{"target", "dynamic"}},
		{"overlap-fallback", 0x1008, false, []uint64{0x1009, 0x1020}, []string{"target", "dynamic"}},
		{"missing-dynsym", 0, true, []uint64{0x1020}, []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := readELFFixture(t, "symbols64.elf")
			f := openELFFixture(t, image)
			dynamic := f.SectionByType(elf.SHT_DYNSYM)
			if tc.missingDynamic {
				dynamic.Type = elf.SHT_NULL
			} else {
				binary.LittleEndian.PutUint64(image[dynamic.Offset+elf.Sym64Size+8:], tc.dynamicStart)
			}
			got, err := elfSymbolsForPCsWithState(f, tc.pcs, newELFSymbolParseState(defaultELFAddrToNameLimits()))
			if err != nil {
				t.Fatal(err)
			}
			for i, pc := range tc.pcs {
				if matchedName(got[pc]) != tc.want[i] {
					t.Fatalf("PC %#x: got %q, want %q", pc, matchedName(got[pc]), tc.want[i])
				}
			}
		})
	}
}

func TestELFSymbolIndexNotCachedOnNameFailure(t *testing.T) {
	image := readELFFixture(t, "symbols64.elf")
	f := openELFFixture(t, image)
	section := f.SectionByType(elf.SHT_SYMTAB)
	binary.LittleEndian.PutUint32(image[section.Offset+elf.Sym64Size:], math.MaxUint32)
	state := newELFSymbolParseState(defaultELFAddrToNameLimits())
	if _, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001); err == nil {
		t.Fatal("expected invalid name offset")
	}
	if len(state.indexes) != 0 || state.symbolCount != 0 || state.metadataBytes != 0 {
		t.Fatal("failed source retained an index or its metadata reservation")
	}
}

func TestELFNameFailureLeavesBudgetForFallback(t *testing.T) {
	image := readELFFixture(t, "symbols64.elf")
	f := openELFFixture(t, image)
	section := f.SectionByType(elf.SHT_SYMTAB)
	binary.LittleEndian.PutUint32(image[section.Offset+elf.Sym64Size:], math.MaxUint32)
	limits := defaultELFAddrToNameLimits()
	limits.maxMetadataBytes = section.Size
	limits.maxTableEntries = 2
	state := newELFSymbolParseState(limits)
	// Both PCs can use dynsym. Only the first PC has a broken symtab entry.
	got, err := elfSymbolsForPCsWithState(f, []uint64{0x1001, 0x1020}, state)
	if matchedName(got[0x1001]) != "dynamic" || matchedName(got[0x1020]) != "dynamic" ||
		elfErrorForPC(err, 0x1001) == nil || elfErrorForPC(err, 0x1020) != nil {
		t.Fatalf("got %v, %v", got, err)
	}
	if len(state.indexes) != 1 || state.symbolCount != 1 || state.metadataBytes != 2*elf.Sym64Size {
		t.Fatalf("incorrect fallback accounting: indexes=%d symbols=%d bytes=%d", len(state.indexes), state.symbolCount, state.metadataBytes)
	}
}

func TestELFSymbolCountLimit(t *testing.T) {
	f := openELFFixture(t, readELFFixture(t, "symbols64.elf"))
	limits := defaultELFAddrToNameLimits()
	limits.maxTableEntries = 1
	got, err := newELFSymbolParseState(limits).parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
	if !errors.Is(err, errELFSymbolLimit) || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestELFSymbol32(t *testing.T) {
	f := openELFFixture(t, readELFFixture(t, "symbols32.elf"))
	got, err := elfSymbolsForPCsWithState(f, []uint64{0x1001}, newELFSymbolParseState(defaultELFAddrToNameLimits()))
	if err != nil || matchedName(got[0x1001]) != "target" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestELFCompressedBudget(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		shortBy    uint64
	}{
		{"modern-exact", "compressed64.elf", 0},
		{"modern-short", "compressed64.elf", 1},
		{"legacy-exact", "legacy64.elf", 0},
		{"legacy-short", "legacy64.elf", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openELFFixture(t, readELFFixture(t, tc.file))
			stringsSection := f.Sections[f.SectionByType(elf.SHT_SYMTAB).Link]
			stringsSection.Open()
			limits := defaultELFAddrToNameLimits()
			limits.maxMetadataBytes = f.SectionByType(elf.SHT_SYMTAB).Size + stringsSection.Size - tc.shortBy
			state := newELFSymbolParseState(limits)
			got, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
			if tc.shortBy != 0 {
				if !errors.Is(err, errELFSymbolLimit) || len(got) != 0 {
					t.Fatalf("got %v, %v", got, err)
				}
				return
			}
			if err != nil || matchedName(got[0x1001]) != "target" {
				t.Fatalf("got %v, %v", got, err)
			}
			if state.metadataBytes != limits.maxMetadataBytes {
				t.Fatal("incorrect exact-budget accounting")
			}
			// A new name in a later batch requires a second decompression.
			if _, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1011); !errors.Is(err, errELFSymbolLimit) {
				t.Fatalf("second decompression: %v", err)
			}
		})
	}
}

func TestELFLegacyCompressedStringOffset(t *testing.T) {
	f := openELFFixture(t, readELFFixture(t, "legacy64.elf"))
	const nameOffset = 4096
	if f.Sections[1].Size >= nameOffset {
		t.Fatal("fixture must place name beyond compressed data")
	}
	got, err := newELFSymbolParseState(defaultELFAddrToNameLimits()).parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
	if err != nil || matchedName(got[0x1001]) != "target" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestELFIndexBudgetAcrossBatches(t *testing.T) {
	image := openELFFixture(t, readELFFixture(t, "symbols64.elf"))
	limits := defaultELFAddrToNameLimits()
	limits.maxTableEntries = 2
	resolver := newTestResolver(t, KernelLinesDisabled).user.(*UsymResolver)
	resolver.addrToNameLimits = limits
	cache := &elfCache{
		image: image,
		state: newELFSymbolParseState(limits),
	}
	const miss = 0x10000
	for _, pc := range []uint64{0x1001, 0x1002, 0x1003} {
		group := []mappedPC{
			{
				index: 0,
				elfPC: pc,
			},
			{
				index: 1,
				elfPC: miss,
			},
		}
		frames := []ResolvedFrame{{LineErr: ErrLinesDisabled}, {LineErr: ErrLinesDisabled}}
		resolver.resolveELFGroup(cache, "symbols64.elf", "elf-no-sym", group, frames)
		hit := frames[0]
		want := symbol{
			Addr: 0x1000,
			Size: 16,
			Name: "target",
		}
		if hit.SymbolErr != nil || hit.Symbol == nil || *hit.Symbol != want || hit.Offset != pc-want.Addr {
			t.Fatalf("PC %#x: got %+v, want %+v and offset %#x", pc, hit, want, pc-want.Addr)
		}
		// A miss probes dynsym, which cannot fit alongside the cached symtab.
		if frames[1].Symbol != nil || !errors.Is(frames[1].SymbolErr, errELFSymbolLimit) {
			t.Fatalf("PC %#x: got %+v, want symbol limit", miss, frames[1])
		}
	}
}

type testLineReader struct {
	result          addr2line.SourceLines
	err, closeErr   error
	queries, closes int
}

func (r *testLineReader) Resolve(uint64) (addr2line.SourceLines, error) {
	r.queries++
	return r.result, r.err
}

func (r *testLineReader) Close() error {
	r.closes++
	return r.closeErr
}

func TestLineResolverFailureOwnership(t *testing.T) {
	var lineState lineResolverState
	negative := lineState.open("missing", func() (addr2line.LineResolver, error) { return nil, os.ErrNotExist })
	if _, err := negative.resolve(1); !errors.Is(err, os.ErrNotExist) || negative.shouldRetryOpen() || lineState.readerSlots != 0 {
		t.Fatalf("missing file: err=%v retry=%t reader slots=%d", err, negative.shouldRetryOpen(), lineState.readerSlots)
	}

	openErr := fmt.Errorf("open debug ELF: %w", syscall.EMFILE)
	temporary := lineState.open("busy", func() (addr2line.LineResolver, error) { return nil, openErr })
	if _, err := temporary.resolve(1); !errors.Is(err, syscall.EMFILE) || !temporary.shouldRetryOpen() || lineState.readerSlots != 0 {
		t.Fatalf("temporary failure: err=%v retry=%t reader slots=%d", err, temporary.shouldRetryOpen(), lineState.readerSlots)
	}

	// A fault in one vmlinux candidate must not hide a transient failure in another.
	for _, tc := range []struct {
		err   error
		retry bool
	}{
		{addr2line.ErrMappingFault, false},
		{errors.Join(addr2line.ErrMappingFault, addr2line.ErrMappingBudget), true},
		{errors.Join(addr2line.ErrMappingFault, openErr), true},
	} {
		lines := lineState.open("vmlinux", func() (addr2line.LineResolver, error) { return nil, tc.err })
		if got := lines.shouldRetryOpen(); got != tc.retry {
			t.Errorf("vmlinux errors %v: retry=%t, want %t", tc.err, got, tc.retry)
		}
	}

	// A partial open still owns its reader until release succeeds.
	closeErr := errors.New("release failed")
	reader := &testLineReader{closeErr: closeErr}
	partial := lineState.open("partial", func() (addr2line.LineResolver, error) {
		return reader, errors.Join(addr2line.ErrMappingFault, openErr)
	})
	if _, err := partial.resolve(1); !errors.Is(err, openErr) || partial.shouldRetryOpen() || reader.queries != 0 {
		t.Fatalf("partial open: err=%v retry=%t queries=%d", err, partial.shouldRetryOpen(), reader.queries)
	}
	if err := partial.close(); !errors.Is(err, closeErr) || lineState.readerSlots != 1 {
		t.Fatalf("first close: err=%v reader slots=%d", err, lineState.readerSlots)
	}
	var others []*fileLineResolver
	for i := 1; i < maxLineReaders; i++ {
		others = append(others, lineState.open("live", func() (addr2line.LineResolver, error) { return &testLineReader{}, nil }))
	}
	rejected := lineState.open("over limit", func() (addr2line.LineResolver, error) {
		t.Fatal("opened a reader with no available slot")
		return nil, nil
	})
	if _, err := rejected.resolve(1); err == nil || !rejected.shouldRetryOpen() {
		t.Fatalf("reader limit: err=%v retry=%t", err, rejected.shouldRetryOpen())
	}
	reader.closeErr = nil
	if err := partial.close(); err != nil || lineState.readerSlots != maxLineReaders-1 {
		t.Fatalf("close retry: err=%v reader slots=%d", err, lineState.readerSlots)
	}
	if err := partial.close(); err != nil || reader.closes != 2 {
		t.Fatalf("repeated close: err=%v backend closes=%d", err, reader.closes)
	}
	for _, other := range others {
		if err := other.close(); err != nil {
			t.Fatal(err)
		}
	}
	if lineState.readerSlots != 0 {
		t.Fatalf("%d reader slots still charged after release", lineState.readerSlots)
	}
}

func TestLineResolverRetriesUntilClosed(t *testing.T) {
	var lineState lineResolverState
	reader := &testLineReader{result: addr2line.SourceLines{
		Frames: []types.ProfileFrame{{
			File: "main.go",
			Line: 12,
		}},
		Fallback: addr2line.ErrNoInlineInfo,
	}}
	e := lineState.open("image", func() (addr2line.LineResolver, error) { return reader, nil })
	defer e.close()
	first, err := e.resolve(1)
	if err != nil || len(first.Frames) != 1 {
		t.Fatalf("first lookup: %+v, %v", first, err)
	}
	reader.result = addr2line.SourceLines{}
	reader.err = addr2line.ErrSourceLineNotFound
	for range 2 {
		if _, err := e.resolve(2); !errors.Is(err, addr2line.ErrSourceLineNotFound) {
			t.Fatalf("ordinary miss: %v", err)
		}
	}
	fault := errors.New("incomplete inline table")
	reader.result = addr2line.SourceLines{
		Frames:   []types.ProfileFrame{{Line: 30}},
		Fallback: fault,
	}
	reader.err = nil
	partial, err := e.resolve(3)
	if err != nil || len(partial.Frames) != 1 || !errors.Is(partial.Fallback, fault) {
		t.Fatalf("degraded result: %+v, %v", partial, err)
	}
	reader.result = addr2line.SourceLines{
		Frames:    []types.ProfileFrame{{Line: 31}},
		FullChain: true,
	}
	recovered, err := e.resolve(3)
	if err != nil || len(recovered.Frames) != 1 || !recovered.FullChain || recovered.Frames[0].Line != 31 {
		t.Fatalf("retry after inline fault: %+v, %v", recovered, err)
	}

	reader.err = fmt.Errorf("lazy mapping release: %w", addr2line.ErrClosed)
	for _, pc := range []uint64{4, 1, 2, 3} {
		if _, err := e.resolve(pc); !errors.Is(err, addr2line.ErrClosed) {
			t.Fatalf("PC %#x reused a result after terminal backend failure: %v", pc, err)
		}
	}
	if reader.queries != 6 {
		t.Fatalf("terminal failure after %d queries, want 6", reader.queries)
	}
}

func TestLineResolverMappingFault(t *testing.T) {
	var state lineResolverState
	reader := &testLineReader{result: addr2line.SourceLines{
		Frames: []types.ProfileFrame{{
			File: "main.c",
			Line: 12,
		}},
	}}
	lines := state.open("image", func() (addr2line.LineResolver, error) { return reader, nil })
	previous := make(map[uint64]*ResolvedFrame)
	var first ResolvedFrame
	lines.resolveUserLine("image", 1, &first, previous)
	if first.LineErr != nil || len(first.LineInfo.Frames) != 1 {
		t.Fatalf("first lookup: %+v", first)
	}

	// Fault on the next PC, then revisit the first one within the same group.
	reader.err = fmt.Errorf("read debug data: %w", addr2line.ErrMappingFault)
	reader.closeErr = syscall.EIO
	for _, pc := range []uint64{2, 1} {
		frame := ResolvedFrame{Symbol: &symbol{Name: "target"}}
		lines.resolveUserLine("image", pc, &frame, previous)
		if !errors.Is(frame.LineErr, addr2line.ErrMappingFault) || !errors.Is(frame.LineErr, syscall.EIO) ||
			len(frame.LineInfo.Frames) != 0 || frame.IsCacheable() || frame.formatName(pc) != "target" {
			t.Fatalf("PC %#x after mapping fault: %+v", pc, frame)
		}
	}
	if reader.queries != 2 || reader.closes != 1 || state.readerSlots != 1 || lines.shouldRetryOpen() {
		t.Fatalf("failed release: queries=%d closes=%d slots=%d", reader.queries, reader.closes, state.readerSlots)
	}
	reader.closeErr = nil
	if err := lines.close(); err != nil || reader.closes != 2 || state.readerSlots != 0 {
		t.Fatalf("retry release: %v, closes=%d slots=%d", err, reader.closes, state.readerSlots)
	}
	if lines.shouldRetryOpen() {
		t.Fatal("retired reader should not reopen after successful release")
	}
}

func TestFrameCacheRequiresStableResults(t *testing.T) {
	frame := ResolvedFrame{Symbol: &symbol{
		Name:   "target",
		Module: "[kernel]",
	}}
	missing := fmt.Errorf("debug file: %w", os.ErrNotExist)
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, true},
		{errors.Join(missing, addr2line.ErrSourceLineNotFound), true},
		{errors.Join(missing, os.ErrPermission), false},
		{ErrLinesDisabled, true},
		{errors.Join(ErrLinesDisabled, syscall.EIO), false},
		{ErrSampleIdentityUnavailable, false},
	} {
		frame.LineErr = tc.err
		if frame.IsCacheable() != tc.want {
			t.Errorf("cacheable with %v: want %t", tc.err, tc.want)
		}
	}

	frame.LineErr = nil
	frame.LineInfo.Fallback = errors.Join(addr2line.ErrNoInlineInfo, syscall.EIO)
	if frame.IsCacheable() {
		t.Fatal("inline I/O failure was cached")
	}
	frame.LineInfo.Fallback = nil
	frame.Symbol = nil
	mapped := mappedPC{mapping: &procfs.ProcMap{Pathname: "/lib.so"}}
	frame.SymbolErr = mapped.symbolLookupError("lib-no-sym", nil)
	if !frame.IsCacheable() {
		t.Fatal("verified missing symbol at ELF address zero was not reusable")
	}
	frame.SymbolErr = mapped.symbolLookupError("lib-no-sym", syscall.EIO)
	if frame.IsCacheable() {
		t.Fatal("symbol I/O failure was cached")
	}
}

func readELFFixture(t *testing.T, name string) []byte {
	t.Helper()
	image, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return image
}

func openELFFixture(t *testing.T, image []byte) *elf.File {
	t.Helper()
	f, err := elf.NewFile(bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestIsMappedFilePath(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "empty-path", input: "", want: false},
		{name: "relative-path", input: "usr/lib/libc.so", want: false},
		{name: "blocked-heap", input: "[heap]", want: false},
		{name: "blocked-dev-zero", input: "/dev/zero", want: false},
		{name: "valid-library", input: "/usr/lib/libc.so", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isMappedFilePath(tt.input)
			if got != tt.want {
				t.Errorf("isMappedFilePath(%q): got %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseMaps(t *testing.T) {
	tmpRoot := setupTempProcRoot(t)
	processID := 1001
	procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(processID))
	mustMkdirAll(t, procDir)
	mapsContent := strings.Join([]string{
		"7f0000001000-7f0000002000 r-xp 00000000 fd:01 1001 /usr/lib/libc.so",
		"7f0000003000-7f0000004000 r--p 00000000 fd:01 1002 [heap]",
		"7f0000005000-7f0000006000 r-xp 00000000 fd:01 1003 /usr/lib/libm.so",
		"7f0000006000-7f0000007000\trwxs+ 0000abcd 123:456 1004    /usr/lib/a  b\tc  ",
		"7f0000007000-7f0000008000 ---p 00000000 00:00 0",
	}, "\n")
	mustWriteFile(t, filepath.Join(procDir, "maps"), mapsContent)

	got, err := parseMaps(uint32(processID))
	if err != nil {
		t.Fatalf("parseMaps(%d): %v", processID, err)
	}
	if len(got) != 5 {
		t.Fatalf("parseMaps(%d): got %d maps, want 5", processID, len(got))
	}
	pathnames := make([]string, 0, len(got))
	for _, procMap := range got {
		if procMap == nil {
			t.Fatalf("parseMaps(%d): got nil proc map entry", processID)
		}
		if procMap.StartAddr >= procMap.EndAddr {
			t.Errorf("parseMaps(%d): invalid range [%x,%x)", processID, procMap.StartAddr, procMap.EndAddr)
		}
		pathnames = append(pathnames, procMap.Pathname)
	}
	if !slices.Contains(pathnames, "/usr/lib/libc.so") {
		t.Errorf("parseMaps(%d): got pathnames %v, want contains /usr/lib/libc.so", processID, pathnames)
	}
	m := got[3]
	if m.Pathname != "/usr/lib/a  b\tc  " || m.Offset != 0xabcd || m.Dev != unix.Mkdev(0x123, 0x456) || m.Inode != 1004 {
		t.Errorf("file mapping = %+v, path = %q", m, m.Pathname)
	}
	if p := m.Perms; p == nil || !p.Read || !p.Write || !p.Execute || !p.Shared || p.Private {
		t.Errorf("shared mapping permissions = %+v", p)
	}
	if m := got[4]; m.Pathname != "" || m.Perms == nil || !m.Perms.Private || m.Perms.Execute {
		t.Errorf("anonymous mapping = %+v, permissions = %+v", m, m.Perms)
	}
}

func TestParseMapsRejectsPartialSnapshot(t *testing.T) {
	setupTempProcRoot(t)
	path := procfs.Path("1001", "maps")
	mustMkdirAll(t, filepath.Dir(path))
	const first = "1000-2000 r-xp 0 01:02 3 /lib.so\n"
	for name, line := range map[string]string{
		"missing inode": "2000-3000 r-xp 0 01:02",
		"bad start":     "wrong-3000 r-xp 0 01:02 3",
		"bad end":       "2000-wrong r-xp 0 01:02 3",
		"empty range":   "2000-2000 r-xp 0 01:02 3",
		"permissions":   "2000-3000 r-x 0 01:02 3",
		"offset":        "2000-3000 r-xp 8000000000000000 01:02 3",
		"device":        "2000-3000 r-xp 0 0102 3",
		"major":         "2000-3000 r-xp 0 zz:02 3",
		"minor":         "2000-3000 r-xp 0 01:zz 3",
		"inode":         "2000-3000 r-xp 0 01:02 3x",
		"long line":     "2000-3000 r-xp 0 01:02 3 /" + strings.Repeat("x", bufio.MaxScanTokenSize),
	} {
		t.Run(name, func(t *testing.T) {
			mustWriteFile(t, path, first+line+"\n")
			got, err := parseMaps(1001)
			if got != nil || err == nil || !strings.Contains(err.Error(), path+" line 2") {
				t.Fatalf("partial maps = %+v, error = %v, want failure at line 2", got, err)
			}
		})
	}
}

func indexFixture(t testing.TB, data []byte, compression string) ([]byte, uint64) {
	t.Helper()
	image, err := os.ReadFile("testdata/symbols64.elf")
	if err != nil {
		t.Fatal(err)
	}
	f, err := elf.NewFile(bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i, s := range f.Sections {
		if s.Type != elf.SHT_SYMTAB {
			continue
		}
		header := binary.LittleEndian.Uint64(image[40:48]) + uint64(i)*uint64(binary.LittleEndian.Uint16(image[58:60]))
		if compression != "" {
			var output bytes.Buffer
			w := zlib.NewWriter(&output)
			if _, err = w.Write(data); err != nil {
				t.Fatal(err)
			}
			if err = w.Close(); err != nil {
				t.Fatal(err)
			}
			var ch []byte
			if compression == "legacy" {
				ch = make([]byte, 12)
				copy(ch, "ZLIB")
				binary.BigEndian.PutUint64(ch[4:], uint64(len(data)))
			} else {
				ch = make([]byte, 24)
				binary.LittleEndian.PutUint32(ch, uint32(elf.COMPRESS_ZLIB))
				binary.LittleEndian.PutUint64(ch[8:], uint64(len(data)))
				binary.LittleEndian.PutUint64(ch[16:], 8)
				binary.LittleEndian.PutUint64(image[header+8:], uint64(elf.SHF_COMPRESSED))
			}
			ch = append(ch, output.Bytes()...)
			data = ch
		}
		offset := uint64(len(image))
		binary.LittleEndian.PutUint64(image[header+24:], offset)
		binary.LittleEndian.PutUint64(image[header+32:], uint64(len(data)))
		return append(image, data...), offset
	}
	t.Fatal("missing symtab fixture")
	return nil, 0
}

func indexRecords(class elf.Class, order binary.ByteOrder, count, stride int) []byte {
	size := elf.Sym64Size
	if class == elf.ELFCLASS32 {
		size = elf.Sym32Size
	}
	data := make([]byte, (count+1)*size)
	for i := 1; i <= count; i++ {
		entry := data[i*size:]
		order.PutUint32(entry, uint32(i))
		info := byte(elf.STT_OBJECT)
		if stride > 0 && i%stride == 0 {
			info = byte(elf.STT_FUNC)
		}
		// Descending duplicate addresses make stable ordering observable.
		addr := uint64(0x1000 + (count-i)/2*16)
		if class == elf.ELFCLASS32 {
			order.PutUint32(entry[4:], uint32(addr))
			order.PutUint32(entry[8:], 8)
			entry[12] = info
		} else {
			entry[4] = info
			order.PutUint64(entry[8:], addr)
			order.PutUint64(entry[16:], 8)
		}
	}
	return data
}

func TestELFIndexChunkBoundaries(t *testing.T) {
	for _, class := range []elf.Class{elf.ELFCLASS32, elf.ELFCLASS64} {
		size := elf.Sym64Size
		if class == elf.ELFCLASS32 {
			size = elf.Sym32Size
		}

		check := func(order binary.ByteOrder, count int) {
			t.Run(fmt.Sprintf("%s/%s/%d", class, order, count), func(t *testing.T) {
				image, _ := indexFixture(t, indexRecords(class, order, count, 1), "")
				f := openELFFixture(t, image)
				f.Class = class
				f.ByteOrder = order
				got, err := buildELFSymbolIndex(f, f.SectionByType(elf.SHT_SYMTAB), uint64(size))
				if err != nil {
					t.Fatal(err)
				}

				want := make([]elfSymbolCandidate, count)
				for i := range want {
					want[i] = elfSymbolCandidate{
						nameOffset: uint32(i + 1),
						value:      uint64(0x1000 + (count-1-i)/2*16),
						size:       8,
					}
				}
				slices.SortStableFunc(want, func(a, b elfSymbolCandidate) int {
					return cmp.Compare(a.value, b.value)
				})
				if len(got) != count {
					t.Fatalf("index has %d records, want %d", len(got), count)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("index[%d] = %+v, want %+v", i, got[i], want[i])
					}
				}
			})
		}

		// The initial null record occupies one slot in the first chunk.
		perChunk := 24 * 1024 / size
		check(binary.LittleEndian, 0)
		check(binary.LittleEndian, 1)
		check(binary.LittleEndian, perChunk-1)
		check(binary.LittleEndian, perChunk)
		check(binary.BigEndian, 2*perChunk+3)
	}
}

func TestELFIndexSparseTables(t *testing.T) {
	for _, stride := range []int{0, 1, 4096} {
		image, _ := indexFixture(t, indexRecords(elf.ELFCLASS64, binary.LittleEndian, 8192, stride), "")
		f := openELFFixture(t, image)
		got, err := buildELFSymbolIndex(f, f.SectionByType(elf.SHT_SYMTAB), elf.Sym64Size)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if stride > 0 {
			want = 8192 / stride
		}
		if len(got) != want {
			t.Fatalf("stride %d: got %d functions, want %d", stride, len(got), want)
		}
		if cap(got) > max(1024, len(got)*2) {
			t.Fatalf("stride %d retained %d entries for %d functions", stride, cap(got), len(got))
		}
	}
}

type indexReadProbe struct {
	data           []byte
	start          uint64
	bytes, maxRead int
	truncate       bool
}

func (p *indexReadProbe) ReadAt(b []byte, offset int64) (int, error) {
	if uint64(offset) >= p.start {
		p.bytes += len(b)
		p.maxRead = max(p.maxRead, len(b))
		if p.truncate && uint64(offset)+uint64(len(b)) >= uint64(len(p.data)) {
			return 0, io.ErrUnexpectedEOF
		}
	}
	return bytes.NewReader(p.data).ReadAt(b, offset)
}

func TestELFIndexReadFailureAndLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		limit    bool
		truncate bool
	}{{"chunks", false, false}, {"budget", true, false}, {"truncated", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			data := indexRecords(elf.ELFCLASS64, binary.LittleEndian, 3000, 1)
			// Both aliases at 0x1000 must survive indexing. The last one
			// names "otherx" (offset 8), while all others name "target".
			for i := elf.Sym64Size; i < len(data); i += elf.Sym64Size {
				binary.LittleEndian.PutUint32(data[i:], 1)
			}
			binary.LittleEndian.PutUint32(data[len(data)-elf.Sym64Size:], 8)

			image, offset := indexFixture(t, data, "")
			probe := &indexReadProbe{data: image, start: offset, truncate: tc.truncate}
			f, err := elf.NewFile(probe)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			probe.bytes = 0
			probe.maxRead = 0
			limits := defaultELFAddrToNameLimits()
			if tc.limit {
				limits.maxMetadataBytes = uint64(len(data) - 1)
			}
			state := newELFSymbolParseState(limits)
			got, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1011)
			if tc.limit || tc.truncate {
				if err == nil || len(got) != 0 || len(state.indexes) != 0 || state.symbolCount != 0 || state.metadataBytes != 0 {
					t.Fatalf("failed read published state: %v", err)
				}
				if tc.limit && (!errors.Is(err, errELFSymbolLimit) || probe.bytes != 0) {
					t.Fatalf("budget read %d bytes: %v", probe.bytes, err)
				}
				if tc.truncate && !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("lost read error: %v", err)
				}
				return
			}
			first := got[0x1011]
			if err != nil || first == nil || first.Name != "target" || first.Addr != 0x1010 {
				t.Fatalf("first lookup = %#v, %v, want target at 0x1010", first, err)
			}
			if probe.maxRead > 24*1024 {
				t.Fatalf("whole-table read: %d bytes", probe.maxRead)
			}

			reads := probe.bytes
			got, err = state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1002)
			want := &symbol{
				Name: "otherx",
				Addr: 0x1000,
				Size: 8,
			}
			if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0x1002], want) {
				t.Fatalf("cached lookup = %#v (%d matches), %v, want last alias %#v", got[0x1002], len(got), err, want)
			}
			if probe.bytes != reads {
				t.Fatalf("cached index reread %d bytes", probe.bytes-reads)
			}
		})
	}
}

func TestELFIndexCompressedSymbols(t *testing.T) {
	for _, compression := range []string{"zlib", "legacy"} {
		t.Run(compression, func(t *testing.T) {
			data := indexRecords(elf.ELFCLASS64, binary.LittleEndian, 2050, 1)
			for i := elf.Sym64Size; i < len(data); i += elf.Sym64Size {
				binary.LittleEndian.PutUint32(data[i:], 1)
			}
			image, _ := indexFixture(t, data, compression)
			f := openELFFixture(t, image)
			if compression == "legacy" {
				f.SectionByType(elf.SHT_SYMTAB).Name = ".zdebug_symbols"
			}
			limits := defaultELFAddrToNameLimits()
			limits.maxMetadataBytes = uint64(len(data))
			limits.maxTableEntries = 2050
			state := newELFSymbolParseState(limits)
			got, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
			if err != nil || matchedName(got[0x1001]) != "target" || state.metadataBytes != uint64(len(data)) {
				t.Fatalf("compressed table: %v %v", got, err)
			}
			limits.maxMetadataBytes--
			if _, err = newELFSymbolParseState(limits).parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001); !errors.Is(err, errELFSymbolLimit) {
				t.Fatalf("expanded budget: %v", err)
			}
		})
	}
}

func BenchmarkELFSymbolIndex(b *testing.B) {
	for _, stride := range []int{1, 128, 0} {
		b.Run(fmt.Sprintf("function-stride-%d", stride), func(b *testing.B) {
			data := indexRecords(elf.ELFCLASS64, binary.LittleEndian, 400000, stride)
			image, _ := indexFixture(b, data, "")
			f, err := elf.NewFile(bytes.NewReader(image))
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			section := f.SectionByType(elf.SHT_SYMTAB)
			b.ReportAllocs()
			b.SetBytes(int64(len(data)))
			b.ResetTimer()
			for b.Loop() {
				if _, err = buildELFSymbolIndex(f, section, elf.Sym64Size); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
