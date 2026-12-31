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
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/log"
	profcli "github.com/ccfos/huatuo/internal/profiling/cli"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/version"
)

const profilerToolName = "profiler"

// Set by Makefile via -ldflags -X. Must live in package main; an empty
// value falls back to version.Devel via version.Resolve.
var (
	AppVersion   string
	AppGitCommit string
	AppBuildTime string
)

func main() {
	log.SetOutput(os.Stderr)
	signalLog := &bytes.Buffer{}
	app := &cli.App{
		Name:          profilerToolName,
		Usage:         "Sample CPU and memory profiles for a process or container, with eBPF-based userland and Linux kernel stack collection",
		AllowExtFlags: true,
		Flags:         appFlags(),
		Action: func(cliCtx *cli.Context) (returnErr error) {
			if cliCtx.IsSet(profcli.TUIOpenFlagName) {
				return profcli.RunTUIOpen(cliCtx)
			}

			out, err := toolcli.ParseOutput(cliCtx, toolcli.ProfileOutput)
			if err != nil {
				return err
			}
			closeLog, err := runBefore(cliCtx, &out)
			if err != nil {
				return err
			}
			defer func() {
				if err := closeLog(); err != nil {
					returnErr = errors.Join(returnErr, err)
				}
			}()
			return runAction(cliCtx, signalLog, out)
		},
	}

	version.Wire(app, version.Seed{
		Name:      profilerToolName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})

	if err := app.Run(os.Args); err != nil {
		if signalLog.Len() > 0 {
			fmt.Fprint(os.Stderr, signalLog.String())
		}

		if errors.Is(err, bpf.ErrHardwarePMUUnavailable) {
			fmt.Fprintln(os.Stderr, "Error: hardware_pmu_unavailable:", err)
		} else {
			fmt.Fprintln(os.Stderr, "Error:", err)
		}
		os.Exit(1)
	}
}
