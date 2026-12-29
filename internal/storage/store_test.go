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

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/ccfos/huatuo/internal/storage/driver"
)

type testEntity struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	Status string `json:"status"`
	Cost   int64  `json:"cost"`
}

type testMapper struct {
	indexes      []driver.Index
	fields       map[string]any
	id           string
	encodeErr    error
	decodeErr    error
	fieldsErr    error
	indexesCalls int
	decoded      []driver.Record
}

func (m *testMapper) ID(v testEntity) string {
	if m.id != "" {
		return m.id
	}
	return v.ID
}

func (m *testMapper) Encode(v testEntity) ([]byte, error) {
	if m.encodeErr != nil {
		return nil, m.encodeErr
	}
	return json.Marshal(v)
}

func (m *testMapper) Decode(record driver.Record) (testEntity, error) {
	m.decoded = append(m.decoded, record)
	if m.decodeErr != nil {
		return testEntity{}, m.decodeErr
	}

	var entity testEntity
	err := json.Unmarshal(record.Data, &entity)
	return entity, err
}

func (m *testMapper) Fields(v testEntity) (map[string]any, error) {
	if m.fieldsErr != nil {
		return nil, m.fieldsErr
	}
	if m.fields != nil {
		return m.fields, nil
	}
	return map[string]any{
		"user_id": v.UserID,
		"status":  v.Status,
		"cost":    v.Cost,
	}, nil
}

func (m *testMapper) Indexes() []driver.Index {
	m.indexesCalls++
	return m.indexes
}

type testBackend struct {
	initErr            error
	closeErr           error
	saveErr            error
	getErr             error
	deleteErr          error
	deleteByQueryErr   error
	queryErr           error
	countErr           error
	valuesErr          error
	getRecord          driver.Record
	queryRecords       []driver.Record
	countValue         int64
	deleteByQueryCount int64
	valuesValue        []string
	initCalls          int
	closeCalls         int
	closeContext       context.Context
	saveCalls          int
	deleteCalls        int
	deleteByQueryCalls int
	queryCalls         int
	countCalls         int
	valuesCalls        int
	collection         string
	indexes            []driver.Index
	savedRecord        driver.Record
	saveOptions        driver.SaveOptions
	deletedID          string
	lastQuery          driver.Query
	lastDeleteQuery    driver.DeleteQuery
	valuesField        string
	valuesSize         int
}

func (b *testBackend) DeleteByQuery(
	_ context.Context,
	query driver.DeleteQuery,
) (int64, error) {
	b.deleteByQueryCalls++
	b.lastDeleteQuery = query
	return b.deleteByQueryCount, b.deleteByQueryErr
}

func (b *testBackend) Init(_ context.Context, collection string, indexes []driver.Index) error {
	b.initCalls++
	b.collection = collection
	b.indexes = append([]driver.Index(nil), indexes...)
	return b.initErr
}

func (b *testBackend) Save(
	_ context.Context,
	rec driver.Record,
	options driver.SaveOptions,
) error {
	b.saveCalls++
	b.savedRecord = rec
	b.saveOptions = options
	return b.saveErr
}

func (b *testBackend) Get(_ context.Context, _ string) (driver.Record, error) {
	if b.getErr != nil {
		return driver.Record{}, b.getErr
	}
	if b.getRecord.ID == "" {
		return driver.Record{}, driver.ErrNotFound
	}
	return b.getRecord, nil
}

func (b *testBackend) Delete(_ context.Context, id string) error {
	b.deleteCalls++
	b.deletedID = id
	return b.deleteErr
}

func (b *testBackend) Query(_ context.Context, q driver.Query, consume func([]driver.Record) error) error {
	b.queryCalls++
	b.lastQuery = q
	if b.queryErr != nil {
		return b.queryErr
	}
	if q.Limit == 0 || len(b.queryRecords) == 0 {
		return nil
	}
	for start := 0; start < min(len(b.queryRecords), q.Limit); {
		end := min(start+q.ReadSize(), len(b.queryRecords), q.Limit)
		if err := consume(b.queryRecords[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (b *testBackend) Count(_ context.Context, q driver.Query) (int64, error) {
	b.countCalls++
	b.lastQuery = q
	return b.countValue, b.countErr
}

func (b *testBackend) Values(_ context.Context, field string, q driver.Query, size int) ([]string, error) {
	b.valuesCalls++
	b.valuesField = field
	b.lastQuery = q
	b.valuesSize = size
	return b.valuesValue, b.valuesErr
}

func (b *testBackend) Close(ctx context.Context) error {
	b.closeCalls++
	b.closeContext = ctx
	return b.closeErr
}

func newTestMapper() *testMapper {
	return &testMapper{
		indexes: []driver.Index{
			{Field: "user_id"},
			{Field: "status"},
			{Field: "cost"},
		},
	}
}

func mustEncodeEntity(entity testEntity) []byte {
	data, _ := json.Marshal(entity)
	return data
}

func TestSaveForwardsOptions(t *testing.T) {
	backend := &testBackend{}
	store, err := NewStore[testEntity](
		t.Context(),
		"sqlite",
		backend,
		"jobs",
		newTestMapper(),
	)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	options := driver.SaveOptions{WaitForVisibility: true}
	if err := store.Save(t.Context(), testEntity{ID: "job-1"}, options); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if !reflect.DeepEqual(backend.saveOptions, options) {
		t.Fatalf("Save() options = %#v, want %#v", backend.saveOptions, options)
	}
}

func TestSaveRejectsInvalidOptions(t *testing.T) {
	backend := &testBackend{}
	store, err := NewStore[testEntity](
		t.Context(),
		"sqlite",
		backend,
		"jobs",
		newTestMapper(),
	)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	tests := []driver.SaveOptions{
		{
			Mode: driver.SaveModeUpsert,
			Conditions: []driver.Filter{
				{Field: "status", Op: driver.OpEq, Value: "pending"},
			},
		},
		{Mode: driver.SaveModeConditional},
		{Mode: driver.SaveMode(255)},
	}
	for _, options := range tests {
		if err := store.Save(
			t.Context(),
			testEntity{ID: "job-1"},
			options,
		); !errors.Is(err, driver.ErrInvalidQuery) {
			t.Errorf("Save(%#v) error = %v, want ErrInvalidQuery", options, err)
		}
	}
	if backend.saveCalls != 0 {
		t.Fatalf("backend Save() call count = %d, want 0", backend.saveCalls)
	}
}

// TestNewStore covers NewStore initialization: verifies successful init, nil backend, nil mapper, empty collection, and backend Init error.
func TestNewStore(t *testing.T) {
	backendInitErr := errors.New("backend init failed")

	cases := []struct {
		name       string
		backend    driver.Backend
		collection string
		mapper     driver.Mapper[testEntity]
		validate   func(*testing.T, *Store[testEntity], error, *testBackend)
	}{
		{
			name:       "init success",
			backend:    &testBackend{},
			collection: "jobs",
			mapper:     newTestMapper(),
			validate: func(t *testing.T, store *Store[testEntity], err error, backend *testBackend) {
				if err != nil {
					t.Errorf("NewStore() returned error: %v", err)
				}
				if store == nil {
					t.Errorf("NewStore() returned nil store")
				}
				if backend.initCalls != 1 {
					t.Errorf("backend Init() call count = %d, want 1", backend.initCalls)
				}
				if backend.collection != "jobs" {
					t.Errorf("backend collection = %q, want %q", backend.collection, "jobs")
				}
				if len(backend.indexes) != 3 {
					t.Errorf("backend indexes length = %d, want %d", len(backend.indexes), 3)
				}
			},
		},
		{
			name:       "nil backend",
			backend:    nil,
			collection: "jobs",
			mapper:     newTestMapper(),
			validate: func(t *testing.T, store *Store[testEntity], err error, _ *testBackend) {
				if store != nil {
					t.Errorf("NewStore() store = %#v, want nil", store)
				}
				if err == nil {
					t.Errorf("NewStore() error = nil, want error")
				}
			},
		},
		{
			name:       "nil mapper",
			backend:    &testBackend{},
			collection: "jobs",
			mapper:     nil,
			validate: func(t *testing.T, store *Store[testEntity], err error, backend *testBackend) {
				if store != nil {
					t.Errorf("NewStore() store = %#v, want nil", store)
				}
				if err == nil {
					t.Errorf("NewStore() error = nil, want error")
				}
				if backend.initCalls != 0 {
					t.Errorf("backend Init() call count = %d, want 0", backend.initCalls)
				}
			},
		},
		{
			name:       "empty collection",
			backend:    &testBackend{},
			collection: "",
			mapper: &testMapper{
				indexes: []driver.Index{{Field: "status"}},
			},
			validate: func(t *testing.T, store *Store[testEntity], err error, backend *testBackend) {
				if store != nil {
					t.Errorf("NewStore() store = %#v, want nil", store)
				}
				if err == nil {
					t.Errorf("NewStore() error = nil, want error")
				}
				if backend.initCalls != 0 {
					t.Errorf("backend Init() call count = %d, want 0", backend.initCalls)
				}
			},
		},
		{
			name: "backend init error",
			backend: &testBackend{
				initErr: backendInitErr,
			},
			collection: "jobs",
			mapper:     newTestMapper(),
			validate: func(t *testing.T, store *Store[testEntity], err error, backend *testBackend) {
				if store != nil {
					t.Errorf("NewStore() store = %#v, want nil", store)
				}
				if !errors.Is(err, backendInitErr) {
					t.Errorf("NewStore() error = %v, want %v", err, backendInitErr)
				}
				if backend.initCalls != 1 {
					t.Errorf("backend Init() call count = %d, want 1", backend.initCalls)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, tc.collection, tc.mapper)

			typedBackend, _ := tc.backend.(*testBackend)
			tc.validate(t, store, err, typedBackend)
		})
	}
}

func TestNewFromConfigClosesBackendAfterInitializationFailure(t *testing.T) {
	const backendName = "new-from-config-close-test"
	initErr := errors.New("backend init failed")
	closeErr := errors.New("backend close failed")
	backend := &testBackend{initErr: initErr, closeErr: closeErr}
	driver.RegisterBackend(backendName, func(*driver.Config) (driver.Backend, error) {
		return backend, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	store, err := NewFromConfig[testEntity](
		ctx,
		&driver.Config{Driver: backendName},
		"jobs",
		newTestMapper(),
	)
	if store != nil {
		t.Fatalf("NewFromConfig() store = %#v, want nil", store)
	}
	if !errors.Is(err, initErr) || !errors.Is(err, closeErr) {
		t.Fatalf("NewFromConfig() error = %v, want init and close errors", err)
	}
	if backend.closeCalls != 1 {
		t.Fatalf("backend Close() call count = %d, want 1", backend.closeCalls)
	}
	if backend.closeContext == nil {
		t.Fatal("backend Close() context = nil")
	}
	if err := backend.closeContext.Err(); err != nil {
		t.Fatalf("backend Close() context error = %v, want nil", err)
	}
}

func TestNewStoreReadsIndexesOnce(t *testing.T) {
	mapper := newTestMapper()
	_, err := NewStore[testEntity](t.Context(), "test", &testBackend{}, "jobs", mapper)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	if mapper.indexesCalls != 1 {
		t.Fatalf("Mapper.Indexes() call count = %d, want 1", mapper.indexesCalls)
	}
}

// TestStoreSave covers the Save path: verifies successful save, encode failure, empty ID, and backend write failure.
func TestStoreSave(t *testing.T) {
	saveErr := errors.New("save failed")

	cases := []struct {
		name     string
		mapper   *testMapper
		backend  *testBackend
		entity   testEntity
		validate func(*testing.T, error, *testBackend)
	}{
		{
			name:    "save success",
			mapper:  newTestMapper(),
			backend: &testBackend{},
			entity: testEntity{
				ID:     "job-20260409",
				UserID: "user-20260409",
				Status: "running",
				Cost:   8,
			},
			validate: func(t *testing.T, err error, backend *testBackend) {
				if err != nil {
					t.Errorf("Save() returned error: %v", err)
				}
				if backend.saveCalls != 1 {
					t.Errorf("backend Save() call count = %d, want 1", backend.saveCalls)
				}
				if backend.savedRecord.ID != "job-20260409" {
					t.Errorf("saved record id = %q, want %q", backend.savedRecord.ID, "job-20260409")
				}
				if backend.savedRecord.Fields["status"] != "running" {
					t.Errorf("saved record status = %v, want %q", backend.savedRecord.Fields["status"], "running")
				}
			},
		},
		{
			name: "encode failed",
			mapper: &testMapper{
				indexes:   newTestMapper().indexes,
				encodeErr: errors.New("marshal failed"),
			},
			backend: &testBackend{},
			entity: testEntity{
				ID:     "job-encode-error",
				UserID: "user-20260409",
				Status: "running",
				Cost:   5,
			},
			validate: func(t *testing.T, err error, backend *testBackend) {
				if !errors.Is(err, driver.ErrEncodeFailed) {
					t.Errorf("Save() error = %v, want ErrEncodeFailed", err)
				}
				if backend.saveCalls != 0 {
					t.Errorf("backend Save() call count = %d, want 0", backend.saveCalls)
				}
			},
		},
		{
			name: "empty id",
			mapper: &testMapper{
				indexes: newTestMapper().indexes,
				id:      "",
			},
			backend: &testBackend{},
			entity: testEntity{
				ID:     "",
				UserID: "user-20260409",
				Status: "running",
				Cost:   7,
			},
			validate: func(t *testing.T, err error, backend *testBackend) {
				if !errors.Is(err, driver.ErrInvalidField) {
					t.Errorf("Save() error = %v, want ErrInvalidField", err)
				}
				if backend.saveCalls != 0 {
					t.Errorf("backend Save() call count = %d, want 0", backend.saveCalls)
				}
			},
		},
		{
			name:    "backend save error",
			mapper:  newTestMapper(),
			backend: &testBackend{saveErr: saveErr},
			entity: testEntity{
				ID:     "job-save-error",
				UserID: "user-20260409",
				Status: "failed",
				Cost:   9,
			},
			validate: func(t *testing.T, err error, backend *testBackend) {
				if !errors.Is(err, saveErr) {
					t.Errorf("Save() error = %v, want %v", err, saveErr)
				}
				if backend.saveCalls != 1 {
					t.Errorf("backend Save() call count = %d, want 1", backend.saveCalls)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, "jobs", tc.mapper)
			if err != nil {
				t.Errorf("NewStore() returned error: %v", err)
				return
			}

			err = store.Save(t.Context(), tc.entity, driver.SaveOptions{})
			tc.validate(t, err, tc.backend)
		})
	}
}

// TestStoreGet covers the Get path: verifies decodable record found, record not found returns false, backend read failure, and decode failure.
func TestStoreGet(t *testing.T) {
	getErr := errors.New("get failed")

	cases := []struct {
		name     string
		backend  *testBackend
		validate func(*testing.T, testEntity, error)
	}{
		{
			name: "record found",
			backend: &testBackend{
				getRecord: driver.Record{
					ID:   "job-20260409",
					Data: mustEncodeEntity(testEntity{ID: "job-20260409", UserID: "user-20260409", Status: "running", Cost: 6}),
				},
			},
			validate: func(t *testing.T, entity testEntity, err error) {
				if err != nil {
					t.Errorf("Get() returned error: %v", err)
				}
				if entity.Status != "running" {
					t.Errorf("Get() entity status = %q, want %q", entity.Status, "running")
				}
			},
		},
		{
			name:    "record not found",
			backend: &testBackend{},
			validate: func(t *testing.T, entity testEntity, err error) {
				if !errors.Is(err, driver.ErrNotFound) {
					t.Errorf("Get() error = %v, want ErrNotFound", err)
				}
				if entity != (testEntity{}) {
					t.Errorf("Get() entity = %#v, want zero value", entity)
				}
			},
		},
		{
			name: "backend get error",
			backend: &testBackend{
				getErr: getErr,
			},
			validate: func(t *testing.T, entity testEntity, err error) {
				if !errors.Is(err, getErr) {
					t.Errorf("Get() error = %v, want %v", err, getErr)
				}
				if entity != (testEntity{}) {
					t.Errorf("Get() entity = %#v, want zero value", entity)
				}
			},
		},
		{
			name: "decode error",
			backend: &testBackend{
				getRecord: driver.Record{
					ID:   "job-decode-error",
					Data: []byte(`{"id":"job-decode-error"}`),
				},
			},
			validate: func(t *testing.T, entity testEntity, err error) {
				if err == nil {
					t.Errorf("Get() error = nil, want non-nil")
				}
				if entity != (testEntity{}) {
					t.Errorf("Get() entity = %#v, want zero value", entity)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapper := newTestMapper()
			if tc.name == "decode error" {
				mapper.decodeErr = errors.New("decode failed")
			}

			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, "jobs", mapper)
			if err != nil {
				t.Errorf("NewStore() returned error: %v", err)
				return
			}

			entity, getErr := store.Get(t.Context(), "job-20260409")
			tc.validate(t, entity, getErr)
		})
	}
}

func TestStoreGetPassesFullRecordToMapper(t *testing.T) {
	record := driver.Record{
		ID:   "job-20260409",
		Data: mustEncodeEntity(testEntity{ID: "job-20260409"}),
		Fields: map[string]any{
			"revision": int64(3),
		},
	}
	mapper := newTestMapper()
	store, err := NewStore[testEntity](
		t.Context(),
		"record-mapper",
		&testBackend{getRecord: record},
		"jobs",
		mapper,
	)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	if _, err := store.Get(t.Context(), record.ID); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !reflect.DeepEqual(mapper.decoded, []driver.Record{record}) {
		t.Fatalf("Decode() records = %#v, want %#v", mapper.decoded, []driver.Record{record})
	}
}

// TestStoreDelete covers the Delete path: verifies the request is forwarded to the backend and backend errors are propagated.
func TestStoreDelete(t *testing.T) {
	deleteErr := errors.New("delete failed")

	cases := []struct {
		name     string
		backend  *testBackend
		validate func(*testing.T, error, *testBackend)
	}{
		{
			name:    "delete success",
			backend: &testBackend{},
			validate: func(t *testing.T, err error, backend *testBackend) {
				if err != nil {
					t.Errorf("Delete() returned error: %v", err)
				}
				if backend.deleteCalls != 1 {
					t.Errorf("backend Delete() call count = %d, want 1", backend.deleteCalls)
				}
				if backend.deletedID != "job-20260409" {
					t.Errorf("backend deleted id = %q, want %q", backend.deletedID, "job-20260409")
				}
			},
		},
		{
			name:    "delete error",
			backend: &testBackend{deleteErr: deleteErr},
			validate: func(t *testing.T, err error, backend *testBackend) {
				if !errors.Is(err, deleteErr) {
					t.Errorf("Delete() error = %v, want %v", err, deleteErr)
				}
				if backend.deleteCalls != 1 {
					t.Errorf("backend Delete() call count = %d, want 1", backend.deleteCalls)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, "jobs", newTestMapper())
			if err != nil {
				t.Errorf("NewStore() returned error: %v", err)
				return
			}

			err = store.Delete(t.Context(), "job-20260409")
			tc.validate(t, err, tc.backend)
		})
	}
}

func TestStoreDeleteByQuery(t *testing.T) {
	query := driver.DeleteQuery{Filters: []driver.Filter{
		{Field: "status", Op: driver.OpEq, Value: "staging"},
	}, Limit: 3}
	backend := &testBackend{
		deleteByQueryCount: 3,
	}
	store, err := NewStore[testEntity](
		t.Context(),
		"query-deleter",
		backend,
		"jobs",
		newTestMapper(),
	)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	deleted, err := store.DeleteByQuery(t.Context(), query)
	if err != nil {
		t.Fatalf("DeleteByQuery() error = %v", err)
	}
	if deleted != 3 || backend.deleteByQueryCalls != 1 {
		t.Fatalf(
			"DeleteByQuery() = (%d, calls=%d), want (3, 1)",
			deleted,
			backend.deleteByQueryCalls,
		)
	}
	if !reflect.DeepEqual(backend.lastDeleteQuery, query) {
		t.Fatalf("DeleteByQuery() query = %#v, want %#v", backend.lastDeleteQuery, query)
	}
}

func TestStoreDeleteByQueryRejectsUnsafeQueries(t *testing.T) {
	backend := &testBackend{}
	store, err := NewStore[testEntity](
		t.Context(),
		"unsafe-query",
		backend,
		"jobs",
		newTestMapper(),
	)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}

	if _, err := store.DeleteByQuery(t.Context(), driver.DeleteQuery{}); !errors.Is(err, driver.ErrInvalidQuery) {
		t.Fatalf("DeleteByQuery(empty) error = %v, want ErrInvalidQuery", err)
	}
	_, err = store.DeleteByQuery(t.Context(), driver.DeleteQuery{Filters: []driver.Filter{
		{Field: "status", Op: driver.OpEq, Value: "staging"},
	}, Limit: -1})
	if !errors.Is(err, driver.ErrInvalidQuery) {
		t.Fatalf("DeleteByQuery(negative limit) error = %v, want ErrInvalidQuery", err)
	}
	if backend.deleteByQueryCalls != 0 {
		t.Fatalf("backend DeleteByQuery() call count = %d, want 0", backend.deleteByQueryCalls)
	}
}

// TestStoreQuery covers the Query path: verifies valid queries return results; backend error and decode error are handled correctly.
func TestStoreQuery(t *testing.T) {
	queryErr := errors.New("query failed")

	cases := []struct {
		name     string
		backend  *testBackend
		query    driver.Query
		mapper   *testMapper
		validate func(*testing.T, []testEntity, error, *testBackend)
	}{
		{
			name: "query success",
			backend: &testBackend{
				queryRecords: []driver.Record{
					{ID: "job-running", Data: mustEncodeEntity(testEntity{ID: "job-running", UserID: "user-20260409", Status: "running", Cost: 6})},
				},
			},
			query: driver.Query{
				Filters: []driver.Filter{{Field: "status", Op: driver.OpEq, Value: "running"}},
				Sorts:   []driver.Sort{{Field: "cost", Desc: true}},
				Limit:   1,
				Offset:  2,
			},
			mapper: newTestMapper(),
			validate: func(t *testing.T, entities []testEntity, err error, backend *testBackend) {
				if err != nil {
					t.Errorf("Query() returned error: %v", err)
				}
				if len(entities) != 1 {
					t.Errorf("Query() result length = %d, want 1", len(entities))
				}
				if backend.queryCalls != 1 {
					t.Errorf("backend Query() call count = %d, want 1", backend.queryCalls)
				}
				if backend.lastQuery.Offset != 2 {
					t.Errorf("backend query offset = %d, want 2", backend.lastQuery.Offset)
				}
			},
		},
		{
			name:    "backend query error",
			backend: &testBackend{queryErr: queryErr},
			query: driver.Query{
				Filters: []driver.Filter{{Field: "status", Op: driver.OpEq, Value: "running"}},
				Limit:   1,
			},
			mapper: newTestMapper(),
			validate: func(t *testing.T, entities []testEntity, err error, backend *testBackend) {
				if !errors.Is(err, queryErr) {
					t.Errorf("Query() error = %v, want %v", err, queryErr)
				}
				if len(entities) != 0 {
					t.Errorf("Query() result length = %d, want 0", len(entities))
				}
				if backend.queryCalls != 1 {
					t.Errorf("backend Query() call count = %d, want 1", backend.queryCalls)
				}
			},
		},
		{
			name: "decode error",
			backend: &testBackend{
				queryRecords: []driver.Record{
					{ID: "job-bad-record", Data: []byte(`{"id":"job-bad-record"}`)},
				},
			},
			query: driver.Query{
				Filters: []driver.Filter{{Field: "status", Op: driver.OpEq, Value: "running"}},
				Limit:   1,
			},
			mapper: &testMapper{
				indexes:   newTestMapper().indexes,
				decodeErr: errors.New("decode failed"),
			},
			validate: func(t *testing.T, entities []testEntity, err error, backend *testBackend) {
				if !errors.Is(err, driver.ErrDecodeFailed) {
					t.Errorf("Query() error = %v, want ErrDecodeFailed", err)
				}
				if len(entities) != 0 {
					t.Errorf("Query() result length = %d, want 0", len(entities))
				}
				if backend.queryCalls != 1 {
					t.Errorf("backend Query() call count = %d, want 1", backend.queryCalls)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, "jobs", tc.mapper)
			if err != nil {
				t.Errorf("NewStore() returned error: %v", err)
				return
			}

			var entities []testEntity
			queryErr := store.Query(t.Context(), tc.query, func(batch []testEntity) error {
				entities = append(entities, batch...)
				return nil
			})
			tc.validate(t, entities, queryErr, tc.backend)
		})
	}
}

func TestStoreQueryValidRecords(t *testing.T) {
	backend := &testBackend{
		queryRecords: []driver.Record{
			{ID: "invalid", Data: []byte(`{"cost":"invalid"}`)},
			{ID: "valid", Data: []byte(`{"id":"valid","cost":1}`)},
		},
	}
	store, err := NewStore(t.Context(), "valid-records", backend, "jobs", newTestMapper())
	if err != nil {
		t.Fatal(err)
	}
	query := driver.Query{Limit: 2}
	var entities []testEntity
	err = store.QueryValidRecords(t.Context(), query, func(batch []testEntity) error {
		entities = append(entities, batch...)
		return nil
	})
	if err != nil || len(entities) != 1 || entities[0].ID != "valid" {
		t.Fatalf("QueryValidRecords() = %v, %v, want the valid record", entities, err)
	}

	backend.queryErr = errors.New("backend query failed")
	err = store.QueryValidRecords(t.Context(), query, func([]testEntity) error {
		t.Fatal("QueryValidRecords() delivered records after a backend failure")
		return nil
	})
	if !errors.Is(err, backend.queryErr) {
		t.Fatalf("QueryValidRecords() error = %v, want %v", err, backend.queryErr)
	}
}

func TestStoreCount(t *testing.T) {
	countErr := errors.New("count failed")

	cases := []struct {
		name     string
		backend  *testBackend
		query    driver.Query
		validate func(*testing.T, int64, error, *testBackend)
	}{
		{
			name: "count success",
			backend: &testBackend{
				countValue: 3,
			},
			query: driver.Query{
				Filters: []driver.Filter{{Field: "status", Op: driver.OpEq, Value: "running"}},
			},
			validate: func(t *testing.T, count int64, err error, backend *testBackend) {
				if err != nil {
					t.Errorf("Count() returned error: %v", err)
				}
				if count != 3 {
					t.Errorf("Count() = %d, want 3", count)
				}
				if backend.countCalls != 1 {
					t.Errorf("backend Count() call count = %d, want 1", backend.countCalls)
				}
			},
		},
		{
			name:    "backend count error",
			backend: &testBackend{countErr: countErr},
			query: driver.Query{
				Filters: []driver.Filter{{Field: "status", Op: driver.OpEq, Value: "running"}},
			},
			validate: func(t *testing.T, count int64, err error, backend *testBackend) {
				if !errors.Is(err, countErr) {
					t.Errorf("Count() error = %v, want %v", err, countErr)
				}
				if count != 0 {
					t.Errorf("Count() = %d, want 0", count)
				}
				if backend.countCalls != 1 {
					t.Errorf("backend Count() call count = %d, want 1", backend.countCalls)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, "jobs", newTestMapper())
			if err != nil {
				t.Errorf("NewStore() returned error: %v", err)
				return
			}

			count, countErr := store.Count(t.Context(), tc.query)
			tc.validate(t, count, countErr, tc.backend)
		})
	}
}

// TestStoreTerms covers the Terms aggregation path: verifies valid requests are forwarded to the backend; negative size is rejected, and backend errors are propagated.
func TestStoreTerms(t *testing.T) {
	valuesErr := errors.New("terms failed")

	cases := []struct {
		name     string
		backend  *testBackend
		field    string
		query    driver.Query
		size     int
		validate func(*testing.T, []string, error, *testBackend)
	}{
		{
			name: "terms success",
			backend: &testBackend{
				valuesValue: []string{"running", "completed"},
			},
			field: "status",
			query: driver.Query{
				Filters: []driver.Filter{{Field: "user_id", Op: driver.OpEq, Value: "user-20260409"}},
			},
			size: 5,
			validate: func(t *testing.T, terms []string, err error, backend *testBackend) {
				if err != nil {
					t.Errorf("Terms() returned error: %v", err)
				}
				if len(terms) != 2 {
					t.Errorf("Terms() result length = %d, want 2", len(terms))
				}
				if backend.valuesCalls != 1 {
					t.Errorf("backend Terms() call count = %d, want 1", backend.valuesCalls)
				}
				if backend.valuesField != "status" {
					t.Errorf("backend Terms() field = %q, want %q", backend.valuesField, "status")
				}
				if backend.valuesSize != 5 {
					t.Errorf("backend Terms() size = %d, want 5", backend.valuesSize)
				}
			},
		},
		{
			name:    "invalid size",
			backend: &testBackend{},
			field:   "status",
			size:    -1,
			validate: func(t *testing.T, terms []string, err error, backend *testBackend) {
				if !errors.Is(err, driver.ErrInvalidQuery) {
					t.Errorf("Terms() error = %v, want ErrInvalidQuery", err)
				}
				if len(terms) != 0 {
					t.Errorf("Terms() result length = %d, want 0", len(terms))
				}
				if backend.valuesCalls != 0 {
					t.Errorf("backend Terms() call count = %d, want 0", backend.valuesCalls)
				}
			},
		},
		{
			name:    "backend terms error",
			backend: &testBackend{valuesErr: valuesErr},
			field:   "status",
			query: driver.Query{
				Filters: []driver.Filter{{Field: "user_id", Op: driver.OpEq, Value: "user-20260409"}},
			},
			size: 5,
			validate: func(t *testing.T, terms []string, err error, backend *testBackend) {
				if !errors.Is(err, valuesErr) {
					t.Errorf("Terms() error = %v, want %v", err, valuesErr)
				}
				if len(terms) != 0 {
					t.Errorf("Terms() result length = %d, want 0", len(terms))
				}
				if backend.valuesCalls != 1 {
					t.Errorf("backend Terms() call count = %d, want 1", backend.valuesCalls)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewStore[testEntity](t.Context(), tc.name, tc.backend, "jobs", newTestMapper())
			if err != nil {
				t.Errorf("NewStore() returned error: %v", err)
				return
			}

			terms, valuesErr := store.Values(t.Context(), tc.field, tc.query, tc.size)
			tc.validate(t, terms, valuesErr, tc.backend)
		})
	}
}

func TestStoreAggregationsIgnorePagination(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query driver.Query
	}{
		{name: "zero pagination"},
		{name: "positive pagination", query: driver.Query{Limit: 1, Offset: 100, BatchSize: 1}},
		{name: "negative pagination", query: driver.Query{Limit: -1, Offset: -1, BatchSize: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{countValue: 3, valuesValue: []string{"pending", "running"}}
			store, err := NewStore[testEntity](t.Context(), "test", backend, "jobs", newTestMapper())
			if err != nil {
				t.Fatal(err)
			}

			query := tc.query
			query.Filters = []driver.Filter{{Field: "user_id", Op: driver.OpEq, Value: "user-1"}}
			count, err := store.Count(t.Context(), query)
			if err != nil || count != 3 || backend.countCalls != 1 {
				t.Fatalf("Count() = (%d, %v), calls = %d; want (3, nil), one call", count, err, backend.countCalls)
			}
			if !reflect.DeepEqual(backend.lastQuery.Filters, query.Filters) {
				t.Fatalf("Count() filters = %v, want %v", backend.lastQuery.Filters, query.Filters)
			}

			values, err := store.Values(t.Context(), "status", query, 2)
			if err != nil || !reflect.DeepEqual(values, backend.valuesValue) || backend.valuesCalls != 1 {
				t.Fatalf("Values() = (%v, %v), calls = %d; want %v, nil, one call",
					values, err, backend.valuesCalls, backend.valuesValue)
			}
			if !reflect.DeepEqual(backend.lastQuery.Filters, query.Filters) || backend.valuesSize != 2 {
				t.Fatalf("Values() filters = %v, size = %d; want %v, 2",
					backend.lastQuery.Filters, backend.valuesSize, query.Filters)
			}
		})
	}
}

func TestStoreQueryStopsAfterConsumerOrDecodeFailure(t *testing.T) {
	for _, failure := range []string{"consumer", "decode", "cancel", "none"} {
		t.Run(failure, func(t *testing.T) {
			backend := &testBackend{queryRecords: []driver.Record{
				{ID: "first", Data: []byte(`{"id":"first"}`)},
				{ID: "second", Data: []byte(`{"id":"second"}`)},
				{ID: "third", Data: []byte(`{"id":"third"}`)},
			}}
			mapper := newTestMapper()
			store, err := NewStore[testEntity](t.Context(), "sqlite", backend, "jobs", mapper)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failureErr := errors.New("injected failure")
			var batches [][]testEntity
			err = store.Query(ctx, driver.Query{Limit: 3, BatchSize: 1}, func(batch []testEntity) error {
				batches = append(batches, batch)
				switch failure {
				case "consumer":
					return failureErr
				case "decode":
					mapper.decodeErr = failureErr
				case "cancel":
					cancel()
				}
				return nil
			})
			if failure == "none" {
				if err != nil || len(batches) != 3 {
					t.Fatalf("batches=%v error=%v", batches, err)
				}
				if batches[0][0].ID != "first" || batches[1][0].ID != "second" {
					t.Fatal("earlier batch was overwritten")
				}
				return
			}
			want := failureErr
			if failure == "decode" {
				want = driver.ErrDecodeFailed
			}
			if failure == "cancel" {
				want = context.Canceled
			}
			if !errors.Is(err, want) || len(batches) != 1 {
				t.Fatalf("batches=%d error=%v, want one batch and %v", len(batches), err, want)
			}
		})
	}
}

func TestStoreQueryValidatesBeforeBackend(t *testing.T) {
	for _, tc := range []struct {
		name        string
		query       driver.Query
		nilConsumer bool
		want        error
	}{
		{"negative limit", driver.Query{Limit: -1}, false, driver.ErrInvalidQuery},
		{"negative offset", driver.Query{Limit: 1, Offset: -1}, false, driver.ErrInvalidQuery},
		{"negative batch size", driver.Query{Limit: 1, BatchSize: -1}, false, driver.ErrInvalidQuery},
		{"missing consumer", driver.Query{Limit: 1}, true, driver.ErrInvalidQuery},
		{"zero limit", driver.Query{}, false, driver.ErrInvalidQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{}
			store, err := NewStore[testEntity](t.Context(), "sqlite", backend, "jobs", newTestMapper())
			if err != nil {
				t.Fatal(err)
			}
			consumer := func([]testEntity) error { t.Error("invalid query called consumer"); return nil }
			if tc.nilConsumer {
				consumer = nil
			}
			err = store.Query(t.Context(), tc.query, consumer)
			if !errors.Is(err, tc.want) || backend.queryCalls != 0 {
				t.Fatalf("error=%v calls=%d, want %v without backend call", err, backend.queryCalls, tc.want)
			}
		})
	}
}

func TestQueryPageDecodesOnlyVisibleRecords(t *testing.T) {
	for _, batchSize := range []int{1, 2, 3} {
		backend := &testBackend{queryRecords: []driver.Record{{Data: []byte(`{"id":"good"}`)}, {Data: []byte("bad")}}}
		mapper := newTestMapper()
		store, err := NewStore(t.Context(), "test", backend, "jobs", mapper)
		if err != nil {
			t.Fatal(err)
		}
		var page []testEntity
		more, err := store.QueryPage(t.Context(), driver.Query{Limit: 1, BatchSize: batchSize}, func(batch []testEntity) error {
			page = append(page, batch...)
			return nil
		})
		if err != nil || !more || len(page) != 1 || page[0].ID != "good" || len(mapper.decoded) != 1 {
			t.Fatalf("batch size %d: page=%v more=%v decoded=%d err=%v", batchSize, page, more, len(mapper.decoded), err)
		}
		backend.queryRecords = backend.queryRecords[1:]
		_, err = store.QueryPage(t.Context(), driver.Query{Limit: 1, BatchSize: batchSize}, func([]testEntity) error { return nil })
		if !errors.Is(err, driver.ErrDecodeFailed) {
			t.Fatalf("bad current page: %v", err)
		}
	}
}
