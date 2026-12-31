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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/blockio"
	"github.com/ccfos/huatuo/internal/bpf"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/version"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/iotracing.c -o $BPF_DIR/iotracing.o

const iotracingToolName = "iotracing"

// Set by Makefile via -ldflags -X. Must live in package main; an empty
// value falls back to version.Devel via version.Resolve.
var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string

	// versionInfo is the resolved build identity, populated in main and
	// consumed by mainAction (toolstream).
	versionInfo version.Info
)

// ioConfig is the validated, typed view of CLI flags consumed by the
// trace pipeline.
type ioConfig struct {
	kernelLineMode     symbol.KernelLineMode
	durationSecond     uint64
	scheduleThreshold  uint64 // ms
	maxFilesPerProcess uint64
	maxProcess         uint64
	maxStack           uint64
}

func main() {
	app := cli.NewApp()
	app.Name = iotracingToolName
	app.Usage = "eBPF tracer for Linux block I/O latency, with per-process and per-file attribution"
	app.Action = mainAction
	app.Flags = appFlags()
	app.Before = validateFlags
	versionInfo = version.Wire(app, version.Seed{
		Name:      iotracingToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})

	if err := app.Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", iotracingToolName, err)
		os.Exit(1)
	}
}

func mainAction(c *cli.Context) (returnErr error) {
	out, err := toolcli.ParseOutput(c, toolcli.EventOutput)
	if err != nil {
		return err
	}
	if c.String(toolcli.TracerTaskIDFlagName) != "" && out.Format != output.Stream {
		return errors.New("--tracer-task-id requires --output-format stream")
	}
	tracerType := c.String(toolcli.TracerTypeFlagName)
	tracerStartedUnixNano, err := toolcli.ResolveTracerStartedUnixNano(c, tracerType)
	if err != nil {
		return err
	}
	cfg, filters, err := loadConfig(c)
	if err != nil {
		return err
	}

	closeLog, err := toolcli.ConfigureLogging(c, log.DefaultConfig(), c.App.ErrWriter, &out)
	if err != nil {
		return err
	}
	defer func() {
		if err := closeLog(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()

	profileOptions, err := loadIOProfileOptions(c, out)
	if err != nil {
		return err
	}

	ctx, signals, stopSignals := profile.SubscribeRunSignals(c.Context, nil)
	defer stopSignals()

	if c.Bool(cliFlagEnablePProf) {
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

	blockDevice, err := blockio.RequestPartUsesBlockDevice()
	if err != nil {
		return err
	}
	filters[bpfRequestPartBlockDevice] = blockDevice

	client, err := openToolstream(out, profileOptions.output.ID, tracingdomain.StreamMetadata{
		TracerType:            tracerType,
		TracerStartedUnixNano: tracerStartedUnixNano,
	})
	if err != nil {
		return err
	}

	if client != nil {
		defer func() { returnErr = errors.Join(returnErr, client.Close()) }()
	}

	if err := bpf.Init(&bpf.Option{
		KeepaliveTimeout: int(cfg.durationSecond),
	}); err != nil {
		return fmt.Errorf("init bpf: %w", err)
	}
	defer bpf.Shutdown()

	session := traceSession{
		cfg:     cfg,
		options: profileOptions,
		bpfPath: toolcli.BPFObjectPath(c, "iotracing.o"),
		filters: filters,
	}
	if client == nil {
		session.writeLocal = func(snapshot *types.IOTracingSnapshot) error {
			w, closeOutput, err := out.OpenLocal(c.App.Writer, iotracingToolName, localfile.Replace)
			if err != nil {
				return err
			}
			var sink writer = &textWriter{w: w}
			if out.Format == output.JSON {
				sink = &jsonWriter{w: w}
			}
			return errors.Join(writeReport(sink, snapshot, nil), closeOutput())
		}
	}

	session.options.output.TracerStartedUnixNano = tracerStartedUnixNano
	session.options.output.Duration = time.Duration(cfg.durationSecond) * time.Second
	session.options.output.Signals = signals
	err = profile.Run(ctx, &session.options.output, session.profiler())
	if err != nil && ctx.Err() != nil {
		// Cancellation during finalization is not an optional output failure.
		return errors.Join(err, session.writeErr)
	}

	if client != nil {
		if !session.options.isProfileDisabled {
			err = session.finishRemote(err)
		}

		return writeToolstreamReport(
			ctx,
			client,
			session.diagnostics,
			err,
			out.SyncMode,
		)
	}

	return session.finishLocal(c.App.ErrWriter, err)
}

func (s *traceSession) finishLocal(stderr io.Writer, err error) error {
	if d := s.diagnostics; d != nil {
		if d.IOProfileError != "" {
			fmt.Fprintf(stderr, "%s: IO profile error: %s\n", iotracingToolName, d.IOProfileError)
		}
		if err != nil && s.stopErr == nil && !s.options.isProfileDisabled {
			fmt.Fprintf(stderr, "%s: IO profile error: %v\n", iotracingToolName, err)
			err = nil
		}
	}
	return errors.Join(err, s.writeErr)
}

func writeToolstreamReport(
	ctx context.Context,
	client *toolstream.Client,
	result *types.IOTracingSnapshot,
	traceErr error,
	syncMode toolstream.SyncMode,
) error {
	outputCtx := context.WithoutCancel(ctx)

	writeErr := writeReport(&socketWriter{
		client:    client,
		outputCtx: outputCtx,
	}, result, traceErr)
	endErr := toolcli.EndOutput(outputCtx, client, syncMode, writeErr)
	if endErr != nil && errors.Is(writeErr, endErr) {
		endErr = nil
	}
	if endErr != nil {
		endErr = fmt.Errorf("finish output: %w", endErr)
	}

	return errors.Join(writeErr, endErr)
}

// Preserve a captured report alongside any independent collection failure.
func writeReport(sink writer, result *types.IOTracingSnapshot, traceErr error) error {
	if result == nil {
		return traceErr
	}

	writeErr := sink.Write(result)
	if writeErr != nil {
		writeErr = fmt.Errorf("write output: %w", writeErr)
	}

	return errors.Join(traceErr, writeErr)
}

// openToolstream returns a connected client when stream output is set.
// The caller owns the connection and sends End during report finalization.
func openToolstream(
	out toolcli.OutputOptions,
	taskID string,
	streamMetadata tracingdomain.StreamMetadata,
) (*toolstream.Client, error) {
	if out.Format != output.Stream {
		return nil, nil
	}

	metadata, err := json.Marshal(streamMetadata)
	if err != nil {
		return nil, fmt.Errorf("encode tracing stream metadata: %w", err)
	}
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    out.Path,
		ServiceName: tracingdomain.StoreServiceName,
		SyncMode:    out.SyncMode,
		ToolName:    iotracingToolName,
		Version:     versionInfo.Version,
		ID:          taskID,
		Metadata:    metadata,
	})
	if err != nil {
		return nil, fmt.Errorf("stream output: %w", err)
	}

	return client, nil
}
