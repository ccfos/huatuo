// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Frozen profile maps retain bytes, operations and duration together. Stacks
// that were resolved during capture can be read after their processes exit.
package ioprofile

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	DirectionRead  = "read"
	DirectionWrite = "write"
)

type profileReader struct {
	batch          pipeline.BatchBuilder
	bpf            bpf.BPF
	stackMapID     uint32
	withContainers bool
	frames         map[abi.IotracingProfileStackEvent][]types.ProfileFrame
}

// EnqueueSamples reads each key once after detachment and hands off bounded batches.
func EnqueueSamples(
	ctx context.Context,
	object bpf.BPF,
	withContainers bool,
	stackResolver *StackResolver,
	enqueue func(*pipeline.SampleBatch) error,
) error {
	stackResolver.drain(ctx)
	p := &profileReader{
		bpf:            object,
		stackMapID:     object.MapIDByName("stack_map_a"),
		withContainers: withContainers,
	}
	if stackResolver != nil {
		p.frames = stackResolver.frames
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	items, err := object.DumpMapByName("io_counts")
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return fmt.Errorf("read file IO capture: %w", err)
	}

	for i := range items {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		item := &items[i]
		var key abi.IotracingProfileKey
		if _, err := binary.Decode(item.Key, binary.NativeEndian, &key); err != nil {
			return fmt.Errorf("decode file IO key: %w", err)
		}
		value, err := sumPerCPUCounters(item.Value)
		if err != nil {
			return err
		}
		if value.Count == 0 {
			continue
		}
		if err := p.appendSample(&key, &value, enqueue); err != nil {
			return err
		}
	}

	return p.batch.Flush(enqueue)
}

func (p *profileReader) appendSample(
	key *abi.IotracingProfileKey,
	value *abi.IotracingProfileValue,
	enqueue func(*pipeline.SampleBatch) error,
) error {
	direction := DirectionRead
	if key.Group.Direction == uint32(abi.IotracingProfileWrite) {
		direction = DirectionWrite
	} else if key.Group.Direction != uint32(abi.IotracingProfileRead) {
		return fmt.Errorf("invalid file IO direction %d", key.Group.Direction)
	}

	event := abi.IotracingProfileStackEvent{
		ProcessStartNS: key.Group.ProcessStartNS,
		TGID:           key.Group.TGID,
		UserStack:      key.UserStack,
	}
	frames := p.frames[event]
	if frames == nil && event.UserStack >= 0 {
		trace, err := bpfmap.ReadStackTrace(p.bpf, p.stackMapID, uint32(event.UserStack))
		if err != nil && !errors.Is(err, bpfmap.ErrStackNotFound) {
			return err
		}
		frames = bpfmap.StackFrames(trace[:], nil)
	}

	if len(frames) == 0 {
		frames = []types.ProfileFrame{{Name: types.IOProfileUnknownUserStack}}
	}

	labels := types.ProfileProcessLabels(
		event.TGID,
		bytesutil.ToStr(key.Comm[:]),
		types.ProfileStringLabel(types.ProfileLabelIODirection, direction),
	)

	var group types.ProfileCgroup
	if p.withContainers {
		group = types.ProfileCgroup{
			Subsystem: subsystem.SubsystemCPU,
			CSSAddr:   key.Group.CSS,
			CgroupID:  key.Group.CgroupID,
		}
	}
	labels, err := types.NormalizeLabels(labels)
	if err != nil {
		return err
	}
	sample := aggregation.Sample{
		UserFrames: frames,
		Labels:     labels,
		Cgroup:     group,
		Value:      []int64{int64(value.Count), int64(value.DurationSumNS), int64(value.Bytes)},
	}
	return p.batch.Append(&sample, enqueue)
}

func sumPerCPUCounters(raw []byte) (abi.IotracingProfileValue, error) {
	var total abi.IotracingProfileValue
	size := binary.Size(total)
	stride := (size + 7) &^ 7
	if len(raw)%stride != 0 {
		return total, fmt.Errorf("invalid file IO per-CPU value size %d", len(raw))
	}

	for offset := 0; offset < len(raw); offset += stride {
		var value abi.IotracingProfileValue
		if _, err := binary.Decode(raw[offset:offset+size], binary.NativeEndian, &value); err != nil {
			return total, err
		}

		if value.Bytes > math.MaxInt64-total.Bytes || value.Count > math.MaxInt64-total.Count ||
			value.DurationSumNS > math.MaxInt64-total.DurationSumNS {
			return total, errors.New("file IO counters exceed int64 capacity")
		}

		total.Bytes += value.Bytes
		total.Count += value.Count
		total.DurationSumNS += value.DurationSumNS
	}

	return total, nil
}

// ReadDroppedSamples separates missing measurements from stacks without a name.
func ReadDroppedSamples(object bpf.BPF) (map[string]uint64, []string, error) {
	var counts [abi.IotracingProfileDropMax]uint64
	if err := bpfmap.ReadPerCPUCounters(object, "io_dropped", counts[:]); err != nil {
		return nil, nil, err
	}

	var collectionDrops uint64
	for index, count := range counts {
		// Stack and sampling map failures still leave the operation in the totals.
		if index == int(abi.IotracingProfileDropStackMap) {
			continue
		}
		if count > math.MaxUint64-collectionDrops {
			return nil, nil, errors.New("file IO collection drop count overflow")
		}
		collectionDrops += count
	}

	warnings := []string{}
	warn := func(count uint64, format string) {
		if count != 0 {
			warnings = append(warnings, fmt.Sprintf(format, count))
		}
	}
	warn(counts[abi.IotracingProfileDropStackMap],
		"IO profile stack or sampling map rejected %d samples due to hash collisions or unavailable entries, "+
			"leaving affected IO under unknown user stacks")
	warn(counts[abi.IotracingProfileDropCollection], "IO profile could not account for %d operations during collection")
	warn(counts[abi.IotracingProfileDropMissedReturn],
		"IO profile missed file IO returns before the next operation on the same thread (count=%d)")
	warn(counts[abi.IotracingProfileDropAggregation], "IO profile aggregation overflow: %d successful operations omitted")

	var dropped map[string]uint64
	if collectionDrops != 0 {
		dropped = map[string]uint64{types.DropReasonCollection: collectionDrops}
	}
	return dropped, warnings, nil
}
