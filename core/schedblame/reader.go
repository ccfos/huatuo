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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	ibpf "github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/pkg/types"
)

func schedBlameMapID(b ibpf.BPF, name string) (uint32, error) {
	mapID := b.MapIDByName(name)
	if mapID == 0 {
		return 0, fmt.Errorf("sched-blame: %s map not found", name)
	}
	return mapID, nil
}

func validateSchedBlameBatchMapValueSize(b ibpf.BPF) error {
	info, err := b.Info()
	if err != nil {
		return fmt.Errorf("sched-blame: inspect BPF maps: %w", err)
	}
	for _, candidate := range info.MapsInfo {
		if candidate.Name != "slice_batches_percpu" {
			continue
		}
		if candidate.ValueSize != schedBlameBatchValueSize {
			return fmt.Errorf(
				"sched-blame: incompatible slice_batches_percpu value size: got %d want %d",
				candidate.ValueSize,
				schedBlameBatchValueSize,
			)
		}
		return nil
	}
	return errors.New("sched-blame: slice_batches_percpu map not found")
}

func schedBlameDataMapID(b ibpf.BPF) (uint32, error) {
	info, err := b.Info()
	if err != nil {
		return 0, fmt.Errorf("sched-blame: inspect BPF maps: %w", err)
	}
	for _, candidate := range info.MapsInfo {
		if candidate.Name == "data" ||
			candidate.Name == ".data" ||
			candidate.Name == "sched_blame.da" ||
			strings.HasSuffix(candidate.Name, ".data") {
			return candidate.ID, nil
		}
	}
	return 0, errors.New("sched-blame: writable data map not found")
}

func writeSchedBlameTargetEpoch(b ibpf.BPF, epoch uint32) error {
	mapID, err := schedBlameDataMapID(b)
	if err != nil {
		return err
	}
	key := []byte{0, 0, 0, 0}
	value, err := b.ReadMap(mapID, key)
	if err != nil {
		return fmt.Errorf("sched-blame: read writable data map: %w", err)
	}
	if len(value) < 4 {
		return fmt.Errorf(
			"sched-blame: writable data map value is too short: %d",
			len(value),
		)
	}
	binary.LittleEndian.PutUint32(value[:4], epoch)
	if err := b.WriteMapItems(mapID, []ibpf.MapItem{{
		Key:   key,
		Value: value,
	}}); err != nil {
		return fmt.Errorf("sched-blame: publish target CSS-ID epoch: %w", err)
	}
	return nil
}

func publishSchedBlameTargets(
	b ibpf.BPF,
	state *schedBlameState,
	targets *[MaxGroups]schedBlameTarget,
) error {
	if state.targetCSSIDEpoch >= math.MaxUint32-2 {
		return errors.New("sched-blame: target CSS-ID epoch exhausted")
	}
	nextEpoch := state.targetCSSIDEpoch + 2
	if err := writeSchedBlameTargetEpoch(b, nextEpoch-1); err != nil {
		return err
	}

	mapID, err := schedBlameMapID(b, "target_css_to_dense")
	if err != nil {
		return err
	}
	existing, err := b.DumpMap(mapID)
	if err != nil {
		return fmt.Errorf(
			"sched-blame: read target assignment map: %w",
			err,
		)
	}
	if len(existing) != 0 {
		keys := make([][]byte, 0, len(existing))
		for _, item := range existing {
			keys = append(keys, item.Key)
		}
		if err := b.DeleteMapItems(mapID, keys); err != nil {
			return fmt.Errorf(
				"sched-blame: clear target assignment map: %w",
				err,
			)
		}
	}

	items := make([]ibpf.MapItem, 0, MaxGroups)
	for targetIndex := range targets {
		target := targets[targetIndex]
		if !target.active() {
			continue
		}
		key := make([]byte, 8)
		binary.LittleEndian.PutUint64(key, target.cssAddr)
		value := make([]byte, abi.SchedBlameTargetRefSize)
		binary.LittleEndian.PutUint64(value, target.cgroupID)
		value[8] = byte(targetIndex)
		items = append(items, ibpf.MapItem{
			Key:   key,
			Value: value,
		})
	}
	if len(items) != 0 {
		if err := b.WriteMapItems(mapID, items); err != nil {
			return fmt.Errorf(
				"sched-blame: publish target assignment map: %w",
				err,
			)
		}
	}

	// Dense slots are intentionally reused without draining BPF batches, perf
	// rings, or the Go queue. Old slice and throttle records may therefore be
	// charged to the new owner, even after counters and history are cleared.
	// This is an accepted accuracy tradeoff to keep target replacement simple.
	// The epoch invalidates BPF classification caches and waiting bitmaps; it
	// is not carried in events and does not isolate records across slot reuse.
	oldTargets := state.targets
	state.setTargets(targets)
	if err := writeSchedBlameTargetEpoch(b, nextEpoch); err != nil {
		return err
	}
	state.targetCSSIDEpoch = nextEpoch
	for targetIndex := range targets {
		oldTarget := &oldTargets[targetIndex]
		target := &targets[targetIndex]
		if schedBlameSameTargetOwner(oldTarget, target) && target.active() {
			log.Infof(
				"sched-blame: retained target dense_id=%d container=%s id=%s",
				targetIndex,
				target.name,
				schedBlameShortID(target.containerID),
			)
			continue
		}
		if oldTarget.active() {
			log.Infof(
				"sched-blame: removed target dense_id=%d container=%s id=%s",
				targetIndex,
				oldTarget.name,
				schedBlameShortID(oldTarget.containerID),
			)
		}
		if target.active() {
			log.Infof(
				"sched-blame: assigned target dense_id=%d container=%s id=%s",
				targetIndex,
				target.name,
				schedBlameShortID(target.containerID),
			)
		}
	}
	return nil
}

type schedBlamePerfReader struct {
	reader            ibpf.PerfEventRawReader
	cancel            context.CancelFunc
	done              chan struct{}
	closeOnce         sync.Once
	closeErr          error
	records           chan *schedBlameRecord
	freeRecords       chan *schedBlameRecord
	lostSamples       atomic.Uint64
	sliceBatchRecords atomic.Uint64
	slices            atomic.Uint64
	queuePeakRecords  atomic.Uint64
	perfPeakBytes     atomic.Uint64
	errMu             sync.Mutex
	err               error
}

func newSchedBlamePerfReader(
	ctx context.Context,
	reader ibpf.PerfEventRawReader,
	queueRecords int,
) *schedBlamePerfReader {
	pumpCtx, cancel := context.WithCancel(ctx)
	result := &schedBlamePerfReader{
		reader:      reader,
		cancel:      cancel,
		done:        make(chan struct{}),
		records:     make(chan *schedBlameRecord, queueRecords),
		freeRecords: make(chan *schedBlameRecord, queueRecords),
	}
	go result.pump(pumpCtx)
	return result
}

func (reader *schedBlamePerfReader) Close() error {
	reader.closeOnce.Do(func() {
		reader.cancel()
		reader.closeErr = reader.reader.Close()
	})
	return reader.closeErr
}

func (reader *schedBlamePerfReader) Flush() error {
	return reader.reader.Flush()
}

func (reader *schedBlamePerfReader) setError(err error) {
	reader.errMu.Lock()
	if reader.err == nil {
		reader.err = err
	}
	reader.errMu.Unlock()
}

func (reader *schedBlamePerfReader) getError() error {
	reader.errMu.Lock()
	defer reader.errMu.Unlock()
	return reader.err
}

func (reader *schedBlamePerfReader) getRecord() *schedBlameRecord {
	select {
	case record := <-reader.freeRecords:
		return record
	default:
		return new(schedBlameRecord)
	}
}

func (reader *schedBlamePerfReader) putRecord(record *schedBlameRecord) {
	record.kind = schedBlameRecordInvalid
	record.batch.count = 0
	select {
	case reader.freeRecords <- record:
	default:
	}
}

func (reader *schedBlamePerfReader) pump(ctx context.Context) {
	defer close(reader.done)
	var rawRecord ibpf.PerfEventRawRecord
	for {
		err := reader.reader.ReadRawInto(&rawRecord)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, types.ErrExitByCancelCtx) ||
				errors.Is(err, ibpf.ErrPerfEventReaderFlushed) {
				return
			}
			reader.setError(err)
			return
		}
		if rawRecord.LostSamples != 0 {
			reader.lostSamples.Add(rawRecord.LostSamples)
			continue
		}
		reader.observePerfDepth(rawRecord.RemainingBytes + rawRecord.PerfRecordSize)
		record := reader.getRecord()
		if err := decodeSchedBlameRecord(rawRecord.RawSample, record); err != nil {
			reader.putRecord(record)
			reader.setError(err)
			return
		}
		batchCount := uint32(0)
		if record.kind == schedBlameRecordBatch {
			batchCount = record.batch.count
		}
		select {
		case reader.records <- record:
			reader.observeQueueDepth(len(reader.records))
			if batchCount != 0 {
				reader.sliceBatchRecords.Add(1)
				reader.slices.Add(uint64(batchCount))
			}
		case <-ctx.Done():
			reader.putRecord(record)
			return
		}
	}
}

func (reader *schedBlamePerfReader) observePerfDepth(depth int) {
	value := uint64(depth)
	for {
		peak := reader.perfPeakBytes.Load()
		if value <= peak || reader.perfPeakBytes.CompareAndSwap(peak, value) {
			return
		}
	}
}

func (reader *schedBlamePerfReader) observeQueueDepth(depth int) {
	value := uint64(depth)
	for {
		peak := reader.queuePeakRecords.Load()
		if value <= peak || reader.queuePeakRecords.CompareAndSwap(peak, value) {
			return
		}
	}
}

func (reader *schedBlamePerfReader) Drain(
	fn func(*schedBlameRecord),
) error {
	// Bound periodic work so a continuous producer cannot starve evaluation.
	queued := len(reader.records)
	for drained := 0; drained < queued; drained++ {
		select {
		case record := <-reader.records:
			fn(record)
			reader.putRecord(record)
		default:
			return reader.getError()
		}
	}
	return reader.getError()
}

func (reader *schedBlamePerfReader) FinalDrain(
	fn func(*schedBlameRecord),
) error {
	for {
		select {
		case record := <-reader.records:
			fn(record)
			reader.putRecord(record)
		case <-reader.done:
			for {
				select {
				case record := <-reader.records:
					fn(record)
					reader.putRecord(record)
				default:
					return reader.getError()
				}
			}
		}
	}
}

func (reader *schedBlamePerfReader) Done() <-chan struct{} {
	return reader.done
}

func (reader *schedBlamePerfReader) LostSamples() uint64 {
	return reader.lostSamples.Load()
}

func (reader *schedBlamePerfReader) deliveredSliceBatchRecords() uint64 {
	return reader.sliceBatchRecords.Load()
}

func (reader *schedBlamePerfReader) deliveredSlices() uint64 {
	return reader.slices.Load()
}

type schedBlamePressureStats struct {
	perfSupported     bool
	perfPeakBytes     uint64
	perfCapacityBytes uint64
	queuePeakRecords  uint64
	queueCapacity     uint64
}

func (reader *schedBlamePerfReader) takePressureStats() schedBlamePressureStats {
	stats := schedBlamePressureStats{
		queuePeakRecords: reader.queuePeakRecords.Swap(0),
		queueCapacity:    uint64(cap(reader.records)),
	}
	// A queue that spans the logging boundary starts the next interval at its
	// current depth rather than zero.
	reader.observeQueueDepth(len(reader.records))
	stats.perfSupported = true
	stats.perfPeakBytes = reader.perfPeakBytes.Swap(0)
	stats.perfCapacityBytes = uint64(reader.reader.PerCPUBufferSize())
	return stats
}

func openSchedBlameEventReader(
	ctx context.Context,
	b ibpf.BPF,
	config *schedBlameRuntimeConfig,
) (*schedBlamePerfReader, error) {
	reader, err := b.RawEventPipeByName(
		ctx,
		"events",
		ibpf.PerfEventReaderOptions{
			PerCPUBufferBytes: config.perfPerCPUBufferBytes,
			WatermarkBytes:    config.perfWakeupWatermarkBytes,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("open perf_event_array: %w", err)
	}
	return newSchedBlamePerfReader(ctx, reader, config.perfQueueMaxRecords), nil
}

func readSchedBlameCounter(b ibpf.BPF, mapName string) (uint64, error) {
	mapID := b.MapIDByName(mapName)
	if mapID == 0 {
		return 0, fmt.Errorf("map %q not found", mapName)
	}
	value, err := b.ReadMap(mapID, []byte{0, 0, 0, 0})
	if err != nil {
		return 0, fmt.Errorf("read map %q: %w", mapName, err)
	}
	if len(value) < 8 {
		return 0, fmt.Errorf("read map %q: short value %d", mapName, len(value))
	}
	var total uint64
	for offset := 0; offset+8 <= len(value); offset += 8 {
		total += binary.LittleEndian.Uint64(value[offset : offset+8])
	}
	return total, nil
}

func drainSchedBlameTailBatches(
	b ibpf.BPF,
	fn func(*schedBlameBatch),
) error {
	mapID := b.MapIDByName("slice_batches_percpu")
	if mapID == 0 {
		return errors.New("sched-blame: slice_batches_percpu map not found")
	}
	values, err := b.ReadMap(mapID, []byte{0, 0, 0, 0})
	if err != nil {
		return fmt.Errorf("sched-blame: read slice_batches_percpu: %w", err)
	}
	if len(values)%schedBlameBatchValueSize != 0 {
		return fmt.Errorf(
			"sched-blame: invalid slice_batches_percpu value size: %d",
			len(values),
		)
	}

	valueReader := bytes.NewReader(values)
	raw := make([]byte, schedBlameBatchValueSize)
	for valueReader.Len() != 0 {
		if _, err := io.ReadFull(valueReader, raw); err != nil {
			return fmt.Errorf("sched-blame: read tail batch: %w", err)
		}
		if binary.LittleEndian.Uint32(raw[4:8]) == 0 {
			continue
		}
		batch := new(schedBlameBatch)
		if err := decodeSchedBlameBatch(raw, batch, true); err != nil {
			return err
		}
		fn(batch)
	}
	return nil
}
