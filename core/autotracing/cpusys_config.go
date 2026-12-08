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

import "fmt"

// CPUSysConfig holds host CPU autotracing configuration.
type CPUSysConfig struct {
	UserThreshold         int64  `default:"75"`
	DeltaUserThreshold    int64  `default:"45"`
	UsageThreshold        int64  `default:"90"`
	DeltaUsageThreshold   int64  `default:"55"`
	Tool                  string `default:"perf"`
	SysThreshold          int64  `default:"45"`
	DeltaSysThreshold     int64  `default:"20"`
	Interval              int64  `default:"10"`
	IntervalTracing       int64  `default:"1800"`
	RunTracingToolTimeout int64  `default:"10"`
}

func (c *CPUSysConfig) validateTimingAndThresholds() error {
	config := cpuTracingConfig{
		intervalSeconds:         c.Interval,
		minTraceIntervalSeconds: c.IntervalTracing,
		traceDurationSeconds:    c.RunTracingToolTimeout,
		systemThreshold:         c.SysThreshold,
		systemDeltaThreshold:    c.DeltaSysThreshold,
	}
	if err := config.validate(); err != nil {
		return fmt.Errorf("validate cpu system config: %w", err)
	}

	return c.validateUserAndTotalThresholds()
}

func (c *CPUSysConfig) validateUserAndTotalThresholds() error {
	for _, threshold := range []struct {
		name  string
		value int64
	}{
		{"UserThreshold", c.UserThreshold},
		{"DeltaUserThreshold", c.DeltaUserThreshold},
		{"UsageThreshold", c.UsageThreshold},
		{"DeltaUsageThreshold", c.DeltaUsageThreshold},
	} {
		if err := validateCPUPercentage(threshold.value); err != nil {
			return fmt.Errorf("CPUSys.%s: %w", threshold.name, err)
		}
	}
	return nil
}
