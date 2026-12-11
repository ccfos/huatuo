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

func rawContainerRef(labels []types.ProfileLabel) (pod.CgroupCSSRef, error) {
	var css, id, attribution string
	for _, label := range labels {
		var target *string
		switch label.Name {
		case "cgroup_css":
			target = &css
		case "cgroup_id":
			target = &id
		case "attribution":
			target = &attribution
		case types.ProfileLabelSampleContainerID, observation.FieldContainerID, observation.FieldContainerHostname, observation.FieldContainerNamespace,
			observation.FieldContainerType, observation.FieldContainerQoS:
			return pod.CgroupCSSRef{}, fmt.Errorf("raw IO sample contains container metadata %q", label.Name)
		default:
			continue
		}
		if label.StringValue == "" || *target != "" {
			return pod.CgroupCSSRef{}, fmt.Errorf("raw IO sample requires one string value for %q", label.Name)
		}
		*target = label.StringValue
	}
	if attribution != ScopeOther {
		return pod.CgroupCSSRef{}, fmt.Errorf("raw IO sample must use other attribution")
	}
	address, cssErr := strconv.ParseUint(css, 10, 64)
	cgroupID, idErr := strconv.ParseUint(id, 10, 64)
	if cssErr != nil || idErr != nil {
		return pod.CgroupCSSRef{}, fmt.Errorf("raw IO sample requires a numeric cgroup identity pair")
	}
	return pod.CgroupCSSRef{CSSAddr: address, CgroupID: cgroupID}, nil
}

func containerLabels(container *pod.Container) []types.ProfileLabel {
	metadata := container.ObservationMetadata()
	return []types.ProfileLabel{
		types.ProfileStringLabel(observation.FieldContainerHostname, metadata.ContainerHostname),
		types.ProfileStringLabel(observation.FieldContainerID, metadata.ContainerID),
		types.ProfileStringLabel(observation.FieldContainerNamespace, metadata.ContainerNamespace),
		types.ProfileStringLabel(observation.FieldContainerQoS, metadata.ContainerQoS),
		types.ProfileStringLabel(observation.FieldContainerType, metadata.ContainerType),
	}
}

// ResolveContainers prepares one host profile for publication. Rebuilding
// the string table keeps the kernel identities out of the published profile.
func ResolveContainers(ctx context.Context, profile *profilev1.Profile, options DecodeOptions) (*profilev1.Profile, error) {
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
		labels, _, err := attributedLabels(identity.Labels, labelValue(identity.Labels, types.ProfileLabelPID), options)
		if err != nil {
			return nil, err
		}
		for i := range labels {
			if labels[i].Name == observation.FieldContainerID {
				labels[i].Name = types.ProfileLabelSampleContainerID
			}
		}
		if err := builder.Add(identity.Frames, labels, stats); err != nil {
			return nil, err
		}
	}
	return builder.Profile(ctx)
}

func labelValue(labels []types.ProfileLabel, name string) string {
	for _, label := range labels {
		if label.Name == name {
			return label.StringValue
		}
	}
	return ""
}

func attributedLabels(labels []types.ProfileLabel, pid string, options DecodeOptions) ([]types.ProfileLabel, []types.ProfileLabel, error) {
	fallbackHostname := options.Hostnames[pid]
	var metadata []types.ProfileLabel
	if options.ContainerFor != nil {
		ref, err := rawContainerRef(labels)
		if err != nil {
			return nil, nil, err
		}
		if ref.CSSAddr != 0 && ref.CgroupID != 0 {
			if container := options.ContainerFor(ref); container != nil {
				metadata = containerLabels(container)
				if container.Hostname != "" {
					// A PID-only hostname can belong to a replacement process.
					fallbackHostname = ""
				}
			}
		}
	}

	visible := labels[:0]
	for _, label := range labels {
		switch label.Name {
		case "cgroup_css", "cgroup_id":
			continue
		case "attribution":
			if metadata != nil {
				continue
			}
		case observation.FieldContainerHostname:
			if fallbackHostname != "" {
				continue
			}
		}
		visible = append(visible, label)
	}
	if metadata != nil {
		visible = append(visible, types.ProfileStringLabel("attribution", ScopeContainer))
		for _, label := range metadata {
			if fallbackHostname == "" || label.Name != observation.FieldContainerHostname {
				visible = append(visible, label)
			}
		}
	}
	if fallbackHostname != "" {
		visible = append(visible, types.ProfileStringLabel(observation.FieldContainerHostname, fallbackHostname))
	}
	if metadata != nil || fallbackHostname != "" {
		normalized, err := types.NormalizeLabels(visible)
		return normalized, metadata, err
	}
	return visible, metadata, nil
}
