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
	"fmt"
	"math"
	"time"

	"github.com/urfave/cli/v2"

	profcli "github.com/ccfos/huatuo/internal/profiling/cli"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/utils/cpuutil"
	"github.com/ccfos/huatuo/pkg/profiling"
)

// Older Clang versions emit the negative BTF enum as unsigned.
const allCPUsTarget int32 = -1

const (
	cliFlagBPFPath                  = "bpf-path"
	cliFlagCPUList                  = "cpu-list"
	cliFlagDuration                 = "duration"
	cliFlagMaxEventsPerSecondPerCPU = "max-events-per-second-per-cpu"
	cliFlagEnablePProf              = "enable-pprof"
	defaultMaxEventsPerSecondPerCPU = uint64(0)
	maxEventsPerSecondPerCPULimit   = uint64(math.MaxUint32) * 2
	maxDurationSeconds              = int64(math.MaxInt64) / int64(time.Second)
)

type irqTracingConfig struct {
	kernelLineMode           symbol.KernelLineMode
	bpfPath                  string
	cpuID                    int32
	duration                 int
	maxEventsPerSecondPerCPU uint64
	output                   toolcli.OutputOptions
}

func appFlags() []cli.Flag {
	return append(
		append(toolcli.OutputFlags(toolcli.IRQOutput), toolcli.LogFlags()...),
		toolcli.FileNameLineWithKernelFlag(),
		toolcli.TracerStartedTimestampFlag(),
		&cli.StringFlag{
			Name:  cliFlagBPFPath,
			Usage: "path to the irqtracing BPF object file (required for collection)",
		},
		&cli.StringFlag{
			Name:  cliFlagCPUList,
			Usage: "CPU list to trace; currently supports one CPU, empty for all CPUs",
		},
		&cli.IntFlag{
			Name:  cliFlagDuration,
			Value: 3,
			Usage: "Collection duration in seconds",
		},
		&cli.Uint64Flag{
			Name:  cliFlagMaxEventsPerSecondPerCPU,
			Value: defaultMaxEventsPerSecondPerCPU,
			Usage: "limit source and victim stack samples to N events/sec per traced CPU (0 = unlimited)",
		},
		profcli.TUIOpenFlag(),
		toolcli.TracerTaskIDFlag(),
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
	if c.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %q", c.Args().Slice())
	}

	if out.Format == output.TUI {
		return profilefmt.ValidateTUITerminal()
	}

	return nil
}

func loadConfig(c *cli.Context, out toolcli.OutputOptions) (irqTracingConfig, error) {
	cpuID, err := parseCPUListID(c.String(cliFlagCPUList))
	if err != nil {
		return irqTracingConfig{}, err
	}

	duration := c.Int(cliFlagDuration)
	if err := validateDuration(duration); err != nil {
		return irqTracingConfig{}, err
	}

	limit := c.Uint64(cliFlagMaxEventsPerSecondPerCPU)
	if err := validateMaxEventsPerSecondPerCPU(limit); err != nil {
		return irqTracingConfig{}, err
	}

	return irqTracingConfig{
		kernelLineMode:           symbol.KernelLineMode(c.Int(toolcli.FileNameLineWithKernelFlagName)),
		bpfPath:                  c.String(cliFlagBPFPath),
		cpuID:                    cpuID,
		duration:                 duration,
		maxEventsPerSecondPerCPU: limit,
		output:                   out,
	}, nil
}

func parseCPUListID(list string) (int32, error) {
	spec := profiling.Spec{
		Type:        profiling.TypeIRQ,
		HostCPUList: list,
	}
	ids, err := spec.ParseHostCPUList()
	if err != nil {
		return 0, fmt.Errorf("--cpu-list: %w", err)
	}
	if err := cpuutil.ValidateOnline(ids, cpuutil.OnlineCPUPath); err != nil {
		return 0, fmt.Errorf("--cpu-list: %w", err)
	}
	if len(ids) == 0 {
		return allCPUsTarget, nil
	}
	return int32(ids[0]), nil
}

func validateDuration(duration int) error {
	if duration <= 0 || int64(duration) > maxDurationSeconds {
		return fmt.Errorf("--duration must be between 1 and %d seconds", maxDurationSeconds)
	}
	return nil
}

func validateMaxEventsPerSecondPerCPU(limit uint64) error {
	if limit == 0 {
		return nil
	}
	if limit < 2 || limit > maxEventsPerSecondPerCPULimit {
		return fmt.Errorf("--%s must be 0 or between 2 and %d",
			cliFlagMaxEventsPerSecondPerCPU, maxEventsPerSecondPerCPULimit)
	}
	return nil
}
