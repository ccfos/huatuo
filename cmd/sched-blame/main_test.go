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
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"capnproto.org/go/capnp/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/toolstream/transport"
)

func TestStandaloneCLIDefaultsToTextStdout(t *testing.T) {
	app := newApp()
	app.Writer, app.ErrWriter = io.Discard, io.Discard
	app.Action = func(c *cli.Context) error {
		out, err := toolcli.ParseOutput(c, toolcli.EventOutput)
		require.Equal(t, "text", string(out.Format))
		require.Equal(t, "stdout", out.Path)
		return err
	}
	require.NoError(t, app.Run([]string{schedBlameToolName}))
}

func TestStandaloneCLIRejectsPositionalArguments(t *testing.T) {
	app := newApp()
	app.Writer, app.ErrWriter = io.Discard, io.Discard
	err := app.Run([]string{schedBlameToolName, "--output-path", "events.txt", "bpf/"})
	require.ErrorContains(t, err, `unexpected positional argument "bpf/"`)
}

func TestStandaloneCLIVersion(t *testing.T) {
	app := newApp()
	var stdout bytes.Buffer
	app.Writer, app.ErrWriter = &stdout, io.Discard
	require.NoError(t, app.Run([]string{schedBlameToolName, "--version"}))
	assert.Contains(t, stdout.String(), "sched-blame:")
	assert.Contains(t, stdout.String(), "git_commit:")
}

func TestStandalonePprofListenFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })
	configPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[Pod.KubeletSync]\nMode = 'ReadOnly'\n[Log]\nFile = '"+filepath.Join(configPath, "invalid.log")+"'\nLevel = 'Debug'"), 0o600))
	app := newApp()
	var stdout, stderr bytes.Buffer
	app.Writer, app.ErrWriter = &stdout, &stderr
	err = app.Run([]string{
		schedBlameToolName, "--config", configPath,
		"--output-path", filepath.Join(t.TempDir(), "events.txt"),
		"--pprof-addr", listener.Addr().String(),
	})
	require.ErrorContains(t, err, "listen for pprof")
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "using stderr")
}

func TestStandaloneSyncRequiresRemoteOutput(t *testing.T) {
	app := newApp()
	app.Writer, app.ErrWriter = io.Discard, io.Discard
	require.ErrorContains(t, app.Run([]string{schedBlameToolName, "--output-sync-mode", "sync", "--output-path", "events.txt"}), "--output-sync-mode requires --output-format stream")
}

func TestStandaloneRequiresLocalContainerDiscovery(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[Pod.KubeletSync]\nMode = 'Disabled'"), 0o600))
	output := filepath.Join(dir, "events.txt")
	err := newApp().Run([]string{schedBlameToolName, "--config", configPath, "--output-path", output})
	require.ErrorContains(t, err, "enable Pod.KubeletSync.Mode")
	require.NoFileExists(t, output)
}

func TestStandaloneStreamFinalization(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer listener.Close()
	setupErr := errors.New("initial container snapshot unavailable")
	for _, tc := range []struct {
		name       string
		mode       toolstream.SyncMode
		captureErr error
		cancel     bool
		wantEnd    bool
	}{
		{"async complete", toolstream.SyncModeAsync, nil, false, true},
		{"async setup failure", toolstream.SyncModeAsync, setupErr, false, true},
		{"async canceled", toolstream.SyncModeAsync, nil, true, true},
		{"sync complete", toolstream.SyncModeSync, nil, false, true},
		{"sync setup failure", toolstream.SyncModeSync, setupErr, false, false},
		{"sync canceled", toolstream.SyncModeSync, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := toolstream.NewClient(&toolstream.ClientOptions{SockPath: socket, ServiceName: "test", ToolName: schedBlameToolName, Version: "1", SyncMode: tc.mode, SendTimeout: 2 * time.Second})
			require.NoError(t, err)
			defer client.Close()
			peer, err := listener.Accept()
			require.NoError(t, err)
			defer peer.Close()
			require.NoError(t, peer.SetDeadline(time.Now().Add(3*time.Second)))
			decoder := capnp.NewDecoder(peer)
			msg, err := decoder.Decode()
			require.NoError(t, err)
			root, err := transport.ReadRootMessage(msg)
			require.NoError(t, err)
			require.True(t, root.HasConnect())
			msg.Release()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			done := make(chan error, 1)
			go func() { done <- finishStream(ctx, client, tc.mode, tc.captureErr) }()
			if tc.wantEnd {
				msg, err = decoder.Decode()
				require.NoError(t, err)
				root, err = transport.ReadRootMessage(msg)
				require.NoError(t, err)
				chunk, err := root.Chunk()
				require.NoError(t, err)
				require.True(t, chunk.End())
				require.Equal(t, tc.mode == toolstream.SyncModeSync, chunk.Commit())
				msg.Release()
				if tc.mode == toolstream.SyncModeSync {
					ack, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
					require.NoError(t, err)
					frame, err := transport.NewRootMessage(seg)
					require.NoError(t, err)
					body, err := frame.NewAck()
					require.NoError(t, err)
					body.SetStatus(transport.CommitStatus_committed)
					require.NoError(t, capnp.NewEncoder(peer).Encode(ack))
					ack.Release()
				}
			}
			_, err = decoder.Decode()
			require.ErrorIs(t, err, io.EOF)
			wantErr := tc.captureErr
			if tc.cancel && tc.mode == toolstream.SyncModeSync {
				wantErr = context.Canceled
			}
			require.ErrorIs(t, <-done, wantErr)
		})
	}
}
