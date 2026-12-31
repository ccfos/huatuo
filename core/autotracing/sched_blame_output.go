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

package autotracing

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
	"github.com/ccfos/huatuo/pkg/types"
)

func prepareSchedBlame(_ tracing.OutputMeta, raw *schedblame.Observation) (tracing.PreparedOutput, error) {
	if raw == nil || raw.TracerName != types.TracerNameSchedBlameExternal || raw.ObservedTimestamp.IsZero() {
		return tracing.PreparedOutput{}, errors.New("invalid sched-blame observation name or timestamp")
	}
	data := raw.TracerData
	sameBoot := data.BootID != "" && data.BootID == schedBlameBootID()
	lookup := func(addr, id string) (*pod.Container, error) {
		css, ok := kernaddr.Parse(addr)
		cg, valid := kernaddr.Parse(id)
		if !valid || !ok {
			return nil, fmt.Errorf("invalid sched-blame CPU CSS identity %q/%q", addr, id)
		}
		if sameBoot {
			if c, found := schedBlameLookup(cgroups.CSSRef{CSSAddr: css, CgroupID: cg}, "cpu"); found {
				return c, nil
			}
		}
		return nil, nil
	}
	container, err := lookup(data.CPUCSSAddr, data.CgroupID)
	if err != nil {
		return tracing.PreparedOutput{}, err
	}
	req := &tracing.WriteRequest{TracerName: raw.TracerName, ObservedTimestamp: raw.ObservedTimestamp, TracerData: &data, TracerRunType: types.TracerRunTypeEvent}
	data.TargetContainerID = ""
	data.TargetContainerName = ""
	if container != nil {
		m := container.ObservationMetadata()
		req.ContainerMetadata = &m
		req.ContainerID = container.ID
		data.TargetContainerID = container.ID[:min(13, len(container.ID))]
		data.TargetContainerName = container.Hostname
	}
	data.TopExternalCompetitors = slices.Clone(data.TopExternalCompetitors)
	for i := range data.TopExternalCompetitors {
		item := &data.TopExternalCompetitors[i]
		c, err := lookup(item.CPUCSSAddr, item.CgroupID)
		if err != nil {
			return tracing.PreparedOutput{}, err
		}
		item.ContainerID = ""
		item.ContainerName = ""
		item.Metadata = nil
		if c != nil {
			m := c.ObservationMetadata()
			item.Metadata = &m
			item.ContainerID = c.ID[:min(13, len(c.ID))]
			item.ContainerName = c.Hostname
		}
	}
	return tracing.PreparedOutput{Event: req}, nil
}

var schedBlameBootID = sync.OnceValue(schedblame.BootID)

var schedBlameLookup = pod.ContainerByCSSRef
