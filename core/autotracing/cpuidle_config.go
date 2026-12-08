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

	"github.com/ccfos/huatuo/internal/matcher"
)

// CPUIdleConfig holds container CPU autotracing configuration.
type CPUIdleConfig struct {
	Tool                  string                 `default:"perf"`
	UserThreshold         int64                  `default:"75"`
	SysThreshold          int64                  `default:"45"`
	UsageThreshold        int64                  `default:"90"`
	DeltaUserThreshold    int64                  `default:"45"`
	DeltaSysThreshold     int64                  `default:"20"`
	DeltaUsageThreshold   int64                  `default:"55"`
	Interval              int64                  `default:"10"`
	IntervalTracing       int64                  `default:"1800"`
	RunTracingToolTimeout int64                  `default:"10"`
	Filter                *ContainerFilterConfig `toml:"Filter"`
}

// ContainerFilterConfig is the serializable form of a container filter.
// It is converted to a *matcher.ContainerMatcher at runtime.
type ContainerFilterConfig struct {
	Included []*matcher.Rule `toml:"Included,omitempty"`
	Excluded []*matcher.Rule `toml:"Excluded,omitempty"`
}

// Build compiles the config into a ContainerMatcher.
// Returns nil, nil when the config is nil (no filtering).
func (c *ContainerFilterConfig) Build() (*matcher.ContainerMatcher, error) {
	if c == nil {
		return nil, nil
	}
	return matcher.NewContainerMatcherFromRules(c.Included, c.Excluded)
}

func validateCPUIdleConfig(
	intervalSeconds int64,
	minTraceIntervalSeconds int64,
	traceDurationSeconds int64,
	threshold cpuIdleThreshold,
) error {
	if err := validateCPUConfig(cpuTracingConfig{
		intervalSeconds:         intervalSeconds,
		minTraceIntervalSeconds: minTraceIntervalSeconds,
		traceDurationSeconds:    traceDurationSeconds,
		systemThreshold:         threshold.percent.system,
		systemDeltaThreshold:    threshold.delta.system,
	}); err != nil {
		return err
	}
	if err := validateCPUPercentage(threshold.percent.user); err != nil {
		return fmt.Errorf("user threshold: %w", err)
	}
	if err := validateCPUPercentage(threshold.percent.total); err != nil {
		return fmt.Errorf("total threshold: %w", err)
	}
	if err := validateCPUPercentage(threshold.delta.user); err != nil {
		return fmt.Errorf("user delta threshold: %w", err)
	}
	if err := validateCPUPercentage(threshold.delta.total); err != nil {
		return fmt.Errorf("total delta threshold: %w", err)
	}

	return nil
}

func (c *CPUIdleConfig) validateAdditionalThresholds() error {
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
			return fmt.Errorf("CPUIdle.%s: %w", threshold.name, err)
		}
	}
	return nil
}

func (c *CPUIdleConfig) clone() CPUIdleConfig {
	dst := *c
	if c.Filter != nil {
		filter := *c.Filter
		filter.Included = matcher.CloneRules(c.Filter.Included)
		filter.Excluded = matcher.CloneRules(c.Filter.Excluded)
		dst.Filter = &filter
	}

	return dst
}
