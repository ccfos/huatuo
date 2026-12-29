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

// BlkIOTrace interval, attribution and collection tests use map-boundary fakes.
package collector

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Statistics, attribution, and collection lifecycle.

// Map-read and container cleanup fixtures.

type blkIOTraceTestDump struct {
	items []bpf.MapItem
	err   error
}

type fakeBlkIOTraceMapBPF struct {
	bpf.BPF
	maps           map[string][]bpf.MapItem
	errors         map[string]error
	missingMap     string
	statusHook     func()
	dumpHook       func(string)
	statusValue    []byte
	devicesChanged uint64
	dumps          []blkIOTraceTestDump
}

type fakeBlkIOTraceContainerBPF struct {
	fakeBlkIOTraceMapBPF
	deleteErr    error
	beforeDelete func(uint32, [][]byte) error
}

func (b *fakeBlkIOTraceMapBPF) MapIDByName(name string) uint32 {
	if b.missingMap == name {
		return 0
	}
	switch name {
	case blkDiskBucketMap:
		return 1
	case blkContainerBucketMap:
		return 2
	case ioControlStatusMap:
		return 3
	default:
		return 0
	}
}

func (b *fakeBlkIOTraceMapBPF) ReadMap(id uint32, key []byte) ([]byte, error) {
	if id != 3 || !bytes.Equal(key, bytesutil.ToBytes(uint32(0))) {
		return nil, fmt.Errorf("unexpected IO session status lookup: map=%d key=%v", id, key)
	}
	if b.statusHook != nil {
		b.statusHook()
	}
	if err := b.errors[ioControlStatusMap]; err != nil {
		return nil, err
	}
	data := bytesutil.ToBytes(ioControlStatus{})
	if b.statusValue != nil {
		data = bytes.Clone(b.statusValue)
	}
	if b.devicesChanged != 0 && len(data) == 16 {
		binary.LittleEndian.PutUint64(data[8:], b.devicesChanged)
	}
	return data, nil
}

func (b *fakeBlkIOTraceMapBPF) DumpMap(id uint32) ([]bpf.MapItem, error) {
	if id != 2 {
		return nil, fmt.Errorf("unexpected cgroup counter map ID %d", id)
	}
	if len(b.dumps) != 0 {
		result := b.dumps[0]
		b.dumps = b.dumps[1:]
		return result.items, result.err
	}
	return b.DumpMapByName(blkContainerBucketMap)
}

func (b *fakeBlkIOTraceMapBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	if b.dumpHook != nil {
		b.dumpHook(name)
	}
	if err := b.errors[name]; err != nil {
		return nil, err
	}
	return b.maps[name], nil
}

func (b *fakeBlkIOTraceContainerBPF) DeleteMapItems(id uint32, keys [][]byte) error {
	if id != 2 {
		return fmt.Errorf("unexpected cgroup counter delete map ID %d", id)
	}
	if b.beforeDelete != nil {
		if err := b.beforeDelete(id, keys); err != nil {
			return err
		}
	}
	if b.deleteErr != nil {
		return b.deleteErr
	}
	for _, key := range keys {
		index := slices.IndexFunc(b.maps[blkContainerBucketMap], func(item bpf.MapItem) bool {
			return bytes.Equal(item.Key, key)
		})
		if index < 0 {
			return unix.ENOENT
		}
		b.maps[blkContainerBucketMap] = slices.Delete(b.maps[blkContainerBucketMap], index, index+1)
	}
	return nil
}

// Collection health, histogram deltas, and rollback boundaries.

// Health is checked on both sides of the map capture. A terminal BPF error
// cancels Start without publishing a partial interval; read errors can retry.
func TestBlkIOTraceCollectionHealth(t *testing.T) {
	for _, hasSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("no data/has session=%t", hasSession), func(t *testing.T) {
			collector := &blkIOTraceTracing{}
			if hasSession {
				collector.session = &blkIOTraceSession{object: &fakeBlkIOTraceMapBPF{}}
			}
			metrics, err := collector.Update()
			require.ErrorIs(t, err, metric.ErrNoData)
			require.Empty(t, metrics)
			if hasSession {
				require.Nil(t, collector.session.previous)
			}
		})
	}
	full := -int32(unix.E2BIG)
	groupFull := ioControlTestStatus(uint32(abi.BlkIotraceGroupInsertFailed), full)
	releaseFull := ioControlTestStatus(uint32(abi.BlkIotraceGroupReleaseFailed), full)
	seriesFull := ioControlTestStatus(uint32(abi.BlkIotraceSeriesInsertFailed), full)
	for _, test := range []struct {
		name            string
		status          uint64
		value           []byte
		missingMap      bool
		afterCapture    bool
		hasDeviceChange bool
		want            string
	}{
		{name: "request chain exceeds budget", status: 1 << 32, want: "512"},
		{name: "identity cache insertion", status: 3<<32 | 0xfffffff4, want: "identity cache insertion failed"},
		{name: "CSS release publication", status: 4<<32 | 0xfffffff4, want: "release record publication failed"},
		{name: "cgroup table full", status: groupFull.Failure, want: "identity cache"},
		{name: "table full at release", status: releaseFull.Failure, want: "release record"},
		{name: "histogram table full", status: seriesFull.Failure, afterCapture: true, want: "histogram"},
		{name: "failure during capture", status: 1 << 32, afterCapture: true, want: "512"},
		{name: "missing status map", missingMap: true, want: "map io_control_status_map is unavailable"},
		{name: "invalid status value", value: []byte{0}, want: "decode io_control_status_map"},
		{name: "device change before capture", hasDeviceChange: true},
		{name: "device change during capture", hasDeviceChange: true, afterCapture: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			row := blkIOTraceDiskCounters{Major: 8}
			row.Counters[0].QueuedSize[0] = 5
			object := &fakeBlkIOTraceMapBPF{
				maps: map[string][]bpf.MapItem{
					blkDiskBucketMap: {ioControlTestMapItem(uint64(100), row)},
				},
			}
			publishFailure := func() {
				if test.hasDeviceChange {
					object.devicesChanged = 1
					return
				}
				object.statusValue = bytesutil.ToBytes(ioControlStatus{Failure: test.status})
				if test.value != nil {
					object.statusValue = test.value
				}
			}
			if test.missingMap {
				object.missingMap = ioControlStatusMap
			}
			if test.afterCapture {
				object.dumpHook = func(name string) {
					if name == blkDiskBucketMap {
						publishFailure()
					}
				}
			} else {
				publishFailure()
			}
			session := &blkIOTraceSession{
				object: object,
				previous: &blkIOTraceSnapshot{
					capturedAt: time.Unix(100, 0),
					host:       map[blkIOTraceHostKey]*blkIOTraceCounters{{Major: 8}: {}},
				},
				devices: ioControlTestDiskNames(),
				cancel:  cancel,
			}
			collector := &blkIOTraceTracing{session: session}
			metrics, err := collector.Update()
			if test.want != "" {
				require.ErrorContains(t, err, test.want)
			}
			require.Empty(t, metrics)
			require.Nil(t, session.previous, "failed capture invalidates the complete interval")
			want := types.ErrTracingStopped
			if test.hasDeviceChange {
				want = errIOControlDevicesChanged
				require.NotErrorIs(t, err, types.ErrTracingStopped)
				require.Len(t, object.maps[blkDiskBucketMap], 1)
			}
			require.ErrorIs(t, err, want)
			require.ErrorIs(t, context.Cause(ctx), want)
			collector.withdrawSession()
			metrics, err = collector.Update()
			require.ErrorIs(t, err, metric.ErrNoData)
			require.Empty(t, metrics)
		})
	}
}

func TestBlkIOTraceSeriesRejectsCounterRollback(t *testing.T) {
	for _, test := range []struct {
		name     string
		rollback func(*blkIOTraceCounters, *blkIOTraceCounters)
	}{
		{
			name: "latency",
			rollback: func(previous, current *blkIOTraceCounters) {
				previous.Buckets[blkIOTraceStageQ2D][0] = 2
				current.Buckets[blkIOTraceStageQ2D][0] = 1
			},
		},
		{
			name: "queued size",
			rollback: func(previous, current *blkIOTraceCounters) {
				previous.QueuedSize[0] = 2
				current.QueuedSize[0] = 1
			},
		},
		{
			name: "issued size",
			rollback: func(previous, current *blkIOTraceCounters) {
				previous.IssuedSize[0] = 2
				current.IssuedSize[0] = 1
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := blkIOTraceCounters{}
			current := blkIOTraceCounters{}
			test.rollback(&previous, &current)
			current.Buckets[blkIOTraceStageD2C][0] = 1
			current.Buckets[blkIOTraceStageQ2G][0] = 1

			key := blkIOTraceHostKey{Major: 8}
			metrics := appendBlkIOTraceIntervalMetrics(
				nil,
				&blkIOTraceSnapshot{host: map[blkIOTraceHostKey]*blkIOTraceCounters{
					key: &previous,
				}},
				&blkIOTraceSnapshot{host: map[blkIOTraceHostKey]*blkIOTraceCounters{
					key: &current,
				}},
				map[[2]uint32]string{{8, 0}: "sda"}, nil,
			)
			if len(metrics) != 0 {
				t.Fatalf("counter rollback exported %d metrics, want none",
					len(metrics))
			}
		})
	}
}

// Public labels aggregate only after raw-identity deltas.

func TestBlkIOTraceContainerIntervalPublicLabels(t *testing.T) {
	for _, test := range []struct {
		name          string
		secondTotal   uint64
		wantPerBucket float64
	}{
		{name: "both containers have IO", secondTotal: 103, wantPerBucket: 5},
		{name: "one container has no IO", secondTotal: 100, wantPerBucket: 2},
		{name: "one raw row rolls back", secondTotal: 99, wantPerBucket: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			first := &pod.Container{
				ID:       "first",
				Name:     "agent",
				Hostname: "node",
				Type:     pod.ContainerTypeDaemonSet,
				Qos:      pod.ContainerQosLevelMin,
				Labels:   map[string]any{observation.FieldContainerNamespace: "namespace"},
			}
			second := *first
			previous := &blkIOTraceSnapshot{
				containers: make(map[blkIOTraceContainerKey]*blkIOTraceCounters),
			}
			current := &blkIOTraceSnapshot{
				containers: make(map[blkIOTraceContainerKey]*blkIOTraceCounters),
			}
			cssContainers := make(map[uint64]*pod.Container)
			// Distinct raw baselines must be subtracted before public labels
			// are combined, including when one row is idle or rolls back.
			for index, container := range []*pod.Container{first, &second} {
				before, after := uint64(10), uint64(12)
				if index == 1 {
					before, after = 100, test.secondTotal
				}
				key := blkIOTraceContainerKey{Blkcg: uint64(index + 1), Serial: uint64(index + 11), Major: 8}
				cssContainers[key.Blkcg] = container
				old := &blkIOTraceCounters{}
				next := *old
				for stage := range old.Buckets {
					for bucket := range old.Buckets[stage] {
						old.Buckets[stage][bucket] = before
						next.Buckets[stage][bucket] = after
					}
				}
				for bucket := range old.QueuedSize {
					old.QueuedSize[bucket], old.IssuedSize[bucket] = before, before
					next.QueuedSize[bucket], next.IssuedSize[bucket] = after, after
				}
				previous.containers[key], current.containers[key] = old, &next
			}

			got := appendBlkIOTraceIntervalMetrics(nil, previous, current,
				map[[2]uint32]string{{8, 0}: "sda"}, cssContainers)
			var want []*metric.Data
			for _, definition := range blkIOTraceStageMetrics {
				for bucket, bound := range blkIOTraceBucketLabels {
					want = append(want, metric.NewContainerGaugeData(first,
						definition.name, float64(bucket+1)*test.wantPerBucket,
						definition.help, map[string]string{
							"disk": "sda", "operation": "read", "le": bound,
						}))
				}
			}
			for _, definition := range []blkIOTraceBucketMetric{blkIOTraceQueuedSizeMetric, blkIOTraceIssuedSizeMetric} {
				for bucket, bound := range ioSizeBucketLabels {
					want = append(want, metric.NewContainerGaugeData(first,
						definition.name, float64(bucket+1)*test.wantPerBucket,
						definition.help, map[string]string{
							"disk": "sda", "operation": "read", "le": bound,
						}))
				}
			}
			require.Len(t, got, len(want))
			require.ElementsMatch(t, want, got)
		})
	}
}

func TestBlkIOTraceContainerIntervalDistinctSeries(t *testing.T) {
	for _, dimension := range []string{"container id", "container labels", "disk", "operation"} {
		t.Run(dimension, func(t *testing.T) {
			first := &pod.Container{
				ID:       "first",
				Name:     "agent",
				Hostname: "node",
				Type:     pod.ContainerTypeDaemonSet,
				Qos:      pod.ContainerQosLevelMin,
				Labels:   map[string]any{observation.FieldContainerNamespace: "namespace"},
			}
			second := *first
			device, operation := "sda", "read"
			firstKey := blkIOTraceContainerKey{Blkcg: 1, Serial: 11, Major: 8}
			secondKey := blkIOTraceContainerKey{Blkcg: 2, Serial: 22, Major: 8}
			switch dimension {
			case "container id":
				second.ID = "container-b"
			case "container labels":
				second.Name = "other-agent"
			case "disk":
				device = "sdb"
				secondKey.Minor = 16
			case "operation":
				operation = "write"
				secondKey.Operation = 1
			}
			previous := &blkIOTraceSnapshot{containers: map[blkIOTraceContainerKey]*blkIOTraceCounters{
				firstKey: {}, secondKey: {},
			}}
			var counters blkIOTraceCounters
			counters.Buckets[blkIOTraceStageQ2D][0] = 1
			current := &blkIOTraceSnapshot{
				containers: map[blkIOTraceContainerKey]*blkIOTraceCounters{
					firstKey: &counters, secondKey: &counters,
				},
			}
			want := appendBlkIOTraceSeries(nil, first, "sda", "read", &counters)
			want = appendBlkIOTraceSeries(want, &second, device, operation, &counters)
			got := appendBlkIOTraceIntervalMetrics(nil, previous, current,
				map[[2]uint32]string{{8, 0}: "sda", {8, 16}: "sdb"},
				map[uint64]*pod.Container{1: first, 2: &second})
			if len(got) != len(want) {
				t.Fatalf("public metric count = %d, want %d for distinct %s", len(got), len(want), dimension)
			}
			require.ElementsMatch(t, want, got)
		})
	}
}

// Snapshot decoding and map layout contracts.

func TestBlkIOTraceSnapshotParsing(t *testing.T) {
	readKey := blkIOTraceHostKey{Major: 8, Minor: 16}
	writeKey := blkIOTraceHostKey{Major: 259, Operation: 1}
	containerKey := blkIOTraceContainerKey{Blkcg: 100, Serial: 11, Major: 259, Operation: 1}
	containerReadKey := blkIOTraceContainerKey{Blkcg: 100, Serial: 11, Major: 8}
	unknownKey := blkIOTraceContainerKey{Blkcg: 200, Serial: 22, Major: 8}
	var readCounters, writeCounters blkIOTraceCounters
	readCounters.Buckets[blkIOTraceStageQ2D][0] = 2
	readCounters.QueuedSize[0] = 4
	readCounters.IssuedSize[2] = 6
	writeCounters.Buckets[blkIOTraceStageQ2G][1] = 3
	writeCounters.QueuedSize[1] = 5
	writeCounters.IssuedSize[3] = 7
	object := &fakeBlkIOTraceMapBPF{maps: map[string][]bpf.MapItem{
		blkDiskBucketMap: {
			ioControlTestMapItem(uint64(0x1000), blkIOTraceDiskCounters{
				Major:    8,
				Minor:    16,
				Counters: [2]blkIOTraceCounters{readCounters, writeCounters},
			}),
			ioControlTestMapItem(uint64(0x2000), blkIOTraceDiskCounters{
				Major:    259,
				Counters: [2]blkIOTraceCounters{1: writeCounters},
			}),
		},
		blkContainerBucketMap: {
			ioControlTestMapItem(containerKey, writeCounters),
			ioControlTestMapItem(containerReadKey, readCounters),
			ioControlTestMapItem(unknownKey, readCounters),
		},
	}}
	session := &blkIOTraceSession{object: object}
	devices := map[[2]uint32]string{{8, 0}: "sda", {259, 0}: "nvme0n1"}
	host, err := session.captureHostLatency()
	require.NoError(t, err)
	require.Len(t, host, 4)
	require.Equal(t, readCounters, *host[readKey])
	require.Equal(t, writeCounters, *host[blkIOTraceHostKey{Major: 8, Minor: 16, Operation: 1}])
	require.Equal(t, writeCounters, *host[writeKey])
	counters, err := session.captureContainerLatency()
	require.NoError(t, err)
	require.Equal(t, map[blkIOTraceContainerKey]*blkIOTraceCounters{
		containerKey: &writeCounters, containerReadKey: &readCounters, unknownKey: &readCounters,
	}, counters, "raw capture retains identities with unavailable metadata")
	container := &pod.Container{
		ID:     "container-id",
		Labels: map[string]any{observation.FieldContainerNamespace: "namespace"},
	}

	t.Run("zero rows and failed reads", func(t *testing.T) {
		rows := object.maps[blkContainerBucketMap]
		t.Cleanup(func() { object.maps[blkContainerBucketMap] = rows; object.errors = nil })
		previous := &blkIOTraceSnapshot{}
		for _, interval := range []struct {
			total   uint64
			readErr error
			want    uint64
			emit    bool
		}{
			{},
			{total: 3, want: 3, emit: true},
			{total: 5, readErr: unix.EIO},
			{total: 7},
			{total: 10, want: 3, emit: true},
		} {
			var value blkIOTraceCounters
			value.Buckets[blkIOTraceStageQ2D][0] = interval.total
			object.maps[blkContainerBucketMap] = nil
			if interval.total != 0 {
				object.maps[blkContainerBucketMap] = []bpf.MapItem{ioControlTestMapItem(containerReadKey, value)}
			}
			object.errors = map[string]error{blkContainerBucketMap: interval.readErr}
			samples, err := session.captureContainerLatency()
			require.ErrorIs(t, err, interval.readErr)
			current := &blkIOTraceSnapshot{
				containers: samples,
			}
			metrics := appendBlkIOTraceIntervalMetrics(nil, previous, current,
				devices, map[uint64]*pod.Container{100: container})
			if interval.emit {
				value.Buckets[blkIOTraceStageQ2D][0] = interval.want
				require.ElementsMatch(t, appendBlkIOTraceSeries(nil, container, "sda", "read", &value), metrics)
			} else {
				require.Empty(t, metrics)
			}
			previous = current
		}
	})
	t.Run("invalid labels retain raw baselines", func(t *testing.T) {
		previous := &blkIOTraceSnapshot{containers: counters}
		for _, interval := range []struct {
			label any
			total uint64
			want  uint64
			emit  bool
		}{
			{label: 123, total: 8},
			{label: "namespace", total: 13, want: 5, emit: true},
			{label: "namespace", total: 15, want: 2, emit: true},
		} {
			container.Labels[observation.FieldContainerNamespace] = interval.label
			writeCounters.Buckets[blkIOTraceStageQ2G][1] = interval.total
			object.maps[blkContainerBucketMap][0] = ioControlTestMapItem(containerKey, writeCounters)
			samples, err := session.captureContainerLatency()
			require.NoError(t, err)
			require.Len(t, samples, 3)
			current := &blkIOTraceSnapshot{
				containers: samples,
			}
			got := appendBlkIOTraceIntervalMetrics(nil, previous, current,
				devices, map[uint64]*pod.Container{100: container})
			if interval.emit {
				var readDelta, writeDelta blkIOTraceCounters
				writeDelta.Buckets[blkIOTraceStageQ2G][1] = interval.want
				want := appendBlkIOTraceSeries(nil, container, "sda", "read", &readDelta)
				want = appendBlkIOTraceSeries(want, container, "nvme0n1", "write", &writeDelta)
				require.ElementsMatch(t, want, got)
			} else {
				require.Empty(t, got)
			}
			previous = current
		}
	})
}

func TestBlkIOTraceCgroupReleaseCleanup(t *testing.T) {
	for _, failure := range []string{"none", "rescan", "counter delete", "marker delete", "concurrent delete"} {
		t.Run(failure, func(t *testing.T) {
			oldKey := blkIOTraceContainerKey{Blkcg: 0x11, Serial: 111, Major: 8}
			secondOldKey := oldKey
			secondOldKey.Operation = 1
			reusedKey := oldKey
			reusedKey.Serial++
			otherKey := blkIOTraceContainerKey{Blkcg: 0x22, Serial: 222, Major: 8}
			markerKey := blkIOTraceContainerKey{Blkcg: oldKey.Blkcg, Serial: oldKey.Serial, Kind: 1}
			var oldCounters, newCounters blkIOTraceCounters
			oldCounters.Buckets[blkIOTraceStageQ2D][0] = 9
			newCounters.Buckets[blkIOTraceStageQ2D][0] = 1
			oldRow := ioControlTestMapItem(oldKey, oldCounters)
			secondOldRow := ioControlTestMapItem(secondOldKey, oldCounters)
			newRow := ioControlTestMapItem(reusedKey, newCounters)
			otherRow := ioControlTestMapItem(otherKey, newCounters)
			marker := ioControlTestMapItem(markerKey, blkIOTraceCounters{})
			object := &fakeBlkIOTraceContainerBPF{fakeBlkIOTraceMapBPF: fakeBlkIOTraceMapBPF{
				maps: map[string][]bpf.MapItem{
					blkContainerBucketMap: {oldRow, secondOldRow, newRow, otherRow, marker},
				},
				// Release can appear after this traversal has passed its old rows.
				dumps: []blkIOTraceTestDump{{items: []bpf.MapItem{newRow, otherRow, marker}}},
			}}
			if failure == "rescan" {
				object.dumps = append(object.dumps, blkIOTraceTestDump{err: unix.EIO})
			}
			failed := false
			object.beforeDelete = func(_ uint32, keys [][]byte) error {
				var key blkIOTraceContainerKey
				require.NoError(t, decodeBPFMapData(keys[0], &key))
				if key.Kind == 1 {
					for _, row := range object.maps[blkContainerBucketMap] {
						var existing blkIOTraceContainerKey
						require.NoError(t, decodeBPFMapData(row.Key, &existing))
						if existing.Kind == 0 && existing.Blkcg == oldKey.Blkcg && existing.Serial == oldKey.Serial {
							t.Fatal("release marker was deleted while old counters remained")
						}
					}
				}
				if failed {
					return nil
				}
				if (failure == "counter delete" && key.Kind == 0) ||
					(failure == "marker delete" && key.Kind == 1) {
					failed = true
					return unix.EIO
				}
				if failure == "concurrent delete" && key.Kind == 0 {
					failed = true
					object.maps[blkContainerBucketMap] = slices.DeleteFunc(object.maps[blkContainerBucketMap], func(row bpf.MapItem) bool {
						return bytes.Equal(row.Key, keys[0])
					})
					return unix.ENOENT
				}
				return nil
			}
			session := &blkIOTraceSession{object: object}
			got, err := session.captureContainerLatency()
			require.NoError(t, err)
			require.Equal(t, map[blkIOTraceContainerKey]*blkIOTraceCounters{
				reusedKey: &newCounters, otherKey: &newCounters,
			}, got, "a released serial must never be re-exported")
			if failure != "none" {
				require.Contains(t, object.maps[blkContainerBucketMap], marker)
			}
			got, err = session.captureContainerLatency()
			require.NoError(t, err)
			require.Equal(t, map[blkIOTraceContainerKey]*blkIOTraceCounters{
				reusedKey: &newCounters, otherKey: &newCounters,
			}, got)
			require.ElementsMatch(t, []bpf.MapItem{newRow, otherRow}, object.maps[blkContainerBucketMap])
		})
	}
}

func TestBlkIOTraceCgroupSerialBaselines(t *testing.T) {
	container := newIOControlAttributionTestContainer("container", 0x11, time.Unix(100, 0))
	oldKey := blkIOTraceContainerKey{Blkcg: 0x11, Serial: 111, Major: 8}
	newKey := oldKey
	newKey.Serial++
	var oldCounters, newCounters blkIOTraceCounters
	oldCounters.Buckets[blkIOTraceStageQ2D][0] = 9
	newCounters.Buckets[blkIOTraceStageQ2D][0] = 1
	previous := &blkIOTraceSnapshot{containers: map[blkIOTraceContainerKey]*blkIOTraceCounters{oldKey: &oldCounters}}
	current := &blkIOTraceSnapshot{
		containers: map[blkIOTraceContainerKey]*blkIOTraceCounters{newKey: &newCounters},
	}
	got := appendBlkIOTraceIntervalMetrics(nil, previous, current,
		ioControlTestDiskNames(), map[uint64]*pod.Container{0x11: container})
	require.ElementsMatch(t, appendBlkIOTraceSeries(nil, container, "sda", "read", &newCounters), got)
}

// Host baselines across optional-source and cleanup failures.

// A newly started session measures from its first successful Host baseline.
func TestBlkIOTraceCollectionHostBaseline(t *testing.T) {
	originalPrefix := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(t.TempDir())
	t.Cleanup(func() { procfs.RootPrefix(originalPrefix) })

	for _, hasOptionalReadError := range []bool{false, true} {
		t.Run(fmt.Sprintf("optional read error=%t", hasOptionalReadError), func(t *testing.T) {
			object := &fakeBlkIOTraceMapBPF{maps: map[string][]bpf.MapItem{
				blkDiskBucketMap: {ioControlTestMapItem(uint64(0x1000), blkIOTraceDiskCounters{Major: 4095, Minor: 1})},
			}}
			session := &blkIOTraceSession{
				object:   object,
				previous: &blkIOTraceSnapshot{},
				devices:  ioControlTestDiskNames(),
				cancel:   func(error) { t.Fatal("optional read canceled host tracing") },
			}
			collector := &blkIOTraceTracing{session: session}
			metrics, err := collector.Update()
			if err != nil || len(metrics) != 0 || session.previous == nil {
				t.Fatalf("initial collection: metrics %d, baseline %v, error %v",
					len(metrics), session.previous, err)
			}

			key := blkIOTraceHostKey{Major: 4095, Minor: 1, Operation: 1}
			for index, interval := range []struct {
				total uint64
				want  float64
			}{
				{total: 100, want: 100},
				{total: 100, want: 0},
				{total: 103, want: 3},
			} {
				if hasOptionalReadError && index == 0 {
					object.errors = map[string]error{blkContainerBucketMap: unix.EIO}
				} else {
					object.errors = nil
				}
				counters := blkIOTraceCounters{}
				counters.Buckets[blkIOTraceStageQ2D][0] = interval.total
				object.maps[blkDiskBucketMap] = []bpf.MapItem{
					ioControlTestMapItem(uint64(0x1000), blkIOTraceDiskCounters{
						Major:    key.Major,
						Minor:    key.Minor,
						Counters: [2]blkIOTraceCounters{1: counters},
					}),
				}
				metrics, err = collector.Update()
				if err != nil {
					t.Fatalf("collection at total %d: %v", interval.total, err)
				}
				require.Equal(t, interval.total, session.previous.host[key].Buckets[blkIOTraceStageQ2D][0])
				seriesSize := blkIOTraceStageCount*blkIOTraceBucketCount + 2*ioSizeBucketCount
				if len(metrics) != 2*seriesSize+2 {
					t.Fatalf("collection at total %d returned %d metrics",
						interval.total, len(metrics))
				}
				for bucket := range blkIOTraceBucketCount {
					want := metric.NewGaugeData(blkIOTraceStageMetrics[0].name,
						interval.want, blkIOTraceStageMetrics[0].help, map[string]string{
							"disk": "sda", "operation": "write", "le": blkIOTraceBucketLabels[bucket],
						})
					if !slices.ContainsFunc(metrics, func(data *metric.Data) bool {
						return reflect.DeepEqual(data, want)
					}) {
						t.Fatalf("total %d, write Q2D bucket %d: missing value %v",
							interval.total, bucket, interval.want)
					}
				}
			}
		})
	}
}

func TestBlkIOTraceCollectionRebuildsBaselineAfterReadFailure(t *testing.T) {
	originalPrefix := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(t.TempDir())
	t.Cleanup(func() { procfs.RootPrefix(originalPrefix) })

	for _, source := range []string{blkDiskBucketMap, ioControlStatusMap} {
		t.Run(source, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			failure := errors.New("required map failed")
			key := blkIOTraceHostKey{Major: 4095, Minor: 1, Operation: 0}
			previousCounters := blkIOTraceCounters{}
			previousCounters.Buckets[blkIOTraceStageQ2D][0] = 10
			currentCounters := previousCounters
			currentCounters.Buckets[blkIOTraceStageQ2D][0] = 15
			previous := &blkIOTraceSnapshot{
				capturedAt: time.Unix(100, 0),
				host: map[blkIOTraceHostKey]*blkIOTraceCounters{
					key: &previousCounters,
				},
				containers: make(map[blkIOTraceContainerKey]*blkIOTraceCounters),
			}
			object := &fakeBlkIOTraceMapBPF{
				maps: map[string][]bpf.MapItem{
					blkDiskBucketMap: {
						ioControlTestMapItem(uint64(0x1000), blkIOTraceDiskCounters{
							Major:    key.Major,
							Minor:    key.Minor,
							Counters: [2]blkIOTraceCounters{0: currentCounters},
						}),
					},
				},
				errors: map[string]error{
					source: failure,
				},
			}
			session := &blkIOTraceSession{
				object:   object,
				previous: previous,
				devices:  ioControlTestDiskNames(),
				cancel:   cancel,
			}
			collector := &blkIOTraceTracing{session: session}

			for range 2 {
				metrics, err := collector.Update()
				require.ErrorIs(t, err, failure)
				require.Empty(t, metrics)
				require.Nil(t, context.Cause(ctx))
				if session.previous != nil {
					t.Fatal("failed collection retained a valid interval baseline")
				}
				if got := *previous.host[key]; got != previousCounters {
					t.Fatal("failed collection modified the previous snapshot")
				}
			}

			delete(object.errors, source)
			metrics, err := collector.Update()
			if !errors.Is(err, metric.ErrNoData) || len(metrics) != 0 {
				t.Fatalf("recovery Update() = %v, %v; want no-data baseline", metrics, err)
			}
			if *session.previous.host[key] != currentCounters {
				t.Fatal("recovery did not commit the current counters")
			}
			recoveredAt := session.previous.capturedAt
			currentCounters.Buckets[blkIOTraceStageQ2D][0] = 20
			object.maps[blkDiskBucketMap] = []bpf.MapItem{
				ioControlTestMapItem(uint64(0x1000), blkIOTraceDiskCounters{
					Major:    key.Major,
					Minor:    key.Minor,
					Counters: [2]blkIOTraceCounters{0: currentCounters},
				}),
			}
			metrics, err = collector.Update()
			if err != nil {
				t.Fatalf("Update() error = %v", err)
			}
			seriesSize := blkIOTraceStageCount*blkIOTraceBucketCount + 2*ioSizeBucketCount
			wantMetricCount := 2*seriesSize + 2
			if len(metrics) != wantMetricCount {
				t.Fatalf("metric count = %d, want %d", len(metrics),
					wantMetricCount)
			}
			for _, bucket := range []int{0, blkIOTraceBucketCount - 1} {
				want := metric.NewGaugeData(blkIOTraceStageMetrics[0].name, 5,
					blkIOTraceStageMetrics[0].help, map[string]string{
						"disk": "sda", "operation": "read", "le": blkIOTraceBucketLabels[bucket],
					})
				if !slices.ContainsFunc(metrics, func(data *metric.Data) bool {
					return reflect.DeepEqual(data, want)
				}) {
					t.Fatalf("read Q2D bucket %d: missing value 5", bucket)
				}
			}
			if metrics[len(metrics)-2].Value != float64(recoveredAt.UnixNano())/1e9 {
				t.Fatalf("interval start = %v, want recovered boundary %v",
					metrics[len(metrics)-2].Value, recoveredAt)
			}
			if session.previous == previous {
				t.Fatal("successful collection did not advance the baseline")
			}

			replacement := &blkIOTraceSession{object: object, previous: &blkIOTraceSnapshot{}, devices: ioControlTestDiskNames()}
			collector.session = replacement
			metrics, err = collector.Update()
			if err != nil {
				t.Fatalf("replacement Update() error = %v", err)
			}
			if len(metrics) != 0 {
				t.Fatalf("new session exported histogram metrics before a baseline: %v", metrics)
			}
			if replacement.previous == nil {
				t.Fatal("new session did not establish its own baseline")
			}
		})
	}
}

// Session withdrawal waits for in-flight collection.

type blockingBlkIOTraceBPF struct {
	bpf.BPF
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*blockingBlkIOTraceBPF) MapIDByName(string) uint32 {
	return 2
}

func (*blockingBlkIOTraceBPF) DumpMap(uint32) ([]bpf.MapItem, error) {
	return nil, nil
}

func (*blockingBlkIOTraceBPF) ReadMap(_ uint32, _ []byte) ([]byte, error) {
	return bytesutil.ToBytes(ioControlStatus{}), nil
}

func (b *blockingBlkIOTraceBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	if name != blkDiskBucketMap {
		return nil, nil
	}
	b.once.Do(func() { close(b.started) })
	<-b.release
	return []bpf.MapItem{ioControlTestMapItem(uint64(0x1000), blkIOTraceDiskCounters{Major: 8})}, nil
}

func TestBlkIOTraceSessionWaitsForCollectionBeforeWithdrawal(t *testing.T) {
	object := &blockingBlkIOTraceBPF{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	releaseRead := sync.OnceFunc(func() { close(object.release) })
	t.Cleanup(releaseRead)
	session := &blkIOTraceSession{object: object, previous: &blkIOTraceSnapshot{}, devices: ioControlTestDiskNames()}
	collector := &blkIOTraceTracing{session: session}

	updateDone := make(chan error, 1)
	go func() {
		_, err := collector.Update()
		updateDone <- err
	}()
	select {
	case <-object.started:
	case <-time.After(time.Second):
		t.Fatal("collection did not start its map read")
	}
	withdrawStarted := make(chan struct{})
	withdrawDone := make(chan struct{})
	go func() {
		close(withdrawStarted)
		collector.withdrawSession()
		close(withdrawDone)
	}()
	<-withdrawStarted

	// Withdrawal must wait while the collector is still using the BPF maps.
	select {
	case <-withdrawDone:
		t.Fatal("session was withdrawn while collection used its BPF maps")
	case <-time.After(20 * time.Millisecond):
	}

	releaseRead()
	select {
	case err := <-updateDone:
		if err != nil {
			t.Fatalf("Update() returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("collection did not finish after its map read resumed")
	}
	select {
	case <-withdrawDone:
	case <-time.After(time.Second):
		t.Fatal("session withdrawal did not resume after collection")
	}
	if collector.session != nil {
		t.Fatal("withdrawn session remains published")
	}
}

func TestBlkIOTraceDiskEnrollmentFailure(t *testing.T) {
	for _, failure := range []string{"sysfs", "write", "read", "disarm", "disk table full"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "block", "sda", "queue")
			require.NoError(t, os.MkdirAll(path, 0o700))
			object := &fakeBlkIOTraceQueueBPF{result: 2}
			if failure != "sysfs" {
				require.NoError(t, os.WriteFile(filepath.Join(path, "iostats"), []byte("1\n"), 0o600))
			}
			switch failure {
			case "write":
				object.writeErr = unix.EIO
			case "read":
				object.readErr = unix.EIO
			case "disarm":
				object.deleteErr = unix.EIO
			case "disk table full":
				object.hostErr = unix.E2BIG
			}
			session := &blkIOTraceSession{object: object}
			err := session.discoverDisks(root)
			require.Error(t, err)
			if failure == "disk table full" {
				require.ErrorIs(t, err, types.ErrTracingStopped)
				require.ErrorContains(t, err, "BLK_IOTRACE_DISKS")
			} else if failure != "sysfs" {
				require.ErrorIs(t, err, unix.EIO)
			}
			if failure != "disarm" {
				require.False(t, object.resultArmed)
			}
		})
	}
}
