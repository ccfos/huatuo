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
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urfave/cli/v2"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	flamegraphtui "github.com/ccfos/huatuo/internal/profiling/flamegraph/tui"
	"github.com/ccfos/huatuo/internal/symbol"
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

func mainAction(ctx *cli.Context) error {
	bpfPath := ctx.String("bpf-path")
	optPid := ctx.Uint64("pid")
	optDuration := ctx.Int("duration")

	var cgroupCSSRef pod.CgroupCSSRef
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

	bpfBytes, err := os.ReadFile(bpfPath)
	if err != nil {
		return fmt.Errorf("read bpf object: %w", err)
	}

	b, err := bpf.LoadBPFFromBytes(bpfPath, bpfBytes, map[string]any{
		"perf_filter_css_addr":  cgroupCSSRef.CSSAddr,
		"perf_filter_cgroup_id": cgroupCSSRef.CgroupID,
		"pid":                   optPid,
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

	signalWait := make(chan os.Signal, 1)
	signal.Notify(signalWait, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGTERM)

	select {
	case <-time.After(time.Duration(optDuration) * time.Second):
	case <-ctx.Done():
		return fmt.Errorf("caller requests stop")
	case sig := <-signalWait:
		return fmt.Errorf("received signal %s", sig)
	}

	resolver := symbol.New(symbol.LineMode(ctx.Int("enable-line")))
	flameData, buildErr := buildFlameData(b, resolver)
	if buildErr != nil {
		buildErr = fmt.Errorf("build flame data: %w", buildErr)
	}
	if err := errors.Join(buildErr, resolver.Close()); err != nil {
		return err
	}
	if ctx.Bool("tui") {
		return flamegraphtui.Run(flameData)
	}
	if err := writeFlameDataJSON(os.Stdout, flameData); err != nil {
		return fmt.Errorf("write flame data: %w", err)
	}

	return nil
}

func main() {
	app := cli.NewApp()
	app.Name = perfToolName
	app.Usage = "eBPF on-CPU sampling profiler for Linux, scoped by PID or container"
	app.Flags = []cli.Flag{
		&cli.IntFlag{
			Name:  "enable-line",
			Usage: "source lines (0 = user only, 1 = user and main kernel, 2 = also expand DWARF inline frames)",
		},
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
			Usage: "Tool duration(s)",
		},
		&cli.BoolFlag{
			Name:  "tui",
			Usage: "open an interactive terminal flamegraph viewer instead of printing JSON",
		},
	}

	app.Before = func(ctx *cli.Context) error {
		if err := symbol.LineMode(ctx.Int("enable-line")).Validate(); err != nil {
			return fmt.Errorf("--enable-line: %w", err)
		}
		log.SetOutput(io.Discard)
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
