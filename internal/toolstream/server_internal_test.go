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

package toolstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ccfos/huatuo/internal/toolstream/transport"
	"github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestRequestsContinueAfterFrameFailures(t *testing.T) {
	server, err := NewServer(t.TempDir() + "/requests.sock")
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("first handler failed")
	var requests []*Request[int]
	Register(server, "test", func(_ context.Context, request *Request[int]) error {
		requests = append(requests, request)
		if len(requests) == 1 {
			return failure
		}
		return nil
	})
	session := &transport.Session{
		Context:     t.Context(),
		ServiceName: "test",
		ToolName:    "source",
		ID:          "task",
		Version:     "v1",
		Metadata:    []byte{0, 255, 1},
	}
	if err := server.dispatch(session, transport.ChunkMsg{Data: []byte("1")}); !errors.Is(err, failure) {
		t.Fatalf("first frame: %v", err)
	}
	session.PriorFailed = true
	if err := server.dispatch(session, transport.ChunkMsg{Data: []byte("bad json")}); err == nil {
		t.Fatal("missing decoding error")
	}
	if err := server.dispatch(session, transport.ChunkMsg{Data: []byte("2"), End: true, Commit: true}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 3 {
		t.Fatalf("handler received %d frames", len(requests))
	}
	if requests[0].PriorFailed || requests[0].Err != nil {
		t.Fatal("first frame inherited later errors")
	}
	if !requests[1].PriorFailed || requests[1].Err == nil || requests[1].Data != nil {
		t.Fatalf("invalid decoding request: %+v", requests[1])
	}
	for _, request := range requests {
		if !bytes.Equal(request.Metadata, session.Metadata) {
			t.Fatalf("connection metadata changed: %x", request.Metadata)
		}
	}
	last := requests[2]
	if last.Data == nil || *last.Data != 2 || !last.Commit || !last.End || last.Err != nil || !last.PriorFailed {
		t.Fatalf("final frame not delivered with prior error: %+v", last)
	}
	if last.ToolName != "source" || last.ServiceName != "test" || last.ID != "task" || last.Version != "v1" {
		t.Fatalf("metadata=%+v", last)
	}
}

func TestRequestDecodeFailureDiscardsPartialData(t *testing.T) {
	for _, payload := range []string{`null`, `{"Value":1,"Count":"invalid"}`} {
		t.Run(payload, func(t *testing.T) {
			server, err := NewServer(t.TempDir() + "/requests.sock")
			if err != nil {
				t.Fatal(err)
			}

			type event struct {
				Value int
				Count int
			}
			called := false
			Register(server, "test", func(_ context.Context, request *Request[event]) error {
				called = true
				if request.Data != nil || request.Err == nil {
					t.Fatalf("decode failure request: %+v", request)
				}
				// A handler cannot erase the error acknowledged to the producer.
				request.Err = nil
				return nil
			})

			session := &transport.Session{Context: t.Context(), ServiceName: "test"}
			err = server.dispatch(session, transport.ChunkMsg{Data: []byte(payload), End: true, Commit: true})
			if !called || err == nil {
				t.Fatalf("called=%v, session error=%v", called, err)
			}
		})
	}
}

// Measure dispatch and native sample decoding for each wire representation.
func BenchmarkTracingToolDecode(b *testing.B) {
	benchmarkToolDecode(b, "dropwatch", types.DropWatchTracing{
		ContainerID: "container",
		Stack:       [][]types.ProfileFrame{{{Name: "net_rx_action"}}, {{Name: "do_softirq"}}},
	})
	benchmarkToolDecode(b, "tcpshark", types.TCPRetransmitTracing{ContainerID: "container", DropStack: "kfree_skb", CorrelationReason: types.CorrelationWarmup})
}

func benchmarkToolDecode[T any](b *testing.B, name string, sample T) {
	payload, err := json.Marshal(sample)
	if err != nil {
		b.Fatal(err)
	}
	for _, route := range []string{"typed", "shared", "capture"} {
		b.Run(name+"/"+route, func(b *testing.B) {
			srv, err := NewServer(b.TempDir() + "/decode.sock")
			if err != nil {
				b.Fatal(err)
			}
			frame := transport.ChunkMsg{Data: payload}
			session := &transport.Session{
				ServiceName: name,
				ToolName:    name,
				Context:     b.Context(),
			}
			switch route {
			case "typed":
				Register(srv, name, func(_ context.Context, req *Request[T]) error { return req.Err })
			case "shared":
				Register(srv, name, func(_ context.Context, req *Request[json.RawMessage]) error {
					var decoded T
					return json.Unmarshal(*req.Data, &decoded)
				})
			case "capture":
				session.Metadata, err = json.Marshal(tracing.StreamMetadata{TracerType: types.TracerRunTypeEvent})
				if err != nil {
					b.Fatal(err)
				}
				Register(srv, name, func(_ context.Context, req *Request[json.RawMessage]) error {
					var metadata tracing.StreamMetadata
					if err := json.Unmarshal(req.Metadata, &metadata); err != nil {
						return err
					}
					if err := metadata.Validate(); err != nil {
						return err
					}
					var decoded *T
					return json.Unmarshal(*req.Data, &decoded)
				})
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(frame.Data)))
			for b.Loop() {
				if err := srv.dispatch(session, frame); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkClientSession(b *testing.B) {
	server, err := NewServer(b.TempDir() + "/s")
	if err != nil {
		b.Fatal(err)
	}
	Register(server, "benchmark", func(context.Context, *Request[int]) error { return nil })
	if err := server.Start(); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := server.Close(); err != nil {
			b.Error(err)
		}
	})
	for _, test := range []struct {
		name     string
		metadata []byte
	}{
		{name: "empty"},
		{
			name:     "metadata",
			metadata: []byte(`{"tracer_type":"tracing","started_unix_nano":1797811200000000000}`),
		},
	} {
		b.Run(test.name, func(b *testing.B) {
			opts := &ClientOptions{
				SockPath:    server.sockPath,
				ServiceName: "benchmark",
				Version:     "1",
				SyncMode:    SyncModeSync,
				Metadata:    test.metadata,
			}
			b.ReportAllocs()
			for b.Loop() {
				client, err := NewClient(opts)
				if err != nil {
					b.Fatal(err)
				}
				ack, commitErr := client.Commit(b.Context(), nil)
				closeErr := client.Close()
				if commitErr != nil {
					b.Fatal(commitErr)
				}
				if err := ack.Err(); err != nil {
					b.Fatal(err)
				}
				if closeErr != nil {
					b.Fatal(closeErr)
				}
			}
		})
	}
}
