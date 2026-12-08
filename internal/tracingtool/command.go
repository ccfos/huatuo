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

// Package tracingtool adapts standalone diagnostic tools for on-demand tracing.
package tracingtool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/pelletier/go-toml"
	"github.com/urfave/cli/v2"
)

// Linked only into the managed entry points installed under bin/tracing.
var managed string

// Command declares the CLI flags safe for a remote caller and node-owned defaults.
type Command struct {
	Flags    []string
	Defaults func(*cli.Context, Deployment) []string
	Events   bool // Frames NDJSON stdout lines as a single JSON array.
}

// Deployment contains trusted node settings injected by huatuo-bamai.
type Deployment struct {
	BPFDir     string
	ConfigFile string
	Config     *toml.Tree
}

// Run uses the original CLI locally and the restricted flag set for managed builds.
func (cmd Command) Run(ctx context.Context, app *cli.App, argv []string) error {
	if managed == "" {
		return app.RunContext(ctx, argv)
	}
	return cmd.RunManaged(ctx, app, argv)
}

// RunManaged exposes only cmd.Flags to remote argv and populates private flags from node defaults.
func (cmd Command) RunManaged(ctx context.Context, app *cli.App, argv []string) error {
	local := flag.NewFlagSet(app.Name, flag.ContinueOnError)
	local.SetOutput(io.Discard)
	original := app.Flags
	app.Flags = nil
	for _, f := range original {
		if slices.Contains(cmd.Flags, f.Names()[0]) {
			app.Flags = append(app.Flags, f)
		} else if err := f.Apply(local); err != nil {
			return err
		}
	}
	before, action := app.Before, app.Action
	app.HideHelp, app.HideVersion, app.Before = true, true, nil
	app.OnUsageError = func(_ *cli.Context, err error, _ bool) error { return err }
	app.Action = func(public *cli.Context) error { return cmd.invoke(public, local, before, action) }
	return app.RunContext(ctx, argv)
}

func (cmd Command) invoke(public *cli.Context, local *flag.FlagSet, before cli.BeforeFunc, action cli.ActionFunc) error {
	if public.NArg() != 0 {
		return fmt.Errorf("unexpected tracing arguments: %q", public.Args().Slice())
	}
	if !public.IsSet("duration") {
		if err := public.Set("duration", "5"); err != nil {
			return err
		}
	}
	seconds, err := strconv.ParseUint(public.String("duration"), 10, 64)
	if err != nil || seconds == 0 || seconds > uint64(math.MaxInt64/int64(time.Second)) {
		return errors.New("--duration must be a positive number of seconds representable by time.Duration")
	}
	d := Deployment{BPFDir: os.Getenv("HUATUO_BPF_DIR"), ConfigFile: os.Getenv("HUATUO_CONFIG_FILE")}
	if !filepath.IsAbs(d.BPFDir) || !filepath.IsAbs(d.ConfigFile) {
		return errors.New("HUATUO_BPF_DIR and HUATUO_CONFIG_FILE must be absolute paths")
	}
	if d.Config, err = toml.LoadFile(d.ConfigFile); err != nil {
		return fmt.Errorf("load tracing config: %w", err)
	}
	if err := local.Parse(cmd.Defaults(public, d)); err != nil {
		return err
	}
	invocation := cli.NewContext(public.App, local, public)
	if before != nil {
		if err := before(invocation); err != nil {
			return err
		}
	}
	if !cmd.Events {
		return action(invocation)
	}
	return writeEvents(invocation, action)
}

// writeEvents captures both App.Writer and os.Stdout so tools writing directly
// to stdout (e.g. irqtracing) also emit a single valid JSON array.
func writeEvents(ctx *cli.Context, action cli.ActionFunc) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	origStdout, origWriter := os.Stdout, ctx.App.Writer
	out := origWriter
	if out == nil {
		out = origStdout
	}
	os.Stdout, ctx.App.Writer = pw, pw
	done := make(chan error, 1)
	go func() {
		defer pr.Close()
		br, bw, sep := bufio.NewReader(pr), bufio.NewWriter(out), byte('[')
		var werr error
		for werr == nil {
			line, rerr := br.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 {
				werr = bw.WriteByte(sep)
				if werr == nil {
					_, werr = bw.Write(line)
				}
				sep = ','
			}
			if rerr == io.EOF {
				break
			}
			if werr == nil {
				werr = rerr
			}
		}
		if werr == nil && sep == '[' {
			werr = bw.WriteByte('[')
		}
		if werr == nil {
			_, werr = bw.WriteString("]\n")
		}
		done <- errors.Join(werr, bw.Flush())
	}()
	runErr := action(ctx)
	os.Stdout, ctx.App.Writer = origStdout, origWriter
	closeErr, frameErr := pw.Close(), <-done
	if runErr != nil {
		return runErr
	}
	return errors.Join(closeErr, frameErr)
}
