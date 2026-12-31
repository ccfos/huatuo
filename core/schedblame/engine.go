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
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	cebpf "github.com/cilium/ebpf"
	"github.com/sirupsen/logrus"

	ibpf "github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/pkg/types"
)

type schedBlameRunner struct {
	bpf                            ibpf.BPF
	config                         schedBlameRuntimeConfig
	detach                         func() error
	reader                         *schedBlamePerfReader
	state                          *schedBlameState
	uploader                       *schedBlameUploader
	updates                        <-chan Selection
	queueDrainInterval             time.Duration
	lastEvaluation                 time.Time
	lastStatus                     time.Time
	lastPerfSubmissionFailures     uint64
	lastPerfSubmissionFailedSlices uint64
	lastPerfRecordsLost            uint64
	writeIntervals                 func(*IntervalBatch) error
	superMonitorSampler            *schedBlameSuperMonitorSampler

	lastDebugStats                      time.Time
	lastDebugPerfSubmissionFailures     uint64
	lastDebugPerfSubmissionFailedSlices uint64
	lastDebugThrottleSubmissionFailures uint64
	lastDebugPerfRecordsLost            uint64
	lastDebugSliceBatchRecords          uint64
	lastDebugSlices                     uint64
	lastDebugUploadDrops                uint64
	attributionInvalid                  bool
}

func (runner *schedBlameRunner) drain() error {
	return runner.reader.Drain(runner.state.handleRecord)
}

func (runner *schedBlameRunner) publishTargets(
	targets *[MaxGroups]schedBlameTarget,
) error {
	if err := publishSchedBlameTargets(runner.bpf, runner.state, targets); err != nil {
		runner.attributionInvalid = true
		return err
	}
	return nil
}

func schedBlameCounterDelta(current, previous uint64) uint64 {
	if current < previous {
		return current
	}
	return current - previous
}

func schedBlamePressurePercent(used, capacity uint64) float64 {
	if capacity == 0 {
		return 0
	}
	return float64(used) * 100 / float64(capacity)
}

func schedBlameSliceBatchFillPercent(
	slices uint64,
	batchRecords uint64,
	sliceBatchMaxSize uint32,
) float64 {
	if batchRecords == 0 || sliceBatchMaxSize == 0 {
		return 0
	}
	return float64(slices) * 100 /
		float64(batchRecords*uint64(sliceBatchMaxSize))
}

func (runner *schedBlameRunner) maybeLogTransportStats(now time.Time) {
	if log.GetLevel() < logrus.DebugLevel ||
		now.Sub(runner.lastDebugStats) < schedBlameDebugInterval {
		return
	}

	perfSubmissionFailures, err := readSchedBlameCounter(
		runner.bpf,
		"n_perf_submission_failures",
	)
	if err != nil {
		runner.lastDebugStats = now
		return
	}
	perfSubmissionFailedSlices, err := readSchedBlameCounter(
		runner.bpf,
		"n_perf_submission_failed_slices",
	)
	if err != nil {
		runner.lastDebugStats = now
		return
	}
	throttleSubmissionFailures, err := readSchedBlameCounter(
		runner.bpf,
		"n_throttle_event_submission_failures",
	)
	if err != nil {
		runner.lastDebugStats = now
		return
	}
	perfRecordsLost := runner.reader.LostSamples()
	sliceBatchRecords := runner.reader.deliveredSliceBatchRecords()
	slices := runner.reader.deliveredSlices()
	perfSubmissionFailureDelta := schedBlameCounterDelta(
		perfSubmissionFailures,
		runner.lastDebugPerfSubmissionFailures,
	)
	perfSubmissionFailedSliceDelta := schedBlameCounterDelta(
		perfSubmissionFailedSlices,
		runner.lastDebugPerfSubmissionFailedSlices,
	)
	throttleSubmissionFailureDelta := schedBlameCounterDelta(
		throttleSubmissionFailures,
		runner.lastDebugThrottleSubmissionFailures,
	)
	perfRecordsLostDelta := schedBlameCounterDelta(
		perfRecordsLost,
		runner.lastDebugPerfRecordsLost,
	)
	sliceBatchRecordDelta := schedBlameCounterDelta(
		sliceBatchRecords,
		runner.lastDebugSliceBatchRecords,
	)
	sliceDelta := schedBlameCounterDelta(
		slices,
		runner.lastDebugSlices,
	)
	pressure := runner.reader.takePressureStats()
	uploadQueueLength, uploadQueueCapacity, uploadDrops := runner.uploader.stats()
	uploadDropDelta := schedBlameCounterDelta(
		uploadDrops,
		runner.lastDebugUploadDrops,
	)

	perfRingPeakPercent := "unavailable"
	if pressure.perfSupported {
		perfRingPeakPercent = fmt.Sprintf(
			"%.1f%%",
			schedBlamePressurePercent(
				pressure.perfPeakBytes,
				pressure.perfCapacityBytes,
			),
		)
	}
	log.Debugf(
		"sched-blame: transport interval perf_submission_failures=%d perf_submission_failed_slices=%d throttle_event_submission_failures=%d perf_records_lost=%d slice_batch_records=%d slices=%d slice_batch_fill_pct=%.1f%% perf_ring_peak_pct=%s perf_ring_peak_bytes=%d perf_ring_capacity_bytes=%d go_queue_peak_pct=%.1f%% go_queue_peak_records=%d go_queue_capacity_records=%d upload_queue_records=%d upload_queue_capacity=%d upload_drops=%d",
		perfSubmissionFailureDelta,
		perfSubmissionFailedSliceDelta,
		throttleSubmissionFailureDelta,
		perfRecordsLostDelta,
		sliceBatchRecordDelta,
		sliceDelta,
		schedBlameSliceBatchFillPercent(
			sliceDelta,
			sliceBatchRecordDelta,
			runner.config.sliceBatchMaxSize,
		),
		perfRingPeakPercent,
		pressure.perfPeakBytes,
		pressure.perfCapacityBytes,
		schedBlamePressurePercent(
			pressure.queuePeakRecords,
			pressure.queueCapacity,
		),
		pressure.queuePeakRecords,
		pressure.queueCapacity,
		uploadQueueLength,
		uploadQueueCapacity,
		uploadDropDelta,
	)

	runner.lastDebugStats = now
	runner.lastDebugPerfSubmissionFailures = perfSubmissionFailures
	runner.lastDebugPerfSubmissionFailedSlices = perfSubmissionFailedSlices
	runner.lastDebugThrottleSubmissionFailures = throttleSubmissionFailures
	runner.lastDebugPerfRecordsLost = perfRecordsLost
	runner.lastDebugSliceBatchRecords = sliceBatchRecords
	runner.lastDebugSlices = slices
	runner.lastDebugUploadDrops = uploadDrops
}

func (runner *schedBlameRunner) evaluate(now time.Time) error {
	superMonitorSamples := runner.sampleHighlightedSuperMonitor()
	_, err := runner.state.evaluateExternalContentionRatiosWithDebug(
		now,
		runner.writeIntervals,
		superMonitorSamples,
		runner.uploader,
		&runner.config,
	)
	runner.lastEvaluation = now
	return err
}

func (runner *schedBlameRunner) maybeEvaluate(now time.Time) error {
	if now.Sub(runner.lastEvaluation) < schedBlameEvaluationInterval {
		return nil
	}
	return runner.evaluate(now)
}

func (runner *schedBlameRunner) sampleHighlightedSuperMonitor() map[uint64]schedBlameSuperMonitorSample {
	if !runner.config.diagnostic {
		runner.superMonitorSampler.retain(nil)
		return nil
	}
	activeContainerIDs := make(map[string]struct{})
	samples := make(map[uint64]schedBlameSuperMonitorSample)
	target := runner.state.targets[schedBlameHighlightIndex]
	if !target.active() {
		runner.superMonitorSampler.retain(activeContainerIDs)
		return samples
	}
	activeContainerIDs[target.containerID] = struct{}{}
	samples[target.cssAddr] = runner.superMonitorSampler.sample(
		target.containerID,
		target.cgroupPath,
		cgroups.CSSRef{CSSAddr: target.cssAddr, CgroupID: target.cgroupID},
	)
	runner.superMonitorSampler.retain(activeContainerIDs)
	return samples
}

func (runner *schedBlameRunner) maybeReportStatus(now time.Time) {
	if now.Sub(runner.lastStatus) < schedBlameStatusInterval {
		return
	}

	perfSubmissionFailures, submissionErr := readSchedBlameCounter(
		runner.bpf,
		"n_perf_submission_failures",
	)
	if submissionErr != nil {
		log.Warnf("sched-blame: read perf submission failures: %v",
			submissionErr)
	} else {
		delta := schedBlameCounterDelta(
			perfSubmissionFailures,
			runner.lastPerfSubmissionFailures,
		)
		if delta != 0 {
			log.Warnf(
				"sched-blame: perf submission failures total=%d delta=%d",
				perfSubmissionFailures,
				delta,
			)
		}
		runner.lastPerfSubmissionFailures = perfSubmissionFailures
	}
	perfSubmissionFailedSlices, failedSliceErr := readSchedBlameCounter(
		runner.bpf,
		"n_perf_submission_failed_slices",
	)
	if failedSliceErr != nil {
		log.Warnf("sched-blame: read failed submitted slices: %v",
			failedSliceErr)
	} else {
		delta := schedBlameCounterDelta(
			perfSubmissionFailedSlices,
			runner.lastPerfSubmissionFailedSlices,
		)
		if delta != 0 {
			log.Warnf(
				"sched-blame: failed submitted slices total=%d delta=%d",
				perfSubmissionFailedSlices,
				delta,
			)
		}
		runner.lastPerfSubmissionFailedSlices = perfSubmissionFailedSlices
	}
	perfRecordsLost := runner.reader.LostSamples()
	perfRecordsLostDelta := schedBlameCounterDelta(
		perfRecordsLost,
		runner.lastPerfRecordsLost,
	)
	if perfRecordsLostDelta != 0 {
		log.Warnf("sched-blame: perf records lost total=%d delta=%d",
			perfRecordsLost, perfRecordsLostDelta)
	}
	runner.lastPerfRecordsLost = perfRecordsLost
	sampled, _ := readSchedBlameCounter(runner.bpf, "n_sampled_slices")
	filtered, _ := readSchedBlameCounter(
		runner.bpf,
		"n_slice_probability_drops",
	)
	cssOverflow, _ := readSchedBlameCounter(runner.bpf, "n_css_overflow")
	durationOverflow, _ := readSchedBlameCounter(
		runner.bpf,
		"n_duration_overflow",
	)
	throttleSubmissionFailures, _ := readSchedBlameCounter(
		runner.bpf,
		"n_throttle_event_submission_failures",
	)
	throttleDurationOverflow, _ := readSchedBlameCounter(
		runner.bpf,
		"n_throttle_duration_overflow",
	)
	invalidThrottleDuration, _ := readSchedBlameCounter(
		runner.bpf,
		"n_invalid_throttle_duration",
	)
	invalidRunnableNr, _ := readSchedBlameCounter(
		runner.bpf,
		"n_invalid_runnable_nr",
	)
	invalidTargetDenseID, _ := readSchedBlameCounter(
		runner.bpf,
		"n_invalid_target_dense_id",
	)
	log.Debugf(
		"sched-blame: status targets=%d sampled_slices=%d slice_probability_drops=%d css_overflow=%d duration_overflow=%d throttle_submission_failures=%d throttle_duration_overflow=%d invalid_throttle_duration=%d invalid_throttle_dense_id=%d invalid_runnable_nr=%d invalid_target_dense_id=%d",
		runner.state.activeTargetCount(),
		sampled,
		filtered,
		cssOverflow,
		durationOverflow,
		throttleSubmissionFailures,
		throttleDurationOverflow,
		invalidThrottleDuration,
		runner.state.invalidThrottleDenseIDs,
		invalidRunnableNr,
		invalidTargetDenseID,
	)
	runner.lastStatus = now
}

func (runner *schedBlameRunner) finalDrain() (result error) {
	detached := true
	if runner.detach != nil {
		if err := runner.detach(); err != nil {
			detached = false
			result = errors.Join(result, fmt.Errorf("sched-blame: detach before final drain: %w", err))
		}
	}
	readerClosed := false
	closeReader := func() {
		readerClosed = true
		if err := runner.reader.Close(); err != nil {
			result = errors.Join(result, fmt.Errorf("sched-blame: close perf reader: %w", err))
		}
	}
	if detached {
		if err := runner.reader.Flush(); err != nil {
			result = errors.Join(result, fmt.Errorf("sched-blame: flush perf reader: %w", err))
			closeReader()
		}
	} else {
		// Without successful detachment, flushing cannot establish a stable
		// producer boundary. Cancel the pump so teardown cannot wait forever.
		closeReader()
	}
	handleRecord := runner.state.handleRecord
	if runner.attributionInvalid {
		handleRecord = func(*schedBlameRecord) {}
	}
	if err := runner.reader.FinalDrain(handleRecord); err != nil {
		result = errors.Join(result, fmt.Errorf("sched-blame: final drain: %w", err))
	}
	if !readerClosed {
		closeReader()
	}
	if detached && !runner.attributionInvalid {
		if err := drainSchedBlameTailBatches(
			runner.bpf,
			runner.state.handleBatch,
		); err != nil {
			result = errors.Join(result, fmt.Errorf("sched-blame: drain tail batches: %w", err))
		}
	}
	if !runner.attributionInvalid {
		if err := runner.evaluate(time.Now()); err != nil {
			result = errors.Join(result, fmt.Errorf("sched-blame: final evaluation: %w", err))
		}
	}
	return result
}

func (runner *schedBlameRunner) run(ctx context.Context) error {
	ticker := time.NewTicker(runner.queueDrainInterval)
	defer ticker.Stop()
	for {
		var now time.Time
		select {
		case <-ctx.Done():
			return types.ErrExitByCancelCtx
		case <-runner.reader.Done():
			if err := runner.drain(); err != nil {
				return err
			}
			return errors.New("sched-blame perf reader stopped unexpectedly")
		case update, open := <-runner.updates:
			if !open {
				if ctx.Err() != nil {
					return types.ErrExitByCancelCtx
				}
				return errors.New("sched-blame group subscription closed")
			}
			if update.Err != nil {
				log.Warnf("sched-blame: refresh groups: %v", update.Err)
				continue
			}
			groups, err := update.slots()
			if err != nil {
				return err
			}
			if schedBlameSameTargetAssignments(&groups, &runner.state.targets) {
				runner.state.setTargets(&groups)
			} else if err := runner.publishTargets(&groups); err != nil {
				return err
			}
			runner.config.diagnostic = update.DiagnosticRef.CSSAddr != 0
			now = time.Now()
		case now = <-ticker.C:
		}
		if err := runner.drain(); err != nil {
			return err
		}
		if err := runner.maybeEvaluate(now); err != nil {
			return err
		}
		runner.maybeLogTransportStats(now)
		runner.maybeReportStatus(now)
	}
}

func schedBlameSliceKeepThreshold(sliceDropPercent uint32) (uint32, uint32) {
	if sliceDropPercent == 0 {
		return 0, 1
	}
	if sliceDropPercent >= 100 {
		return 0, 0
	}
	keepPercent := uint64(100 - sliceDropPercent)
	threshold := (uint64(1) << 32) * keepPercent / 100
	return uint32(threshold), 0
}

func Run(ctx context.Context, opts *Options) (returnErr error) {
	if opts == nil || (opts.WriteObservation == nil && opts.WriteIntervals == nil && opts.PublishMetrics == nil) {
		return errors.New("sched-blame requires an observation, interval or metrics writer")
	}
	if err := opts.Config.Validate(); err != nil {
		return err
	}
	targets, err := opts.Initial.slots()
	if err != nil {
		return err
	}
	runtimeConfig := opts.Config.runtime()
	runtimeConfig.diagnostic = opts.Initial.DiagnosticRef.CSSAddr != 0
	sliceDropPercent := runtimeConfig.sliceDropPercent
	sliceBatchMaxSize := runtimeConfig.sliceBatchMaxSize
	sliceKeepThreshold, keepAllSlices := schedBlameSliceKeepThreshold(sliceDropPercent)
	constants := map[string]any{
		"__SLICE_KEEP_THRESHOLD__": sliceKeepThreshold,
		"__KEEP_ALL_SLICES__":      keepAllSlices,
		"__SLICE_BATCH_SIZE__":     sliceBatchMaxSize,
	}
	object := ibpf.FromFile("sched_blame.o")
	if opts.BPFPath != "" {
		object = ibpf.FromPath("sched_blame.o", opts.BPFPath)
	}
	b, err := ibpf.LoadWithOptions(ibpf.LoadOptions{ObjectSource: object, Constants: constants})
	if err != nil {
		var verifierErr *cebpf.VerifierError
		if errors.As(err, &verifierErr) {
			log.Errorf("sched-blame verifier:\n%-100v", verifierErr)
		}
		return fmt.Errorf("sched-blame: load BPF: %w", err)
	}
	defer b.Close()
	if err := validateSchedBlameBatchMapValueSize(b); err != nil {
		return err
	}

	state := newSchedBlameState(sliceDropPercent)
	state.contentionMetrics = opts.PublishMetrics
	if err := publishSchedBlameTargets(b, state, &targets); err != nil {
		return err
	}

	readerCtx, cancelReader := context.WithCancel(context.Background())
	defer cancelReader()
	reader, err := openSchedBlameEventReader(readerCtx, b, &runtimeConfig)
	if err != nil {
		return fmt.Errorf("sched-blame: open event reader: %w", err)
	}
	defer reader.Close()

	var uploader *schedBlameUploader
	if opts.WriteObservation != nil {
		uploader = newSchedBlameUploader(opts.WriteObservation)
		defer func() {
			if err := uploader.close(); err != nil {
				if opts.BestEffortOutput {
					log.Warnf("sched-blame: %v", err)
					return
				}
				returnErr = errors.Join(returnErr, err)
			}
		}()
	}
	state.bootID = BootID()
	now := time.Now()
	runner := &schedBlameRunner{
		bpf:                 b,
		config:              runtimeConfig,
		reader:              reader,
		state:               state,
		uploader:            uploader,
		updates:             opts.Updates,
		writeIntervals:      opts.WriteIntervals,
		superMonitorSampler: newSchedBlameSuperMonitorSampler(),
		queueDrainInterval:  runtimeConfig.queueDrainInterval,
		lastEvaluation:      now,
		lastStatus:          now,
		lastDebugStats:      now,
	}
	if err := b.Attach(); err != nil {
		return fmt.Errorf("sched-blame: attach: %w", err)
	}
	detached := false
	runner.detach = func() error {
		if detached {
			return nil
		}
		if err := b.Detach(); err != nil {
			return err
		}
		detached = true
		return nil
	}
	defer func() {
		if err := runner.detach(); err != nil {
			log.Warnf("sched-blame: detach: %v", err)
		}
	}()
	defer func() {
		if err := runner.finalDrain(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()

	highlightName := "none"
	highlightID := "none"
	if runtimeConfig.diagnostic {
		highlight := state.targets[schedBlameHighlightIndex]
		highlightName = highlight.name
		highlightID = schedBlameShortID(highlight.containerID)
	}
	log.Infof(
		"sched-blame: transport=perf_event_array slice_batch_max_size=%d perf_queue_max_records=%d perf_wakeup_watermark_bytes=%d perf_queue_drain_interval=%v slice_drop_percent=%d%% external_contention_p99_factor=%.2f targets=%d highlight=%s id=%s",
		sliceBatchMaxSize,
		cap(reader.records),
		runtimeConfig.perfWakeupWatermarkBytes,
		runtimeConfig.queueDrainInterval,
		sliceDropPercent,
		runtimeConfig.externalContentionP99Factor,
		state.activeTargetCount(),
		highlightName,
		highlightID,
	)
	return runner.run(ctx)
}

func BootID() string {
	data, err := os.ReadFile(procfs.Path("sys/kernel/random/boot_id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
