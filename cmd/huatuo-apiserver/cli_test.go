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
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/version"
)

func TestOptionsFromContextPreservesExplicitRelativeConfigDir(t *testing.T) {
	app := cli.NewApp()
	opts := &Options{}
	opts.AddFlags(app)
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	for _, cliFlag := range app.Flags {
		if err := cliFlag.Apply(flags); err != nil {
			t.Fatalf("apply flag: %v", err)
		}
	}
	if err := flags.Parse([]string{
		"--config-dir", "relative-conf",
		"--enable-pprof",
		"--enable-cgroup",
		"--log-level", "debug",
	}); err != nil {
		t.Fatalf("parse flags: %v", err)
	}

	if err := opts.FromContext(cli.NewContext(app, flags, nil)); err != nil {
		t.Fatalf("FromContext() error = %v", err)
	}
	if opts.ConfigDir != "relative-conf" {
		t.Errorf("ConfigDir = %q, want %q", opts.ConfigDir, "relative-conf")
	}
	if !opts.EnablePProf {
		t.Error("EnablePProf = false, want true")
	}
	if !opts.EnableCgroup {
		t.Error("EnableCgroup = false, want true")
	}
}

func TestLoadConfigAnchorsRelativeJobStoreToConfigDirectory(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "apiserver.conf")
	contents := []byte(`
[[Auth.Users]]
ID = "test-user"
BearerToken = "test-token"
Admin = true

[Agent.Auth]
BearerToken = "node-token"

[Jobs]
StoreDSN = "state/jobs.db"
`)
	if err := os.WriteFile(configPath, contents, 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	opts := &Options{ConfigDir: configDir}
	if err := loadConfig(opts, configPath); err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	want := filepath.Join(configDir, "state/jobs.db")
	if got := opts.Config.Jobs.StoreDSN; got != want {
		t.Fatalf("StoreDSN = %q, want %q", got, want)
	}
}

func TestLogLevelOverrideClosesFileOnStartupError(t *testing.T) {
	originalLevel := log.GetLevel()
	t.Cleanup(func() {
		log.SetLevel(originalLevel.String())
	})

	configDir := t.TempDir()
	configFile := "apiserver.conf"
	contents := []byte(`
[Log]
Level = "Error"

[[Auth.Users]]
ID = "test-user"
BearerToken = "test-token"
Admin = true

[Agent.Auth]
BearerToken = "node-token"
`)
	if err := os.WriteFile(filepath.Join(configDir, configFile), contents, 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}

	logPath := filepath.Join(configDir, "diagnostics")
	app := buildCommand(version.Seed{Name: "test"})
	err := app.Run([]string{"test", "--config-dir", configDir, "--config", configFile, "--log-file", logPath, "--log-level", "debug", "unexpected"})
	require.ErrorContains(t, err, "unexpected positional")
	require.FileExists(t, logPath)
	// app.Run also serves in-process callers; failure must release the log before returning.
	logInfo, err := os.Stat(logPath)
	require.NoError(t, err)
	fds, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	for _, fd := range fds {
		info, err := os.Stat(filepath.Join("/proc/self/fd", fd.Name()))
		if os.IsNotExist(err) {
			continue
		}
		require.NoError(t, err)
		require.False(t, os.SameFile(logInfo, info), "log file still open at fd %s", fd.Name())
	}
	if got := log.GetLevel().String(); got != "debug" {
		t.Fatalf("log level = %q, want %q", got, "debug")
	}
}

func TestLogRotationProtectsOriginalAndReplacedConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	input := filepath.Join(dir, "service.conf")
	original := input + ".previous"
	const contents = "[Log]\n"
	require.NoError(t, os.WriteFile(input, []byte(contents), 0o600))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	require.NoError(t, os.Truncate(path, 1<<20))

	ctx := cli.NewContext(cli.NewApp(), flag.NewFlagSet("test", flag.ContinueOnError), nil)
	config := log.DefaultConfig()
	config.File, config.RotationSizeMiB = path, 1
	level := log.GetLevel()
	closeLog, err := toolcli.ConfigureLogging(ctx, config, os.Stdout, nil, input)
	require.NoError(t, err)
	t.Cleanup(func() {
		log.SetLevel(level.String())
		require.NoError(t, closeLog())
	})

	require.NoError(t, os.Rename(input, original))
	require.NoError(t, os.WriteFile(input, []byte(contents), 0o600))
	require.NoError(t, os.Rename(path, path+".old"))
	for _, protected := range []string{original, input} {
		require.NoError(t, os.Link(protected, path))
		log.Info("rotation must preserve the config")
		data, err := os.ReadFile(protected)
		require.NoError(t, err)
		require.Equal(t, contents, string(data))
		require.NoError(t, os.Remove(path))
	}

	log.Info("resumed after rotation")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "resumed after rotation")
}
