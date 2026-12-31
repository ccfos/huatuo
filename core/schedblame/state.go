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
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/sched_blame.c -o $BPF_DIR/sched_blame.o

const (
	schedBlameCSSIDBits      = 12
	schedBlameMaxCSSIDs      = 1 << schedBlameCSSIDBits
	schedBlameCSSIDMask      = schedBlameMaxCSSIDs - 1
	schedBlameBaseBitmapBits = 20
	// Keep this equal to EXTRA_BITMAP_U64_COUNT in bpf/sched_blame.c.
	schedBlameExtraBitmapU64Count = 1
	MaxGroups                     = schedBlameBaseBitmapBits +
		64*schedBlameExtraBitmapU64Count
	schedBlameBaseBitmapMask = (1 << schedBlameBaseBitmapBits) - 1
	schedBlameHighlightIndex = 0
	schedBlameNonTarget      = 0xff
	schedBlameSliceSize      = 8 *
		(1 + schedBlameExtraBitmapU64Count)
	schedBlameBatchHeaderSize = 8
	schedBlameMaxBatchSlices  = 128
	schedBlameBatchValueSize  = schedBlameBatchHeaderSize + schedBlameMaxBatchSlices*schedBlameSliceSize
	schedBlameIdentitySize    = 24
	schedBlameThrottleSize    = 8
	schedBlameIdentityMagic   = 0x1111
	schedBlameThrottleMagic   = 0x2222
	schedBlameBatchMagic      = 0x3333
	schedBlameMaxPairs        = schedBlameMaxCSSIDs *
		MaxGroups
	schedBlamePerfRawSizeFieldSize = 4
	schedBlamePerfSampleAlignment  = 8
	// Dense IDs and the non-target sentinel share one byte in the BPF ABI.
	_ uint8 = MaxGroups
)

const (
	schedBlameEvaluationInterval  = time.Second
	schedBlameStatusInterval      = 60 * time.Second
	schedBlameDebugInterval       = time.Second
	schedBlameUploadQueueCapacity = 1024
	schedBlameUploadDrainTimeout  = 5 * time.Second
)

type schedBlameIdentity struct {
	Magic    uint16
	CSSID    uint16
	_        uint32
	CSSAddr  uint64
	CgroupID uint64
}

var (
	_ [abi.SchedBlameIdentityEventSize]byte   = [schedBlameIdentitySize]byte{}
	_ [abi.SchedBlameThrottleEventSize]byte   = [schedBlameThrottleSize]byte{}
	_ [abi.SchedBlamePackedSliceSize]byte     = [schedBlameSliceSize]byte{}
	_ [abi.SchedBlameSliceBatchEventSize]byte = [schedBlameBatchValueSize]byte{}
)

type schedBlameThrottle struct {
	Magic      uint16
	DenseID    uint16
	DurationNs uint32
}

type schedBlameTargetBitmap struct {
	base  uint32
	extra [schedBlameExtraBitmapU64Count]uint64
}

type schedBlamePackedSlice struct {
	PackedBase  uint64
	BitmapExtra [schedBlameExtraBitmapU64Count]uint64
}

type schedBlameBatch struct {
	count        uint32
	packedSlices [schedBlameMaxBatchSlices]schedBlamePackedSlice
}

type schedBlameRecordKind uint8

const (
	schedBlameRecordInvalid schedBlameRecordKind = iota
	schedBlameRecordIdentity
	schedBlameRecordThrottle
	schedBlameRecordBatch
)

type schedBlameRecord struct {
	identity schedBlameIdentity
	throttle schedBlameThrottle
	batch    schedBlameBatch
	kind     schedBlameRecordKind
}

func schedBlameBatchCapacity(count uint32) int {
	return 1 << bits.Len32(count-1)
}

func schedBlamePerfRawSampleSize(payloadSize int) int {
	// PERF_SAMPLE_RAW aligns its u32 size field plus payload to u64. The
	// perf reader omits that field but returns the trailing kernel padding.
	alignedSize := payloadSize + schedBlamePerfRawSizeFieldSize +
		schedBlamePerfSampleAlignment - 1
	alignedSize &^= schedBlamePerfSampleAlignment - 1
	return alignedSize - schedBlamePerfRawSizeFieldSize
}

func decodeSchedBlamePackedSlices(
	raw []byte,
	count uint32,
	packedSlices *[schedBlameMaxBatchSlices]schedBlamePackedSlice,
) {
	offset := schedBlameBatchHeaderSize
	for index := range int(count) {
		packedSlice := &packedSlices[index]
		packedSlice.PackedBase = binary.LittleEndian.Uint64(raw[offset:])
		offset += 8
		for extraIndex := range &packedSlice.BitmapExtra {
			packedSlice.BitmapExtra[extraIndex] = binary.LittleEndian.Uint64(raw[offset:])
			offset += 8
		}
	}
}

func decodeSchedBlameIdentity(
	raw []byte,
	identity *schedBlameIdentity,
) error {
	if len(raw) != schedBlamePerfRawSampleSize(schedBlameIdentitySize) {
		return fmt.Errorf("unexpected sched-blame record size: %d", len(raw))
	}
	decoded := schedBlameIdentity{
		Magic:    binary.LittleEndian.Uint16(raw[:2]),
		CSSID:    binary.LittleEndian.Uint16(raw[2:4]),
		CSSAddr:  binary.LittleEndian.Uint64(raw[8:16]),
		CgroupID: binary.LittleEndian.Uint64(raw[16:24]),
	}
	if decoded.CSSID >= schedBlameMaxCSSIDs ||
		decoded.CSSAddr == 0 || decoded.CgroupID == 0 {
		return errors.New("invalid sched-blame identity record")
	}
	*identity = decoded
	return nil
}

func decodeSchedBlameThrottle(
	raw []byte,
	throttle *schedBlameThrottle,
) error {
	if len(raw) != schedBlamePerfRawSampleSize(schedBlameThrottleSize) {
		return fmt.Errorf(
			"unexpected sched-blame throttle size: %d",
			len(raw),
		)
	}
	decoded := schedBlameThrottle{
		Magic:      binary.LittleEndian.Uint16(raw[:2]),
		DenseID:    binary.LittleEndian.Uint16(raw[2:4]),
		DurationNs: binary.LittleEndian.Uint32(raw[4:8]),
	}
	if decoded.DenseID >= MaxGroups {
		return fmt.Errorf(
			"invalid sched-blame throttle dense ID: %d",
			decoded.DenseID,
		)
	}
	*throttle = decoded
	return nil
}

func validateSchedBlameBatchHeader(raw []byte) (uint32, error) {
	if len(raw) < schedBlameBatchHeaderSize {
		return 0, fmt.Errorf("unexpected sched-blame record size: %d", len(raw))
	}
	magic := binary.LittleEndian.Uint16(raw[:2])
	if magic != schedBlameBatchMagic {
		return 0, fmt.Errorf("invalid sched-blame batch magic: %#x", magic)
	}
	extraBitmapU64Count := binary.LittleEndian.Uint16(raw[2:4])
	if extraBitmapU64Count != schedBlameExtraBitmapU64Count {
		return 0, fmt.Errorf(
			"incompatible sched-blame extra bitmap u64 count: got %d want %d",
			extraBitmapU64Count,
			schedBlameExtraBitmapU64Count,
		)
	}
	count := binary.LittleEndian.Uint32(raw[4:8])
	if count == 0 || count > schedBlameMaxBatchSlices {
		return 0, fmt.Errorf("invalid sched-blame batch count: %d", count)
	}
	return count, nil
}

func decodeSchedBlameBatch(
	raw []byte,
	batch *schedBlameBatch,
	mapValue bool,
) error {
	count, err := validateSchedBlameBatchHeader(raw)
	if err != nil {
		return err
	}

	payloadSize := schedBlameBatchValueSize
	if !mapValue {
		capacity := schedBlameBatchCapacity(count)
		payloadSize = schedBlameBatchHeaderSize +
			capacity*schedBlameSliceSize
	}
	expectedSize := payloadSize
	if !mapValue {
		expectedSize = schedBlamePerfRawSampleSize(payloadSize)
	}
	if len(raw) != expectedSize {
		return fmt.Errorf(
			"unexpected sched-blame batch size: count=%d size=%d",
			count,
			len(raw),
		)
	}

	batch.count = count
	decodeSchedBlamePackedSlices(raw, count, &batch.packedSlices)
	return nil
}

func decodeSchedBlameRecord(raw []byte, record *schedBlameRecord) error {
	record.kind = schedBlameRecordInvalid
	if len(raw) < 2 {
		return fmt.Errorf("unexpected sched-blame record size: %d", len(raw))
	}

	switch magic := binary.LittleEndian.Uint16(raw[:2]); magic {
	case schedBlameIdentityMagic:
		if err := decodeSchedBlameIdentity(raw, &record.identity); err != nil {
			return err
		}
		record.kind = schedBlameRecordIdentity
	case schedBlameThrottleMagic:
		if err := decodeSchedBlameThrottle(raw, &record.throttle); err != nil {
			return err
		}
		record.kind = schedBlameRecordThrottle
	case schedBlameBatchMagic:
		if err := decodeSchedBlameBatch(raw, &record.batch, false); err != nil {
			return err
		}
		record.kind = schedBlameRecordBatch
	default:
		return fmt.Errorf("invalid sched-blame record magic: %#x", magic)
	}
	return nil
}

// Keep this table behind a pointer. Its size is
// schedBlameMaxCSSIDs * MaxGroups * 8 bytes.
type schedBlameExternalChargeMatrix [schedBlameMaxPairs]uint64

type schedBlameTarget struct {
	cssAddr     uint64
	cgroupID    uint64
	containerID string
	name        string
	cgroupPath  string

	cssID    uint16
	cssKnown bool
}

func (target *schedBlameTarget) active() bool {
	return target.cssAddr != 0 && target.cgroupID != 0
}

func (bitmap *schedBlameTargetBitmap) set(targetIndex int) {
	if targetIndex < 0 || targetIndex >= MaxGroups {
		return
	}
	if targetIndex < schedBlameBaseBitmapBits {
		bitmap.base |= 1 << targetIndex
		return
	}
	extendedIndex := targetIndex - schedBlameBaseBitmapBits
	bitmap.extra[extendedIndex/64] |= 1 << (extendedIndex % 64)
}

func (bitmap *schedBlameTargetBitmap) contains(targetIndex int) bool {
	if targetIndex < 0 || targetIndex >= MaxGroups {
		return false
	}
	if targetIndex < schedBlameBaseBitmapBits {
		return bitmap.base&(1<<targetIndex) != 0
	}
	extendedIndex := targetIndex - schedBlameBaseBitmapBits
	return bitmap.extra[extendedIndex/64]&(1<<(extendedIndex%64)) != 0
}

func (bitmap *schedBlameTargetBitmap) count() int {
	count := bits.OnesCount32(bitmap.base & schedBlameBaseBitmapMask)
	for _, value := range &bitmap.extra {
		count += bits.OnesCount64(value)
	}
	return count
}

type schedBlameState struct {
	bootID                         string
	cssRefs                        [schedBlameMaxCSSIDs]cgroups.CSSRef
	cssKnown                       [schedBlameMaxCSSIDs]bool
	targetDenseByCSSID             [schedBlameMaxCSSIDs]uint8
	targets                        [MaxGroups]schedBlameTarget
	activeTargetBitmap             schedBlameTargetBitmap
	targetCSSIDEpoch               uint32
	externalChargeNsMatrix         *schedBlameExternalChargeMatrix
	runtimeNsByTarget              [MaxGroups]uint64
	internalContentionNsByTarget   [MaxGroups]uint64
	externalContentionNsByTarget   [MaxGroups]uint64
	throttledTimeNsByTarget        [MaxGroups]uint64
	externalContentionRatioHistory [MaxGroups]schedBlameExternalContentionRatioHistory
	sampleScale                    float64
	invalidThrottleDenseIDs        uint64
	contentionMetrics              func(*Snapshot)
	retiredChargeNs                [MaxGroups]map[cgroups.CSSRef]uint64
}

func newSchedBlameState(
	sliceDropPercent uint32,
) *schedBlameState {
	keepPercent := uint32(100) - sliceDropPercent
	scale := float64(0)
	if keepPercent != 0 {
		scale = 100 / float64(keepPercent)
	}
	state := &schedBlameState{
		externalChargeNsMatrix: new(schedBlameExternalChargeMatrix),
		sampleScale:            scale,
	}
	for cssID := range state.targetDenseByCSSID {
		state.targetDenseByCSSID[cssID] = schedBlameNonTarget
	}
	return state
}

func (state *schedBlameState) activeTargetCount() int {
	return state.activeTargetBitmap.count()
}

func schedBlameSameTargetOwner(left, right *schedBlameTarget) bool {
	if !left.active() || !right.active() {
		return !left.active() && !right.active()
	}
	return left.cssAddr == right.cssAddr && left.cgroupID == right.cgroupID
}

func schedBlameSameTargetAssignments(
	left, right *[MaxGroups]schedBlameTarget,
) bool {
	for targetIndex := range left {
		if !schedBlameSameTargetOwner(&left[targetIndex], &right[targetIndex]) {
			return false
		}
	}
	return true
}

func schedBlameTargetsBitmap(
	targets *[MaxGroups]schedBlameTarget,
) schedBlameTargetBitmap {
	var bitmap schedBlameTargetBitmap
	for targetIndex := range targets {
		if targets[targetIndex].active() {
			bitmap.set(targetIndex)
		}
	}
	return bitmap
}

func (state *schedBlameState) clearReusedTargetSlot(targetIndex int) {
	state.retiredChargeNs[targetIndex] = nil
	state.runtimeNsByTarget[targetIndex] = 0
	state.internalContentionNsByTarget[targetIndex] = 0
	state.externalContentionNsByTarget[targetIndex] = 0
	state.throttledTimeNsByTarget[targetIndex] = 0
	state.externalContentionRatioHistory[targetIndex] = schedBlameExternalContentionRatioHistory{}
	for competitorCSSID := 0; competitorCSSID < schedBlameMaxCSSIDs; competitorCSSID++ {
		state.externalChargeNsMatrix[schedBlameExternalChargeIndex(
			uint16(competitorCSSID),
			targetIndex,
		)] = 0
	}
}

func (state *schedBlameState) rebuildTargetDenseByCSSID() {
	for cssID := range state.targetDenseByCSSID {
		state.targetDenseByCSSID[cssID] = schedBlameNonTarget
	}
	denseIDByRef := make(map[cgroups.CSSRef]uint8, state.activeTargetCount())
	for targetIndex := range state.targets {
		state.targets[targetIndex].cssKnown = false
		if state.targets[targetIndex].active() {
			target := state.targets[targetIndex]
			denseIDByRef[cgroups.CSSRef{
				CSSAddr:  target.cssAddr,
				CgroupID: target.cgroupID,
			}] = uint8(targetIndex)
		}
	}
	for cssID, known := range &state.cssKnown {
		if !known {
			continue
		}
		targetIndex, exists := denseIDByRef[state.cssRefs[cssID]]
		if !exists {
			continue
		}
		state.targetDenseByCSSID[cssID] = targetIndex
		target := &state.targets[targetIndex]
		target.cssID = uint16(cssID)
		target.cssKnown = true
	}
}

func (state *schedBlameState) setTargets(
	targets *[MaxGroups]schedBlameTarget,
) {
	for targetIndex := range targets {
		if !schedBlameSameTargetOwner(
			&state.targets[targetIndex],
			&targets[targetIndex],
		) {
			state.clearReusedTargetSlot(targetIndex)
		}
	}
	state.targets = *targets
	state.activeTargetBitmap = schedBlameTargetsBitmap(targets)
	state.rebuildTargetDenseByCSSID()
}

// Rebinding a CSS ID would otherwise relabel the charges already in its row.
func (state *schedBlameState) retireExternalCharges(cssID uint16, ref cgroups.CSSRef) {
	start := schedBlameExternalChargeIndex(cssID, 0)
	row := state.externalChargeNsMatrix[start : start+MaxGroups]
	for slot, ns := range row {
		if ns == 0 {
			continue
		}
		if state.retiredChargeNs[slot] == nil {
			state.retiredChargeNs[slot] = make(map[cgroups.CSSRef]uint64)
		}
		state.retiredChargeNs[slot][ref] += ns
		row[slot] = 0
	}
}

func (state *schedBlameState) handleIdentity(
	identity *schedBlameIdentity,
) {
	cssID := identity.CSSID
	if cssID >= schedBlameMaxCSSIDs ||
		identity.CSSAddr == 0 || identity.CgroupID == 0 {
		return
	}
	next := cgroups.CSSRef{
		CSSAddr: identity.CSSAddr, CgroupID: identity.CgroupID,
	}
	if prev := state.cssRefs[cssID]; state.cssKnown[cssID] && prev != next {
		state.retireExternalCharges(cssID, prev)
	}
	state.cssRefs[cssID] = next
	state.cssKnown[cssID] = true
	oldTargetIndex := state.targetDenseByCSSID[cssID]
	if oldTargetIndex != schedBlameNonTarget &&
		oldTargetIndex < MaxGroups {
		target := &state.targets[oldTargetIndex]
		if target.cssKnown && target.cssID == cssID {
			target.cssKnown = false
		}
	}
	state.targetDenseByCSSID[cssID] = schedBlameNonTarget
	for targetIndex := range state.targets {
		target := &state.targets[targetIndex]
		if !target.active() || identity.CSSAddr != target.cssAddr ||
			identity.CgroupID != target.cgroupID {
			continue
		}
		state.targetDenseByCSSID[cssID] = uint8(targetIndex)
		target.cssID = cssID
		target.cssKnown = true
		break
	}
}

func schedBlameUnpackSliceBase(
	packed *schedBlamePackedSlice,
) (uint16, uint64) {
	cssID := uint16(packed.PackedBase & uint64(schedBlameCSSIDMask))
	duration := packed.PackedBase >> 32
	return cssID, duration
}

func schedBlameSliceHasTarget(
	packed *schedBlamePackedSlice,
	targetIndex int,
) bool {
	if targetIndex < 0 || targetIndex >= MaxGroups {
		return false
	}
	if targetIndex < schedBlameBaseBitmapBits {
		mask := uint64(1) << (schedBlameCSSIDBits + targetIndex)
		return packed.PackedBase&mask != 0
	}
	extendedIndex := targetIndex - schedBlameBaseBitmapBits
	mask := uint64(1) << (extendedIndex % 64)
	return packed.BitmapExtra[extendedIndex/64]&mask != 0
}

func schedBlameExternalChargeIndex(
	competitorCSSID uint16,
	targetIndex int,
) int {
	return int(competitorCSSID)*MaxGroups + targetIndex
}

func (state *schedBlameState) scaledDuration(duration uint64) uint64 {
	if duration == 0 || state.sampleScale == 0 {
		return 0
	}
	if state.sampleScale == 1 {
		return duration
	}
	scaled := float64(duration) * state.sampleScale
	if scaled >= float64(math.MaxUint64) {
		return math.MaxUint64
	}
	return uint64(scaled)
}

func (state *schedBlameState) handlePackedSlice(
	packedSlice *schedBlamePackedSlice,
) {
	competitorCSSID, duration := schedBlameUnpackSliceBase(packedSlice)
	if !state.cssKnown[competitorCSSID] {
		return
	}
	estimatedDuration := state.scaledDuration(duration)
	if estimatedDuration == 0 {
		return
	}
	competitorDenseID := state.targetDenseByCSSID[competitorCSSID]
	if competitorDenseID != schedBlameNonTarget &&
		competitorDenseID < MaxGroups {
		competitorTargetIndex := int(competitorDenseID)
		state.runtimeNsByTarget[competitorTargetIndex] += estimatedDuration
		if schedBlameSliceHasTarget(packedSlice, competitorTargetIndex) {
			state.internalContentionNsByTarget[competitorTargetIndex] += estimatedDuration
		}
	}

	waitingTargets := uint32(
		(packedSlice.PackedBase >> schedBlameCSSIDBits) &
			uint64(schedBlameBaseBitmapMask),
	)
	for waitingTargets != 0 {
		targetIndex := bits.TrailingZeros32(waitingTargets)
		if targetIndex != int(competitorDenseID) &&
			state.activeTargetBitmap.contains(targetIndex) {
			chargeIndex := schedBlameExternalChargeIndex(
				competitorCSSID,
				targetIndex,
			)
			state.externalChargeNsMatrix[chargeIndex] += estimatedDuration
			state.externalContentionNsByTarget[targetIndex] += estimatedDuration
		}
		waitingTargets &= waitingTargets - 1
	}
	for extraIndex, extraTargets := range &packedSlice.BitmapExtra {
		for extraTargets != 0 {
			bit := bits.TrailingZeros64(extraTargets)
			targetIndex := schedBlameBaseBitmapBits + 64*extraIndex + bit
			if targetIndex != int(competitorDenseID) &&
				state.activeTargetBitmap.contains(targetIndex) {
				chargeIndex := schedBlameExternalChargeIndex(
					competitorCSSID,
					targetIndex,
				)
				state.externalChargeNsMatrix[chargeIndex] += estimatedDuration
				state.externalContentionNsByTarget[targetIndex] += estimatedDuration
			}
			extraTargets &= extraTargets - 1
		}
	}
}

func (state *schedBlameState) handleThrottle(
	throttle *schedBlameThrottle,
) {
	if throttle.DenseID >= MaxGroups {
		state.invalidThrottleDenseIDs++
		return
	}
	targetIndex := int(throttle.DenseID)
	if !state.activeTargetBitmap.contains(targetIndex) {
		return
	}
	state.throttledTimeNsByTarget[targetIndex] += uint64(throttle.DurationNs)
}

func (state *schedBlameState) handleBatch(batch *schedBlameBatch) {
	remaining := batch.count
	for index := range &batch.packedSlices {
		if remaining == 0 {
			return
		}
		state.handlePackedSlice(&batch.packedSlices[index])
		remaining--
	}
}

func (state *schedBlameState) handleRecord(record *schedBlameRecord) {
	switch record.kind {
	case schedBlameRecordIdentity:
		state.handleIdentity(&record.identity)
	case schedBlameRecordThrottle:
		state.handleThrottle(&record.throttle)
	case schedBlameRecordBatch:
		state.handleBatch(&record.batch)
	}
}
