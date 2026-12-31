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

package events

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"
	domain "github.com/ccfos/huatuo/pkg/tracing"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestToolEventsPersistSeparateObservationTimes(t *testing.T) {
	store, err := tracingstore.NewFromConfig(t.Context(), tracingstore.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(t.Context()); err != nil {
			t.Error(err)
		}
	})
	writer, err := tracing.EnableDocumentWriter(store, document.New(&observation.Metadata{
		Region:   "test",
		Hostname: "test-node",
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracing.DisableDocumentWriter)
	socket := t.TempDir() + "/events.sock"
	server, err := toolstream.NewServer(socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := tracing.RegisterStoreService(server, writer); err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	send := func(tool string, event any) error {
		metadata, err := json.Marshal(domain.StreamMetadata{TracerType: types.TracerRunTypeEvent})
		if err != nil {
			return err
		}
		client, err := toolstream.NewClient(&toolstream.ClientOptions{
			SockPath:    socket,
			ServiceName: domain.StoreServiceName,
			ToolName:    tool,
			Version:     "1",
			SyncMode:    toolstream.SyncModeAsync,
			Metadata:    metadata,
		})
		if err != nil {
			return err
		}
		defer client.Close()
		if err := client.Send(t.Context(), event, toolstream.SendOptions{}); err != nil {
			return err
		}
		return client.Send(t.Context(), event, toolstream.SendOptions{End: true})
	}
	events, cancel := store.Subscribe()
	defer cancel()
	const observed = "2026-09-15T02:00:01Z"
	const kernel = "2026-09-15T02:00:00Z"
	tests := []struct {
		name string
		send func(string) error
	}{
		{
			name: "tcp retransmit",
			send: func(timestamp string) error {
				var event types.TCPRetransmitTracing
				if err := json.Unmarshal([]byte(`{"observed_timestamp":"`+observed+`","kernel_observed_timestamp":"`+timestamp+`"}`), &event); err != nil {
					return err
				}
				event.KernelObservedNS = 12345
				return send(tcpSharkToolName, &event)
			},
		},
		{
			name: "dropwatch",
			send: func(timestamp string) error {
				var event types.DropWatchTracing
				if err := json.Unmarshal([]byte(`{"observed_timestamp":"`+observed+`","kernel_observed_timestamp":"`+timestamp+`"}`), &event); err != nil {
					return err
				}
				return send(types.TracerNameDropwatch, &event)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.send(kernel); err != nil {
				t.Fatal(err)
			}
			var firstTaskID string
			select {
			case doc := <-events:
				firstTaskID = doc.TracerTaskID
				if doc.TracerTaskID == "" || doc.TracerID != doc.TracerTaskID {
					t.Fatalf("independent event identity: %+v", doc)
				}
				if doc.KernelObservedTimestamp == nil || doc.KernelObservedTimestamp.Format(time.RFC3339Nano) != kernel {
					t.Fatalf("kernel timestamp = %v", doc.KernelObservedTimestamp)
				}
				if doc.ObservedTimestamp == nil || doc.ObservedTimestamp.Format(time.RFC3339Nano) != observed {
					t.Fatalf("userspace timestamp = %v", doc.ObservedTimestamp)
				}
				data, err := json.Marshal(doc.TracerData)
				if err != nil {
					t.Fatal(err)
				}
				var raw map[string]any
				if err := json.Unmarshal(data, &raw); err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"kernel_observed_ns", "kernel_observed_timestamp", "observed_timestamp"} {
					if _, ok := raw[field]; ok {
						t.Fatalf("tracer_data contains metadata field %q", field)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("document was not published")
			}
			select {
			case doc := <-events:
				if doc.TracerTaskID == "" || doc.TracerTaskID == firstTaskID || doc.TracerTaskID != doc.TracerID {
					t.Fatalf("second event on the same stream: task=%q tracer=%q first task=%q", doc.TracerTaskID, doc.TracerID, firstTaskID)
				}
			case <-time.After(time.Second):
				t.Fatal("second event was not published")
			}
			if err := tt.send("invalid"); err == nil {
				t.Fatal("malformed kernel UTC timestamp accepted")
			}
		})
	}
}

func TestRASKernelObservationTime(t *testing.T) {
	monotonicNS, err := timeutil.MonotonicNowNS()
	if err != nil {
		t.Fatal(err)
	}
	event := &rasEvent{KernelObservedNS: monotonicNS}
	before := time.Now().UTC()
	data, err := newRasTracingData(event, "CPU", "MCE", "test", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if delta := before.Sub(data.kernelObservedTimestamp.Time); delta < -time.Second || delta > time.Second {
		t.Fatalf("converted RAS time differs by %v", delta)
	}
}

func TestDropwatchNoiseFilterUsesTracerType(t *testing.T) {
	previous := configSnapshot()
	t.Cleanup(func() { Set(previous) })
	cfg := previous.Clone()
	cfg.IssuesList = [][]string{{"noisy drop", "noisy_frame"}}
	Set(cfg)
	sample := &types.DropWatchTracing{
		ContainerID:       "container",
		ObservedTimestamp: timeutil.Now(),
		Stack:             [][]types.ProfileFrame{{{Name: "noisy_frame"}}},
	}
	for _, kind := range []string{types.TracerRunTypeEvent, types.TracerRunTypeTracing} {
		out, err := prepareDropwatch(tracing.OutputMeta{TracerType: kind}, sample)
		if err != nil || (out.Event == nil) != (kind == types.TracerRunTypeEvent) {
			t.Fatalf("dropwatch sample classified as %s: event=%v, error=%v", kind, out.Event, err)
		}
	}
}

func TestToolEventsRequireObservationTime(t *testing.T) {
	if _, err := prepareDropwatch(tracing.OutputMeta{}, &types.DropWatchTracing{}); err == nil {
		t.Fatal("dropwatch event without observation time accepted")
	}
	if _, err := prepareTCPRetransmit(tracing.OutputMeta{}, &types.TCPRetransmitTracing{}); err == nil {
		t.Fatal("TCP retransmit event without observation time accepted")
	}
}
