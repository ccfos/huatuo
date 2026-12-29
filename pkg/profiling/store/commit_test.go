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
	"errors"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
)

type memoryBackend struct {
	records           map[string]driver.Record
	visibilitySaveErr error
	visibilitySaves   int
}

func (b *memoryBackend) Init(context.Context, string, []driver.Index) error {
	if b.records == nil {
		b.records = make(map[string]driver.Record)
	}
	return nil
}

func (b *memoryBackend) Save(
	_ context.Context,
	record driver.Record,
	options driver.SaveOptions,
) error {
	if options.WaitForVisibility {
		b.visibilitySaves++
		if b.visibilitySaveErr != nil {
			return b.visibilitySaveErr
		}
	}
	b.records[record.ID] = record
	return nil
}

func (b *memoryBackend) Get(_ context.Context, id string) (driver.Record, error) {
	record, ok := b.records[id]
	if !ok {
		return driver.Record{}, driver.ErrNotFound
	}
	return record, nil
}

func (b *memoryBackend) Delete(_ context.Context, id string) error {
	delete(b.records, id)
	return nil
}

func (*memoryBackend) DeleteByQuery(context.Context, driver.DeleteQuery) (int64, error) {
	return 0, nil
}

func (*memoryBackend) Query(context.Context, driver.Query, func([]driver.Record) error) error {
	return nil
}

func (b *memoryBackend) Count(context.Context, driver.Query) (int64, error) {
	return int64(len(b.records)), nil
}

func (*memoryBackend) Values(context.Context, string, driver.Query, int) ([]string, error) {
	return nil, nil
}

func (*memoryBackend) Close(context.Context) error { return nil }

func newTestCommitStore(
	t *testing.T,
	backend *memoryBackend,
	now func() time.Time,
) (*commitStore, *storage.Store[*commitMarker]) {
	t.Helper()
	markerStore, err := storage.NewStore[*commitMarker](
		t.Context(),
		"memory",
		backend,
		commitCollection,
		markerMapper{},
	)
	if err != nil {
		t.Fatalf("storage.NewStore() error = %v", err)
	}
	return &commitStore{store: markerStore, now: now}, markerStore
}

func TestCommitStoresQueryVisibleMarker(t *testing.T) {
	backend := &memoryBackend{}
	publishedAt := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	store, markerStore := newTestCommitStore(t, backend, func() time.Time { return publishedAt })

	published, err := store.IsCommitted(t.Context(), "job-1")
	if err != nil || published {
		t.Fatalf("IsCommitted() before Commit = (%t, %v), want (false, nil)", published, err)
	}
	if err := store.Commit(t.Context(), "job-1"); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if backend.visibilitySaves != 1 {
		t.Fatalf("visibility saves = %d, want 1", backend.visibilitySaves)
	}
	published, err = store.IsCommitted(t.Context(), "job-1")
	if err != nil || !published {
		t.Fatalf("IsCommitted() after Commit = (%t, %v), want (true, nil)", published, err)
	}
	marker, err := markerStore.Get(t.Context(), markerID("job-1"))
	if err != nil {
		t.Fatalf("Get(marker) error = %v", err)
	}
	if marker.RequestID != "job-1" || !marker.PublishedAt.Equal(publishedAt) {
		t.Fatalf("marker = %+v", marker)
	}
}

func TestStoreCommitIsIdempotentByRequestID(t *testing.T) {
	backend := &memoryBackend{}
	store, _ := newTestCommitStore(t, backend, func() time.Time { return time.Now().UTC() })

	if err := store.Commit(t.Context(), "job-1"); err != nil {
		t.Fatalf("first Commit() error = %v", err)
	}
	if err := store.Commit(t.Context(), "job-1"); err != nil {
		t.Fatalf("second Commit() error = %v", err)
	}
	if backend.visibilitySaves != 2 || len(backend.records) != 1 {
		t.Fatalf(
			"Commit() result = (visibility saves=%d, records=%d), want (2, 1)",
			backend.visibilitySaves,
			len(backend.records),
		)
	}
}

func TestStoreTreatsLegacyStagingMarkerAsUnpublished(t *testing.T) {
	backend := &memoryBackend{}
	store, markerStore := newTestCommitStore(t, backend, func() time.Time { return time.Now().UTC() })
	if err := markerStore.Save(
		t.Context(),
		&commitMarker{RequestID: "job-legacy"},
		driver.SaveOptions{WaitForVisibility: true},
	); err != nil {
		t.Fatalf("Save(legacy marker) error = %v", err)
	}

	published, err := store.IsCommitted(t.Context(), "job-legacy")
	if err != nil || published {
		t.Fatalf("IsCommitted(legacy) = (%t, %v), want (false, nil)", published, err)
	}
}

func TestStoreReturnsCommitFailure(t *testing.T) {
	saveErr := errors.New("save failed")
	backend := &memoryBackend{visibilitySaveErr: saveErr}
	store, _ := newTestCommitStore(t, backend, func() time.Time { return time.Now().UTC() })

	if err := store.Commit(t.Context(), "job-1"); !errors.Is(err, saveErr) {
		t.Fatalf("Commit() error = %v, want %v", err, saveErr)
	}
}

func TestStoreCommitUsesStableTaskMarker(t *testing.T) {
	backend := &memoryBackend{}
	commits, _ := newTestCommitStore(t, backend, func() time.Time { return time.Now().UTC() })
	store := &Store{commits: commits}
	if err := store.Commit(t.Context(), ""); err == nil {
		t.Fatal("accepted empty task ID")
	}
	for range 2 {
		if err := store.Commit(t.Context(), "task"); err != nil {
			t.Fatal(err)
		}
	}
	if len(backend.records) != 1 {
		t.Fatalf("commit created %d markers", len(backend.records))
	}
	ok, err := store.IsCommitted(t.Context(), "task")
	if err != nil || !ok {
		t.Fatalf("IsCommitted = %v, %v", ok, err)
	}
}

func TestGetCommittedUsesWindowTask(t *testing.T) {
	ctx := t.Context()
	windows, err := storage.NewStore(ctx, "memory", &memoryBackend{}, Collection, mapper{})
	if err != nil {
		t.Fatal(err)
	}
	commits, _ := newTestCommitStore(t, &memoryBackend{}, time.Now)
	s := &Store{store: windows, commits: commits}
	doc := validDocument()
	doc.TaskID, doc.TracerID = "task", "observation"
	if err := s.SaveSync(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx, doc.TracerID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCommitted(ctx, doc.ID); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("unpublished task returned %v", err)
	}
	if err := s.Commit(ctx, doc.TaskID); err != nil {
		t.Fatal(err)
	}
	window, err := s.GetCommitted(ctx, doc.ID)
	if err != nil || window.ID != doc.ID || window.TracerID != doc.TracerID {
		t.Fatalf("published window = %+v, error = %v", window, err)
	}
}
