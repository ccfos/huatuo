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

// The capture is published through the shared profiling writer before the
// diagnostic event records a view of it.
package autotracing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

type ioStatusData struct {
	types.IOPayload
	IOProfile      *ioProfileWindow `json:"io_profile,omitempty"`
	ProfileStatus  string           `json:"profile_status,omitempty"`
	IOProfileError string           `json:"io_profile_error,omitempty"`
}

type ioProfileWindow struct {
	StartedTimestamp timeutil.Timestamp `json:"started_timestamp"`
	DurationNS       int64              `json:"duration_ns"`
}

func publishIOProfile(ctx context.Context, taskID string, window *types.ProfilingWindow) error {
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    toolstream.DefaultSockPath,
		ServiceName: profiling.StoreServiceName,
		ToolName:    iotracingToolName,
		Version:     "1",
		TaskID:      taskID,
	})
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Send(ctx, window, toolstream.SendOptions{End: true, Commit: true})
}

func prepareIOProfile(ctx context.Context, snapshot *types.IOTracingSnapshot) (*types.ProfilingWindow, error) {
	window := snapshot.IOProfile
	if window == nil || window.Profile == nil || window.ProfileType != profiling.ProfileTypeFilesystemIO ||
		window.ContainerID != "" || window.Profile.TimeNanos <= 0 || window.Profile.DurationNanos <= 0 ||
		window.Profile.DurationNanos > math.MaxInt64-window.Profile.TimeNanos {
		return nil, errors.New("IO event requires one complete capture with a valid time range")
	}

	hostnames := make(map[string]string, len(snapshot.Processes)+len(snapshot.StallStacks))
	for i := range snapshot.StallStacks {
		entry := &snapshot.StallStacks[i]
		hostnames[types.ProfilePIDLabel(entry.PID).StringValue] = entry.ContainerHostname
	}
	for i := range snapshot.Processes {
		entry := &snapshot.Processes[i]
		hostnames[types.ProfilePIDLabel(entry.PID).StringValue] = entry.ContainerHostname
	}
	profile, err := ioprofile.ResolveContainers(ctx, window.Profile, ioprofile.DecodeOptions{
		ContainerFor: ioprofile.ContainerLookup(),
		Hostnames:    hostnames,
	})
	if err != nil {
		return nil, err
	}
	if snapshot.IOProfileError != "" {
		profile.Comment = append(profile.Comment, int64(len(profile.StringTable)))
		profile.StringTable = append(profile.StringTable, snapshot.IOProfileError)
	}
	for _, count := range window.DroppedSamples {
		if count > 0 {
			profile.Comment = append(profile.Comment, int64(len(profile.StringTable)))
			profile.StringTable = append(profile.StringTable, "Some data was lost. Totals and averages describe retained operations.")
			break
		}
	}
	return &types.ProfilingWindow{
		ProfileType:    window.ProfileType,
		Profile:        profile,
		DroppedSamples: window.DroppedSamples,
	}, nil
}

func storeIOProfile(ctx context.Context, taskID string, snapshot *types.IOTracingSnapshot,
	publish func(context.Context, string, *types.ProfilingWindow) error,
) (*ioProfileWindow, error) {
	window, err := prepareIOProfile(ctx, snapshot)
	if err != nil {
		return nil, err
	}
	if err := publish(ctx, taskID, window); err != nil {
		return nil, fmt.Errorf("publish IO profile: %w", err)
	}
	return &ioProfileWindow{
		StartedTimestamp: timeutil.Timestamp{Time: time.Unix(0, window.Profile.TimeNanos)},
		DurationNS:       window.Profile.DurationNanos,
	}, nil
}
