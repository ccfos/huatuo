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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"

	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestStoreSaveSyncUsesVisibilityBarrier(t *testing.T) {
	store, backend := newTestStore(t)

	if err := store.SaveSync(t.Context(), validDocument()); err != nil {
		t.Fatalf("Store.SaveSync() error = %v", err)
	}
	if backend.asyncSaves != 0 {
		t.Fatalf("asynchronous saves = %d, want 0", backend.asyncSaves)
	}
	if backend.syncSaves != 1 {
		t.Fatalf("synchronous saves = %d, want 1", backend.syncSaves)
	}
}

func TestStoreSaveSyncRejectsIncompleteDocument(t *testing.T) {
	store, backend := newTestStore(t)

	if err := store.SaveSync(t.Context(), &Document{}); err == nil {
		t.Fatal("Store.SaveSync() error = nil, want validation error")
	}
	if backend.asyncSaves != 0 {
		t.Fatalf("asynchronous saves = %d, want 0", backend.asyncSaves)
	}
	if backend.syncSaves != 0 {
		t.Fatalf("synchronous saves = %d, want 0", backend.syncSaves)
	}
}

func TestProfilingWindowValidation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tracerID     string
		tracerType   string
		omitStarted  bool
		omitObserved bool
		wantError    string
	}{
		{name: "publication marker ID", tracerType: types.TracerRunTypeProfiling, tracerID: markerID("task"), wantError: "tracer_id:"},
		{name: "autotracing without observation", tracerType: types.TracerRunTypeAutotracing, omitObserved: true, wantError: "tracer_type"},
		{name: "event without start", tracerType: types.TracerRunTypeEvent, omitStarted: true, wantError: "tracer_type"},
		{name: "tracing with both timestamps", tracerType: types.TracerRunTypeTracing, wantError: "tracer_type"},
		{name: "profiling without start", tracerType: types.TracerRunTypeProfiling, omitStarted: true, wantError: "started timestamp"},
		{name: "profiling without observation", tracerType: types.TracerRunTypeProfiling, omitObserved: true, wantError: "observed timestamp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, backend := newTestStore(t)
			doc := validDocument()
			doc.UploadedTimestamp = timeutil.Now()
			doc.TracerRunType = tc.tracerType
			if tc.tracerID != "" {
				doc.TracerID = tc.tracerID
			}
			if tc.omitStarted {
				doc.StartedTimestamp = nil
			}
			if tc.omitObserved {
				doc.ObservedTimestamp = nil
			}
			if err := s.SaveSync(t.Context(), doc); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("SaveSync() error = %v, want %q", err, tc.wantError)
			}
			if backend.syncSaves != 0 || backend.asyncSaves != 0 {
				t.Fatal("invalid profiling window reached the storage backend")
			}
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := (mapper{}).Decode(driver.Record{Data: data}); err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Decode() error = %v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestStoreSaveSyncKeepsFirstWindow(t *testing.T) {
	backend := &memoryBackend{}
	persistence, err := storage.NewStore[*Document](t.Context(), "memory", backend, Collection, mapper{})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{store: persistence}
	first := validDocument()
	if err := store.SaveSync(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	original := backend.records[first.TracerID]
	uploaded := first.UploadedTimestamp
	if len(original.Data) == 0 || uploaded.IsZero() {
		t.Fatal("first save did not persist the window and assign its upload time")
	}

	changed, foreign, next := validDocument(), validDocument(), validDocument()
	changed.ProfileData.Profile.Sample = []*profilev1.Sample{{Value: []int64{9}}}
	foreign.TracerTaskID = "d0000000000000000030"
	next.TracerID = "d0000000000000000040"
	for _, window := range []*Document{first, changed, foreign, next} {
		if err := store.SaveSync(t.Context(), window); err != nil {
			t.Fatal(err)
		}
	}

	if !bytes.Equal(backend.records[first.TracerID].Data, original.Data) || first.UploadedTimestamp != uploaded {
		t.Fatal("duplicate save changed the original window or its upload time")
	}
	if _, ok := backend.records[next.TracerID]; !ok || len(backend.records) != 2 {
		t.Fatalf("expected both distinct windows, got %v", backend.records)
	}
	backend.visibilitySaveErr = errors.New("write unavailable")
	if err := store.SaveSync(t.Context(), next); !errors.Is(err, backend.visibilitySaveErr) {
		t.Fatalf("SaveSync() error = %v, want write failure", err)
	}
	if backend.visibilitySaves != 6 || backend.reads != 0 {
		t.Fatalf("got %d visibility writes and %d reads, want 6 writes and 0 reads", backend.visibilitySaves, backend.reads)
	}
}

func TestMapperDecodeRejectsIncompleteDocument(t *testing.T) {
	startedTimestamp := time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC)
	encoded, err := json.Marshal(&Document{Document: types.Document{
		UploadedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 8, 28, 2, 0, 1, 0, time.UTC)},
		StartedTimestamp:  &timeutil.Timestamp{Time: startedTimestamp},
		ObservedTimestamp: &timeutil.Timestamp{Time: startedTimestamp},
		TracerTaskID:      "d0000000000000000010",
		TracerID:          "d0000000000000000020",
		TracerRunType:     types.TracerRunTypeProfiling,
	}})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	_, err = (mapper{}).Decode(driver.Record{Data: encoded})
	if err == nil {
		t.Fatal("mapper.Decode() error = nil")
	}
	if !strings.Contains(err.Error(), "profile data is required") {
		t.Fatalf("mapper.Decode() error = %q", err)
	}
}

func TestBuildProfileAggregationQueryPreservesTargetMatchers(t *testing.T) {
	query := buildAggregationQuery(&Filter{
		Region:             "cn-beijing",
		Hostname:           "node-1",
		ContainerID:        "containerd://4df60fc5",
		ContainerName:      "checkout-api",
		ContainerHostname:  "checkout-api-7b9f6d8c4f-k2x7m",
		ContainerNamespace: "team-a",
		ContainerType:      "normal",
		ContainerQoS:       "burstable",
	})
	want := []driver.Filter{
		{
			Field: types.DocumentFieldTracerType + ".keyword",
			Op:    driver.OpEq,
			Value: types.TracerRunTypeProfiling,
		},
		{
			Field: observation.FieldRegion + ".keyword",
			Op:    driver.OpEq,
			Value: "cn-beijing",
		},
		{
			Field: observation.FieldContainerID + ".keyword",
			Op:    driver.OpEq,
			Value: "containerd://4df60fc5",
		},
		{
			Field: observation.FieldContainerName + ".keyword",
			Op:    driver.OpEq,
			Value: "checkout-api",
		},
		{
			Field: observation.FieldContainerHostname + ".keyword",
			Op:    driver.OpEq,
			Value: "checkout-api-7b9f6d8c4f-k2x7m",
		},
		{
			Field: observation.FieldContainerNamespace + ".keyword",
			Op:    driver.OpEq,
			Value: "team-a",
		},
		{
			Field: observation.FieldContainerType + ".keyword",
			Op:    driver.OpEq,
			Value: "normal",
		},
		{
			Field: observation.FieldContainerQoS + ".keyword",
			Op:    driver.OpEq,
			Value: "burstable",
		},
		{
			Field: observation.FieldHostname + ".keyword",
			Op:    driver.OpEq,
			Value: "node-1",
		},
	}

	if !reflect.DeepEqual(query.Filters, want) {
		t.Fatalf("query filters = %#v, want %#v", query.Filters, want)
	}
}

func TestBuildProfileAggregationQueryAddsTracerIDOnce(t *testing.T) {
	query := buildAggregationQuery(&Filter{TracerID: "task-20260722-8f6a"})
	want := []driver.Filter{
		{
			Field: types.DocumentFieldTracerType + ".keyword",
			Op:    driver.OpEq,
			Value: types.TracerRunTypeProfiling,
		},
		{
			Field: types.DocumentFieldTracerID + ".keyword",
			Op:    driver.OpEq,
			Value: "task-20260722-8f6a",
		},
	}

	if !reflect.DeepEqual(query.Filters, want) {
		t.Fatalf("query filters = %#v, want %#v", query.Filters, want)
	}
}

func TestBuildProfileAggregationQueryFiltersByRegion(t *testing.T) {
	query := buildAggregationQuery(&Filter{
		Region:   "cn-beijing",
		Hostname: "node-1",
	})

	found := false
	for _, f := range query.Filters {
		if f.Field == observation.FieldRegion+".keyword" && f.Value == "cn-beijing" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("query filters = %#v, want region filter present", query.Filters)
	}
}

type recordingBackend struct {
	query      driver.Query
	valueField string
	asyncSaves int
	syncSaves  int
}

func (*recordingBackend) Init(context.Context, string, []driver.Index) error { return nil }

func (b *recordingBackend) Save(
	_ context.Context,
	_ driver.Record,
	options driver.SaveOptions,
) error {
	if options.WaitForVisibility {
		b.syncSaves++
	} else {
		b.asyncSaves++
	}
	return nil
}

func (*recordingBackend) Get(context.Context, string) (driver.Record, error) {
	return driver.Record{}, driver.ErrNotFound
}

func (*recordingBackend) Delete(context.Context, string) error { return nil }

func (*recordingBackend) DeleteByQuery(context.Context, driver.DeleteQuery) (int64, error) {
	return 0, nil
}

func (b *recordingBackend) Query(_ context.Context, q driver.Query, _ func([]driver.Record) error) error {
	b.query = q
	return nil
}

func (*recordingBackend) Count(context.Context, driver.Query) (int64, error) { return 0, nil }

func (b *recordingBackend) Values(_ context.Context, field string, _ driver.Query, _ int) ([]string, error) {
	b.valueField = field
	return nil, nil
}

func (*recordingBackend) Close(context.Context) error { return nil }

func newTestStore(t *testing.T) (*Store, *recordingBackend) {
	t.Helper()
	backend := &recordingBackend{}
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
	return &Store{store: persistence}, backend
}

func validDocument() *Document {
	startedTimestamp := time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC)
	return &Document{
		Document: types.Document{
			StartedTimestamp:  &timeutil.Timestamp{Time: startedTimestamp},
			ObservedTimestamp: &timeutil.Timestamp{Time: startedTimestamp},
			TracerTaskID:      "d0000000000000000010",
			TracerID:          "d0000000000000000020",
			TracerRunType:     types.TracerRunTypeProfiling,
		},
		ProfileData: &ProfileData{
			ProfileTypes: ProfileTypes{"process_cpu:cpu:nanoseconds:cpu:nanoseconds"},
			Profile:      &profilev1.Profile{},
		},
	}
}

func TestBuildAggregationQueryTimestampFormat(t *testing.T) {
	start := time.Date(2026, 9, 17, 8, 0, 0, 123000000, time.FixedZone("local", 8*60*60))
	query := buildAggregationQuery(&Filter{StartTime: start, EndTime: start.Add(time.Second)})
	want := []driver.Filter{
		{
			Field: types.DocumentFieldTracerType + ".keyword",
			Op:    driver.OpEq,
			Value: types.TracerRunTypeProfiling,
		},
		{Field: types.DocumentFieldUploadedTimestamp, Op: driver.OpGte, Value: "2026-09-17T00:00:00.123000000Z"},
		{Field: types.DocumentFieldUploadedTimestamp, Op: driver.OpLte, Value: "2026-09-17T00:00:01.123000000Z"},
	}
	if !reflect.DeepEqual(query.Filters, want) {
		t.Fatalf("filters = %#v, want %#v", query.Filters, want)
	}
}

func TestBuildProfileHostQueryUsesMissingContainer(t *testing.T) {
	query := buildAggregationQuery(&Filter{Scope: observation.ScopeTypeHost, Hostname: "host-a"})
	want := []driver.Filter{
		{
			Field: types.DocumentFieldTracerType + ".keyword",
			Op:    driver.OpEq,
			Value: types.TracerRunTypeProfiling,
		},
		{Field: observation.FieldHostname + ".keyword", Op: driver.OpEq, Value: "host-a"},
		{Field: observation.FieldContainerID, Op: driver.OpNotExists},
	}
	if !reflect.DeepEqual(query.Filters, want) {
		t.Fatalf("host filters = %#v, want %#v", query.Filters, want)
	}
}

func TestPhysicalUsageQueryUsesObservationTime(t *testing.T) {
	start := time.Unix(100, 0)
	query := buildSearchQuery(&Filter{
		ProfileType:  "memory:physical_usage:bytes:space:bytes",
		TracerTaskID: "task",
		StartTime:    start,
		EndTime:      start.Add(time.Second),
	})
	if len(query.Sorts) != 1 || query.Sorts[0].Field != types.DocumentFieldObservedTimestamp || !query.Sorts[0].Desc {
		t.Fatalf("sorts=%+v", query.Sorts)
	}

	for _, filter := range query.Filters {
		if filter.Op == driver.OpGte || filter.Op == driver.OpLte {
			if filter.Field != types.DocumentFieldObservedTimestamp {
				t.Fatalf("time filter=%+v", filter)
			}
		}
	}
}

func TestBuildProfileScopeAndNodeFilters(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope observation.Scope
		want  driver.Op
	}{
		{name: "node spans scopes"},
		{
			name:  "host",
			scope: observation.ScopeTypeHost,
			want:  driver.OpNotExists,
		},
		{
			name:  "container",
			scope: observation.ScopeTypeContainer,
			want:  driver.OpExists,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := buildAggregationQuery(&Filter{
				Region:   "example",
				Hostname: "node-1",
				Scope:    tc.scope,
			})
			want := []driver.Filter{
				{
					Field: types.DocumentFieldTracerType + ".keyword",
					Op:    driver.OpEq,
					Value: types.TracerRunTypeProfiling,
				},
				{Field: observation.FieldRegion + ".keyword", Op: driver.OpEq, Value: "example"},
				{Field: observation.FieldHostname + ".keyword", Op: driver.OpEq, Value: "node-1"},
			}
			if tc.want != "" {
				want = append(want, driver.Filter{
					Field: observation.FieldContainerID,
					Op:    tc.want,
				})
			}
			if !reflect.DeepEqual(query.Filters, want) {
				t.Fatalf("filters = %#v, want %#v", query.Filters, want)
			}
		})
	}
}

func TestProfileValuesUseKeywordFields(t *testing.T) {
	for field, want := range map[string]string{
		"region":              "region.keyword",
		"hostname":            "hostname.keyword",
		"container_id":        "container_id.keyword",
		"container_name":      "container_name.keyword",
		"container_hostname":  "container_hostname.keyword",
		"container_namespace": "container_namespace.keyword",
		"container_type":      "container_type.keyword",
		"container_qos":       "container_qos.keyword",
		"profile_type":        "profile_data.profile_type.keyword",
		"tracer_id":           "tracer_id.keyword",
		"tracer_task_id":      "tracer_task_id.keyword",
	} {
		t.Run(field, func(t *testing.T) {
			store, backend := newTestStore(t)
			if _, err := store.Values(t.Context(), nil, field); err != nil {
				t.Fatal(err)
			}
			if backend.valueField != want {
				t.Fatalf("aggregation field = %q, want %q", backend.valueField, want)
			}
		})
	}
}

func TestMapperPublicMetadataMatchesJSON(t *testing.T) {
	document := validDocument()
	document.TracerID = "d0000000000000000050"
	document.UploadedTimestamp = timeutil.Timestamp{Time: time.Date(2026, 8, 28, 2, 0, 1, 0, time.UTC)}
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
	for _, key := range []string{"tracer_task_id", "tracer_id", "region", "hostname", "container_id", "container_name", "container_hostname", "container_namespace", "container_type", "container_qos"} {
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
			document := validDocument()
			document.UploadedTimestamp = timeutil.Timestamp{Time: time.Unix(1_700_000_000, 0).UTC()}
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

func TestProfileObservationWindow(t *testing.T) {
	start := time.Unix(100, 0).UTC()
	filter := &Filter{
		Window: &observation.TimeRange{
			Start: start,
			End:   start.Add(time.Second),
		},
		Limit: 1,
	}
	store, backend := newTestStore(t)
	if _, err := store.SearchPage(t.Context(), filter, func([]*Document) error { return nil }); err != nil {
		t.Fatal(err)
	}
	query := backend.query
	if query.Sorts[0].Field != types.DocumentFieldObservedTimestamp {
		t.Fatalf("sort=%v", query.Sorts)
	}
	for _, want := range []driver.Filter{
		{
			Field: types.DocumentFieldObservedTimestamp,
			Op:    driver.OpGte,
			Value: timeutil.FormatUTC(start),
		},
		{
			Field: types.DocumentFieldObservedTimestamp,
			Op:    driver.OpLt,
			Value: timeutil.FormatUTC(start.Add(time.Second)),
		},
	} {
		found := false
		for _, got := range query.Filters {
			if reflect.DeepEqual(got, want) {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing observation predicate %+v: %v", want, query.Filters)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Filter)
	}{
		{"legacy start", func(f *Filter) { f.StartTime = start }},
		{"legacy end", func(f *Filter) { f.EndTime = start }},
		{"empty start", func(f *Filter) { f.Window.Start = time.Time{} }},
		{"equal endpoints", func(f *Filter) { f.Window.End = f.Window.Start }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := *filter.Window
			candidate := *filter
			candidate.Window = &window
			tc.mutate(&candidate)
			store, backend := newTestStore(t)
			if _, err := store.SearchPage(t.Context(), &candidate, func([]*Document) error { return nil }); !errors.Is(err, driver.ErrInvalidQuery) {
				t.Fatalf("invalid window error=%v", err)
			}
			if !reflect.DeepEqual(backend.query, driver.Query{}) {
				t.Fatalf("invalid window reached backend: %+v", backend.query)
			}
		})
	}
}

func TestRawPageFiltersTaskAndTypeBeforePagination(t *testing.T) {
	store, backend := newTestStore(t)
	more, err := store.SearchPage(t.Context(), &Filter{
		TracerTaskID: "shared",
		Limit:        2,
		Offset:       1,
		BatchSize:    2,
	}, func([]*Document) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []driver.Filter{
		{Field: "tracer_type.keyword", Op: driver.OpEq, Value: "profiling"},
		{Field: "tracer_task_id.keyword", Op: driver.OpEq, Value: "shared"},
	}
	sorts := []driver.Sort{
		{Field: types.DocumentFieldUploadedTimestamp, Desc: true, UnmappedType: "date"},
		{Field: "tracer_id.keyword", UnmappedType: "keyword"},
	}
	if more || !reflect.DeepEqual(backend.query.Filters, want) || !reflect.DeepEqual(backend.query.Sorts, sorts) ||
		backend.query.Offset != 1 || backend.query.Limit != 3 || backend.query.BatchSize != 2 {
		t.Fatalf("unexpected result query: %+v", backend.query)
	}
}

func TestSampleBounds(t *testing.T) {
	data := ProfileData{Profile: &profilev1.Profile{StringTable: []string{"", types.ProfileLabelTimestampMS}}}
	for _, at := range []int64{5005, 4994, 5000} {
		data.Profile.Sample = append(data.Profile.Sample, &profilev1.Sample{Label: []*profilev1.Label{{Key: 1, Num: at}}})
	}
	if err := data.setSampleBounds(6000); err != nil || data.FirstMS != 4994 || data.LastMS != 5005 {
		t.Fatalf("bounds %d %d: %v", data.FirstMS, data.LastMS, err)
	}
	data.Profile.Sample[0].Label = nil
	if data.setSampleBounds(6000) == nil {
		t.Fatal("accepted a partially timed window")
	}
	data.Profile.Sample = data.Profile.Sample[:1]
	if err := data.setSampleBounds(6000); err != nil || data.FirstMS != 6000 || data.LastMS != 6000 {
		t.Fatal("lost upload time for untimed CPU profile")
	}
}
