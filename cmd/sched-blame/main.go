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
	"syscall"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/bpf"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/version"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	schedBlameToolName = "sched-blame"
	flagPprofAddr      = "pprof-addr"
)

// Populated by the shared Makefile's linker flags.
var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string
)

func newApp() *cli.App {
	app := cli.NewApp()
	app.DisableSliceFlagSeparator = true
	app.Name = schedBlameToolName
	app.Usage = "Report CPU contention anomalies (text, JSON, stream) or every sample window (CSV)"
	app.Before = toolcli.ValidateRootArgs
	app.Action = mainAction
	app.Flags = append(
		toolcli.OutputFlags(schedOutput),
		toolcli.TracerTypeFlag(),
		toolcli.TracerStartedTimestampFlag(),
		toolcli.TracerTaskIDFlag(),
		&cli.Int64Flag{
			Name:  "duration",
			Usage: "stop after this many seconds; zero runs until stopped",
		},
		toolcli.BPFPathFlag(), toolcli.BPFPathDirFlag(),
		&cli.StringFlag{
			Name:  flagPprofAddr,
			Usage: "serve Go runtime profiles at this address, for example 127.0.0.1:6060",
		},
	)
	app.Flags = append(app.Flags, engineFlags(schedblame.DefaultConfig())...)
	version.Wire(app, version.Seed{
		Name:      schedBlameToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})
	return app
}

func main() {
	log.SetOutput(os.Stderr)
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
	out, err := toolcli.ParseOutput(cliCtx, schedOutput)
	if err != nil {
		return err
	}
	cfg, err := parseConfig(cliCtx)
	if err != nil {
		return err
	}
	closeLog, err := toolcli.ConfigureLogging(cliCtx, log.DefaultConfig(), cliCtx.App.ErrWriter, &out)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeLog(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	signalCtx, stop := signal.NotifyContext(cliCtx.Context,
		syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx := signalCtx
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

	opts := schedblame.Options{Config: cfg, BPFPath: toolcli.BPFObjectPath(cliCtx, "sched_blame.o")}
	if out.Format == output.Stream {
		id, err := toolcli.TaskIDForStream(tracerType, cliCtx.String(toolcli.TracerTaskIDFlagName))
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

		stream, err := toolstream.NewClient(&toolstream.ClientOptions{
			SockPath:    out.Path,
			ServiceName: tracingdomain.StoreServiceName,
			SyncMode:    out.SyncMode,
			ToolName:    schedBlameToolName,
			ID:          id,
			Version:     "1",
			SendTimeout: 30 * time.Second,
			Metadata:    metadata,
		})
		if err != nil {
			return err
		}
		defer func() {
			returnErr = finishStream(signalCtx, stream, out.SyncMode, returnErr)
		}()
		opts.WriteObservation = func(ctx context.Context, event *schedblame.Observation) error {
			return stream.Send(ctx, event, toolstream.SendOptions{})
		}
	} else if out.Format == output.CSV {
		file, writer, err := schedblame.OpenCSV(out.Path, cliCtx.App.Writer, out.CheckFile)
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, file.Close()) }()
		opts.WriteIntervals = writer.Write
	} else {
		w, closeOutput, err := out.OpenLocal(cliCtx.App.Writer, schedBlameToolName, localfile.Append)
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, closeOutput()) }()
		opts.WriteObservation = localEventWriter(w, out.Format)
	}

	bpf.DefaultObjDir = cliCtx.String(toolcli.BPFPathDirFlagName)
	if err := bpf.Init(&bpf.Option{}); err != nil {
		return fmt.Errorf("initialize BPF: %w", err)
	}
	defer bpf.Shutdown()
	opts.Initial, err = selectGroups(ctx, cliCtx)
	if err != nil {
		return err
	}
	err = schedblame.Run(ctx, &opts)
	if ctx.Err() != nil && (err == types.ErrExitByCancelCtx || err == ctx.Err()) { //nolint:errorlint // Joined collection failures must propagate.
		if ctx.Err() != context.DeadlineExceeded || signalCtx.Err() != nil {
			if out.SyncMode == toolstream.SyncModeSync {
				return ctx.Err()
			}
			return nil
		}
		err = nil
	}
	return err
}

func finishStream(ctx context.Context, stream *toolstream.Client, mode toolstream.SyncMode, captureErr error) error {
	if mode == toolstream.SyncModeAsync {
		// Allow the final End after a signal, bounded by the client's send timeout.
		ctx = context.WithoutCancel(ctx)
	} else if captureErr == nil {
		captureErr = ctx.Err()
	}
	endErr := toolcli.EndOutput(ctx, stream, mode, captureErr)
	return errors.Join(captureErr, endErr, stream.Close())
}
