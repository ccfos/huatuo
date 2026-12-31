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

package events

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/symbol"
)

// Config holds event tracing configuration.
type Config struct {
	SchedTick struct {
		// 10ms
		IntervalThreshold uint64 `default:"10000000"`
	}

	MemoryReclaim struct {
		// 900ms
		BlockedThreshold uint64 `default:"900000000"`
	}

	NetRxLatency struct {
		Driver2NetRx             uint64                   `default:"5"`
		Driver2TCP               uint64                   `default:"10"`
		Driver2Userspace         uint64                   `default:"115"`
		ExcludedHostNetnamespace bool                     `default:"true"`
		Filter                   *matcher.ContainerFilter `toml:"Filter,omitempty"`
	}

	Dropwatch struct {
		KernelLineMode     symbol.KernelLineMode `default:"0"`
		Filter             string                `default:"tcp"`
		MaxEventsPerSecond uint64                `default:"100"`
		ExcludeContainers  []string
	}

	TCPRetransmit TCPRetransmitConfig

	Netdev struct {
		DeviceList []string
	}

	Ras struct {
		MceThrBackoff int64 `default:"1800"`
	}

	MthreadsGPU struct {
		MthreadsXidLevel MthreadsXidLevel `default:""`
	}

	IssuesList [][]string
}

var currentConfig atomic.Pointer[Config]

func init() {
	currentConfig.Store(&Config{})
}

// Set atomically publishes an immutable copy of the events config. A nil
// argument resets it to the zero value.
func Set(c *Config) {
	currentConfig.Store(c.Clone())
}

func configSnapshot() *Config {
	return currentConfig.Load()
}

// Validate rejects invalid event tracing settings.
func (c *Config) Validate() error {
	if err := c.Dropwatch.KernelLineMode.Validate(); err != nil {
		return fmt.Errorf("EventTracing.Dropwatch.KernelLineMode: %w", err)
	}
	if c.SchedTick.IntervalThreshold == 0 {
		return errors.New("scheduler tick interval threshold must be greater than zero")
	}
	if _, err := c.NetRxLatency.Filter.Build(); err != nil {
		return fmt.Errorf("NetRxLatency.Filter: %w", err)
	}
	if err := matcher.ValidateClassifications(c.IssuesList); err != nil {
		return fmt.Errorf("validating issues list: %w", err)
	}
	if level := c.MthreadsGPU.MthreadsXidLevel; level != "" &&
		level != mthreadsXidLevelNotify &&
		level != mthreadsXidLevelWarning &&
		level != mthreadsXidLevelFatal {
		return fmt.Errorf("mthreads_xid report level %q invalid", level)
	}

	return nil
}

// Clone returns a deep copy suitable for immutable publication.
func (c *Config) Clone() *Config {
	if c == nil {
		return &Config{}
	}

	dst := *c
	dst.NetRxLatency.Filter = c.NetRxLatency.Filter.Clone()
	dst.Dropwatch.ExcludeContainers = slices.Clone(c.Dropwatch.ExcludeContainers)
	dst.Netdev.DeviceList = slices.Clone(c.Netdev.DeviceList)
	dst.IssuesList = slices.Clone(c.IssuesList)
	for i := range dst.IssuesList {
		dst.IssuesList[i] = slices.Clone(c.IssuesList[i])
	}
	return &dst
}
