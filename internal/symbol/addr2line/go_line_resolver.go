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
	"debug/gosym"
	"fmt"

	"github.com/ccfos/huatuo/pkg/types"
)

// GoLineResolver looks up link-time PCs in a prepared Go function table.
type GoLineResolver struct {
	table *gosym.Table
}

// NewGoLineResolver uses a table built with the verified Go text address.
func NewGoLineResolver(table *gosym.Table) *GoLineResolver {
	return &GoLineResolver{table: table}
}

func (r *GoLineResolver) Resolve(pc uint64) (Result, error) {
	if r.table == nil {
		return Result{}, ErrClosed
	}
	file, line, fn := r.table.PCToLine(pc)
	if fn == nil {
		return Result{}, fmt.Errorf("Go pc %#x: %w", pc, ErrSourceLineNotFound)
	}
	var frame types.ProfileFrame
	if fn.Sym != nil {
		frame.Name = fn.Name
	}
	// A stripped binary may have a usable name only in pclntab.
	if file == "" || line <= 0 {
		var result Result
		if frame.Name != "" {
			result.Frames = []types.ProfileFrame{frame}
		}
		return result, fmt.Errorf("Go pc %#x: pclntab has no reliable file and line: %w", pc, ErrSourceLineNotFound)
	}
	frame.File, frame.Line = file, int64(line)
	return Result{Frames: []types.ProfileFrame{frame}, Fallback: ErrNoInlineInfo}, nil
}

func (r *GoLineResolver) Close() error {
	r.table = nil
	return nil
}
