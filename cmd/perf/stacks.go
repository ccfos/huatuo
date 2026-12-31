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

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
)

const (
	perfStackDepth    = 20
	kernelFrameSuffix = "_[k]"
)

type eventdata struct {
	Ustack     [perfStackDepth]uint64
	Kstack     [perfStackDepth]uint64
	UstackSize int64
	KstackSize int64
	Pid        uint32
	Name       [16]byte
}

// readAndVisitPerfStacks visits root-first stacks. The visitor borrows frames only
// for the duration of the call.
func readAndVisitPerfStacks(b bpf.BPF, kernelLineMode symbol.KernelLineMode, visit func(frames []string, weight int64) error) (err error) {
	items, err := b.DumpMapByName("counts")
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}

	// Sort references so each swap leaves both fixed-size PC arrays in place.
	keys := make([]eventdata, len(items))
	samples := make([]struct {
		key   *eventdata
		count uint64
	}, len(items))
	for i, item := range items {
		samples[i].key = &keys[i]
		if _, err := binary.Decode(item.Key, binary.LittleEndian, &keys[i]); err != nil {
			return fmt.Errorf("decode counts map key: %w", err)
		}
		if _, err := binary.Decode(item.Value, binary.LittleEndian, &samples[i].count); err != nil {
			return fmt.Errorf("decode counts map value: %w", err)
		}
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].count < samples[j].count })

	resolver := symbol.NewResolver(kernelLineMode)
	defer func() { err = errors.Join(err, resolver.Close()) }()

	frames := make([]string, 0, 1+2*perfStackDepth)
	for _, sample := range samples {
		key := sample.key
		frames = append(frames[:0], bytesutil.ToStr(key.Name[:]))
		user := resolver.Symbolize(key.Pid, key.Ustack[:], key.UstackSize)
		frames, err = appendPerfStack(frames, user, "")
		if err != nil {
			return fmt.Errorf("symbolize user stack for PID %d: %w", key.Pid, err)
		}

		kernel := resolver.Symbolize(0, key.Kstack[:], key.KstackSize)
		frames, err = appendPerfStack(frames, kernel, kernelFrameSuffix)
		if err != nil {
			return fmt.Errorf("symbolize kernel stack: %w", err)
		}
		if err := visit(frames, int64(sample.count)); err != nil {
			return err
		}
	}
	return nil
}

func appendPerfStack(dst []string, stack symbol.ResolvedStack, suffix string) ([]string, error) {
	if stack.Err != nil {
		return nil, stack.Err
	}

	for _, f := range stack.FormatAllFrames() {
		name := f.Name
		// Both views group by label. A literal name can mimic a source location or kernel suffix.
		if strings.ContainsRune(name, '"') || strings.HasSuffix(name, kernelFrameSuffix) {
			name = strconv.Quote(name)
		}
		if f.File != "" && f.Line > 0 {
			name = fmt.Sprintf("%s %q:%d", name, f.File, f.Line)
		}
		dst = append(dst, name+suffix)
	}

	return dst, nil
}
