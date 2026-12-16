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

// Only a confirmed profile publication makes the diagnostic event linkable.
package autotracing

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

type ioStatusData struct {
	types.IOPayload
	ProfileStatus  string `json:"profile_status,omitempty"`
	IOProfileError string `json:"io_profile_error,omitempty"`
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

func storeIOProfile(
	ctx context.Context,
	taskID string,
	snapshot *types.IOTracingSnapshot,
	publish func(context.Context, string, *types.ProfilingWindow) error,
) error {
	window := snapshot.IOProfile
	if window == nil || window.Profile == nil || window.ProfileType != profiling.ProfileTypeFilesystemIO ||
		window.ContainerID != "" || window.Profile.TimeNanos <= 0 || window.Profile.DurationNanos <= 0 ||
		window.Profile.DurationNanos > math.MaxInt64-window.Profile.TimeNanos {
		return errors.New("IO event requires one complete capture with a valid time range")
	}

	profile, err := ioprofile.ResolveContainers(ctx, window.Profile, ioprofile.ContainerOptions{
		ContainerFor: ioprofile.ContainerLookup(),
		HostnameFor:  ioprofile.HostnameLookup(process.Hostname),
	})
	if err != nil {
		return err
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
	if err := publish(ctx, taskID, &types.ProfilingWindow{
		ProfileType:    window.ProfileType,
		Profile:        profile,
		DroppedSamples: window.DroppedSamples,
	}); err != nil {
		return fmt.Errorf("publish IO profile: %w", err)
	}
	return nil
}
