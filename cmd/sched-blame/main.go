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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/core/autotracing"
	"github.com/ccfos/huatuo/internal/bpf"
	internalconfig "github.com/ccfos/huatuo/internal/config"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/tracingtool"
	"github.com/ccfos/huatuo/internal/version"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	schedBlameToolName     = "sched-blame"
	flagConfig             = "config"
	flagBPFDir             = "bpf-dir"
	flagOutputFile         = "output-file"
	flagOutput             = "output"
	flagDuration           = "duration"
	flagHighlightContainer = "highlight-container"
	flagRatioDebugFile     = "ratio-debug-file"
	flagLogDebug           = "log-debug"
	flagPprofAddr          = "pprof-addr"
)

// Populated by the shared Makefile's linker flags.
var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string
)

func newApp() *cli.App {
	app := cli.NewApp()
	app.Name = schedBlameToolName
	app.Usage = "Trace cgroup CPU scheduling contention and record anomalies to a file"
	app.Action = mainAction
	app.Flags = []cli.Flag{
		&cli.StringFlag{
			Name:  flagConfig,
			Value: filepath.Join(filepath.Dir(internalconfig.CoreBinDir), "conf", "huatuo-bamai.conf"),
			Usage: "path to the Huatuo TOML configuration",
		},
		&cli.StringFlag{
			Name:  flagBPFDir,
			Value: internalconfig.CoreBpfDir,
			Usage: "directory containing sched_blame.o and container-discovery BPF objects",
		},
		&cli.StringFlag{
			Name:  flagOutputFile,
			Usage: "append human-readable anomaly events to this file",
		},
		&cli.StringFlag{Name: flagOutput, Usage: "write one anomaly per line to stdout (json)"},
		&cli.Int64Flag{Name: flagDuration, Usage: "collection duration in seconds"},
		&cli.StringFlag{
			Name:  flagHighlightContainer,
			Usage: "override HighlightContainer with an ID, unique prefix, or hostname",
		},
		&cli.StringFlag{
			Name:  flagRatioDebugFile,
			Usage: "override ExternalRatioDebugFile with a ratio CSV path",
		},
		&cli.BoolFlag{
			Name:  flagLogDebug,
			Usage: "enable debug logging and highlighted-container diagnostics",
		},
		&cli.StringFlag{
			Name:  flagPprofAddr,
			Usage: "serve Go runtime profiles at this address, for example 127.0.0.1:6060",
		},
	}
	version.Wire(app, version.Seed{
		Name:      schedBlameToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})
	return app
}

var onDemand = tracingtool.Command{
	Flags:  []string{flagDuration, flagHighlightContainer},
	Events: true,
	Defaults: func(_ *cli.Context, d tracingtool.Deployment) []string {
		return []string{"--config", d.ConfigFile, "--bpf-dir", d.BPFDir, "--output", "json"}
	},
}

func main() {
	if err := onDemand.Run(context.Background(), newApp(), os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", schedBlameToolName, err)
		os.Exit(1)
	}
}

func mainAction(cliCtx *cli.Context) (returnErr error) {
	if cliCtx.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v; pass paths with --config and --bpf-dir", cliCtx.Args().Slice())
	}
	jsonOutput := cliCtx.IsSet(flagOutput)
	if jsonOutput == cliCtx.IsSet(flagOutputFile) {
		return errors.New("specify exactly one of --output-file or --output json")
	}
	if jsonOutput && cliCtx.String(flagOutput) != "json" {
		return errors.New("--output must be json")
	}
	seconds := cliCtx.Int64(flagDuration)
	if (jsonOutput || cliCtx.IsSet(flagDuration)) && (seconds <= 0 || seconds > math.MaxInt64/int64(time.Second)) {
		return errors.New("--duration must be a positive, representable number of seconds")
	}
	if jsonOutput {
		log.SetOutput(cliCtx.App.ErrWriter)
		defer log.SetOutput(os.Stdout)
	}
	config, err := loadStandaloneConfig(cliCtx)
	if err != nil {
		return err
	}
	autotracing.Set(&config.AutoTracing)
	log.SetLevel(config.Log.Level)
	if cliCtx.Bool(flagLogDebug) {
		log.SetLevel("Debug")
	}
	if !jsonOutput && config.Log.File != "" {
		file, err := os.OpenFile(config.Log.File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o666)
		if err != nil {
			log.Infof("failed to open log file %q, using stdout: %v", config.Log.File, err)
		} else {
			log.SetOutput(file)
			defer func() {
				log.SetOutput(os.Stdout)
				returnErr = errors.Join(returnErr, file.Close())
			}()
		}
	}

	ctx, stop := signal.NotifyContext(cliCtx.Context,
		syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if address := cliCtx.String(flagPprofAddr); address != "" {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return fmt.Errorf("listen for pprof on %s: %w", address, err)
		}
		server, err := serverpprof.Start(ctx, listener)
		if err != nil {
			_ = listener.Close()
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, server.Close()) }()
		log.Infof("sched-blame: pprof listening on %s", listener.Addr())
	}

	var write func(context.Context, *tracing.WriteRequest) error
	if jsonOutput {
		enc := json.NewEncoder(cliCtx.App.Writer)
		write = func(ctx context.Context, req *tracing.WriteRequest) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, ok := req.TracerData.(*autotracing.SchedBlameExternalData)
			if !ok || data == nil {
				return fmt.Errorf("unexpected sched-blame event data type %T", req.TracerData)
			}
			return enc.Encode(struct {
				*autotracing.SchedBlameExternalData
				ContainerID       string             `json:"container_id"`
				ObservedTimestamp timeutil.Timestamp `json:"observed_timestamp"`
			}{data, req.ContainerID, req.ObservedTimestamp})
		}
	} else {
		output, err := newSchedBlameEventFile(cliCtx.String(flagOutputFile))
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, output.Close()) }()
		write = output.Write
	}
	bpf.DefaultObjDir = cliCtx.String(flagBPFDir)
	if err := bpf.Init(&bpf.Option{}); err != nil {
		return fmt.Errorf("initialize BPF: %w", err)
	}
	defer bpf.Shutdown()
	if err := pod.InitManager(config.Pod); err != nil {
		return fmt.Errorf("initialize container discovery: %w", err)
	}
	defer pod.ReleaseManager()

	log.Infof("sched-blame standalone: config=%s bpf_dir=%s output=%s",
		cliCtx.String(flagConfig), bpf.DefaultObjDir, cliCtx.String(flagOutputFile))
	if seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
	}
	err = autotracing.RunSchedBlame(ctx, write)
	if ctx.Err() != nil && (errors.Is(err, types.ErrExitByCancelCtx) || errors.Is(err, ctx.Err())) {
		return nil
	}
	return err
}
