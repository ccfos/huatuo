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
	"errors"

	"github.com/ccfos/huatuo/pkg/types"
)

// LineResolver owns one prepared file. PCs use its link-time address space.
type LineResolver interface {
	Resolve(queryPC uint64) (SourceLines, error)
	Close() error
}

// SourceLines holds the frames for one PC, innermost first. FullChain marks
// a complete inline chain. When set, Fallback explains why expansion stopped
// at a single source location.
type SourceLines struct {
	Frames    []types.ProfileFrame
	FullChain bool
	Fallback  error
}

// IsCacheable accepts single positions and complete inline chains. The caller
// must also check lookup errors, including failures to verify the mapping.
func (r SourceLines) IsCacheable() bool {
	//nolint:errorlint // A joined fallback may contain a lookup failure.
	if r.Fallback != nil && r.Fallback != ErrNoInlineInfo {
		return false
	}
	return len(r.Frames) <= 1 || r.FullChain
}

// ErrSourceLineNotFound denotes a PC without a source line.
var ErrSourceLineNotFound = errors.New("addr2line: source line not found")

// ErrClosed denotes a reader whose cleanup has begun.
var ErrClosed = errors.New("addr2line: reader is closed")

// ErrNoInlineInfo denotes a supported single location without an inline chain.
var ErrNoInlineInfo = errors.New("addr2line: inline chain unavailable")
