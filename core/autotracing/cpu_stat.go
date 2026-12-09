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
	"math"

	"github.com/ccfos/huatuo/internal/procfs"
)

func procStatTicks(seconds float64) uint64 {
	// Recover integer ticks using the same USER_HZ as procfs.
	const userHZ = 100
	return uint64(math.Round(seconds * userHZ))
}

func cpuTotalTicks(stat *procfs.CPUStat) uint64 {
	// User and nice already include guest time.
	return procStatTicks(stat.User) + procStatTicks(stat.Nice) + procStatTicks(stat.System) +
		procStatTicks(stat.Idle) + procStatTicks(stat.Iowait) + procStatTicks(stat.IRQ) +
		procStatTicks(stat.SoftIRQ) + procStatTicks(stat.Steal)
}
