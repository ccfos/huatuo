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

package tracing

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestEnableDocumentWriterRequiresDependencies(t *testing.T) {
	tests := []struct {
		name      string
		store     *tracingstore.Store
		documents *document.Builder
		want      string
	}{
		{
			name: "missing store",
			documents: document.New(&observation.Metadata{
				Region:   "",
				Hostname: "test-node",
			}),
			want: "store is required",
		},
		{
			name:  "missing document builder",
			store: newTracingStore(t, tracingstore.Config{}),
			want:  "document builder is required",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := EnableDocumentWriter(test.store, test.documents)
			if err == nil {
				t.Fatal("EnableDocumentWriter() error = nil")
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("EnableDocumentWriter() error = %q, want containing %q", err, test.want)
			}
		})
	}
}

func TestDisableDocumentWriter(t *testing.T) {
	DisableDocumentWriter()
	t.Cleanup(DisableDocumentWriter)

	if _, err := EnableDocumentWriter(newTracingStore(t, tracingstore.Config{}), document.New(&observation.Metadata{
		Region:   "",
		Hostname: "test-node",
	})); err != nil {
		t.Fatalf("EnableDocumentWriter() error = %v", err)
	}
	if configuredWriter.Load() == nil {
		t.Fatal("configured writer = nil after EnableDocumentWriter()")
	}

	DisableDocumentWriter()
	if configuredWriter.Load() != nil {
		t.Fatal("configured writer is still set after DisableDocumentWriter()")
	}
}

func newTracingStore(t testing.TB, cfg tracingstore.Config) *tracingstore.Store {
	t.Helper()
	store, err := tracingstore.NewFromConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("tracingstore.NewFromConfig() error = %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(context.Background()); err != nil {
			t.Errorf("Store.Close() error = %v", err)
		}
	})
	return store
}

func newLocalTracingStore(t testing.TB) *tracingstore.Store {
	t.Helper()
	return newTracingStore(t, tracingstore.Config{LocalFile: &tracingstore.LocalFileConfig{
		Path: t.TempDir(), RotationSizeMiB: 1, MaxRotatedFiles: 1,
	}})
}

func init() {
	Register("fixture", func(_ OutputMeta, event *WriteRequest) (PreparedOutput, error) {
		return PreparedOutput{Event: event}, nil
	})
}

func marshalTestOutput(t testing.TB, tracerStartedUnixNano int64, sample json.RawMessage) *json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(tracingdomain.Output[json.RawMessage]{TracerType: types.TracerRunTypeTracing, TracerStartedUnixNano: tracerStartedUnixNano, Sample: sample})
	require.NoError(t, err)
	raw := json.RawMessage(encoded)
	return &raw
}

func TestSyncOutputPropagation(t *testing.T) {
	store := newLocalTracingStore(t)
	events, unsubscribe := store.Subscribe()
	t.Cleanup(unsubscribe)
	writer, err := EnableDocumentWriter(store, document.New(&observation.Metadata{Hostname: "node"}))
	require.NoError(t, err)
	t.Cleanup(DisableDocumentWriter)
	for _, id := range []string{"", "task"} {
		t.Run("id="+id, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := streamReceiver{writer: writer, outputs: registeredOutputs()}
			raw := json.RawMessage(`{"observed_timestamp":"2026-12-19T00:00:01Z","tracer_name":"fixture","tracer_data":{"count":1},"tracer_id":"original","tracer_type":"autotracing","started_timestamp":"2026-12-19T00:00:00Z"}`)
			tracerStartedUnixNano := time.Now().UnixNano()
			req := &toolstream.Request[json.RawMessage]{ToolName: "fixture", TaskID: id, SyncMode: toolstream.SyncModeSync, Data: marshalTestOutput(t, tracerStartedUnixNano, raw)}
			require.NoError(t, r.HandleStream(ctx, req))
			select {
			case doc := <-events:
				require.Equal(t, id, doc.TaskID)
				require.Equal(t, "original", doc.TracerID)
				require.Equal(t, types.TracerRunTypeTracing, doc.TracerRunType)
				require.Equal(t, tracerStartedUnixNano, doc.StartedTimestamp.UnixNano())
			default:
				t.Fatal("document was not confirmed before End")
			}
			req.End, req.Commit, req.Data = true, true, nil
			require.NoError(t, r.HandleStream(ctx, req))
		})
	}
}

func TestSyncOutputRequiresBackend(t *testing.T) {
	r := streamReceiver{writer: &DocumentWriter{store: newTracingStore(t, tracingstore.Config{})}}
	req := &toolstream.Request[json.RawMessage]{SyncMode: toolstream.SyncModeSync, ToolName: "fixture", End: true}
	require.ErrorContains(t, r.HandleStream(t.Context(), req), "without commit")
	req.Commit = true
	require.ErrorContains(t, r.HandleStream(t.Context(), req), "storage is not configured")
}

func TestSyncOutputNotifiesWaitingProducer(t *testing.T) {
	for _, configured := range []bool{true, false} {
		var cfg tracingstore.Config
		if configured {
			cfg.LocalFile = &tracingstore.LocalFileConfig{Path: t.TempDir(), RotationSizeMiB: 1, MaxRotatedFiles: 1}
		}
		store := newTracingStore(t, cfg)
		r := streamReceiver{
			writer:  &DocumentWriter{store: store, documents: document.New(&observation.Metadata{Hostname: "node"})},
			outputs: registeredOutputs(),
		}
		var results []error
		prepare := r.outputs["fixture"]
		r.outputs["fixture"] = func(req *toolstream.Request[json.RawMessage]) (PreparedOutput, error) {
			out, err := prepare(req)
			out.AfterSave = func(saveErr error) { results = append(results, saveErr) }
			return out, err
		}
		raw := json.RawMessage(`{"observed_timestamp":"2026-12-19T00:00:01Z","tracer_name":"fixture","tracer_data":{"count":1}}`)
		req := &toolstream.Request[json.RawMessage]{ToolName: "fixture", SyncMode: toolstream.SyncModeSync, Data: marshalTestOutput(t, time.Now().UnixNano(), raw)}
		err := r.HandleStream(t.Context(), req)
		if configured {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "storage is not configured")
		}
		require.Equal(t, []error{err}, results)
	}
}

func BenchmarkTracingDocumentBuild(b *testing.B) {
	for _, id := range []string{"", "task"} {
		b.Run("task="+id, func(b *testing.B) {
			writer := &DocumentWriter{documents: document.New(&observation.Metadata{Hostname: "node"})}
			request := &WriteRequest{TaskID: id, TracerName: "fixture", TracerData: 1}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := writer.buildDocument(request); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkSyncOutput(b *testing.B) {
	for _, id := range []string{"", "call"} {
		b.Run("task="+id, func(b *testing.B) {
			store := newLocalTracingStore(b)
			writer, err := EnableDocumentWriter(store, document.New(&observation.Metadata{Hostname: "node"}))
			require.NoError(b, err)
			b.Cleanup(DisableDocumentWriter)
			output := streamReceiver{writer: writer, outputs: registeredOutputs()}
			raw := json.RawMessage(`{"observed_timestamp":"2026-12-19T00:00:01Z","tracer_name":"fixture","tracer_data":{"seq":1234}}`)
			tracerStartedUnixNano := time.Now().UnixNano()
			req := &toolstream.Request[json.RawMessage]{SyncMode: toolstream.SyncModeSync, ToolName: "fixture", TaskID: id, Data: marshalTestOutput(b, tracerStartedUnixNano, raw)}
			b.ReportAllocs()
			for b.Loop() {
				if err := output.HandleStream(b.Context(), req); err != nil {
					b.Fatal(err)
				}
			}
			req.End, req.Commit, req.Data = true, true, nil
			require.NoError(b, output.HandleStream(b.Context(), req))
		})
	}
}

func TestSynchronousEventPreservesProducerMetadata(t *testing.T) {
	store := newLocalTracingStore(t)
	if _, err := EnableDocumentWriter(store, document.New(&observation.Metadata{Hostname: "node"})); err != nil {
		t.Fatal(err)
	}
	defer DisableDocumentWriter()
	events, unsubscribe := store.Subscribe()
	defer unsubscribe()
	socketPath := t.TempDir() + "/e.sock"
	server, err := toolstream.NewServer(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterStoreService(server, configuredWriter.Load()); err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    socketPath,
		ServiceName: tracingdomain.StoreServiceName,
		ToolName:    "fixture", SyncMode: toolstream.SyncModeSync,
		Version: "1",
		TaskID:  "call",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	observedTime, err := time.Parse(time.RFC3339Nano, "2026-12-19T00:00:00.123456789Z")
	if err != nil {
		t.Fatal(err)
	}
	observed := timeutil.Timestamp{Time: observedTime}
	ack, err := client.Commit(t.Context(), tracingdomain.Output[*WriteRequest]{TracerType: types.TracerRunTypeEvent, Sample: &WriteRequest{
		TaskID:            "untrusted",
		TracerName:        types.TracerNameSchedBlameExternal,
		ObservedTimestamp: observed,
		TracerData:        map[string]any{"runtime_ns": json.Number("9007199254740993")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	require.NoError(t, ack.Err())
	select {
	case saved := <-events:
		if saved.TaskID != "call" || saved.TracerRunType != types.TracerRunTypeEvent || saved.ObservedTimestamp == nil || !saved.ObservedTimestamp.Equal(observed.Time) {
			t.Fatalf("event metadata changed: %+v", saved.Document)
		}
		encoded, err := json.Marshal(saved.TracerData)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), "9007199254740993") {
			t.Fatalf("integer precision lost: %s", encoded)
		}
	case <-time.After(time.Second):
		t.Fatal("confirmed event was not published")
	}
}

// A peer may leave without End, including while another anonymous stream is active.
func TestSyncConnectionsConfirmEachEvent(t *testing.T) {
	store := newLocalTracingStore(t)
	events, unsubscribe := store.Subscribe()
	t.Cleanup(unsubscribe)
	writer, err := EnableDocumentWriter(store, document.New(&observation.Metadata{Hostname: "test"}))
	require.NoError(t, err)
	t.Cleanup(DisableDocumentWriter)
	socket := t.TempDir() + "/outputs.sock"
	server, err := toolstream.NewServer(socket)
	require.NoError(t, err)
	require.NoError(t, RegisterStoreService(server, writer))
	require.NoError(t, server.Start())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	next := func() *tracingstore.Document {
		t.Helper()
		select {
		case doc := <-events:
			return doc
		case <-time.After(time.Second):
			t.Fatal("receiver did not publish the confirmed document")
			return nil
		}
	}
	dial := func(id string, mode toolstream.SyncMode) *toolstream.Client {
		client, err := toolstream.NewClient(&toolstream.ClientOptions{
			SockPath: socket, ServiceName: tracingdomain.StoreServiceName, ToolName: "fixture", Version: "1", TaskID: id, SyncMode: mode,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		return client
	}
	sample := tracingdomain.Output[*WriteRequest]{TracerType: types.TracerRunTypeTracing, TracerStartedUnixNano: time.Now().UnixNano(), Sample: &WriteRequest{ObservedTimestamp: timeutil.Now(), TracerName: "fixture", TracerData: 1}}
	abandoned := dial("", toolstream.SyncModeSync)
	require.NoError(t, abandoned.Send(t.Context(), sample, toolstream.SendOptions{}))
	require.Empty(t, next().TaskID)
	for _, id := range []string{"", "api"} {
		peer := dial(id, toolstream.SyncModeSync)
		require.NoError(t, peer.Send(t.Context(), sample, toolstream.SendOptions{}))
		require.Equal(t, id, next().TaskID)
		ack, err := peer.Commit(t.Context(), sample)
		require.NoError(t, err)
		require.NoError(t, ack.Err())
		require.Equal(t, id, next().TaskID)
	}
	require.NoError(t, abandoned.Close())
	for _, mode := range []toolstream.SyncMode{0, 99, toolstream.SyncModeAsync} {
		client := dial("", mode)
		ack, err := client.Commit(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, toolstream.StatusFailed, ack.Status)
	}
	for _, tc := range []struct {
		output tracingdomain.Output[json.RawMessage]
		want   string
	}{
		{tracingdomain.Output[json.RawMessage]{Sample: json.RawMessage("{}")}, "invalid tracer type"},
		{tracingdomain.Output[json.RawMessage]{TracerType: types.TracerRunTypeTracing, Sample: json.RawMessage("{}")}, "execution start timestamp"},
		{tracingdomain.Output[json.RawMessage]{TracerType: sample.TracerType, TracerStartedUnixNano: sample.TracerStartedUnixNano, Sample: json.RawMessage("null")}, "native sample"},
	} {
		client := dial("", toolstream.SyncModeSync)
		ack, err := client.Commit(t.Context(), tc.output)
		require.NoError(t, err)
		require.Equal(t, toolstream.StatusFailed, ack.Status, tc.want)
		require.Equal(t, uint64(1), ack.FailedDataFrames)
	}
	bad := dial("", toolstream.SyncModeSync)
	require.NoError(t, bad.Send(t.Context(), tracingdomain.Output[string]{TracerType: sample.TracerType, TracerStartedUnixNano: sample.TracerStartedUnixNano, Sample: "invalid native sample"}, toolstream.SendOptions{}))
	ack, err := bad.Commit(t.Context(), sample)
	require.NoError(t, err)
	require.Equal(t, toolstream.StatusIncomplete, ack.Status)
	require.Equal(t, uint64(1), ack.FailedDataFrames)
	require.Equal(t, "", next().TaskID)
}
