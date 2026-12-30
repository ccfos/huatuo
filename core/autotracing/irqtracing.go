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
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	internalconfig "github.com/ccfos/huatuo/internal/config"
	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing(types.TracerNameIRQTracing, newIRQTracing)
}

func newIRQTracing() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &irqTracing{},
		// Interval is the framework-level error backoff: when irqtracing.Start
		// returns (e.g. /proc/stat read failure), the framework sleeps this long
		// before restarting. The sampling cadence is driven by
		// IRQTracing.SampleInterval inside Start, not by this field.
		Interval: 20,
		Flag:     tracing.FlagTracing,
	}, nil
}

type irqTracing struct {
	config             IRQTracingConfig
	sampleInterval     time.Duration
	intervalTracing    time.Duration
	traceDuration      time.Duration
	maxEventsPerSecond uint64
	detector           irqTracingDetector
	lastTraceAt        time.Time
}

type irqTracingData struct {
	Mode              string              `json:"mode"`
	ProfileCPU        int                 `json:"profile_cpu"`
	ProfileShouldCPUs []CPUIrqUsageStatus `json:"profile_should_cpus"`
	ProfileStatus     string              `json:"profile_status"`

	IRQPercent               int64  `json:"irq_percent"`
	IRQPercentThreshold      *int64 `json:"irq_percent_threshold,omitempty"`
	IRQPercentDelta          *int64 `json:"irq_percent_delta,omitempty"`
	IRQPercentDeltaThreshold *int64 `json:"irq_percent_delta_threshold,omitempty"`
	IRQCPUsThreshold         *int   `json:"irq_cpus_threshold,omitempty"`
	IRQSampleThreshold       *int64 `json:"irq_sample_threshold,omitempty"`
	IRQSampleIntervalSecs    int64  `json:"irq_sample_interval_secs"`
}

// CPUIrqUsageStatus records the IRQ utilization of a CPU that matched a tracing rule.
// PreviousPercent is the prior sample for a spike or the first sample in the sustained window.
type CPUIrqUsageStatus struct {
	CPU             int   `json:"cpu"`
	PreviousPercent int64 `json:"previous_usage"`
	CurrentPercent  int64 `json:"current_usage"`
	DeltaPercent    int64 `json:"delta_usage"`
}

func (c *irqTracing) applyConfig(config IRQTracingConfig) error {
	if err := config.validate(); err != nil {
		return fmt.Errorf("validate irq tracing config: %w", err)
	}

	c.sampleInterval = time.Duration(config.SampleInterval) * time.Second
	c.intervalTracing = time.Duration(config.IntervalTracing) * time.Second
	c.traceDuration = time.Duration(config.RunTracingToolTimeout) * time.Second
	c.maxEventsPerSecond = config.MaxEventsPerSecond
	c.config = config
	return nil
}

func (c *irqTracing) Start(ctx context.Context) error {
	if err := c.applyConfig(configSnapshot().IRQTracing); err != nil {
		return err
	}
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return fmt.Errorf("open procfs: %w", err)
	}

	// Keep the cooldown across runner restarts, but acquire a fresh CPU baseline.
	clear(c.detector.cpus)
	var lastSampleAt time.Time

	ticker := time.NewTicker(c.sampleInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return types.ErrExitByCancelCtx
		case <-ticker.C:
			stat, err := fs.Stat()
			if err != nil {
				return fmt.Errorf("read /proc/stat: %w", err)
			}

			sampledAt := time.Now()
			if !lastSampleAt.IsZero() && sampledAt.Sub(lastSampleAt)/c.sampleInterval >= 2 {
				clear(c.detector.cpus)
			}
			lastSampleAt = sampledAt

			match, ok := c.detector.Observe(stat.CPU, sampledAt, c.lastTraceAt.Add(c.intervalTracing), &c.config)
			if !ok {
				continue
			}

			c.lastTraceAt = sampledAt
			if err := c.buildTracingAndSave(ctx, match, sampledAt); err != nil {
				log.WithError(err).WithField("profile_cpu", match.selected.CPU).Warn("record IRQ autotracing event")
			}
			if time.Since(sampledAt) >= c.sampleInterval {
				// Profiling crossed a sampling interval. Resume with fresh baselines.
				clear(c.detector.cpus)
				ticker.Reset(c.sampleInterval)
			}
		}
	}
}

func (c *irqTracing) buildTracingAndSave(ctx context.Context, match irqTracingMatch, sampledAt time.Time) error {
	tracerID := observation.NewID()

	// Keep the event thresholds independent of future config loads.
	config := c.config
	data := irqTracingData{
		Mode:                  match.mode,
		ProfileCPU:            match.selected.CPU,
		ProfileShouldCPUs:     match.candidates,
		ProfileStatus:         "ready",
		IRQPercent:            match.selected.CurrentPercent,
		IRQSampleIntervalSecs: config.SampleInterval,
	}
	if match.mode == irqTracingModeSpike {
		delta := match.selected.DeltaPercent
		data.IRQPercentDelta = &delta
		data.IRQPercentDeltaThreshold = &config.PercentDeltaThreshold
		data.IRQCPUsThreshold = &config.CPUsThreshold
	} else {
		data.IRQPercentThreshold = &config.PercentThreshold
		data.IRQSampleThreshold = &config.SampleThreshold
	}

	started := timeutil.Now()
	if err := runIRQTracing(ctx, tracerID, started, data.ProfileCPU, c.traceDuration, c.maxEventsPerSecond); err != nil {
		data.ProfileStatus = "failed"
		log.WithError(err).WithField("tracer_id", tracerID).
			WithField("profile_cpu", data.ProfileCPU).Warn("IRQ profile collection failed")
	}

	if err := tracing.Save(&tracing.WriteRequest{
		TracerName:        types.TracerNameIRQTracing,
		TracerTaskID:      tracerID,
		TracerID:          tracerID,
		StartedTimestamp:  started,
		ObservedTimestamp: timeutil.Timestamp{Time: sampledAt},
		TracerRunType:     types.TracerRunTypeAutotracing,
		TracerData:        &data,
	}); err != nil {
		return fmt.Errorf("save IRQ autotracing event %s: %w", tracerID, err)
	}
	return nil
}

// runIRQTracing waits for query-visible profiling windows and their publication marker.
func runIRQTracing(
	parent context.Context,
	tracerID string, started timeutil.Timestamp,
	cpuID int,
	duration time.Duration,
	maxEventsPerSecond uint64,
) error {
	ctx, cancel := context.WithTimeout(parent, duration+30*time.Second)
	defer cancel()

	args := []string{
		"--bpf-path", filepath.Join(internalconfig.CoreBpfDir, "irqtracing.o"),
		"--cpu-list", strconv.Itoa(cpuID),
		"--duration", strconv.FormatInt(int64(duration/time.Second), 10),
		"--max-events-per-second-per-cpu", strconv.FormatUint(maxEventsPerSecond, 10),
		"--" + toolcli.FormatFlag, string(output.Stream),
		"--" + toolcli.SyncModeFlagName, "sync",
		"--" + toolcli.PathFlag, toolstream.DefaultSockPath,
		"--tracer-task-id", tracerID,
		"--tracer-started-timestamp", started.FormatUTC(),
	}

	result, err := executil.Run(ctx, executil.Spec{
		Path:           filepath.Join(internalconfig.CoreBinDir, types.TracerNameIRQTracing),
		Args:           args,
		MaxStderrBytes: 4 << 10,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("irqtracing timed out: %w", err)
		}
		diagnostic := bytes.TrimSpace(result.Stderr)
		if len(diagnostic) == 0 {
			return fmt.Errorf("irqtracing failed: %w", err)
		}
		return fmt.Errorf("irqtracing failed: %w: output=%q", err, diagnostic)
	}
	return nil
}
