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

package pod

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
)

const testContainerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type criProbeServer struct {
	runtimeapi.UnimplementedRuntimeServiceServer
	config string
	err    error
}

func (s *criProbeServer) Status(_ context.Context, req *runtimeapi.StatusRequest) (*runtimeapi.StatusResponse, error) {
	if !req.GetVerbose() {
		return nil, status.Error(codes.InvalidArgument, "verbose status required")
	}
	if s.err != nil {
		return nil, s.err
	}

	return &runtimeapi.StatusResponse{
		Status: &runtimeapi.RuntimeStatus{
			Conditions: []*runtimeapi.RuntimeCondition{
				{
					Type:   runtimeapi.RuntimeReady,
					Status: true,
				},
				{
					Type:   runtimeapi.NetworkReady,
					Status: true,
				},
			},
		},
		Info: map[string]string{"config": s.config},
	}, nil
}

type criProbeConnections struct {
	closed chan struct{}
}

func (c criProbeConnections) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (c criProbeConnections) HandleRPC(context.Context, stats.RPCStats) {}

func (c criProbeConnections) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (c criProbeConnections) HandleConn(_ context.Context, event stats.ConnStats) {
	if _, ended := event.(*stats.ConnEnd); ended {
		select {
		case c.closed <- struct{}{}:
		default:
		}
	}
}

func startCRIProbeServer(t *testing.T, service *criProbeServer, opts ...grpc.ServerOption) string {
	t.Helper()

	socket := filepath.Join(t.TempDir(), "cri.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	server := grpc.NewServer(opts...)
	runtimeapi.RegisterRuntimeServiceServer(server, service)
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(server.Stop)

	return "unix://" + socket
}

func TestFetchContainerdStateRootClosesConnection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  string
		rpcErr  error
		wantErr string
	}{
		{
			name:   "success",
			config: `{"stateDir":"/run/containerd/io.containerd.grpc.v1.cri"}`,
		},
		{
			name:    "status fails",
			rpcErr:  status.Error(codes.Unavailable, "runtime unavailable"),
			wantErr: "runtime unavailable",
		},
		{
			name:    "invalid JSON",
			config:  "{",
			wantErr: "decode containerd config",
		},
		{
			name:    "missing state directory",
			config:  `{}`,
			wantErr: "absolute stateDir",
		},
		{
			name:    "relative state directory",
			config:  `{"stateDir":"run/containerd/io.containerd.grpc.v1.cri"}`,
			wantErr: "absolute stateDir",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connections := criProbeConnections{closed: make(chan struct{}, 1)}
			endpoint := startCRIProbeServer(t, &criProbeServer{
				config: tc.config,
				err:    tc.rpcErr,
			}, grpc.StatsHandler(connections))

			root, err := fetchContainerdStateRoot(t.Context(), endpoint)
			if tc.wantErr == "" {
				if err != nil || root != "/run/containerd" {
					t.Fatalf("fetch state root = %q, %v", root, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("fetch state root error = %v, want %q", err, tc.wantErr)
			}

			select {
			case <-connections.closed:
			case <-time.After(3 * time.Second):
				t.Fatal("CRI probe retained its connection")
			}
		})
	}
}

func TestContainerInitPIDInDockerRoot(t *testing.T) {
	rootDir := t.TempDir()
	containerDir := filepath.Join(rootDir, "containers", testContainerID)
	if err := os.MkdirAll(containerDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	config := []byte(`{"State":{"Pid":1234}}`)
	if err := os.WriteFile(filepath.Join(containerDir, "config.v2.json"), config, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	pid, err := containerInitPIDInDockerRoot(rootDir, testContainerID[:12])
	if err != nil {
		t.Fatalf("containerInitPIDInDockerRoot() error = %v", err)
	}
	if pid != 1234 {
		t.Fatalf("containerInitPIDInDockerRoot() = %d, want 1234", pid)
	}
}

func TestContainerInitPIDInContainerdState(t *testing.T) {
	stateDir := t.TempDir()
	containerDir := filepath.Join(
		stateDir,
		"io.containerd.runtime.v2.task",
		"k8s.io",
		testContainerID,
	)
	if err := os.MkdirAll(containerDir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "init.pid"), []byte("5678\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	pid, err := containerInitPIDInContainerdState(stateDir, testContainerID[:12])
	if err != nil {
		t.Fatalf("containerInitPIDInContainerdState() error = %v", err)
	}
	if pid != 5678 {
		t.Fatalf("containerInitPIDInContainerdState() = %d, want 5678", pid)
	}
}

func TestResolveContainerIDRejectsAmbiguousPrefix(t *testing.T) {
	parentDir := t.TempDir()
	for _, id := range []string{
		"0123456789abaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"0123456789abbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	} {
		if err := os.Mkdir(filepath.Join(parentDir, id), 0o755); err != nil {
			t.Fatalf("Mkdir() error = %v", err)
		}
	}

	_, err := resolveContainerID(parentDir, "0123456789ab")
	if err == nil {
		t.Fatal("resolveContainerID() returned nil error for ambiguous prefix")
	}
}
