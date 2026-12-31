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
	"fmt"
	"math"

	"github.com/ccfos/huatuo/internal/symbol"
)

const maxIRQTracingEventsPerSecond = uint64(math.MaxUint32) * 2

// IRQTracingConfig configures IRQ utilization sampling and profiling.
type IRQTracingConfig struct {
	KernelLineMode        symbol.KernelLineMode `default:"0"`
	SampleInterval        int64                 `default:"2"`
	RunTracingToolTimeout int64                 `default:"3"`
	IntervalTracing       int64                 `default:"300"`
	MaxEventsPerSecond    uint64                `default:"1000"`
	// A spike requires at least CPUsThreshold CPUs to meet both increase thresholds
	// in one sample. PercentDeltaThreshold is measured in percentage points.
	// RelativeIncreaseThreshold is a percentage of the previous utilization.
	CPUsThreshold             int   `default:"3"`
	PercentDeltaThreshold     int64 `default:"20"`
	RelativeIncreaseThreshold int64 `default:"30"`
	// Sustained rule: fires when a single cpu's irq+softirq util stays
	// >= PercentThreshold for SampleThreshold consecutive samples.
	SampleThreshold  int64 `default:"10"`
	PercentThreshold int64 `default:"80"`
}

func (c *IRQTracingConfig) validate() error {
	if err := c.KernelLineMode.Validate(); err != nil {
		return fmt.Errorf("AutoTracing.IRQTracing.KernelLineMode: %w", err)
	}
	if err := validateTimerSeconds(c.SampleInterval); err != nil {
		return fmt.Errorf("SampleInterval: %w", err)
	}
	if err := validateTimerSeconds(c.IntervalTracing); err != nil {
		return fmt.Errorf("minimum trace interval: %w", err)
	}
	if err := validateProfileDurationSeconds(c.RunTracingToolTimeout); err != nil {
		return err
	}
	if c.MaxEventsPerSecond < 2 {
		return fmt.Errorf("max events per second must be at least 2, got %d", c.MaxEventsPerSecond)
	}
	if c.MaxEventsPerSecond > maxIRQTracingEventsPerSecond {
		return fmt.Errorf("max events per second must not exceed %d, got %d", maxIRQTracingEventsPerSecond, c.MaxEventsPerSecond)
	}
	if c.CPUsThreshold < 1 {
		return fmt.Errorf("CPUsThreshold must be at least 1, got %d", c.CPUsThreshold)
	}
	if err := validateCPUPercentage(c.PercentDeltaThreshold); err != nil {
		return fmt.Errorf("PercentDeltaThreshold: %w", err)
	}
	if c.RelativeIncreaseThreshold < 0 {
		return fmt.Errorf("relative increase threshold must not be negative, got %d",
			c.RelativeIncreaseThreshold)
	}
	if c.SampleThreshold < 1 {
		return fmt.Errorf("SampleThreshold must be at least 1, got %d", c.SampleThreshold)
	}
	if err := validateCPUPercentage(c.PercentThreshold); err != nil {
		return fmt.Errorf("PercentThreshold: %w", err)
	}
	return nil
}
