// Copyright 2025, 2026 The HuaTuo Authors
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

// Package bpfmap provides shared stack-map access and native profiler transfer state helpers.
package bpfmap

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cilium/ebpf"

	"github.com/ccfos/huatuo/internal/bpf"
)

// Indices into profiler_state_map. The BPF program owns the layout; userspace
// must use the same indices to flip parity and read the per-ring sample count.
const (
	TransferCountIdx uint32 = 0
	SampleCountAIdx  uint32 = 1
	SampleCountBIdx  uint32 = 2
)

// ReadUint64 fetches a uint64 cell from a BPF map keyed by a uint32 index.
// A missing key is treated as zero so callers can use it on first access.
func ReadUint64(b bpf.BPF, mapID, idx uint32) (uint64, error) {
	var key [4]byte
	binary.LittleEndian.PutUint32(key[:], idx)

	val, err := b.ReadMap(mapID, key[:])
	if err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return 0, nil
		}

		return 0, err
	}

	if len(val) < 8 {
		return 0, nil
	}

	return binary.LittleEndian.Uint64(val), nil
}

// WriteUint64 stores a uint64 value at a uint32-indexed cell in a BPF map.
func WriteUint64(b bpf.BPF, mapID, idx uint32, v uint64) error {
	var key [4]byte
	binary.LittleEndian.PutUint32(key[:], idx)
	var val [8]byte
	binary.LittleEndian.PutUint64(val[:], v)

	return b.WriteMapItems(mapID, []bpf.MapItem{{Key: key[:], Value: val[:]}})
}

// ReadPerCPUCounters reads consecutive u64 array entries starting at key zero.
// A missing or malformed counter must not look like zero lost samples.
func ReadPerCPUCounters(b bpf.BPF, name string, counts []uint64) error {
	mapID := b.MapIDByName(name)
	if mapID == 0 {
		return fmt.Errorf("map %s not found in loaded object", name)
	}

	var key [4]byte
	for i := range counts {
		binary.NativeEndian.PutUint32(key[:], uint32(i))
		raw, err := b.ReadMap(mapID, key[:])
		if err != nil {
			return fmt.Errorf("read %s[%d]: %w", name, i, err)
		}
		count, err := sumUint64Slots(raw)
		if err != nil {
			return fmt.Errorf("decode %s[%d]: %w", name, i, err)
		}
		counts[i] = count
	}
	return nil
}

func sumUint64Slots(raw []byte) (uint64, error) {
	if len(raw) == 0 || len(raw)%8 != 0 {
		return 0, fmt.Errorf("value size %d is not a non-empty sequence of u64", len(raw))
	}

	var total uint64
	for len(raw) > 0 {
		count := binary.NativeEndian.Uint64(raw)
		if count > math.MaxUint64-total {
			return 0, errors.New("per-CPU count overflows uint64")
		}

		total += count
		raw = raw[8:]
	}

	return total, nil
}
