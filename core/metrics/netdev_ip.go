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

package collector

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

type (
	netdevIPv4Collector struct{}
	netdevIPv6Collector struct{}
)

func init() {
	tracing.RegisterEventTracing("netdev_ipv4", newNetdevIPv4Collector)
	tracing.RegisterEventTracing("netdev_ipv6", newNetdevIPv6Collector)
}

func newNetdevIPv4Collector() (*tracing.EventTracingAttr, error) {
	if err := requireIPStats("snmp"); err != nil {
		return nil, err
	}
	return &tracing.EventTracingAttr{
		TracingData: &netdevIPv4Collector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func newNetdevIPv6Collector() (*tracing.EventTracingAttr, error) {
	if err := requireIPStats("dev_snmp6"); err != nil {
		return nil, err
	}
	return &tracing.EventTracingAttr{
		TracingData: &netdevIPv6Collector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func requireIPStats(name string) error {
	if err := procfs.RequireFile("1", "net", name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return types.ErrNotSupported
		}
		return fmt.Errorf("check IP statistics %s: %w", name, err)
	}
	return nil
}

func collectIPNamespaces(read func(*pod.Container) ([]*metric.Data, error)) ([]*metric.Data, error) {
	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, err
	}
	metrics, err := read(nil)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, container := range containers {
		data, err := read(container)
		metrics = append(metrics, data...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return metrics, errors.Join(errs...)
}

func ipCounter(container *pod.Container, name string, value uint64, labels map[string]string) *metric.Data {
	help := name + " counter from Linux IP statistics."
	if container == nil {
		return metric.NewCounterData(name+"_total", float64(value), help, labels)
	}
	return metric.NewContainerCounterData(container, name+"_total", float64(value), help, labels)
}

func (c *netdevIPv4Collector) Update() ([]*metric.Data, error) {
	return collectIPNamespaces(c.namespaceStats)
}

// Linux exposes IPv4 IP and ICMP counters per network namespace. They
// cannot be attributed to individual devices or filtered by interface name.
func (*netdevIPv4Collector) namespaceStats(container *pod.Container) ([]*metric.Data, error) {
	pid := container.InitPidOrInitnsPid()
	path := procfs.Path(strconv.Itoa(pid), "net", "snmp")
	stats, err := parseNetStat(path, "Ip", "Icmp", "IcmpMsg")
	if err != nil {
		if container != nil && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read IPv4 statistics for pid %d: %w", pid, err)
	}
	if len(stats["Ip"]) == 0 {
		return nil, fmt.Errorf("missing IPv4 Ip fields in %s", path)
	}
	var metrics []*metric.Data
	var errs []error
	for protocol, fields := range stats {
		for field, raw := range fields {
			if protocol == "Ip" && (field == "Forwarding" || field == "DefaultTTL" || field == "ReasmTimeout") {
				continue
			}
			value, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				errs = append(errs, fmt.Errorf("parse %s %s%s: %w", path, protocol, field, err))
				continue
			}
			metrics = append(metrics, ipCounter(container, protocol+field, value, nil))
		}
	}
	return metrics, errors.Join(errs...)
}

func (c *netdevIPv6Collector) Update() ([]*metric.Data, error) {
	cfg := configSnapshot()
	filter, err := matcher.NewValueMatcher(cfg.NetdevStats.DeviceIncluded, cfg.NetdevStats.DeviceExcluded)
	if err != nil {
		return nil, fmt.Errorf("IPv6 interface filter: %w", err)
	}
	return collectIPNamespaces(func(container *pod.Container) ([]*metric.Data, error) {
		return c.namespaceStats(container, filter)
	})
}

func (*netdevIPv6Collector) namespaceStats(container *pod.Container, filter *matcher.ValueMatcher) ([]*metric.Data, error) {
	pid := container.InitPidOrInitnsPid()
	dir := procfs.Path(strconv.Itoa(pid), "net", "dev_snmp6")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		// IPv6 can be disabled in just this namespace.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list IPv6 interfaces for pid %d: %w", pid, err)
	}
	var metrics []*metric.Data
	var errs []error
	for _, entry := range entries {
		device := entry.Name()
		if !filter.Match(device) {
			continue
		}
		// Close each file before opening the next, even on parse failure.
		path := filepath.Join(dir, device)
		data, err := os.ReadFile(path)
		if err != nil {
			// A device may disappear after enumeration. Keep its siblings.
			errs = append(errs, fmt.Errorf("read IPv6 counters: %w", err))
			continue
		}
		labels := map[string]string{"device": device}
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				errs = append(errs, fmt.Errorf("malformed IPv6 counter in %s: %q", path, line))
				continue
			}
			name := fields[0]
			if name == "ifIndex" || name == "Ip6ReasmTimeout" {
				continue
			}
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				errs = append(errs, fmt.Errorf("parse %s %s: %w", path, name, err))
				continue
			}
			metrics = append(metrics, ipCounter(container, name, value, labels))
		}
	}
	return metrics, errors.Join(errs...)
}
