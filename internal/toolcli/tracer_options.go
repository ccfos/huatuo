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

package toolcli

import (
	"fmt"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

// TracerTypeFlagName is reserved by the node when launching a tracing API job.
const TracerTypeFlagName = "tracer-type"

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

// TaskIDForStream omits the ID for events, requires one for autotracing, and generates one for on-demand runs when absent.
func TaskIDForStream(tracerType, id string) (string, error) {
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
	return &cli.StringFlag{
		Name:  TracerStartedTimestampFlagName,
		Usage: "execution start time (RFC3339Nano); defaults to the command start",
	}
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
