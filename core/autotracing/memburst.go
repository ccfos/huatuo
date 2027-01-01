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
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing(types.TracerNameMemBurst, newMemBurst)
}

func newMemBurst() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &memBurstTracing{},
		Interval:    10,
		Flag:        tracing.FlagTracing,
	}, nil
}

type (
	memBurstTracing struct {
		snapshotJobs chan *burstSnapshotJob
	}
	MemoryTracingData struct {
		TopMemoryUsage   []*processMemInfo      `json:"top_memory_usage"`
		ProcessSnapshots []burstProcessSnapshot `json:"process_snapshots,omitempty"`
		SnapshotReason   string                 `json:"snapshot_reason,omitempty"`
	}
)

// pass required keys and readMemInfo will return their values according to /proc/meminfo
func readMemInfo(requiredKeys map[string]bool) (map[string]int, error) {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return parseMemInfo(file, requiredKeys)
}

func parseMemInfo(reader io.Reader, requiredKeys map[string]bool) (map[string]int, error) {
	results := make(map[string]int)
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.Trim(fields[0], ":")
		if _, ok := requiredKeys[key]; ok {
			value, err := strconv.Atoi(strings.Trim(fields[1], " kB"))
			if err != nil {
				return nil, err
			}
			results[key] = value
			if len(results) == len(requiredKeys) {
				break
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	for key := range requiredKeys {
		if _, ok := results[key]; !ok {
			return nil, fmt.Errorf("required memory info key %q is missing", key)
		}
	}

	return results, nil
}

func checkAndRecordMemoryUsage(currentIndex *int, isHistoryFull *bool,
	memTotal int, history []int, historySamples, topNProcesses int,
	burstRatio float64, anonThreshold int,
) ([]*processMemInfo, error) {
	memInfo, err := readMemInfo(map[string]bool{
		"Active(anon)":   true,
		"Inactive(anon)": true,
	})
	if err != nil {
		return []*processMemInfo{}, fmt.Errorf("read memory info: %w", err)
	}
	currentSum := memInfo["Active(anon)"] + memInfo["Inactive(anon)"]
	history[*currentIndex] = currentSum
	if *currentIndex == historySamples-1 {
		*isHistoryFull = true
	}
	*currentIndex = (*currentIndex + 1) % historySamples
	log.Debugf("Checked memory status. active_anon=%v KiB inactive_anon=%v KiB\n", memInfo["Active(anon)"], memInfo["Inactive(anon)"])
	if *isHistoryFull {
		oldestSum := history[*currentIndex] // current index is the oldest element
		if float64(currentSum) >= burstRatio*float64(oldestSum) && currentSum >= (anonThreshold*memTotal/100) {
			topProcesses, err := topMemoryProcesses(topNProcesses, memoryRSS)
			if err == nil {
				return topProcesses, nil
			}
			log.Errorf("Fail to getTopMemoryProcesses")
			return []*processMemInfo{}, err
		}
	}
	return []*processMemInfo{}, nil
}

// Core function
func (c *memBurstTracing) Start(ctx context.Context) error {
	cfg := configSnapshot()
	if err := cfg.MemoryBurst.validate(); err != nil {
		return err
	}

	var err error

	historySamples := cfg.MemoryBurst.SlidingWindowLength
	sampleInterval := cfg.MemoryBurst.Interval
	intervalTracing := cfg.MemoryBurst.IntervalTracing
	topNProcesses := cfg.MemoryBurst.DumpProcessMaxNum
	burstRatio := (float64(cfg.MemoryBurst.DeltaMemoryBurst)/100.0 + 1)
	anonThreshold := cfg.MemoryBurst.DeltaAnonThreshold

	memInfo, err := readMemInfo(map[string]bool{"MemTotal": true})
	if err != nil {
		log.Infof("Error reading MemTotal from memory info: %v\n", err)
		return err
	}
	memTotal := memInfo["MemTotal"]
	workerCtx, stopWorker := context.WithCancel(ctx)
	c.snapshotJobs = make(chan *burstSnapshotJob, 1)
	workerDone := make(chan struct{})
	go c.runBurstSnapshots(workerCtx, workerDone)
	defer func() { close(c.snapshotJobs); stopWorker(); <-workerDone }()
	history := make([]int, historySamples) // circular buffer
	var currentIndex int
	var isHistoryFull bool // don't check memory burst until we have enough data
	lastReportTime := time.Now().Add(-24 * time.Hour)
	_, err = checkAndRecordMemoryUsage(&currentIndex, &isHistoryFull, memTotal, history, historySamples, topNProcesses, burstRatio, anonThreshold)
	if err != nil {
		log.Errorf("Fail to checkAndRecordMemoryUsage")
		return err
	}

	ticker := time.NewTicker(time.Duration(sampleInterval) * time.Second)
	defer ticker.Stop()

	for {
		var topProcesses []*processMemInfo
		var sampledAt time.Time
		for len(topProcesses) == 0 {
			select {
			case <-ctx.Done():
				log.Info("Caller request to stop")
				return nil
			case sampledAt = <-ticker.C:
				topProcesses, err = checkAndRecordMemoryUsage(&currentIndex, &isHistoryFull, memTotal, history, historySamples, topNProcesses, burstRatio, anonThreshold)
				if err != nil {
					log.Errorf("Fail to checkAndRecordMemoryUsage")
					return err
				}
			}
		}

		currentTime := timeutil.Now()
		diff := currentTime.Sub(lastReportTime).Seconds()
		if diff < float64(intervalTracing) {
			continue
		}
		lastReportTime = currentTime.Time
		c.enqueueBurst(ctx, &burstSnapshotJob{
			processes: topProcesses,
			started:   currentTime.Time,
			observed:  sampledAt,
		})
	}
}
