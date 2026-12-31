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

// Resolve per-sample cgroups in bamai, where the container inventory is
// available. Only public labels are passed on to the pprof encoder.
package profiling

import (
	"context"
	"slices"

	"github.com/ccfos/huatuo/internal/cgroups"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

func newContainerLookup() func(types.ProfileCgroup) *pod.Container {
	containers, err := pod.Containers()
	if err != nil {
		log.WithError(err).Debug("profiling container metadata unavailable")
	}
	candidates := make(map[string]map[uint64]string)
	resolved := make(map[types.ProfileCgroup]*pod.Container)
	return func(ref types.ProfileCgroup) *pod.Container {
		if container, ok := resolved[ref]; ok {
			return container
		}
		if candidates[ref.Subsystem] == nil {
			candidates[ref.Subsystem] = pod.BuildCssContainersID(containers, ref.Subsystem)
		}
		id, err := pod.ContainerIDByCSSRef(
			cgroups.CSSRef{CSSAddr: ref.CSSAddr, CgroupID: ref.CgroupID},
			candidates[ref.Subsystem],
			ref.Subsystem,
		)
		if err != nil {
			log.WithError(err).Debug("profiling cgroup identity unavailable")
		}
		resolved[ref] = containers[id]
		return resolved[ref]
	}
}

// The window belongs to the receiver. A label set may be shared by many stacks.
func resolveSampleContainers(
	ctx context.Context,
	a *types.AggregatedProfile,
	lookup func(types.ProfileCgroup) *pod.Container,
) error {
	for id, ref := range a.Cgroups {
		if err := ctx.Err(); err != nil {
			return err
		}

		labels := slices.DeleteFunc(a.LabelSets[id-1], func(l types.ProfileLabel) bool {
			return l.Name == types.ProfileLabelSampleContainerID || l.Name == types.ProfileLabelAttribution ||
				types.IsSampleContainerMetadata(l.Name)
		})
		attribution := "other"
		if c := lookup(ref); c != nil {
			m := c.ObservationMetadata()
			attribution = "container"
			if m.ContainerHostname != "" {
				labels = append(labels, types.ProfileStringLabel(observation.FieldContainerHostname, m.ContainerHostname))
			}
			labels = append(
				labels,
				types.ProfileStringLabel(types.ProfileLabelSampleContainerID, m.ContainerID),
				types.ProfileStringLabel(observation.FieldContainerNamespace, m.ContainerNamespace),
				types.ProfileStringLabel(observation.FieldContainerQoS, m.ContainerQoS),
				types.ProfileStringLabel(observation.FieldContainerType, m.ContainerType),
			)
		}
		labels = append(labels, types.ProfileStringLabel(types.ProfileLabelAttribution, attribution))
		var err error
		a.LabelSets[id-1], err = types.NormalizeLabels(labels)
		if err != nil {
			return err
		}
	}

	// Different cgroups may now have identical labels, e.g. after both exited.
	a.Cgroups = nil
	merged := aggregation.New()
	if err := merged.AddProfile(ctx, a); err != nil {
		return err
	}
	profile := merged.Drain()
	profile.TimeNanos, profile.DurationNanos = a.TimeNanos, a.DurationNanos
	*a = profile
	return nil
}
