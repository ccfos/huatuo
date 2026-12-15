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

package pod

import (
	"fmt"
	"regexp"
	"time"

	"github.com/ccfos/huatuo/pkg/observation"
)

// containerIDRegexp matches a 12-64 character hex container ID.
var containerIDRegexp = regexp.MustCompile(`^[0-9a-fA-F]{12,64}$`)

// CgroupCSSRef identifies one cgroup subsystem state instance.
type CgroupCSSRef struct {
	CSSAddr  uint64
	CgroupID uint64
}

// Container object
type Container struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Hostname           string            `json:"hostname"`
	Type               ContainerType     `json:"type"`
	Qos                ContainerQos      `json:"qos"`
	IPAddress          string            `json:"net_ip_address"`
	NetNamespaceInum   uint64            `json:"net_namespace_inum"`
	NetNamespaceCookie uint64            `json:"net_namespace_cookie"`
	InitPid            int               `json:"init_pid"`
	CgroupPath         string            `json:"cgroup_path"`
	CgroupCss          map[string]uint64 `json:"cgroup_css"` // map for: subSysName -> structAddress
	StartedAt          time.Time         `json:"started_at"`
	SyncedAt           time.Time         `json:"synced_at"`
	Labels             map[string]any    `json:"labels"` // custom labels
	lifeResources      map[string]any
}

func (c *Container) String() string {
	return fmt.Sprintf("%s:%s/%s/%s:%s/%s", c.ID, c.Hostname, c.Name, c.Type, c.Qos, c.IPAddress)
}

// LifeResources returns the life resources of container.
func (c *Container) LifeResources(key string) any {
	return c.lifeResources[key]
}

// LabelNamespace returns namespace label
func (c *Container) LabelNamespace() string {
	return c.Labels[observation.FieldContainerNamespace].(string)
}

func (c *Container) InitPidOrInitnsPid() int {
	if c != nil {
		return c.InitPid
	}

	return 1
}

// containersByTypeQos returns the containers by type and level.
func containersByTypeQos(typeMask ContainerType, minLevel ContainerQos) (map[string]*Container, error) {
	containerView.mu.RLock()
	defer containerView.mu.RUnlock()
	res := make(map[string]*Container)
	for _, record := range containerView.records {
		c := record.container
		// check Type
		if c.Type&typeMask == 0 {
			continue
		}

		// check Level
		if c.Qos < minLevel {
			continue
		}

		res[c.ID] = c
	}

	return res, nil
}

// ContainersByType returns the containers by type.
func ContainersByType(typeMask ContainerType) (map[string]*Container, error) {
	return containersByTypeQos(typeMask, ContainerQosLevelMin)
}

// ValidateContainerID reports whether id is a well-formed container ID
// (12-64 hexadecimal characters).
func ValidateContainerID(id string) error {
	if !containerIDRegexp.MatchString(id) {
		return fmt.Errorf("invalid container-id: %s (should be 12-64 hex characters)", id)
	}
	return nil
}

// ContainerByID returns cached metadata without runtime I/O. Fresh instance
// checks use ContainerRefByID and ValidateContainerRef.
func ContainerByID(id string) (*Container, error) {
	containerView.mu.RLock()
	defer containerView.mu.RUnlock()
	if record := containerView.records[id]; record != nil {
		return record.container, nil
	}
	return nil, nil
}

// NormalContainers returns the normal containers.
func NormalContainers() (map[string]*Container, error) {
	return ContainersByType(ContainerTypeNormal)
}

// NormalSidecarContainers returns the normal and sidecar containers.
func NormalSidecarContainers() (map[string]*Container, error) {
	return ContainersByType(ContainerTypeNormal | ContainerTypeSidecar)
}

// Containers returns the last committed metadata, including during a refresh
// failure. Disabled managers return an empty view so host collectors still run.
// Lifecycle consumers must use SubscribeContainers to distinguish unavailable
// state from an authoritative empty view.
func Containers() (map[string]*Container, error) {
	return containersByTypeQos(ContainerTypeAll, ContainerQosLevelMin)
}

// containerBy searches normal containers and returns the first one for which
// selector returns val. Returns nil, nil when no container matches.
func containerBy[T comparable](selector func(*Container) T, val T) (*Container, error) {
	all, err := NormalContainers()
	if err != nil {
		return nil, err
	}

	for _, c := range all {
		if selector(c) == val {
			return c, nil
		}
	}

	return nil, nil
}

// ContainerByNetNamespaceInum returns the container whose network namespace inum matches.
func ContainerByNetNamespaceInum(inum uint64) (*Container, error) {
	return containerBy(func(c *Container) uint64 { return c.NetNamespaceInum }, inum)
}

// BuildCssContainersID builds a css-address map from the provided containers.
func BuildCssContainersID(containers map[string]*Container, subsys string) map[uint64]string {
	cssToContainerMap := make(map[uint64]string, len(containers))
	for _, container := range containers {
		if addr, ok := container.CgroupCss[subsys]; ok && addr != 0 {
			cssToContainerMap[addr] = container.ID
		}
	}
	return cssToContainerMap
}

// ContainerIDByCSSRef finds a candidate by address and verifies the full cgroup
// identity before returning its ID. A zero or stale reference has no match.
func ContainerIDByCSSRef(
	ref CgroupCSSRef,
	candidates map[uint64]string,
	subsys string,
) (string, error) {
	id := candidates[ref.CSSAddr]
	if id == "" || ref.CSSAddr == 0 || ref.CgroupID == 0 {
		return "", nil
	}

	live, err := ContainerCSSBySubsys(id, subsys)
	if err != nil {
		return "", err
	}
	if live != ref {
		return "", nil
	}
	return id, nil
}

// BuildCssContainers builds a css-address map from the provided containers to container pointers.
func BuildCssContainers(containers map[string]*Container, subsys string) map[uint64]*Container {
	cssToContainerMap := make(map[uint64]*Container, len(containers))
	for _, container := range containers {
		if addr, ok := container.CgroupCss[subsys]; ok && addr != 0 {
			cssToContainerMap[addr] = container
		}
	}
	return cssToContainerMap
}

// ContainerByCSS returns the container whose cgroup subsystem state address
// for the given subsystem matches css.
func ContainerByCSS(css uint64, subsys string) (*Container, error) {
	if css == 0 {
		return nil, nil
	}
	return containerBy(func(c *Container) uint64 { return c.CgroupCss[subsys] }, css)
}

// ContainerByNetNamespaceCookie returns the container whose network namespace cookie matches.
func ContainerByNetNamespaceCookie(cookie uint64) (*Container, error) {
	if cookie == 0 {
		return nil, nil
	}
	return containerBy(func(c *Container) uint64 { return c.NetNamespaceCookie }, cookie)
}

// ObservationMetadata returns container attributes without node identity or clocks.
func (c *Container) ObservationMetadata() observation.Metadata {
	return observation.Metadata{
		ContainerID:        c.ID,
		ContainerName:      c.Name,
		ContainerHostname:  c.Hostname,
		ContainerNamespace: c.LabelNamespace(),
		ContainerType:      c.Type.String(),
		ContainerQoS:       c.Qos.String(),
	}
}
