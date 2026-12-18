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

// ref: https://github.com/prometheus/node_exporter/tree/master/collector
//	- sockstat_linux.go

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
)

type sockstatCollector struct{}

var defaultHostPageSize = os.Getpagesize()

func sockstatMemoryBytes(pages, pageSize int) float64 {
	return float64(pages) * float64(pageSize)
}

func init() {
	tracing.RegisterEventTracing("sockstat", newSockstatCollector)
}

func newSockstatCollector() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &sockstatCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (c *sockstatCollector) Update() ([]*metric.Data, error) {
	log.Debugf("Updating sockstat metrics")

	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, err
	}

	// support the empty container
	if containers == nil {
		containers = make(map[string]*pod.Container)
	}
	// append host into containers
	containers[""] = nil

	var metrics []*metric.Data
	for _, container := range containers {
		m, err := c.procStatMetrics(container)
		if err != nil {
			return nil, fmt.Errorf("couldn't get sockstat metrics for container %v: %w", container, err)
		}
		metrics = append(metrics, m...)
	}

	log.Debugf("Updated sockstat metrics: %v", metrics)
	return metrics, nil
}

func (c *sockstatCollector) procStatMetrics(container *pod.Container) ([]*metric.Data, error) {
	pid := container.InitPidOrInitnsPid()

	// NOTE: non-standard using procfs.NewFS.
	fs, err := procfs.NewFS(filepath.Join(procfs.DefaultPath(), strconv.Itoa(pid)))
	if err != nil {
		return nil, err
	}

	// If IPv4 and/or IPv6 are disabled on this kernel, handle it gracefully.
	stat, err := fs.NetSockstat()
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		log.Debug("IPv4 sockstat statistics not found, skipping")
	default:
		return nil, err
	}

	if stat == nil { // nothing to do.
		return nil, nil
	}

	var metrics []*metric.Data

	// If sockstat contains the number of used sockets, export it.
	if stat.Used != nil {
		if container != nil {
			metrics = append(metrics,
				metric.NewContainerGaugeData(container, "sockets_used", float64(*stat.Used), "current allocated sockets reported by sockstat in the container network namespace.", nil))
		} else {
			metrics = append(metrics,
				metric.NewGaugeData("sockets_used", float64(*stat.Used), "current allocated sockets reported by sockstat in the host network namespace.", nil))
		}
	}

	// A name and optional value for a sockstat metric.
	type ssPair struct {
		name string
		v    *int
	}

	// Previously these metric names were generated directly from the file output.
	// In order to keep the same level of compatibility, we must map the fields
	// to their correct names.
	for i := range stat.Protocols {
		p := stat.Protocols[i]
		pairs := []ssPair{
			{
				name: "inuse",
				v:    &p.InUse,
			},
			{
				name: "orphan",
				v:    p.Orphan,
			},
			{
				name: "tw",
				v:    p.TW,
			},
			{
				name: "alloc",
				v:    p.Alloc,
			},
			{
				name: "mem",
				v:    p.Mem,
			},
			{
				name: "memory",
				v:    p.Memory,
			},
		}

		for _, pair := range pairs {
			if pair.v == nil {
				// This value is not set for this protocol; nothing to do.
				continue
			}

			// mem is only for the host environment.
			if container != nil && pair.name == "mem" {
				continue
			}

			if container != nil {
				metrics = append(metrics,
					metric.NewContainerGaugeData(container, fmt.Sprintf("%s_%s", p.Protocol, pair.name), float64(*pair.v),
						sockstatHelp(p.Protocol, pair.name), nil))
			} else {
				metrics = append(metrics,
					metric.NewGaugeData(fmt.Sprintf("%s_%s", p.Protocol, pair.name), float64(*pair.v),
						sockstatHelp(p.Protocol, pair.name), nil))
			}
		}

		// Also export mem_bytes values for sockets which have a mem value
		// stored in pages. Convert before multiplying to avoid integer overflow.
		if p.Mem != nil && container == nil {
			metrics = append(metrics,
				metric.NewGaugeData(fmt.Sprintf("%s_mem_bytes", p.Protocol),
					sockstatMemoryBytes(*p.Mem, defaultHostPageSize),
					sockstatHelp(p.Protocol, "mem_bytes"), nil))
		}
	}

	return metrics, nil
}

// Sockstat mixes namespace and global counts. TCP tw is global in v3.10 but
// per namespace in v6.6; the HELP must not promise one scope for every kernel.
// https://github.com/torvalds/linux/blob/v6.6/net/ipv4/proc.c
func sockstatHelp(protocol, field string) string {
	switch field {
	case "inuse":
		if protocol == "FRAG" {
			return "current IPv4 fragment reassembly queues."
		}
		return fmt.Sprintf("current IPv4 %s sockets in use in the network namespace.", protocol)
	case "orphan":
		return fmt.Sprintf("current %s sockets without a user-space file handle; kernel-wide count.", protocol)
	case "tw":
		return fmt.Sprintf("current %s TIME-WAIT sockets; namespace scope depends on kernel version.", protocol)
	case "alloc":
		return fmt.Sprintf("current allocated %s sockets; kernel-wide count.", protocol)
	case "mem":
		return fmt.Sprintf("current %s socket memory allocation in pages; kernel-wide count.", protocol)
	case "mem_bytes":
		return fmt.Sprintf("current %s socket memory allocation in bytes, converted from pages; kernel-wide count.", protocol)
	case "memory":
		if protocol == "FRAG" {
			return "current IPv4 fragment reassembly memory in bytes."
		}
	}
	return fmt.Sprintf("sockstat %s field %s; raw value, kernel-defined units and accounting.", protocol, field)
}
