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

package bpfmap

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cilium/ebpf"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/pkg/types"
)

// StackTraceLen matches PERF_MAX_STACK_DEPTH used when allocating BPF stack maps.
const StackTraceLen = 127

// ReadStackTrace reads a stack by ID, including ID zero. Callers must filter
// capture-failure sentinels before reading. Missing lookups wrap ErrStackNotFound;
// malformed values wrap ErrInvalidStackData. Other lookup errors retain their
// identity. No partial stack is returned.
func ReadStackTrace(b bpf.BPF, mapID, stackID uint32) ([StackTraceLen]uint64, error) {
	var stack [StackTraceLen]uint64
	var key [4]byte
	binary.LittleEndian.PutUint32(key[:], stackID)
	raw, err := b.ReadMap(mapID, key[:])
	if err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			err = ErrStackNotFound
		}
		return stack, fmt.Errorf("read stack map %d ID %d: %w", mapID, stackID, err)
	}

	// LookupBytes reports missing keys as (nil, nil).
	if raw == nil {
		return stack, fmt.Errorf("read stack map %d ID %d: %w", mapID, stackID, ErrStackNotFound)
	}

	if len(raw) != StackTraceLen*8 {
		return stack, fmt.Errorf(
			"%w: map %d ID %d: got %d bytes, want %d",
			ErrInvalidStackData, mapID, stackID, len(raw), StackTraceLen*8,
		)
	}

	for i := range stack {
		stack[i] = binary.LittleEndian.Uint64(raw[i*8:])
	}

	return stack, nil
}

// StackFrames pairs a leaf-first BPF stack with root-first symbol names.
// Resolvers stop at the first zero. With no resolver, retain the same prefix
// as hexadecimal addresses so unrelated unresolved stacks stay distinct.
func StackFrames(addresses []uint64, names []string) []types.ProfileFrame {
	depth := len(names)
	if names == nil {
		depth = slices.Index(addresses, 0)
		if depth < 0 {
			depth = len(addresses)
		}
	}

	frames := make([]types.ProfileFrame, depth)
	for i := range frames {
		var name string
		if names != nil {
			name = names[i]
		}
		if name == "" || name == "unknown" || strings.HasPrefix(name, "unknown ") || strings.HasPrefix(name, "[unknown]/") {
			name = fmt.Sprintf("0x%x", addresses[depth-1-i])
		}
		frames[i].Name = name
	}
	return frames
}
