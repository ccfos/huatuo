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
	"errors"
	"fmt"
	"io/fs"

	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

type tcpMemory struct{}

func init() {
	tracing.RegisterEventTracing("tcp_memory", newTcpMemory)
}

func newTcpMemory() (*tracing.EventTracingAttr, error) {
	if err := procfs.RequireFile("sys/net/ipv4/tcp_mem"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, types.ErrNotSupported
		}

		return nil, fmt.Errorf("check tcp memory statistics support: %w", err)
	}

	return &tracing.EventTracingAttr{
		TracingData: &tcpMemory{},
		Flag:        tracing.FlagMetric,
	}, nil
}

type tcpMemoryStat struct {
	memoryPages float64
	memoryBytes float64
	memoryLimit float64
}

func tcpMemoryLimit(values []int) (float64, error) {
	if len(values) < 3 {
		return 0, fmt.Errorf("tcp memory sysctl returned %d values, want at least 3", len(values))
	}
	return float64(values[2]), nil
}

func parseTcpMemory() (*tcpMemoryStat, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, err
	}

	values, err := fs.SysctlInts("net.ipv4.tcp_mem")
	if err != nil {
		return nil, err
	}
	memoryLimit, err := tcpMemoryLimit(values)
	if err != nil {
		return nil, err
	}

	stat4, err := fs.NetSockstat()
	if err != nil {
		return nil, err
	}

	for _, p := range stat4.Protocols {
		if p.Protocol != "TCP" {
			continue
		}

		if p.Mem != nil {
			return &tcpMemoryStat{
				memoryPages: float64(*p.Mem),
				memoryBytes: float64(*p.Mem) * float64(defaultHostPageSize),
				memoryLimit: memoryLimit, // tcpMemLimit
			}, nil
		}

		break
	}

	return nil, fmt.Errorf("not found")
}

func (c *tcpMemory) Update() ([]*metric.Data, error) {
	stats, err := parseTcpMemory()
	if err != nil {
		return nil, err
	}

	usagePercent := float64(0)
	if stats.memoryLimit > 0 {
		// The metric is published in percent, so keep alert thresholds such as
		// usage_percent > 80 meaningful.
		usagePercent = stats.memoryPages / stats.memoryLimit * 100
	}

	return []*metric.Data{
		metric.NewGaugeData("usage_pages", stats.memoryPages, "current host TCP socket memory allocation in pages.", nil),
		metric.NewGaugeData("usage_bytes", stats.memoryBytes, "current host TCP socket memory allocation in bytes.", nil),
		metric.NewGaugeData("limit_pages", stats.memoryLimit, "host TCP memory high watermark in pages, from the third tcp_mem value.", nil),
		metric.NewGaugeData("usage_percent", usagePercent, "host TCP memory allocation as a percentage of the tcp_mem high watermark; 0 when the watermark is zero.", nil),
	}, nil
}
