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

func marshalTestMetadata(t testing.TB, tracerType string, startedUnixNano int64) []byte {
	t.Helper()
	encoded, err := json.Marshal(tracingdomain.StreamMetadata{
		TracerType:            tracerType,
		TracerStartedUnixNano: startedUnixNano,
	})
	require.NoError(t, err)
	return encoded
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
			req := &toolstream.Request[json.RawMessage]{
				ToolName: "fixture",
				TaskID:   id,
				SyncMode: toolstream.SyncModeSync,
				Metadata: marshalTestMetadata(t, types.TracerRunTypeTracing, tracerStartedUnixNano),
				Data:     &raw,
			}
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
	req := &toolstream.Request[json.RawMessage]{
		SyncMode: toolstream.SyncModeSync,
		ToolName: "fixture",
		End:      true,
		Metadata: marshalTestMetadata(t, types.TracerRunTypeTracing, time.Now().UnixNano()),
	}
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
		req := &toolstream.Request[json.RawMessage]{
			ToolName: "fixture",
			SyncMode: toolstream.SyncModeSync,
			Metadata: marshalTestMetadata(t, types.TracerRunTypeTracing, time.Now().UnixNano()),
			Data:     &raw,
		}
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
			req := &toolstream.Request[json.RawMessage]{
				SyncMode: toolstream.SyncModeSync,
				ToolName: "fixture",
				TaskID:   id,
				Metadata: marshalTestMetadata(b, types.TracerRunTypeTracing, tracerStartedUnixNano),
				Data:     &raw,
			}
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
		Version:  "1",
		TaskID:   "call",
		Metadata: marshalTestMetadata(t, types.TracerRunTypeEvent, 0),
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
	ack, err := client.Commit(t.Context(), &WriteRequest{
		TaskID:            "untrusted",
		TracerName:        types.TracerNameSchedBlameExternal,
		ObservedTimestamp: observed,
		TracerData:        map[string]any{"runtime_ns": json.Number("9007199254740993")},
	})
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
	metadata := marshalTestMetadata(t, types.TracerRunTypeTracing, time.Now().UnixNano())
	dial := func(id string, mode toolstream.SyncMode, metadata []byte) *toolstream.Client {
		client, err := toolstream.NewClient(&toolstream.ClientOptions{
			SockPath:    socket,
			ServiceName: tracingdomain.StoreServiceName,
			ToolName:    "fixture",
			Version:     "1",
			TaskID:      id,
			SyncMode:    mode,
			Metadata:    metadata,
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, client.Close()) })
		return client
	}
	sample := &WriteRequest{
		ObservedTimestamp: timeutil.Now(),
		TracerName:        "fixture",
		TracerData:        1,
	}
	abandoned := dial("", toolstream.SyncModeSync, metadata)
	require.NoError(t, abandoned.Send(t.Context(), sample, toolstream.SendOptions{}))
	require.Empty(t, next().TaskID)
	for _, id := range []string{"", "api"} {
		peer := dial(id, toolstream.SyncModeSync, metadata)
		require.NoError(t, peer.Send(t.Context(), sample, toolstream.SendOptions{}))
		require.Equal(t, id, next().TaskID)
		ack, err := peer.Commit(t.Context(), sample)
		require.NoError(t, err)
		require.NoError(t, ack.Err())
		require.Equal(t, id, next().TaskID)
	}
	require.NoError(t, abandoned.Close())
	for _, mode := range []toolstream.SyncMode{0, 99, toolstream.SyncModeAsync} {
		client := dial("", mode, metadata)
		ack, err := client.Commit(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, toolstream.StatusFailed, ack.Status)
	}
	for _, payload := range []json.RawMessage{json.RawMessage("null"), json.RawMessage(`"invalid native sample"`)} {
		client := dial("", toolstream.SyncModeSync, metadata)
		ack, err := client.Commit(t.Context(), payload)
		require.NoError(t, err)
		require.Equal(t, toolstream.StatusFailed, ack.Status)
		require.Equal(t, uint64(1), ack.FailedDataFrames)
	}

	for _, invalid := range [][]byte{nil, []byte(`{"tracer_type":"tracing"}`)} {
		for _, payload := range []any{nil, sample} {
			client := dial("", toolstream.SyncModeSync, invalid)
			ack, err := client.Commit(t.Context(), payload)
			require.NoError(t, err)
			require.Equal(t, toolstream.StatusFailed, ack.Status)
			var failed uint64
			if payload != nil {
				failed = 1
			}
			require.Equal(t, failed, ack.FailedDataFrames)
		}
	}
	bad := dial("", toolstream.SyncModeSync, metadata)
	require.NoError(t, bad.Send(t.Context(), "invalid native sample", toolstream.SendOptions{}))
	ack, err := bad.Commit(t.Context(), sample)
	require.NoError(t, err)
	require.Equal(t, toolstream.StatusIncomplete, ack.Status)
	require.Equal(t, uint64(1), ack.FailedDataFrames)
	require.Equal(t, "", next().TaskID)
}

func TestStreamMetadataValidatedBeforeConversion(t *testing.T) {
	for _, test := range []struct {
		name     string
		metadata string
		want     string
	}{
		{
			name: "missing",
			want: "decode tracing stream metadata",
		},
		{
			name:     "null",
			metadata: "null",
			want:     "invalid tracer type",
		},
		{
			name:     "malformed",
			metadata: "{",
			want:     "decode tracing stream metadata",
		},
		{
			name:     "array",
			metadata: "[]",
			want:     "decode tracing stream metadata",
		},
		{
			name:     "unknown classification",
			metadata: `{"tracer_type":"profiling"}`,
			want:     "invalid tracer type",
		},
		{
			name:     "event with start",
			metadata: `{"tracer_type":"event","started_unix_nano":1}`,
			want:     "event stream cannot carry",
		},
		{
			name:     "tracing without start",
			metadata: `{"tracer_type":"tracing"}`,
			want:     "positive execution start timestamp",
		},
		{
			name:     "automatic negative start",
			metadata: `{"tracer_type":"autotracing","started_unix_nano":-1}`,
			want:     "positive execution start timestamp",
		},
		{
			name:     "invalid start type",
			metadata: `{"tracer_type":"tracing","started_unix_nano":"1"}`,
			want:     "decode tracing stream metadata",
		},
	} {
		for _, frame := range []string{"filtered sample", "end", "empty commit"} {
			t.Run(test.name+"/"+frame, func(t *testing.T) {
				called := false
				r := streamReceiver{outputs: map[string]prepareOutput{
					"fixture": func(req *toolstream.Request[json.RawMessage]) (PreparedOutput, error) {
						return decodeOutput(req, func(_ OutputMeta, _ *WriteRequest) (PreparedOutput, error) {
							called = true
							return PreparedOutput{}, nil
						})
					},
				}}
				req := &toolstream.Request[json.RawMessage]{
					ToolName: "fixture",
					SyncMode: toolstream.SyncModeAsync,
					Metadata: []byte(test.metadata),
				}
				switch frame {
				case "filtered sample":
					raw := json.RawMessage(`{}`)
					req.Data = &raw
				case "end":
					req.End = true
				case "empty commit":
					req.End, req.Commit, req.SyncMode = true, true, toolstream.SyncModeSync
				}
				require.ErrorContains(t, r.HandleStream(t.Context(), req), test.want)
				require.False(t, called, "invalid metadata reached the business converter")
			})
		}
	}
}

func TestRawStreamPreservesNativeSample(t *testing.T) {
	store := newLocalTracingStore(t)
	events, unsubscribe := store.Subscribe()
	t.Cleanup(unsubscribe)
	r := streamReceiver{writer: &DocumentWriter{
		store:     store,
		documents: document.New(&observation.Metadata{Hostname: "node"}),
	}}
	raw := json.RawMessage(`{"observed_timestamp":"2026-12-19T00:00:01Z","value":9007199254740993}`)
	started := time.Now().UnixNano()
	req := &toolstream.Request[json.RawMessage]{
		ToolName: "unregistered-tool",
		SyncMode: toolstream.SyncModeSync,
		Metadata: marshalTestMetadata(t, types.TracerRunTypeTracing, started),
		Data:     &raw,
		End:      true,
		Commit:   true,
	}
	prepared, err := r.prepare(req)
	require.NoError(t, err)
	payload, ok := prepared.Event.TracerData.(json.RawMessage)
	require.True(t, ok)
	require.Equal(t, raw, payload)
	require.Same(t, &raw[0], &payload[0], "raw conversion must reuse the request payload")

	require.NoError(t, r.HandleStream(t.Context(), req))
	select {
	case doc := <-events:
		require.Empty(t, doc.TaskID)
		require.Equal(t, req.ToolName, doc.TracerName)
		require.Equal(t, started, doc.StartedTimestamp.UnixNano())
		require.Equal(t, "2026-12-19T00:00:01Z", doc.ObservedTimestamp.Format(time.RFC3339Nano))
		encoded, err := json.Marshal(doc.TracerData)
		require.NoError(t, err)
		require.Equal(t, string(raw), string(encoded))
	default:
		t.Fatal("raw sample was not published")
	}
}
