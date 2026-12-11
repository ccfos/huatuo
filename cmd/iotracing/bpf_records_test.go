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
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"capnproto.org/go/capnp/v3"
	"github.com/cilium/ebpf"
	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/toolstream/transport"
	"github.com/ccfos/huatuo/pkg/observation"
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
	if err := writeToolstreamSnapshot(ctx, client, &types.IOTracingSnapshot{}, traceErr); !errors.Is(err, traceErr) || errors.Is(err, toolstream.ErrOutputCanceled) {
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
		done <- writeToolstreamSnapshot(t.Context(), client, &types.IOTracingSnapshot{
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
}

func (b *reportTestBPF) Detach() error {
	b.detached = true
	return nil
}

func (b *reportTestBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	b.t.Helper()
	if !b.detached || name != bpfSourceMapName {
		b.t.Fatalf("map dump before detach or unexpected map: %s", name)
	}
	return b.rows, nil
}

type failingReportOutput struct{ err error }

func (w failingReportOutput) Write([]byte) (int, error) { return 0, w.err }

func TestCollectReportWritesPartialOutput(t *testing.T) {
	readerErr := errors.New("reader failed")
	outputErr := errors.New("output failed")
	for _, test := range []struct {
		name          string
		beforeRead    bool
		hasSampleLoss bool
		readErr       error
		wantStalls    int
		wantReason    string
	}{
		{name: "error before first event", beforeRead: true, readErr: readerErr, wantReason: types.IOTracingFailureReader},
		{name: "error after event", readErr: readerErr, wantStalls: 1, wantReason: types.IOTracingFailureReader},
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
			report, traceErr := collectReport(
				object,
				&reportTestReader{
					hasRead: test.beforeRead, hasSampleLoss: test.hasSampleLoss, readErr: test.readErr,
				},
				ioConfig{durationSecond: 10, maxProcess: 1, maxFilesPerProcess: 1, maxStack: 2},
				started,
				func(uint32) string { return "report-hostname" },
			)
			elapsed := time.Since(started)
			var output bytes.Buffer
			err := writeReport(localSnapshotWriter(&output, outputJSON), report, traceErr)
			if test.wantReason != "" {
				if !errors.Is(err, readerErr) {
					t.Fatalf("output error = %v, want reader failure", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(output.Bytes(), &fields); err != nil {
				t.Fatalf("decode actual output fields: %v", err)
			}
			if _, hasReason := fields["failure_reason"]; hasReason != (test.wantReason != "") {
				t.Fatalf("optional failure marker: %s", output.Bytes())
			}
			var got types.IOTracingSnapshot
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatalf("decode actual output: %v", err)
			}
			if got.FailureReason != test.wantReason || len(got.StallStacks) != test.wantStalls {
				t.Fatalf("partial report = %+v", got)
			}
			if len(got.Processes) != 1 || got.Processes[0].ContainerHostname != "report-hostname" {
				t.Fatalf("processes did not use the report hostname: %+v", got.Processes)
			}
			for _, stall := range got.StallStacks {
				if stall.ContainerHostname != "report-hostname" {
					t.Fatalf("stall did not use the report hostname: %+v", stall)
				}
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
			err = writeReport(localSnapshotWriter(failingReportOutput{outputErr}, outputJSON), report, traceErr)
			if !errors.Is(err, outputErr) || (traceErr != nil && !errors.Is(err, readerErr)) {
				t.Fatalf("combined output/reader error = %v", err)
			}
		})
	}
}

// Signal cancellation reaches the same perf-reader boundary as production.
// The legacy dump waits until the capture timer fires after collection stops.
type combinedStopTestReader struct {
	bpf.PerfEventReader
	ctx         context.Context
	stop        func()
	returnAfter <-chan struct{}
	readErr     error
}

func (r *combinedStopTestReader) ReadInto(any) error {
	if r.readErr != nil {
		return r.readErr
	}
	if r.stop != nil {
		r.stop()
	}
	select {
	case <-r.ctx.Done():
		if r.returnAfter != nil {
			select {
			case <-r.returnAfter:
			case <-time.After(3 * time.Second):
				return errors.New("capture deadline did not release the perf reader")
			}
		}
		return types.ErrExitByCancelCtx
	case <-time.After(3 * time.Second):
		return errors.New("capture context did not stop the perf reader")
	}
}

type combinedStopTestBPF struct {
	*reportTestBPF
	profile      ioProfileSnapshotBPF
	timerDone    <-chan struct{}
	profileReads int
	pendingCount int
}

func (b *combinedStopTestBPF) MapIDByName(name string) uint32 {
	return b.profile.MapIDByName(name)
}

func (b *combinedStopTestBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	if name == bpfSourceMapName {
		select {
		case <-b.timerDone:
		case <-time.After(3 * time.Second):
			b.t.Fatal("capture timer did not fire while the legacy dump was blocked")
		}
		return b.reportTestBPF.DumpMapByName(name)
	}
	return b.profile.DumpMapByName(name)
}

func (b *combinedStopTestBPF) VisitMap(ctx context.Context, name string, visit func(bpf.MapItem) error) error {
	if name == "io_inflight" {
		if !b.detached {
			b.t.Fatal("pending IO checked before probe detachment")
		}
		for range b.pendingCount {
			if err := visit(bpf.MapItem{}); err != nil {
				return err
			}
		}
		return nil
	}
	b.profileReads++
	return b.profile.VisitMap(ctx, name, visit)
}

func TestCombinedProfileUsesKernelDeadline(t *testing.T) {
	readerErr := errors.New("diagnostic reader failed before the capture deadline")
	for _, test := range []struct {
		name                 string
		signalBeforeDeadline bool
		signalAfterDeadline  bool
		stackMapDrops        []uint64
		missedReturns        uint64
		pendingCount         int
		delayReader          bool
		readErr              error
	}{
		{
			name:                 "signal before deadline with a delayed legacy dump",
			signalBeforeDeadline: true,
		},
		{
			name:                 "signal before deadline with a reader delayed until cutoff",
			signalBeforeDeadline: true,
			delayReader:          true,
		},
		{
			name:                "signal after kernel deadline before the timer runs",
			signalAfterDeadline: true,
		},
		{
			name: "natural deadline",
		},
		{
			name:                "stack map rejections and unmatched IO preserve diagnostics and totals",
			signalAfterDeadline: true,
			stackMapDrops:       []uint64{2, 3},
			pendingCount:        2,
		},
		{
			name:                "missed returns report collection loss with other warnings",
			signalAfterDeadline: true,
			stackMapDrops:       []uint64{2, 3},
			missedReturns:       1,
			pendingCount:        2,
		},
		{
			name:    "reader failure before timer expires during legacy dump",
			readErr: readerErr,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			signals := make(chan os.Signal, 1)
			timeout := make(chan struct{})
			captureCtx, cancel := traceContext(t.Context(), signals, timeout)
			defer cancel(nil)
			reader := &combinedStopTestReader{
				ctx:     captureCtx,
				readErr: test.readErr,
			}
			if test.signalBeforeDeadline || test.signalAfterDeadline {
				reader.stop = func() { signals <- syscall.SIGINT }
			}
			if test.delayReader {
				reader.returnAfter = timeout
			}

			var row bytes.Buffer
			if err := binary.Write(&row, binary.LittleEndian, bpfFilesystemIO{
				TGID:           math.MaxUint32,
				FsReadBytes:    4096,
				BlockReadBytes: 4096,
			}); err != nil {
				t.Fatal(err)
			}
			value, err := binary.Append(nil, binary.NativeEndian, abi.IotracingProfileValue{
				Bytes:         4096,
				Count:         1,
				DurationSumNS: 1000,
			})
			if err != nil {
				t.Fatal(err)
			}
			object := &combinedStopTestBPF{
				reportTestBPF: &reportTestBPF{
					t:    t,
					rows: []bpf.MapItem{{Value: row.Bytes()}},
				},
				profile: ioProfileSnapshotBPF{
					stackMapDrops: test.stackMapDrops,
					missedReturns: test.missedReturns,
					items: []bpf.MapItem{{
						Key: ioProfileTestKey(t, abi.IotracingProfileKey{
							Group: abi.IotracingProfileGroupKey{
								TGID:      math.MaxUint32,
								Direction: uint32(abi.IotracingProfileRead),
							},
							UserStack: -1,
							Result:    uint32(abi.IotracingProfileSuccess),
						}),
						Value: value,
					}},
				},
				timerDone:    timeout,
				pendingCount: test.pendingCount,
			}
			const duration = time.Second
			started := time.Now()
			nowNS, err := timeutil.MonotonicNowNS()
			if err != nil {
				t.Fatal(err)
			}
			deadlineNS := nowNS + uint64(duration)
			if test.signalAfterDeadline {
				deadlineNS = nowNS
				object.timerDone = captureCtx.Done()
			} else {
				timer := time.AfterFunc(duration, func() { close(timeout) })
				defer timer.Stop()
			}
			report, err := collectTraceSnapshot(
				captureCtx,
				object,
				reader,
				ioConfig{
					durationSecond:     1,
					maxProcess:         1,
					maxFilesPerProcess: 1,
				},
				&ioProfileOptions{
					config: ioprofile.Config{
						Duration: duration,
						Mode:     ioprofile.ModeCount,
						Every:    100,
					},
				},
				started,
				started,
				deadlineNS,
				nil,
			)
			wantFailure := ""
			if test.readErr != nil {
				wantFailure = types.IOTracingFailureReader
				if !errors.Is(err, test.readErr) {
					t.Fatalf("diagnostic error = %v, want %v", err, test.readErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if report == nil || report.FailureReason != wantFailure || len(report.Processes) != 1 ||
				report.Processes[0].TotalFsReadBps == 0 || !object.detached {
				t.Fatalf("legacy partial report changed: %+v", report)
			}
			if test.signalBeforeDeadline || test.readErr != nil {
				if report.IOProfile != nil || report.IOProfileError == "" || object.profileReads != 0 {
					t.Fatalf("early stop published a profile after legacy processing: %+v", report)
				}
				return
			}
			if report.IOProfile == nil || object.profileReads != 1 {
				t.Fatalf("complete profile lost after deadline: %+v", report)
			}
			if len(test.stackMapDrops) == 0 {
				if report.IOProfileError != "" {
					t.Fatalf("unexpected IO profile error: %q", report.IOProfileError)
				}
				return
			}
			if !strings.Contains(report.IOProfileError, "stack map rejected 5 samples") ||
				!strings.Contains(report.IOProfileError, "unknown user stacks") {
				t.Fatalf("missing stack map error: %q", report.IOProfileError)
			}
			const missedReturnWarning = "IO profile missed file IO returns before the next operation on the same thread (count=1)"
			if strings.Contains(report.IOProfileError, missedReturnWarning) != (test.missedReturns != 0) ||
				report.IOProfile.DroppedSamples[types.DropReasonCollection] != test.missedReturns {
				t.Fatalf("missing collection loss for a missed return: %q, drops %v",
					report.IOProfileError, report.IOProfile.DroppedSamples)
			}
			if !strings.Contains(report.IOProfileError, "2 threads with file IO lacking an observed return within the capture window") ||
				!strings.Contains(report.IOProfileError, "IO may extend past the cutoff or return probes may have been missed") {
				t.Fatalf("missing unmatched IO error: %q", report.IOProfileError)
			}

			data, err := ioprofile.Decode(
				t.Context(),
				report.IOProfile.Profile,
				report.IOProfile.DroppedSamples,
				ioprofile.DecodeOptions{},
			)
			if err != nil {
				t.Fatal(err)
			}
			want := ioprofile.Stats{Bytes: 4096, Count: 1, DurationNS: 1000}
			if data.NumericComplete != (test.missedReturns == 0) || data.Groups[0].Root.Stats != want {
				t.Fatalf("collection loss must be reported and retained measurements preserved: %+v", data)
			}
		})
	}
}

// Map snapshots exercise the same binary decoding boundary as a detached BPF
// object, without initializing kernel or container-discovery resources.
type ioProfileSnapshotBPF struct {
	bpf.BPF
	items         []bpf.MapItem
	stacks        map[uint32][]byte
	overflow      []bpf.MapItem
	dropped       uint64
	stackMapDrops []uint64
	missedReturns uint64
}

func (b *ioProfileSnapshotBPF) MapIDByName(name string) uint32 {
	if name == "io_stack_backup" {
		return 2
	}

	return 1
}

func (b *ioProfileSnapshotBPF) ReadMap(mapID uint32, key []byte) ([]byte, error) {
	if binary.LittleEndian.Uint32(key) != 0 {
		return nil, fmt.Errorf("unexpected fixture stack ID")
	}

	return b.stacks[mapID], nil
}

func (b *ioProfileSnapshotBPF) VisitMap(ctx context.Context, name string, visit func(bpf.MapItem) error) error {
	if name != "io_counts" {
		return fmt.Errorf("unexpected fixture map %q", name)
	}
	for _, row := range b.items {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		if err := visit(row); err != nil {
			return err
		}
	}

	return nil
}

func (b *ioProfileSnapshotBPF) DumpMapByName(name string) ([]bpf.MapItem, error) {
	switch name {
	case "io_overflow":
		return b.overflow, nil
	case "io_dropped":
		values := b.stackMapDrops
		if len(values) == 0 {
			values = []uint64{0}
		}
		var dropValues [abi.IotracingProfileDropMax][]byte
		dropValues[abi.IotracingProfileDropCollection] = binary.NativeEndian.AppendUint64(nil, b.dropped)
		dropValues[abi.IotracingProfileDropMissedReturn] = binary.NativeEndian.AppendUint64(nil, b.missedReturns)
		for _, count := range values {
			dropValues[abi.IotracingProfileDropStackMap] = binary.NativeEndian.AppendUint64(
				dropValues[abi.IotracingProfileDropStackMap], count,
			)
		}
		items := make([]bpf.MapItem, len(dropValues))
		for i, value := range dropValues {
			items[i] = bpf.MapItem{
				Key:   binary.NativeEndian.AppendUint32(nil, uint32(i)),
				Value: value,
			}
		}

		return items, nil
	default:
		return nil, fmt.Errorf("unexpected fixture map %q", name)
	}
}

func ioProfileTestKey(t *testing.T, key abi.IotracingProfileKey) []byte {
	t.Helper()
	value, err := binary.Append(nil, binary.NativeEndian, key)
	if err != nil {
		t.Fatal(err)
	}

	return value
}

type ioProfileHintReader struct {
	bpf.PerfEventReader
	hint *abi.IotracingProfileStackEvent
}

func (r *ioProfileHintReader) ReadInto(data any) error {
	if r.hint == nil {
		return types.ErrExitByCancelCtx
	}
	*data.(*abi.IotracingProfileStackEvent) = *r.hint
	r.hint = nil

	return nil
}

func (*ioProfileHintReader) Close() error { return nil }

type ioProfileHintBPF struct {
	*ioProfileSnapshotBPF
	reader bpf.PerfEventReader
}

func (b *ioProfileHintBPF) EventPipeByName(context.Context, string, uint32) (bpf.PerfEventReader, error) {
	return b.reader, nil
}

type ioCounterMap struct {
	bpf.BPF
	id uint32
}

func (m ioCounterMap) MapIDByName(string) uint32 { return m.id }

func TestIOProfileCounterWalkStopsOnCancellation(t *testing.T) {
	counters, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.PerCPUHash,
		KeySize:    4,
		ValueSize:  8,
		MaxEntries: 2,
	})
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("BPF map access unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer counters.Close()

	cpus, err := ebpf.PossibleCPU()
	if err != nil {
		t.Fatal(err)
	}
	values := make([]uint64, cpus)
	for _, key := range []uint32{1, 2} {
		if err := counters.Put(key, values); err != nil {
			t.Fatal(err)
		}
	}

	info, err := counters.Info()
	require.NoError(t, err)
	id, ok := info.ID()
	require.True(t, ok)

	maps := ioprofile.BPFMaps{BPF: ioCounterMap{id: uint32(id)}}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("IO profile budget expired while reading counters")
	visited := 0
	err = maps.VisitMap(ctx, "io_counts", func(bpf.MapItem) error {
		visited++
		cancel(cause)
		return nil
	})
	if !errors.Is(err, cause) || visited != 1 {
		t.Fatalf("visited %d counter rows, got %v, want one row and %v", visited, err, cause)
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
		fixture.stacks[uint32(i+1)] = rawStack
		key := abi.IotracingProfileKey{
			Group: abi.IotracingProfileGroupKey{
				TGID:      math.MaxInt32,
				Direction: uint32(abi.IotracingProfileWrite),
			},
			UserStack: int32(i) * int32(abi.IotracingProfileStackIDFallback),
			Result:    uint32(abi.IotracingProfileSuccess),
		}
		copy(key.Comm[:], "same-comm")
		raw, err := binary.Append(nil, binary.NativeEndian, abi.IotracingProfileValue{
			Bytes:         uint64(i+1) * 19,
			Count:         1,
			DurationSumNS: 1000,
		})
		if err != nil {
			t.Fatal(err)
		}
		fixture.items = append(fixture.items, bpf.MapItem{
			Key:   ioProfileTestKey(t, key),
			Value: raw,
		})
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

	worker, err := ioprofile.StartStackSymbols(t.Context(), &ioProfileHintBPF{
		ioProfileSnapshotBPF: fixture,
		reader: &ioProfileHintReader{
			hint: &abi.IotracingProfileStackEvent{TGID: math.MaxInt32},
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

	type profileOutput struct {
		window *types.ProfilingWindow
		err    error
	}
	completed := make(chan profileOutput, 1)
	go func() {
		window, _, err := ioprofile.ReadProfile(
			t.Context(),
			fixture,
			ioprofile.Config{
				Duration: time.Second,
				Mode:     ioprofile.ModeCount,
				Every:    100,
			},
			time.Unix(0, 1),
			worker,
			nil,
		)
		completed <- profileOutput{window: window, err: err}
	}()
	var window *types.ProfilingWindow
	select {
	case output := <-completed:
		if output.err != nil {
			t.Fatal(output.err)
		}
		window = output.window
	case <-time.After(time.Second):
		t.Fatal("symbol lookup blocked profile finalization")
	}
	result, err := ioprofile.Decode(
		t.Context(),
		window.Profile,
		window.DroppedSamples,
		ioprofile.DecodeOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range result.Groups {
		if group.Scope != ioprofile.ScopeHost {
			continue
		}
		root := group.Root
		if root.Stats.Bytes != 57 || root.Stats.Count != 2 || len(root.Children) != 1 {
			t.Fatalf("stack recovery changed the process totals: %+v", root)
		}
		process := root.Children[0]
		if !strings.Contains(process.Frame.Name, `comm="same-comm"`) ||
			!strings.Contains(process.Frame.Name, `pid="2147483647"`) {
			t.Fatalf("unresolved stack lost process labels: %s", process.Frame.Name)
		}
		branches := map[string]int64{}
		for _, child := range process.Children {
			if len(child.Children) != 1 || child.Children[0].Frame.Name != "0x1234" {
				t.Fatalf("unresolved stack lost its leaf: %+v", child)
			}
			branches[child.Frame.Name] = child.Children[0].Stats.Bytes
		}
		if len(branches) != 2 || branches["0x1111"] != 19 || branches["0x2222"] != 38 {
			t.Fatalf("main and backup raw stacks were merged or misread: %v", branches)
		}

		return
	}
	t.Fatal("result has no host group")
}

func TestIOProfilePerCPUCounterReduction(t *testing.T) {
	var raw []byte
	for _, value := range []abi.IotracingProfileValue{
		{
			Bytes:         4096,
			Count:         1,
			DurationSumNS: 200,
		},
		{},
		{
			Bytes:         17,
			Count:         1,
			DurationSumNS: 300,
		},
	} {
		var err error
		raw, err = binary.Append(raw, binary.NativeEndian, value)
		if err != nil {
			t.Fatal(err)
		}
	}

	key := ioProfileTestKey(t, abi.IotracingProfileKey{
		Group: abi.IotracingProfileGroupKey{
			TGID:      10,
			Direction: uint32(abi.IotracingProfileRead),
		},
		UserStack: -1,
		Result:    uint32(abi.IotracingProfileSuccess),
	})
	cfg := ioprofile.Config{
		Duration: time.Second,
		Mode:     ioprofile.ModeCount,
		Every:    100,
	}

	for _, test := range []struct {
		name      string
		raw       []byte
		wantError bool
	}{
		{
			name: "complete",
			raw:  raw,
		},
		{
			name:      "truncated",
			raw:       raw[:len(raw)-1],
			wantError: true,
		},
		{
			name:      "overflow",
			wantError: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := test.raw
			if test.name == "overflow" {
				var err error
				data, err = binary.Append(nil, binary.NativeEndian, abi.IotracingProfileValue{Count: math.MaxUint64})
				if err != nil {
					t.Fatal(err)
				}
			}

			window, _, err := ioprofile.ReadProfile(
				t.Context(),
				&ioProfileSnapshotBPF{
					dropped: 1,
					items: []bpf.MapItem{{
						Key:   key,
						Value: data,
					}},
				},
				cfg,
				time.Unix(0, 1),
				nil,
				nil,
			)
			if test.wantError {
				if err == nil {
					t.Fatal("invalid per-CPU counters accepted")
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			result, err := ioprofile.Decode(
				t.Context(),
				window.Profile,
				window.DroppedSamples,
				ioprofile.DecodeOptions{},
			)
			if err != nil {
				t.Fatal(err)
			}

			want := ioprofile.Stats{
				Bytes:      4113,
				Count:      2,
				DurationNS: 500,
			}
			if len(result.Groups) != 1 || result.Groups[0].Root.Stats != want || result.NumericComplete ||
				result.DroppedSamples[types.DropReasonCollection] != 1 {
				t.Fatalf("result=%+v; want totals %+v and one lost measurement", result, want)
			}
		})
	}
}

func TestIOProfileOverflowPreservesMeasuredValues(t *testing.T) {
	const (
		css = 17
		id  = 42
	)
	key := abi.IotracingProfileKey{
		Group: abi.IotracingProfileGroupKey{
			TGID:     10,
			CSS:      css,
			CgroupID: id,
		},
		UserStack: -1,
	}
	zeroKey := key
	zeroKey.Result = uint32(abi.IotracingProfileZeroBytes)
	var raw []byte
	for _, value := range []abi.IotracingProfileValue{
		{Bytes: 17, Count: 1, DurationSumNS: 200},
		{Bytes: 4096, Count: 1, DurationSumNS: 300},
		{Count: 1, DurationSumNS: 500},
		{Count: 1, DurationSumNS: 80000},
	} {
		var err error
		raw, err = binary.Append(raw, binary.NativeEndian, value)
		if err != nil {
			t.Fatal(err)
		}
	}
	size := binary.Size(abi.IotracingProfileValue{})
	fixture := &ioProfileSnapshotBPF{
		items: []bpf.MapItem{
			{
				Key:   ioProfileTestKey(t, key),
				Value: raw[:size],
			},
			{
				Key:   ioProfileTestKey(t, zeroKey),
				Value: raw[size*3:],
			},
		},
		overflow: []bpf.MapItem{
			{
				Key:   binary.NativeEndian.AppendUint32(nil, uint32(abi.IotracingProfileSuccess)),
				Value: raw[:size*2],
			},
			{
				Key:   binary.NativeEndian.AppendUint32(nil, uint32(abi.IotracingProfileError)),
				Value: raw[size*2 : size*3],
			},
			{
				Key:   binary.NativeEndian.AppendUint32(nil, uint32(abi.IotracingProfileZeroBytes)),
				Value: raw[size*3:],
			},
		},
	}
	capture, warnings, err := ioprofile.ReadProfile(
		t.Context(),
		fixture,
		ioprofile.Config{
			Duration: time.Second,
			Mode:     ioprofile.ModeCount,
			Every:    100,
		},
		time.Unix(0, 1),
		nil,
		nil,
	)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "4 operations counted in host totals without process, container, or stack attribution")
	assert.Empty(t, capture.DroppedSamples)

	containers := map[pod.CgroupCSSRef]*pod.Container{
		{CSSAddr: css, CgroupID: id}: {
			ID:     "a",
			Labels: map[string]any{observation.FieldContainerNamespace: "service"},
		},
	}
	result, err := ioprofile.Decode(
		t.Context(),
		capture.Profile,
		capture.DroppedSamples,
		ioprofile.DecodeOptions{
			ContainerFor: func(ref pod.CgroupCSSRef) *pod.Container { return containers[ref] },
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	total := ioprofile.Stats{Bytes: 4130, Count: 5, DurationNS: 160700}
	if len(result.Groups) != 3 || !result.NumericComplete {
		t.Fatalf("unexpected IO profile structure: %+v", result)
	}
	host, container, other := &result.Groups[0], &result.Groups[1], &result.Groups[2]
	if host.Scope != ioprofile.ScopeHost || host.Root.Stats != total || host.FailedOperations != 1 {
		t.Fatalf("overflow altered host totals: %+v", host)
	}
	containerTotal := ioprofile.Stats{Bytes: 17, Count: 2, DurationNS: 80200}
	if container.Scope != ioprofile.ScopeContainer || container.Root.Stats != containerTotal || container.FailedOperations != 0 {
		t.Fatalf("container received unattributed overflow: %+v", container)
	}
	var svg bytes.Buffer
	require.NoError(t, ioprofile.RenderSVG(t.Context(), &svg, result, ioprofile.DirectionRead, warnings[0]))
	assert.Contains(t, svg.String(), warnings[0])
	assert.NotContains(t, svg.String(), "numeric data loss detected")

	overflowTotal := ioprofile.Stats{Bytes: 4113, Count: 3, DurationNS: 80500}
	if other.Scope != ioprofile.ScopeOther || other.Root.Stats != overflowTotal || other.FailedOperations != 1 {
		t.Fatalf("unattributed overflow was lost: %+v", other)
	}

	for _, check := range []struct {
		group *ioprofile.Group
		want  ioprofile.Stats
	}{
		{group: container, want: ioprofile.Stats{Bytes: 17, Count: 1, DurationNS: 200}},
		{group: other, want: ioprofile.Stats{Bytes: 4113, Count: 2, DurationNS: 500}},
	} {
		labels := check.group.Root.Children
		if len(labels) != 1 || len(labels[0].Children) != 1 {
			t.Fatalf("scope %s: missing unknown-stack branch", check.group.Scope)
		}
		unknown := labels[0].Children[0]
		if unknown.Frame.Name != "[unknown user stack]" || unknown.Stats != check.want {
			t.Fatalf("scope %s: unknown stack has %+v, want %+v", check.group.Scope, unknown.Stats, check.want)
		}
	}
}

func TestIOProfileUsesEndOfWindowContainerMetadata(t *testing.T) {
	container := &pod.Container{
		ID:       "container-a",
		Hostname: "worker",
		Type:     pod.ContainerTypeNormal,
		Labels:   map[string]any{observation.FieldContainerNamespace: "service"},
	}
	if err := json.Unmarshal([]byte(`"burstable"`), &container.Qos); err != nil {
		t.Fatal(err)
	}
	fixture := &ioProfileSnapshotBPF{}
	key := abi.IotracingProfileKey{
		Group: abi.IotracingProfileGroupKey{
			TGID:      10,
			CSS:       17,
			Direction: uint32(abi.IotracingProfileRead),
		},
		UserStack: -1,
		Result:    uint32(abi.IotracingProfileSuccess),
	}
	value := abi.IotracingProfileValue{
		Bytes:         4096,
		Count:         1,
		DurationSumNS: 1000,
	}
	for _, cgroupID := range []uint64{42, 43} {
		key.Group.CgroupID = cgroupID
		raw, err := binary.Append(nil, binary.NativeEndian, value)
		if err != nil {
			t.Fatal(err)
		}
		fixture.items = append(fixture.items, bpf.MapItem{
			Key:   ioProfileTestKey(t, key),
			Value: raw,
		})
	}

	window, _, err := ioprofile.ReadProfile(
		t.Context(),
		fixture,
		ioprofile.Config{
			Duration: time.Second,
			Mode:     ioprofile.ModeCount,
			Every:    100,
		},
		time.Unix(0, 1),
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	profile := window.Profile

	// The standalone graph includes every sample, without building overlays.
	before, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		ioprofile.DecodeOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Groups) != 1 || before.Groups[0].Scope != ioprofile.ScopeHost ||
		before.Groups[0].Root.Stats.Bytes != 8192 {
		t.Fatalf("host-only capture changed measured IO: %+v", before.Groups)
	}
	rawProfile := profile.CloneVT()
	containers := map[pod.CgroupCSSRef]*pod.Container{
		{CSSAddr: 17, CgroupID: 42}: container,
	}
	options := ioprofile.DecodeOptions{
		ContainerFor: func(ref pod.CgroupCSSRef) *pod.Container { return containers[ref] },
		Hostnames:    map[string]string{"10": "report-hostname"},
	}
	published, err := ioprofile.ResolveContainers(t.Context(), profile, options)
	if err != nil {
		t.Fatal(err)
	}
	var hostBytes, containerBytes int64
	for _, sample := range published.Sample {
		hostBytes += sample.Value[0]
		for _, label := range sample.Label {
			if published.StringTable[label.Key] == types.ProfileLabelSampleContainerID {
				assert.Equal(t, container.ID, published.StringTable[label.Str])
				containerBytes += sample.Value[0]
			}
		}
	}
	assert.EqualValues(t, 8192, hostBytes)
	assert.EqualValues(t, 4096, containerBytes)
	assert.NotContains(t, published.StringTable, "cgroup_css")
	assert.NotContains(t, published.StringTable, "cgroup_id")

	result, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		options,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Groups) != 3 || result.Groups[0].Scope != ioprofile.ScopeHost ||
		result.Groups[0].Root.Stats.Bytes != 8192 || result.Groups[1].ContainerID != container.ID ||
		result.Groups[1].Root.Stats.Bytes != 4096 || result.Groups[2].Scope != ioprofile.ScopeOther ||
		result.Groups[2].Root.Stats.Bytes != 4096 {
		t.Fatalf("host/container attribution changed: %+v", result.Groups)
	}
	checkHostnames := func(group *ioprofile.Group, want ...string) {
		t.Helper()

		var got []string
		for _, child := range group.Root.Children {
			for _, label := range child.Labels {
				if label.Name == observation.FieldContainerHostname {
					got = append(got, label.StringValue)
				}
			}
		}
		assert.ElementsMatch(t, want, got, "%s process frame hostnames", group.Scope)
	}
	checkHostnames(&result.Groups[0], "worker", "report-hostname")
	checkHostnames(&result.Groups[1], "worker")
	checkHostnames(&result.Groups[2], "report-hostname")

	labels := result.Groups[1].Root.Labels
	for _, label := range []types.ProfileLabel{
		types.ProfileStringLabel("container_hostname", "worker"),
		types.ProfileStringLabel("container_namespace", "service"),
		types.ProfileStringLabel("container_type", "normal"),
		types.ProfileStringLabel("container_qos", "burstable"),
	} {
		if !slices.Contains(labels, label) {
			t.Fatalf("container profile label %s was lost: %+v", label.Name, labels)
		}
	}

	if !profile.EqualVT(rawProfile) || profile.StringTable[profile.DefaultSampleType] != "bytes" {
		t.Fatal("decoding modified the raw profile or changed its default sample type")
	}
	for _, group := range result.Groups {
		for _, child := range group.Root.Children {
			if strings.Contains(child.Frame.Name, "cgroup_css") || strings.Contains(child.Frame.Name, "cgroup_id") {
				t.Fatalf("raw cgroup identity leaked into the %s graph", group.Scope)
			}
		}
	}

	container.Hostname = ""
	container.Labels[observation.FieldContainerNamespace] = ""
	emptyMetadata, err := ioprofile.Decode(t.Context(), profile, nil, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyMetadata.Groups) != 3 || emptyMetadata.Groups[1].ContainerID != container.ID {
		t.Fatalf("empty hostname changed container attribution: %+v", emptyMetadata.Groups)
	}
	checkHostnames(&emptyMetadata.Groups[1], "report-hostname")

	options.Hostnames = nil
	if _, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		options,
	); err != nil {
		t.Fatalf("empty metadata must remain a string label: %v", err)
	}

	// A container absent from the final view remains fully counted in other.
	clear(containers)
	missing, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		options,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing.Groups) != 2 || missing.Groups[0].Root.Stats != before.Groups[0].Root.Stats ||
		missing.Groups[1].Scope != ioprofile.ScopeOther || missing.Groups[1].Root.Stats != before.Groups[0].Root.Stats {
		t.Fatalf("missing container changed measured IO: %+v", missing.Groups)
	}
}

type setupTestReader struct {
	reportTestReader
	context context.Context
	closed  bool
}

func (r *setupTestReader) ReadInto(data any) error {
	if !r.hasRead {
		return r.reportTestReader.ReadInto(data)
	}
	<-r.context.Done()
	return types.ErrExitByCancelCtx
}

func (r *setupTestReader) Close() error {
	r.closed = true
	return nil
}

type setupTestBPF struct {
	*reportTestBPF
	reader     setupTestReader
	attachErr  error
	armErr     error
	closed     bool
	attachedAt time.Time
}

func (b *setupTestBPF) Info() (*bpf.Info, error) {
	return &bpf.Info{ProgramsInfo: []bpf.ProgramInfo{{Name: "diagnostics", SectionName: "kprobe/io_schedule"}}}, nil
}

func (b *setupTestBPF) AttachWithOptions([]bpf.AttachOption) error {
	b.attachedAt = time.Now()
	return b.attachErr
}

func (b *setupTestBPF) EventPipeByName(ctx context.Context, name string, _ uint32) (bpf.PerfEventReader, error) {
	if name != bpfPerfMapName {
		return nil, errors.New("no stack notifications in fixture")
	}
	b.reader.context = ctx
	return &b.reader, nil
}

func (*setupTestBPF) MapIDByName(string) uint32 { return 1 }

func (b *setupTestBPF) WriteMapItems(_ uint32, items []bpf.MapItem) error {
	if binary.LittleEndian.Uint64(items[0].Value) != 0 {
		return b.armErr
	}
	return nil
}

func (b *setupTestBPF) Close() error {
	b.closed = true
	return nil
}

func TestTraceProfileSetupFailurePreservesDiagnosticWindow(t *testing.T) {
	profileError := errors.New("profile probe unavailable")
	diagnosticError := errors.New("diagnostic probe unavailable")
	for _, tc := range []struct {
		name          string
		attachErr     error
		armErr        error
		diagnosticErr error
	}{
		{name: "profile attach failure", attachErr: profileError},
		{name: "profile arm failure", armErr: profileError},
		{name: "diagnostic attach failure", attachErr: profileError, diagnosticErr: diagnosticError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := &setupTestBPF{
				reportTestBPF: &reportTestBPF{t: t},
				attachErr:     tc.attachErr,
				armErr:        tc.armErr,
			}
			diagnostics := &setupTestBPF{reportTestBPF: &reportTestBPF{t: t}, attachErr: tc.diagnosticErr}
			var attempts []ioTraceMode
			loader := func(_ string, constants map[string]any, mode ioTraceMode) (bpf.BPF, error) {
				attempts = append(attempts, mode)
				if mode != ioTraceDiagnostics {
					return profile, nil
				}
				assert.NotContains(t, constants, "io_profile_duration_ns")
				assert.True(t, profile.closed && profile.reader.closed)
				return diagnostics, nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			snapshot, err := runTrace(ctx, "iotracing.o", ioConfig{durationSecond: 1, maxStack: 1}, nil,
				ioProfileOptions{config: ioprofile.Config{Duration: time.Second, Mode: ioprofile.ModeCount, Every: 100}}, loader)
			if tc.diagnosticErr != nil {
				assert.ErrorIs(t, err, diagnosticError)
				assert.Nil(t, snapshot)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, snapshot)
			assert.Nil(t, snapshot.IOProfile)
			assert.Contains(t, snapshot.IOProfileError, profileError.Error())
			assert.Len(t, snapshot.StallStacks, 1)
			active := profile
			if tc.armErr == nil {
				active = diagnostics
				assert.Equal(t, []ioTraceMode{ioTraceProfile, ioTraceDiagnostics}, attempts)
			} else {
				assert.Equal(t, []ioTraceMode{ioTraceProfile}, attempts)
			}
			assert.True(t, active.closed && active.reader.closed)
			assert.GreaterOrEqual(t, time.Since(active.attachedAt), time.Second)
		})
	}
}

type delayedArmBPF struct {
	bpf.BPF
}

func (delayedArmBPF) MapIDByName(string) uint32 { return 1 }

func (delayedArmBPF) WriteMapItems(uint32, []bpf.MapItem) error {
	time.Sleep(50 * time.Millisecond)
	return nil
}

func TestIOProfileArmRejectsMissedStart(t *testing.T) {
	for _, duration := range []time.Duration{time.Nanosecond, time.Second} {
		t.Run(duration.String(), func(t *testing.T) {
			_, _, err := ioprofile.Arm(delayedArmBPF{}, duration)
			if err == nil || !strings.Contains(err.Error(), "started before arming completed") {
				t.Fatalf("Arm() error = %v, want missed start", err)
			}
		})
	}
}

func TestIOProfileRejectsPreclassifiedWindow(t *testing.T) {
	builder := ioprofile.NewBuilder(1, int64(time.Second))
	if err := builder.Add(nil, []types.ProfileLabel{
		types.ProfileStringLabel("direction", "read"),
		types.ProfileStringLabel("attribution", "container"),
		types.ProfileStringLabel("container_id", "container-a"),
		types.ProfileStringLabel("result", "success"),
	}, ioprofile.Stats{Bytes: 1, Count: 1}); err != nil {
		t.Fatal(err)
	}
	profile, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		ioprofile.DecodeOptions{ContainerFor: func(pod.CgroupCSSRef) *pod.Container { return nil }},
	); err == nil {
		t.Fatal("accepted preclassified IO sample without a raw cgroup identity")
	}
}

func TestIOProfileRejectsInvalidRawCgroupLabel(t *testing.T) {
	builder := ioprofile.NewBuilder(1, int64(time.Second))
	if err := builder.Add(nil, []types.ProfileLabel{
		types.ProfileStringLabel("direction", "read"),
		types.ProfileStringLabel("attribution", "other"),
		types.ProfileStringLabel("cgroup_css", "17"),
		types.ProfileStringLabel("cgroup_id", "42"),
		types.ProfileStringLabel("result", "success"),
	}, ioprofile.Stats{Bytes: 1, Count: 1}); err != nil {
		t.Fatal(err)
	}
	profile, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range profile.Sample[0].Label {
		if profile.StringTable[label.Key] == "cgroup_css" {
			label.Str = int64(len(profile.StringTable))
			break
		}
	}
	if _, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		ioprofile.DecodeOptions{ContainerFor: func(pod.CgroupCSSRef) *pod.Container { return nil }},
	); err == nil {
		t.Fatal("accepted a cgroup label pointing outside the string table")
	}
}

func TestStandaloneIOProfileUsesReportHostname(t *testing.T) {
	const pid = 42
	value, err := binary.Append(nil, binary.NativeEndian, abi.IotracingProfileValue{
		Bytes:         1,
		Count:         1,
		DurationSumNS: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &ioProfileSnapshotBPF{
		items: []bpf.MapItem{{
			Key: ioProfileTestKey(t, abi.IotracingProfileKey{
				Group: abi.IotracingProfileGroupKey{
					TGID:      pid,
					CSS:       17,
					CgroupID:  42,
					Direction: uint32(abi.IotracingProfileRead),
				},
				UserStack: -1,
				Result:    uint32(abi.IotracingProfileSuccess),
			}),
			Value: value,
		}},
	}
	for _, hostname := range []string{"report-hostname", ""} {
		window, _, err := ioprofile.ReadProfile(
			t.Context(),
			fixture,
			ioprofile.Config{Duration: time.Second, Mode: ioprofile.ModeCount, Every: 100},
			time.Unix(0, 1),
			nil,
			func(got uint32) string {
				if got != pid {
					t.Fatalf("hostname requested for PID %d, want %d", got, pid)
				}
				return hostname
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		snapshot := &types.IOTracingSnapshot{IOProfile: window}
		if err := writeReport(localSnapshotWriter(&output, outputJSON), snapshot, nil); err != nil {
			t.Fatal(err)
		}
		var decoded types.IOTracingSnapshot
		if err := json.Unmarshal(output.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.IOProfile == nil || !decoded.IOProfile.Profile.EqualVT(window.Profile) {
			t.Fatal("JSON output changed the captured pprof")
		}
		capture := decoded.IOProfile.Profile
		if slices.Contains(capture.StringTable, "cgroup_css") || slices.Contains(capture.StringTable, "cgroup_id") {
			t.Fatal("local pprof contains private cgroup identities")
		}

		var found bool
		for _, label := range capture.Sample[0].Label {
			if capture.StringTable[label.Key] == observation.FieldContainerHostname {
				found = true
				if got := capture.StringTable[label.Str]; got != hostname {
					t.Fatalf("profile hostname = %q, want %q", got, hostname)
				}
			}
		}
		if found != (hostname != "") {
			t.Fatalf("profile hostname present = %t for %q", found, hostname)
		}
	}
}

func ioProfileLabels(cgroup uint64) []types.ProfileLabel {
	return []types.ProfileLabel{
		types.ProfileStringLabel("direction", "read"),
		types.ProfileStringLabel("result", "success"),
		types.ProfilePIDLabel(10),
		types.ProfileStringLabel("attribution", ioprofile.ScopeOther),
		types.ProfileStringLabel("cgroup_css", fmt.Sprint(cgroup)),
		types.ProfileStringLabel("cgroup_id", fmt.Sprint(cgroup)),
	}
}

func newIOProfileFixture(t *testing.T) *profilev1.Profile {
	t.Helper()
	builder := ioprofile.NewBuilder(1, 10000000000)
	for _, cgroup := range []uint64{17, 0} {
		if err := builder.Add([]types.ProfileFrame{{Name: "main"}, {Name: "read_file"}}, ioProfileLabels(cgroup), ioprofile.Stats{
			Bytes:      4096,
			Count:      1,
			DurationNS: 1000000,
		}); err != nil {
			t.Fatal(err)
		}
	}
	capture, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return capture
}

func TestIOProfileSingleWindowKeepsValuesTogether(t *testing.T) {
	capture := newIOProfileFixture(t)
	// An exited process may have no hostname in the legacy diagnostic.
	container := &pod.Container{
		ID:       "container-a",
		Hostname: "worker",
		Type:     pod.ContainerTypeNormal,
		Labels:   map[string]any{observation.FieldContainerNamespace: "service"},
	}
	if err := json.Unmarshal([]byte(`"burstable"`), &container.Qos); err != nil {
		t.Fatal(err)
	}
	result, err := ioprofile.Decode(
		t.Context(),
		capture,
		nil,
		ioprofile.DecodeOptions{
			ContainerFor: func(pod.CgroupCSSRef) *pod.Container { return container },
			Hostnames:    map[string]string{"10": ""},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.SampleType) != 3 || len(result.Groups) != 3 || result.Groups[0].Scope != ioprofile.ScopeHost || result.Groups[0].Root.Stats != (ioprofile.Stats{
		Bytes:      8192,
		Count:      2,
		DurationNS: 2000000,
	}) {
		t.Fatalf("joint capture lost values: %+v", result)
	}
	for _, index := range []int{0, 1} {
		found := false
		for _, node := range result.Groups[index].Root.Children {
			var hostname, containerType, qos string
			for _, label := range node.Labels {
				switch label.Name {
				case "container_hostname":
					hostname = label.StringValue
				case "container_type":
					containerType = label.StringValue
				case "container_qos":
					qos = label.StringValue
				}
			}
			found = found || (hostname == "worker" && containerType == "normal" && qos == "burstable")
		}
		if !found {
			t.Fatalf("scope %s lost container profile labels", result.Groups[index].Scope)
		}
	}
	var svg bytes.Buffer
	if err := ioprofile.RenderSVG(t.Context(), &svg, result, ioprofile.DirectionRead, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(svg.String(), "container_hostname=&#34;worker&#34;") ||
		!strings.Contains(svg.String(), "container_qos=&#34;burstable&#34;") {
		t.Fatal("host SVG lost stack labels")
	}
	if strings.Contains(svg.String(), " / container") || strings.Contains(svg.String(), " / other") {
		t.Fatal("standalone SVG includes a non-host panel")
	}
	if !result.NumericComplete || strings.Contains(svg.String(), "Numeric completeness") {
		t.Fatal("complete capture should not print a numeric completeness message")
	}
}

func TestStandaloneIOProfileSVGsSeparateDirections(t *testing.T) {
	builder := ioprofile.NewBuilder(1, int64(time.Second))
	for _, direction := range []string{ioprofile.DirectionRead, ioprofile.DirectionWrite} {
		labels := []types.ProfileLabel{
			types.ProfileStringLabel("direction", direction),
			types.ProfileStringLabel("result", "success"),
			types.ProfileStringLabel("attribution", ioprofile.ScopeOther),
		}
		if err := builder.Add([]types.ProfileFrame{{Name: direction + "_func"}}, labels, ioprofile.Stats{
			Bytes:      4096,
			Count:      1,
			DurationNS: 1000000,
		}); err != nil {
			t.Fatal(err)
		}
	}
	profile, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const warning = "check IO profile for unmatched file IO: map read failed"
	snapshot := &types.IOTracingSnapshot{
		IOProfile:      &types.ProfilingWindow{Profile: profile},
		IOProfileError: warning,
	}
	t.Chdir(t.TempDir())
	if err := writeIOProfileSVGs(t.Context(), snapshot); err != nil {
		t.Fatal(err)
	}

	referenceFile, err := os.OpenFile("mode-reference", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	require.NoError(t, err)
	require.NoError(t, referenceFile.Close())
	reference, err := os.Stat("mode-reference")
	require.NoError(t, err)

	for _, direction := range []string{ioprofile.DirectionRead, ioprofile.DirectionWrite} {
		path := "io-profile-" + direction + ".svg"
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, reference.Mode().Perm(), info.Mode().Perm(), path)
		svg, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		text := string(svg)
		if !strings.Contains(text, warning) || !strings.Contains(text, "operations with observed returns only") ||
			strings.Contains(text, "numeric data loss detected") {
			t.Fatalf("%s SVG did not distinguish an uncertain total from confirmed loss", direction)
		}
		other := ioprofile.DirectionRead
		if direction == ioprofile.DirectionRead {
			other = ioprofile.DirectionWrite
		}
		if !strings.Contains(text, strings.ToUpper(direction)+" / host · synchronous ext4/XFS I/O") ||
			!strings.Contains(text, direction+"_func") ||
			strings.Contains(text, strings.ToUpper(other)+" / host") ||
			strings.Contains(text, other+"_func") ||
			strings.Contains(text, " / other") || strings.Contains(text, " / container") {
			t.Fatalf("%s SVG contains the wrong direction or scope", direction)
		}
		if !strings.Contains(text, `onload="init(evt)"`) ||
			!strings.Contains(text, `id="unzoom" onclick="unzoom()"`) ||
			!strings.Contains(text, `onclick="zoom(this)"`) ||
			!strings.Contains(text, `id="search"`) ||
			!strings.Contains(text, `onclick="search_prompt()"`) ||
			!strings.Contains(text, `id="matched"`) ||
			!strings.Contains(text, "function zoom(node)") {
			t.Fatalf("%s SVG lacks the shared SVG controls", direction)
		}
	}
	if _, err := os.Stat("io-profile.svg"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("combined SVG path should be absent, stat error: %v", err)
	}

	t.Run("empty read shows the coverage", func(t *testing.T) {
		var svg bytes.Buffer
		require.NoError(t, ioprofile.RenderSVG(
			t.Context(), &svg, &ioprofile.Profile{NumericComplete: true}, ioprofile.DirectionRead, "",
		))
		assert.Contains(t, svg.String(), "READ / host · synchronous ext4/XFS I/O")
		assert.Contains(t, svg.String(), "No successful bytes recorded in this direction.")
	})

	t.Run("existing read file leaves write export available", func(t *testing.T) {
		t.Chdir(t.TempDir())
		const readPath = "io-profile-read.svg"
		const previous = "<svg><!-- previous graph --></svg>"
		require.NoError(t, os.WriteFile(readPath, []byte(previous), 0o600))

		err := writeIOProfileSVGs(t.Context(), snapshot)
		require.ErrorIs(t, err, os.ErrExist)
		require.ErrorContains(t, err, readPath)

		old, err := os.ReadFile(readPath)
		require.NoError(t, err)
		assert.Equal(t, previous, string(old))
		written, err := os.ReadFile("io-profile-write.svg")
		require.NoError(t, err)
		assert.Contains(t, string(written), "WRITE / host")
	})

	t.Run("only one concurrent export publishes a direction", func(t *testing.T) {
		t.Chdir(t.TempDir())
		result := &ioprofile.Profile{NumericComplete: true}
		done := make(chan error, 2)
		for range 2 {
			go func() {
				done <- writeIOProfileSVG(t.Context(), result, ioprofile.DirectionRead, "")
			}()
		}

		first, second := <-done, <-done
		if first != nil {
			first, second = second, first
		}
		require.NoError(t, first)
		require.ErrorIs(t, second, os.ErrExist)

		files, err := os.ReadDir(".")
		require.NoError(t, err)
		require.Len(t, files, 1)
		svg, err := os.ReadFile("io-profile-read.svg")
		require.NoError(t, err)
		assert.Contains(t, string(svg), "</svg>")
	})
}

func TestIOProfileRejectsInvalidWindow(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*profilev1.Profile)
	}{
		{
			name:   "missing value type",
			mutate: func(p *profilev1.Profile) { p.SampleType = p.SampleType[:2] },
		},
		{
			name:   "missing row value",
			mutate: func(p *profilev1.Profile) { p.Sample[0].Value = p.Sample[0].Value[:2] },
		},
		{
			name:   "negative count",
			mutate: func(p *profilev1.Profile) { p.Sample[0].Value[1] = -1 },
		},
		{
			name:   "missing location",
			mutate: func(p *profilev1.Profile) { p.Sample[0].LocationId = []uint64{9999} },
		},
		{
			name:   "negative duration",
			mutate: func(p *profilev1.Profile) { p.DurationNanos = -1 },
		},
		{
			name:   "duplicate value type",
			mutate: func(p *profilev1.Profile) { p.SampleType[1] = p.SampleType[0] },
		},
		{
			name:   "missing string",
			mutate: func(p *profilev1.Profile) { p.Sample[0].Label[0].Key = 9999 },
		},
		{
			name: "reordered sample types",
			mutate: func(p *profilev1.Profile) {
				p.SampleType[0], p.SampleType[1] = p.SampleType[1], p.SampleType[0]
			},
		},
		{
			name:   "location without a function line",
			mutate: func(p *profilev1.Profile) { p.Location[0].Line = nil },
		},
		{
			name: "location with multiple function lines",
			mutate: func(p *profilev1.Profile) {
				p.Location[0].Line = append(p.Location[0].Line, p.Location[0].Line[0])
			},
		},
		{
			name: "numeric label",
			mutate: func(p *profilev1.Profile) {
				p.Sample[0].Label[0].Str = 0
				p.Sample[0].Label[0].Num = 1
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := newIOProfileFixture(t)
			test.mutate(p)
			if _, err := ioprofile.Decode(
				t.Context(),
				p,
				nil,
				ioprofile.DecodeOptions{},
			); err == nil {
				t.Fatal("invalid capture accepted")
			}
		})
	}
}

func TestIOProfileUnknownErrorsAndLoss(t *testing.T) {
	builder := ioprofile.NewBuilder(1, 1000000000)
	if err := builder.Add(nil, ioProfileLabels(0), ioprofile.Stats{
		Bytes:      4096,
		Count:      1,
		DurationNS: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	labels := ioProfileLabels(17)
	for i := range labels {
		if labels[i].Name == "result" {
			labels[i].StringValue = "error"
		}
	}
	if err := builder.Add(nil, labels, ioprofile.Stats{
		Count:      2,
		DurationNS: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range labels {
		if labels[i].Name == "result" {
			labels[i].StringValue = "success"
		}
	}
	if err := builder.Add(nil, labels, ioprofile.Stats{Count: 1, DurationNS: 5}); err != nil {
		t.Fatal(err)
	}
	capture, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	result, err := ioprofile.Decode(
		t.Context(),
		capture,
		map[string]uint64{types.DropReasonCollection: 1},
		ioprofile.DecodeOptions{
			ContainerFor: func(pod.CgroupCSSRef) *pod.Container {
				return &pod.Container{
					ID:     "container-errors",
					Labels: map[string]any{observation.FieldContainerNamespace: ""},
				}
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.NumericComplete || result.Groups[0].Root.Stats != (ioprofile.Stats{Bytes: 4096, Count: 2, DurationNS: 1005}) ||
		result.Groups[0].FailedOperations != 2 {
		t.Fatalf("error/unknown/loss semantics changed: %+v", result)
	}
	container := &result.Groups[1]
	if container.ContainerID != "container-errors" || len(container.Root.Children) != 0 ||
		len(container.Root.Labels) == 0 || container.Root.Stats != (ioprofile.Stats{Count: 1, DurationNS: 5}) ||
		container.FailedOperations != 2 {
		t.Fatalf("zero-byte container lost metadata or outcomes: %+v", container)
	}

	var svg bytes.Buffer
	if err := ioprofile.RenderSVG(t.Context(), &svg, result, ioprofile.DirectionRead, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(svg.String(), "INCOMPLETE") || !strings.Contains(svg.String(), "Failed operations: 2") ||
		!strings.Contains(svg.String(), "[unknown user stack]") ||
		strings.Contains(svg.String(), "Unknown user-stack attribution:") {
		t.Fatal("loss or outcome not visible")
	}
}

func TestIOProfileWindowRejectsOverflow(t *testing.T) {
	builder := ioprofile.NewBuilder(1, 1000000000)
	for i := 0; i < 2; i++ {
		if err := builder.Add(nil, ioProfileLabels(0), ioprofile.Stats{
			Bytes:      math.MaxInt64,
			Count:      1,
			DurationNS: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	capture, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ioprofile.Decode(
		t.Context(),
		capture,
		nil,
		ioprofile.DecodeOptions{},
	); err == nil {
		t.Fatal("overflowed capture accepted")
	}
}

func TestIOProfileSVGEncodesBytesSelfAndMeanLatency(t *testing.T) {
	builder := ioprofile.NewBuilder(1, 1000000000)
	for _, sample := range []struct {
		name  string
		stats ioprofile.Stats
	}{
		{
			name: "parent",
			stats: ioprofile.Stats{
				Bytes:      20,
				Count:      1,
				DurationNS: 2000000,
			},
		},
		{
			name: "fast",
			stats: ioprofile.Stats{
				Bytes:      40,
				Count:      4,
				DurationNS: 40000,
			},
		},
		{
			name: "middle",
			stats: ioprofile.Stats{
				Bytes:      20,
				Count:      2,
				DurationNS: 2000000,
			},
		},
		{
			name: "slow",
			stats: ioprofile.Stats{
				Bytes:      20,
				Count:      1,
				DurationNS: 100000000,
			},
		},
	} {
		frames := []types.ProfileFrame{{Name: "parent"}}
		if sample.name != "parent" {
			frames = append(frames, types.ProfileFrame{Name: sample.name})
		}
		if err := builder.Add(frames, ioProfileLabels(0), sample.stats); err != nil {
			t.Fatal(err)
		}
	}
	profile, err := builder.Profile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	result, err := ioprofile.Decode(
		t.Context(),
		profile,
		nil,
		ioprofile.DecodeOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	var image bytes.Buffer
	if err := ioprofile.RenderSVG(t.Context(), &image, result, ioprofile.DirectionRead, ""); err != nil {
		t.Fatal(err)
	}
	type rectangle struct {
		X     string `xml:"x,attr"`
		Width string `xml:"width,attr"`
		Fill  string `xml:"fill,attr"`
	}
	type frame struct {
		Title string    `xml:"title"`
		Rect  rectangle `xml:"rect"`
	}
	frames := make(map[string]frame)
	decoder := xml.NewDecoder(&image)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "g" {
			continue
		}
		if !slices.ContainsFunc(start.Attr, func(attr xml.Attr) bool {
			return attr.Name.Local == "class" && attr.Value == "func_g"
		}) {
			continue
		}
		var current frame
		if err := decoder.DecodeElement(&current, &start); err != nil {
			t.Fatal(err)
		}
		name := strings.SplitN(current.Title, " (", 2)[0]
		if _, exists := frames[name]; !exists {
			frames[name] = current
		}
	}
	number := func(t *testing.T, value string) float64 {
		t.Helper()
		result, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	parent := frames["parent"]
	width := number(t, parent.Rect.Width)
	if width <= 0 {
		t.Fatal("parent has no byte width")
	}
	childWidth := 0.0
	parentX := number(t, parent.Rect.X)
	for _, test := range []struct {
		name  string
		ratio float64
		left  float64
		color string
	}{
		{
			name:  "fast",
			ratio: 0.4,
			color: "rgb(65,171,93)",
		},
		{
			name:  "middle",
			ratio: 0.2,
			left:  0.4,
			color: "rgb(254,224,139)",
		},
		{
			name:  "slow",
			ratio: 0.2,
			left:  0.6,
			color: "rgb(215,48,39)",
		},
	} {
		current := frames[test.name]
		actualWidth := number(t, current.Rect.Width)
		childWidth += actualWidth
		t.Run(test.name, func(t *testing.T) {
			nextX := parentX + width*test.left
			if math.Abs(actualWidth-width*test.ratio) > 0.002 || math.Abs(number(t, current.Rect.X)-nextX) > 0.002 {
				t.Fatalf("frame width/position = %+v, want ratio %g at x=%g", current.Rect, test.ratio, nextX)
			}
			if current.Rect.Fill != test.color {
				t.Fatalf("mean-latency color = %q, want %q", current.Rect.Fill, test.color)
			}
		})
	}
	if math.Abs(width-childWidth-width*0.2) > 0.002 {
		t.Fatal("parent self bytes did not leave 20 percent blank space")
	}
}
