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

package autotracing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/remotestore"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

type dloadProfileStatus string

const (
	dloadProfileDisabled dloadProfileStatus = "disabled"
	dloadProfileReady    dloadProfileStatus = "ready"
	dloadProfileEmpty    dloadProfileStatus = "empty"
	dloadProfileFailed   dloadProfileStatus = "failed"
)

func publishDloadSnapshot(
	ctx context.Context, socketPath, taskID string,
	container *observation.Metadata, started time.Time, cgroupTasks, hostTasks []dloadTaskStack,
) (bool, error) {
	containerName := container.ContainerHostname
	if containerName == "" {
		containerName = container.ContainerName
	}

	profile, err := buildDloadProfile(ctx, container.ContainerID, containerName, started, cgroupTasks, hostTasks)
	if err != nil || len(profile.Aggregated.Samples) == 0 {
		return false, err
	}

	// Storage errors can include credentials, so events use fixed diagnostics.
	const storageHint = "check bamai Toolstream and Elasticsearch profiling storage"
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// Finish the collected snapshot before stopping the sampler. The remote
	// formatter bounds each send, including the publication ACK.
	sendCtx := context.WithoutCancel(ctx)
	formatter, err := remotestore.NewFormatter(profilefmt.Config{
		Format:       output.Stream,
		Destination:  socketPath,
		TracerTaskID: taskID,
		ToolName:     types.TracerNameDLoad,
	})
	if err != nil {
		return false, fmt.Errorf("dload profile connect: %s", storageHint)
	}
	defer func() {
		if err := formatter.Close(); err != nil {
			// A close error cannot revoke a successful publication acknowledgement.
			log.WithField("tracer_task_id", taskID).Warn("close dload profile output")
		}
	}()

	profile.TracerID = observation.NewID()
	if err := formatter.Add(sendCtx, profile); err != nil {
		return false, fmt.Errorf("dload profile send: %s", storageHint)
	}
	if err := formatter.Complete(sendCtx); err != nil {
		return false, fmt.Errorf("dload profile commit: %s", storageHint)
	}
	return true, nil
}

func buildDloadProfile(ctx context.Context, containerID, containerName string, started time.Time,
	target, host []dloadTaskStack,
) (*types.AggregationWindow, error) {
	if containerName == "" {
		containerName = containerID
	}
	if containerName == "" {
		containerName = "container"
	}
	// A container named host must remain separate from the host-wide stacks.
	if containerName == "host" {
		containerName = "host (container)"
	}
	accumulator := aggregation.New()
	for _, group := range []struct {
		name  string
		scope observation.Scope
		tasks []dloadTaskStack
	}{
		{
			name:  containerName,
			scope: observation.ScopeTypeContainer,
			tasks: target,
		},
		{
			name:  "host",
			scope: observation.ScopeTypeHost,
			tasks: host,
		},
	} {
		prefix := []types.ProfileFrame{{Name: group.name}}
		scopeLabel := types.ProfileStringLabel(types.ProfileLabelStackScope, string(group.scope))
		labels := make([]types.ProfileLabel, 0, 3)
		for i := range group.tasks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			task := &group.tasks[i]
			frames, err := dloadKernelFrames(task.raw)
			if err != nil {
				return nil, err
			}
			if len(frames) == 0 {
				continue
			}
			// Add borrows labels in canonical key order.
			labels = labels[:0]
			if task.comm != "" {
				labels = append(labels, types.ProfileStringLabel(types.ProfileLabelComm, task.comm))
			}
			if task.tgid > 0 {
				labels = append(labels, types.ProfilePIDLabel(uint32(task.tgid)))
			}
			labels = append(labels, scopeLabel)

			sample := aggregation.Sample{
				UserFrames:   prefix,
				KernelFrames: frames,
				Labels:       labels,
				Value:        []int64{1},
			}
			if _, err := pipeline.SampleTextSize(&sample); err != nil {
				return nil, fmt.Errorf("prepare dload profile sample: %w", err)
			}
			if err := accumulator.Add(&sample); err != nil {
				return nil, fmt.Errorf("aggregate dload profile sample: %w", err)
			}
		}
	}
	w := &types.AggregationWindow{
		TracerStartedUnixNano: started.UnixNano(),
		ContainerID:           containerID,
		ProfileName:           profiling.ProfileNameDload,
		SampleTypes:           []types.SampleType{profiling.DloadTasks},
		Aggregated:            accumulator.Drain(),
	}
	// Dload captures an event snapshot, so the sampling duration remains zero.
	w.Aggregated.TimeNanos = started.UnixNano()
	if err := profilewindow.Validate(w); err != nil {
		return nil, fmt.Errorf("validate dload profile: %w", err)
	}
	return w, nil
}

func dloadKernelFrames(raw string) ([]types.ProfileFrame, error) {
	if len(raw) > types.MaxProfileBatchTextBytes {
		return nil, errors.New("dload stack exceeds profiling sample text limit")
	}
	var frames []types.ProfileFrame
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		if len(frames) == types.MaxProfileSampleFrames {
			return nil, errors.New("dload stack exceeds profiling frame limit")
		}
		// Preserve addresses, offsets, modules and whitespace as frame identity.
		frames = append(frames, types.ProfileFrame{Name: line})
	}
	slices.Reverse(frames)
	return frames, nil
}
