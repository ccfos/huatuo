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
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/internal/log"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

func TestValidateLoggingOptions(t *testing.T) {
	tests := []struct {
		name       string
		opts       loggingOptions
		logSizeSet bool
		wantError  string
	}{
		{
			name: "defaults",
			opts: loggingOptions{level: "error", file: "stderr", size: 100},
		},
		{
			name:       "unlimited file",
			opts:       loggingOptions{level: "info", file: "/tmp/profiler.log", size: 0},
			logSizeSet: true,
		},
		{
			name: "verbose overrides level",
			opts: loggingOptions{verbose: true, level: "invalid", file: "stderr", size: 100},
		},
		{
			name:      "invalid level",
			opts:      loggingOptions{level: "fatal", file: "stderr", size: 100},
			wantError: `invalid --log-level "fatal"; allowed: trace, debug, info, warn, error`,
		},
		{
			name:      "empty file",
			opts:      loggingOptions{level: "info", file: "", size: 100},
			wantError: "--log-file must be a file path or stderr",
		},
		{
			name:       "negative size",
			opts:       loggingOptions{level: "info", file: "/tmp/profiler.log", size: -1},
			logSizeSet: true,
			wantError:  "--log-size must be at least 0 MB",
		},
		{
			name:       "explicit size with stderr",
			opts:       loggingOptions{level: "info", file: "stderr", size: 1},
			logSizeSet: true,
			wantError:  "--log-size applies only when --log-file is a file path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateLoggingOptions(tt.opts, tt.logSizeSet)
			if tt.wantError != "" {
				require.EqualError(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLoggingFlagDefaults(t *testing.T) {
	ctx := newValidationCLIContext(t)
	require.Equal(t, "error", ctx.String("log-level"))
	require.Equal(t, "stderr", ctx.String("log-file"))
	require.Equal(t, 100, ctx.Int("log-size"))
}

func TestSetupLoggingWritesFileWithoutRotation(t *testing.T) {
	log.SetOutput(io.Discard)
	log.SetLevel("info")
	t.Cleanup(func() {
		log.SetOutput(io.Discard)
		log.SetLevel("info")
	})

	path := filepath.Join(t.TempDir(), "profiler.log")
	closer, err := setupLogging(loggingOptions{
		verbose: true,
		level:   "info",
		file:    path,
		size:    0,
	})
	require.NoError(t, err)
	require.NotNil(t, closer)

	log.Debug("unlimited log ", strings.Repeat("x", 1024*1024+1))
	require.NoError(t, closer.Close())

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), "[profiler] unlimited log")
	files, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, files, 1)
}

func TestSetupLoggingConfiguresLevels(t *testing.T) {
	t.Cleanup(func() {
		log.SetOutput(io.Discard)
		log.SetLevel("info")
	})

	for _, level := range []string{"trace", "debug", "info", "warn", "error"} {
		t.Run(level, func(t *testing.T) {
			closer, err := setupLogging(loggingOptions{
				level: level,
				file:  "stderr",
				size:  100,
			})
			require.NoError(t, err)
			require.Nil(t, closer)
			want, err := logrus.ParseLevel(level)
			require.NoError(t, err)
			require.Equal(t, want, log.GetLevel())
		})
	}
}

func TestSetupLoggingRejectsUnwritablePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "profiler.log")
	closer, err := setupLogging(loggingOptions{
		level: "info",
		file:  path,
		size:  100,
	})
	require.Nil(t, closer)
	require.ErrorContains(t, err, "open log file")
}

func TestOutputPathsRejectFileAliases(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, alias))
	path := filepath.Join(dir, "profile")
	require.ErrorContains(t, toolcli.CheckOutputPaths(path, filepath.Join(alias, "profile")), "same destination")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "child"), 0o750))
	childLink := filepath.Join(t.TempDir(), "child-link")
	require.NoError(t, os.Symlink(filepath.Join(dir, "child"), childLink))
	// The kernel follows child-link before moving to its parent.
	throughParent := childLink + "/../profile"
	require.ErrorContains(t, toolcli.CheckOutputPaths(path, throughParent), "same destination")
	t.Chdir(filepath.Dir(childLink))
	require.ErrorContains(t, toolcli.CheckOutputPaths("child-link/../profile", path), "same destination")
	require.NoError(t, toolcli.CheckOutputPaths("child-link/../profile", "profile"))
	require.NoError(t, os.WriteFile(path, []byte("old result"), 0o600))
	link := filepath.Join(dir, "other")
	require.NoError(t, os.Link(path, link))
	require.ErrorContains(t, toolcli.CheckOutputPaths(link, path), "same destination")
	require.ErrorContains(t, toolcli.CheckOutputPaths(link, childLink+"/../new/../profile"), "same destination")
	require.NoError(t, toolcli.CheckOutputPaths(path, filepath.Join(dir, "log")))
	require.ErrorContains(t, validateLoggingOptions(loggingOptions{level: "info", file: "stdout"}, false), "file path or stderr")
}

func TestOutputFileIdentityAfterLogSetup(t *testing.T) {
	for _, tt := range []struct {
		name     string
		rotate   bool
		retarget bool
		atomic   bool
	}{
		{name: "opened log after rename"},
		{name: "log at new inode after rotation", rotate: true, retarget: true},
		{name: "atomic publication", atomic: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path, diagnostic := filepath.Join(dir, "profile"), filepath.Join(dir, "log")
			original := filepath.Join(dir, "original")
			require.NoError(t, os.WriteFile(original, []byte("original profile"), 0o600))
			require.NoError(t, os.Symlink(original, path))
			size := "0"
			if tt.rotate {
				size = "1"
			}
			ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu",
				"--log-file", diagnostic, "--log-size", size, "--output-path", path)
			out := testProfileOutput(t, ctx)
			require.NoError(t, runBefore(ctx, &out))
			t.Cleanup(func() {
				log.SetOutput(io.Discard)
				require.NoError(t, closeLogging(ctx))
			})
			format := output.JSON
			if tt.atomic {
				format = output.TUI
			}
			dst, err := profilefmt.NewLocalDestination(profilefmt.Config{
				Destination: path,
				Format:      format,
				Display:     &profilefmt.DisplayOptions{CheckOutputFile: out.CheckFile},
			})
			require.NoError(t, err)
			old := diagnostic + ".previous"
			require.NoError(t, os.Rename(diagnostic, old))
			target := old
			if tt.retarget {
				target = diagnostic
			}
			require.NoError(t, os.WriteFile(target, []byte("existing diagnostic\n"), 0o600))
			// Named atomic output resolves its original link at construction.
			// Replace that actual publication target; other modes follow the new output link.
			if tt.atomic {
				require.NoError(t, os.Remove(original))
				require.NoError(t, os.Link(target, original))
			} else {
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Symlink(target, path))
			}
			if tt.atomic {
				_, err = dst.SaveAtomically(t.Context(), func(w io.Writer) error { _, err := io.WriteString(w, "profile"); return err })
			} else {
				_, err = dst.Open()
			}
			require.ErrorContains(t, err, "same destination")
			require.ErrorContains(t, err, diagnostic)
			if tt.atomic {
				require.ErrorContains(t, err, original)
			} else {
				require.ErrorContains(t, err, path)
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "existing diagnostic\n", string(data))
		})
	}
}

func TestProfilerProtectsRenamedActiveLogAfterRotation(t *testing.T) {
	dir := t.TempDir()
	diagnostic, result := filepath.Join(dir, "run.log"), filepath.Join(dir, "profile.json")
	require.NoError(t, os.WriteFile(diagnostic, bytes.Repeat([]byte{'x'}, 1<<20), 0o600))
	initial, err := os.Stat(diagnostic)
	require.NoError(t, err)
	ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu",
		"--log-file", diagnostic, "--log-size", "1", "--log-level", "info", "--output-path", result)
	out := testProfileOutput(t, ctx)
	require.NoError(t, runBefore(ctx, &out))
	t.Cleanup(func() {
		log.SetOutput(io.Discard)
		require.NoError(t, closeLogging(ctx))
	})
	log.Info("first diagnostic after size rotation")
	active, err := os.Stat(diagnostic)
	require.NoError(t, err)
	require.False(t, os.SameFile(initial, active))
	require.NoError(t, os.Rename(diagnostic, result))
	require.NoError(t, os.WriteFile(diagnostic, nil, 0o600))
	before, err := os.ReadFile(result)
	require.NoError(t, err)
	require.Contains(t, string(before), "first diagnostic after size rotation")

	dest, err := profilefmt.NewLocalDestination(profilefmt.Config{
		Destination: result,
		Format:      output.JSON,
		Display:     &profilefmt.DisplayOptions{CheckOutputFile: out.CheckFile},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dest.Close()) })
	_, err = dest.Open()
	require.ErrorContains(t, err, "same destination")
	after, err := os.ReadFile(result)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestProfilerRotationKeepsActiveResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rebind bool
	}{
		{"result in backup namespace", false},
		{"result rebound to log path", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "run.log")
			result := filepath.Join(dir, "run-2026-01-01T00-00-00.000.log")
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			require.NoError(t, os.Truncate(path, 1<<20))
			const sample = "{\"sample\":1}\n"
			require.NoError(t, os.WriteFile(result, []byte(sample), 0o600))
			ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", path, "--log-size", "1", "--output-path", result)
			out := testProfileOutput(t, ctx)
			require.NoError(t, runBefore(ctx, &out))
			t.Cleanup(func() { log.SetOutput(io.Discard); require.NoError(t, closeLogging(ctx)) })
			dest, err := profilefmt.NewLocalDestination(profilefmt.Config{
				Destination: result,
				Format:      output.JSON,
				Display:     &profilefmt.DisplayOptions{CheckOutputFile: out.CheckFile},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, dest.Close()) })
			w, err := dest.Open()
			require.NoError(t, err)
			_, err = io.WriteString(w, sample)
			require.NoError(t, err)
			logger := ctx.App.Metadata[loggingCloserKey].(io.Writer)
			if tc.rebind {
				require.NoError(t, os.Rename(path, path+".old"))
				require.NoError(t, os.Rename(result, path))
				result = path
				_, err = io.WriteString(logger, "diagnostic\n")
				require.ErrorContains(t, err, "same destination")
			} else {
				_, err = io.WriteString(logger, "first log\n")
				require.NoError(t, err)
				_, err = logger.Write(bytes.Repeat([]byte{'x'}, 1<<20))
				require.NoError(t, err)
				_, err = io.WriteString(logger, "third log\n")
				require.NoError(t, err)
				names, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Len(t, names, 3)
			}
			data, err := os.ReadFile(result)
			require.NoError(t, err)
			require.Equal(t, sample, string(data))
		})
	}
}

func TestLoggingStandardStreams(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Cleanup(func() { log.SetOutput(io.Discard) })
	for _, path := range []string{"stderr", "/dev/stderr", "/dev/fd/2", "/proc/self/fd/2"} {
		ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", path)
		require.NoError(t, prepareTestOutput(ctx))
		require.NoError(t, closeLogging(ctx))
		_, err := os.Stderr.Stat()
		require.NoError(t, err, "closing profiler logs must leave stderr open")
		ctx = newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", path, "--log-size", "0")
		require.ErrorContains(t, prepareTestOutput(ctx), "--log-size applies only")
	}
	for _, path := range []string{"stdout", "-", "/dev/stdout", "/dev/fd/1", "/proc/self/fd/1"} {
		require.ErrorContains(t, validateLoggingOptions(loggingOptions{level: "info", file: path}, false), "file path or stderr")
	}
	ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", "./stderr", "--log-size", "0")
	require.NoError(t, prepareTestOutput(ctx))
	require.NoError(t, closeLogging(ctx))
	require.FileExists(t, "stderr")
}
