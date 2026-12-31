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
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"capnproto.org/go/capnp/v3"

	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/dropwatch"
	"github.com/ccfos/huatuo/internal/packet"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/toolstream/transport"
	"github.com/ccfos/huatuo/pkg/types"
)

// errWriter always fails Write with the configured error. Used to verify that
// the dropwatch writers propagate IO errors instead of swallowing them.
type errWriter struct{ err error }

func (w errWriter) Write(_ []byte) (int, error) { return 0, w.err }

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestTextWriterFormatsAllEventFields(t *testing.T) {
	var output bytes.Buffer
	w := &textWriter{w: &output}

	err := w.Write(&types.DropWatchTracing{
		ObservedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 8, 4, 1, 2, 3, 456789000, time.UTC)},
		DropSource:        dropwatch.SourceSoftware,
		DropReason:        "SKB_DROP_REASON_TCP_CSUM",
		DropLocation:      "0xffffffff81000000",
		Comm:              "worker thread",
		PID:               1420,
		NetdevName:        "eth0",
		PacketSkbAddr:     "0xffff888012345678",
		PacketLenBytes:    1500,
		Stack: [][]types.ProfileFrame{{
			{
				Name: "inline_drop",
				File: "net/core/skbuff.c",
				Line: 42,
			},
			{Name: "kfree_skb/+12 [kernel]"},
		}},
		Layers: &packet.Packet{
			Label: "IPv4/TCP",
			IPv4: &packet.IPv4{
				Saddr: net.IPv4(10, 0, 0, 1),
				Daddr: net.IPv4(10, 0, 0, 2),
			},
			TCP: &packet.TCP{
				Sport:    12345,
				Dport:    443,
				Seq:      123,
				AckSeq:   456,
				Flags:    "ACK|PSH",
				RawFlags: packet.TCPFlagACK | packet.TCPFlagPSH,
				Window:   4096,
				SkState:  "ESTABLISHED",
			},
		},
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	want := "2026-08-04T01:02:03.456789000Z " +
		"IPv4/TCP 10.0.0.1:12345 > 10.0.0.2:443 [ACK|PSH] seq=123 ack=456 win=4096 sk=ESTABLISHED " +
		"reason=SKB_DROP_REASON_TCP_CSUM drop_source=software drop_location=0xffffffff81000000 " +
		"len=1500 dev=eth0 pid=1420[worker thread] " +
		"addr=0xffff888012345678\n" +
		"\t#0   kfree_skb/+12 [kernel]\n" +
		"\t  #0 \"inline_drop\" \"net/core/skbuff.c\":42\n"
	if got := output.String(); got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestStreamHardwareEvent(t *testing.T) {
	resolver := symbol.NewResolver(symbol.KernelLinesDisabled)
	defer func() {
		if err := resolver.Close(); err != nil {
			t.Error(err)
		}
	}()
	var out bytes.Buffer
	sent := false
	read := func(ev *abi.DropwatchPacketEvent) error {
		if sent {
			return types.ErrExitByCancelCtx
		}
		sent = true
		ev.Meta.DropSource = uint32(abi.DropwatchDropSourceHardware)
		ev.Meta.SKBAddr = 0xffff888012345678
		ev.StackSize = 8
		ev.Stack[0], ev.Stack[1] = 1, 2
		copy(ev.Meta.TrapName[:], "ingress_vlan_filter")
		copy(ev.Meta.TrapGroupName[:], "l2_drops")
		return nil
	}
	if err := streamDropwatchEvents(t.Context(), read, &jsonWriter{w: &out}, nil, resolver); err != nil {
		t.Fatal(err)
	}
	var got types.DropWatchTracing
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ObservedTimestamp.IsZero() {
		t.Error("missing userspace observation timestamp")
	}
	if chains := got.Stack; len(chains) != 1 || len(chains[0]) != 1 || chains[0][0].Name == "" || chains[0][0].File != "" || chains[0][0].Line != 0 {
		t.Fatalf("expected one name-only frame, got %+v", chains)
	}
	if bytes.Contains(out.Bytes(), []byte(`"stack_locations":`)) {
		t.Error("unexpected stack_locations field")
	}
	if got.DropSource != dropwatch.SourceHardware {
		t.Errorf("DropSource = %q, want %q", got.DropSource, dropwatch.SourceHardware)
	}
	if got.DropReason != "ingress_vlan_filter" {
		t.Errorf("DropReason = %q, want ingress_vlan_filter", got.DropReason)
	}
	if got.DropReasonGroup != "l2_drops" {
		t.Errorf("DropReasonGroup = %q, want l2_drops", got.DropReasonGroup)
	}
	if got.PacketSkbAddr != "0xffff888012345678" {
		t.Errorf("PacketSkbAddr = %q, want 0xffff888012345678", got.PacketSkbAddr)
	}
	if got.DropLocation != "" {
		t.Errorf("DropLocation = %q, want empty", got.DropLocation)
	}
}

func TestJSONWriterObservationTimestamps(t *testing.T) {
	const kernelObservedNS uint64 = 12_345_678_901_234_567
	observedTimestamp := timeutil.Timestamp{Time: time.Date(2026, 8, 4, 1, 2, 3, 456789123, time.UTC)}
	kernelObservedTimestamp, err := timeutil.KtimeToTimestamp(kernelObservedNS)
	if err != nil {
		t.Fatal(err)
	}

	for _, source := range []abi.DropwatchDropSource{
		abi.DropwatchDropSourceSoftware,
		abi.DropwatchDropSourceHardware,
	} {
		t.Run(dropwatch.ResolveMetadata(&abi.DropwatchPacketMeta{DropSource: uint32(source)}, nil).Source, func(t *testing.T) {
			var record abi.DropwatchPacketEvent
			record.Meta.KernelObservedNS = kernelObservedNS
			record.Meta.DropSource = uint32(source)
			var output bytes.Buffer
			event, err := formatEvent(&record, nil, observedTimestamp)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&jsonWriter{w: &output}).Write(event); err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(output.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got["kernel_observed_timestamp"] != kernelObservedTimestamp.FormatUTC() {
				t.Fatalf("kernel_observed_timestamp = %v, want %s", got["kernel_observed_timestamp"], kernelObservedTimestamp.FormatUTC())
			}
			if got["observed_timestamp"] != observedTimestamp.FormatUTC() {
				t.Fatalf("observed_timestamp = %v, want %s", got["observed_timestamp"], observedTimestamp.FormatUTC())
			}
			if _, exists := got["stack"]; exists {
				t.Error("stack should be omitted when the stack is empty")
			}
			if _, exists := got["kernel_observed_ns"]; exists {
				t.Error("internal clock kernel_observed_ns leaked into JSON")
			}
		})
	}
}

func TestTextWriterCombinesHardwareReasonGroup(t *testing.T) {
	var output bytes.Buffer
	w := &textWriter{w: &output}

	err := w.Write(&types.DropWatchTracing{
		ObservedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)},
		DropSource:        dropwatch.SourceHardware,
		DropReason:        "ingress_vlan_filter",
		DropReasonGroup:   "l2_drops",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !bytes.Contains(output.Bytes(), []byte("reason=l2_drops/ingress_vlan_filter")) {
		t.Fatalf("output = %q, want combined hardware reason", output.String())
	}
}

func TestTextWriterPropagatesIOError(t *testing.T) {
	boom := errors.New("boom")
	w := &textWriter{w: errWriter{err: boom}}

	err := w.Write(&types.DropWatchTracing{
		ObservedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)},
		NetdevName:        "eth0",
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want %v", err, boom)
	}
}

func TestJSONWriterPropagatesIOError(t *testing.T) {
	boom := errors.New("boom")
	w := &jsonWriter{w: errWriter{err: boom}}

	err := w.Write(&types.DropWatchTracing{ObservedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)}})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want %v", err, boom)
	}
}

func TestWritersRejectShortWrites(t *testing.T) {
	t.Parallel()

	event := &types.DropWatchTracing{ObservedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)}}
	if err := (&textWriter{w: shortWriter{}}).Write(event); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("text writer error = %v, want %v", err, io.ErrShortWrite)
	}
	if err := (&jsonWriter{w: shortWriter{}}).Write(event); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("JSON writer error = %v, want %v", err, io.ErrShortWrite)
	}
}

func BenchmarkTextWriter(b *testing.B) {
	event := &types.DropWatchTracing{
		ObservedTimestamp:       timeutil.Timestamp{Time: time.Date(2026, 8, 4, 1, 2, 3, 456789000, time.UTC)},
		KernelObservedTimestamp: &timeutil.Timestamp{Time: time.Date(2026, 8, 4, 1, 2, 3, 456000000, time.UTC)},
		DropSource:              dropwatch.SourceHardware,
		DropReason:              "ingress_vlan_filter",
		DropReasonGroup:         "l2_drops",
		PacketLenBytes:          1500,
		NetdevName:              "eth0",
	}
	w := &textWriter{w: io.Discard}

	b.ReportAllocs()
	for b.Loop() {
		if err := w.Write(event); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTextWriterWithStack(b *testing.B) {
	event := &types.DropWatchTracing{
		ObservedTimestamp:       timeutil.Timestamp{Time: time.Date(2026, 8, 4, 1, 2, 3, 456789000, time.UTC)},
		KernelObservedTimestamp: &timeutil.Timestamp{Time: time.Date(2026, 8, 4, 1, 2, 3, 456000000, time.UTC)},
		DropSource:              dropwatch.SourceHardware,
		DropReason:              "ingress_vlan_filter",
		DropReasonGroup:         "l2_drops",
		PacketLenBytes:          1500,
		NetdevName:              "eth0",
	}
	for range 16 {
		event.Stack = append(event.Stack, []types.ProfileFrame{{Name: "kernel_frame_name+0x14/0xc0"}})
	}
	w := &textWriter{w: io.Discard}

	b.ReportAllocs()
	for b.Loop() {
		if err := w.Write(event); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJSONWriter(b *testing.B) {
	var record abi.DropwatchPacketEvent
	record.Meta.KernelObservedNS = uint64(time.Second)
	record.Meta.DropSource = uint32(abi.DropwatchDropSourceHardware)
	copy(record.Meta.TrapName[:], "ingress_vlan_filter")
	copy(record.Meta.TrapGroupName[:], "l2_drops")
	event, err := formatEvent(&record, nil, timeutil.Now())
	if err != nil {
		b.Fatal(err)
	}
	w := &jsonWriter{w: io.Discard}

	b.ReportAllocs()
	for b.Loop() {
		if err := w.Write(event); err != nil {
			b.Fatal(err)
		}
	}
}

func TestKernelObservationUsesEventTime(t *testing.T) {
	monotonicNS, err := timeutil.MonotonicNowNS()
	if err != nil {
		t.Fatal(err)
	}
	if monotonicNS < uint64(time.Second) {
		t.Skip("host has been up for less than one second")
	}
	record := abi.DropwatchPacketEvent{}
	record.Meta.KernelObservedNS = monotonicNS - uint64(time.Second)
	event, err := formatEvent(&record, nil, timeutil.Now())
	if err != nil {
		t.Fatal(err)
	}
	if event.KernelObservedTimestamp == nil {
		t.Fatal("kernel observation timestamp is missing")
	}
	kernel := event.KernelObservedTimestamp.Time
	observed := event.ObservedTimestamp
	age := observed.Sub(kernel)
	if age < 900*time.Millisecond || age > 2*time.Second {
		t.Fatalf("kernel-to-userspace delay = %v, expected about one second", age)
	}
}

func TestFormatSoftwareReason(t *testing.T) {
	record := abi.DropwatchPacketEvent{}
	record.Meta.DropSource = uint32(abi.DropwatchDropSourceSoftware)
	record.Meta.DropReason = 5
	names := dropwatch.ReasonNames{5: "SKB_DROP_REASON_TCP_CSUM"}
	got, err := formatEvent(&record, names, timeutil.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got.DropSource != "software" || got.DropReason != "SKB_DROP_REASON_TCP_CSUM" || got.DropReasonGroup != "" {
		t.Fatalf("software drop = %+v", got)
	}
}

func TestSocketOutputCancellation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink, cleanup, err := newWriter(ctx, nil, &writerOptions{
		destination: toolcli.OutputOptions{Format: "stream", Path: path},
		toolName:    "test",
		version:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.(*socketWriter).client.Close() }()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	message, err := capnp.NewDecoder(peer).Decode()
	if err != nil {
		t.Fatal(err)
	}
	message.Release()
	done := make(chan error, 1)
	go func() {
		done <- sink.Write(&types.DropWatchTracing{Stack: [][]types.ProfileFrame{{{Name: strings.Repeat("x", 1<<20)}}}})
	}()
	var first [1]byte
	if _, err := io.ReadFull(peer, first[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, toolstream.ErrOutputTimeout) || errors.Is(err, toolstream.ErrOutputCanceled) {
			t.Fatalf("Write = %v, want send timeout", err)
		}
	case <-time.After(toolstream.DefaultSendTimeout + time.Second):
		_ = peer.Close()
		<-done
		t.Fatal("blocked output exceeded send timeout")
	}
	if err := cleanup(nil); !errors.Is(err, toolstream.ErrOutputTimeout) {
		t.Fatalf("cleanup after cancellation = %v, want send timeout", err)
	}
}

func TestSocketOutputCancellationPreservesCleanupFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink, cleanup, err := newWriter(ctx, nil, &writerOptions{
		destination: toolcli.OutputOptions{Format: "stream", Path: path},
		toolName:    "test",
		version:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.(*socketWriter).client.Close() }()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := cleanup(nil); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup after peer closure = %v, want independent output failure", err)
	}
}

func TestSocketOutputCancellationKeepsFinalFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink, cleanup, err := newWriter(ctx, nil, &writerOptions{
		destination: toolcli.OutputOptions{Format: "stream", Path: path},
		toolName:    "test",
		version:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.(*socketWriter).client.Close() }()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	decoder := capnp.NewDecoder(peer)
	message, err := decoder.Decode()
	if err != nil {
		t.Fatal(err)
	}
	message.Release()
	done := make(chan error, 1)
	go func() {
		done <- sink.Write(&types.DropWatchTracing{Stack: [][]types.ProfileFrame{{{Name: strings.Repeat("x", 1<<20)}}}})
	}()
	select {
	case err := <-done:
		t.Fatalf("large write completed without a reader: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	message, err = decoder.Decode()
	if err != nil {
		_ = peer.Close()
		<-done
		t.Fatal(err)
	}
	message.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := sink.Write(&types.DropWatchTracing{}); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(nil); err != nil {
		t.Fatal(err)
	}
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
	if _, err := decoder.Decode(); !errors.Is(err, io.EOF) {
		t.Fatalf("after End = %v, want EOF", err)
	}
}
