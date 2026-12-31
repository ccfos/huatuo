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

package schedblame

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"sync/atomic"
	"time"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	schedBlameExternalContentionRatioHistorySize = 600
	schedBlameExternalMinimumSamples             = 60
	schedBlameExternalPercentile                 = 99
	schedBlameTopExternalCompetitors             = 10
	schedBlameContainerIDPrefixLength            = 13
	schedBlamePercentScale                       = 100.0
)

type Observation struct {
	TracerName        string             `json:"tracer_name"`
	ContainerID       string             `json:"container_id,omitempty"`
	ObservedTimestamp timeutil.Timestamp `json:"observed_timestamp"`
	TracerData        Contention         `json:"tracer_data"`
}
type Contention struct {
	BootID     string `json:"boot_id,omitempty"`
	CPUCSSAddr string `json:"cpu_css_addr"`
	CgroupID   string `json:"cgroup_id"`
	CgroupPath string `json:"cgroup_path,omitempty"`

	TargetContainerID                  string       `json:"target_container_id,omitempty"`
	TargetContainerName                string       `json:"target_container_name,omitempty"`
	IntervalSecs                       int          `json:"interval_secs"`
	SliceDropPercent                   uint32       `json:"slice_drop_percent"`
	CurrentExternalContentionPercent   float64      `json:"current_external_contention_percent"`
	CurrentInternalContentionPercent   *float64     `json:"current_internal_contention_percent"`
	HistoricalP99Percent               float64      `json:"historical_p99_percent"`
	ExternalContentionP99Factor        float64      `json:"external_contention_p99_factor"`
	ExternalContentionThresholdPercent float64      `json:"external_contention_threshold_percent"`
	TargetRuntimeNs                    uint64       `json:"target_runtime_ns"`
	InternalContentionNs               uint64       `json:"internal_contention_ns"`
	ExternalContentionNs               uint64       `json:"external_contention_ns"`
	ThrottledTimeNs                    uint64       `json:"throttled_time_ns"`
	TopExternalCompetitors             []Competitor `json:"top_external_competitors"`
}

type Competitor struct {
	CgroupPath string                `json:"cgroup_path,omitempty"`
	CPUCSSAddr string                `json:"cpu_css_addr"`
	CgroupID   string                `json:"cgroup_id"`
	Metadata   *observation.Metadata `json:"metadata,omitempty"`

	ContainerID   string `json:"container_id,omitempty"`
	ContainerName string `json:"container_name,omitempty"`
	ChargeNs      uint64 `json:"charge_ns"`
}

type schedBlameExternalContentionRatioHistory struct {
	values [schedBlameExternalContentionRatioHistorySize]float64
	next   int
	count  int
}

func (history *schedBlameExternalContentionRatioHistory) add(value float64) {
	history.values[history.next] = value
	history.next = (history.next + 1) % len(history.values)
	if history.count < len(history.values) {
		history.count++
	}
}

func (history *schedBlameExternalContentionRatioHistory) p99(
	scratch *[schedBlameExternalContentionRatioHistorySize]float64,
) (float64, bool) {
	if history.count < schedBlameExternalMinimumSamples {
		return 0, false
	}
	values := scratch[:history.count]
	copy(values, history.values[:history.count])
	sort.Float64s(values)
	rank := (schedBlameExternalPercentile*len(values) + 100 - 1) / 100
	return values[rank-1], true
}

type schedBlameExternalCompetitorCharge struct {
	ref      cgroups.CSSRef
	chargeNs uint64
}

type schedBlameExternalEvent struct {
	targetIndex                      uint8
	currentExternalContentionRatio   float64
	currentInternalContentionRatio   float64
	internalSampleValid              bool
	historicalP99                    float64
	externalContentionP99Factor      float64
	externalContentionRatioThreshold float64
	targetRuntimeNs                  uint64
	internalContentionNs             uint64
	externalContentionNs             uint64
	throttledTimeNs                  uint64
	externalCompetitors              []schedBlameExternalCompetitorCharge
}

func schedBlameRatioToPercent(value float64) float64 {
	return value * schedBlamePercentScale
}

func schedBlameSuperMonitorLogFields(
	sample *schedBlameSuperMonitorSample,
) string {
	if !sample.valid {
		return "supermonitor_waitrate_percent=N/A"
	}
	return fmt.Sprintf(
		"supermonitor_waitrate_percent=%.4f%%",
		schedBlameRatioToPercent(sample.waitrate),
	)
}

func schedBlameRatioLogValue(value float64, available bool) string {
	if !available {
		return "N/A"
	}
	return fmt.Sprintf("%.4f%%", schedBlameRatioToPercent(value))
}

func (state *schedBlameState) logExternalContentionRatio(
	config *schedBlameRuntimeConfig,
	targetIndex int,
	runtime, internal, external, throttled uint64,
	currentExternal, currentInternal, historicalP99, threshold float64,
	externalContentionP99Factor float64,
	historySamples int,
	externalSampleValid, internalSampleValid, ready, emitted bool,
	superMonitorSample *schedBlameSuperMonitorSample,
) {
	if !config.diagnostic ||
		targetIndex != schedBlameHighlightIndex {
		return
	}
	target := state.targets[targetIndex]
	cssID := "N/A"
	if target.cssKnown {
		cssID = fmt.Sprintf("%d", target.cssID)
	}
	superMonitorFields := schedBlameSuperMonitorLogFields(superMonitorSample)
	log.Debugf(
		"sched-blame: external ratio highlight container=%s id=%s dense_id=%d css_id=%s %s external_sample_valid=%t internal_sample_valid=%t current_external_percent=%s current_internal_percent=%s history_samples=%d p99_percent=%s k=%.3f threshold_percent=%s runtime_ns=%d internal_contention_ns=%d external_contention_ns=%d throttled_time_ns=%d ready=%t emitted=%t",
		target.name,
		schedBlameShortID(target.containerID),
		targetIndex,
		cssID,
		superMonitorFields,
		externalSampleValid,
		internalSampleValid,
		schedBlameRatioLogValue(currentExternal, externalSampleValid),
		schedBlameRatioLogValue(currentInternal, internalSampleValid),
		historySamples,
		schedBlameRatioLogValue(historicalP99, ready),
		externalContentionP99Factor,
		schedBlameRatioLogValue(threshold, ready),
		runtime,
		internal,
		external,
		throttled,
		ready,
		emitted,
	)
}

func (state *schedBlameState) topExternalCompetitors(
	targetIndex int,
) []schedBlameExternalCompetitorCharge {
	retired := state.retiredChargeNs[targetIndex]
	chargeByRef := make(map[cgroups.CSSRef]uint64, len(retired))
	maps.Copy(chargeByRef, retired)
	for competitorCSSID := 0; competitorCSSID < schedBlameMaxCSSIDs; competitorCSSID++ {
		if !state.cssKnown[competitorCSSID] {
			continue
		}
		chargeIndex := schedBlameExternalChargeIndex(
			uint16(competitorCSSID),
			targetIndex,
		)
		charge := state.externalChargeNsMatrix[chargeIndex]
		if charge == 0 {
			continue
		}
		ref := state.cssRefs[competitorCSSID]
		if ref.CSSAddr == 0 || ref.CgroupID == 0 {
			continue
		}
		chargeByRef[ref] += charge
	}
	competitors := make([]schedBlameExternalCompetitorCharge, 0,
		len(chargeByRef))
	for ref, charge := range chargeByRef {
		competitors = append(competitors, schedBlameExternalCompetitorCharge{
			ref:      ref,
			chargeNs: charge,
		})
	}
	sort.Slice(competitors, func(i, j int) bool {
		if competitors[i].chargeNs != competitors[j].chargeNs {
			return competitors[i].chargeNs > competitors[j].chargeNs
		}
		if competitors[i].ref.CSSAddr != competitors[j].ref.CSSAddr {
			return competitors[i].ref.CSSAddr < competitors[j].ref.CSSAddr
		}
		return competitors[i].ref.CgroupID < competitors[j].ref.CgroupID
	})
	if len(competitors) > schedBlameTopExternalCompetitors {
		competitors = competitors[:schedBlameTopExternalCompetitors]
	}
	return competitors
}

func (state *schedBlameState) evaluateExternalContentionRatios() []schedBlameExternalEvent {
	config := DefaultConfig().runtime()
	events, _ := state.evaluateExternalContentionRatiosWithDebug(
		time.Time{},
		nil,
		nil,
		nil,
		&config,
	)
	return events
}

func (state *schedBlameState) evaluateExternalContentionRatiosWithDebug(
	occurredAt time.Time,
	writeIntervals func(*IntervalBatch) error,
	superMonitorSamples map[uint64]schedBlameSuperMonitorSample,
	uploader *schedBlameUploader,
	config *schedBlameRuntimeConfig,
) ([]schedBlameExternalEvent, error) {
	var scratch [schedBlameExternalContentionRatioHistorySize]float64
	externalContentionP99Factor := config.externalContentionP99Factor
	externalEvents := make([]schedBlameExternalEvent, 0)
	var debugSamples []schedBlameExternalRatioDebugSample
	if writeIntervals != nil {
		debugSamples = make([]schedBlameExternalRatioDebugSample, 0,
			state.activeTargetCount())
	}
	var contentionSnapshot *Snapshot
	if state.contentionMetrics != nil {
		contentionSnapshot = new(Snapshot)
		*contentionSnapshot = make(Snapshot, 0, state.activeTargetCount())
	}

	for targetIndex := range state.targets {
		if !state.activeTargetBitmap.contains(targetIndex) {
			continue
		}
		target := state.targets[targetIndex]
		superMonitorSample := superMonitorSamples[target.cssAddr]
		runtime := state.runtimeNsByTarget[targetIndex]
		internal := state.internalContentionNsByTarget[targetIndex]
		external := state.externalContentionNsByTarget[targetIndex]
		throttled := state.throttledTimeNsByTarget[targetIndex]
		externalDemand := runtime + external
		history := &state.externalContentionRatioHistory[targetIndex]
		historicalP99, ready := history.p99(&scratch)
		externalContentionRatioThreshold := historicalP99 * externalContentionP99Factor
		externalSampleValid := externalDemand != 0
		internalSampleValid := runtime != 0
		currentExternalContentionRatio := 0.0
		currentInternalContentionRatio := 0.0
		if externalSampleValid {
			currentExternalContentionRatio = float64(external) /
				float64(externalDemand)
		}
		if internalSampleValid {
			currentInternalContentionRatio = float64(internal) /
				float64(runtime)
		}
		if contentionSnapshot != nil && externalSampleValid {
			*contentionSnapshot = append(*contentionSnapshot, MetricSample{
				Ref:             cgroups.CSSRef{CSSAddr: target.cssAddr, CgroupID: target.cgroupID},
				ExternalPercent: schedBlameRatioToPercent(currentExternalContentionRatio),
				InternalPercent: schedBlameRatioToPercent(currentInternalContentionRatio),
				InternalValid:   internalSampleValid,
			})
		}
		breached := externalSampleValid && ready && historicalP99 > 0 &&
			currentExternalContentionRatio > externalContentionRatioThreshold
		emitted := false
		var externalEvent schedBlameExternalEvent
		if breached {
			externalEvent = schedBlameExternalEvent{
				targetIndex:                      uint8(targetIndex),
				currentExternalContentionRatio:   currentExternalContentionRatio,
				currentInternalContentionRatio:   currentInternalContentionRatio,
				internalSampleValid:              internalSampleValid,
				historicalP99:                    historicalP99,
				externalContentionP99Factor:      externalContentionP99Factor,
				externalContentionRatioThreshold: externalContentionRatioThreshold,
				targetRuntimeNs:                  runtime,
				internalContentionNs:             internal,
				externalContentionNs:             external,
				throttledTimeNs:                  throttled,
				externalCompetitors:              state.topExternalCompetitors(targetIndex),
			}
			externalEvents = append(externalEvents, externalEvent)
			if uploader != nil {
				emitted = state.enqueueExternalEvent(
					&externalEvent,
					occurredAt,
					uploader,
					config.sliceDropPercent,
				)
			}
		}
		state.logExternalContentionRatio(
			config,
			targetIndex,
			runtime,
			internal,
			external,
			throttled,
			currentExternalContentionRatio,
			currentInternalContentionRatio,
			historicalP99,
			externalContentionRatioThreshold,
			externalContentionP99Factor,
			history.count,
			externalSampleValid,
			internalSampleValid,
			ready,
			emitted,
			&superMonitorSample,
		)
		if writeIntervals != nil {
			debugSamples = append(
				debugSamples,
				state.newExternalRatioDebugSample(
					targetIndex,
					runtime,
					internal,
					external,
					throttled,
					currentExternalContentionRatio,
					currentInternalContentionRatio,
					historicalP99,
					externalContentionRatioThreshold,
					externalContentionP99Factor,
					history.count,
					externalSampleValid,
					internalSampleValid,
					ready,
					breached,
					emitted,
					&superMonitorSample,
				),
			)
		}
		if externalSampleValid {
			// The current second must not influence its own threshold.
			history.add(currentExternalContentionRatio)
		}
	}
	if contentionSnapshot != nil {
		state.contentionMetrics(contentionSnapshot)
	}
	var debugWriteErr error
	if writeIntervals != nil && len(debugSamples) != 0 {
		debugWriteErr = writeIntervals(&IntervalBatch{
			bootID:    state.bootID,
			timestamp: occurredAt,
			samples:   debugSamples,
		})
	}

	clear(state.runtimeNsByTarget[:])
	clear(state.internalContentionNsByTarget[:])
	clear(state.externalContentionNsByTarget[:])
	clear(state.throttledTimeNsByTarget[:])
	clear((*state.externalChargeNsMatrix)[:])
	clear(state.retiredChargeNs[:])
	return externalEvents, debugWriteErr
}

func schedBlameShortID(value string) string {
	if len(value) <= schedBlameContainerIDPrefixLength {
		return value
	}
	return value[:schedBlameContainerIDPrefixLength]
}

type schedBlameUpload struct {
	request *Observation
}

type schedBlameUploader struct {
	writeErr     error // Published by run when done closes.
	queue        chan schedBlameUpload
	done         chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	write        func(context.Context, *Observation) error
	drainTimeout time.Duration
	dropped      atomic.Uint64
}

func newSchedBlameUploader(
	write func(context.Context, *Observation) error,
) *schedBlameUploader {
	ctx, cancel := context.WithCancel(context.Background())
	uploader := &schedBlameUploader{
		queue: make(chan schedBlameUpload,
			schedBlameUploadQueueCapacity),
		done:         make(chan struct{}),
		ctx:          ctx,
		cancel:       cancel,
		write:        write,
		drainTimeout: schedBlameUploadDrainTimeout,
	}
	go uploader.run()
	return uploader
}

func (uploader *schedBlameUploader) run() {
	defer close(uploader.done)
	for upload := range uploader.queue {
		if err := uploader.write(uploader.ctx, upload.request); err != nil {
			if uploader.writeErr == nil {
				uploader.writeErr = err
			}
			if uploader.ctx.Err() != nil {
				uploader.dropped.Add(1)
			} else {
				log.Warnf("sched-blame: save external event: %v", err)
			}
		}
		if uploader.ctx.Err() != nil {
			for range uploader.queue {
				uploader.dropped.Add(1)
			}
			return
		}
	}
}

func (uploader *schedBlameUploader) enqueue(
	upload schedBlameUpload,
) bool {
	select {
	case uploader.queue <- upload:
		return true
	default:
		uploader.dropped.Add(1)
		return false
	}
}

func (uploader *schedBlameUploader) close() error {
	defer uploader.cancel()
	close(uploader.queue)
	timer := time.NewTimer(uploader.drainTimeout)
	defer timer.Stop()
	select {
	case <-uploader.done:
		if uploader.writeErr != nil {
			return fmt.Errorf("write sched-blame output: %w", uploader.writeErr)
		}
		if n := uploader.dropped.Load(); n != 0 {
			return fmt.Errorf("sched-blame dropped %d queued events", n)
		}
		return nil
	case <-timer.C:
		return fmt.Errorf("drain sched-blame output within %s: %w", uploader.drainTimeout, context.DeadlineExceeded)
	}
}

func (uploader *schedBlameUploader) stats() (int, int, uint64) {
	if uploader == nil {
		return 0, 0, 0
	}
	return len(uploader.queue), cap(uploader.queue), uploader.dropped.Load()
}

func (state *schedBlameState) enqueueExternalEvent(
	externalEvent *schedBlameExternalEvent,
	occurredAt time.Time,
	uploader *schedBlameUploader,
	sliceDropPercent uint32,
) bool {
	targetIndex := int(externalEvent.targetIndex)
	if targetIndex >= MaxGroups ||
		!state.activeTargetBitmap.contains(targetIndex) {
		return false
	}
	target := state.targets[targetIndex]

	items := make([]Competitor, 0,
		len(externalEvent.externalCompetitors))
	for _, competitor := range externalEvent.externalCompetitors {
		var path string
		for i := range state.targets {
			candidate := &state.targets[i]
			if candidate.cssAddr == competitor.ref.CSSAddr && candidate.cgroupID == competitor.ref.CgroupID {
				path = candidate.cgroupPath
				break
			}
		}
		items = append(items, Competitor{
			CgroupPath: path,
			CPUCSSAddr: kernaddr.Format(competitor.ref.CSSAddr), CgroupID: kernaddr.Format(competitor.ref.CgroupID),
			ChargeNs: competitor.chargeNs,
		})
	}
	var currentInternalContentionPercent *float64
	if externalEvent.internalSampleValid {
		value := schedBlameRatioToPercent(
			externalEvent.currentInternalContentionRatio,
		)
		currentInternalContentionPercent = &value
	}
	payload := Contention{
		BootID: state.bootID, CPUCSSAddr: kernaddr.Format(target.cssAddr), CgroupID: kernaddr.Format(target.cgroupID), CgroupPath: target.cgroupPath,
		TargetContainerID:   schedBlameShortID(target.containerID),
		TargetContainerName: target.name,
		IntervalSecs:        1,
		SliceDropPercent:    sliceDropPercent,
		CurrentExternalContentionPercent: schedBlameRatioToPercent(
			externalEvent.currentExternalContentionRatio,
		),
		CurrentInternalContentionPercent: currentInternalContentionPercent,
		HistoricalP99Percent: schedBlameRatioToPercent(
			externalEvent.historicalP99,
		),
		ExternalContentionP99Factor: externalEvent.externalContentionP99Factor,
		ExternalContentionThresholdPercent: schedBlameRatioToPercent(
			externalEvent.externalContentionRatioThreshold,
		),
		TargetRuntimeNs:        externalEvent.targetRuntimeNs,
		InternalContentionNs:   externalEvent.internalContentionNs,
		ExternalContentionNs:   externalEvent.externalContentionNs,
		ThrottledTimeNs:        externalEvent.throttledTimeNs,
		TopExternalCompetitors: items,
	}
	return uploader.enqueue(schedBlameUpload{
		request: &Observation{
			TracerName:        types.TracerNameSchedBlameExternal,
			ContainerID:       target.containerID,
			ObservedTimestamp: timeutil.Timestamp{Time: occurredAt},
			TracerData:        payload,
		},
	})
}
