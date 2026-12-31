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

func TestLoggingFlagDefaults(t *testing.T) {
	ctx := newValidationCLIContext(t)
	require.Equal(t, log.DefaultLevel, ctx.String("log-level"))
	require.Empty(t, ctx.String("log-file"))
	require.Equal(t, log.DefaultRotationSizeMiB, ctx.Int("log-size"))
}

func TestLoggingFlags(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"--log-level", "fatal"}, "invalid --log-level"},
		{[]string{"--log-file", ""}, "file path or stderr"},
		{[]string{"--log-size", "-1"}, "--log-size"},
		{[]string{"--log-size", "8796093022208", "--log-file", "never-opened.log"}, "--log-size"},
		{[]string{"--log-file", "stderr", "--log-size", "0"}, "only when"},
		{[]string{"--log-file", filepath.Join(t.TempDir(), "missing", "run.log")}, "open log file"},
	} {
		ctx := newValidationCLIContext(t, tc.args...)
		closeLog, err := toolcli.ConfigureLogging(ctx, log.DefaultConfig(), io.Discard, nil)
		require.Nil(t, closeLog)
		require.ErrorContains(t, err, tc.message)
	}
	for _, level := range []string{"trace", "debug", "info", "warn", "error"} {
		ctx := newValidationCLIContext(t, "--log-level", level)
		closeLog, err := toolcli.ConfigureLogging(ctx, log.DefaultConfig(), io.Discard, nil)
		require.NoError(t, err)
		want, err := logrus.ParseLevel(level)
		require.NoError(t, err)
		require.Equal(t, want, log.GetLevel())
		require.NoError(t, closeLog())
	}
	t.Cleanup(func() { log.SetLevel("info") })
}

func TestSetupLoggingWritesFileWithoutRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiler.log")
	ctx := newValidationCLIContext(t, "--type", "cpu", "--language", "c", "--log-level", "debug", "--log-file", path, "--log-size", "0")
	out := testProfileOutput(t, ctx)
	closeLog, err := runBefore(ctx, &out)
	require.NoError(t, err)
	log.Debug("unlimited log ", strings.Repeat("x", 1024*1024+1))
	require.NoError(t, closeLog())
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), "[profiler] unlimited log")
	files, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, files, 1)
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
			closeLog, err := runBefore(ctx, &out)
			require.NoError(t, err)
			t.Cleanup(func() {
				log.SetOutput(io.Discard)
				require.NoError(t, closeLog())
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
	closeLog, err := runBefore(ctx, &out)
	require.NoError(t, err)
	t.Cleanup(func() {
		log.SetOutput(io.Discard)
		require.NoError(t, closeLog())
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
			closeLog, err := runBefore(ctx, &out)
			require.NoError(t, err)
			t.Cleanup(func() { log.SetOutput(io.Discard); require.NoError(t, closeLog()) })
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

			if tc.rebind {
				require.NoError(t, os.Rename(path, path+".old"))
				require.NoError(t, os.Rename(result, path))
				result = path
				log.Info("diagnostic")
			} else {
				log.Info("first log")
				log.Info(strings.Repeat("x", (1<<20)-512))
				log.Info(strings.Repeat("y", 1024))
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

		_, err := os.Stderr.Stat()
		require.NoError(t, err, "closing profiler logs must leave stderr open")
		ctx = newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", path, "--log-size", "0")
		require.ErrorContains(t, prepareTestOutput(ctx), "--log-size applies only")
	}
	for _, path := range []string{"stdout", "-", "/dev/stdout", "/dev/fd/1", "/proc/self/fd/1"} {
		ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", path)
		require.ErrorContains(t, prepareTestOutput(ctx), "file path or stderr")
	}
	ctx := newValidationCLIContext(t, "--language", "c", "--type", "cpu", "--log-file", "./stderr", "--log-size", "0")
	require.NoError(t, prepareTestOutput(ctx))

	require.FileExists(t, "stderr")
}
