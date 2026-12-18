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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/utils/netutil"
)

func runningContainerMetadata(containerID string, container *corev1.Container, pod *corev1.Pod, startedAt time.Time) (*Container, error) {
	containerType, err := parseContainerType(container, pod)
	if err != nil {
		return nil, fmt.Errorf("failed to parse type: %w", err)
	}

	containerQos, err := parseContainerQos(containerType, pod)
	if err != nil {
		return nil, fmt.Errorf("failed to parse qos: %w", err)
	}

	hostname, err := parseContainerHostname(containerType, pod)
	if err != nil {
		return nil, fmt.Errorf("failed to parse hostname: %w", err)
	}

	initPid, err := containerInitPid(containerID)
	if err != nil {
		return nil, fmt.Errorf("failed to get InitPid: %w", err)
	}

	nsInum, err := netutil.NetNamespaceInumByPID(initPid)
	if err != nil {
		return nil, fmt.Errorf("failed to get net namespace inum by pid: %w", err)
	}

	// net namespace cookie (Linux 5.14+; falls back to 0 on older kernels)
	netNamespaceCookie, err := netutil.NetNamespaceCookieByPID(initPid)
	if err != nil {
		log.Debugf("failed to get net namespace cookie for pid %d: %v", initPid, err)
	}

	labels, err := parseContainerLabels(containerType, pod)
	if err != nil {
		return nil, fmt.Errorf("failed to parse container labels: %w", err)
	}

	css, err := parseContainerCSS(containerID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse container css: %w", err)
	}

	cgroupPath, err := containerCgroupSuffix(containerID, pod)
	if err != nil {
		return nil, fmt.Errorf("failed to get cgroup path: %w", err)
	}

	result := &Container{
		ID:                 containerID,
		Name:               container.Name,
		Hostname:           hostname,
		Type:               containerType,
		Qos:                containerQos,
		IPAddress:          pod.Status.PodIP,
		NetNamespaceInum:   nsInum,
		NetNamespaceCookie: netNamespaceCookie,
		InitPid:            initPid,
		CgroupPath:         cgroupPath,
		CgroupCss:          css,
		StartedAt:          startedAt,
		SyncedAt:           time.Now(),
		lifeResources:      make(map[string]any),
		Labels:             labels,
	}

	createContainerLifeResources(result)

	return result, nil
}
