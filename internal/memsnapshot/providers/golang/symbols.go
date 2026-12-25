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

package golang

import (
	"context"
	"debug/elf"
	"debug/gosym"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

// symbolizer only queries copied metadata; it remains usable after the target exits.
type symbolizer struct {
	table    *gosym.Table
	pcln     *addr2line.GoPCLN
	loadBias uint64
	lineErr  error // First corrupt line program encountered in this snapshot.
}

func readSnapshotFunctions(ctx context.Context, file *elf.File, anchors []string) (runtimeFunctions, error) {
	pcln, err := symbol.ReadGoPCLN(ctx, file, anchors...)
	if errors.Is(err, errors.ErrUnsupported) {
		table, err := symbol.ReadGoTable(ctx, file)
		if err != nil {
			return nil, err
		}
		return table, nil
	}
	if err != nil {
		return nil, err
	}
	return pcln, nil
}

func (r *processReader) snapshotSymbols(ctx context.Context) (*symbolizer, error) {
	if r.runtime.functions == nil {
		functions, err := readSnapshotFunctions(ctx, r.elfFile, nil)
		if err != nil {
			return nil, err
		}
		r.runtime.functions = functions
	}
	if pcln, ok := r.runtime.functions.(*addr2line.GoPCLN); ok {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &symbolizer{pcln: pcln, loadBias: r.runtime.loadBias}, nil
	}
	return r.buildSymbolizer(ctx)
}

// The full table also supports reverse lookups. Reuse it for merged and
// compressed sections when runtime discovery already decoded it.
func (r *processReader) buildSymbolizer(ctx context.Context) (*symbolizer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	table, ok := r.runtime.functions.(*gosym.Table)
	if !ok {
		var err error
		table, err = symbol.ReadGoTable(ctx, r.elfFile)
		if err != nil {
			return nil, err
		}
	}
	return &symbolizer{table: table, loadBias: r.runtime.loadBias}, nil
}

// Keep the function name separate from its display frame so source locations
// cannot change the allocation-site name, including names containing commas.
func (s *symbolizer) resolve(runtimePC uint64) (name, frame string) {
	if s == nil || runtimePC <= s.loadBias {
		return "", ""
	}
	// runtime.MemProfile stacks contain return PCs. Move into the call
	// instruction so boundary PCs are attributed to the allocating function.
	pc := runtimePC - s.loadBias - 1
	var file string
	var line int
	switch {
	case s.pcln != nil:
		result, err := s.pcln.Resolve(pc)
		if err != nil && s.lineErr == nil && !errors.Is(err, addr2line.ErrSourceLineNotFound) {
			s.lineErr = err
		}
		if len(result.Frames) == 0 {
			return "", ""
		}
		f := result.Frames[0]
		name, file, line = f.Name, f.File, int(f.Line)
	case s.table != nil:
		var fn *gosym.Func
		file, line, fn = s.table.PCToLine(pc)
		if fn == nil || fn.Sym == nil {
			return "", ""
		}
		name = fn.Name
	}
	if file == "" || line <= 0 {
		return name, name
	}
	return name, fmt.Sprintf("%s, %s:%d", name, file, line)
}

// A nil symbolizer preserves raw PCs so collected allocations remain available.
func (s *symbolizer) resolveStack(stack []byte, order binary.ByteOrder) (name string, frames []string) {
	frames = make([]string, 0, len(stack)/8)
	var firstName string
	for offset := 0; offset < len(stack); offset += 8 {
		pc := order.Uint64(stack[offset : offset+8])
		function, frame := s.resolve(pc)
		if function == "" {
			function = fmt.Sprintf("0x%x", pc)
			frame = function
		}
		if offset == 0 {
			firstName = function
		}
		// Match pprof's allocation-site naming while retaining runtime frames.
		if name == "" && !strings.HasPrefix(function, "runtime.") &&
			!strings.HasPrefix(function, "internal/runtime/") {
			name = function
		}
		frames = append(frames, frame)
	}
	if name == "" {
		name = firstName
	}
	return name, frames
}
