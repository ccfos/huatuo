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
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/version"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	schedBlameToolName     = "sched-blame"
	flagConfig             = "config"
	flagOutputFile         = "output-file"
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
	app.Before = toolcli.ValidateRootArgs
	app.Action = mainAction
	app.Flags = []cli.Flag{
		toolcli.SyncModeFlag(),
		toolcli.TracerTypeFlag(),
		toolcli.TracerStartedTimestampFlag(),
		&cli.StringFlag{
			Name:  "output-storage",
			Usage: "Unix socket for toolstream output; excludes --output-file",
		},
		toolcli.TracerTaskIDFlag(),
		&cli.Int64Flag{
			Name:  "duration",
			Usage: "stop after this many seconds; zero runs until stopped",
		},
		&cli.StringFlag{
			Name:  flagConfig,
			Value: filepath.Join(filepath.Dir(internalconfig.CoreBinDir), "conf", "huatuo-bamai.conf"),
			Usage: "path to the Huatuo TOML configuration",
		},
		toolcli.BPFPathFlag(),
		toolcli.BPFPathDirFlag(),
		&cli.StringFlag{
			Name:  flagOutputFile,
			Usage: "append human-readable anomaly events to this file",
		},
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

func main() {
	if err := newApp().Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", schedBlameToolName, err)
		os.Exit(1)
	}
}

func mainAction(cliCtx *cli.Context) (returnErr error) {
	tracerType := cliCtx.String(toolcli.TracerTypeFlagName)
	tracerStartedUnixNano, err := toolcli.ResolveTracerStartedUnixNano(cliCtx, tracerType)
	if err != nil {
		return err
	}
	if err := toolcli.ValidateBPFPaths(cliCtx); err != nil {
		return err
	}
	duration := cliCtx.Int64("duration")
	if duration < 0 || duration > int64((1<<63-1)/time.Second) {
		return errors.New("--duration is outside the supported range")
	}
	socket := cliCtx.String("output-storage")
	if toolcli.SyncMode(cliCtx) == toolstream.SyncModeSync && socket == "" {
		return errors.New("--output-sync-mode sync requires --output-storage")
	}
	if (socket == "") == (cliCtx.String(flagOutputFile) == "") {
		return errors.New("provide exactly one of --output-storage or --output-file")
	}
	config, err := loadStandaloneConfig(cliCtx)
	if err != nil {
		return err
	}
	if config.Pod.KubeletSync.Mode == pod.KubeletSyncDisabled {
		return errors.New("sched-blame requires container discovery: enable Pod.KubeletSync.Mode in the configuration")
	}
	if socket != "" {
		config.Log.File = ""
		config.AutoTracing.SchedBlame.ExternalRatioDebugFile = ""
	}
	autotracing.Set(&config.AutoTracing)
	log.SetLevel(config.Log.Level)
	if cliCtx.Bool(flagLogDebug) {
		log.SetLevel("Debug")
	}
	if config.Log.File != "" {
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
	var runCancel context.CancelFunc
	if duration > 0 {
		ctx, runCancel = context.WithTimeout(ctx, time.Duration(duration)*time.Second)
		defer runCancel()
	}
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
	var stream *toolstream.Client
	if socket != "" {
		id, err := toolcli.RemoteTaskID(tracerType, cliCtx.String(toolcli.TracerTaskIDFlagName))
		if err != nil {
			return err
		}

		metadata, err := json.Marshal(tracingdomain.StreamMetadata{
			TracerType:            tracerType,
			TracerStartedUnixNano: tracerStartedUnixNano,
		})
		if err != nil {
			return fmt.Errorf("encode tracing stream metadata: %w", err)
		}
		stream, err = toolstream.NewClient(&toolstream.ClientOptions{
			SockPath:    socket,
			ServiceName: tracingdomain.StoreServiceName,
			SyncMode:    toolcli.SyncMode(cliCtx),
			ToolName:    schedBlameToolName,
			ID:          id,
			Version:     "1",
			SendTimeout: 30 * time.Second,
			Metadata:    metadata,
		})
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, stream.Close()) }()
		write = func(ctx context.Context, event *tracing.WriteRequest) error {
			return stream.Send(ctx, event, toolstream.SendOptions{})
		}
	} else {
		output, err := newSchedBlameEventFile(cliCtx.String(flagOutputFile))
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, output.Close()) }()
		write = output.Write
	}
	bpf.DefaultObjDir = cliCtx.String(toolcli.BPFPathDirFlagName)
	if err := bpf.Init(&bpf.Option{}); err != nil {
		return fmt.Errorf("initialize BPF: %w", err)
	}
	defer bpf.Shutdown()
	if err := pod.InitManager(config.Pod); err != nil {
		return fmt.Errorf("initialize container discovery: %w", err)
	}
	defer pod.ReleaseManager()

	bpfPath := toolcli.BPFObjectPath(cliCtx, "sched_blame.o")
	log.Infof("sched-blame standalone: config=%s bpf=%s output=%s", cliCtx.String(flagConfig), bpfPath, cliCtx.String(flagOutputFile))
	err = autotracing.RunSchedBlame(ctx, autotracing.SchedBlameOptions{
		BPFPath:              bpfPath,
		RequireDrainedOutput: stream != nil,
		Write:                write,
	})
	if ctx.Err() != nil && (err == types.ErrExitByCancelCtx || err == ctx.Err()) { //nolint:errorlint // Joined collection failures must propagate.
		if ctx.Err() != context.DeadlineExceeded || cliCtx.Context.Err() != nil {
			if toolcli.SyncMode(cliCtx) == toolstream.SyncModeSync {
				return ctx.Err()
			}
			return nil
		}
		err = nil
	}
	if err == nil && stream != nil {
		return toolcli.EndOutput(cliCtx.Context, stream, toolcli.SyncMode(cliCtx), nil)
	}
	return err
}
