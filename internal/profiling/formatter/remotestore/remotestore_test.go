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

package remotestore_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	capnp "capnproto.org/go/capnp/v3"

	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/remotestore"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	profilingapi "github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestRemoteStoreFormatterSendsResult(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "toolstream.sock")
	server, err := toolstream.NewServer(sockPath)
	if err != nil {
		t.Fatalf("toolstream.NewServer() error = %v", err)
	}

	received := make(chan *types.AggregationWindow, 4)
	var commits atomic.Int32
	toolstream.Register(server, profilingapi.StoreServiceName, func(
		_ context.Context,
		request *toolstream.Request[types.AggregationWindow],
	) error {
		if request.Commit {
			commits.Add(1)
		}

		if request.SyncMode != toolstream.SyncModeSync {
			t.Errorf("profiling handshake sync mode = %v, want sync", request.SyncMode)
		}
		if request.Version != profilingapi.AggregationWindowVersion {
			t.Errorf("version = %q", request.Version)
		}

		if request.ServiceName != profilingapi.StoreServiceName || request.ToolName != "irqtracing" {
			t.Errorf("service=%q tool=%q", request.ServiceName, request.ToolName)
		}

		if request.Data == nil {
			return nil
		}

		result := request.Data
		if request.ID != "d0000000000000000100" {
			t.Errorf("ID = %q, want d0000000000000000100", request.ID)
		}

		received <- result

		return nil
	})
	if err := server.Start(); err != nil {
		t.Fatalf("server.Start() error = %v", err)
	}

	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Errorf("server.Close() error = %v", err)
		}
	})

	formatter, err := remotestore.NewFormatter(profilefmt.Config{
		Format:       output.Stream,
		Destination:  sockPath,
		TracerTaskID: "d0000000000000000100",
		ToolName:     "irqtracing",
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := formatter.Close(); err != nil {
			t.Error(err)
		}
	})

	for _, id := range []string{"", "nightly#12"} {
		window := &types.AggregationWindow{TracerID: id}
		if err := formatter.Add(t.Context(), window); err == nil || !strings.Contains(err.Error(), "tracer_id") || window.TracerID != id {
			t.Fatalf("Add with invalid tracer_id %q: tracer_id=%q, err=%v", id, window.TracerID, err)
		}
	}

	result := &types.AggregationWindow{
		TracerID:       "d0000000000000000110",
		ProfileName:    "irqtracing",
		SampleTypes:    []types.SampleType{{Type: "irq", Unit: "count"}},
		DroppedSamples: map[string]uint64{types.DropReasonCollection: 3},
	}

	if err := formatter.Add(t.Context(), result); err != nil {
		t.Fatal(err)
	}

	if err := formatter.Add(t.Context(), result); err != nil {
		t.Fatal(err)
	}
	second := &types.AggregationWindow{
		TracerID:    "d0000000000000000120",
		ProfileName: result.ProfileName,
		SampleTypes: result.SampleTypes,
	}
	if err := formatter.Add(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if err := formatter.Complete(t.Context()); err != nil {
		t.Fatalf("send end marker: %v", err)
	}

	if commits.Load() != 1 {
		t.Fatalf("commits = %d, want 1", commits.Load())
	}

	if len(received) != 3 {
		t.Fatalf("received %d windows, want 3", len(received))
	}
	for _, want := range []struct {
		id      string
		dropped uint64
	}{{"d0000000000000000110", 3}, {"d0000000000000000110", 3}, {"d0000000000000000120", 0}} {
		got := <-received
		if got.TracerID != want.id || got.DroppedSamples[types.DropReasonCollection] != want.dropped {
			t.Fatalf("received window = %+v, want tracer_id=%q, dropped=%d", got, want.id, want.dropped)
		}
	}
}

func TestRemoteStoreFormatterCloseDoesNotCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}

	defer listener.Close()
	formatter, err := remotestore.NewFormatter(profilefmt.Config{
		Format:       output.Stream,
		Destination:  path,
		TracerTaskID: "task",
		ToolName:     "profiler",
	})
	if err != nil {
		t.Fatal(err)
	}

	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := formatter.Close(); err != nil {
		t.Fatal(err)
	}

	decoder := capnp.NewDecoder(conn)
	message, err := decoder.Decode()
	if err != nil {
		t.Fatalf("read handshake: %v", err)
	}

	message.Release()
	if message, err := decoder.Decode(); !errors.Is(err, io.EOF) {
		if message != nil {
			message.Release()
		}

		t.Fatalf("Close sent a frame or left connection open: %v", err)
	}
}

func TestRemoteStoreFormatterRejectsNonSocket(t *testing.T) {
	for _, name := range []string{"missing", "file", "directory"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "destination")
			switch name {
			case "file":
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := remotestore.NewFormatter(profilefmt.Config{
				Format:      output.Stream,
				Destination: path,
			}); err == nil {
				t.Fatal("accepted non-socket remote destination")
			}
		})
	}
}

func TestRemoteStoreFormatterReturnsCommitFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.sock")
	server, err := toolstream.NewServer(path)
	if err != nil {
		t.Fatal(err)
	}

	var commits atomic.Int32
	toolstream.Register(server, profilingapi.StoreServiceName, func(
		_ context.Context,
		request *toolstream.Request[types.AggregationWindow],
	) error {
		if request.Commit {
			commits.Add(1)
			return errors.New("store commit rejected")
		}

		return nil
	})
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	f, err := remotestore.NewFormatter(profilefmt.Config{
		Format:       output.Stream,
		Destination:  path,
		TracerTaskID: "failed-commit",
		ToolName:     "profiler",
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	first := f.Complete(t.Context())
	if first == nil {
		t.Fatal("commit rejection was ignored")
	}

	if commits.Load() != 1 {
		t.Fatalf("commit attempts = %d", commits.Load())
	}
}

func TestRemoteStoreCommitCanExceedDefaultTimeout(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s")
	server, err := toolstream.NewServer(path)
	if err != nil {
		t.Fatal(err)
	}
	toolstream.Register(server, profilingapi.StoreServiceName, func(
		ctx context.Context,
		request *toolstream.Request[types.AggregationWindow],
	) error {
		if request.Commit {
			timer := time.NewTimer(toolstream.DefaultSendTimeout + 200*time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	formatter, err := remotestore.NewFormatter(profilefmt.Config{
		Format:      output.Stream,
		Destination: path,
		ToolName:    "profiler",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer formatter.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := formatter.Complete(ctx); err != nil {
		t.Fatalf("profiling Commit was limited by the default timeout: %v", err)
	}
}

func TestRemoteStoreFormatterRejectsStandardStreams(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"stdout", "-", "stderr", "/dev/stdout", "/dev/fd/1", "/proc/self/fd/1", "/dev/stderr", "/dev/fd/2", "/proc/self/fd/2"} {
		_, err := remotestore.NewFormatter(profilefmt.Config{Destination: path})
		if err == nil || !strings.Contains(err.Error(), "must be a Unix socket") {
			t.Errorf("destination %q: expected a socket validation error, got %v", path, err)
		}
	}
}
