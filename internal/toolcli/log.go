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

package toolcli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/filerotate"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

const (
	LogLevelFlagName = "log-level"
	LogFileFlagName  = "log-file"
	LogSizeFlagName  = "log-size"
)

func LogFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: LogLevelFlagName, Value: log.DefaultLevel, Usage: "diagnostic logging level (trace, debug, info, warn, error)"},
		&cli.StringFlag{Name: LogFileFlagName, Usage: "append diagnostic logs to a file, or use stderr"},
		&cli.IntFlag{Name: LogSizeFlagName, Value: log.DefaultRotationSizeMiB, Usage: "log file rotation size in MiB (0 disables rotation)"},
	}
}

// ConfigureLogging applies CLI overrides and protects input files from log writes
// and archive cleanup. The caller closes the log after its workers and result writers stop.
func ConfigureLogging(ctx *cli.Context, base log.Config, defaultLogWriter io.Writer, result *OutputOptions, protectedPaths ...string) (func() error, error) {
	base, err := logConfigFromFlags(ctx, base)
	if err != nil {
		return nil, err
	}
	return applyLogConfig(ctx, base, defaultLogWriter, result, protectedPaths...)
}

// ConfigureServiceLogging records the service's exit error before closing its log.
// The caller defers finish(&err) with its named return error.
func ConfigureServiceLogging(ctx *cli.Context, base log.Config, configPath string) (finish func(*error), err error) {
	cfg, err := logConfigFromFlags(ctx, base)
	if err != nil {
		return nil, err
	}
	closeLog, err := applyLogConfig(ctx, cfg, ctx.App.Writer, nil, configPath)
	if err != nil {
		return nil, err
	}
	return func(runErr *error) {
		// main already reports the returned error to stderr.
		if *runErr != nil && !output.IsStderr(cfg.File) {
			log.WithError(*runErr).Error(ctx.App.Name + " exited")
		}
		if err := closeLog(); err != nil {
			*runErr = errors.Join(*runErr, err)
		}
	}, nil
}

func applyLogConfig(ctx *cli.Context, base log.Config, defaultLogWriter io.Writer, result *OutputOptions, protectedPaths ...string) (func() error, error) {
	writer := defaultLogWriter
	closeLog := func() error { return nil }
	if base.File == "" || output.IsStderr(base.File) {
		if base.File != "" {
			writer = ctx.App.ErrWriter
		}
		if result != nil && result.Format != output.Stream {
			check, err := stderrOutputCheck(writer, result.Path)
			if err != nil {
				return nil, err
			}
			result.CheckFile = check
		}
	} else {
		var path string
		if result != nil {
			path = result.Path
		}
		if err := CheckOutputPaths(path, base.File); err != nil {
			return nil, err
		}
		var files OutputFiles
		diagnostic := &OutputFile{Path: base.File}
		target := &OutputFile{Path: path}
		others := []*OutputFile{target, {Path: output.Stdout}}
		for _, input := range protectedPaths {
			info, err := os.Stat(input)
			if err != nil {
				return nil, fmt.Errorf("inspect protected input %q: %w", input, err)
			}
			// An input named "-" or "stdout" is a filesystem path, not a stream alias.
			if input == "-" || input == output.Stdout {
				input = "./" + input
			}
			others = append(others, &OutputFile{Path: input, info: info})
		}
		file, err := filerotate.OpenLog(base.File, base.RotationSizeMiB, files.Check(diagnostic, others...), files.Check(nil, others...))
		if err != nil {
			return nil, err
		}
		if result != nil && result.Format != output.Stream {
			result.CheckFile = files.Check(target, diagnostic)
		}
		writer = file
		closeLog = func() error {
			log.SetOutput(defaultLogWriter)
			return file.Close()
		}
	}
	log.SetOutput(writer)
	log.SetLevel(base.Level)
	return closeLog, nil
}

func logConfigFromFlags(ctx *cli.Context, base log.Config) (log.Config, error) {
	if ctx.IsSet(LogLevelFlagName) {
		base.Level = ctx.String(LogLevelFlagName)
		switch base.Level {
		case "trace", "debug", "info", "warn", "error":
		default:
			return base, fmt.Errorf("invalid --log-level %q: expected trace, debug, info, warn or error", base.Level)
		}
	}
	if ctx.IsSet(LogFileFlagName) {
		base.File = ctx.String(LogFileFlagName)
		if base.File == "" {
			return base, errors.New("--log-file must be a file path or stderr")
		}
	}
	if output.IsStdout(base.File) {
		return base, errors.New("log destination must be a file path or stderr")
	}
	if ctx.IsSet(LogSizeFlagName) {
		base.RotationSizeMiB = ctx.Int(LogSizeFlagName)
		if err := log.ValidateRotationSize(base.RotationSizeMiB); err != nil {
			return base, fmt.Errorf("--log-size: %w", err)
		}
		if base.File == "" || output.IsStderr(base.File) {
			return base, errors.New("--log-size applies only when the log destination is a file")
		}
	}

	return base, nil
}

// Compare the opened stderr descriptor so renames and hard links cannot hide a conflict.
func stderrOutputCheck(writer io.Writer, path string) (localfile.FileCheck, error) {
	file, ok := writer.(*os.File)
	if !ok {
		return nil, nil
	}
	diagnostic, err := file.Stat()
	if errors.Is(err, syscall.EBADF) || errors.Is(err, os.ErrClosed) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect stderr: %w", err)
	}
	if !diagnostic.Mode().IsRegular() {
		return nil, nil
	}

	check := func(name string, info os.FileInfo) error {
		if os.SameFile(info, diagnostic) {
			return fmt.Errorf("output path %q and stderr refer to the same destination", name)
		}
		return nil
	}

	var info os.FileInfo
	if output.IsStdout(path) {
		info, err = os.Stdout.Stat()
	} else {
		info, err = os.Stat(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return check, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect output path %q: %w", path, err)
	}
	if err := check(path, info); err != nil {
		return nil, err
	}

	return check, nil
}
