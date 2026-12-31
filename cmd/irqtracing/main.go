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
	"os"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/bpf"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	profcli "github.com/ccfos/huatuo/internal/profiling/cli"
	profile "github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/version"
	"github.com/ccfos/huatuo/pkg/types"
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

func mainAction(cliCtx *cli.Context, out toolcli.OutputOptions) (returnErr error) {
	tracerStartedUnixNano, err := toolcli.ResolveTracerStartedUnixNano(cliCtx, types.TracerRunTypeProfiling)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(cliCtx, out)
	if err != nil {
		return err
	}

	closeLog, err := toolcli.ConfigureLogging(cliCtx, log.DefaultConfig(), cliCtx.App.ErrWriter, &cfg.output)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeLog(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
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
		kernelLineMode:           cfg.kernelLineMode,
		cpuID:                    cfg.cpuID,
		maxEventsPerSecondPerCPU: cfg.maxEventsPerSecondPerCPU,
		requireProfile:           cfg.output.Format == output.Stream,
	})
	return profile.Run(ctx, &profile.RunConfig{
		TracerStartedUnixNano: tracerStartedUnixNano,
		ID:                    cliCtx.String(toolcli.TracerTaskIDFlagName),
		Duration:              duration,
		OutputFormat:          cfg.output.Format,
		OutputDestination:     cfg.output.Path,
		CheckOutputFile:       cfg.output.CheckFile,
		Signals:               signals,
	}, task)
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
		out, err := toolcli.ParseOutput(ctx, toolcli.IRQOutput)
		if err != nil {
			return err
		}
		if err := validateFlags(ctx, out); err != nil {
			return err
		}
		return mainAction(ctx, out)
	}

	version.Wire(app, version.Seed{
		Name:      irqTracingToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})

	if err := app.Run(os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "irqtracing:", err)
		os.Exit(1)
	}
}
