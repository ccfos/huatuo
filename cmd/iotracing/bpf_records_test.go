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

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"capnproto.org/go/capnp/v3"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/toolstream/transport"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBPFFilesystemIOLayout(t *testing.T) {
	t.Parallel()

	var record bpfFilesystemIO

	assert.Equal(t, uintptr(376), unsafe.Sizeof(record))
	assert.Equal(t, uintptr(0), unsafe.Offsetof(record.TGID))
	assert.Equal(t, uintptr(4), unsafe.Offsetof(record.PathInitialized))
	assert.Equal(t, uintptr(8), unsafe.Offsetof(record.DevID))
	assert.Equal(t, uintptr(16), unsafe.Offsetof(record.FsWriteBytes))
	assert.Equal(t, uintptr(64), unsafe.Offsetof(record.Latency))
	assert.Equal(t, uintptr(104), unsafe.Offsetof(record.Comm))
	assert.Equal(t, uintptr(120), unsafe.Offsetof(record.PathSegs))
}

func TestBPFFilesystemIOPathName(t *testing.T) {
	t.Parallel()

	t.Run("missing path", func(t *testing.T) {
		record := bpfFilesystemIO{Ino: 1}

		assert.Empty(t, record.PathName())
	})

	t.Run("captured path", func(t *testing.T) {
		record := bpfFilesystemIO{Ino: 1}
		copy(record.PathSegs[0][:], "io")
		copy(record.PathSegs[1][:], "huatuo-iotracing.test")
		copy(record.PathSegs[2][:], "/")

		assert.Equal(t, "/huatuo-iotracing.test/io", record.PathName())
	})
}

func TestReportAfterCollectionCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    path,
		ServiceName: "iotracing",
		Version:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	traceErr := errors.New("collection failed after snapshot")
	if err := writeToolstreamReport(ctx, client, &types.IOTracingSnapshot{}, traceErr); !errors.Is(err, traceErr) || errors.Is(err, toolstream.ErrOutputCanceled) {
		t.Fatalf("report = %v, want collection error only", err)
	}
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	decoder := capnp.NewDecoder(peer)
	message, err := decoder.Decode()
	if err != nil {
		t.Fatal(err)
	}
	message.Release()
	for _, wantEnd := range []bool{false, true} {
		message, err := decoder.Decode()
		if err != nil {
			t.Fatal(err)
		}
		root, err := transport.ReadRootMessage(message)
		if err != nil {
			message.Release()
			t.Fatal(err)
		}
		chunk, err := root.Chunk()
		if err != nil {
			message.Release()
			t.Fatal(err)
		}
		gotEnd := chunk.End()
		message.Release()
		if gotEnd != wantEnd {
			t.Fatalf("End = %v, want %v", gotEnd, wantEnd)
		}
	}
}

func TestReportDeadlineUnblocksWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    path,
		ServiceName: "iotracing",
		Version:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	done := make(chan error, 1)
	go func() {
		done <- writeToolstreamReport(t.Context(), client, &types.IOTracingSnapshot{
			StallStacks: []types.IOScheduleEvent{{Comm: strings.Repeat("x", 1<<20)}},
		}, nil)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, toolstream.ErrOutputTimeout) || errors.Is(err, toolstream.ErrOutputCanceled) {
			t.Fatalf("report = %v, want timeout", err)
		}
	case <-time.After(toolstream.DefaultSendTimeout + time.Second):
		_ = client.Close()
		<-done
		t.Fatal("report finalization did not return after the send timeout")
	}
}

var _ bpf.PerfEventReader = (*reportTestReader)(nil)

type reportTestReader struct {
	bpf.PerfEventReader
	readErr       error
	hasRead       bool
	hasSampleLoss bool
}

func (r *reportTestReader) ReadInto(data any) error {
	if r.hasSampleLoss {
		r.hasSampleLoss = false
		return bpf.ErrPerfEventSamplesLost
	}
	if r.hasRead {
		return r.readErr
	}

	r.hasRead = true
	event := data.(*bpfScheduleDelay)
	event.TGID = 1
	event.TID = 2
	event.CPU = 3
	event.DurationNS = 2500
	copy(event.Comm[:], "init")
	return nil
}

type reportTestBPF struct {
	bpf.BPF
	t        *testing.T
	rows     []bpf.MapItem
	detached bool
	closed   bool
}

func (b *reportTestBPF) Detach() error {
	if b.detached {
		b.t.Fatal("detached the shared probes twice")
	}
	b.detached = true
	return nil
}

// The kernel is replaced at Start. The runner still owns the reader, the
// shared detach, delivery to the formatter and cleanup.
type traceFixture struct{ *traceSession }

func (f traceFixture) Start(ctx context.Context) error {
	_, f.stopReading = context.WithCancel(ctx)
	if f.started.IsZero() {
		f.started = time.Now()
	}
	return nil
}

func runTraceFixture(t *testing.T, session *traceSession) error {
	t.Helper()
	meta := session.profiler()
	meta.Impl = traceFixture{session}
	return profile.Run(t.Context(), session.options.output, meta)
}

func (*reportTestReader) Close() error { return nil }

func (b *reportTestBPF) Close() error {
	b.closed = true
	return nil
}

func (*reportTestBPF) MapIDByName(name string) uint32 {
	if name == "io_dropped" {
		return 1
	}
	return 0
}

func (*reportTestBPF) ReadMap(uint32, []byte) ([]byte, error) {
	return make([]byte, 8), nil
}

func (b *reportTestBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	b.t.Helper()
	if name == "io_counts" && b.detached {
		return nil, bpf.ErrMapNotFound
	}
	if !b.detached || name != bpfSourceMapName {
		b.t.Fatalf("map dump before detach or unexpected map: %s", name)
	}
	return b.rows, nil
}

type failingReportOutput struct{ err error }

func (w failingReportOutput) Write([]byte) (int, error) { return 0, w.err }

func TestTraceFinalization(t *testing.T) {
	readerErr := errors.New("reader failed")
	outputErr := errors.New("output failed")
	for _, test := range []struct {
		name          string
		beforeRead    bool
		hasSampleLoss bool
		readErr       error
		wantStalls    int
	}{
		{name: "error before first event", beforeRead: true, readErr: readerErr},
		{name: "error after event", readErr: readerErr},
		{name: "normal cancellation", readErr: types.ErrExitByCancelCtx, wantStalls: 1},
		{name: "sample loss", hasSampleLoss: true, readErr: types.ErrExitByCancelCtx, wantStalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var row bytes.Buffer
			record := bpfFilesystemIO{
				TGID: 1, FsReadBytes: 8192, FsWriteBytes: 16384,
				BlockReadBytes: 2048, BlockWriteBytes: 4096,
			}
			if err := binary.Write(&row, binary.LittleEndian, &record); err != nil {
				t.Fatal(err)
			}
			object := &reportTestBPF{t: t, rows: []bpf.MapItem{{Value: row.Bytes()}}}
			const sampled = 250 * time.Millisecond
			started := time.Now().Add(-sampled)
			session := traceSession{
				object: object,
				reader: &reportTestReader{
					hasRead:       test.beforeRead,
					hasSampleLoss: test.hasSampleLoss,
					readErr:       test.readErr,
				},
				started: started,
			}
			session.cfg = ioConfig{
				durationSecond:     10,
				maxProcess:         1,
				maxFilesPerProcess: 1,
				maxStack:           2,
			}
			session.options.output = profile.RunConfig{
				OutputFormat:      formatter.FormatSVG,
				OutputDestination: t.TempDir(),
			}
			var output, stderr bytes.Buffer
			session.local = &jsonWriter{w: &output}
			runErr := runTraceFixture(t, &session)
			traceErr := session.finishLocal(&stderr, runErr)
			require.True(t, object.closed)
			if errors.Is(test.readErr, readerErr) {
				require.ErrorIs(t, traceErr, readerErr)
				require.Nil(t, session.diagnostics)
				require.Empty(t, output.Bytes())
				require.False(t, object.detached)
				return
			}

			require.NoError(t, traceErr)
			require.True(t, object.detached)
			require.Contains(t, stderr.String(), "read file IO capture")
			elapsed := time.Since(started)
			var got types.IOTracingSnapshot
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatalf("decode actual output: %v", err)
			}
			if got.FailureReason != "" || len(got.StallStacks) != test.wantStalls {
				t.Fatalf("diagnostics = %+v", got)
			}
			if test.wantStalls != 0 {
				stall := got.StallStacks[0]
				if stall.PID != 1 || stall.Comm != "init" || stall.ScheduleLatencyUS != 2 ||
					stall.TID != 2 || stall.CPU != 3 {
					t.Fatalf("reported stall = %+v", stall)
				}
			}
			if len(got.Processes) != 1 || len(got.Processes[0].TotalFiles) != 1 {
				t.Fatalf("completed process IO lost: %+v", got.Processes)
			}
			process := got.Processes[0]
			file := process.TotalFiles[0]
			for _, rate := range []struct {
				bytes, process, file uint64
			}{
				{bytes: record.FsReadBytes, process: process.TotalFsReadBps, file: file.FsReadBps},
				{bytes: record.FsWriteBytes, process: process.TotalFsWriteBps, file: file.FsWriteBps},
				{bytes: record.BlockReadBytes, process: process.TotalDiskReadBps, file: file.DiskReadBps},
				{bytes: record.BlockWriteBytes, process: process.TotalDiskWriteBps, file: file.DiskWriteBps},
			} {
				minimum := uint64(float64(rate.bytes) / elapsed.Seconds())
				maximum := uint64(float64(rate.bytes) / sampled.Seconds())
				if rate.process != rate.file || rate.process < minimum || rate.process > maximum {
					t.Fatalf("partial rate = %+v, want [%d, %d] B/s", rate, minimum, maximum)
				}
			}
			err := writeReport(&jsonWriter{w: failingReportOutput{outputErr}}, session.diagnostics, nil)
			require.ErrorIs(t, err, outputErr)
		})
	}
}

type combinedStopTestBPF struct {
	*reportTestBPF
	profile      ioProfileSnapshotBPF
	profileReads int
	counterReads int
}

func (b *combinedStopTestBPF) MapIDByName(name string) uint32 {
	return b.profile.MapIDByName(name)
}

func (b *combinedStopTestBPF) ReadMap(mapID uint32, key []byte) ([]byte, error) {
	if !b.detached {
		b.t.Fatal("profile counters read before probe detachment")
	}
	b.counterReads++
	return b.profile.ReadMap(mapID, key)
}

func (b *combinedStopTestBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	if name == bpfSourceMapName {
		return b.reportTestBPF.DumpMapByName(name)
	}
	if name == "io_counts" {
		if !b.detached {
			b.t.Fatal("profile read before probe detachment")
		}
		b.profileReads++
	}

	return b.profile.DumpMapByName(name)
}

func TestIOProfileFinalization(t *testing.T) {
	for _, test := range []struct {
		name            string
		stackMapDrops   []uint64
		collectionDrops uint64
		missedReturns   uint64
		isSVGDisabled   bool
	}{
		{name: "normal stop"},
		{
			name:          "diagnostics alone skip profile maps",
			isSVGDisabled: true,
			missedReturns: 1,
		},
		{
			name:            "collection loss preserves original diagnostics",
			collectionDrops: 3,
		},
		{
			name:          "stack map rejections preserve diagnostics and totals",
			stackMapDrops: []uint64{2, 3},
		},
		{
			name:          "missed returns report collection loss with other warnings",
			stackMapDrops: []uint64{2, 3},
			missedReturns: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var row bytes.Buffer
			if err := binary.Write(&row, binary.LittleEndian, bpfFilesystemIO{
				TGID:           math.MaxUint32,
				FsReadBytes:    4096,
				BlockReadBytes: 4096,
			}); err != nil {
				t.Fatal(err)
			}
			key := abi.IotracingProfileKey{
				Group: abi.IotracingProfileGroupKey{
					TGID:      math.MaxUint32,
					Direction: uint32(abi.IotracingProfileRead),
				},
				UserStack: -1,
			}
			value := abi.IotracingProfileValue{
				Bytes:         4096,
				Count:         1,
				DurationSumNS: 1000,
			}
			object := &combinedStopTestBPF{
				reportTestBPF: &reportTestBPF{
					t:    t,
					rows: []bpf.MapItem{{Value: row.Bytes()}},
				},
				profile: ioProfileSnapshotBPF{
					dropped:       test.collectionDrops,
					stackMapDrops: test.stackMapDrops,
					missedReturns: test.missedReturns,
					items:         []bpf.MapItem{ioProfileMapItem(t, &key, value)},
				},
			}
			session := traceSession{
				object:  object,
				reader:  &reportTestReader{hasRead: true, readErr: types.ErrExitByCancelCtx},
				started: time.Now().Add(-time.Second),
			}
			session.cfg = ioConfig{
				durationSecond:     30,
				maxProcess:         1,
				maxFilesPerProcess: 1,
			}
			session.stopReading = func() {}
			var output bytes.Buffer
			session.local = &jsonWriter{w: &output}
			session.options.isProfileDisabled = test.isSVGDisabled
			session.options.output.OutputFormat = formatter.FormatSVG

			require.NoError(t, session.ReadDataLoop(t.Context(), nil))
			require.False(t, object.detached)
			require.Nil(t, session.diagnostics)

			var data pipeline.SampleBatch
			err := session.Finalize(t.Context(), func(batch *pipeline.SampleBatch) error {
				data.Samples = append(data.Samples, batch.Samples...)
				data.DroppedSamples = batch.DroppedSamples
				return nil
			})
			require.NoError(t, err)
			require.True(t, object.detached)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
			require.Len(t, fields, 2)
			require.Contains(t, fields, "process_file_io_stats")
			require.Contains(t, fields, "io_schedule_timeout_stacks")
			snapshot := session.diagnostics
			require.NotNil(t, snapshot)
			require.Len(t, snapshot.Processes, 1)
			require.Positive(t, snapshot.Processes[0].TotalFsReadBps)
			if test.isSVGDisabled {
				require.Empty(t, data.Samples)
				require.Zero(t, object.profileReads)
				require.Zero(t, object.counterReads)
				require.Empty(t, snapshot.IOProfileError)
				return
			}
			if object.profileReads != 1 {
				t.Fatalf("profile lost at stop: %+v", snapshot)
			}
			if test.collectionDrops != 0 {
				want := fmt.Sprintf("IO profile could not account for %d operations during collection", test.collectionDrops)
				require.Equal(t, want, snapshot.IOProfileError)
			} else if len(test.stackMapDrops) == 0 {
				require.Empty(t, snapshot.IOProfileError)
			} else {
				require.Contains(t, snapshot.IOProfileError, "stack or sampling map rejected 5 samples")
				require.Contains(t, snapshot.IOProfileError, "unknown user stacks")
			}
			const missedReturnWarning = "IO profile missed file IO returns " +
				"before the next operation on the same thread (count=1)"
			hasMissedReturn := strings.Contains(snapshot.IOProfileError, missedReturnWarning)
			require.Equal(t, test.missedReturns != 0, hasMissedReturn)
			require.Equal(t, test.missedReturns+test.collectionDrops, data.DroppedSamples[types.DropReasonCollection])

			require.Len(t, data.Samples, 1)
			sample := data.Samples[0]
			assert.Equal(t, []types.ProfileFrame{{Name: types.IOProfileUnknownUserStack}}, sample.UserFrames)
			assert.Equal(t, []int64{1, 1000, 4096}, sample.Value)
		})
	}
}

// Map snapshots exercise the same binary decoding boundary as a detached BPF
// object, without initializing kernel or container-discovery resources.
type ioProfileSnapshotBPF struct {
	bpf.BPF
	items         []bpf.MapItem
	onDumpCounts  func()
	stacks        map[uint32][]byte
	mapDrops      uint64
	dropped       uint64
	stackMapDrops []uint64
	missedReturns uint64
}

func (b *ioProfileSnapshotBPF) MapIDByName(name string) uint32 {
	switch name {
	case "stack_map_a":
		return 1
	case "io_dropped":
		return 2
	default:
		return 0
	}
}

func (b *ioProfileSnapshotBPF) ReadMap(mapID uint32, key []byte) ([]byte, error) {
	index := binary.NativeEndian.Uint32(key)
	switch mapID {
	case 1:
		return b.stacks[index], nil
	case 2:
		counts := [abi.IotracingProfileDropMax][]uint64{
			abi.IotracingProfileDropCollection:   {b.dropped},
			abi.IotracingProfileDropStackMap:     b.stackMapDrops,
			abi.IotracingProfileDropMissedReturn: {b.missedReturns},
			abi.IotracingProfileDropAggregation:  {b.mapDrops},
		}
		if len(counts[index]) == 0 {
			return make([]byte, 8), nil
		}
		return binary.Append(nil, binary.NativeEndian, counts[index])
	default:
		return nil, fmt.Errorf("unexpected profile map ID %d", mapID)
	}
}

func (b *ioProfileSnapshotBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	switch name {
	case "io_counts":
		if b.onDumpCounts != nil {
			b.onDumpCounts()
		}
		return b.items, nil
	default:
		return nil, fmt.Errorf("unexpected fixture map %q", name)
	}
}

func ioProfileMapItem(t *testing.T, key *abi.IotracingProfileKey, counters ...abi.IotracingProfileValue) bpf.MapItem {
	t.Helper()
	rawKey, err := binary.Append(nil, binary.NativeEndian, key)
	require.NoError(t, err)
	rawValue, err := binary.Append(nil, binary.NativeEndian, counters)
	require.NoError(t, err)

	return bpf.MapItem{
		Key:   rawKey,
		Value: rawValue,
	}
}

type ioStackEventReader struct {
	bpf.PerfEventReader
	event *abi.IotracingProfileStackEvent
}

func (r *ioStackEventReader) ReadInto(data any) error {
	if r.event == nil {
		return types.ErrExitByCancelCtx
	}
	*data.(*abi.IotracingProfileStackEvent) = *r.event
	r.event = nil

	return nil
}

func (*ioStackEventReader) Close() error { return nil }

type ioStackEventBPF struct {
	*ioProfileSnapshotBPF
	reader bpf.PerfEventReader
}

func (b *ioStackEventBPF) EventPipeByName(context.Context, string, uint32) (bpf.PerfEventReader, error) {
	return b.reader, nil
}

func TestIOProfileChecksDeadlineAfterCounterDump(t *testing.T) {
	for _, items := range [][]bpf.MapItem{nil, {{Key: []byte{1}}}} {
		ctx, cancel := context.WithCancelCause(t.Context())
		fixture := &ioProfileSnapshotBPF{
			items:        items,
			onDumpCounts: func() { cancel(context.DeadlineExceeded) },
		}
		err := ioprofile.EnqueueSamples(ctx, fixture, false, nil, func(*pipeline.SampleBatch) error {
			t.Fatal("submitted samples after timeout")
			return nil
		})
		cancel(nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
}

func TestIOProfileKeepsDistinctUnresolvedStacks(t *testing.T) {
	fixture := &ioProfileSnapshotBPF{stacks: make(map[uint32][]byte)}
	for i, root := range []uint64{0x1111, 0x2222} {
		var addresses [127]uint64
		addresses[0] = 0x1234
		addresses[1] = root
		rawStack, err := binary.Append(nil, binary.NativeEndian, addresses)
		if err != nil {
			t.Fatal(err)
		}
		fixture.stacks[uint32(i)] = rawStack
		key := abi.IotracingProfileKey{
			Group: abi.IotracingProfileGroupKey{
				TGID:      math.MaxInt32,
				Direction: uint32(abi.IotracingProfileWrite),
			},
			UserStack: int32(i),
		}
		copy(key.Comm[:], "same-comm")
		value := abi.IotracingProfileValue{
			Bytes:         uint64(i+1) * 19,
			Count:         1,
			DurationSumNS: 1000,
		}
		fixture.items = append(fixture.items, ioProfileMapItem(t, &key, value))
	}

	// A blocked procfs read stands in for a stalled symbol lookup.
	root := t.TempDir()
	stat := filepath.Join(root, "proc", strconv.Itoa(math.MaxInt32), "stat")
	if err := os.MkdirAll(filepath.Dir(stat), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(stat, 0o600); err != nil {
		t.Fatal(err)
	}
	previousRoot := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(root)
	t.Cleanup(func() { procfs.RootPrefix(previousRoot) })

	worker, err := ioprofile.StartStackResolver(t.Context(), &ioStackEventBPF{
		ioProfileSnapshotBPF: fixture,
		reader: &ioStackEventReader{
			event: &abi.IotracingProfileStackEvent{TGID: math.MaxInt32},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()

	var fd int
	if !assert.Eventually(t, func() bool {
		var openErr error
		fd, openErr = unix.Open(stat, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		return openErr == nil
	}, time.Second, time.Millisecond) {
		return
	}
	defer unix.Close(fd)

	var window pipeline.SampleBatch
	completed := make(chan error, 1)
	go func() {
		completed <- ioprofile.EnqueueSamples(t.Context(), fixture, false, worker, func(batch *pipeline.SampleBatch) error {
			window.Samples = append(window.Samples, batch.Samples...)
			return nil
		})
	}()
	select {
	case err := <-completed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("symbol lookup blocked profile finalization")
	}
	require.Len(t, window.Samples, 2)
	branches := map[string]int64{}
	for i := range window.Samples {
		row := &window.Samples[i]
		assert.Contains(t, row.Labels, types.ProfileStringLabel(types.ProfileLabelComm, "same-comm"))
		assert.Contains(t, row.Labels, types.ProfilePIDLabel(math.MaxInt32))
		require.Len(t, row.UserFrames, 2)
		assert.Equal(t, "0x1234", row.UserFrames[1].Name)
		branches[row.UserFrames[0].Name] = row.Value[2]
	}
	if len(branches) != 2 || branches["0x1111"] != 19 || branches["0x2222"] != 38 {
		t.Fatalf("distinct raw stacks were merged or misread: %v", branches)
	}
}

func TestIOProfilePerCPUCounterReduction(t *testing.T) {
	key := abi.IotracingProfileKey{
		Group: abi.IotracingProfileGroupKey{
			TGID:      0,
			Direction: uint32(abi.IotracingProfileRead),
		},
		UserStack: -1,
	}
	copy(key.Comm[:], "idle")
	complete := ioProfileMapItem(
		t,
		&key,
		abi.IotracingProfileValue{
			Bytes:         4096,
			Count:         1,
			DurationSumNS: 200,
		},
		abi.IotracingProfileValue{},
		abi.IotracingProfileValue{
			Bytes:         17,
			Count:         1,
			DurationSumNS: 300,
		},
	)
	truncated := complete
	truncated.Value = truncated.Value[:len(truncated.Value)-1]

	for _, test := range []struct {
		name      string
		item      bpf.MapItem
		wantError bool
	}{
		{
			name: "complete",
			item: complete,
		},
		{
			name:      "truncated",
			item:      truncated,
			wantError: true,
		},
		{
			name:      "overflow",
			item:      ioProfileMapItem(t, &key, abi.IotracingProfileValue{Count: math.MaxUint64}),
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var window pipeline.SampleBatch
			fixture := &ioProfileSnapshotBPF{items: []bpf.MapItem{test.item}}
			err := ioprofile.EnqueueSamples(t.Context(), fixture, false, nil, func(batch *pipeline.SampleBatch) error {
				window.Samples = append(window.Samples, batch.Samples...)
				return nil
			})
			if test.wantError {
				if err == nil {
					t.Fatal("invalid per-CPU counters accepted")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			require.Len(t, window.Samples, 1)
			row := window.Samples[0]
			assert.Equal(t, []int64{2, 500, 4113}, row.Value)
			assert.Contains(t, row.Labels, types.ProfilePIDLabel(0))
			assert.Contains(t, row.Labels, types.ProfileStringLabel(types.ProfileLabelComm, "idle"))
			assert.Contains(t, row.Labels, types.ProfileStringLabel(types.ProfileLabelIODirection, "read"))
		})
	}
}

func TestIOProfileFullMapCountsOnlyDroppedCalls(t *testing.T) {
	fixture := &ioProfileSnapshotBPF{
		mapDrops:      105,
		stackMapDrops: []uint64{1, 2},
		missedReturns: 1,
	}
	dropped, warnings, err := ioprofile.ReadDroppedSamples(fixture)
	require.NoError(t, err)
	assert.Contains(t, warnings, "IO profile aggregation overflow: 105 successful operations omitted")
	assert.EqualValues(t, 106, dropped[types.DropReasonCollection])
}

func TestIOProfilePublishesBeforeAdvertising(t *testing.T) {
	const css = uint64(0xffff888012345671)
	pid := uint32(os.Getpid())
	fixture := &ioProfileSnapshotBPF{}
	key := abi.IotracingProfileKey{
		Group: abi.IotracingProfileGroupKey{
			TGID:           pid,
			ProcessStartNS: 1000000000,
			CSS:            css,
			Direction:      uint32(abi.IotracingProfileRead),
		},
		UserStack: -1,
	}
	value := abi.IotracingProfileValue{
		Bytes:         4096,
		Count:         1,
		DurationSumNS: 1000,
	}
	for _, cgroupID := range []uint64{42, 43} {
		key.Group.CgroupID = cgroupID
		fixture.items = append(fixture.items, ioProfileMapItem(t, &key, value))
	}

	for _, test := range []struct {
		name          string
		empty         bool
		failCommit    bool
		hasInvalidKey bool
	}{
		{name: "published"},
		{name: "commit failure", failCommit: true},
		{name: "diagnostics without samples", empty: true},
		{name: "decode failure after a full batch", hasInvalidKey: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "profile.sock")
			server, err := toolstream.NewServer(sock)
			require.NoError(t, err)
			received := make(chan *types.AggregationWindow, 1)
			var commits atomic.Int32
			toolstream.Register(server, profiling.StoreServiceName, func(
				_ context.Context,
				r *toolstream.Request[types.AggregationWindow],
			) error {
				if r.TaskID != "task" || r.ToolName != iotracingToolName {
					return errors.New("unexpected IO task")
				}
				if r.Data != nil {
					received <- r.Data
				}
				if r.Commit {
					commits.Add(1)
					if test.failCommit {
						return errors.New("test commit failure with private details")
					}
				}
				return nil
			})
			require.NoError(t, server.Start())
			t.Cleanup(func() { assert.NoError(t, server.Close()) })

			var row bytes.Buffer
			require.NoError(t, binary.Write(&row, binary.LittleEndian, bpfFilesystemIO{TGID: pid, FsReadBytes: 4096}))
			obj := &combinedStopTestBPF{
				reportTestBPF: &reportTestBPF{
					t:    t,
					rows: []bpf.MapItem{{Value: row.Bytes()}},
				},
				profile: *fixture,
			}
			if test.empty {
				obj.profile.items = nil
			}
			if test.hasInvalidKey {
				// Append flushes a full batch when the next valid sample arrives.
				for i := range pipeline.MaxBatchSamples + 1 {
					key.Group.CgroupID = uint64(100 + i)
					obj.profile.items = append(obj.profile.items, ioProfileMapItem(t, &key, value))
				}
				obj.profile.items = append(obj.profile.items, bpf.MapItem{Key: []byte{1}})
			}
			s := traceSession{
				cfg:     ioConfig{maxProcess: 1, maxFilesPerProcess: 1},
				object:  obj,
				started: time.Now().Add(-time.Second),
				reader:  &reportTestReader{hasRead: true, readErr: types.ErrExitByCancelCtx},
			}
			s.options.output = profile.RunConfig{
				ID:                "task",
				OutputFormat:      formatter.FormatRemoteStore,
				OutputDestination: sock,
			}
			runErr := runTraceFixture(t, &s)
			require.NoError(t, s.finishRemote(runErr))
			diagnostics := s.diagnostics
			require.NotNil(t, diagnostics)
			require.Len(t, diagnostics.Processes, 1)
			if test.empty || test.hasInvalidKey {
				require.Empty(t, received)
				require.Zero(t, commits.Load())
				require.Empty(t, diagnostics.ProfileStatus)
				if test.hasInvalidKey {
					require.Contains(t, diagnostics.IOProfileError, "decode file IO key")
					require.NotContains(t, diagnostics.IOProfileError, "publish IO profile")
				} else {
					require.Empty(t, diagnostics.IOProfileError)
				}
				return
			}
			require.EqualValues(t, 1, commits.Load())
			if test.failCommit {
				assert.Empty(t, diagnostics.ProfileStatus)
				assert.Contains(t, diagnostics.IOProfileError, "publish IO profile:")
				assert.NotContains(t, diagnostics.IOProfileError, "private details")
			} else {
				assert.Equal(t, "ready", diagnostics.ProfileStatus)
				assert.Empty(t, diagnostics.IOProfileError)
			}
			require.Len(t, received, 1)
			w := <-received
			assert.Equal(t, profiling.ProfileTypeIOBytes, w.ProfileType)
			assert.Equal(t, types.IOProfileSampleTypes(), w.SampleTypes)
			assert.Positive(t, w.Aggregated.TimeNanos)
			require.Len(t, w.Aggregated.Samples, 2)
			for _, labels := range w.Aggregated.LabelSets {
				for i := range labels {
					assert.NotEqual(t, observation.FieldContainerHostname, labels[i].Name)
					assert.NotEqual(t, "process_start_ns", labels[i].Name)
				}
			}
			for i := range w.Aggregated.Samples {
				sample := &w.Aggregated.Samples[i]
				group := w.Aggregated.Cgroups[sample.LabelSet]
				assert.Equal(t, css, group.CSSAddr)
				assert.Equal(t, uint64(42+i), group.CgroupID)
				assert.Equal(t, "cpu", group.Subsystem)
				assert.Equal(t, []int64{1, 1000, 4096}, sample.Value)
			}
		})
	}
}
