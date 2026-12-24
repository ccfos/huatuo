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
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/bpf"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/version"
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
	app.Before = func(c *cli.Context) error {
		if err := validateFlags(c); err != nil {
			return err
		}

		// Silence cli library logs so they don't interleave with the
		// tool's own json/text output.
		log.SetOutput(io.Discard)

		return nil
	}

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
	cfg, filters, err := loadConfig(c)
	if err != nil {
		return err
	}

	profileOptions, err := loadIOProfileOptions(c)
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

	blockDevice, err := requestPartIsBlockDevice()
	if err != nil {
		return err
	}
	filters[bpfRequestPartBlockDevice] = blockDevice

	client, err := openToolstream(c)
	if err != nil {
		return err
	}

	if client != nil {
		// Also cover setup failures before report finalization owns the connection.
		defer client.Close()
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
		bpfPath: c.String(cliFlagBpfPath),
		filters: filters,
	}
	if client == nil {
		session.local = newWriter(ctx, c.String(cliFlagOutput), nil)
	}

	session.options.output.Duration = time.Duration(cfg.durationSecond) * time.Second
	session.options.output.Signals = signals
	err = profile.Run(ctx, session.options.output, session.profiler())
	if err != nil && ctx.Err() != nil {
		// Cancellation during finalization is not an optional output failure.
		return errors.Join(err, session.writeErr)
	}

	if client != nil {
		err = session.finishRemote(err)
		return writeToolstreamReport(ctx, client, session.diagnostics, err)
	}

	return session.finishLocal(os.Stderr, err)
}

func (s *traceSession) finishLocal(stderr io.Writer, err error) error {
	if d := s.diagnostics; d != nil {
		if d.IOProfileError != "" {
			fmt.Fprintf(stderr, "%s: IO profile error: %s\n", iotracingToolName, d.IOProfileError)
		}
		if err != nil {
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
) error {
	outputCtx := context.WithoutCancel(ctx)

	writeErr := writeReport(newWriter(outputCtx, "", client), result, traceErr)
	endErr := client.Send(outputCtx, nil, toolstream.SendOptions{End: true})
	if endErr != nil && errors.Is(writeErr, endErr) {
		endErr = nil
	}
	if endErr != nil {
		endErr = fmt.Errorf("finish output: %w", endErr)
	}

	return errors.Join(writeErr, endErr, client.Close())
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

// openToolstream returns a connected client when --output-storage is set.
// The caller owns the connection and sends End during report finalization.
func openToolstream(c *cli.Context) (*toolstream.Client, error) {
	path := c.String(cliFlagOutputStorage)
	if path == "" {
		return nil, nil
	}

	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    path,
		ServiceName: types.TracerNameIOTracing,
		Version:     versionInfo.Version,
		TaskID:      c.String(cliFlagTaskID),
	})
	if err != nil {
		return nil, fmt.Errorf("--output-storage: %w", err)
	}

	return client, nil
}
