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
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/filerotate"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

const (
	profilerLogPrefix = "profiler"
	loggingCloserKey  = "profiler-logging-closer"
)

// prefixFormatter prefixes each log line with "[profiler]" so the CLI output is
// distinguishable from any daemon logs that share the same stream.
type prefixFormatter struct {
	prefix    string
	formatter logrus.Formatter
}

func (f *prefixFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	entry.Message = fmt.Sprintf("[%s] %s", f.prefix, entry.Message)
	return f.formatter.Format(entry)
}

type loggingOptions struct {
	checkFile    localfile.FileCheck
	checkArchive localfile.FileCheck
	verbose      bool
	level        string
	file         string
	size         int
}

// Compare the opened stderr descriptor so renames and hard links cannot hide a conflict.
func stderrOutputCheck(path string) (localfile.FileCheck, error) {
	diagnostic, err := os.Stderr.Stat()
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

// setupLogging configures the logger for the profiler CLI and returns the file
// closer so buffered resources are released before the process exits.
func setupLogging(opts loggingOptions) (io.Closer, error) {
	if opts.verbose {
		opts.level = "debug"
	}

	log.SetFormatter(&prefixFormatter{
		prefix: profilerLogPrefix,
		formatter: &logrus.TextFormatter{
			DisableColors:   true,
			ForceQuote:      true,
			FullTimestamp:   true,
			TimestampFormat: timeutil.Layout,
			DisableSorting:  false,
		},
	})

	switch opts.level {
	case "trace", "debug", "info", "warn", "error":
		log.SetLevel(opts.level)
	default:
		return nil, fmt.Errorf("invalid --log-level %q; allowed: trace, debug, info, warn, error", opts.level)
	}

	if opts.size < 0 {
		return nil, fmt.Errorf("--log-size must be at least 0 MB")
	}

	if output.IsStderr(opts.file) {
		log.SetOutput(os.Stderr)
		return nil, nil
	}

	if opts.file == "" || output.IsStdout(opts.file) {
		return nil, fmt.Errorf("--log-file must be a file path or stderr")
	}

	writer, err := filerotate.OpenLog(opts.file, opts.size, opts.checkFile, opts.checkArchive)
	if err != nil {
		return nil, err
	}
	log.SetOutput(writer)
	return writer, nil
}

func closeLogging(ctx *cli.Context) error {
	if ctx.App.Metadata == nil {
		return nil
	}
	closer, ok := ctx.App.Metadata[loggingCloserKey].(io.Closer)
	if !ok {
		return nil
	}
	if err := closer.Close(); err != nil {
		return fmt.Errorf("close log file: %w", err)
	}
	delete(ctx.App.Metadata, loggingCloserKey)
	return nil
}
