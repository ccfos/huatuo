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
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestGoFunctionWithoutSourcePosition(t *testing.T) {
	const pc = 0x1234
	table := &gosym.Table{Funcs: []gosym.Func{{
		Entry:     pc,
		End:       pc + 8,
		Sym:       &gosym.Sym{Name: "main.anchor"},
		Obj:       &gosym.Obj{},
		LineTable: &gosym.LineTable{},
	}}}
	var lineState lineResolverState
	lines := lineState.open("stripped", func() (addr2line.LineResolver, error) {
		return addr2line.NewGoLineResolver(table), nil
	})
	defer lines.close()

	// A repeated lookup must not turn a name-only result into a cached miss.
	for range 2 {
		var f ResolvedFrame
		f.LineInfo, f.LineErr = lines.resolve(pc)
		if !errors.Is(f.LineErr, addr2line.ErrSourceLineNotFound) {
			t.Fatalf("missing source position: %+v", f)
		}

		output := f.AppendProfileFrames(nil, pc)
		if len(output) != 1 || output[0] != (types.ProfileFrame{Name: "main.anchor"}) {
			t.Errorf("profile frames = %+v, want the Go function name only", output)
		}
		names, locations := (ResolvedStack{PCs: []uint64{pc}, frames: []ResolvedFrame{f}}).EventStack()
		if len(names) != 1 || names[0] != "main.anchor" || locations != nil {
			t.Errorf("event stack = %v, locations = %+v", names, locations)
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
			table, err := ReadGoTable(t.Context(), file)
			if err != nil {
				t.Fatal(err)
			}
			fn := table.LookupFunc("main.main")
			if fn == nil || table.PCToFunc(fn.Entry) != fn {
				t.Fatal("missing main.main at link-time PC")
			}
			pcln, err := ReadGoPCLN(t.Context(), file, "runtime.main")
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
			if err != nil || len(line.Frames) != 1 || line.Frames[0] != (types.ProfileFrame{Name: "main.main", File: source, Line: 2}) {
				t.Fatalf("main.main at %#x: %+v, %v", fn.Entry, line, err)
			}
			if _, err := file.Section(".text").Data(); err != nil {
				t.Fatalf("caller file closed: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := ReadGoTable(ctx, file); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
			if _, err := ReadGoPCLN(ctx, file); !errors.Is(err, context.Canceled) {
				t.Fatalf("ReadGoPCLN after cancellation: %v", err)
			}
			if mode == "pie" {
				return
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			section := file.Section(".gopclntab")
			if mode == "stripped" {
				// Source lookups must reject missing or inconsistent anchors.
				// The legacy symbol lookup can still fall back to ELF .text.
				data := bytes.Clone(raw)
				pcln := data[section.Offset:]
				setPCLNTextStart(t, file, pcln, 0)
				noAnchor := openELFFixture(t, data)
				if module := noAnchor.Section(".go.module"); module != nil {
					// Leave the text address intact but invalidate its pcHeader reference.
					data[module.Offset] ^= 1
					if _, err := newGoTableResolver(noAnchor); err == nil {
						t.Fatal("accepted a module referring to a different pclntab")
					}
					module.Name = ""
				}
				if _, err := newGoTableResolver(noAnchor); err == nil {
					t.Fatal("strict Go source lookup accepted an unanchored stripped ELF")
				}
				legacy, err := ReadGoTable(t.Context(), noAnchor)
				if err != nil {
					t.Fatal(err)
				}
				mainFunc := legacy.LookupFunc("main.main")
				anchor, err := pclnTextStart(raw[section.Offset:], file.ByteOrder)
				if err != nil {
					t.Fatal(err)
				}
				if anchor == 0 {
					anchor = file.Section(".text").Addr
				}
				if mainFunc == nil || mainFunc.Entry != fn.Entry-anchor+file.Section(".text").Addr {
					t.Fatalf("legacy main.main entry with a missing anchor: %v", mainFunc)
				}
				return
			}
			checkGoRuntimeTextAnchor(t, file, raw, section.Offset, source)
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
				{"count", func(p []byte) { file.ByteOrder.PutUint64(p[8:], maxGoSymbolEntries+1) }},
				{"offset", func(p []byte) { file.ByteOrder.PutUint64(p[32:], uint64(len(raw))) }},
			} {
				t.Run(test.name, func(t *testing.T) {
					data := bytes.Clone(raw)
					test.patch(data[section.Offset:])
					corrupt := openELFFixture(t, data)
					if _, err := ReadGoPCLN(t.Context(), corrupt); err == nil {
						t.Fatal("ReadGoPCLN accepted corrupt pclntab")
					}
					if _, err := ReadGoTable(t.Context(), corrupt); err == nil {
						t.Fatal("accepted corrupt pclntab")
					}
				})
			}
			section.Size = maxGoSymbolBytes
			if _, err := ReadGoTable(t.Context(), file); err == nil {
				t.Fatal("accepted oversized pclntab")
			}
		})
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
		{name: "header", headerPC: textPC, hideSymbols: true},
		{name: "runtime-symbol"},
		{name: "merged-pclntab", mergedPCLN: true},
		{name: "invalid-header", headerPC: 1, wantError: true},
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
			r, err := newGoTableResolver(image)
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
			legacy, err := ReadGoTable(t.Context(), image)
			if err != nil {
				t.Fatal(err)
			}
			if f := legacy.LookupFunc("main.main"); f == nil || f.Entry != mainPC {
				t.Fatalf("legacy link-time main.main entry %v, want %#x", f, mainPC)
			}
		})
	}
}

func TestGoPCLNNameBudget(t *testing.T) {
	// Both paths fit individually. The shared budget includes both terminators.
	pcln := addr2line.GoPCLN{Files: []byte("a.go\x00b.go\x00")}
	budget := uint64(len(pcln.Files))
	if err := pcln.ValidateNames(t.Context(), 2, budget, nil); err != nil {
		t.Fatal(err)
	}
	if err := pcln.ValidateNames(t.Context(), 2, budget-1, nil); err == nil {
		t.Fatal("accepted paths exceeding the cumulative budget")
	}
	pcln.Files = append(bytes.Repeat([]byte{'x'}, addr2line.MaxGoNameBytes+1), 0)
	if err := pcln.ValidateNames(t.Context(), 1, maxGoSymbolNames, nil); err == nil {
		t.Fatal("accepted an oversized file name")
	}
}

func TestGoSymbolBudget(t *testing.T) {
	for _, counts := range [][3]uint64{{maxGoSymbolBytes, 0, 0}, {0, ^uint64(0), 0}, {0, 0, ^uint64(0)}} {
		if _, err := goSymbolBudget(counts[0], counts[1], counts[2]); err == nil {
			t.Fatalf("accepted budget: %v", counts)
		}
	}
}
