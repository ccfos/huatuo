// Copyright 2025, 2026 The HuaTuo Authors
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
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

// Flag names. Centralized so that registration and lookup cannot drift.
const (
	cliFlagDevice         = "device"
	cliFlagMaxStack       = "max-stack"
	cliFlagMaxProcess     = "max-process"
	cliFlagMaxFilesPerPid = "max-files-per-process"
	cliFlagSchedThreshold = "schedule-threshold"
	cliFlagDuration       = "duration"
	cliFlagEnablePProf    = "enable-pprof"
	cliFlagNoIOProfileSVG = "no-io-profile-svg"
	cliFlagIOStackMode    = "io-stack-mode"
	cliFlagIOStackPeriod  = "io-stack-period"
)

const (
	ioStackModeCount = "io_count"
	ioStackModeTime  = "io_time"
)

const (
	devMajorMax            = 0xfff
	devMinorMax            = 0xfffff
	maxScheduleThresholdMs = math.MaxUint64 / uint64(time.Millisecond)
)

var maxDurationSeconds = min(uint64(math.MaxInt64/int64(time.Second)), uint64(int(^uint(0)>>1)))

func appFlags() []cli.Flag {
	return append(
		append(toolcli.OutputFlags(toolcli.EventOutput), toolcli.LogFlags()...),
		toolcli.FileNameLineWithKernelFlag(),
		toolcli.TracerTypeFlag(),
		toolcli.TracerStartedTimestampFlag(),
		toolcli.BPFPathFlag(),
		toolcli.BPFPathDirFlag(),
		&cli.StringFlag{
			Name:  cliFlagDevice,
			Usage: "filter by device(s) (format: major:minor, multiple devices separated by comma, e.g., 8:0 or 8:0,253:0)",
		},
		&cli.IntFlag{
			Name:  cliFlagMaxStack,
			Value: 10,
			Usage: "keep at most N most-recent IO stack traces (older samples are evicted when the window overflows)",
		},
		&cli.IntFlag{
			Name:  cliFlagMaxProcess,
			Value: 10,
			Usage: "maximum number of top processes to display",
		},
		&cli.IntFlag{
			Name:  cliFlagMaxFilesPerPid,
			Value: 5,
			Usage: "maximum number of top files per process to display",
		},
		&cli.Uint64Flag{
			Name:  cliFlagSchedThreshold,
			Value: 100,
			Usage: "IO schedule threshold in milliseconds",
		},
		&cli.Uint64Flag{
			Name:  cliFlagDuration,
			Value: 8,
			Usage: "tool duration in seconds",
		},
		toolcli.TracerTaskIDFlag(),
		&cli.BoolFlag{
			Name:  cliFlagEnablePProf,
			Usage: "serve this process's Go runtime profiles on 127.0.0.1:6000",
		},
		&cli.BoolFlag{
			Name:  cliFlagNoIOProfileSVG,
			Usage: "run standalone diagnostics without IO profiling or SVG output",
		},
		&cli.StringFlag{
			Name:  cliFlagIOStackMode,
			Value: ioStackModeCount,
			Usage: "profile stack sampling mode: io_time or io_count",
		},
		&cli.StringFlag{
			Name:  cliFlagIOStackPeriod,
			Usage: "stack refresh period: IO count for io_count (default 100), seconds for io_time (default 0.001)",
		},
	)
}

func validateFlags(c *cli.Context) error {
	if err := symbol.KernelLineMode(c.Int(toolcli.FileNameLineWithKernelFlagName)).Validate(); err != nil {
		return fmt.Errorf("--%s: %w", toolcli.FileNameLineWithKernelFlagName, err)
	}
	if err := toolcli.ValidateRootArgs(c); err != nil {
		return err
	}
	return toolcli.ValidateBPFPaths(c)
}

// loadConfig reads CLI flags into ioConfig and the BPF filter map. The
// filter map is a separate return because it crosses the BPF ABI; keeping
// it out of ioConfig avoids accidental mutation by the data layer.
func loadConfig(c *cli.Context) (ioConfig, map[string]any, error) {
	cfg := ioConfig{
		kernelLineMode:     symbol.KernelLineMode(c.Int(toolcli.FileNameLineWithKernelFlagName)),
		maxStack:           c.Uint64(cliFlagMaxStack),
		maxProcess:         c.Uint64(cliFlagMaxProcess),
		maxFilesPerProcess: c.Uint64(cliFlagMaxFilesPerPid),
		scheduleThreshold:  c.Uint64(cliFlagSchedThreshold),
		durationSecond:     c.Uint64(cliFlagDuration),
	}

	if cfg.durationSecond == 0 {
		return ioConfig{}, nil, errors.New("--duration must be greater than zero")
	}
	if cfg.durationSecond > maxDurationSeconds {
		return ioConfig{}, nil, fmt.Errorf("--duration exceeds the supported range (%d seconds)", maxDurationSeconds)
	}

	if cfg.durationSecond > uint64(math.MaxInt64/int64(time.Second)) {
		return ioConfig{}, nil, errors.New("--duration exceeds the supported duration")
	}

	if cfg.scheduleThreshold == 0 {
		return ioConfig{}, nil, errors.New("--schedule-threshold must be greater than zero")
	}
	if cfg.scheduleThreshold > maxScheduleThresholdMs {
		return ioConfig{}, nil, fmt.Errorf("--schedule-threshold exceeds the supported range (%d milliseconds)", maxScheduleThresholdMs)
	}

	filters := map[string]any{
		bpfFilterEventTimeout: cfg.scheduleThreshold * 1000 * 1000,
	}

	if deviceStr := c.String(cliFlagDevice); deviceStr != "" {
		deviceNums, err := parseDeviceNumbers(deviceStr)
		if err != nil {
			return ioConfig{}, nil, fmt.Errorf("parse device numbers: %w", err)
		}

		var deviceArray [bpfFilterDevMaxNums]uint32
		copy(deviceArray[:], deviceNums)

		filters[bpfFilterDevIDs] = deviceArray
		filters[bpfFilterDevCount] = uint32(len(deviceNums))
	}

	return cfg, filters, nil
}

func loadIOProfileOptions(c *cli.Context, out toolcli.OutputOptions) (ioProfileOptions, error) {
	options := ioProfileOptions{
		isProfileDisabled: c.Bool(cliFlagNoIOProfileSVG),
		output: profile.RunConfig{
			OutputFormat:      output.SVG,
			OutputDestination: ".",
		},
	}
	if out.Format == output.Stream {
		// Both streams must use the same task ID, including on-demand runs.
		id, err := toolcli.TaskIDForStream(c.String(toolcli.TracerTypeFlagName), c.String(toolcli.TracerTaskIDFlagName))
		if err != nil {
			return options, err
		}

		// Event streams have no task ID to associate with a profile.
		options.isProfileDisabled = id == ""
		if id != "" {
			options.output = profile.RunConfig{
				ID:                id,
				OutputFormat:      output.Stream,
				OutputDestination: out.Path,
			}
		}
	}

	period := c.String(cliFlagIOStackPeriod)
	switch mode := c.String(cliFlagIOStackMode); mode {
	case ioStackModeTime:
		options.stackInterval = time.Millisecond
		if c.IsSet(cliFlagIOStackPeriod) {
			seconds, err := strconv.ParseFloat(period, 64)
			nanos := seconds * float64(time.Second)
			if err != nil || !(nanos >= 1 && nanos < float64(math.MaxInt64)) {
				return options, errors.New("--io-stack-period requires a positive number of seconds " +
					"with a representable nanosecond duration")
			}
			options.stackInterval = time.Duration(nanos)
		}
	case ioStackModeCount:
		options.stackEvery = 100
		if c.IsSet(cliFlagIOStackPeriod) {
			count, err := strconv.ParseUint(period, 10, 64)
			if err != nil || count == 0 {
				return options, errors.New("--io-stack-period requires a positive integer IO count")
			}
			options.stackEvery = count
		}
	default:
		return options, fmt.Errorf("unsupported IO stack sampling mode %q", mode)
	}
	return options, nil
}

// parseDeviceNumbers turns a "major:minor[,major:minor]" string into the
// kernel device-number encoding (major & 0xfff) << 20 | minor used by the
// BPF program's FILTER_DEVS array.
func parseDeviceNumbers(deviceStr string) ([]uint32, error) {
	var deviceNums []uint32

	for _, spec := range strings.Split(deviceStr, ",") {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}

		parts := strings.Split(spec, ":")
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid device format: %s", spec)
		}

		major, err := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid major number %q: %w", parts[0], err)
		}
		if major > devMajorMax {
			return nil, fmt.Errorf("major number %d exceeds max %d", major, devMajorMax)
		}

		minor, err := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid minor number %q: %w", parts[1], err)
		}
		if minor > devMinorMax {
			return nil, fmt.Errorf("minor number %d exceeds max %d", minor, devMinorMax)
		}

		deviceNums = append(deviceNums, (uint32(major)&0xfff)<<20|uint32(minor))
	}

	if len(deviceNums) == 0 {
		return nil, errors.New("no devices specified")
	}

	if len(deviceNums) > bpfFilterDevMaxNums {
		return nil, fmt.Errorf("too many devices specified (max %d), got %d", bpfFilterDevMaxNums, len(deviceNums))
	}

	return deviceNums, nil
}
