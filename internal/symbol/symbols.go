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
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// symbol is the unified symbol descriptor shared by all resolvers.
type symbol struct {
	Addr   uint64
	Size   uint64 // 0 = unknown (kernel symbols)
	Name   string
	Module string
}

func (s symbol) String() string {
	return fmt.Sprintf("{Addr: %x Name: %s Module: %s}", s.Addr, s.Name, s.Module)
}

// symbols is a symbol slice sorted by Addr ascending.
type symbols []*symbol

func (syms symbols) sort() {
	sort.Slice(syms, func(i, j int) bool { return syms[i].Addr < syms[j].Addr })
}

// searchFloorIndex returns the index of the largest item that is <= key.
// The callback should return true when item[index] > key.
func searchFloorIndex(n int, isGreater func(index int) bool) int {
	if n == 0 {
		return -1
	}
	return sort.Search(n, isGreater) - 1
}

// floorSym returns the last symbol with Addr <= key, or nil.
func (syms symbols) floorSym(key uint64) *symbol {
	idx := searchFloorIndex(len(syms), func(i int) bool { return syms[i].Addr > key })
	if idx < 0 || idx >= len(syms) {
		return nil
	}
	return syms[idx]
}

type outType uint8

const (
	outTypeString outType = iota
	outTypeBytes
)

type stackFrames struct {
	strings []string
	bytes   [][]byte
}

// resolveStack resolves frames in forward order over the valid stack prefix
// ([0:firstZero], or full slice if no zero terminator exists).
func resolveStack(stack []uint64, resolve func(addr uint64) string, out ...outType) stackFrames {
	mode := outTypeString
	if len(out) > 0 {
		mode = out[0]
	}
	frames := stackFrames{
		strings: []string{},
		bytes:   [][]byte{},
	}
	if mode == outTypeBytes {
		frames.bytes = make([][]byte, 0, len(stack))
	} else {
		frames.strings = make([]string, 0, len(stack))
	}
	valid := len(stack)
	for i, addr := range stack {
		if addr == 0 {
			valid = i
			break
		}
	}

	for i := 0; i < valid; i++ {
		addr := stack[i]
		name := resolve(addr)
		if name == "" {
			name = failFrame("", "")
		}
		if mode == outTypeBytes {
			frames.bytes = append(frames.bytes, []byte(name))
		} else {
			frames.strings = append(frames.strings, name)
		}
	}
	return frames
}

// AppendStackLines keeps a multiline event together in a single destination write.
func AppendStackLines(dst []byte, stack string) []byte {
	i := 0
	for frame := range strings.SplitSeq(stack, "\n") {
		if frame == "" {
			continue
		}
		dst = append(dst, "\t#"...)
		dst = strconv.AppendInt(dst, int64(i), 10)
		if i < 10 {
			dst = append(dst, ' ')
		}
		dst = append(dst, "  "...)
		dst = append(dst, frame...)
		dst = append(dst, '\n')
		i++
	}
	return dst
}
