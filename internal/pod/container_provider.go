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
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	dockerclient "github.com/docker/docker/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"
	criutil "k8s.io/cri-client/pkg/util"
)

const containerRuntimeProbeTimeout = 5 * time.Second

// containerProvider identifies the container runtime in use on the node.
type containerProvider string

const (
	containerProviderNoop       containerProvider = ""
	containerProviderDocker     containerProvider = "docker"
	containerProviderContainerd containerProvider = "containerd"
)

var (
	initMu                sync.Mutex
	currContainerProvider containerProvider

	dockerRootDir      string
	containerdStateDir string
	dockerAPIVersion   string
)

// parsePodStatusContainerID validates and splits the kubelet's runtime://id format.
func parsePodStatusContainerID(value string) (containerProvider, string, error) {
	scheme, id, found := strings.Cut(strings.Trim(value, "\""), "://")
	if !found {
		return containerProviderNoop, "", fmt.Errorf("invalid container id: %q", value)
	}

	provider := containerProvider(scheme)
	switch provider {
	case containerProviderDocker, containerProviderContainerd:
	default:
		return containerProviderNoop, "", fmt.Errorf("invalid container provider: %q", scheme)
	}
	if len(id) != 64 {
		return containerProviderNoop, "", fmt.Errorf("container id must contain 64 hexadecimal characters: %q", id)
	}
	if err := ValidateContainerID(id); err != nil {
		return containerProviderNoop, "", err
	}

	return provider, id, nil
}

// initContainerProviderEnv initializes the runtime environment on first call.
// On failure the provider remains unset so a subsequent call with a valid prefix can succeed.
// After successful init, mismatched prefixes are rejected to tolerate stale PodStatus entries.
func initContainerProviderEnv(ctx context.Context, provider containerProvider, apiVersion string) error {
	initMu.Lock()
	defer initMu.Unlock()

	if currContainerProvider != containerProviderNoop {
		if provider == currContainerProvider {
			return nil
		}
		return fmt.Errorf("container provider mismatch: initialized as %q, rejecting stale %q prefix", currContainerProvider, provider)
	}

	switch provider {
	case containerProviderDocker:
		if err := initDockerProviderEnv(ctx, apiVersion); err != nil {
			return err
		}
	case containerProviderContainerd:
		stateRoot, err := fetchContainerdStateRoot(ctx, kubeletRuntimeEndpoint)
		if err != nil {
			return err
		}
		containerdStateDir = stateRoot
	default:
		return fmt.Errorf("invalid container provider: %q", provider)
	}

	currContainerProvider = provider
	return nil
}

func initDockerProviderEnv(ctx context.Context, apiVersion string) error {
	client, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithVersion(apiVersion))
	if err != nil {
		return fmt.Errorf("create docker client: %w", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, containerRuntimeProbeTimeout)
	defer cancel()

	info, err := client.Info(ctx)
	if err != nil {
		return fmt.Errorf("get docker info: %w", err)
	}

	dockerRootDir = info.DockerRootDir
	return nil
}

func fetchContainerdStateRoot(ctx context.Context, endpoint string) (string, error) {
	addr, dial, err := criutil.GetAddressAndDialer(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse containerd endpoint %q: %w", endpoint, err)
	}
	conn, err := grpc.NewClient(
		"passthrough:///"+addr,
		grpc.WithContextDialer(dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithAuthority("localhost"),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20)),
	)
	if err != nil {
		return "", fmt.Errorf("create containerd client for %q: %w", endpoint, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, containerRuntimeProbeTimeout)
	defer cancel()

	status, err := runtimeapi.NewRuntimeServiceClient(conn).Status(ctx, &runtimeapi.StatusRequest{Verbose: true})
	if err != nil {
		return "", fmt.Errorf("get containerd status from %q: %w", endpoint, err)
	}
	if len(status.GetStatus().GetConditions()) < 2 {
		return "", fmt.Errorf("containerd status from %q lacks runtime or network readiness conditions", endpoint)
	}

	config := struct {
		StateDir string `json:"stateDir"`
	}{}
	if err := json.Unmarshal([]byte(status.Info["config"]), &config); err != nil {
		return "", fmt.Errorf("decode containerd config from %q: %w", endpoint, err)
	}
	if !path.IsAbs(config.StateDir) {
		return "", fmt.Errorf("containerd config from %q requires an absolute stateDir, got %q", endpoint, config.StateDir)
	}

	return path.Dir(config.StateDir), nil
}
