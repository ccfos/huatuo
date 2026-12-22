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
	"compress/zlib"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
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

func bytesFramesToStrings(frames [][]byte) []string {
	result := make([]string, 0, len(frames))
	for _, frame := range frames {
		result = append(result, string(frame))
	}
	return result
}

func newTestResolver(t *testing.T, mode LineMode) *Resolver {
	t.Helper()
	r := New(mode)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})

	return r
}

func TestLineMode(t *testing.T) {
	for _, mode := range []LineMode{-1, 0, 1, 2, 3} {
		if err := mode.Validate(); (err == nil) != (mode >= 0 && mode <= 2) {
			t.Errorf("mode %d validation: %v", mode, err)
		}
		if mode.KernelLinesEnabled() != (mode == 1 || mode == 2) {
			t.Errorf("mode %d kernel lines: %t", mode, mode.KernelLinesEnabled())
		}
	}
}

func TestEventStackSkipsMissingPositions(t *testing.T) {
	pcs := []uint64{1, 2, 3}
	frames := make([]ResolvedFrame, len(pcs))
	frames[0].Symbol = &symbol{Name: "no_lines"}
	frames[1].Symbol = &symbol{Name: "outer"}
	frames[1].LineInfo.Frames = []types.ProfileFrame{
		{Name: "leaf"},
		{
			Name: "outer",
			File: "main.c",
			Line: 10,
		},
	}

	names, locations := EventStack(pcs, frames)
	if !slices.Equal(names, []string{"no_lines", "outer", "0x3"}) ||
		len(locations) != 3 || locations[0] != nil || locations[2] != nil ||
		!slices.Equal(locations[1], frames[1].LineInfo.Frames[1:]) {
		t.Fatalf("event names = %v, positions = %+v", names, locations)
	}

	var output bytes.Buffer
	if err := FormatStackLocations(&output, locations); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "\t  #1 \"outer\" \"main.c\":10\n"; got != want {
		t.Errorf("printed positions = %q, want %q", got, want)
	}
}

func TestRootFirstProfileFramesReservesPhysicalPCs(t *testing.T) {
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
	if got := RootFirstProfileFrames(pcs, frames, 3, 1<<20); !slices.Equal(got, want) {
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
	if got := RootFirstProfileFrames(pcs, frames, 4, 1<<20); !slices.Equal(got, want) {
		t.Errorf("expanded frames = %+v, want %+v", got, want)
	}
}

func TestRootFirstProfileFramesKernelTextBudget(t *testing.T) {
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
	if got := RootFirstProfileFrames(pcs, frames, 2, 256+2*40); !slices.Equal(got, want) {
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
	if got := RootFirstProfileFrames(pcs, frames, 3, 256+2*40); !slices.Equal(got, want) {
		t.Errorf("inline kernel frames = %+v, want %+v", got, want)
	}
}

func TestRootFirstProfileFramesUserTextBudget(t *testing.T) {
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
	if got := RootFirstProfileFrames(pcs, frames, 4, 256+2*budget); !slices.Equal(got, want) {
		t.Errorf("user frames = %+v, want %+v", got, want)
	}
	want[3].Name = "0x1"
	if got := RootFirstProfileFrames(pcs, frames, 4, 256+2*(budget-1)); !slices.Equal(got, want) {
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

func newSectionSet(entries ...procfs.ProcMap) sections {
	sectionSet := make(sections, 0, len(entries))
	for _, entry := range entries {
		entryCopy := entry
		sectionSet = append(sectionSet, &entryCopy)
	}
	return sectionSet
}

func TestSymbolString(t *testing.T) {
	tests := []struct {
		name         string
		input        symbol
		wantContains []string
	}{
		{
			name:         "includes-name-and-module",
			input:        symbol{Addr: 0xffffffff81000000, Name: "kernel_sched_tick", Module: "[kernel]"},
			wantContains: []string{"kernel_sched_tick", "[kernel]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.input.String()
			for _, requiredText := range tt.wantContains {
				if !strings.Contains(got, requiredText) {
					t.Errorf("String(): got %q, want contains %q", got, requiredText)
				}
			}
		})
	}
}

func TestSymbolsSort(t *testing.T) {
	tests := []struct {
		name      string
		input     symbols
		wantOrder []uint64
	}{
		{
			name: "sort-by-address-ascending",
			input: symbols{
				{Addr: 0x3000, Name: "do_sys_open"},
				{Addr: 0x1000, Name: "kernel_entry"},
				{Addr: 0x2000, Name: "kernel_sched_tick"},
			},
			wantOrder: []uint64{0x1000, 0x2000, 0x3000},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.input.sort()
			for index := range tt.wantOrder {
				if tt.input[index].Addr != tt.wantOrder[index] {
					t.Errorf("sort[%d]: got 0x%x, want 0x%x", index, tt.input[index].Addr, tt.wantOrder[index])
				}
			}
		})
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

func TestSectionsSort(t *testing.T) {
	tests := []struct {
		name      string
		input     sections
		wantOrder []uintptr
	}{
		{
			name: "sort-by-start-address-ascending",
			input: newSectionSet(
				procfs.ProcMap{Pathname: "libm.so", StartAddr: 0x9000, EndAddr: 0xa000},
				procfs.ProcMap{Pathname: ".text", StartAddr: 0x1000, EndAddr: 0x2000},
				procfs.ProcMap{Pathname: "libc.so", StartAddr: 0x5000, EndAddr: 0x6000},
			),
			wantOrder: []uintptr{0x1000, 0x5000, 0x9000},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.input.sort()
			for index := range tt.wantOrder {
				if tt.input[index].StartAddr != tt.wantOrder[index] {
					t.Errorf("sort[%d]: got 0x%x, want 0x%x", index, tt.input[index].StartAddr, tt.wantOrder[index])
				}
			}
		})
	}
}

func TestELFLinkPC(t *testing.T) {
	// The executable mapping starts one page into the load segment.
	mapping := &procfs.ProcMap{
		StartAddr: 0x8000,
		EndAddr:   0x9000,
		Offset:    0x3000,
	}
	load := elf.ProgHeader{
		Off:    0x2000,
		Vaddr:  0x402000,
		Filesz: 0x1100,
	}
	image := elfCache{loads: []elf.ProgHeader{load}}
	if pc, err := image.linkPC(mapping, 0x8007); err != nil || pc != 0x403007 {
		t.Fatalf("link PC = %#x, %v, want 0x403007", pc, err)
	}
	if pc, err := image.linkPC(mapping, 0x8100); err == nil {
		t.Errorf("PC past the file-backed range resolved to %#x", pc)
	}

	load.Vaddr += 0x1000
	image.loads = append(image.loads, load)
	if pc, err := image.linkPC(mapping, 0x8007); err == nil {
		t.Errorf("ambiguous load segments resolved to %#x", pc)
	}
}

func TestSectionsFind(t *testing.T) {
	sectionSet := newSectionSet(
		procfs.ProcMap{Pathname: ".text", StartAddr: 0x1000, EndAddr: 0x2000},
		procfs.ProcMap{Pathname: "/usr/lib/libpthread.so", StartAddr: 0x5000, EndAddr: 0x6000},
		procfs.ProcMap{Pathname: "", StartAddr: 0x7000, EndAddr: 0x7100},
	)
	sectionSet.sort()
	tests := []struct {
		name     string
		addr     uint64
		wantPath string
		wantNil  bool
	}{
		{name: "find-text-section", addr: 0x1500, wantPath: ".text"},
		{name: "find-library-section", addr: 0x5800, wantPath: "/usr/lib/libpthread.so"},
		{name: "end-address-exclusive", addr: 0x2000, wantNil: true},
		{name: "blank-path-filtered", addr: 0x7001, wantNil: true},
		{name: "gap-address", addr: 0x3000, wantNil: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sectionSet.find(tt.addr)
			if tt.wantNil {
				if got != nil {
					t.Errorf("find(0x%x): got %+v, want nil", tt.addr, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("find(0x%x): got nil, want pathname %q", tt.addr, tt.wantPath)
			}
			if got.Pathname != tt.wantPath {
				t.Errorf("find(0x%x): got pathname %q, want %q", tt.addr, got.Pathname, tt.wantPath)
			}
		})
	}
}

func TestResolveStack(t *testing.T) {
	lookup := map[uint64]string{
		0x1000: "kernel_entry",
		0x2000: "kernel_sched_tick",
		0x3000: "do_sys_open",
	}
	resolve := func(addr uint64) string { return lookup[addr] }
	tests := []struct {
		name  string
		stack []uint64
		want  []string
	}{
		{
			name:  "forward-order-over-full-stack",
			stack: []uint64{0x1000, 0x2000, 0x3000},
			want:  []string{"kernel_entry", "kernel_sched_tick", "do_sys_open"},
		},
		{name: "stop-at-first-zero", stack: []uint64{0x1000, 0x0, 0x3000}, want: []string{"kernel_entry"}},
		{
			name:  "unknown-fallback-for-unresolved-address",
			stack: []uint64{0x1000, 0x9999, 0x2000},
			want:  []string{"kernel_entry", "unknown", "kernel_sched_tick"},
		},
		{name: "empty-stack", stack: []uint64{}, want: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveStack(tt.stack, resolve).strings
			if !slices.Equal(got, tt.want) {
				t.Errorf("resolveStack strings: got %v, want %v", got, tt.want)
			}
		})
	}

	bytesFrames := resolveStack([]uint64{0x1000, 0x0, 0x2000}, resolve, outTypeBytes).bytes
	wantBytes := []string{"kernel_entry"}
	if !slices.Equal(bytesFramesToStrings(bytesFrames), wantBytes) {
		t.Errorf("resolveStack bytes: got %v, want %v", bytesFramesToStrings(bytesFrames), wantBytes)
	}
}

func TestSearchFloorIndex(t *testing.T) {
	values := []uint64{0x1000, 0x2000, 0x3000}
	tests := []struct {
		name      string
		key       uint64
		wantIndex int
	}{
		{name: "exact-match", key: 0x2000, wantIndex: 1},
		{name: "between-values", key: 0x2800, wantIndex: 1},
		{name: "below-minimum", key: 0x0100, wantIndex: -1},
		{name: "above-maximum", key: 0x9000, wantIndex: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := searchFloorIndex(len(values), func(index int) bool {
				return values[index] > tt.key
			})
			if got != tt.wantIndex {
				t.Errorf("searchFloorIndex key=0x%x: got %d, want %d", tt.key, got, tt.wantIndex)
			}
		})
	}
}

func TestSymbolsFloorSym(t *testing.T) {
	table := symbols{
		{Addr: 0x1000, Name: "kernel_entry"},
		{Addr: 0x2000, Name: "kernel_sched_tick"},
		{Addr: 0x3000, Name: "do_sys_open"},
	}
	tests := []struct {
		name      string
		key       uint64
		wantName  string
		wantIsNil bool
	}{
		{name: "exact-match-first", key: 0x1000, wantName: "kernel_entry"},
		{name: "offset-second", key: 0x2400, wantName: "kernel_sched_tick"},
		{name: "beyond-last", key: 0x9000, wantName: "do_sys_open"},
		{name: "below-all", key: 0x0500, wantIsNil: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := table.floorSym(tt.key)
			if tt.wantIsNil {
				if got != nil {
					t.Errorf("floorSym(0x%x): got %+v, want nil", tt.key, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("floorSym(0x%x): got nil, want %q", tt.key, tt.wantName)
			}
			if got.Name != tt.wantName {
				t.Errorf("floorSym(0x%x): got %q, want %q", tt.key, got.Name, tt.wantName)
			}
		})
	}

	empty := symbols{}
	if got := empty.floorSym(0x1000); got != nil {
		t.Errorf("empty floorSym: got %+v, want nil", got)
	}
}

func TestParseKallsymsLine(t *testing.T) {
	tests := []struct {
		name       string
		line       string
		wantOK     bool
		wantAddr   uint64
		wantName   string
		wantModule string
	}{
		{
			name:       "global-text-symbol",
			line:       "ffffffff81000000 T kernel_sched_tick",
			wantOK:     true,
			wantAddr:   0xffffffff81000000,
			wantName:   "kernel_sched_tick",
			wantModule: "[kernel]",
		},
		{
			name:       "module-local-text-symbol",
			line:       "ffffffffc0100000 t nf_conntrack_in [nf_conntrack]",
			wantOK:     true,
			wantAddr:   0xffffffffc0100000,
			wantName:   "nf_conntrack_in",
			wantModule: "[nf_conntrack]",
		},
		{name: "data-symbol-rejected", line: "ffffffff81200000 D kernel_percpu_data", wantOK: false},
		{name: "malformed-address-rejected", line: "ZZZZZZZZ T kernel_bad_addr", wantOK: false},
		{name: "too-few-fields-rejected", line: "ffffffff81000000 T", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseKallsymsLine(tt.line)
			if ok != tt.wantOK {
				t.Fatalf("parseKallsymsLine(%q): ok=%v, want %v", tt.line, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if got.Addr != tt.wantAddr || got.Name != tt.wantName || got.Module != tt.wantModule {
				t.Errorf("parseKallsymsLine(%q): got %+v, want Addr=0x%x Name=%q Module=%q", tt.line, got, tt.wantAddr, tt.wantName, tt.wantModule)
			}
		})
	}
}

func TestScanKallsyms(t *testing.T) {
	tests := []struct {
		name      string
		lines     []string
		wantCount int
	}{
		{
			name: "filter-non-text-symbols",
			lines: []string{
				"ffffffff81000000 T kernel_sched_tick",
				"ffffffff81100000 D kernel_percpu_data",
				"ffffffff81200000 t do_sys_open",
			},
			wantCount: 2,
		},
		{name: "empty-file", lines: []string{}, wantCount: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixturePath := writeKallsymsFixture(t, tt.lines)
			got, err := scanKallsyms(fixturePath, 16)
			if err != nil {
				t.Fatalf("scanKallsyms(%q): %v", fixturePath, err)
			}
			if len(got) != tt.wantCount {
				t.Errorf("scanKallsyms(%q): got %d symbols, want %d", fixturePath, len(got), tt.wantCount)
			}
		})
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
			limits := DefaultELFSymbolLimits()
			limits.MaxNameBytes = uint64(len("target"))
			limits.MaxNameLength = tc.nameLimit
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
			if state.nameBytes > limits.MaxNameBytes {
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
			got, err := elfSymbolsForPCsWithState(f, tc.pcs, newELFSymbolParseState(DefaultELFSymbolLimits()))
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
	state := newELFSymbolParseState(DefaultELFSymbolLimits())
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
	limits := DefaultELFSymbolLimits()
	limits.MaxMetadataBytes = section.Size
	limits.MaxSymbolAndCacheCount = 2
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
	limits := DefaultELFSymbolLimits()
	limits.MaxSymbolAndCacheCount = 1
	got, err := newELFSymbolParseState(limits).parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
	if !errors.Is(err, errELFSymbolLimit) || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestELFSymbol32(t *testing.T) {
	f := openELFFixture(t, readELFFixture(t, "symbols32.elf"))
	got, err := elfSymbolsForPCsWithState(f, []uint64{0x1001}, newELFSymbolParseState(DefaultELFSymbolLimits()))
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
			limits := DefaultELFSymbolLimits()
			limits.MaxMetadataBytes = f.SectionByType(elf.SHT_SYMTAB).Size + stringsSection.Size - tc.shortBy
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
			if state.metadataBytes != limits.MaxMetadataBytes {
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
	got, err := newELFSymbolParseState(DefaultELFSymbolLimits()).parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
	if err != nil || matchedName(got[0x1001]) != "target" {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestELFPCResultCacheIsBoundedAcrossBatches(t *testing.T) {
	image := openELFFixture(t, readELFFixture(t, "symbols64.elf"))
	limits := DefaultELFSymbolLimits()
	limits.MaxSymbolAndCacheCount = 2
	resolver := newTestResolver(t, UserLinesOnly).user.(*UsymResolver)
	resolver.elfSymbolLimits = limits
	cache := &elfCache{
		image:          image,
		state:          newELFSymbolParseState(limits),
		symbolsByELFPC: make(map[uint64]*symbol),
	}
	const miss = 0x10000
	for _, pc := range []uint64{0x1001, 0x1002, 0x1003} {
		group := []mappedFrame{
			{
				index:   0,
				queryPC: pc,
			},
			{
				index:   1,
				queryPC: miss,
			},
		}
		frames := []ResolvedFrame{{LineErr: ErrLinesDisabled}, {LineErr: ErrLinesDisabled}}
		resolver.resolveELFGroup(cache, "symbols64.elf", "elf-no-sym", group, frames)
		hit := frames[0]
		want := symbol{Addr: 0x1000, Size: 16, Name: "target"}
		if hit.SymbolErr != nil || hit.Symbol == nil || *hit.Symbol != want || hit.Offset != pc-want.Addr {
			t.Fatalf("PC %#x: got %+v, want %+v and offset %#x", pc, hit, want, pc-want.Addr)
		}
		// A miss probes dynsym, which cannot fit alongside the cached symtab.
		if frames[1].Symbol != nil || !errors.Is(frames[1].SymbolErr, errELFSymbolLimit) {
			t.Fatalf("PC %#x: got %+v, want symbol limit", miss, frames[1])
		}
		if len(cache.symbolsByELFPC) > 2 {
			t.Fatal("PC cache exceeds cap")
		}
		if _, ok := cache.symbolsByELFPC[miss]; ok {
			t.Fatal("cache retained a miss")
		}
	}
	if len(cache.symbolsByELFPC) != 2 {
		t.Fatal("cache did not fill to limit")
	}
}

type testLineReader struct {
	result          addr2line.Result
	err, closeErr   error
	queries, closes int
}

func (r *testLineReader) Resolve(uint64) (addr2line.Result, error) {
	r.queries++
	return r.result, r.err
}

func (r *testLineReader) Close() error {
	r.closes++
	return r.closeErr
}

func TestLineCacheFailureOwnership(t *testing.T) {
	var lineState lineResolverState
	negative := lineState.open("missing", func() (LineResolver, error) { return nil, os.ErrNotExist })
	if _, err := negative.resolve(1); !errors.Is(err, os.ErrNotExist) || negative.retryOpen() || lineState.targets != 0 {
		t.Fatalf("missing file: err=%v retry=%t targets=%d", err, negative.retryOpen(), lineState.targets)
	}

	openErr := fmt.Errorf("open debug ELF: %w", syscall.EMFILE)
	temporary := lineState.open("busy", func() (LineResolver, error) { return nil, openErr })
	if _, err := temporary.resolve(1); !errors.Is(err, syscall.EMFILE) || !temporary.retryOpen() || lineState.targets != 0 {
		t.Fatalf("temporary failure: err=%v retry=%t targets=%d", err, temporary.retryOpen(), lineState.targets)
	}

	// A partial open still owns its reader until release succeeds.
	closeErr := errors.New("release failed")
	reader := &testLineReader{closeErr: closeErr}
	partial := lineState.open("partial", func() (LineResolver, error) { return reader, openErr })
	if _, err := partial.resolve(1); !errors.Is(err, openErr) || partial.retryOpen() || reader.queries != 0 {
		t.Fatalf("partial open: err=%v retry=%t queries=%d", err, partial.retryOpen(), reader.queries)
	}
	if err := partial.close(); !errors.Is(err, closeErr) || lineState.targets != 1 {
		t.Fatalf("first close: err=%v targets=%d", err, lineState.targets)
	}
	var others []*cachedLineResolver
	for i := 1; i < maxLineTargets; i++ {
		others = append(others, lineState.open("live", func() (LineResolver, error) { return &testLineReader{}, nil }))
	}
	rejected := lineState.open("over limit", func() (LineResolver, error) {
		t.Fatal("opened a reader with no available slot")
		return nil, nil
	})
	if _, err := rejected.resolve(1); err == nil || !rejected.retryOpen() {
		t.Fatalf("reader limit: err=%v retry=%t", err, rejected.retryOpen())
	}
	reader.closeErr = nil
	if err := partial.close(); err != nil || lineState.targets != maxLineTargets-1 {
		t.Fatalf("close retry: err=%v targets=%d", err, lineState.targets)
	}
	if err := partial.close(); err != nil || reader.closes != 2 {
		t.Fatalf("repeated close: err=%v backend closes=%d", err, reader.closes)
	}
	for _, other := range others {
		if err := other.close(); err != nil {
			t.Fatal(err)
		}
	}
	if lineState.targets != 0 {
		t.Fatalf("%d targets still charged after release", lineState.targets)
	}
}

func TestLineCacheRetainsOnlyReliableResults(t *testing.T) {
	lineState := lineResolverState{mode: LinesWithInline}
	reader := &testLineReader{result: addr2line.Result{
		Frames: []types.ProfileFrame{{File: "main.go", Line: 12}}, Fallback: addr2line.ErrNoInlineInfo,
	}}
	e := lineState.open("image", func() (LineResolver, error) { return reader, nil })
	defer e.close()
	first, err := e.resolve(1)
	if err != nil || len(first.Frames) != 1 {
		t.Fatalf("first lookup: %+v, %v", first, err)
	}
	first.Frames[0].File = "caller edit"
	again, err := e.resolve(1)
	if err != nil || len(again.Frames) != 1 || again.Frames[0].File != "main.go" || !errors.Is(again.Fallback, addr2line.ErrNoInlineInfo) || reader.queries != 1 {
		t.Fatalf("cached ordinary location: %+v, %v, backend queries=%d", again, err, reader.queries)
	}

	reader.result = addr2line.Result{}
	reader.err = addr2line.ErrSourceLineNotFound
	for range 2 {
		if _, err := e.resolve(2); !errors.Is(err, addr2line.ErrSourceLineNotFound) {
			t.Fatalf("ordinary miss: %v", err)
		}
	}
	if reader.queries != 2 {
		t.Fatalf("ordinary miss reached backend %d times", reader.queries-1)
	}
	fault := errors.New("incomplete inline table")
	reader.result = addr2line.Result{Frames: []types.ProfileFrame{{Line: 30}}, Fallback: fault}
	reader.err = nil
	partial, err := e.resolve(3)
	if err != nil || len(partial.Frames) != 1 || !errors.Is(partial.Fallback, fault) {
		t.Fatalf("degraded result: %+v, %v", partial, err)
	}
	reader.result = addr2line.Result{Frames: []types.ProfileFrame{{Line: 31}}, FullChain: true}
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
	if reader.queries != 5 || lineState.resultBytes != 0 {
		t.Fatalf("terminal failure: queries=%d cached bytes=%d", reader.queries, lineState.resultBytes)
	}
}

func TestLineCacheResultByteBudgets(t *testing.T) {
	var lineState lineResolverState
	// Two of these results exceed a file's byte limit. Four fit in the
	// task's cache budget. A fifth such file can resolve, but cannot retain its result.
	large := addr2line.Result{Frames: []types.ProfileFrame{{File: strings.Repeat("x", maxFileResultBytes-1024)}}, FullChain: true}
	var entries []*cachedLineResolver
	for range maxTaskResultBytes/maxFileResultBytes + 1 {
		reader := &testLineReader{result: large}
		e := lineState.open("image", func() (LineResolver, error) { return reader, nil })
		entries = append(entries, e)
		if len(entries) > maxTaskResultBytes/maxFileResultBytes {
			// A smaller result fits in the remaining task budget.
			reader.result = addr2line.Result{Frames: []types.ProfileFrame{{File: "hot.c"}}}
			if _, err := e.resolve(3); err != nil {
				t.Fatal(err)
			}
			reader.result = large
		}

		for _, pc := range []uint64{1, 2, 1} {
			r, err := e.resolve(pc)
			if err != nil || !r.FullChain || len(r.Frames) != 1 {
				t.Fatalf("PC %d: %+v, %v", pc, r.FullChain, err)
			}
		}
		if e.cachedResultBytes > maxFileResultBytes || lineState.resultBytes > maxTaskResultBytes {
			t.Fatalf("cache exceeds budget: file=%d task=%d", e.cachedResultBytes, lineState.resultBytes)
		}
		if len(entries) <= maxTaskResultBytes/maxFileResultBytes {
			if e.results.Len() != 1 || !e.results.Contains(uint64(1)) {
				t.Fatalf("file %d did not evict its oldest PC", len(entries))
			}
		} else {
			got, err := e.resolve(3)
			if err != nil || len(got.Frames) != 1 || got.Frames[0].File != "hot.c" || reader.queries != 4 || e.results.Len() != 1 {
				t.Fatalf("rejected entry displaced a cached PC: queries=%d entries=%d err=%v", reader.queries, e.results.Len(), err)
			}
		}
	}
	for _, e := range entries {
		if err := e.close(); err != nil {
			t.Fatal(err)
		}
	}
	if lineState.resultBytes != 0 || lineState.targets != 0 {
		t.Fatalf("close left %d bytes and %d targets charged", lineState.resultBytes, lineState.targets)
	}
}

// The image stays writable so each test can patch only its relevant ELF field.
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

func TestIsLibPath(t *testing.T) {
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
			got := isLibPath(tt.input)
			if got != tt.want {
				t.Errorf("isLibPath(%q): got %v, want %v", tt.input, got, tt.want)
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

func TestParseMapsNotFound(t *testing.T) {
	setupTempProcRoot(t)
	_, err := parseMaps(uint32(1001))
	if err == nil {
		t.Errorf("parseMaps not-found: got nil error, want non-nil")
	}
}

func TestXfsMountPoints(t *testing.T) {
	tmpRoot := setupTempProcRoot(t)
	selfDir := filepath.Join(tmpRoot, "proc", "self")
	mustMkdirAll(t, selfDir)
	tmpFS := "tmpfs"
	mountInfo := strings.Join([]string{
		"35 23 8:0 / / rw,relatime - xfs /dev/sda1 rw,attr2",
		"36 35 8:0 /var/lib /var/lib rw,relatime - xfs /dev/sda1 rw,attr2",
		fmt.Sprintf("37 35 0:45 / /run rw,nosuid,nodev - %s %s rw,size=1024k", tmpFS, tmpFS),
		"38 35 8:0 / / rw,relatime - xfs /dev/sda1 rw,attr2",
	}, "\n") + "\n"
	mustWriteFile(t, filepath.Join(selfDir, "mountinfo"), mountInfo)

	got, err := xfsMountPoints()
	if err != nil {
		t.Fatalf("xfsMountPoints(): %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("xfsMountPoints(): got %d mounts, want 2", len(got))
	}
	if !slices.Contains(got, "/") || !slices.Contains(got, "/var/lib") {
		t.Errorf("xfsMountPoints(): got %v, want contains / and /var/lib", got)
	}
}

func TestMatchXfsMount(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		xfsMounts []string
		want      string
	}{
		{
			name:      "nested-mount-matches-first",
			path:      "/var/lib/container/rootfs",
			xfsMounts: []string{"/var/lib", "/"},
			want:      "/var/lib",
		},
		{name: "root-mount-matches", path: "/usr/lib/libc.so", xfsMounts: []string{"/"}, want: "/"},
		{name: "non-xfs-path", path: "/usr/lib/libc.so", xfsMounts: []string{"/var/lib"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matchXfsMount(tt.path, tt.xfsMounts)
			if got != tt.want {
				t.Errorf("matchXfsMount(%q): got %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestLowerDirFromMountInfo(t *testing.T) {
	tmpRoot := setupTempProcRoot(t)
	processID := uint32(1001)
	procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
	mustMkdirAll(t, procDir)
	overlayFS := "overlay"
	mountInfo := "35 23 8:0 / / rw,relatime - xfs /dev/sda1 rw,attr2\n" +
		fmt.Sprintf(
			"36 35 0:32 / / rw,relatime - %s %s rw,lowerdir=/layers/base:/layers/final,upperdir=/layers/upper,workdir=/layers/work\n",
			overlayFS,
			overlayFS,
		)
	mustWriteFile(t, filepath.Join(procDir, "mountinfo"), mountInfo)

	got, err := lowerDirFromMountInfo(processID)
	if err != nil {
		t.Fatalf("lowerDirFromMountInfo(%d): %v", processID, err)
	}
	if got != "/layers/final" {
		t.Errorf("lowerDirFromMountInfo(%d): got %q, want %q", processID, got, "/layers/final")
	}
}

func TestLowerDirFromMountInfoNotFound(t *testing.T) {
	tmpRoot := setupTempProcRoot(t)
	processID := uint32(1001)
	procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
	mustMkdirAll(t, procDir)
	mountInfo := "35 23 8:0 / / rw,relatime - xfs /dev/sda1 rw,attr2\n"
	mustWriteFile(t, filepath.Join(procDir, "mountinfo"), mountInfo)

	_, err := lowerDirFromMountInfo(processID)
	if err == nil {
		t.Errorf("lowerDirFromMountInfo(%d): got nil error, want non-nil", processID)
	}
}

// Reuse the small ELF fixture's headers and string table, replacing only symtab.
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
		for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
			t.Run(fmt.Sprintf("%s/%s", class, order), func(t *testing.T) {
				size := uint64(elf.Sym64Size)
				if class == elf.ELFCLASS32 {
					size = elf.Sym32Size
				}
				for _, count := range []int{0, 1, int(24*1024/size) - 1, int(24 * 1024 / size), int(48*1024/size) + 3} {
					data := indexRecords(class, order, count, 1)
					image, _ := indexFixture(t, data, "")
					f, err := elf.NewFile(bytes.NewReader(image))
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					f.Class = class
					f.ByteOrder = order
					got, err := buildELFSymbolIndex(f, f.SectionByType(elf.SHT_SYMTAB), size)
					if err != nil {
						t.Fatal(err)
					}
					want := make([]elfSymbolCandidate, 0, count)
					for i := 1; i <= count; i++ {
						want = append(want, elfSymbolCandidate{nameOffset: uint32(i), value: uint64(0x1000 + (count-i)/2*16), size: 8})
					}
					slices.SortStableFunc(want, func(a, b elfSymbolCandidate) int {
						if a.value < b.value {
							return -1
						}
						if a.value > b.value {
							return 1
						}
						return 0
					})
					if !slices.Equal(got, want) {
						t.Fatalf("count %d: wrong index or alias order", count)
					}
					if count > 1 {
						// The first two candidates alias the same address. Give them
						// distinct names in the fixture's real string table.
						got[0].nameOffset = 1
						got[1].nameOffset = 8
						pc := want[0].value
						stringsSection := f.Sections[f.SectionByType(elf.SHT_SYMTAB).Link]
						selected, _, _, err := materializeELFSymbolCandidates(stringsSection, got, []uint64{pc}, newELFSymbolParseState(DefaultELFSymbolLimits()))
						if err != nil || len(selected) != 1 || matchedName(selected[pc]) != "otherx" || selected[pc].Addr != pc || selected[pc].Size != 8 {
							t.Fatalf("count %d: last equal-address alias: got %v, %v", count, selected, err)
						}
					}
				}
			})
		}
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
			// Every function shares the valid fixture string offset.
			for i := elf.Sym64Size; i < len(data); i += elf.Sym64Size {
				binary.LittleEndian.PutUint32(data[i:], 1)
			}
			image, offset := indexFixture(t, data, "")
			probe := &indexReadProbe{data: image, start: offset, truncate: tc.truncate}
			f, err := elf.NewFile(probe)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			probe.bytes = 0
			probe.maxRead = 0
			limits := DefaultELFSymbolLimits()
			if tc.limit {
				limits.MaxMetadataBytes = uint64(len(data) - 1)
			}
			state := newELFSymbolParseState(limits)
			got, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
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
			if err != nil || matchedName(got[0x1001]) != "target" {
				t.Fatalf("resolution: %v %v", got, err)
			}
			if probe.maxRead > 24*1024 {
				t.Fatalf("whole-table read: %d bytes", probe.maxRead)
			}
			reads := probe.bytes
			if _, err = state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1002); err != nil || probe.bytes != reads {
				t.Fatalf("cached index reread table: %v", err)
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
			limits := DefaultELFSymbolLimits()
			limits.MaxMetadataBytes = uint64(len(data))
			limits.MaxSymbolAndCacheCount = 2050
			state := newELFSymbolParseState(limits)
			got, err := state.parseSource(f, elfSymbolTable{typ: elf.SHT_SYMTAB}, 0x1001)
			if err != nil || matchedName(got[0x1001]) != "target" || state.metadataBytes != uint64(len(data)) {
				t.Fatalf("compressed table: %v %v", got, err)
			}
			limits.MaxMetadataBytes--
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
