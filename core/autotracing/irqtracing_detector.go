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
	"cmp"
	"math/bits"
	"slices"
	"time"

	"github.com/ccfos/huatuo/internal/procfs"
)

const (
	irqTracingModeSpike     = "spike"
	irqTracingModeSustained = "sustained"
)

type irqCPUState struct {
	total       uint64
	irq         uint64
	softIRQ     uint64
	samples     []int64
	next        int
	highSamples int64
}

type irqTracingMatch struct {
	mode       string
	selected   CPUIrqUsageStatus
	candidates []CPUIrqUsageStatus
}

type irqTracingDetector struct {
	cpus map[int64]*irqCPUState
}

func (s *irqCPUState) observe(total, irq, softIRQ uint64, config *IRQTracingConfig) {
	totalDelta := total - s.total
	interruptDelta, carry := bits.Add64(irq-s.irq, softIRQ-s.softIRQ, 0)
	valid := total > s.total && irq >= s.irq && softIRQ >= s.softIRQ &&
		carry == 0 && interruptDelta <= totalDelta
	s.total, s.irq, s.softIRQ = total, irq, softIRQ
	if !valid {
		s.samples = s.samples[:0]
		s.next = 0
		s.highSamples = 0
		return
	}

	high, low := bits.Mul64(interruptDelta, 100)
	quotient, _ := bits.Div64(high, low, totalDelta)
	percent := int64(quotient)
	if percent < config.PercentThreshold {
		s.highSamples = 0
	} else if s.highSamples < config.SampleThreshold {
		s.highSamples++
	}

	if int64(len(s.samples)) < max(2, config.SampleThreshold) {
		s.samples = append(s.samples, percent)
		return
	}
	s.samples[s.next] = percent
	s.next++
	if s.next == len(s.samples) {
		s.next = 0
	}
}

func (s *irqCPUState) percentAt(offset int) int64 {
	index := s.next - 1 - offset
	if index < 0 {
		index += len(s.samples)
	}
	return s.samples[index]
}

func (d *irqTracingDetector) Observe(
	cpus map[int64]procfs.CPUStat,
	sampledAt, nextTraceAt time.Time,
	config *IRQTracingConfig,
) (irqTracingMatch, bool) {
	if d.cpus == nil {
		d.cpus = make(map[int64]*irqCPUState, len(cpus))
	}
	var spikes, sustained int
	canTrace := !sampledAt.Before(nextTraceAt)
	for cpu, stat := range cpus {
		irq, softIRQ, total := procStatTicks(stat.IRQ), procStatTicks(stat.SoftIRQ), cpuTotalTicks(&stat)
		state, exists := d.cpus[cpu]
		if !exists {
			d.cpus[cpu] = &irqCPUState{total: total, irq: irq, softIRQ: softIRQ}
			continue
		}
		state.observe(total, irq, softIRQ, config)
		if !canTrace {
			continue
		}
		if state.spiked(config) {
			spikes++
		}
		if state.highSamples == config.SampleThreshold {
			sustained++
		}
	}

	// The state map now contains every observed CPU. Extra keys are offline CPUs.
	if len(d.cpus) > len(cpus) {
		for cpu := range d.cpus {
			if _, online := cpus[cpu]; !online {
				delete(d.cpus, cpu)
			}
		}
	}

	if spikes > 0 && spikes >= config.CPUsThreshold {
		return d.match(irqTracingModeSpike, spikes, config), true
	}
	if sustained > 0 && config.SampleThreshold > 0 {
		return d.match(irqTracingModeSustained, sustained, config), true
	}
	return irqTracingMatch{}, false
}

func (s *irqCPUState) spiked(config *IRQTracingConfig) bool {
	if len(s.samples) < 2 {
		return false
	}
	previous := s.percentAt(1)
	delta := s.percentAt(0) - previous
	return delta >= config.PercentDeltaThreshold &&
		(previous == 0 || 100*delta/previous >= config.RelativeIncreaseThreshold)
}

func (d *irqTracingDetector) match(mode string, count int, config *IRQTracingConfig) irqTracingMatch {
	spike := mode == irqTracingModeSpike
	baseline := int(config.SampleThreshold) - 1
	if spike {
		baseline = 1
	}

	candidates := make([]CPUIrqUsageStatus, 0, count)
	var selected CPUIrqUsageStatus
	var selectedScore int64
	for cpu, state := range d.cpus {
		if spike && !state.spiked(config) ||
			!spike && state.highSamples != config.SampleThreshold {
			continue
		}
		previous, current := state.percentAt(baseline), state.percentAt(0)
		candidate := CPUIrqUsageStatus{
			CPU:             int(cpu),
			PreviousPercent: previous,
			CurrentPercent:  current,
			DeltaPercent:    current - previous,
		}
		score := current
		if spike {
			score = candidate.DeltaPercent
		}
		if len(candidates) == 0 || score > selectedScore ||
			(score == selectedScore && candidate.CPU < selected.CPU) {
			selected = candidate
			selectedScore = score
		}
		candidates = append(candidates, candidate)
	}

	slices.SortFunc(candidates, func(a, b CPUIrqUsageStatus) int { return cmp.Compare(a.CPU, b.CPU) })
	return irqTracingMatch{
		mode:       mode,
		selected:   selected,
		candidates: candidates,
	}
}
