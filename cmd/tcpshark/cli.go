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
	"strings"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/cmd/tcpshark/retransmit"
	"github.com/ccfos/huatuo/internal/dropwatch"
	"github.com/ccfos/huatuo/internal/pcapfilter"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

const (
	cliFlagMode               = "mode"
	cliFlagEnableTLP          = "enable-tlp"
	cliFlagWithDropwatch      = "with-dropwatch"
	cliFlagFilter             = "filter"
	cliFlagDevice             = "device"
	cliFlagDeviceExcluded     = "device-excluded"
	cliFlagDuration           = "duration"
	cliFlagMaxEventsPerSecond = "max-events-per-second"

	cliFlagEnablePProf = "enable-pprof"
)

const (
	modeRetransmit = "retransmit"

	maxDurationSeconds = int64(1<<63-1) / int64(time.Second)
)

func appFlags() []cli.Flag {
	return append(
		toolcli.OutputFlags(toolcli.EventOutput),
		toolcli.TracerTypeFlag(),
		toolcli.TracerStartedTimestampFlag(),
		&cli.StringFlag{
			Name:  cliFlagMode,
			Usage: "required for capture: retransmit",
		},
		&cli.BoolFlag{
			Name:    cliFlagEnableTLP,
			Aliases: []string{"tlp"},
			Usage:   "include Tail Loss Probe events in retransmit mode",
		},
		toolcli.BPFPathFlag(),
		toolcli.BPFPathDirFlag(),
		&cli.BoolFlag{
			Name:  cliFlagWithDropwatch,
			Usage: "correlate retransmissions with embedded dropwatch",
		},
		&cli.StringFlag{
			Name: cliFlagFilter,
			Usage: "pcap filter expression; empty = all retransmissions, " +
				"or tcp with --with-dropwatch",
		},
		&cli.IntFlag{
			Name:  cliFlagDuration,
			Usage: "run for N seconds then exit (0=forever)",
		},
		&cli.StringFlag{
			Name: cliFlagDevice,
			Usage: "whitelist dropwatch interfaces, comma-separated; SKBs without a net_device are dropped " +
				"(requires --with-dropwatch)",
		},
		&cli.StringFlag{
			Name: cliFlagDeviceExcluded,
			Usage: "blacklist dropwatch interfaces, comma-separated; SKBs without a net_device pass " +
				"(requires --with-dropwatch)",
		},
		&cli.Uint64Flag{
			Name: cliFlagMaxEventsPerSecond,
			Usage: "rate limit each enabled BPF input to N events/sec " +
				"(0 = unlimited)",
		},
		toolcli.TracerTaskIDFlag(),
		&cli.BoolFlag{
			Name:  cliFlagEnablePProf,
			Usage: "serve this process's Go runtime profiles on 127.0.0.1:6000",
		},
	)
}

func validateFlags(c *cli.Context, out toolcli.OutputOptions) error {
	if err := toolcli.ValidateBPFPaths(c); err != nil {
		return err
	}

	if mode := c.String(cliFlagMode); mode != modeRetransmit {
		return fmt.Errorf("invalid --mode %q; capture requires --mode %s", mode, modeRetransmit)
	}
	if duration := c.Int(cliFlagDuration); duration < 0 || int64(duration) > maxDurationSeconds {
		return fmt.Errorf("invalid --duration %d; want 0..%d seconds", duration, maxDurationSeconds)
	}
	if taskID := c.String(toolcli.TracerTaskIDFlagName); taskID != "" && out.Format != output.Stream {
		return errors.New("--tracer-task-id requires --output-format stream")
	}
	device := c.String(cliFlagDevice)
	deviceExcluded := c.String(cliFlagDeviceExcluded)
	if device != "" && deviceExcluded != "" {
		return errors.New("--device and --device-excluded are mutually exclusive")
	}
	if (device != "" || deviceExcluded != "") && !c.Bool(cliFlagWithDropwatch) {
		return errors.New("--device and --device-excluded require --with-dropwatch")
	}
	if c.Bool(cliFlagWithDropwatch) && c.IsSet(toolcli.BPFPathFlagName) {
		return errors.New("--bpf-path cannot be used with --with-dropwatch; use --bpf-path-dir")
	}
	if filter := resolveFilterExpression(c); filter != "" {
		if err := pcapfilter.ValidateL3Compatible(filter); err != nil {
			if errors.Is(err, pcapfilter.ErrL3IncompatibleFilter) {
				return errors.New(
					"invalid --filter for synthetic retransmit packet: ethernet header fields are unavailable",
				)
			}
			return fmt.Errorf("invalid --filter for synthetic retransmit packet: %w", err)
		}
	}
	return nil
}

// Embedded correlation uses one normalized expression so both probes observe the
// same traffic scope. An explicit TCP default avoids unrelated drop events.
func resolveFilterExpression(c *cli.Context) string {
	filter := strings.TrimSpace(c.String(cliFlagFilter))
	if filter == "" && c.Bool(cliFlagWithDropwatch) {
		return "tcp"
	}
	return filter
}

// resolveRunOptions consumes validated flags so feature code does not need
// to interpret CLI path combinations or filter defaults.
func resolveRunOptions(c *cli.Context, version string, output toolcli.OutputOptions) runOptions {
	cfg := retransmit.RunConfig{
		Tracing: retransmit.Config{
			BPFPath:            toolcli.BPFObjectPath(c, "tcp_retransmit.o"),
			FilterExpression:   resolveFilterExpression(c),
			MaxEventsPerSecond: c.Uint64(cliFlagMaxEventsPerSecond),
			TLPEnabled:         c.Bool(cliFlagEnableTLP),
		},
		TracerType:   c.String(toolcli.TracerTypeFlagName),
		Output:       c.App.Writer,
		OutputFormat: output.Format,
		OutputPath:   output.Path,
		ToolName:     tcpSharkToolName,
		Version:      version,
		TracerTaskID: c.String(toolcli.TracerTaskIDFlagName),
		SyncMode:     output.SyncMode,
	}
	if c.Bool(cliFlagWithDropwatch) {
		cfg.Dropwatch = &dropwatch.Config{
			BPFPath:            toolcli.BPFObjectPath(c, "net_dropwatch.o"),
			FilterExpression:   cfg.Tracing.FilterExpression,
			MaxEventsPerSecond: cfg.Tracing.MaxEventsPerSecond,
			HardwareMode:       dropwatch.HardwareAuto,
		}
		if device := c.String(cliFlagDevice); device != "" {
			cfg.Dropwatch.IncludeDevices = strings.Split(device, ",")
		}
		if deviceExcluded := c.String(cliFlagDeviceExcluded); deviceExcluded != "" {
			cfg.Dropwatch.ExcludeDevices = strings.Split(deviceExcluded, ",")
		}
	}
	return runOptions{
		mode:            c.String(cliFlagMode),
		durationSeconds: c.Int(cliFlagDuration),
		retransmit:      cfg,
	}
}
