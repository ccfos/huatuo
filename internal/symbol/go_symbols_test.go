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
	"debug/gosym"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

func checkGoFunctionWithoutSourcePosition(t *testing.T, raw []byte, first *gosym.Func) {
	t.Helper()
	file := openELFFixture(t, raw)
	section := goPCLNSection(file)
	// Clear the first function's pcfile offset to simulate missing source information.
	data := raw[section.Offset:]
	index := data[goWord(data[8:], file.ByteOrder, int(data[7]), 7):]
	record := file.ByteOrder.Uint32(index[4:])
	file.ByteOrder.PutUint32(index[record+20:], 0)

	pc := first.Entry
	var lineState lineResolverState
	lines := lineState.open("no-source", func() (addr2line.LineResolver, error) {
		return newDetachedGoResolver(file, section)
	})
	defer lines.close()

	// A repeated lookup must not turn a name-only result into a cached miss.
	for range 2 {
		var f ResolvedFrame
		f.LineInfo, f.LineErr = lines.resolve(pc)
		if !errors.Is(f.LineErr, addr2line.ErrSourceLineNotFound) || errors.Is(f.LineErr, addr2line.ErrOutsideGoText) {
			t.Fatalf("missing source position: %+v", f)
		}

		stack := ResolvedStack{
			PCs:    []uint64{pc},
			Frames: []ResolvedFrame{f},
		}
		output := stack.FormatBatchFrames()
		if len(output) != 1 || output[0] != (types.ProfileFrame{Name: first.Name}) {
			t.Errorf("profile frames = %+v, want the Go function name only", output)
		}
		locations := stack.FormatFramesByPC()
		if len(locations) != 1 || len(locations[0]) != 1 || locations[0][0] != (types.ProfileFrame{Name: first.Name}) {
			t.Errorf("event stack = %+v", locations)
		}
	}
}

func TestGoPCLNReaders(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "main.go")
	if err := os.WriteFile(source, []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"exe", "pie", "stripped"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(dir, mode)
			args := []string{"build", "-o", path}
			if mode == "pie" {
				args = append(args, "-buildmode=pie")
			}
			if mode == "stripped" {
				args = append(args, "-ldflags=-s -w")
			}
			args = append(args, source)
			if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
				t.Fatalf("build: %v: %s", err, out)
			}
			file, err := elf.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			// Compare the on-demand index with the standard library on the same ELF.
			section := goPCLNSection(file)
			data, err := section.Data()
			if err != nil {
				t.Fatal(err)
			}
			var reader addr2line.GoPCLN
			header, err := reader.ParseHeader(data, file.ByteOrder)
			if err != nil {
				t.Fatal(err)
			}
			start, err := resolveGoTextStart(t.Context(), file, section, nil, header, false)
			if err != nil {
				t.Fatal(err)
			}
			table, err := gosym.NewTable(nil, gosym.NewLineTable(data, start))
			if err != nil {
				t.Fatal(err)
			}
			fn := table.LookupFunc("main.main")
			if fn == nil || table.PCToFunc(fn.Entry) != fn {
				t.Fatal("missing main.main at link-time PC")
			}
			pcln, err := ReadGoPCLN(t.Context(), file, nil, "runtime.main")
			if err != nil {
				t.Fatal(err)
			}
			anchor := pcln.LookupFunc("runtime.main")
			want := table.LookupFunc("runtime.main")
			if anchor == nil || want == nil || anchor.Entry != want.Entry {
				t.Fatalf("runtime.main anchor = %v, full table = %v", anchor, want)
			}
			// Only the runtime anchor is indexed by name. Other PCs still resolve.
			if pcln.LookupFunc("main.main") != nil {
				t.Fatal("indexed unrequested main.main")
			}
			line, err := pcln.Resolve(fn.Entry)
			if err != nil || len(line.Frames) != 1 || line.Frames[0] != (types.ProfileFrame{
				Name: "main.main",
				File: source,
				Line: 2,
			}) {
				t.Fatalf("main.main at %#x: %+v, %v", fn.Entry, line, err)
			}
			for _, pc := range []uint64{start + header.FirstOffset - 1, start + header.EndOffset} {
				_, err := pcln.Resolve(pc)
				if !errors.Is(err, addr2line.ErrOutsideGoText) || !errors.Is(err, addr2line.ErrSourceLineNotFound) {
					t.Fatalf("PC %#x outside Go functions: %v", pc, err)
				}
			}
			if _, err := file.Section(".text").Data(); err != nil {
				t.Fatalf("caller file closed: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := ReadGoPCLN(ctx, file, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadGoPCLN after cancellation: %v", err)
			}
			if mode == "pie" {
				return
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "stripped" {
				checkStrippedGoTextAnchor(t, raw, header, start, fn.Entry)
				return
			}
			checkGoFunctionWithoutSourcePosition(t, bytes.Clone(raw), &table.Funcs[0])
			checkGoRuntimeTextAnchor(t, file, raw, section.Offset, source)
			checkGoPCLNNameBudget(t, file, table, bytes.Clone(raw[section.Offset:section.Offset+section.Size]))
			for _, test := range []struct {
				name  string
				patch func([]byte)
			}{
				{"function-name-offset", func(p []byte) {
					// Corrupt the first _func.nameOff without changing the PC index.
					functions := p[goWord(p[8:], file.ByteOrder, int(p[7]), 7):]
					record := file.ByteOrder.Uint32(functions[4:])
					file.ByteOrder.PutUint32(functions[record+4:], ^uint32(0))
				}},
				{"magic", func(p []byte) { p[0] = 0 }},
				{"count", func(p []byte) { file.ByteOrder.PutUint64(p[8:], 1<<18+1) }},
				{"file-count", func(p []byte) { file.ByteOrder.PutUint64(p[8+int(p[7]):], 1<<18+1) }},
				{"offset", func(p []byte) { file.ByteOrder.PutUint64(p[32:], uint64(len(raw))) }},
			} {
				t.Run(test.name, func(t *testing.T) {
					data := bytes.Clone(raw)
					test.patch(data[section.Offset:])
					corrupt := openELFFixture(t, data)
					if _, err := ReadGoPCLN(t.Context(), corrupt, nil); err == nil {
						t.Fatal("ReadGoPCLN accepted corrupt pclntab")
					}
					if _, err := newDetachedGoResolver(corrupt, goPCLNSection(corrupt)); err == nil {
						t.Fatal("accepted corrupt pclntab")
					}
				})
			}
			section.Size = maxPCLNTableBytes + 1
			if _, err := ReadGoPCLN(t.Context(), file, nil); err == nil {
				t.Fatal("accepted oversized pclntab")
			}
		})
	}
}

func checkStrippedGoTextAnchor(t *testing.T, raw []byte, header addr2line.GoPCLNHeader, start, mainPC uint64) {
	t.Helper()
	file := openELFFixture(t, raw)
	section := goPCLNSection(file)
	setPCLNTextStart(t, file, raw[section.Offset:], 0)

	var prefix []byte
	if module := file.Section(".go.module"); module != nil {
		prefix = raw[module.Offset : module.Offset+module.Size]
	} else {
		// Supply the Go 1.26 module prefix when the fixture compiler predates it.
		prefix = make([]byte, 23*header.PointerSize)
		for i, word := range map[int]uint64{
			0:  section.Addr,
			20: start + header.FirstOffset,
			21: start + header.EndOffset,
			22: start,
		} {
			at := prefix[i*header.PointerSize:]
			if header.PointerSize == 4 {
				file.ByteOrder.PutUint32(at, uint32(word))
			} else {
				file.ByteOrder.PutUint64(at, word)
			}
		}
		file.Sections = append(file.Sections, &elf.Section{
			SectionHeader: elf.SectionHeader{
				Name:  ".go.module",
				Type:  elf.SHT_PROGBITS,
				Flags: elf.SHF_ALLOC,
				Size:  uint64(len(prefix)),
			},
			ReaderAt: bytes.NewReader(prefix),
		})
	}

	reader, err := newDetachedGoResolver(file, section)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	line, err := reader.Resolve(mainPC)
	if err != nil || len(line.Frames) != 1 || line.Frames[0].Name != "main.main" || line.Frames[0].Line != 2 {
		t.Fatalf("main.main with .go.module: %+v, %v", line, err)
	}

	for _, index := range []int{0, 20, 21, 22} {
		prefix[index*header.PointerSize] ^= 1
		if _, err := newDetachedGoResolver(file, section); err == nil {
			t.Errorf("accepted invalid .go.module word %d", index)
		}
		prefix[index*header.PointerSize] ^= 1
	}

	// Only snapshot symbol lookups may fall back to .text without an anchor.
	file.Section(".go.module").Name = ""
	if _, err := newDetachedGoResolver(file, section); err == nil {
		t.Fatal("strict Go source lookup accepted an unanchored stripped ELF")
	}
	snapshot, err := ReadGoPCLN(t.Context(), file, nil, "main.main")
	if err != nil {
		t.Fatal(err)
	}
	mainFunc := snapshot.LookupFunc("main.main")
	if mainFunc == nil || mainFunc.Entry != mainPC-start+file.Section(".text").Addr {
		t.Fatalf("snapshot main.main entry with a missing anchor: %v", mainFunc)
	}
}

func setPCLNTextStart(t *testing.T, file *elf.File, data []byte, addr uint64) {
	t.Helper()
	switch data[7] {
	case 4:
		file.ByteOrder.PutUint32(data[16:], uint32(addr))
	case 8:
		file.ByteOrder.PutUint64(data[24:], addr)
	default:
		t.Fatalf("unexpected pclntab pointer size %d", data[7])
	}
}

func checkGoRuntimeTextAnchor(t *testing.T, file *elf.File, raw []byte, pclnOffset uint64, source string) {
	t.Helper()
	syms, err := file.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	var textPC, mainPC uint64
	for _, sym := range syms {
		switch sym.Name {
		case "runtime.text":
			textPC = sym.Value
		case "main.main":
			mainPC = sym.Value
		}
	}
	if textPC == 0 || mainPC == 0 {
		t.Fatal("fixture lacks independent runtime.text or main.main ELF symbol")
	}
	for _, tc := range []struct {
		name        string
		headerPC    uint64
		hideSymbols bool
		mergedPCLN  bool
		wantError   bool
	}{
		{
			name:        "header",
			headerPC:    textPC,
			hideSymbols: true,
		},
		{name: "runtime-symbol"},
		{
			name:       "merged-pclntab",
			mergedPCLN: true,
		},
		{
			name:      "invalid-header",
			headerPC:  1,
			wantError: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(raw)
			setPCLNTextStart(t, file, data[pclnOffset:], tc.headerPC)
			probe := &indexReadProbe{data: data}
			image, err := elf.NewFile(probe)
			if err != nil {
				t.Fatal(err)
			}
			defer image.Close()

			// External linking can place a C prefix before Go functions.
			image.Section(".text").Addr = textPC - 0x100
			if module := image.Section(".go.module"); module != nil {
				module.Name = ""
			}
			if tc.hideSymbols {
				image.SectionByType(elf.SHT_SYMTAB).Type = elf.SHT_NULL
			}
			if tc.mergedPCLN {
				image.Section(".gopclntab").Name = ""
			}

			probe.bytes = 0
			r, err := newDetachedGoResolver(image, goPCLNSection(image))
			if tc.wantError {
				if err == nil {
					t.Fatal("accepted Go text anchor outside executable PT_LOAD")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if tc.mergedPCLN {
				// One pass reads the symbol and string tables, then the pclntab range.
				symtab := image.SectionByType(elf.SHT_SYMTAB)
				limit := symtab.Size + image.Sections[symtab.Link].Size + file.Section(".gopclntab").Size
				if uint64(probe.bytes) > limit {
					t.Fatalf("read %d bytes for merged pclntab, one pass needs at most %d", probe.bytes, limit)
				}
			}

			line, err := r.Resolve(mainPC)
			if err != nil || line.FullChain || !errors.Is(line.Fallback, addr2line.ErrNoInlineInfo) || len(line.Frames) != 1 {
				t.Fatalf("main.main PC %#x: %+v, %v", mainPC, line, err)
			}
			if f := line.Frames[0]; f.Name != "main.main" || f.File != source || f.Line != 2 {
				t.Fatalf("main.main PC %#x: got %+v, want %s:2", mainPC, f, source)
			}
			snapshot, err := ReadGoPCLN(t.Context(), image, nil, "main.main")
			if err != nil {
				t.Fatal(err)
			}
			if f := snapshot.LookupFunc("main.main"); f == nil || f.Entry != mainPC {
				t.Fatalf("snapshot link-time main.main entry %v, want %#x", f, mainPC)
			}

			if tc.mergedPCLN {
				// Neither a completed miss nor an error permits another static scan.
				probe.bytes = 0
				if _, err := ReadGoPCLN(t.Context(), image, &GoSymtab{}); err == nil {
					t.Fatal("accepted an empty scan without pclntab bounds")
				}
				if _, err := ReadGoPCLN(t.Context(), image, &GoSymtab{Err: os.ErrPermission}); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("lost static lookup error: %v", err)
				}
				if probe.bytes != 0 {
					t.Fatalf("read %d bytes after a completed scan", probe.bytes)
				}

				symtab := ReadGoSymtab(t.Context(), image, nil)
				if symtab.Err != nil {
					t.Fatal(symtab.Err)
				}
				symtab.Symbols = append(symtab.Symbols, elf.Symbol{
					Name:    "runtime.text",
					Section: elf.SHN_ABS,
					Value:   textPC + 1,
				})
				if _, err := ReadGoPCLN(t.Context(), image, symtab); err == nil {
					t.Fatal("accepted conflicting runtime.text symbols")
				}
			}
		})
	}
}

func checkGoPCLNNameBudget(t *testing.T, file *elf.File, table *gosym.Table, data []byte) {
	t.Helper()
	// Account for the fixture's function names, then two controlled file paths.
	var budget uint64
	for i := range table.Funcs {
		budget += uint64(len(table.Funcs[i].Name) + 1)
	}

	ptrSize := int(data[7])
	files := data[goWord(data[8:], file.ByteOrder, ptrSize, 5):goWord(data[8:], file.ByteOrder, ptrSize, 6)]
	const paths = "a.go\x00b.go\x00"
	if len(files) < addr2line.MaxGoNameBytes+2 {
		t.Fatalf("fixture file table too short: %d", len(files))
	}
	copy(files, paths)
	var reader addr2line.GoPCLN
	if _, err := reader.ParseHeader(data, file.ByteOrder); err != nil {
		t.Fatal(err)
	}
	budget += uint64(len(paths))
	if err := reader.ValidateNames(t.Context(), 2, budget, nil); err != nil {
		t.Fatal(err)
	}
	if err := reader.ValidateNames(t.Context(), 2, budget-1, nil); err == nil {
		t.Fatal("accepted paths exceeding the cumulative budget")
	}

	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	copy(files, bytes.Repeat([]byte{'x'}, addr2line.MaxGoNameBytes+1))
	files[addr2line.MaxGoNameBytes+1] = 0
	if _, err := reader.ParseHeader(data, file.ByteOrder); err != nil {
		t.Fatal(err)
	}
	if err := reader.ValidateNames(t.Context(), 1, maxPCLNNameScanBytes, nil); err == nil {
		t.Fatal("accepted an oversized file name")
	}
}

// Go 1.16 and 1.17 use the same layout. Keep coverage independent of the
// installed compiler, including a link-time PC that cannot fit in a uint32.
func TestGo116PCLN(t *testing.T) {
	for _, width := range []int{4, 8} {
		t.Run(fmt.Sprintf("%d-bit", 8*width), func(t *testing.T) {
			order := binary.LittleEndian
			pc := uint64(0x401000)
			if width == 8 {
				pc += 1 << 32
			}
			put := func(dst []byte, value uint64) {
				if width == 8 {
					order.PutUint64(dst, value)
				} else {
					order.PutUint32(dst, uint32(value))
				}
			}

			const names, cu, files, pcs, funcs = 64, 72, 76, 84, 96
			data := make([]byte, funcs+4*width+32)
			order.PutUint32(data, 0xfffffffa)
			data[6], data[7] = 1, byte(width)
			for i, word := range []uint64{1, 1, names, cu, files, pcs, funcs} {
				put(data[8+i*width:], word)
			}
			copy(data[names:], "main.f\x00")
			copy(data[files:], "f.go\x00")
			// Each PC program covers 16 bytes. Its value starts at -1.
			copy(data[pcs:], []byte{0, 2, 16, 0, 86, 16, 0})
			index := data[funcs:]
			put(index, pc)
			put(index[width:], uint64(3*width))
			put(index[2*width:], pc+16)
			put(index[3*width:], pc)
			fields := index[4*width:]
			order.PutUint32(fields[16:], 1)
			order.PutUint32(fields[20:], 4)

			load := func(data []byte) *addr2line.GoPCLN {
				t.Helper()
				reader := &addr2line.GoPCLN{}
				header, err := reader.ParseHeader(data, order)
				if err != nil {
					t.Fatal(err)
				}
				if header.TextStart != pc || header.FirstOffset != 0 || header.EndOffset != 16 {
					t.Fatalf("invalid code range: %+v", header)
				}
				if err := reader.InitIndex(header.TextStart); err != nil {
					t.Fatal(err)
				}
				return reader
			}
			reader := load(data)
			line, err := reader.Resolve(pc + 15)
			want := types.ProfileFrame{
				Name: "main.f",
				File: "f.go",
				Line: 42,
			}
			if err != nil || len(line.Frames) != 1 || line.Frames[0] != want {
				t.Fatalf("last PC: %+v, %v", line, err)
			}
			if _, err := reader.Resolve(pc + 16); !errors.Is(err, addr2line.ErrOutsideGoText) {
				t.Fatalf("end PC: %v", err)
			}

			// The index is readable. The out-of-bounds record fails only on demand.
			bad := bytes.Clone(data)
			put(bad[funcs+width:], ^uint64(0))
			if _, err := load(bad).Resolve(pc); err == nil || errors.Is(err, addr2line.ErrSourceLineNotFound) {
				t.Fatalf("invalid record offset: %v", err)
			}
		})
	}
}
