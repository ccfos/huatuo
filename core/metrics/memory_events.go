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

package collector

import (
	"fmt"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/matcher"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
)

type memEventsCollector struct {
	cgroup cgroups.Cgroup
}

// memory.events is hierarchical unless memory_localevents selects local accounting.
var memoryEventFieldHelp = map[string]string{
	"high":           "cumulative cgroup memory.high exceedances that routed tasks to direct reclaim.",
	"low":            "cumulative cgroup reclaim events below memory.low despite low-memory protection.",
	"max":            "cumulative cgroup attempts to exceed memory.max.",
	"oom":            "cumulative cgroup allocation failures reaching the OOM state; not a process-kill count.",
	"oom_group_kill": "cumulative cgroup group-OOM kills.",
	"oom_kill":       "cumulative processes in the cgroup killed by an OOM killer.",
	"watermark_dec":  "cgroup memory watermark_dec from a kernel extension; raw value, kernel-defined accounting.",
	"watermark_inc":  "cgroup memory watermark_inc from a kernel extension; raw value, kernel-defined accounting.",
}

func init() {
	tracing.RegisterEventTracing("memory_events", newMemEvents)
}

func newMemEvents() (*tracing.EventTracingAttr, error) {
	cgroup, err := cgroups.NewManager()
	if err != nil {
		return nil, fmt.Errorf("memory events: init cgroup manager: %w", err)
	}

	return &tracing.EventTracingAttr{
		TracingData: &memEventsCollector{
			cgroup: cgroup,
		}, Flag: tracing.FlagMetric,
	}, nil
}

func (c *memEventsCollector) Update() ([]*metric.Data, error) {
	cfg := configSnapshot()
	f, err := matcher.NewValueMatcher(cfg.MemoryEvents.Included, cfg.MemoryEvents.Excluded)
	if err != nil {
		return nil, fmt.Errorf("memory events filter: %w", err)
	}

	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, fmt.Errorf("get normal container: %w", err)
	}

	metrics := []*metric.Data{}
	for _, container := range containers {
		raw, err := c.cgroup.MemoryEventRaw(container.CgroupPath)
		if err != nil {
			return nil, err
		}

		for key, value := range raw {
			if !f.Match(key) {
				continue
			}

			metrics = append(metrics,
				metric.NewContainerGaugeData(container, key, float64(value), memoryEventHelp(key), nil))
		}
	}

	return metrics, nil
}

func memoryEventHelp(field string) string {
	if help, ok := memoryEventFieldHelp[field]; ok {
		return help
	}
	return fmt.Sprintf("cgroup memory.events field %s; raw value, kernel-defined accounting.", field)
}
