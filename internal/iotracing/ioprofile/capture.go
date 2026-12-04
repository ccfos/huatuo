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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/pkg/types"
)

type profileReader struct {
	config   Config
	bpf      bpf.BPF
	resolver *stackResolver
}

// ReadProfile builds a profile from the BPF maps after probe detachment.
// The separate stack map drop count measures failed attribution, not lost IO.
func ReadProfile(
	ctx context.Context,
	object bpf.BPF,
	cfg Config,
	started time.Time,
	stackSymbols *StackSymbols,
) (*types.ProfilingWindow, uint64, error) {
	var resolver *stackResolver
	if stackSymbols == nil {
		resolver = newStackResolver(object)
	} else {
		stackSymbols.Close()
		resolver = stackSymbols.resolver
	}

	p := &profileReader{
		config:   cfg,
		bpf:      object,
		resolver: resolver,
	}
	builder := NewBuilder(started.UnixNano(), p.config.Duration.Nanoseconds())
	items, err := p.bpf.DumpMapByName("io_counts")
	if err != nil {
		return nil, 0, fmt.Errorf("read file IO capture: %w", err)
	}

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, 0, context.Cause(ctx)
		}

		var key abi.IotracingProfileKey
		if _, err := binary.Decode(item.Key, binary.NativeEndian, &key); err != nil {
			return nil, 0, err
		}

		value, err := sumIOPerCPU(item.Value)
		if err != nil {
			return nil, 0, err
		}

		if value.Count == 0 {
			continue
		}

		if err := p.appendIORecord(builder, &key, &value); err != nil {
			return nil, 0, err
		}
	}

	if err := p.appendOverflow(ctx, builder); err != nil {
		return nil, 0, err
	}

	dropped, stackMapDrops, err := p.readDropped()
	if err != nil {
		return nil, 0, err
	}

	profile, err := builder.Profile(ctx)
	if err != nil {
		return nil, 0, err
	}

	return &types.ProfilingWindow{
		ProfileType:    ProfileType,
		Profile:        profile,
		DroppedSamples: dropped,
	}, stackMapDrops, nil
}

func (p *profileReader) appendIORecord(
	builder *Builder,
	key *abi.IotracingProfileKey,
	value *abi.IotracingProfileValue,
) error {
	direction := DirectionRead
	if key.Group.Direction == uint32(abi.IotracingProfileWrite) {
		direction = DirectionWrite
	} else if key.Group.Direction != uint32(abi.IotracingProfileRead) {
		return fmt.Errorf("invalid file IO direction %d", key.Group.Direction)
	}

	result, err := ioResultName(key.Result)
	if err != nil {
		return err
	}

	labels := []types.ProfileLabel{
		types.ProfileStringLabel("direction", direction),
		types.ProfileStringLabel("result", result),
		types.ProfileStringLabel("io_stack_mode", string(p.config.Mode)),
		types.ProfileStringLabel("cgroup_css", fmt.Sprint(key.Group.CSS)),
		types.ProfileStringLabel("cgroup_id", fmt.Sprint(key.Group.CgroupID)),
		types.ProfileStringLabel("attribution", ScopeOther),
	}
	if key.Group.TGID != 0 {
		labels = append(labels,
			types.ProfilePIDLabel(key.Group.TGID),
			types.ProfileStringLabel("comm", commString(key.Comm)),
			types.ProfileStringLabel("process_start_ns", fmt.Sprint(key.Group.ProcessStartNS)))
	}
	if p.config.Mode == ModeTime {
		labels = append(labels, types.ProfileStringLabel("io_stack_interval_ns", fmt.Sprint(p.config.Interval.Nanoseconds())))
	} else {
		labels = append(labels, types.ProfileStringLabel("io_stack_every", fmt.Sprint(p.config.Every)))
	}

	frames, err := p.resolver.resolve(abi.IotracingProfileStackEvent{
		ProcessStartNS: key.Group.ProcessStartNS,
		TGID:           key.Group.TGID,
		UserStack:      key.UserStack,
	})
	if err != nil && !errors.Is(err, bpfmap.ErrStackNotFound) {
		return err
	}

	return builder.Add(frames, labels, Stats{
		Bytes:      int64(value.Bytes),
		Count:      int64(value.Count),
		DurationNS: int64(value.DurationSumNS),
	})
}

func sumIOPerCPU(raw []byte) (abi.IotracingProfileValue, error) {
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

func ioResultName(result uint32) (string, error) {
	switch result {
	case uint32(abi.IotracingProfileSuccess), uint32(abi.IotracingProfileZeroBytes):
		return "success", nil
	case uint32(abi.IotracingProfileError):
		return "error", nil
	default:
		return "", fmt.Errorf("invalid file IO result %d", result)
	}
}

func (p *profileReader) appendOverflow(ctx context.Context, builder *Builder) error {
	items, err := p.bpf.DumpMapByName("io_overflow")
	if err != nil {
		return fmt.Errorf("read file IO overflow counters: %w", err)
	}

	resultMax := uint32(abi.IotracingProfileResultMax)
	for i := range items {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		item := &items[i]
		if len(item.Key) != 4 {
			return errors.New("invalid file IO overflow key size")
		}
		bucket := binary.NativeEndian.Uint32(item.Key)
		if bucket >= uint32(abi.IotracingProfileDirectionMax)*resultMax {
			return fmt.Errorf("invalid file IO overflow bucket %d", bucket)
		}
		value, err := sumIOPerCPU(item.Value)
		if err != nil {
			return err
		}
		if value.Count == 0 {
			continue
		}
		key := abi.IotracingProfileKey{
			Group:     abi.IotracingProfileGroupKey{Direction: bucket / resultMax},
			UserStack: -1,
			Result:    bucket % resultMax,
		}
		if err := p.appendIORecord(builder, &key, &value); err != nil {
			return err
		}
	}

	return nil
}

func (p *profileReader) readDropped() (map[string]uint64, uint64, error) {
	items, err := p.bpf.DumpMapByName("io_dropped")
	if err != nil {
		return nil, 0, fmt.Errorf("read file IO drop counters: %w", err)
	}
	var counts [abi.IotracingProfileDropMax]uint64
	if len(items) != len(counts) {
		return nil, 0, fmt.Errorf("invalid file IO drop counter count: got %d, want %d", len(items), len(counts))
	}
	for index, item := range items {
		if len(item.Key) != 4 || len(item.Value) == 0 || len(item.Value)%8 != 0 {
			return nil, 0, errors.New("invalid file IO drop counter entry")
		}
		key := binary.NativeEndian.Uint32(item.Key)
		if key != uint32(index) {
			return nil, 0, fmt.Errorf("invalid file IO drop counter key %d, want %d", key, index)
		}
		for raw := item.Value; len(raw) > 0; raw = raw[8:] {
			value := binary.NativeEndian.Uint64(raw)
			if value > math.MaxUint64-counts[key] {
				return nil, 0, errors.New("file IO drop counter overflow")
			}
			counts[key] += value
		}
	}

	var dropped map[string]uint64
	if count := counts[abi.IotracingProfileDropCollection]; count != 0 {
		dropped = map[string]uint64{types.DropReasonCollection: count}
	}
	return dropped, counts[abi.IotracingProfileDropStackMap], nil
}

func commString(comm [bpf.TaskCommLen]byte) string {
	length := bytes.IndexByte(comm[:], 0)
	if length == -1 {
		length = len(comm)
	}

	return string(comm[:length])
}
