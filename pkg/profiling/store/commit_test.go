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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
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

const recordingTask = "e8eb6579-c310-44a1-828b-4e7c2040e71b"

type blockBackend struct {
	memoryBackend
	loseResponse bool
	getErr       error
}

func (b *blockBackend) Save(_ context.Context, r driver.Record, opts driver.SaveOptions) error {
	if opts.Mode != driver.SaveModeCreateOnly || opts.WaitForVisibility {
		return errors.New("expected create-only without refresh")
	}
	if _, ok := b.records[r.ID]; ok {
		return driver.ErrAlreadyExists
	}
	b.records[r.ID] = r
	if b.loseResponse {
		return errors.New("lost write response")
	}
	return nil
}

func (b *blockBackend) Get(ctx context.Context, id string) (driver.Record, error) {
	if b.getErr != nil {
		return driver.Record{}, b.getErr
	}
	return b.memoryBackend.Get(ctx, id)
}

func testRecordings(t *testing.T) (*RecordingStore, *blockBackend) {
	t.Helper()
	backend := &blockBackend{}
	docs, err := storage.NewStore[*recordingDocument](t.Context(), "test", backend, "recordings", recordingMapper{})
	if err != nil {
		t.Fatal(err)
	}
	return &RecordingStore{documents: docs}, backend
}

func writeRecording(t *testing.T, s *RecordingStore, data []byte) error {
	t.Helper()
	w, err := s.NewOnCPUWriter(recordingTask, nil)
	if err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < len(data); offset += 5000 {
		if err := w.Append(t.Context(), data[offset:min(offset+5000, len(data))]); err != nil {
			return err
		}
	}
	return w.Commit(t.Context(), profiling.RecordingCommit{TotalBytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))})
}

func TestRecordingPublicationRange(t *testing.T) {
	ctx := t.Context()
	s, _ := testRecordings(t)
	body := []byte("recording")
	publish := func(bounds *profiling.RecordingTimeRange) error {
		w, err := s.NewOnCPUWriter(recordingTask, &observation.Metadata{Region: "west", Hostname: "node-a"})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Append(ctx, body); err != nil {
			t.Fatal(err)
		}
		return w.Commit(ctx, profiling.RecordingCommit{
			TotalBytes: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256(body)), TimeRange: bounds,
		})
	}
	if err := publish(&profiling.RecordingTimeRange{StartUnixNS: 10, EndUnixNS: 9}); err == nil {
		t.Fatal("accepted inverted range")
	}
	if _, err := s.OnCPUInfo(ctx, recordingTask); !errors.Is(err, ErrRecordingNotPublished) {
		t.Fatalf("expected missing publication, got %v", err)
	}
	want := profiling.RecordingTimeRange{StartUnixNS: 10, EndUnixNS: 20}
	for range 2 {
		if err := publish(&want); err != nil {
			t.Fatal(err)
		}
	}
	if err := publish(nil); !errors.Is(err, driver.ErrConflict) {
		t.Fatalf("reused publication without its range: %v", err)
	}
	got, err := s.OnCPUInfo(ctx, recordingTask)
	if err != nil || got == nil || got.TimeRange == nil || *got.TimeRange != want || got.TaskID != recordingTask || got.Region != "west" || got.Hostname != "node-a" {
		t.Fatalf("range=%+v, err=%v", got, err)
	}
}

func TestRecordingWriterRejectsOversize(t *testing.T) {
	s, backend := testRecordings(t)
	w, err := s.NewOnCPUWriter(recordingTask, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the exact boundary without allocating a full capture.
	w.total = profiling.MaxRecordingBytes - 1
	if err := w.Append(t.Context(), []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(t.Context(), []byte{2}); !errors.Is(err, ErrRecordingTooLarge) {
		t.Fatalf("extra byte: %v", err)
	}
	if err := w.Commit(t.Context(), profiling.RecordingCommit{TotalBytes: w.total, SHA256: fmt.Sprintf("%x", w.digest.Sum(nil))}); err == nil || len(backend.records) != 0 {
		t.Fatalf("committed truncated recording: %v, documents=%d", err, len(backend.records))
	}
}

func TestRecordingBlocksAndPublication(t *testing.T) {
	for _, size := range []int{1, recordingBlockSize - 1, recordingBlockSize, recordingBlockSize + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s, b := testRecordings(t)
			data := bytes.Repeat([]byte{0xfe}, size)
			data[size-1] = 0
			b.loseResponse = true
			if err := writeRecording(t, s, data); err != nil {
				t.Fatal(err)
			}
			b.loseResponse = false
			if err := writeRecording(t, s, data); err != nil {
				t.Fatal(err)
			}
			if len(b.records) != 2+(size-1)/recordingBlockSize {
				t.Fatalf("got %d documents", len(b.records))
			}
			different := bytes.Clone(data)
			different[size-1]++
			if err := writeRecording(t, s, different); !errors.Is(err, driver.ErrConflict) {
				t.Fatalf("conflict: %v", err)
			}
			got, err := s.ReadOnCPU(t.Context(), recordingTask, profiling.MaxRecordingBytes)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("read %d bytes: %v", len(got), err)
			}
			b.getErr = context.DeadlineExceeded
			if err := writeRecording(t, s, data); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unverified retry: %v", err)
			}
		})
	}
}

func TestRecordingRequiresVerifiedBlocks(t *testing.T) {
	ctx := t.Context()
	s, b := testRecordings(t)
	if _, err := s.NewOnCPUWriter("invalid", nil); err == nil {
		t.Fatal("invalid task accepted")
	}
	if err := writeRecording(t, s, nil); err == nil {
		t.Fatal("empty recording accepted")
	}
	data := bytes.Repeat([]byte{1}, recordingBlockSize+1)
	w, err := s.NewOnCPUWriter(recordingTask, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append(ctx, data); err != nil {
		t.Fatal(err)
	}
	if len(b.records) != 1 {
		t.Fatalf("expected one pending block, got %d", len(b.records))
	}
	if err := w.Commit(ctx, profiling.RecordingCommit{TotalBytes: int64(len(data)), SHA256: "bad"}); err == nil {
		t.Fatal("bad checksum accepted")
	}
	if _, err := s.ReadOnCPU(ctx, recordingTask, profiling.MaxRecordingBytes); !errors.Is(err, driver.ErrNotFound) || !errors.Is(err, ErrRecordingNotPublished) {
		t.Fatalf("read partial: %v", err)
	}
	if err := writeRecording(t, s, data); err != nil {
		t.Fatal(err)
	}
	prefix := recordingTask + ":native.oncpu:1:"
	if err := writeRecording(t, s, data[:recordingBlockSize]); !errors.Is(err, driver.ErrConflict) {
		t.Fatalf("shorter publication accepted: %v", err)
	}
	id := prefix + "block:1"
	last := b.records[id]
	if got, err := s.ReadOnCPU(ctx, recordingTask, int64(len(data))); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("exact limit: %v", err)
	}
	delete(b.records, id)
	if got, err := s.ReadOnCPU(ctx, recordingTask, int64(len(data)-1)); !errors.Is(err, ErrRecordingTooLarge) || got != nil {
		t.Fatalf("size limit must be applied before reading blocks: %v", err)
	}
	if got, err := s.ReadOnCPU(ctx, recordingTask, profiling.MaxRecordingBytes); err == nil || errors.Is(err, ErrRecordingNotPublished) || got != nil {
		t.Fatalf("missing tail must be reported separately: %v", err)
	}
	for _, field := range []string{"block_no", "task_id", "source", "version", "payload"} {
		var doc map[string]any
		if err := json.Unmarshal(last.Data, &doc); err != nil {
			t.Fatal(err)
		}
		if field == "payload" {
			doc[field] = []byte{2}
		} else {
			delete(doc, field)
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		b.records[id] = driver.Record{ID: id, Data: raw}
		if got, err := s.ReadOnCPU(ctx, recordingTask, profiling.MaxRecordingBytes); err == nil || got != nil {
			t.Fatalf("corrupt %s accepted", field)
		}
	}
}
