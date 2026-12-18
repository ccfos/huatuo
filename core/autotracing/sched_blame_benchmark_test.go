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
	"strconv"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/pkg/observation"
)

func BenchmarkDecodeSchedBlameBatch(b *testing.B) {
	packedSlices := make([]schedBlamePackedSlice, schedBlameMaxBatchSlices)
	for index := range packedSlices {
		packedSlices[index] = packSchedBlameSliceForTest(
			1_000,
			1<<uint(index%schedBlameBaseBitmapBits),
			uint16(index),
		)
		packedSlices[index].BitmapExtra[0] = 1 << uint(index%64)
	}
	raw := encodeSchedBlameBatchForTest(packedSlices, 0)
	record := new(schedBlameRecord)

	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for range b.N {
		if err := decodeSchedBlameRecord(raw, record); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSchedBlameHandlePackedSlice(b *testing.B) {
	const (
		targetCSSAddr     = 0x100
		competitorCSSAddr = 0x200
		targetCSSID       = 65
		competitorCSSID   = 1057
	)
	state := newSchedBlameStateForTest(0, targetCSSAddr)
	state.handleIdentity(&schedBlameIdentity{
		CSSID:    targetCSSID,
		CSSAddr:  targetCSSAddr,
		CgroupID: 1,
	})
	state.handleIdentity(&schedBlameIdentity{
		CSSID:    competitorCSSID,
		CSSAddr:  competitorCSSAddr,
		CgroupID: 1,
	})
	packedSlice := packSchedBlameSliceForTest(
		1_000,
		1<<schedBlameHighlightIndex,
		competitorCSSID,
	)
	packedSlice.BitmapExtra[0] = 1

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		state.handlePackedSlice(&packedSlice)
	}
}

func BenchmarkSchedBlameContentionMetrics(b *testing.B) {
	var targets [schedBlameMaxTargets]schedBlameTarget
	for index := range targets {
		id := strconv.Itoa(index)
		targets[index] = schedBlameTarget{
			cssAddr:     uint64(index + 1),
			cgroupID:    uint64(index + 1),
			containerID: id,
			container: &pod.Container{
				ID: id,
				Labels: map[string]any{
					observation.FieldContainerNamespace: "default",
				},
			},
		}
	}
	for _, scenario := range []struct {
		name    string
		publish bool
	}{
		{name: "evaluate"},
		{name: "evaluate_with_snapshot", publish: true},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			state := newSchedBlameState(0)
			if scenario.publish {
				state.contentionMetrics = &schedBlameMetricCollector{}
			}
			state.setTargets(&targets)
			config := schedBlameRuntimeConfig{externalAnomalyK: 1}
			b.ReportAllocs()
			for b.Loop() {
				for index := range targets {
					state.runtimeNsByTarget[index] = 750
					state.externalContentionNsByTarget[index] = 250
					state.internalContentionNsByTarget[index] = 375
				}
				_, err := state.evaluateExternalContentionRatiosWithDebug(
					time.Time{}, nil, nil, nil, &config, nil,
				)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("scrape_snapshot", func(b *testing.B) {
		collector := &schedBlameMetricCollector{}
		snapshot := make(schedBlameContentionSnapshot, len(targets))
		for index := range targets {
			snapshot[index] = schedBlameContentionSample{
				container:       targets[index].container,
				externalPercent: 25,
				internalPercent: 50,
				internalValid:   true,
			}
		}
		collector.latest.Store(&snapshot)
		b.ReportAllocs()
		for b.Loop() {
			data, err := collector.Update()
			if err != nil || len(data) != 2*schedBlameMaxTargets {
				b.Fatalf("scrape: got %d samples, error %v", len(data), err)
			}
		}
	})
}
