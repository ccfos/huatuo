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
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/paths"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"

	"github.com/google/cadvisor/utils/cpuload/netlink"
)

type loadavgCollector struct{}

func init() {
	tracing.RegisterEventTracing("loadavg", newLoadavg)
}

// newLoadavg returns a new Collector exposing load average stats.
func newLoadavg() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &loadavgCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

// Load average of last 1, 5, 15 minutes.
// See linux kernel Documentation/filesystems/proc.rst
func nodeLoadAvg() ([]*metric.Data, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, err
	}

	load, err := fs.LoadAvg()
	if err != nil {
		return nil, err
	}

	return []*metric.Data{
		metric.NewGaugeData("load1", load.Load1, "host exponentially averaged runnable and uninterruptible tasks; 1-minute time constant.", nil),
		metric.NewGaugeData("load5", load.Load5, "host exponentially averaged runnable and uninterruptible tasks; 5-minute time constant.", nil),
		metric.NewGaugeData("load15", load.Load15, "host exponentially averaged runnable and uninterruptible tasks; 15-minute time constant.", nil),
	}, nil
}

func containerLoadavg() ([]*metric.Data, error) {
	n, err := netlink.New()
	if err != nil {
		return nil, err
	}
	defer n.Stop()

	containers, err := pod.ContainersByType(pod.ContainerTypeNormal | pod.ContainerTypeSidecar)
	if err != nil {
		return nil, err
	}

	loadavgs := []*metric.Data{}
	for _, container := range containers {
		stats, err := n.GetCpuLoad(container.Hostname, paths.Path(subsystem.SubsystemCPU, container.CgroupPath))
		if err != nil {
			continue
		}

		loadavgs = append(loadavgs,
			metric.NewContainerGaugeData(container,
				"nr_running", float64(stats.NrRunning), "current runnable tasks in the container, including tasks executing on a CPU.", nil),
			metric.NewContainerGaugeData(container,
				"nr_uninterruptible", float64(stats.NrUninterruptible), "current container tasks in uninterruptible sleep.", nil))
	}

	return loadavgs, nil
}

func (c *loadavgCollector) Update() ([]*metric.Data, error) {
	var loadavgs []*metric.Data

	if cgroups.CgroupMode() == cgroups.Legacy {
		// continue for node loadavg if err
		if containersLoads, err := containerLoadavg(); err == nil {
			loadavgs = append(loadavgs, containersLoads...)
		}
	}

	data, err := nodeLoadAvg()
	if err != nil {
		return loadavgs, err
	}

	return append(loadavgs, data...), nil
}
