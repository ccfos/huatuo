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
	"fmt"

	"github.com/ccfos/huatuo/internal/procfs/blockdevice"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
)

const (
	sectorSize = 512

	blkIOStatReadRequestsMetric   = "read_requests_total"
	blkIOStatWriteRequestsMetric  = "write_requests_total"
	blkIOStatReadBytesMetric      = "read_bytes_total"
	blkIOStatWrittenBytesMetric   = "written_bytes_total"
	blkIOStatReadTimeMetric       = "read_time_seconds_total"
	blkIOStatWriteTimeMetric      = "write_time_seconds_total"
	blkIOStatWeightedIOTimeMetric = "weighted_io_time_seconds_total"
)

type blkIOStatCollector struct {
	devFS blockdevice.DiskstatsFS
}

func init() {
	tracing.RegisterEventTracing("blk_iostat", newBlkIOStat)
}

func newBlkIOStat() (*tracing.EventTracingAttr, error) {
	devFS, err := blockdevice.NewDiskstatsFS()
	if err != nil {
		return nil, fmt.Errorf("blk_iostat: init blockdevice fs: %w", err)
	}

	return &tracing.EventTracingAttr{
		TracingData: &blkIOStatCollector{devFS: devFS},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (c *blkIOStatCollector) Update() ([]*metric.Data, error) {
	diskstats, err := c.devFS.ProcDiskstats()
	if err != nil {
		return nil, fmt.Errorf("collect diskstats: %w", err)
	}
	if len(diskstats) == 0 {
		return nil, metric.ErrNoData
	}

	metrics := make([]*metric.Data, 0, len(diskstats)*7)
	for i := range diskstats {
		ds := &diskstats[i]
		deviceLabel := map[string]string{"disk": ds.DeviceName}

		metrics = append(
			metrics,
			metric.NewCounterData(
				blkIOStatReadRequestsMetric,
				float64(ds.ReadIOs),
				"cumulative completed block-device read requests.",
				deviceLabel,
			),
			metric.NewCounterData(
				blkIOStatWriteRequestsMetric,
				float64(ds.WriteIOs),
				"cumulative completed block-device write requests.",
				deviceLabel,
			),
			metric.NewCounterData(
				blkIOStatReadBytesMetric,
				float64(ds.ReadSectors)*sectorSize,
				"cumulative bytes read from the block device.",
				deviceLabel,
			),
			metric.NewCounterData(
				blkIOStatWrittenBytesMetric,
				float64(ds.WriteSectors)*sectorSize,
				"cumulative bytes written to the block device.",
				deviceLabel,
			),
			metric.NewCounterData(
				blkIOStatReadTimeMetric,
				float64(ds.ReadTicks)/1000,
				"cumulative time spent on completed block-device reads in seconds.",
				deviceLabel,
			),
			metric.NewCounterData(
				blkIOStatWriteTimeMetric,
				float64(ds.WriteTicks)/1000,
				"cumulative time spent on completed block-device writes in seconds.",
				deviceLabel,
			),
			// The rate of weighted I/O time is the mean number of requests in flight.
			metric.NewCounterData(
				blkIOStatWeightedIOTimeMetric,
				float64(ds.WeightedIOTicks)/1000,
				"cumulative weighted block-device I/O time in seconds.",
				deviceLabel,
			),
		)
	}

	return metrics, nil
}
