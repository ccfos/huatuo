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

// Container attribution is performed once on the completed capture. Missing
// containers remain in other; metadata discovery never discards measured IO.
package ioprofile

import (
	"context"
	"fmt"
	"strconv"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

// ContainerLookup matches capture identities against one current PodManager view.
func ContainerLookup() func(pod.CgroupCSSRef) *pod.Container {
	current, err := pod.Containers()
	if err != nil {
		log.WithError(err).Debug("file IO container metadata unavailable")
	}
	candidates := pod.BuildCssContainersID(current, subsystem.SubsystemCPU)
	resolved := make(map[pod.CgroupCSSRef]*pod.Container)
	return func(ref pod.CgroupCSSRef) *pod.Container {
		if container, found := resolved[ref]; found {
			return container
		}
		id, err := pod.ContainerIDByCSSRef(ref, candidates, subsystem.SubsystemCPU)
		if err != nil {
			log.WithError(err).Debug("file IO cgroup identity unavailable")
		}
		container := current[id]
		resolved[ref] = container
		return container
	}
}

// HostnameLookup caches only verified names for one profile. The PID may be
// reused between opening the process namespace and reading its hostname.
func HostnameLookup(lookup func(int) (string, error)) func(uint32, uint64) string {
	type instance struct {
		pid     uint32
		startNS uint64
	}
	names := make(map[instance]string)
	return func(pid uint32, startNS uint64) string {
		key := instance{pid: pid, startNS: startNS}
		if key.pid == 0 || key.startNS == 0 {
			return ""
		}
		if name := names[key]; name != "" {
			return name
		}
		if !sameProcess(pid, startNS) {
			return ""
		}
		name, err := lookup(int(pid))
		if err != nil || name == "" || !sameProcess(pid, startNS) {
			return ""
		}
		names[key] = name
		return name
	}
}

type ContainerOptions struct {
	ContainerFor func(pod.CgroupCSSRef) *pod.Container
	HostnameFor  func(uint32, uint64) string
}

// ResolveContainers prepares one host profile for publication. Rebuilding
// the string table keeps the kernel identities out of the published profile.
func ResolveContainers(ctx context.Context, profile *profilev1.Profile, options ContainerOptions) (*profilev1.Profile, error) {
	decoder, err := newProfileDecoder(ctx, profile)
	if err != nil {
		return nil, err
	}
	builder := NewBuilder(profile.TimeNanos, profile.DurationNanos)
	for _, sample := range profile.Sample {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		identity, _, _, stats, err := decoder.sample(sample)
		if err != nil {
			return nil, err
		}
		labels, err := attributedLabels(identity.Labels, options)
		if err != nil {
			return nil, err
		}
		if err := builder.Add(identity.Frames, labels, stats); err != nil {
			return nil, err
		}
	}
	return builder.Profile(ctx)
}

// Replace the private cgroup identity before Builder.Add normalizes the published labels.
func attributedLabels(labels []types.ProfileLabel, options ContainerOptions) ([]types.ProfileLabel, error) {
	var css, id, attribution, hostname, pid, startNS string
	visible := labels[:0]
	for _, label := range labels {
		var field *string
		switch label.Name {
		case "cgroup_css":
			field = &css
		case "cgroup_id":
			field = &id
		case types.ProfileLabelIOAttribution:
			field = &attribution
		default:
			if label.Name == types.ProfileLabelSampleContainerID || label.Name == observation.FieldContainerID ||
				types.IsIOProfileContainerLabel(label.Name) {
				return nil, fmt.Errorf("raw IO sample contains container metadata %q", label.Name)
			}
			switch label.Name {
			case types.ProfileLabelPID:
				pid = label.StringValue
			case "process_start_ns":
				startNS = label.StringValue
			}
			visible = append(visible, label)
			continue
		}
		if label.StringValue == "" || *field != "" {
			return nil, fmt.Errorf("raw IO sample requires one string value for %q", label.Name)
		}
		*field = label.StringValue
	}
	if attribution != ScopeOther {
		return nil, fmt.Errorf("raw IO sample must use other attribution")
	}
	address, cssErr := strconv.ParseUint(css, 10, 64)
	cgroupID, idErr := strconv.ParseUint(id, 10, 64)
	if cssErr != nil || idErr != nil {
		return nil, fmt.Errorf("raw IO sample requires a numeric cgroup identity pair")
	}

	var container *pod.Container
	if address != 0 && cgroupID != 0 && options.ContainerFor != nil {
		container = options.ContainerFor(pod.CgroupCSSRef{CSSAddr: address, CgroupID: cgroupID})
	}
	if container != nil {
		metadata := container.ObservationMetadata()
		attribution = ScopeContainer
		hostname = metadata.ContainerHostname
		visible = append(visible,
			types.ProfileStringLabel(types.ProfileLabelSampleContainerID, metadata.ContainerID),
			types.ProfileStringLabel(observation.FieldContainerNamespace, metadata.ContainerNamespace),
			types.ProfileStringLabel(observation.FieldContainerQoS, metadata.ContainerQoS),
			types.ProfileStringLabel(observation.FieldContainerType, metadata.ContainerType),
		)
	}
	if hostname == "" && options.HostnameFor != nil {
		tgid, pidErr := strconv.ParseUint(pid, 10, 32)
		start, startErr := strconv.ParseUint(startNS, 10, 64)
		if pidErr == nil && startErr == nil {
			hostname = options.HostnameFor(uint32(tgid), start)
		}
	}
	if container != nil || hostname != "" {
		visible = append(visible, types.ProfileStringLabel(observation.FieldContainerHostname, hostname))
	}
	return append(visible, types.ProfileStringLabel(types.ProfileLabelIOAttribution, attribution)), nil
}
