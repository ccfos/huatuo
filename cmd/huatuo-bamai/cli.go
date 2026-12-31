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
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/cmd/huatuo-bamai/config"
	"github.com/ccfos/huatuo/internal/bpf"
	internalconfig "github.com/ccfos/huatuo/internal/config"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/version"
)

const (
	cliFlagConfig         = "config"
	cliFlagConfigDir      = "config-dir"
	cliFlagBPFObjDir      = "bpf-dir"
	cliFlagToolBinDir     = "tools-bin-dir"
	cliFlagRegion         = "region"
	cliFlagEnableCgroup   = "enable-cgroup"
	cliFlagDisableKubelet = "disable-kubelet"
	cliFlagDisableStorage = "disable-storage"
	cliFlagDisableTracing = "disable-tracing"
	cliFlagDryRun         = "dry-run"
	cliFlagProcfsPrefix   = "procfs-prefix"
)

// Options holds all CLI-derived configuration. Populated by FromContext
// during command startup so downstream code reads only from Options and stays
// decoupled from the urfave/cli framework.
type Options struct {
	ConfigFile     string
	ConfigDir      string
	BPFObjDir      string
	ToolBinDir     string
	Region         string
	EnableCgroup   bool
	DisableKubelet bool
	DisableStorage bool
	DisableTracing []string
	DryRun         bool
	ProcfsPrefix   string
	VersionInfo    version.Info
}

func buildCommand(seed version.Seed) *cli.App {
	opts := &Options{}
	app := cli.NewApp()
	app.Name = appName
	app.Usage = appUsage
	opts.AddFlags(app)
	opts.VersionInfo = version.Wire(app, seed)

	app.Action = func(ctx *cli.Context) (returnErr error) {
		if err := opts.FromContext(ctx); err != nil {
			return err
		}
		configPath := filepath.Join(opts.ConfigDir, opts.ConfigFile)
		if err := loadConfig(opts, configPath); err != nil {
			return err
		}
		finishLog, err := toolcli.ConfigureServiceLogging(ctx, config.Get().Log, configPath)
		if err != nil {
			return err
		}
		defer finishLog(&returnErr)

		source := "config file"
		if ctx.IsSet(toolcli.LogLevelFlagName) {
			source = "--log-level"
		}
		log.Infof("log level set to %q from %s", log.GetLevel(), source)
		if err := configureRuntime(opts); err != nil {
			return err
		}
		if ctx.NArg() > 0 {
			return fmt.Errorf("unexpected positional arguments: %v", ctx.Args().Slice())
		}
		return mainAction(opts)
	}

	return app
}

// AddFlags registers every CLI flag onto app.Flags.
func (o *Options) AddFlags(app *cli.App) {
	app.Flags = append(
		toolcli.LogFlags(),
		&cli.StringFlag{
			Name:  cliFlagConfig,
			Value: "huatuo-bamai.conf",
			Usage: "huatuo-bamai config file",
		},
		&cli.StringFlag{
			Name:  cliFlagConfigDir,
			Value: "conf",
			Usage: "huatuo config dir",
		},
		&cli.StringFlag{
			Name:  cliFlagBPFObjDir,
			Value: "bpf",
			Usage: "bpf obj dir",
		},
		&cli.StringFlag{
			Name:  cliFlagToolBinDir,
			Value: "bin",
			Usage: "tools bin dir",
		},
		&cli.StringFlag{
			Name:     cliFlagRegion,
			Required: true,
			Usage:    "the host and containers are in this region",
		},
		&cli.BoolFlag{
			Name:  cliFlagDisableKubelet,
			Value: false,
			Usage: "disable kubelet(testing only). Not recommended for production use.",
		},
		&cli.BoolFlag{
			Name:  cliFlagDisableStorage,
			Value: false,
			Usage: "disable storage backends(testing only). Not recommended for production use.",
		},
		&cli.BoolFlag{
			Name:  cliFlagEnableCgroup,
			Usage: "enable self cgroup resource limit",
		},
		&cli.StringSliceFlag{
			Name:  cliFlagDisableTracing,
			Usage: "disable modules in addition to BlackList; ignored when EnabledModules is nonempty",
		},
		&cli.BoolFlag{
			Name:  cliFlagDryRun,
			Usage: "for loading tests, exit gracefully",
		},
		&cli.StringFlag{
			Name:  cliFlagProcfsPrefix,
			Usage: "procfs prefix for default mountpoint e.g. /proc /sys and /dev",
		},
	)
}

// FromContext copies parsed flag values from urfave/cli into Options.
func (o *Options) FromContext(ctx *cli.Context) error {
	o.ConfigFile = ctx.String(cliFlagConfig)
	o.Region = ctx.String(cliFlagRegion)
	o.DisableKubelet = ctx.Bool(cliFlagDisableKubelet)
	o.DisableStorage = ctx.Bool(cliFlagDisableStorage)
	o.EnableCgroup = ctx.Bool(cliFlagEnableCgroup)
	o.DisableTracing = ctx.StringSlice(cliFlagDisableTracing)
	o.DryRun = ctx.Bool(cliFlagDryRun)
	o.ProcfsPrefix = ctx.String(cliFlagProcfsPrefix)

	var err error
	if o.ConfigDir, err = resolveOptionDir(ctx, cliFlagConfigDir); err != nil {
		return err
	}
	if o.BPFObjDir, err = resolveOptionDir(ctx, cliFlagBPFObjDir); err != nil {
		return err
	}
	if o.ToolBinDir, err = resolveOptionDir(ctx, cliFlagToolBinDir); err != nil {
		return err
	}

	return nil
}

// resolveOptionDir returns an absolute directory path for a path-like flag.
// Absolute values and explicitly-set relative values are returned as-is;
// unset defaults are anchored to the binary's parent dir to preserve the
// original layout-relative resolution.
func resolveOptionDir(ctx *cli.Context, name string) (string, error) {
	dir := ctx.String(name)
	if filepath.IsAbs(dir) {
		return dir, nil
	}

	if ctx.IsSet(name) {
		return dir, nil
	}

	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve %s dir: %w", name, err)
	}

	return filepath.Join(filepath.Dir(executable), "../", dir), nil
}

func loadConfig(opts *Options, configPath string) error {
	bpf.DefaultObjDir = opts.BPFObjDir
	internalconfig.CoreBinDir = opts.ToolBinDir

	if err := config.Load(configPath, config.Options{
		DisableStorage: opts.DisableStorage,
	}); err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	return nil
}

func configureRuntime(opts *Options) error {
	if len(opts.DisableTracing) > 0 {
		bl := config.Get().BlackList
		merged := make([]string, 0, len(bl)+len(opts.DisableTracing))
		merged = append(merged, bl...)
		merged = append(merged, opts.DisableTracing...)
		if err := config.Update(map[string]any{"BlackList": merged}); err != nil {
			return err
		}
		log.Infof("merged tracer blacklist from CLI: %v", config.Get().BlackList)
	}

	if names := config.Get().EnabledModules; len(names) > 0 {
		names = slices.Clone(names)
		slices.Sort(names)
		log.WithField("modules", slices.Compact(names)).Warn(
			"EnabledModules is for functional testing only; BlackList and --disable-tracing are ignored; not recommended for production",
		)
	}

	if opts.ProcfsPrefix != "" {
		procfs.RootPrefix(opts.ProcfsPrefix)
	}

	log.Debugf("resolved dirs: %s=%q %s=%q %s=%q",
		cliFlagBPFObjDir, bpf.DefaultObjDir,
		cliFlagToolBinDir, internalconfig.CoreBinDir,
		cliFlagConfigDir, opts.ConfigDir)

	return nil
}
