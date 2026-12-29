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

// Package toolcli defines command-line options shared by diagnostic tools.
package toolcli

import (
	"context"
	"fmt"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

// TracerTypeFlagName is reserved by the node when launching a tracing API job.
const TracerTypeFlagName = "tracer-type"

const TracerTaskIDFlagName = "tracer-task-id"

func TracerTaskIDFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:  TracerTaskIDFlagName,
		Usage: "collection task XID for remote storage; generated for on-demand runs when omitted",
		Action: func(_ *cli.Context, id string) error {
			if err := observation.ValidateID(id); err != nil {
				return fmt.Errorf("--%s: %w", TracerTaskIDFlagName, err)
			}
			return nil
		},
	}
}

// RemoteTaskID resolves the connection identity once, before opening the stream.
func RemoteTaskID(tracerType, id string) (string, error) {
	if tracerType == types.TracerRunTypeEvent {
		if id != "" {
			return "", fmt.Errorf("--%s cannot be used with tracer type event", TracerTaskIDFlagName)
		}
		return "", nil
	}
	if id != "" {
		return id, nil
	}
	if tracerType == types.TracerRunTypeAutotracing {
		return "", fmt.Errorf("--%s is required for a triggered collection", TracerTaskIDFlagName)
	}
	return observation.NewID(), nil
}

const TracerStartedTimestampFlagName = "tracer-started-timestamp"

func TracerStartedTimestampFlag() *cli.StringFlag {
	return &cli.StringFlag{Name: TracerStartedTimestampFlagName, Usage: "execution start time (RFC3339Nano); defaults to the command start"}
}

// ResolveTracerStartedUnixNano is called once at command entry. Zero omits the start for event streams.
func ResolveTracerStartedUnixNano(ctx *cli.Context, tracerType string) (int64, error) {
	if tracerType == types.TracerRunTypeEvent {
		if ctx.IsSet(TracerStartedTimestampFlagName) {
			return 0, fmt.Errorf("--%s cannot be used with tracer type event", TracerStartedTimestampFlagName)
		}
		return 0, nil
	}
	if !ctx.IsSet(TracerStartedTimestampFlagName) {
		return time.Now().UnixNano(), nil
	}
	value := ctx.String(TracerStartedTimestampFlagName)
	started, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0, fmt.Errorf("--%s expects RFC3339Nano: %w", TracerStartedTimestampFlagName, err)
	}
	ns := started.UnixNano()
	if ns <= 0 || !time.Unix(0, ns).Equal(started) {
		return 0, fmt.Errorf("--%s must be representable as positive Unix nanoseconds", TracerStartedTimestampFlagName)
	}
	return ns, nil
}

type tracerTypeValue string

func (v *tracerTypeValue) String() string { return string(*v) }

func (v *tracerTypeValue) Set(value string) error {
	if err := tracing.ValidateTracerType(value); err != nil {
		return err
	}
	*v = tracerTypeValue(value)
	return nil
}

// TracerTypeFlag validates classification before command setup or filter compilation.
func TracerTypeFlag() *cli.GenericFlag {
	value := tracerTypeValue(types.TracerRunTypeTracing)
	return &cli.GenericFlag{
		Name:   TracerTypeFlagName,
		Value:  &value,
		Hidden: true,
	}
}

const syncModeFlagName = "output-sync-mode"

// SyncModeFlag returns a fresh flag because cli mutates flags when registering them.
func SyncModeFlag() *cli.StringFlag {
	return &cli.StringFlag{
		Name:  syncModeFlagName,
		Value: "async",
		Usage: "remote output confirmation mode: sync waits for storage acknowledgement, async does not",
		Action: func(_ *cli.Context, mode string) error {
			switch mode {
			case "sync", "async":
				return nil
			default:
				return fmt.Errorf("invalid --%s %q: expected sync or async", syncModeFlagName, mode)
			}
		},
	}
}

// SyncMode returns the mode validated by SyncModeFlag.
func SyncMode(ctx *cli.Context) toolstream.SyncMode {
	if ctx.String(syncModeFlagName) == "sync" {
		return toolstream.SyncModeSync
	}
	return toolstream.SyncModeAsync
}

// EndOutput finishes a successful capture. Async producers also send their legacy
// End on failure. The caller retains the collection error and closes the client.
func EndOutput(ctx context.Context, client *toolstream.Client, mode toolstream.SyncMode, captureErr error) error {
	if mode == toolstream.SyncModeSync && captureErr != nil {
		return nil
	}
	if mode != toolstream.SyncModeSync {
		return client.Send(ctx, nil, toolstream.SendOptions{End: true})
	}
	ack, err := client.Commit(ctx, nil)
	if err != nil {
		return err
	}
	return ack.Err()
}
