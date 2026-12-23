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
	"time"

	"github.com/ccfos/huatuo/internal/memsnapshot"
)

// MemoryThresholdSnapshotConfig holds memory threshold snapshot settings.
type MemoryThresholdSnapshotConfig struct {
	ThresholdPercent       int `default:"90"`
	IntervalTracing        int `default:"300"`
	RunTracingToolTimeout  int `default:"2"`
	MaxMemoryObjectEntries int `default:"10"`
}

func (c *MemoryThresholdSnapshotConfig) validate() error {
	const maxTimeDuration = time.Duration(1<<63 - 1)

	if c.ThresholdPercent <= 0 || c.ThresholdPercent > 100 {
		return fmt.Errorf("threshold percent must be in [1, 100], got %d",
			c.ThresholdPercent)
	}
	for _, duration := range []struct {
		name  string
		value int
	}{
		{
			name:  "tracing interval seconds",
			value: c.IntervalTracing,
		},
		{
			name:  "tracing tool timeout seconds",
			value: c.RunTracingToolTimeout,
		},
	} {
		if duration.value <= 0 {
			return fmt.Errorf("%s must be positive", duration.name)
		}
		if uint64(duration.value) > uint64(maxTimeDuration)/uint64(time.Second) {
			return fmt.Errorf("%s overflows time.Duration: %d", duration.name,
				duration.value)
		}
	}
	if c.MaxMemoryObjectEntries <= 0 || c.MaxMemoryObjectEntries > memsnapshot.MaxMemoryObjectEntries {
		return fmt.Errorf("snapshot maximum memory object entries must be in [1, %d], got %d",
			memsnapshot.MaxMemoryObjectEntries, c.MaxMemoryObjectEntries)
	}
	return nil
}
