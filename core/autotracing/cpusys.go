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

package autotracing

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/profiling/flamegraph"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing(types.TracerNameCPUSys, newCPUSys)
}

func newCPUSys() (*tracing.EventTracingAttr, error) {
	cfg := &configSnapshot().CPUSys
	if err := cfg.validateTimingAndThresholds(); err != nil {
		return nil, err
	}

	return &tracing.EventTracingAttr{
		TracingData: &cpuSysTracing{
			interval:         time.Duration(cfg.Interval) * time.Second,
			minTraceInterval: time.Duration(cfg.IntervalTracing) * time.Second,
			traceDuration:    time.Duration(cfg.RunTracingToolTimeout) * time.Second,
			threshold: cpuSysThreshold{
				delta: cfg.DeltaSysThreshold,
				usage: cfg.SysThreshold,
			},
			userThreshold: cpuSysThreshold{
				usage: cfg.UserThreshold,
				delta: cfg.DeltaUserThreshold,
			},
			totalThreshold: cpuSysThreshold{
				usage: cfg.UsageThreshold,
				delta: cfg.DeltaUsageThreshold,
			},
		},
		Interval: 20,
		Flag:     tracing.FlagTracing,
	}, nil
}

type cpuUsage struct {
	system uint64
	total  uint64
	user   uint64
	busy   uint64
}

type cpuSysTracing struct {
	interval         time.Duration
	minTraceInterval time.Duration
	traceDuration    time.Duration
	threshold        cpuSysThreshold
	lastTraceAt      time.Time
	userThreshold    cpuSysThreshold
	totalThreshold   cpuSysThreshold
}

type cpuSysState struct {
	previousUsage      cpuUsage
	systemPercent      int64
	systemPercentDelta int64
	hasUsage           bool
	hasSystemPercent   bool
	userPercent        int64
	userPercentDelta   int64
	totalPercent       int64
	totalPercentDelta  int64
}

type cpuSysTracingData struct {
	SystemPercent               int64                  `json:"system_percent"`
	SystemPercentThreshold      int64                  `json:"system_percent_threshold"`
	SystemPercentDelta          int64                  `json:"system_percent_delta"`
	SystemPercentDeltaThreshold int64                  `json:"system_percent_delta_threshold"`
	FlameData                   []flamegraph.FrameData `json:"flamedata"`
	ProfileTool                 string                 `json:"profile_tool,omitempty"`
	UserPercent                 int64                  `json:"user_percent,omitempty"`
	UserPercentThreshold        int64                  `json:"user_percent_threshold,omitempty"`
	UserPercentDelta            int64                  `json:"user_percent_delta,omitempty"`
	UserPercentDeltaThreshold   int64                  `json:"user_percent_delta_threshold,omitempty"`
	TotalPercent                int64                  `json:"total_percent,omitempty"`
	TotalPercentThreshold       int64                  `json:"total_percent_threshold,omitempty"`
	TotalPercentDelta           int64                  `json:"total_percent_delta,omitempty"`
	TotalPercentDeltaThreshold  int64                  `json:"total_percent_delta_threshold,omitempty"`
}

type cpuSysThreshold struct {
	delta int64
	usage int64
}

func (t cpuSysThreshold) additionalTrigger(percent, delta int64) bool {
	return percent > t.usage && delta > t.delta
}

func readHostCPUTimes(statPath string) (cpuUsage, error) {
	stat, err := os.Open(statPath)
	if err != nil {
		return cpuUsage{}, fmt.Errorf("open CPU statistics %s: %w", statPath, err)
	}
	defer stat.Close()

	scanner := bufio.NewScanner(stat)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return cpuUsage{}, fmt.Errorf("read aggregate CPU counters from %s: %w", statPath, err)
		}
		return cpuUsage{}, fmt.Errorf("aggregate CPU counters are missing from %s", statPath)
	}

	fields := strings.Fields(scanner.Text())
	if len(fields) == 0 || fields[0] != "cpu" {
		return cpuUsage{}, fmt.Errorf("aggregate CPU counters are missing from the first line of %s", statPath)
	}
	if len(fields) < 5 {
		return cpuUsage{}, fmt.Errorf("aggregate CPU counters in %s require user, nice, system and idle", statPath)
	}

	// The user and nice counters already include guest time.
	names := [...]string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal"}
	var ticks [len(names)]uint64
	counterFields := fields[1:]
	for i, field := range counterFields[:min(len(counterFields), len(ticks))] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return cpuUsage{}, fmt.Errorf("parse aggregate CPU %s counter in %s: %w", names[i], statPath, err)
		}
		ticks[i] = value
	}

	user, system, idle := ticks[0]+ticks[1], ticks[2], ticks[3]
	iowait, irq, softIRQ, steal := ticks[4], ticks[5], ticks[6], ticks[7]
	// I/O wait and stolen time cannot be explained by a local CPU profile.
	busy := user + system + irq + softIRQ
	total := busy + idle + iowait + steal
	if total == 0 {
		return cpuUsage{}, fmt.Errorf("aggregate CPU counters are empty in %s", statPath)
	}

	return cpuUsage{
		system: system,
		total:  total,
		user:   user,
		busy:   busy,
	}, nil
}

func (s *cpuSysState) update(usage cpuUsage) bool {
	previousUsage := s.previousUsage
	s.previousUsage = usage
	if !s.hasUsage {
		s.hasUsage = true
		return false
	}

	// Counter rollback would underflow uint64 subtraction, so restart
	// percentage tracking from the current sample.
	if usage.system < previousUsage.system || usage.total < previousUsage.total ||
		usage.user < previousUsage.user || usage.busy < previousUsage.busy {
		*s = cpuSysState{
			previousUsage: usage,
			hasUsage:      true,
		}
		return false
	}

	systemDelta := usage.system - previousUsage.system
	totalDelta := usage.total - previousUsage.total
	userDelta := usage.user - previousUsage.user
	busyDelta := usage.busy - previousUsage.busy

	// System time is part of total CPU time, so a larger delta means the
	// sampled counters are inconsistent.
	if systemDelta > totalDelta || userDelta > totalDelta || busyDelta > totalDelta {
		*s = cpuSysState{
			previousUsage: usage,
			hasUsage:      true,
		}
		return false
	}

	// No CPU time elapsed, so this sample cannot produce a percentage.
	if totalDelta == 0 {
		return false
	}

	systemPercent := int64(100 * systemDelta / totalDelta)
	userPercent := int64(100 * userDelta / totalDelta)
	totalPercent := int64(100 * busyDelta / totalDelta)
	if !s.hasSystemPercent {
		s.hasSystemPercent = true
		s.systemPercent = systemPercent
		s.systemPercentDelta = 0
		s.userPercent = userPercent
		s.totalPercent = totalPercent
		return true
	}

	s.systemPercentDelta = systemPercent - s.systemPercent
	s.systemPercent = systemPercent
	s.userPercentDelta = userPercent - s.userPercent
	s.userPercent = userPercent
	s.totalPercentDelta = totalPercent - s.totalPercent
	s.totalPercent = totalPercent
	return true
}

func (c *cpuSysTracing) shouldTrace(state *cpuSysState, sampledAt time.Time) bool {
	if !c.lastTraceAt.IsZero() && sampledAt.Sub(c.lastTraceAt) < c.minTraceInterval {
		return false
	}

	exceedsThreshold := state.systemPercent > c.threshold.usage &&
		state.systemPercentDelta > c.threshold.delta
	exceedsThreshold = exceedsThreshold || c.userThreshold.additionalTrigger(state.userPercent, state.userPercentDelta) ||
		c.totalThreshold.additionalTrigger(state.totalPercent, state.totalPercentDelta)
	return exceedsThreshold
}

func (c *cpuSysTracing) saveCPUSysTrace(
	traceTime timeutil.Timestamp, sampledAt time.Time,
	state *cpuSysState,
	tool string,
	result profileResult,
) error {
	tracerData := cpuSysTracingData{
		SystemPercent:               state.systemPercent,
		SystemPercentThreshold:      c.threshold.usage,
		SystemPercentDelta:          state.systemPercentDelta,
		SystemPercentDeltaThreshold: c.threshold.delta,
		UserPercent:                 state.userPercent,
		UserPercentThreshold:        c.userThreshold.usage,
		UserPercentDelta:            state.userPercentDelta,
		UserPercentDeltaThreshold:   c.userThreshold.delta,
		TotalPercent:                state.totalPercent,
		TotalPercentThreshold:       c.totalThreshold.usage,
		TotalPercentDelta:           state.totalPercentDelta,
		TotalPercentDeltaThreshold:  c.totalThreshold.delta,
		FlameData:                   result.flameData,
		ProfileTool:                 tool,
	}

	if err := tracing.Save(&tracing.WriteRequest{
		TracerName:        types.TracerNameCPUSys,
		StartedTimestamp:  traceTime,
		ObservedTimestamp: timeutil.Timestamp{Time: sampledAt},
		TracerTaskID:      result.taskID,
		TracerID:          result.taskID,
		TracerData:        &tracerData,
		TracerRunType:     types.TracerRunTypeAutotracing,
	}); err != nil {
		return fmt.Errorf("save cpu system trace: %w", err)
	}
	return nil
}

func (c *cpuSysTracing) Start(ctx context.Context) error {
	// CPUSys needs only the aggregate CPU counters. Reading the first line
	// avoids the per-CPU and interrupt parsing done by procfs.FS.Stat.
	statPath := procfs.Path("stat")
	var state cpuSysState
	initialUsage, err := readHostCPUTimes(statPath)
	if err != nil {
		return err
	}
	state.update(initialUsage)

	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return types.ErrExitByCancelCtx
		case sampledAt := <-ticker.C:
			usage, err := readHostCPUTimes(statPath)
			if err != nil {
				return err
			}
			if !state.update(usage) {
				continue
			}
			log.Debug("sampled host cpu")
			if !c.shouldTrace(&state, sampledAt) {
				continue
			}

			traceTime := timeutil.Now()
			tool := configSnapshot().CPUSys.ToolName
			log.WithField("cpu_system_percent", state.systemPercent).
				WithField("tool", tool).
				WithField("cpu_system_delta", state.systemPercentDelta).
				WithField("cpu_user_percent", state.userPercent).
				WithField("cpu_total_percent", state.totalPercent).
				WithField("duration_seconds", int64(c.traceDuration/time.Second)).
				Info("starting system-wide cpu profiling")

			result, err := runProfileCommand(ctx, &profileRequest{
				started:  traceTime,
				tool:     tool,
				duration: c.traceDuration,
			})
			if err != nil {
				return err
			}
			if err := c.saveCPUSysTrace(traceTime, sampledAt, &state, tool, result); err != nil {
				return err
			}
			c.lastTraceAt = traceTime.Time
		}
	}
}
