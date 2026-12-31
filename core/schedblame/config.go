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

package schedblame

import (
	"errors"
	"fmt"
	"math"
	"os"
	"time"
)

type Config struct {
	SliceDropPercent            uint32
	ExternalContentionP99Factor float64
	SliceBatchMaxSize           uint32
	PerfPerCPUBufferBytes       uint32
	PerfWakeupWatermarkBytes    uint32
	PerfQueueMaxRecords         int
	PerfQueueDrainIntervalMs    uint32
}

func DefaultConfig() Config {
	return Config{
		ExternalContentionP99Factor: 1,
		SliceBatchMaxSize:           128,
		PerfPerCPUBufferBytes:       512 * 1024,
		PerfWakeupWatermarkBytes:    8192,
		PerfQueueMaxRecords:         8192,
		PerfQueueDrainIntervalMs:    100,
	}
}

func (c Config) Validate() error {
	if c.SliceDropPercent > 99 {
		return fmt.Errorf("slice drop percent must be in 0..99, got %d", c.SliceDropPercent)
	}
	if math.IsNaN(c.ExternalContentionP99Factor) || math.IsInf(c.ExternalContentionP99Factor, 0) ||
		c.ExternalContentionP99Factor < 0 {
		return fmt.Errorf("external contention P99 factor must be finite and nonnegative, got %v", c.ExternalContentionP99Factor)
	}
	if c.SliceBatchMaxSize < 1 || c.SliceBatchMaxSize > 128 {
		return fmt.Errorf("slice batch max size must be in 1..128, got %d", c.SliceBatchMaxSize)
	}
	if c.PerfPerCPUBufferBytes == 0 {
		return errors.New("perf event per-CPU buffer bytes must be positive")
	}
	if c.PerfWakeupWatermarkBytes == 0 {
		return errors.New("perf event watermark bytes must be positive")
	}
	effectiveBufferBytes := schedBlameEffectivePerfBufferBytes(
		c.PerfPerCPUBufferBytes,
		uint32(os.Getpagesize()),
	)
	if uint64(c.PerfWakeupWatermarkBytes) >= effectiveBufferBytes {
		return fmt.Errorf(
			"perf event watermark bytes %d must be smaller than effective per-CPU buffer bytes %d",
			c.PerfWakeupWatermarkBytes,
			effectiveBufferBytes,
		)
	}
	if c.PerfQueueMaxRecords <= 0 {
		return errors.New("perf queue max records must be positive")
	}
	if c.PerfQueueDrainIntervalMs < 1 || c.PerfQueueDrainIntervalMs > 1000 {
		return fmt.Errorf("perf queue drain interval must be in 1..1000 ms, got %d", c.PerfQueueDrainIntervalMs)
	}
	return nil
}

func schedBlameEffectivePerfBufferBytes(requested, pageSize uint32) uint64 {
	pages := (uint64(requested) + uint64(pageSize) - 1) / uint64(pageSize)
	capacityPages := uint64(1)
	for capacityPages < pages {
		capacityPages <<= 1
	}
	return capacityPages * uint64(pageSize)
}

type schedBlameRuntimeConfig struct {
	diagnostic                  bool
	sliceDropPercent            uint32
	externalContentionP99Factor float64
	sliceBatchMaxSize           uint32
	perfPerCPUBufferBytes       uint32
	perfWakeupWatermarkBytes    uint32
	perfQueueMaxRecords         int
	queueDrainInterval          time.Duration
}

func (c Config) runtime() schedBlameRuntimeConfig {
	return schedBlameRuntimeConfig{
		sliceDropPercent:            c.SliceDropPercent,
		externalContentionP99Factor: c.ExternalContentionP99Factor,
		sliceBatchMaxSize:           c.SliceBatchMaxSize,
		perfPerCPUBufferBytes:       c.PerfPerCPUBufferBytes,
		perfWakeupWatermarkBytes:    c.PerfWakeupWatermarkBytes,
		perfQueueMaxRecords:         c.PerfQueueMaxRecords,
		queueDrainInterval:          time.Duration(c.PerfQueueDrainIntervalMs) * time.Millisecond,
	}
}
