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

package perfetto

import (
	"context"
	"errors"
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	pb "github.com/ccfos/huatuo/internal/profiling/perfetto/internal/tracepb"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/types"
)

// ErrTooManyHits indicates a capture beyond the caller's decoding budget.
var ErrTooManyHits = errors.New("OnCPU capture exceeds the hit limit")

// DecodeOnCPU resolves references in packet order for a complete Huatuo capture.
// Stop at the first excess hit or request cancellation.
// A failed decode never returns a partially populated recording.
func DecodeOnCPU(ctx context.Context, data []byte, maxHits int) (*oncpu.Recording, error) {
	var r oncpu.Recording
	var batch *decodingDictionary
	var clocks []*pb.ClockSnapshot
	defaults := pb.OnCPUDefaults()
	for len(data) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Decode one packet at a time so the decoded protobuf tree does not
		// have to coexist with the query representation for the entire capture.
		field, typ, n := protowire.ConsumeTag(data)
		if n < 0 || field != 1 || typ != protowire.BytesType {
			return nil, fmt.Errorf("invalid Perfetto Trace.packet tag")
		}
		raw, size := protowire.ConsumeBytes(data[n:])
		if size < 0 {
			return nil, fmt.Errorf("read Perfetto packet: %w", protowire.ParseError(size))
		}
		data = data[n+size:]
		var packet pb.TracePacket
		if err := proto.Unmarshal(raw, &packet); err != nil {
			return nil, fmt.Errorf("decode Perfetto packet: %w", err)
		}
		if attrs := packet.GetTraceAttributes(); attrs != nil {
			if len(data) != 0 {
				return nil, fmt.Errorf("unexpected data after OnCPU footer")
			}
			if err := readFooter(&r, clocks, attrs); err != nil {
				return nil, err
			}
			if err := validateHits(&r); err != nil {
				return nil, err
			}
			return &r, nil
		}
		if clock := packet.GetClockSnapshot(); clock != nil {
			clocks = append(clocks, clock)
			continue
		}
		if len(clocks) != 0 || packet.TrustedPacketSequenceId != 1 {
			return nil, fmt.Errorf("unexpected OnCPU packet sequence")
		}
		if packet.SequenceFlags == pb.ResetState {
			if packet.Data != nil || packet.InternedData == nil || !proto.Equal(packet.TracePacketDefaults, defaults) {
				return nil, fmt.Errorf("invalid OnCPU dictionary or sampling defaults")
			}
			var err error
			batch, err = newDecodingDictionary(packet.InternedData)
			if err != nil {
				return nil, err
			}
			continue
		}
		if batch == nil || packet.SequenceFlags != pb.NeedsState || packet.InternedData != nil ||
			packet.TracePacketDefaults != nil || packet.Timestamp == nil || packet.TimestampClockId != pb.TraceFile {
			return nil, fmt.Errorf("missing OnCPU batch state or invalid packet clock")
		}
		if tree := packet.GetProcessTree(); tree != nil {
			for _, thread := range tree.Threads {
				if thread.Name == nil || thread.Tid < 0 || thread.Tgid < 0 {
					return nil, fmt.Errorf("invalid OnCPU thread metadata")
				}
				batch.names[threadID{uint32(thread.Tgid), uint32(thread.Tid)}] = *thread.Name
			}
			continue
		}
		if len(r.Hits) >= maxHits {
			return nil, ErrTooManyHits
		}
		hit, err := batch.hit(packet.GetStackSample(), *packet.Timestamp)
		if err != nil {
			return nil, fmt.Errorf("decode OnCPU hit %d: %w", len(r.Hits), err)
		}
		r.Hits = append(r.Hits, hit)
	}
	return nil, fmt.Errorf("missing OnCPU recording footer")
}

func validateHits(r *oncpu.Recording) error {
	period, err := oncpu.PeriodNS(r.FrequencyHz)
	if err != nil {
		return err
	}
	for i := range r.Hits {
		h := &r.Hits[i]
		if h.KernelObservedNS < r.StartNS || h.KernelObservedNS > r.EndNS {
			return fmt.Errorf("OnCPU hit %d outside capture range", i)
		}
		weight, err := window.ScaleValue(h.Count, period)
		if err != nil || weight != h.WeightNS {
			return fmt.Errorf("inconsistent OnCPU weight at hit %d", i)
		}
	}
	return nil
}

type (
	threadID struct{ pid, tid uint32 }
	stack    struct{ user, kernel []types.ProfileFrame }
)

type decodingDictionary struct {
	names   map[threadID]string
	threads []threadID
	cpus    []uint32
	stacks  []stack
}

func newDecodingDictionary(data *pb.InternedData) (*decodingDictionary, error) {
	d := &decodingDictionary{names: make(map[threadID]string)}
	for i, task := range data.StackSampleTaskContexts {
		if task.Iid != uint64(i+1) {
			return nil, fmt.Errorf("invalid task context ID %d", task.Iid)
		}
		d.threads = append(d.threads, threadID{task.Pid, task.Tid})
	}
	for i, cpu := range data.StackSampleExecutionContexts {
		if cpu.Iid != uint64(i+1) || cpu.Cpu == nil {
			return nil, fmt.Errorf("invalid CPU context ID %d", cpu.Iid)
		}
		d.cpus = append(d.cpus, *cpu.Cpu)
	}
	frames := make([]types.ProfileFrame, len(data.Frames))
	for i, f := range data.Frames {
		if f.Iid != uint64(i+1) || f.FunctionNameId == 0 || f.FunctionNameId > uint64(len(data.FunctionNames)) ||
			f.SourcePathIid > uint64(len(data.SourcePaths)) {
			return nil, fmt.Errorf("invalid OnCPU frame %d", i)
		}
		name := data.FunctionNames[f.FunctionNameId-1]
		if name.Iid != f.FunctionNameId {
			return nil, fmt.Errorf("missing function name %d", f.FunctionNameId)
		}
		if f.Kind != pb.NativeFrame && f.Kind != pb.KernelFrame &&
			(f.Kind != 0 || string(name.Str) != pb.MissingStack || f.SourcePathIid != 0 || f.LineNumber != 0) {
			return nil, fmt.Errorf("invalid OnCPU frame kind %d", f.Kind)
		}
		frames[i] = types.ProfileFrame{Name: string(name.Str), Line: int64(f.LineNumber)}
		if f.SourcePathIid != 0 {
			path := data.SourcePaths[f.SourcePathIid-1]
			if path.Iid != f.SourcePathIid {
				return nil, fmt.Errorf("missing source path %d", f.SourcePathIid)
			}
			frames[i].File = string(path.Str)
		}
	}
	for i, path := range data.Callstacks {
		if path.Iid != uint64(i+1) || len(path.FrameIds) == 0 {
			return nil, fmt.Errorf("invalid OnCPU stack %d", i)
		}
		all := make([]types.ProfileFrame, len(path.FrameIds))
		split := len(all)
		for j, id := range path.FrameIds {
			if id == 0 || id > uint64(len(frames)) {
				return nil, fmt.Errorf("stack %d references missing frame %d", path.Iid, id)
			}
			if data.Frames[id-1].Kind == 0 {
				if len(all) != 1 {
					return nil, fmt.Errorf("stack marker mixed with real frames")
				}
				all, split = nil, 0
				break
			}
			if data.Frames[id-1].Kind == pb.KernelFrame {
				split = min(split, j)
			} else if j >= split {
				return nil, fmt.Errorf("user frame above kernel frame in stack %d", path.Iid)
			}
			all[j] = frames[id-1]
		}
		d.stacks = append(d.stacks, stack{user: all[:split:split], kernel: all[split:]})
	}
	return d, nil
}

func (d *decodingDictionary) hit(s *pb.StackSample, ns uint64) (oncpu.RecordedHit, error) {
	if s == nil || s.TaskContextIid == 0 || s.TaskContextIid > uint64(len(d.threads)) ||
		s.ExecutionContextIid == 0 || s.ExecutionContextIid > uint64(len(d.cpus)) ||
		s.CallstackIid == 0 || s.CallstackIid > uint64(len(d.stacks)) {
		return oncpu.RecordedHit{}, fmt.Errorf("missing thread, CPU or stack reference")
	}
	if len(s.FollowerWeights) != 1 || s.FollowerWeights[0] == 0 || s.FollowerWeights[0] > math.MaxInt64 || s.PrimaryWeight > math.MaxInt64 {
		return oncpu.RecordedHit{}, fmt.Errorf("invalid count or weight")
	}
	task := d.threads[s.TaskContextIid-1]
	name, ok := d.names[task]
	if !ok {
		return oncpu.RecordedHit{}, fmt.Errorf("missing thread name for PID %d TID %d", task.pid, task.tid)
	}
	path := &d.stacks[s.CallstackIid-1]
	return oncpu.RecordedHit{
		Hit: oncpu.Hit{
			KernelObservedNS: ns, CPU: d.cpus[s.ExecutionContextIid-1], PID: task.pid, TID: task.tid, Comm: name,
			UserFrames: path.user, KernelFrames: path.kernel, Count: int64(s.FollowerWeights[0]),
		},
		WeightNS: int64(s.PrimaryWeight),
	}, nil
}
