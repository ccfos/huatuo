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
	"strconv"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

type arpCollector struct{}

func init() {
	tracing.RegisterEventTracing("arp", newArp)
}

func newArp() (*tracing.EventTracingAttr, error) {
	if err := procfs.RequireFile("net/stat/arp_cache"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, types.ErrNotSupported
		}

		return nil, fmt.Errorf("check arp cache statistics support: %w", err)
	}

	return &tracing.EventTracingAttr{
		TracingData: &arpCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func nodeArpCacheEntries() ([]*metric.Data, error) {
	count, err := CountLines(procfs.Path("1/net/arp"))
	if err != nil {
		return nil, err
	}

	cache, err := procfs.NetArpCache()
	if err != nil {
		return nil, err
	}

	return []*metric.Data{
		metric.NewGaugeData("entries", float64(count-1), "current ARP entries in the host network namespace.", nil),
		metric.NewGaugeData("total", float64(cache.Stats["entries"]), "current ARP cache entries across host and container network namespaces.", nil),
	}, nil
}

func (c *arpCollector) Update() ([]*metric.Data, error) {
	var data []*metric.Data
	var errs []error

	containers, err := pod.NormalContainers()
	if err != nil {
		return nil, err
	}

	for _, container := range containers {
		count, err := CountLines(procfs.Path(strconv.Itoa(container.InitPid), "net/arp"))
		if err != nil {
			errs = append(errs, err)
			continue
		}

		data = append(data, metric.NewContainerGaugeData(container, "entries", float64(count-1), "current ARP entries in the container network namespace.", nil))
	}

	entries, err := nodeArpCacheEntries()
	if err != nil {
		errs = append(errs, err)
	}

	return append(data, entries...), errors.Join(errs...)
}
