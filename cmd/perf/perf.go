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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urfave/cli/v2"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	flamegraphtui "github.com/ccfos/huatuo/internal/profiling/flamegraph/tui"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/version"
)

const perfToolName = "perf"

// Set by Makefile via -ldflags -X. Must live in package main; an empty
// value falls back to version.Devel via version.Resolve.
var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/perf.c -o $BPF_DIR/perf.o

func mainAction(ctx *cli.Context) (returnErr error) {
	kernelLineMode := symbol.KernelLineMode(ctx.Int(toolcli.FileNameLineWithKernelFlagName))
	showTUI := ctx.Bool("tui")
	if showTUI {
		if err := profilefmt.ValidateTUITerminal(); err != nil {
			return err
		}
	}

	writer := io.Discard
	if ctx.IsSet(toolcli.LogLevelFlagName) {
		writer = ctx.App.ErrWriter
	}
	result := toolcli.OutputOptions{Format: output.JSON, Path: output.Stdout}
	closeLog, err := toolcli.ConfigureLogging(ctx, log.DefaultConfig(), writer, &result)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeLog(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	bpfPath := ctx.String("bpf-path")
	optPid := ctx.Uint64("pid")
	optDuration := ctx.Int("duration")
	duration, err := validatePerfDuration(optDuration)
	if err != nil {
		return err
	}

	var cgroupCSSRef cgroups.CSSRef
	if containerID := ctx.String("container-id"); containerID != "" {
		var err error
		cgroupCSSRef, err = pod.ContainerCSSBySubsys(containerID, "cpu")
		if err != nil {
			return fmt.Errorf("resolve container %q CPU CSS identity locally: %w", containerID, err)
		}
	}

	if err := bpf.Init(&bpf.Option{
		KeepaliveTimeout: optDuration,
	}); err != nil {
		return fmt.Errorf("init bpf err %w", err)
	}
	defer bpf.Shutdown()

	b, err := bpf.LoadWithOptions(bpf.LoadOptions{
		ObjectSource: bpf.FromPath(bpfPath, bpfPath),
		Constants: map[string]any{
			"perf_filter_css_addr":  cgroupCSSRef.CSSAddr,
			"perf_filter_cgroup_id": cgroupCSSRef.CgroupID,
			"pid":                   optPid,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to load bpf: %w", err)
	}
	defer b.Close()

	opt := bpf.AttachOption{
		ProgramName: "perf_event_sw_cpu_clock",
	}
	opt.PerfEvent.SampleFreq = 99
	opt.PerfEvent.Type = unix.PERF_TYPE_SOFTWARE
	opt.PerfEvent.Config = unix.PERF_COUNT_SW_CPU_CLOCK
	if err := b.AttachWithOptions([]bpf.AttachOption{opt}); err != nil {
		return fmt.Errorf("attach err %w", err)
	}

	viewerCtx := ctx.Context
	if showTUI {
		// Register before sampling ends so hangups during viewer preparation cancel it too.
		signalCtx, stop := signal.NotifyContext(viewerCtx, syscall.SIGHUP, syscall.SIGQUIT)
		defer stop()
		viewerCtx = signalCtx
	}

	signalWait := make(chan os.Signal, 1)
	signal.Notify(signalWait, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signalWait)

	select {
	case <-time.After(duration):
	case <-ctx.Done():
		return fmt.Errorf("caller requests stop")
	case sig := <-signalWait:
		return fmt.Errorf("received signal %s", sig)
	}
	signal.Stop(signalWait)

	if err := b.Detach(); err != nil {
		return fmt.Errorf("stop perf sampling: %w", err)
	}
	if showTUI {
		model, err := buildTUIModel(viewerCtx, b, kernelLineMode)
		if err != nil {
			return err
		}
		if err := b.Close(); err != nil {
			return fmt.Errorf("close perf sampling resources: %w", err)
		}
		return flamegraphtui.Run(viewerCtx, model, flamegraphtui.ViewerManagedSignals)
	}
	flameData, err := buildFlameData(b, kernelLineMode)
	if err != nil {
		return fmt.Errorf("build flame data: %w", err)
	}
	if err := b.Close(); err != nil {
		return fmt.Errorf("close perf sampling resources: %w", err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(flameData); err != nil {
		return fmt.Errorf("write flame data: %w", err)
	}

	return nil
}

func validatePerfDuration(seconds int) (time.Duration, error) {
	const maxSeconds = int64(time.Duration(1<<63-1) / time.Second)
	if seconds <= 0 {
		return 0, fmt.Errorf("duration must be greater than zero seconds")
	}
	if int64(seconds) > maxSeconds {
		return 0, fmt.Errorf("duration exceeds maximum of %d seconds", maxSeconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

func main() {
	app := cli.NewApp()
	app.Name = perfToolName
	app.Usage = "eBPF on-CPU sampling profiler for Linux, scoped by PID or container"
	app.Flags = append(
		toolcli.LogFlags(),
		toolcli.FileNameLineWithKernelFlag(),
		&cli.StringFlag{
			Name:  "bpf-path",
			Value: "bpf/perf.o",
			Usage: "path to the perf BPF object file",
		},
		&cli.StringFlag{
			Name:  "container-id",
			Value: "",
			Usage: "Container's ID",
		},
		&cli.Uint64Flag{
			Name:  "pid",
			Value: 0,
			Usage: "Task pid number",
		},
		&cli.IntFlag{
			Name:  "duration",
			Value: 5,
			Usage: "Collection duration in seconds",
		},
		&cli.BoolFlag{
			Name:  "tui",
			Usage: "open an interactive terminal flamegraph viewer instead of printing JSON",
		},
	)

	app.Before = func(ctx *cli.Context) error {
		if err := symbol.KernelLineMode(ctx.Int(toolcli.FileNameLineWithKernelFlagName)).Validate(); err != nil {
			return fmt.Errorf("--%s: %w", toolcli.FileNameLineWithKernelFlagName, err)
		}
		return nil
	}

	app.Action = mainAction

	version.Wire(app, version.Seed{
		Name:      perfToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})

	if err := app.Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "perf: %v\n", err)
		os.Exit(1)
	}
}
