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

func TestReadGoTable(t *testing.T) {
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
			if _, err := file.Section(".text").Data(); err != nil {
				t.Fatalf("caller file closed: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := ReadGoTable(ctx, file); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
			if mode != "exe" {
				return
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			section := file.Section(".gopclntab")
			for _, test := range []struct {
				name  string
				patch func([]byte)
			}{
				{"magic", func(p []byte) { p[0] = 0 }},
				{"count", func(p []byte) { file.ByteOrder.PutUint64(p[8:], maxGoSymbolEntries+1) }},
				{"offset", func(p []byte) { file.ByteOrder.PutUint64(p[32:], uint64(len(raw))) }},
			} {
				t.Run(test.name, func(t *testing.T) {
					data := bytes.Clone(raw)
					test.patch(data[section.Offset:])
					corrupt, err := elf.NewFile(bytes.NewReader(data))
					if err != nil {
						t.Fatal(err)
					}
					defer corrupt.Close()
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

func TestGoSymbolBudget(t *testing.T) {
	for _, counts := range [][3]uint64{{maxGoSymbolBytes, 0, 0}, {0, ^uint64(0), 0}, {0, 0, ^uint64(0)}} {
		if _, err := goSymbolBudget(counts[0], counts[1], counts[2]); err == nil {
			t.Fatalf("accepted budget: %v", counts)
		}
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
