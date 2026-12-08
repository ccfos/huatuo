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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/bpf"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	profcli "github.com/ccfos/huatuo/internal/profiling/cli"
	profile "github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/tracingtool"
	"github.com/ccfos/huatuo/internal/version"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/irqtracing.c -o $BPF_DIR/irqtracing.o

const irqTracingToolName = "irqtracing"

// Set by Makefile via -ldflags -X. Must live in package main; an empty
// value falls back to version.Devel via version.Resolve.
var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string
)

func mainAction(cliCtx *cli.Context) (returnErr error) {
	cfg, err := loadConfig(cliCtx)
	if err != nil {
		return err
	}

	ctx, signals, stopSignals := profile.SubscribeRunSignals(cliCtx.Context, nil)
	defer stopSignals()

	if cliCtx.Bool(cliFlagEnablePProf) {
		server, err := serverpprof.StartDefault(ctx)
		if err != nil {
			return err
		}
		defer func() {
			if err := server.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close pprof server: %w", err))
			}
		}()
	}

	if err := bpf.Init(&bpf.Option{KeepaliveTimeout: cfg.duration}); err != nil {
		return fmt.Errorf("init bpf: %w", err)
	}
	defer bpf.Shutdown()

	duration := time.Duration(cfg.duration) * time.Second
	task := newIRQProfiler(&collector{
		bpfPath:                  cfg.bpfPath,
		cpuID:                    cfg.cpuID,
		maxEventsPerSecondPerCPU: cfg.maxEventsPerSecondPerCPU,
	})
	return profile.Run(ctx, profile.RunConfig{
		ID:                cliCtx.String(cliFlagTaskID),
		Duration:          duration,
		OutputFormat:      cfg.output,
		OutputDestination: cliCtx.String(cliFlagOutputPath),
		Signals:           signals,
	}, task)
}

var onDemand = tracingtool.Command{
	Flags:  []string{cliFlagDuration, cliFlagCPUList},
	Events: true,
	Defaults: func(_ *cli.Context, d tracingtool.Deployment) []string {
		return []string{
			"--bpf-path", filepath.Join(d.BPFDir, "irqtracing.o"),
			"--output-format", "json",
			"--output-path", "stdout",
			"--max-events-per-second-per-cpu", fmt.Sprint(d.Config.GetDefault("AutoTracing.IRQTracing.MaxEventsPerSecond", 1000)),
		}
	},
}

func main() {
	app := cli.NewApp()
	app.Name = irqTracingToolName
	app.Usage = "collect and export irq/softirq source and victim stack profiles"
	app.Flags = appFlags()

	app.Action = func(ctx *cli.Context) error {
		if ctx.IsSet(profcli.TUIOpenFlagName) {
			return profcli.RunTUIOpen(ctx)
		}
		if ctx.String(cliFlagBPFPath) == "" {
			return fmt.Errorf("--bpf-path is required for collection")
		}
		if err := validateFlags(ctx); err != nil {
			return err
		}
		log.SetOutput(ctx.App.ErrWriter)
		log.SetLevel("warn")
		return mainAction(ctx)
	}

	version.Wire(app, version.Seed{
		Name:      irqTracingToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})

	if err := onDemand.Run(context.Background(), app, os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "irqtracing:", err)
		os.Exit(1)
	}
}
