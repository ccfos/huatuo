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

package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/watch"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

type testBackend struct {
	query       driver.Query
	saved       []driver.Record
	saveContext context.Context
	saveOptions driver.SaveOptions
	saveErr     error
}

func (*testBackend) Init(context.Context, string, []driver.Index) error { return nil }

func (b *testBackend) Save(
	ctx context.Context,
	record driver.Record,
	options driver.SaveOptions,
) error {
	b.saved = append(b.saved, record)
	b.saveContext = ctx
	b.saveOptions = options
	return b.saveErr
}

func TestStoreSaveSyncConfirmsEveryBackendBeforePublishing(t *testing.T) {
	store := &Store{hub: watch.NewHub[*Document]()}
	first, second := &testBackend{saveErr: driver.ErrAccessDenied}, &testBackend{}
	for _, backend := range []*testBackend{first, second} {
		persistence, err := storage.NewStore(t.Context(), "memory", backend, Collection, mapper{})
		if err != nil {
			t.Fatal(err)
		}
		store.backends = append(store.backends, persistence)
	}
	events, cancel := store.Subscribe()
	defer cancel()
	observed := timeutil.Now()
	doc := &Document{Document: types.Document{TracerTaskID: "d0000000000000000010", TracerID: "d0000000000000000010", TracerRunType: types.TracerRunTypeEvent, ObservedTimestamp: &observed}, TracerData: 1}
	if err := store.SaveSync(t.Context(), doc); !errors.Is(err, driver.ErrAccessDenied) {
		t.Fatalf("SaveSync() error = %v, want access denied", err)
	}
	for _, backend := range []*testBackend{first, second} {
		if len(backend.saved) != 1 || !backend.saveOptions.WaitForVisibility || backend.saveContext != t.Context() {
			t.Fatalf("unexpected backend call: count=%d options=%+v", len(backend.saved), backend.saveOptions)
		}
	}
	select {
	case <-events:
		t.Fatal("partially confirmed document was published")
	default:
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if err := store.SaveSync(ctx, doc); !errors.Is(err, context.Canceled) || len(first.saved) != 1 || len(second.saved) != 1 {
		t.Fatalf("canceled SaveSync reached persistence: error=%v", err)
	}
	first.saveErr = nil
	if err := store.SaveSync(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-events:
		if got != doc || got.UploadedTimestamp.IsZero() {
			t.Fatalf("invalid confirmed document: %+v", got)
		}
	default:
		t.Fatal("confirmed document was not published")
	}
}

func TestStoreSaveSyncDocumentSize(t *testing.T) {
	backend := &testBackend{}
	persistence, err := storage.NewStore(t.Context(), "memory", backend, Collection, mapper{})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{backends: []*storage.Store[*Document]{persistence}, hub: watch.NewHub[*Document]()}
	now := timeutil.Now()
	doc := &Document{Document: types.Document{
		TracerTaskID: "d0000000000000000030",
		TracerID:     "d0000000000000000030", TracerRunType: types.TracerRunTypeEvent, ObservedTimestamp: &now, UploadedTimestamp: now,
	}, TracerData: ""}
	base, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	padding := strings.Repeat("x", types.MaxDocumentBytes-len(base)+1)
	doc.TracerData = padding
	if err := store.SaveSync(t.Context(), doc); err == nil || !strings.Contains(err.Error(), "tracing document exceeds") || len(backend.saved) != 0 {
		t.Fatalf("oversized document: writes=%d error=%v", len(backend.saved), err)
	}
	doc.TracerData = padding[:len(padding)-1]
	if err := store.SaveSync(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	if len(backend.saved) != 1 || len(backend.saved[0].Data) != types.MaxDocumentBytes {
		t.Fatal("document at the byte limit was not persisted at its validated size")
	}
}

func TestStoreSaveContextPropagatesContext(t *testing.T) {
	backend := &testBackend{}
	persistence, err := storage.NewStore[*Document](
		t.Context(),
		"memory",
		backend,
		Collection,
		mapper{},
	)
	if err != nil {
		t.Fatalf("storage.NewStore() error = %v", err)
	}
	store := &Store{
		backends: []*storage.Store[*Document]{persistence},
		hub:      watch.NewHub[*Document](),
	}
	type contextKey struct{}
	ctx := context.WithValue(t.Context(), contextKey{}, "value")
	observedTimestamp := time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC)
	document := &Document{
		Document: types.Document{
			Metadata:          observation.Metadata{Hostname: "node-1"},
			TracerTaskID:      "d0000000000000000020",
			TracerID:          "d0000000000000000020",
			TracerName:        types.TracerNameDropwatch,
			TracerRunType:     types.TracerRunTypeEvent,
			ObservedTimestamp: &timeutil.Timestamp{Time: observedTimestamp},
		},
		TracerData: map[string]any{"value": float64(1)},
	}

	if err := store.SaveContext(ctx, document); err != nil {
		t.Fatalf("Store.SaveContext() error = %v", err)
	}
	if backend.saveContext != ctx {
		t.Fatal("storage backend did not receive the caller context")
	}
}

func (*testBackend) Get(context.Context, string) (driver.Record, error) {
	return driver.Record{}, driver.ErrNotFound
}

func (*testBackend) Delete(context.Context, string) error { return nil }

func (*testBackend) DeleteByQuery(context.Context, driver.DeleteQuery) (int64, error) {
	return 0, nil
}

func (b *testBackend) Query(_ context.Context, q driver.Query, _ func([]driver.Record) error) error {
	b.query = q
	return nil
}

func (*testBackend) Count(context.Context, driver.Query) (int64, error) { return 0, nil }

func (*testBackend) Values(context.Context, string, driver.Query, int) ([]string, error) {
	return nil, nil
}

func (*testBackend) Close(context.Context) error { return nil }

func TestStoreSavesAndPublishesTracingDocument(t *testing.T) {
	backend := &testBackend{}
	persistence, err := storage.NewStore[*Document](
		t.Context(),
		"memory",
		backend,
		Collection,
		mapper{},
	)
	if err != nil {
		t.Fatalf("storage.NewStore() error = %v", err)
	}
	store := &Store{
		backends: []*storage.Store[*Document]{persistence},
		hub:      watch.NewHub[*Document](),
	}
	documents, cancel := store.Subscribe()
	defer cancel()
	observedTimestamp := time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC)
	document := &Document{
		Document: types.Document{
			Metadata:          observation.Metadata{Hostname: "node-1"},
			TracerTaskID:      "d0000000000000000020",
			TracerID:          "d0000000000000000020",
			TracerName:        types.TracerNameDropwatch,
			TracerRunType:     types.TracerRunTypeEvent,
			ObservedTimestamp: &timeutil.Timestamp{Time: observedTimestamp},
		},
		TracerData: map[string]any{"value": float64(1)},
	}

	if err := store.Save(document); err != nil {
		t.Fatalf("Store.Save() error = %v", err)
	}
	if len(backend.saved) != 1 {
		t.Fatalf("backend saves = %d, want 1", len(backend.saved))
	}
	if document.UploadedTimestamp.IsZero() {
		t.Fatal("document uploaded timestamp is zero")
	}
	select {
	case got := <-documents:
		if got != document {
			t.Fatalf("subscriber document = %p, want %p", got, document)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not receive tracing document")
	}
}

func TestStoreRejectsInvalidDocumentBeforePersistence(t *testing.T) {
	backend := &testBackend{}
	persistence, err := storage.NewStore[*Document](
		t.Context(),
		"memory",
		backend,
		Collection,
		mapper{},
	)
	if err != nil {
		t.Fatalf("storage.NewStore() error = %v", err)
	}
	store := &Store{
		backends: []*storage.Store[*Document]{persistence},
		hub:      watch.NewHub[*Document](),
	}

	sentinel := timeutil.Timestamp{Time: time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC)}
	document := &Document{Document: types.Document{
		UploadedTimestamp: sentinel,
		TracerRunType:     "unsupported",
	}}
	if err := store.Save(document); err == nil {
		t.Fatal("Store.Save() error = nil, want invalid document error")
	}
	if document.UploadedTimestamp != sentinel {
		t.Fatalf("invalid document uploaded timestamp = %v, want unchanged %v",
			document.UploadedTimestamp, sentinel)
	}
	document = &Document{Document: types.Document{
		TracerID:          "profiling-publication:task",
		TracerTaskID:      "d0000000000000000010",
		TracerRunType:     types.TracerRunTypeTracing,
		StartedTimestamp:  &sentinel,
		ObservedTimestamp: &sentinel,
	}, TracerData: 1}
	for _, save := range []func(context.Context, *Document) error{store.SaveContext, store.SaveSync} {
		if err := save(t.Context(), document); err == nil || !strings.Contains(err.Error(), "tracer_id:") {
			t.Fatalf("save with reserved tracer_id: %v", err)
		}
	}
	if len(backend.saved) != 0 {
		t.Fatalf("backend saves = %d, want 0", len(backend.saved))
	}
}

func TestMapperKeepsCommonFieldsFlat(t *testing.T) {
	observedTimestamp := time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC)
	document := &Document{
		Document: types.Document{
			Metadata:          observation.Metadata{Hostname: "node-1"},
			TracerTaskID:      "d0000000000000000020",
			TracerID:          "d0000000000000000020",
			TracerName:        types.TracerNameDropwatch,
			TracerRunType:     types.TracerRunTypeEvent,
			UploadedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 8, 28, 2, 0, 1, 0, time.UTC)},
			ObservedTimestamp: &timeutil.Timestamp{Time: observedTimestamp},
		},
		TracerData: map[string]any{"kind": "drop"},
	}
	encoded, err := (mapper{}).Encode(document)
	if err != nil {
		t.Fatalf("Mapper.Encode() error = %v", err)
	}
	decoded, err := (mapper{}).Decode(driver.Record{Data: encoded})
	if err != nil {
		t.Fatalf("Mapper.Decode() error = %v", err)
	}
	if decoded.Hostname != "node-1" || decoded.TracerID != "d0000000000000000020" {
		t.Fatalf("decoded document = %+v", decoded)
	}
}

func TestMapperKernelObservationRoundTrip(t *testing.T) {
	observed := time.Date(2026, 9, 15, 2, 0, 1, 0, time.UTC)
	kernel := observed.Add(-time.Second)
	for _, available := range []bool{false, true} {
		name := "without kernel timestamp"
		if available {
			name = "kernel observation present"
		}
		t.Run(name, func(t *testing.T) {
			doc := &Document{
				Document: types.Document{
					TracerTaskID:      "d0000000000000000050",
					TracerID:          "d0000000000000000050",
					TracerName:        types.TracerNameDropwatch,
					TracerRunType:     types.TracerRunTypeEvent,
					ObservedTimestamp: &timeutil.Timestamp{Time: observed},
					UploadedTimestamp: timeutil.Timestamp{Time: observed.Add(time.Second)},
				},
				TracerData: json.RawMessage(`{}`),
			}
			if available {
				doc.KernelObservedTimestamp = &timeutil.Timestamp{Time: kernel}
			}
			m := mapper{}
			data, err := m.Encode(doc)
			if err != nil {
				t.Fatal(err)
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			_, present := raw[types.DocumentFieldKernelObservedTimestamp]
			if present != available {
				t.Fatalf("kernel timestamp presence = %v", present)
			}
			fields, err := m.Fields(doc)
			if err != nil {
				t.Fatal(err)
			}
			_, indexed := fields[types.DocumentFieldKernelObservedTimestamp]
			if indexed != available {
				t.Fatalf("kernel index presence = %v", indexed)
			}
			got, err := m.Decode(driver.Record{Data: data})
			if err != nil {
				t.Fatal(err)
			}
			if !got.ObservedTimestamp.Equal(observed) {
				t.Fatal("userspace timestamp changed")
			}
			if available {
				if got.KernelObservedTimestamp == nil || !got.KernelObservedTimestamp.Equal(kernel) {
					t.Fatalf("kernel timestamp = %v", got.KernelObservedTimestamp)
				}
			} else if got.KernelObservedTimestamp != nil {
				t.Fatal("legacy document gained a kernel timestamp")
			}
		})
	}
}

func TestMapperPublicMetadataMatchesJSON(t *testing.T) {
	observed := timeutil.Now()
	document := &Document{Document: types.Document{
		UploadedTimestamp: observed,
		ObservedTimestamp: &observed,
		TracerRunType:     types.TracerRunTypeEvent,
	}}
	document.Metadata = observation.Metadata{
		Region:             "region-a",
		Hostname:           "node-a",
		ContainerID:        "container-a",
		ContainerName:      "worker",
		ContainerHostname:  "worker-pod",
		ContainerNamespace: "production",
		ContainerType:      "normal",
		ContainerQoS:       "burstable",
	}
	fields, err := (mapper{}).Fields(document)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := (mapper{}).Encode(document)
	if err != nil {
		t.Fatal(err)
	}
	var jsonFields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &jsonFields); err != nil {
		t.Fatal(err)
	}
	indexes := make(map[string]bool)
	for _, index := range (mapper{}).Indexes() {
		indexes[index.Field] = true
	}
	for _, key := range []string{"region", "hostname", "container_id", "container_name", "container_hostname", "container_namespace", "container_type", "container_qos"} {
		var value string
		if err := json.Unmarshal(jsonFields[key], &value); err != nil {
			t.Fatalf("JSON field %q: %v", key, err)
		}
		if fields[key] != value {
			t.Fatalf("mapper %s = %v, JSON = %q", key, fields[key], value)
		}
		if !indexes[key] {
			t.Fatalf("metadata field %q has no index declaration", key)
		}
	}
}

func TestMapperOmitsMissingContainerMetadata(t *testing.T) {
	tests := []struct {
		name     string
		metadata observation.Metadata
	}{
		{
			name: "host",
			metadata: observation.Metadata{
				Region:   "region-a",
				Hostname: "node-a",
			},
		},
		{
			name: "container with missing attributes",
			metadata: observation.Metadata{
				Region:      "region-a",
				Hostname:    "node-a",
				ContainerID: "container-a",
			},
		},
	}
	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			observed := timeutil.Timestamp{Time: time.Unix(1_700_000_000, 0).UTC()}
			document := &Document{Document: types.Document{
				UploadedTimestamp: observed,
				ObservedTimestamp: &observed,
				TracerRunType:     types.TracerRunTypeEvent,
			}}
			document.Metadata = tests[i].metadata
			fields, err := (mapper{}).Fields(document)
			if err != nil {
				t.Fatal(err)
			}

			encoded, err := (mapper{}).Encode(document)
			if err != nil {
				t.Fatal(err)
			}

			var jsonFields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &jsonFields); err != nil {
				t.Fatal(err)
			}

			for _, key := range []string{"container_id", "container_name", "container_hostname", "container_namespace", "container_type", "container_qos"} {
				_, fieldPresent := fields[key]
				_, jsonPresent := jsonFields[key]
				if fieldPresent != jsonPresent {
					t.Fatalf("metadata %s presence: mapper=%t JSON=%t", key, fieldPresent, jsonPresent)
				}
			}
		})
	}
}

func TestTracingQueryTimeAndTypeIsolation(t *testing.T) {
	start := time.Unix(100, 0).UTC()
	for _, tc := range []struct{ name, runType, timestamp string }{
		{"event", types.TracerRunTypeEvent, types.DocumentFieldObservedTimestamp},
		{"automatic tracing", types.TracerRunTypeAutotracing, types.DocumentFieldStartedTimestamp},
		{"CLI tracing", types.TracerRunTypeTracing, types.DocumentFieldObservedTimestamp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, err := buildSearchQuery(&Filter{
				Regions:  []string{"east"},
				Hostname: "node-a",
				Window: observation.TimeRange{
					Start: start,
					End:   start.Add(time.Second),
				},
				TracerRunType: tc.runType,
				TracerIDs:     []string{"trace-a"},
				TracerTaskIDs: []string{"task-a"},
				Limit:         2,
				Offset:        3,
			})
			if err != nil {
				t.Fatal(err)
			}
			if query.Limit != 2 || query.Offset != 3 || query.Sorts[0].Field != tc.timestamp {
				t.Fatalf("query=%+v", query)
			}
			predicates := map[string]driver.Op{}
			for _, filter := range query.Filters {
				if filter.Field == types.DocumentFieldUploadedTimestamp {
					t.Fatal("upload time used for observation query")
				}
				predicates[filter.Field] = filter.Op
			}
			if predicates[tc.timestamp] != driver.OpLt || predicates[types.DocumentFieldTracerType+".keyword"] != driver.OpEq || predicates[observation.FieldRegion+".keyword"] != driver.OpIn || predicates[types.DocumentFieldTracerTaskID+".keyword"] != driver.OpIn {
				t.Fatalf("predicates=%v", predicates)
			}
		})
	}
	if _, err := buildSearchQuery(&Filter{
		Regions: []string{"east"},
		Window: observation.TimeRange{
			Start: start,
			End:   start.Add(time.Second),
		},
		TracerRunType: types.TracerRunTypeProfiling,
		Limit:         1,
	}); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatalf("unsupported record type=%v", err)
	}
}

func TestStoredTracingPayloadPreservesLargeIntegers(t *testing.T) {
	raw := []byte(`{"uploaded_timestamp":"2026-11-01T00:00:01Z","observed_timestamp":"2026-11-01T00:00:00Z","tracer_type":"event","tracer_id":"d0000000000000000010","tracer_task_id":"d0000000000000000010","tracer_name":"blk_device_health","tracer_data":{"type":"block_error","sector":18446744073709551615,"future_field":{"counter":18446744073709551615}}}`)
	document, err := (mapper{}).Decode(driver.Record{Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(document.TracerData)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"sector":18446744073709551615`) || !strings.Contains(string(encoded), `"future_field":{"counter":18446744073709551615}`) {
		t.Fatalf("payload integer or forward-compatible fields changed: %s", encoded)
	}
	for _, tc := range []struct {
		name    string
		tracer  string
		payload string
		wantErr bool
	}{
		{
			name:    "dropwatch",
			tracer:  types.TracerNameDropwatch,
			payload: `{"pid":123}`,
		},
		{
			name:    "tcp retransmit",
			tracer:  types.TracerNameTCPRetransmit,
			payload: `{"tcp_sport":443}`,
		},
		{
			name:    "io tracing",
			tracer:  types.TracerNameIOTracing,
			payload: `{"process_file_io_stats":[],"io_schedule_timeout_stacks":[]}`,
		},
		{
			name:    "unknown tracer",
			tracer:  "future_tracer",
			payload: `{"future_field":true}`,
		},
		{
			name:    "integer beyond uint64",
			tracer:  types.TracerNameBlkDeviceHealth,
			payload: `{"sector":18446744073709551616}`,
		},
		{
			name:    "producer field types",
			tracer:  types.TracerNameBlkDeviceHealth,
			payload: `{"sector":"123"}`,
		},
		{
			name:    "array",
			tracer:  "future_tracer",
			payload: `[1,{"counter":18446744073709551615}]`,
		},
		{
			name:    "boolean",
			tracer:  "future_tracer",
			payload: `false`,
		},
		{
			name:    "number",
			tracer:  "future_tracer",
			payload: `18446744073709551615`,
		},
		{
			name:    "string",
			tracer:  "future_tracer",
			payload: `"value"`,
		},
		{
			name:    "null",
			tracer:  types.TracerNameBlkDeviceHealth,
			payload: `null`,
			wantErr: true,
		},
		{
			name:    "whitespace null",
			tracer:  types.TracerNameBlkDeviceHealth,
			payload: ` null `,
			wantErr: true,
		},
		{
			name:    "missing payload",
			tracer:  types.TracerNameBlkDeviceHealth,
			wantErr: true,
		},
		{
			name:    "invalid JSON",
			tracer:  types.TracerNameBlkDeviceHealth,
			payload: `{`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded := `{"uploaded_timestamp":"2026-11-01T00:00:01Z",` +
				`"observed_timestamp":"2026-11-01T00:00:00Z",` +
				`"tracer_id":"d0000000000000000020","tracer_task_id":"d0000000000000000020","tracer_type":"event","tracer_name":"` + tc.tracer + `"`
			if tc.payload != "" {
				encoded += `,"tracer_data":` + tc.payload
			}
			encoded += `}`
			doc, err := (mapper{}).Decode(driver.Record{Data: []byte(encoded)})
			if (err != nil) != tc.wantErr {
				t.Fatalf("decode %s error=%v", tc.tracer, err)
			}
			if tc.wantErr {
				return
			}

			payload, ok := doc.TracerData.(json.RawMessage)
			if !ok || string(payload) != tc.payload {
				t.Fatalf("stored JSON changed: %s", payload)
			}
		})
	}
}

func TestStoredObservationDefinitions(t *testing.T) {
	for _, definition := range tracing.ObservationDefinitions() {
		t.Run(definition.RunType+"/"+definition.Name, func(t *testing.T) {
			const payload = `{"counter":18446744073709551615,"future_field":{"value":true}}`
			const timestamp = "2026-11-01T00:00:00Z"
			timeField, err := TimestampField(definition.RunType)
			if err != nil {
				t.Fatal(err)
			}
			encoded := `{"tracer_task_id":"d0000000000000000010","tracer_id":"d0000000000000000010","uploaded_timestamp":"` + timestamp +
				`","` + timeField + `":"` + timestamp +
				`","tracer_type":"` + definition.RunType +
				`","tracer_name":"` + definition.Name + `","tracer_data":` + payload + `}`
			document, err := (mapper{}).Decode(driver.Record{Data: []byte(encoded)})
			if err != nil {
				t.Fatal(err)
			}

			data, err := json.Marshal(document.TracerData)
			if err != nil {
				t.Fatal(err)
			}

			if string(data) != payload {
				t.Fatalf("stored JSON changed: %s", data)
			}
			if document.TracerName != definition.Name || document.TracerRunType != definition.RunType {
				t.Fatalf("observation identity changed: %+v", document)
			}
		})
	}
}

func TestRawPageFiltersTaskAndTypeBeforePagination(t *testing.T) {
	backend := &testBackend{}
	persistence, err := storage.NewStore[*Document](t.Context(), "memory", backend, Collection, mapper{})
	if err != nil {
		t.Fatal(err)
	}
	store := Store{queryStore: persistence}
	more, err := store.SearchTask(t.Context(), "shared", 2, 1, 2, func([]*Document) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []driver.Filter{
		{Field: "tracer_type.keyword", Op: driver.OpEq, Value: "tracing"},
		{Field: "tracer_task_id.keyword", Op: driver.OpEq, Value: "shared"},
	}
	sorts := []driver.Sort{
		{Field: types.DocumentFieldUploadedTimestamp, Desc: true, UnmappedType: "date"},
		{Field: types.DocumentFieldTracerID + ".keyword", UnmappedType: "keyword"},
	}
	if more || !reflect.DeepEqual(backend.query.Filters, want) || !reflect.DeepEqual(backend.query.Sorts, sorts) ||
		backend.query.Offset != 1 || backend.query.Limit != 3 || backend.query.BatchSize != 2 {
		t.Fatalf("unexpected result query: %+v", backend.query)
	}
}

type nullPayload struct{}

func (nullPayload) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

type singleUsePayload struct{ encoded bool }

func (p *singleUsePayload) MarshalJSON() ([]byte, error) {
	if p.encoded {
		return nil, errors.New("payload encoded twice")
	}
	p.encoded = true
	return []byte("17"), nil
}

func TestTracerDataWriteAndRead(t *testing.T) {
	backend := &testBackend{}
	persistence, err := storage.NewStore(t.Context(), "memory", backend, Collection, mapper{})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{backends: []*storage.Store[*Document]{persistence}, hub: watch.NewHub[*Document]()}
	events, cancel := store.Subscribe()
	defer cancel()
	now := timeutil.Now()
	for _, save := range []func(context.Context, *Document) error{store.SaveSync, store.SaveContext} {
		for _, tc := range []struct {
			value any
			want  string
		}{
			{nil, ""},
			{(*int)(nil), ""},
			{nullPayload{}, ""},
			{&singleUsePayload{}, "17"},
			{json.RawMessage(" null "), ""},
			{json.RawMessage("bad"), ""},
			{map[string]int{}, "{}"},
			{[]string{}, "[]"},
			{false, "false"},
			{0, "0"},
		} {
			doc := &Document{Document: types.Document{TracerTaskID: "d0000000000000000010", TracerID: "d0000000000000000010", TracerName: "test", TracerRunType: types.TracerRunTypeEvent, ObservedTimestamp: &now}, TracerData: tc.value}
			before := len(backend.saved)
			err := save(t.Context(), doc)
			if tc.want == "" {
				if err == nil || len(backend.saved) != before {
					t.Fatalf("accepted payload %T: %v", tc.value, err)
				}
				select {
				case <-events:
					t.Fatal("published invalid payload")
				default:
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			saved, err := (mapper{}).Decode(backend.saved[before])
			if err != nil || string(saved.TracerData.(json.RawMessage)) != tc.want {
				t.Fatalf("payload %T: decoded=%v err=%v", tc.value, saved, err)
			}
			select {
			case got := <-events:
				if got != doc {
					t.Fatal("subscriber lost original document")
				}
			default:
				t.Fatal("missing notification")
			}
		}
	}
}

func BenchmarkSaveTracingPayload(b *testing.B) {
	for _, size := range []int{128, 64 << 10} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			backend := &testBackend{}
			persistence, err := storage.NewStore(b.Context(), "memory", backend, Collection, mapper{})
			if err != nil {
				b.Fatal(err)
			}
			s := &Store{backends: []*storage.Store[*Document]{persistence}, hub: watch.NewHub[*Document]()}
			now := timeutil.Now()
			doc := &Document{Document: types.Document{
				TracerTaskID: "d0000000000000000040",
				TracerID:     "d0000000000000000040", TracerName: "fixture",
				TracerRunType: types.TracerRunTypeEvent, ObservedTimestamp: &now,
			}, TracerData: strings.Repeat("x", size)}
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				if err := s.SaveSync(b.Context(), doc); err != nil {
					b.Fatal(err)
				}
				backend.saved = backend.saved[:0]
			}
		})
	}
}
