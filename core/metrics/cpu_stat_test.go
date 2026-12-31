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

package collector

import (
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ccfos/huatuo/internal/pod"
)

func TestDurationNanoseconds(t *testing.T) {
	tests := []struct {
		name  string
		raw   map[string]uint64
		want  uint64
		valid bool
	}{
		{
			name:  "nanoseconds",
			raw:   map[string]uint64{"time": 42},
			want:  42,
			valid: true,
		},
		{
			name:  "microseconds",
			raw:   map[string]uint64{"time_usec": 42},
			want:  42_000,
			valid: true,
		},
		{
			name:  "nanoseconds take precedence",
			raw:   map[string]uint64{"time": 42, "time_usec": 7},
			want:  42,
			valid: true,
		},
		{
			name: "missing",
			raw:  map[string]uint64{},
		},
		{
			name: "microseconds overflow",
			raw:  map[string]uint64{"time_usec": math.MaxUint64/1000 + 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, valid := durationNanoseconds(tt.raw, "time", "time_usec")
			if got != tt.want || valid != tt.valid {
				t.Fatalf("durationNanoseconds() = (%d, %t), want (%d, %t)", got, valid, tt.want, tt.valid)
			}
		})
	}
}

func TestCalculateWaitPercent(t *testing.T) {
	tests := []struct {
		name     string
		previous cpuStat
		current  cpuStat
		want     float64
		valid    bool
	}{
		{
			name:     "normal increase",
			previous: cpuStat{waitSum: 100, cpuTotal: 100},
			current:  cpuStat{waitSum: 200, cpuTotal: 400},
			want:     25,
			valid:    true,
		},
		{
			name:     "no activity",
			previous: cpuStat{waitSum: 100, cpuTotal: 100},
			current:  cpuStat{waitSum: 100, cpuTotal: 100},
			valid:    true,
		},
		{
			name:     "wait counter reset",
			previous: cpuStat{waitSum: 100, cpuTotal: 100},
			current:  cpuStat{waitSum: 10, cpuTotal: 200},
		},
		{
			name:     "CPU counter reset",
			previous: cpuStat{waitSum: 100, cpuTotal: 100},
			current:  cpuStat{waitSum: 200, cpuTotal: 10},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, valid := calculateWaitPercent(&tt.current, &tt.previous)
			if got != tt.want || valid != tt.valid {
				t.Fatalf("calculateWaitPercent() = (%v, %t), want (%v, %t)", got, valid, tt.want, tt.valid)
			}
		})
	}
}

func TestNewCPUStatSample(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name             string
		raw              map[string]uint64
		want             cpuStat
		wantAvailability cpuStatAvailability
	}{
		{
			name: "cgroup v1",
			raw: map[string]uint64{
				"nr_throttled":   1,
				"throttled_time": 2,
				"wait_sum":       3,
				"nr_bursts":      4,
				"burst_time":     5,
			},
			want: cpuStat{
				nrThrottled:   1,
				throttledTime: 2,
				waitSum:       3,
				nrBursts:      4,
				burstTime:     5,
				cpuTotal:      6,
				lastUpdate:    now,
			},
			wantAvailability: cpuStatAvailability{
				waitPercent:   true,
				nrThrottled:   true,
				throttledTime: true,
				nrBursts:      true,
				burstTime:     true,
			},
		},
		{
			name: "cgroup v2",
			raw: map[string]uint64{
				"nr_throttled":   1,
				"throttled_usec": 2,
				"nr_bursts":      4,
				"burst_usec":     5,
			},
			want: cpuStat{
				nrThrottled:   1,
				throttledTime: 2_000,
				nrBursts:      4,
				burstTime:     5_000,
				cpuTotal:      6,
				lastUpdate:    now,
			},
			wantAvailability: cpuStatAvailability{
				nrThrottled:   true,
				throttledTime: true,
				nrBursts:      true,
				burstTime:     true,
			},
		},
		{
			name:             "missing fields",
			raw:              map[string]uint64{},
			want:             cpuStat{cpuTotal: 6, lastUpdate: now},
			wantAvailability: cpuStatAvailability{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, availability := newCPUStatSample(tt.raw, 6, now)
			if got != tt.want {
				t.Fatalf("newCPUStatSample() stat = %+v, want %+v", got, tt.want)
			}
			if availability != tt.wantAvailability {
				t.Fatalf("newCPUStatSample() availability = %+v, want %+v", availability, tt.wantAvailability)
			}
		})
	}
}

type cpuStatCgroup struct {
	cpuUsageCgroup
	raw   map[string]uint64
	reads int
}

func (c *cpuStatCgroup) CpuStatRaw(string) (map[string]uint64, error) {
	c.reads++
	return c.raw, nil
}

func TestCPUStatUpdateDataCacheRetainsAvailabilityOnSubSecondScrape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cg := &cpuStatCgroup{raw: map[string]uint64{
			"wait_sum":       100,
			"nr_throttled":   0,
			"throttled_usec": 10,
		}}
		collector := cpuStatCollector{cgroup: cg}
		var cache cpuStatCache
		check := func(want cpuStatAvailability, reads int) {
			t.Helper()
			got, err := collector.updateDataCache(&cache, &pod.Container{})
			if err != nil || got != want || cg.reads != reads {
				t.Fatalf("got (%+v, %v), %d reads, want %+v, %d reads", got, err, cg.reads, want, reads)
			}
		}

		// Counter metrics are available even before the first wait delta.
		first := cpuStatAvailability{
			nrThrottled:   true,
			throttledTime: true,
		}
		check(first, 1)
		time.Sleep(900 * time.Millisecond)
		check(first, 1)

		// A cache hit must not postpone the next refresh.
		time.Sleep(100 * time.Millisecond)
		cg.raw = map[string]uint64{
			"wait_sum":   1100,
			"nr_bursts":  2,
			"burst_usec": 5,
		}
		cg.usage.Usage = 3
		second := cpuStatAvailability{
			waitPercent: true,
			nrBursts:    true,
			burstTime:   true,
		}
		check(second, 2)
		check(second, 2)
		if cache.waitPercent != 25 || cache.burstTime != 5000 {
			t.Fatalf("unexpected cached sample: %+v", cache)
		}

		// A counter reset suppresses the percentage on both reads.
		time.Sleep(time.Second)
		cg.raw["wait_sum"] = 1
		second.waitPercent = false
		check(second, 3)
		check(second, 3)
	})
}
