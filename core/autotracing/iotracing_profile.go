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

// The existing disk trigger owns one iotracing task. Its optional raw profile
// is enriched after receipt and stored as frame data for on-demand rendering.
package autotracing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/types"
)

// Use the capture budget for the formatted payload, leaving room for event
// metadata under the default 100 MiB local file limit.
const maxIOProfileBytes = 64 << 20

type ioStatusData struct {
	types.IOPayload
	IOProfile      *ioProfile `json:"io_profile,omitempty"`
	IOProfileError string     `json:"io_profile_error,omitempty"`
}

type ioProfileSummary struct {
	Scope            string               `json:"scope"`
	ContainerID      string               `json:"container_id,omitempty"`
	Labels           []types.ProfileLabel `json:"labels,omitempty"`
	Direction        string               `json:"direction"`
	Stats            ioprofile.Stats      `json:"stats"`
	FailedOperations int64                `json:"failed_operations,omitempty"`
	Frames           []ioProfileFrame     `json:"frames,omitempty"`
}

// Frames are stored in preorder. Each frame's totals include its descendants.
type ioProfileFrame struct {
	ioprofile.Stats
	FrameID  uint32 `json:"frame_id"`
	Level    int    `json:"level"`
	IsKernel bool   `json:"is_kernel,omitempty"`
}

type ioProfileFrameTable struct {
	entries []types.ProfileFrame
	ids     map[types.ProfileFrame]uint32
}

type ioProfile struct {
	StartedTimestamp timeutil.Timestamp   `json:"started_timestamp"`
	DurationNS       int64                `json:"duration_ns"`
	Groups           []ioProfileSummary   `json:"groups"`
	DroppedSamples   map[string]uint64    `json:"dropped_samples,omitempty"`
	FrameTable       []types.ProfileFrame `json:"frame_table,omitempty"`
}

// trimIOProfile preserves the original diagnosis and sheds optional data if
// the formatted payload exceeds the iotracing event budget.
func (data *ioStatusData) trimIOProfile(maxBytes int) string {
	if data.IOProfile == nil && data.IOProfileError == "" {
		return ""
	}

	fits := func() bool {
		// Account for indentation under tracer_data in a local record.
		encoded, err := json.MarshalIndent(data, "\t", "\t")
		return err == nil && len(encoded) <= maxBytes
	}
	if fits() {
		return data.IOProfileError
	}

	if data.IOProfile != nil {
		const budgetError = "IO profile exceeds the event size budget"
		if data.IOProfileError == "" {
			data.IOProfileError = budgetError
		} else {
			data.IOProfileError += "; " + budgetError
		}
		if len(data.IOProfile.FrameTable) > 0 {
			data.IOProfile.FrameTable = nil
			for i := range data.IOProfile.Groups {
				data.IOProfile.Groups[i].Frames = nil
			}
			if fits() {
				return data.IOProfileError
			}
		}
		data.IOProfile = nil
		if fits() {
			return data.IOProfileError
		}
	}

	reason := data.IOProfileError
	data.IOProfileError = ""
	return reason
}

func decodeIOProfileWindow(
	ctx context.Context,
	window *types.ProfilingWindow,
	hostnames map[string]string,
) (*ioProfile, error) {
	if window == nil || window.Profile == nil || window.ProfileType != ioprofile.ProfileType ||
		window.ContainerID != "" {
		return nil, errors.New("IO event requires one complete capture")
	}
	if proto.Size(window.Profile) > maxIOProfileBytes {
		return nil, errors.New("IO capture exceeds its output budget")
	}
	if err := ioprofile.ResolveContainers(ctx, window.Profile); err != nil {
		return nil, err
	}
	data, err := ioprofile.Decode(window.Profile, window.DroppedSamples, hostnames)
	if err != nil {
		return nil, err
	}
	report := &ioProfile{
		StartedTimestamp: timeutil.Timestamp{Time: time.Unix(0, window.Profile.TimeNanos).UTC()},
		DurationNS:       window.Profile.DurationNanos,
		DroppedSamples:   data.DroppedSamples,
		Groups:           make([]ioProfileSummary, 0, len(data.Groups)),
	}
	table := ioProfileFrameTable{ids: make(map[types.ProfileFrame]uint32)}
	for i := range data.Groups {
		group := &data.Groups[i]
		summary := ioProfileSummary{
			Scope:            group.Scope,
			ContainerID:      group.ContainerID,
			Labels:           group.Root.Labels,
			Direction:        group.Direction,
			Stats:            group.Root.Stats,
			FailedOperations: group.FailedOperations,
		}
		if err := table.appendFrames(ctx, &summary.Frames, group.Root, 0); err != nil {
			return nil, err
		}
		report.Groups = append(report.Groups, summary)
	}
	report.FrameTable = table.entries
	return report, nil
}

func (table *ioProfileFrameTable) appendFrames(
	ctx context.Context,
	frames *[]ioProfileFrame,
	parent *ioprofile.Node,
	level int,
) error {
	for _, child := range parent.Children {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, exists := table.ids[child.Frame]
		if !exists {
			id = uint32(len(table.entries))
			table.entries = append(table.entries, child.Frame)
			table.ids[child.Frame] = id
		}
		*frames = append(*frames, ioProfileFrame{
			Stats:    child.Stats,
			FrameID:  id,
			Level:    level,
			IsKernel: child.IsKernel,
		})
		if err := table.appendFrames(ctx, frames, child, level+1); err != nil {
			return err
		}
	}
	return nil
}
