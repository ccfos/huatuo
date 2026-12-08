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
	"os/signal"
	"path/filepath"

	"github.com/urfave/cli/v2"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/cmd/tcpshark/retransmit"
	serverpprof "github.com/ccfos/huatuo/internal/httpserver/pprof"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/tracingtool"
	"github.com/ccfos/huatuo/internal/version"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/tcp_retransmit.c -o $BPF_DIR/tcp_retransmit.o

const tcpSharkToolName = "tcpshark"

var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string
)

var onDemand = tracingtool.Command{
	Flags:  []string{cliFlagDuration, cliFlagFilter, cliFlagEnableTLP, cliFlagWithDropwatch, cliFlagDevice, cliFlagDeviceExcluded},
	Events: true,
	Defaults: func(c *cli.Context, d tracingtool.Deployment) []string {
		args := []string{
			"--mode", modeRetransmit, "--output", retransmit.OutputJSON,
			"--max-events-per-second", fmt.Sprint(d.Config.GetDefault("EventTracing.TCPRetransmit.MaxEventsPerSecond", 100)),
		}
		if c.Bool(cliFlagWithDropwatch) {
			return append(args, "--bpf-path-dir", d.BPFDir)
		}
		return append(args, "--bpf-path", filepath.Join(d.BPFDir, "tcp_retransmit.o"))
	},
}

func main() {
	log.SetOutput(os.Stderr)

	app := &cli.App{
		Name:      tcpSharkToolName,
		Usage:     "trace TCP events",
		Flags:     appFlags(),
		Before:    validateFlags,
		Writer:    os.Stdout,
		ErrWriter: os.Stderr,
	}
	versionInfo := version.Wire(app, version.Seed{
		Name:      tcpSharkToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})
	app.Action = func(c *cli.Context) (returnErr error) {
		options := resolveRunOptions(c, versionInfo.Version)
		if c.Bool(cliFlagEnablePProf) {
			server, err := serverpprof.StartDefault(c.Context)
			if err != nil {
				return err
			}
			defer func() {
				if err := server.Close(); err != nil {
					returnErr = errors.Join(returnErr, fmt.Errorf("close pprof server: %w", err))
				}
			}()
		}

		return mainAction(c.Context, &options)
	}

	ctx, stop := signal.NotifyContext(
		context.Background(),
		unix.SIGINT,
		unix.SIGTERM,
	)
	defer stop()

	if err := onDemand.Run(ctx, app, os.Args); err != nil {
		log.WithError(err).Error("run tcpshark")
		os.Exit(1)
	}
}
