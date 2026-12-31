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
	"slices"
	"sync/atomic"

	"github.com/ccfos/huatuo/internal/matcher"
)

// Config holds autotracing configuration.
type Config struct {
	CPUIdle CPUIdleConfig

	CPUSys CPUSysConfig

	Dload DloadConfig

	IOTracing IOTracingConfig

	IRQTracing IRQTracingConfig

	MemoryBurst MemBurstConfig

	MemoryThresholdSnapshot MemoryThresholdSnapshotConfig
	SchedBlame              SchedBlameConfig

	// IssuesList for known issue filtering
	IssuesList [][]string
}

var currentConfig atomic.Pointer[Config]

func init() {
	currentConfig.Store(&Config{})
}

// Set atomically publishes an immutable copy of the autotracing config. A nil
// argument resets it to the zero value.
func Set(c *Config) {
	currentConfig.Store(c.Clone())
}

func configSnapshot() *Config {
	return currentConfig.Load()
}

// Validate rejects invalid autotracing settings.
func (c *Config) Validate() error {
	if _, err := c.CPUIdle.Filter.Build(); err != nil {
		return fmt.Errorf("CPUIdle.Filter: %w", err)
	}
	if err := c.CPUIdle.validateUserAndTotalThresholds(); err != nil {
		return err
	}
	if err := c.CPUSys.validateUserAndTotalThresholds(); err != nil {
		return err
	}
	if err := validateCPUProfileTool("CPUIdle", c.CPUIdle.ToolName); err != nil {
		return err
	}
	if err := validateCPUProfileTool("CPUSys", c.CPUSys.ToolName); err != nil {
		return err
	}

	if err := c.MemoryBurst.validate(); err != nil {
		return fmt.Errorf("validating memory burst: %w", err)
	}
	if err := matcher.ValidateClassifications(c.IssuesList); err != nil {
		return fmt.Errorf("validating issues list: %w", err)
	}
	if err := c.MemoryThresholdSnapshot.validate(); err != nil {
		return fmt.Errorf("validating memory threshold snapshot: %w", err)
	}
	if err := c.IOTracing.KernelLineMode.Validate(); err != nil {
		return fmt.Errorf("AutoTracing.IOTracing.KernelLineMode: %w", err)
	}
	if err := c.IRQTracing.validate(); err != nil {
		return fmt.Errorf("irq tracing: %w", err)
	}
	return nil
}

// Clone returns a deep copy suitable for immutable publication.
func (c *Config) Clone() *Config {
	if c == nil {
		return &Config{}
	}

	dst := *c
	dst.IssuesList = slices.Clone(c.IssuesList)
	for i := range dst.IssuesList {
		dst.IssuesList[i] = slices.Clone(c.IssuesList[i])
	}
	dst.CPUIdle = c.CPUIdle.clone()
	dst.SchedBlame = c.SchedBlame.clone()

	return &dst
}
