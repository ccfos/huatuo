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
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

// symbolizer only queries copied metadata; it remains usable after the target exits.
type symbolizer struct {
	lines    addr2line.LineResolver
	loadBias uint64
	lineErr  error // First corrupt line program encountered in this snapshot.
}

func (r *processReader) snapshotSymbols(ctx context.Context) (*symbolizer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.runtime.pcln == nil {
		pcln, err := symbol.ReadGoPCLN(ctx, r.elfFile, r.runtime.symtab)
		if err != nil {
			return nil, err
		}
		r.runtime.pcln = pcln
		r.runtime.symtab = nil
	}
	return &symbolizer{
		lines:    r.runtime.pcln,
		loadBias: r.runtime.loadBias,
	}, nil
}

// Keep the function name separate from its display frame so source locations
// cannot change the allocation-site name, including names containing commas.
func (s *symbolizer) resolve(runtimePC uint64) (name, frame string) {
	if s == nil || s.lines == nil || runtimePC <= s.loadBias {
		return "", ""
	}
	// runtime.MemProfile stacks contain return PCs. Move into the call
	// instruction so boundary PCs are attributed to the allocating function.
	pc := runtimePC - s.loadBias - 1
	result, err := s.lines.Resolve(pc)
	if err != nil && s.lineErr == nil && !errors.Is(err, addr2line.ErrSourceLineNotFound) {
		s.lineErr = err
	}
	if len(result.Frames) == 0 {
		return "", ""
	}
	f := result.Frames[0]
	if f.File == "" || f.Line <= 0 {
		return f.Name, f.Name
	}
	return f.Name, fmt.Sprintf("%s, %s:%d", f.Name, f.File, f.Line)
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
