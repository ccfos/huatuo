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

package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

const (
	cliFlagFilter             = "filter"
	cliFlagDevice             = "device"
	cliFlagDeviceExcluded     = "device-excluded"
	cliFlagDuration           = "duration"
	cliFlagMaxEventsPerSecond = "max-events-per-second"

	cliFlagEnablePProf = "enable-pprof"
)

const (
	maxDurationSeconds = int64(1<<63-1) / int64(time.Second)
)

func appFlags() []cli.Flag {
	return append(
		append(toolcli.OutputFlags(toolcli.EventOutput), toolcli.LogFlags()...),
		toolcli.FileNameLineWithKernelFlag(),
		toolcli.TracerTypeFlag(),
		toolcli.TracerStartedTimestampFlag(),
		toolcli.BPFPathFlag(),
		toolcli.BPFPathDirFlag(),
		&cli.StringFlag{
			Name:  cliFlagFilter,
			Usage: `pcap filter expression (e.g. "tcp and port 80")`,
		},
		&cli.StringFlag{
			Name:  cliFlagDevice,
			Usage: "whitelist interfaces, comma-separated; SKBs without a net_device are dropped",
		},
		&cli.StringFlag{
			Name:  cliFlagDeviceExcluded,
			Usage: "blacklist interfaces, comma-separated; SKBs without a net_device pass",
		},
		&cli.IntFlag{
			Name:  cliFlagDuration,
			Value: 0,
			Usage: "stop after N seconds (0 = run forever)",
		},
		toolcli.TracerTaskIDFlag(),
		&cli.Uint64Flag{
			Name:  cliFlagMaxEventsPerSecond,
			Usage: "rate limit to N events/sec (0 = unlimited)",
			Value: 0,
		},
		&cli.BoolFlag{
			Name:  cliFlagEnablePProf,
			Usage: "serve this process's Go runtime profiles on 127.0.0.1:6000",
		},
	)
}

func validateFlags(c *cli.Context, out toolcli.OutputOptions) error {
	if err := symbol.KernelLineMode(c.Int(toolcli.FileNameLineWithKernelFlagName)).Validate(); err != nil {
		return fmt.Errorf("--%s: %w", toolcli.FileNameLineWithKernelFlagName, err)
	}
	if err := toolcli.ValidateBPFPaths(c); err != nil {
		return err
	}

	if c.String(cliFlagDevice) != "" && c.String(cliFlagDeviceExcluded) != "" {
		return errors.New("--device and --device-excluded are mutually exclusive")
	}
	if duration := c.Int(cliFlagDuration); duration < 0 || int64(duration) > maxDurationSeconds {
		return fmt.Errorf("invalid --duration %d; want 0..%d seconds", duration, maxDurationSeconds)
	}
	if c.String(toolcli.TracerTaskIDFlagName) != "" && out.Format != output.Stream {
		return errors.New("--tracer-task-id requires --output-format stream")
	}
	return nil
}
