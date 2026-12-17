// Copyright 2025-2026 The HuaTuo Authors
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
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/profiling/flamegraph"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/types"

	ingestv1 "github.com/grafana/pyroscope/api/gen/proto/go/ingester/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	phlaremodel "github.com/grafana/pyroscope/pkg/model"
)

const perfStackDepth = 20

type eventdata struct {
	Ustack     [perfStackDepth]uint64
	Kstack     [perfStackDepth]uint64
	UstackSize int64
	KstackSize int64
	Pid        uint32
	Name       [16]byte
}

func convertLevels(levels []*querierv1.Level) []*flamegraph.Level {
	result := make([]*flamegraph.Level, len(levels))
	for i, level := range levels {
		result[i] = &flamegraph.Level{Values: level.Values}
	}
	return result
}

// appendPerfStack follows the BPF stack's innermost-first order. A sampled user
// stack without a PID can still contribute its PCs to the flame graph.
func appendPerfStack(resolver *symbol.Resolver, pcs []uint64, pid uint32, kernel bool, addFrame func(string)) error {
	if len(pcs) == 0 {
		return nil
	}
	var resolved []symbol.ResolvedFrame
	if kernel || pid != 0 {
		var err error
		resolved, err = resolver.Symbolize(pid, pcs)
		if err != nil {
			return err
		}
	}
	frames := make([]types.ProfileFrame, 0, 1)
	for i, pc := range pcs {
		if pc == 0 {
			break
		}
		var frame *symbol.ResolvedFrame
		if i < len(resolved) {
			frame = &resolved[i]
		}
		frames = frame.AppendProfileFrames(frames[:0], pc)
		for _, f := range frames {
			name := f.Name
			if f.File != "" && f.Line > 0 {
				name = fmt.Sprintf("%s %q:%d", name, f.File, f.Line)
			}
			if kernel {
				name += "_[k]"
			}
			addFrame(name)
		}
	}
	return nil
}

func buildFlameData(b bpf.BPF, resolver *symbol.Resolver) ([]flamegraph.FrameData, error) {
	items, err := b.DumpMapByName("counts")
	if err != nil || items == nil {
		return nil, err
	}

	// Sort references so each swap leaves both fixed-size PC arrays in place.
	keys := make([]eventdata, len(items))
	samples := make([]struct {
		key   *eventdata
		count uint64
	}, len(items))
	for i, item := range items {
		samples[i].key = &keys[i]
		if err := binary.Read(bytes.NewReader(item.Key), binary.LittleEndian, &keys[i]); err != nil {
			return nil, err
		}
		if err := binary.Read(bytes.NewReader(item.Value), binary.LittleEndian, &samples[i].count); err != nil {
			return nil, err
		}
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].count < samples[j].count })

	stacktraces := make([]*ingestv1.StacktraceSample, 0, len(samples))
	var functionNames []string
	functionIDs := make(map[string]int32)
	for _, sample := range samples {
		key := sample.key
		kernel := bpf.SampledStack(key.Kstack[:], key.KstackSize)
		user := bpf.SampledStack(key.Ustack[:], key.UstackSize)
		ids := make([]int32, 0, len(kernel)+len(user)+1)
		addFrame := func(name string) {
			id, ok := functionIDs[name]
			if !ok {
				id = int32(len(functionNames))
				functionIDs[name] = id
				functionNames = append(functionNames, name)
			}
			ids = append(ids, id)
		}

		if err := appendPerfStack(resolver, kernel, 0, true, addFrame); err != nil {
			return nil, fmt.Errorf("symbolize kernel stack: %w", err)
		}
		if err := appendPerfStack(resolver, user, key.Pid, false, addFrame); err != nil {
			return nil, fmt.Errorf("symbolize user stack for PID %d: %w", key.Pid, err)
		}
		addFrame(bytesutil.ToStr(key.Name[:]))
		stacktraces = append(stacktraces, &ingestv1.StacktraceSample{Value: int64(sample.count), FunctionIds: ids})
	}

	// Convert data formats
	m := phlaremodel.NewTreeMerger()
	sm := phlaremodel.NewStackTraceMerger()

	sm.MergeStackTraces(stacktraces, functionNames)
	if sm.Size() > 0 {
		if err := m.MergeTreeBytes(sm.TreeBytes(-1)); err != nil {
			return nil, err
		}
	} else {
		return nil, fmt.Errorf("phlaremodel: error parsing stack data")
	}

	flame := phlaremodel.NewFlameGraph(m.Tree(), -1)
	convertedLevels := convertLevels(flame.Levels)
	tree := flamegraph.LevelsToTree(convertedLevels, flame.Names)
	frame := flamegraph.TreeToNestedSetDataFrame(tree, "")
	level, value, self, label := frame.Fields[0], frame.Fields[1], frame.Fields[2], frame.Fields[3]
	size := level.Len()
	if value.Len() != size || self.Len() != size || label.Len() != size {
		return nil, fmt.Errorf("data length is not equal")
	}

	result := make([]flamegraph.FrameData, size)
	for i := range result {
		result[i] = flamegraph.FrameData{
			Level: level.At(i).(int64),
			Value: value.At(i).(int64),
			Self:  self.At(i).(int64),
			Label: label.At(i).(string),
		}
	}

	return result, nil
}

func writeFlameDataJSON(w io.Writer, data []flamegraph.FrameData) error {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("JSON encoding error: %w", err)
	}
	_, err = fmt.Fprintln(w, string(jsonData))
	return err
}
