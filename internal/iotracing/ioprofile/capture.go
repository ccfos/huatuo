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
	"time"

	"github.com/cilium/ebpf"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/profiling/bpfmap"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

// Maps supplies the detached profile maps for reading and iteration.
type Maps interface {
	bpf.BPF
	VisitMap(ctx context.Context, name string, visit func(bpf.MapItem) error) error
}

// BPFMaps reads the kernel maps of an iotracing object.
type BPFMaps struct {
	bpf.BPF
}

// VisitMap reads and delivers one entry at a time.
func (m BPFMaps) VisitMap(ctx context.Context, name string, visit func(bpf.MapItem) error) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}

	table, err := ebpf.NewMapFromID(ebpf.MapID(m.MapIDByName(name)))
	if err != nil {
		return fmt.Errorf("open IO map %q: %w", name, err)
	}
	defer table.Close()

	var previous any
	for scanned := uint32(0); ; scanned++ {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		key := make([]byte, table.KeySize())
		if err := table.NextKey(previous, key); err != nil {
			if errors.Is(err, ebpf.ErrKeyNotExist) {
				return nil
			}
			return fmt.Errorf("read next IO map key: %w", err)
		}
		if scanned == table.MaxEntries() {
			return ebpf.ErrIterationAborted
		}
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		value, err := table.LookupBytes(key)
		if err != nil {
			return fmt.Errorf("read IO map value: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		if value != nil {
			if err := visit(bpf.MapItem{Key: key, Value: value}); err != nil {
				return err
			}
		}
		previous = key
	}
}

type profileReader struct {
	stackMode      types.ProfileLabel
	stackPeriod    types.ProfileLabel
	bpf            bpf.BPF
	stacks         stackTables
	frames         map[abi.IotracingProfileStackEvent][]types.ProfileFrame
	hostnameForPID func(uint32, uint64) string
}

// ReadProfile builds a profile from the BPF maps after probe detachment.
// A hostname lookup selects local output and omits raw cgroup identities.
// Collection warnings accompany the measurements that were retained.
func ReadProfile(
	ctx context.Context,
	object Maps,
	cfg Config,
	started time.Time,
	stackSymbols *StackSymbols,
	hostnameForPID func(uint32, uint64) string,
) (*types.ProfilingWindow, []string, error) {
	stackSymbols.Close()
	p := &profileReader{
		stackMode:      types.ProfileStringLabel("io_stack_mode", string(cfg.Mode)),
		bpf:            object,
		stacks:         newStackTables(object),
		hostnameForPID: hostnameForPID,
	}
	if cfg.Mode == ModeTime {
		p.stackPeriod = types.ProfileStringLabel("io_stack_interval_ns", fmt.Sprint(cfg.Interval.Nanoseconds()))
	} else {
		p.stackPeriod = types.ProfileStringLabel("io_stack_every", fmt.Sprint(cfg.Every))
	}
	if stackSymbols != nil {
		p.frames = stackSymbols.frames
	}
	builder := NewBuilder(started.UnixNano(), cfg.Duration.Nanoseconds())
	err := object.VisitMap(ctx, "io_counts", func(item bpf.MapItem) error {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}

		var key abi.IotracingProfileKey
		if _, err := binary.Decode(item.Key, binary.NativeEndian, &key); err != nil {
			return err
		}
		value, err := sumIOPerCPU(item.Value)
		if err != nil {
			return err
		}
		if value.Count == 0 {
			return nil
		}

		return p.appendIORecord(builder, &key, &value)
	})
	if err != nil {
		return nil, nil, fmt.Errorf("read file IO capture: %w", err)
	}

	overflow, err := p.appendOverflow(ctx, builder)
	if err != nil {
		return nil, nil, err
	}

	dropped, warnings, err := p.readDropped()
	if err != nil {
		return nil, nil, err
	}
	if overflow > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"IO profile aggregation overflow: %d operations counted in host totals without process, container, or stack attribution",
			overflow,
		))
	}

	profile, err := builder.Profile(ctx)
	if err != nil {
		return nil, nil, err
	}

	return &types.ProfilingWindow{
		ProfileType:    ProfileType,
		Profile:        profile,
		DroppedSamples: dropped,
	}, warnings, nil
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

	result, err := ioOutcomeName(key.Result)
	if err != nil {
		return err
	}

	labels := []types.ProfileLabel{
		types.ProfileStringLabel(types.ProfileLabelIODirection, direction),
		types.ProfileStringLabel(types.ProfileLabelIOResult, result),
		p.stackMode,
		p.stackPeriod,
		types.ProfileStringLabel(types.ProfileLabelIOAttribution, ScopeOther),
	}
	// The local output needs hostnames but never carries private cgroup identities.
	if p.hostnameForPID == nil {
		labels = append(labels,
			types.ProfileStringLabel("cgroup_css", fmt.Sprint(key.Group.CSS)),
			types.ProfileStringLabel("cgroup_id", fmt.Sprint(key.Group.CgroupID)),
		)
	}
	if key.Group.TGID != 0 {
		labels = append(labels,
			types.ProfilePIDLabel(key.Group.TGID),
			types.ProfileStringLabel(types.ProfileLabelComm, bytesutil.ToStr(key.Comm[:])),
			types.ProfileStringLabel("process_start_ns", fmt.Sprint(key.Group.ProcessStartNS)))
		if p.hostnameForPID != nil {
			if hostname := p.hostnameForPID(key.Group.TGID, key.Group.ProcessStartNS); hostname != "" {
				labels = append(labels, types.ProfileStringLabel(observation.FieldContainerHostname, hostname))
			}
		}
	}

	hint := abi.IotracingProfileStackEvent{
		ProcessStartNS: key.Group.ProcessStartNS,
		TGID:           key.Group.TGID,
		UserStack:      key.UserStack,
	}
	frames := p.frames[hint]
	if frames == nil && hint.UserStack >= 0 {
		trace, err := p.stacks.trace(hint.UserStack)
		if err != nil && !errors.Is(err, bpfmap.ErrStackNotFound) {
			return err
		}
		frames = stackFrames(trace[:stackDepth(trace[:])], nil)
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

func ioOutcomeName(result uint32) (string, error) {
	switch result {
	case uint32(abi.IotracingProfileSuccess), uint32(abi.IotracingProfileZeroBytes):
		return "success", nil
	case uint32(abi.IotracingProfileError):
		return "error", nil
	default:
		return "", fmt.Errorf("invalid file IO result %d", result)
	}
}

func (p *profileReader) appendOverflow(ctx context.Context, builder *Builder) (uint64, error) {
	items, err := p.bpf.DumpMapByName("io_overflow")
	if err != nil {
		return 0, fmt.Errorf("read file IO overflow counters: %w", err)
	}

	var count uint64
	resultMax := uint32(abi.IotracingProfileResultMax)
	for i := range items {
		if err := ctx.Err(); err != nil {
			return 0, context.Cause(ctx)
		}
		item := &items[i]
		if len(item.Key) != 4 {
			return 0, errors.New("invalid file IO overflow key size")
		}
		bucket := binary.NativeEndian.Uint32(item.Key)
		if bucket >= uint32(abi.IotracingProfileDirectionMax)*resultMax {
			return 0, fmt.Errorf("invalid file IO overflow bucket %d", bucket)
		}
		value, err := sumIOPerCPU(item.Value)
		if err != nil {
			return 0, err
		}
		if value.Count == 0 {
			continue
		}
		count += value.Count
		key := abi.IotracingProfileKey{
			Group:     abi.IotracingProfileGroupKey{Direction: bucket / resultMax},
			UserStack: -1,
			Result:    bucket % resultMax,
		}
		if err := p.appendIORecord(builder, &key, &value); err != nil {
			return 0, err
		}
	}

	return count, nil
}

func (p *profileReader) readDropped() (map[string]uint64, []string, error) {
	items, err := p.bpf.DumpMapByName("io_dropped")
	if err != nil {
		return nil, nil, fmt.Errorf("read file IO drop counters: %w", err)
	}
	var counts [abi.IotracingProfileDropMax]uint64
	if len(items) != len(counts) {
		return nil, nil, fmt.Errorf("invalid file IO drop counter count: got %d, want %d", len(items), len(counts))
	}
	for index, item := range items {
		if len(item.Key) != 4 || len(item.Value) == 0 || len(item.Value)%8 != 0 {
			return nil, nil, errors.New("invalid file IO drop counter entry")
		}
		key := binary.NativeEndian.Uint32(item.Key)
		if key != uint32(index) {
			return nil, nil, fmt.Errorf("invalid file IO drop counter key %d, want %d", key, index)
		}
		for raw := item.Value; len(raw) > 0; raw = raw[8:] {
			value := binary.NativeEndian.Uint64(raw)
			if value > math.MaxUint64-counts[key] {
				return nil, nil, errors.New("file IO drop counter overflow")
			}
			counts[key] += value
		}
	}

	warnings := []string{}
	if count := counts[abi.IotracingProfileDropStackMap]; count != 0 {
		warnings = append(warnings, fmt.Sprintf(
			"IO profile stack map rejected %d samples due to hash collisions or unavailable entries, "+
				"leaving affected IO under unknown user stacks",
			count,
		))
	}

	collectionDrops := counts[abi.IotracingProfileDropCollection]
	if collectionDrops != 0 {
		warnings = append(warnings, fmt.Sprintf(
			"IO profile could not account for %d operations during collection", collectionDrops,
		))
	}
	if count := counts[abi.IotracingProfileDropMissedReturn]; count != 0 {
		if count > math.MaxUint64-collectionDrops {
			return nil, nil, errors.New("file IO collection drop count overflow")
		}
		collectionDrops += count
		warnings = append(warnings, fmt.Sprintf(
			"IO profile missed file IO returns before the next operation on the same thread (count=%d)",
			count,
		))
	}

	var dropped map[string]uint64
	if collectionDrops != 0 {
		dropped = map[string]uint64{types.DropReasonCollection: collectionDrops}
	}
	return dropped, warnings, nil
}
