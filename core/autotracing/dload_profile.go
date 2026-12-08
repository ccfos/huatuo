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
	output "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	dloadProfileDisabled = "disabled"
	dloadProfileReady    = "ready"
	dloadProfileEmpty    = "empty"
	dloadProfileFailed   = "failed"
)

func (d *dloadTracing) publishSnapshot(ctx context.Context, data *DloadTracingData, taskID string,
	container *observation.Metadata, started time.Time, cgroupTasks, hostTasks []dloadTaskStack,
) {
	data.ProfileStatus = dloadProfileEmpty
	containerName := container.ContainerHostname
	if containerName == "" {
		containerName = container.ContainerName
	}

	profile, err := buildDloadProfile(ctx, container.ContainerID, containerName, started, cgroupTasks, hostTasks)
	if err == nil && len(profile.Aggregated.Samples) > 0 {
		err = d.publish(ctx, taskID, profile)
		if err == nil {
			data.ProfileStatus = dloadProfileReady
			data.ProfileID = taskID
			data.ProfileFromMS = started.Add(-time.Second).UnixMilli()
			data.ProfileToMS = time.Now().Add(time.Second).UnixMilli()
		}
	}

	if err != nil {
		data.ProfileStatus = dloadProfileFailed
		data.ProfileError = err.Error()
		entry := log.WithField("task_id", taskID).WithField("profile_error", data.ProfileError)
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			entry.Info("dload profile publication canceled")
		} else {
			entry.Warn("dload profile publication failed")
		}
	}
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
		scope string
		tasks []dloadTaskStack
	}{
		{
			name:  containerName,
			scope: "container",
			tasks: target,
		},
		{
			name:  "host",
			scope: "host",
			tasks: host,
		},
	} {
		prefix := []types.ProfileFrame{{Name: group.name}}
		labels := []types.ProfileLabel{types.ProfileStringLabel(types.ProfileLabelDloadScope, group.scope)}
		for i := range group.tasks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			frames, err := dloadKernelFrames(group.tasks[i].raw)
			if err != nil {
				return nil, err
			}
			if len(frames) == 0 {
				continue
			}
			// A real prefix survives profile queries, which do not render labels.
			sample := aggregation.Sample{
				UserFrames:   prefix,
				KernelFrames: frames,
				Labels:       labels,
				Value:        1,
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
		ContainerID: containerID,
		ProfileType: profiling.ProfileTypeDloadSample,
		Aggregated:  accumulator.Drain(),
	}
	// Dload captures an event snapshot, so the sampling duration remains zero.
	w.Aggregated.TimeNanos = started.UnixNano()
	if err := profilewindow.Validate(w); err != nil {
		return nil, fmt.Errorf("validate dload profile: %w", err)
	}
	return w, nil
}

func dloadKernelFrames(raw string) ([]types.ProfileFrame, error) {
	if len(raw) > pipeline.MaxBatchTextBytes {
		return nil, errors.New("dload stack exceeds profiling sample text limit")
	}
	var frames []types.ProfileFrame
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" {
			continue
		}
		if len(frames) == pipeline.MaxSampleFrames {
			return nil, errors.New("dload stack exceeds profiling frame limit")
		}
		// Preserve addresses, offsets, modules and whitespace as frame identity.
		frames = append(frames, types.ProfileFrame{Name: line})
	}
	slices.Reverse(frames)
	return frames, nil
}

// Keep storage errors, which can include endpoint credentials, out of events.
type dloadProfileOutputError struct {
	stage string
	cause error
}

func (e *dloadProfileOutputError) Error() string {
	if errors.Is(e.cause, context.Canceled) {
		return "dload profile " + e.stage + ": context canceled"
	}
	if errors.Is(e.cause, context.DeadlineExceeded) || errors.Is(e.cause, toolstream.ErrOutputTimeout) {
		return "dload profile " + e.stage + ": deadline exceeded"
	}
	return "dload profile " + e.stage + ": check bamai Toolstream and Elasticsearch profiling storage"
}

func (e *dloadProfileOutputError) Unwrap() error { return e.cause }

type dloadProfilePublisher struct {
	open func(output.Config) (output.Formatter, error)
}

func (p dloadProfilePublisher) publish(ctx context.Context, taskID string, window *types.AggregationWindow) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Finish the collected snapshot before stopping the sampler. The existing
	// remote formatter bounds each send, including the publication ACK.
	sendCtx := context.WithoutCancel(ctx)
	formatter, err := p.open(output.Config{
		Format:      output.FormatRemoteStore,
		Destination: toolstream.DefaultSockPath,
		TaskID:      taskID,
		ToolName:    types.TracerNameDLoad,
	})
	if err != nil {
		return &dloadProfileOutputError{
			stage: "connect",
			cause: err,
		}
	}
	defer func() {
		if err := formatter.Close(); err != nil {
			// A close error cannot revoke a successful publication acknowledgement.
			log.WithField("task_id", taskID).
				WithError(&dloadProfileOutputError{
					stage: "close",
					cause: err,
				}).
				Warn("close dload profile output")
		}
	}()

	if err := formatter.Add(sendCtx, window); err != nil {
		return &dloadProfileOutputError{
			stage: "send",
			cause: err,
		}
	}
	if err := formatter.Complete(sendCtx); err != nil {
		return &dloadProfileOutputError{
			stage: "commit",
			cause: err,
		}
	}
	return nil
}
