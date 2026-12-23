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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"reflect"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
)

// The block boundaries are part of the v1 retry contract, independent of
// transport frame sizes. A retry must address the same bytes by the same ID.
const recordingBlockSize = 1 << 20

var (
	// ErrRecordingNotPublished is distinct from a missing block of an existing publication.
	ErrRecordingNotPublished = fmt.Errorf("recording publication: %w", driver.ErrNotFound)
	ErrRecordingTooLarge     = errors.New("recording exceeds the read limit")
)

type RecordingStore struct {
	documents *storage.Store[*recordingDocument]
}

// NewRecordingStore shares the connection settings with the window store.
// The separate index is required even when a task has no window documents.
func NewRecordingStore(ctx context.Context, cfg Config, recordingIndex string) (*RecordingStore, error) {
	index := strings.TrimSpace(recordingIndex)
	if index == "" || index == strings.TrimSpace(cfg.Index) {
		return nil, errors.New("profiling recordings require a separate index")
	}
	documents, err := storage.NewFromConfig[*recordingDocument](ctx, &driver.Config{
		Driver:      "elasticsearch",
		ESAddresses: cfg.Addresses,
		ESUsername:  cfg.Username,
		ESPassword:  cfg.Password,
		ESIndex:     index,
	}, "profiling_recordings", recordingMapper{})
	if err != nil {
		return nil, err
	}
	return &RecordingStore{documents: documents}, nil
}

func (s *RecordingStore) Close(ctx context.Context) error {
	return s.documents.Close(ctx)
}

type recordingKey struct {
	TaskID  string `json:"task_id"`
	Source  string `json:"source"`
	Version int    `json:"version"`
}

// Only platform tasks publish native OnCPU recordings in v1.
func onCPUKey(taskID string) (recordingKey, error) {
	id, err := uuid.Parse(taskID)
	if err != nil || id.String() != taskID {
		return recordingKey{}, errors.New("OnCPU recording requires a canonical task UUID")
	}
	return recordingKey{TaskID: taskID, Source: "native.oncpu", Version: 1}, nil
}

func (k recordingKey) prefix() string {
	return k.TaskID + ":" + k.Source + ":" + strconv.Itoa(k.Version) + ":"
}

// RecordingInfo identifies a published capture without reading its payload.
// Node identity comes from the receiving Agent, not the Job routing address.
type RecordingInfo struct {
	TaskID    string
	Region    string
	Hostname  string
	TimeRange *profiling.RecordingTimeRange
}

type recordingDocument struct {
	Region   string `json:"region,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	recordingKey
	BlockNo    *int   `json:"block_no,omitempty"`
	Payload    []byte `json:"payload,omitempty"`
	BlockCount int    `json:"block_count,omitempty"`
	*profiling.RecordingCommit
}

func (d *recordingDocument) id() string {
	if d.BlockNo == nil {
		return d.prefix() + "published"
	}
	return d.prefix() + "block:" + strconv.Itoa(*d.BlockNo)
}

type recordingMapper struct{}

func (recordingMapper) ID(d *recordingDocument) string                    { return d.id() }
func (recordingMapper) Encode(d *recordingDocument) ([]byte, error)       { return json.Marshal(d) }
func (recordingMapper) Fields(*recordingDocument) (map[string]any, error) { return nil, nil }
func (recordingMapper) Indexes() []driver.Index                           { return nil }

func (recordingMapper) Decode(record driver.Record) (*recordingDocument, error) {
	var d recordingDocument
	if err := json.Unmarshal(record.Data, &d); err != nil {
		return nil, fmt.Errorf("decode recording %s: %w", record.ID, err)
	}
	if d.id() != record.ID {
		return nil, fmt.Errorf("recording document identity mismatch for %s", record.ID)
	}
	if d.BlockNo != nil {
		if *d.BlockNo < 0 || len(d.Payload) == 0 || len(d.Payload) > recordingBlockSize ||
			d.RecordingCommit != nil || d.BlockCount != 0 {
			return nil, fmt.Errorf("invalid recording block %s", record.ID)
		}
	} else if len(d.Payload) != 0 || d.RecordingCommit == nil || !validTimeRange(d.TimeRange) || d.TotalBytes <= 0 ||
		int64(d.BlockCount) != (d.TotalBytes-1)/recordingBlockSize+1 || len(d.SHA256) != sha256.Size*2 {
		return nil, fmt.Errorf("invalid recording publication %s", record.ID)
	}
	return &d, nil
}

// A duplicate or lost response can only be accepted after checking the actual
// document. Never retry with a different ID or overwrite an earlier upload.
func (s *RecordingStore) create(ctx context.Context, d *recordingDocument) error {
	err := s.documents.Save(ctx, d, driver.SaveOptions{Mode: driver.SaveModeCreateOnly})
	if err == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(err, driver.ErrAccessDenied) || errors.Is(err, driver.ErrEncodeFailed) {
		return err
	}
	saved, readErr := s.documents.Get(ctx, d.id())
	if readErr != nil {
		return fmt.Errorf("verify recording %s after failed create: %w", d.id(), errors.Join(err, readErr))
	}
	if !reflect.DeepEqual(saved, d) {
		return fmt.Errorf("different content for recording %s: %w", d.id(), driver.ErrConflict)
	}
	return nil
}

// RecordingWriter belongs to one connection. Abandoning it leaves any complete
// blocks unpublished. Only Commit can make a recording readable.
type RecordingWriter struct {
	region, hostname string
	store            *RecordingStore
	key              recordingKey
	digest           hash.Hash
	total            int64
	blocks           int
	pending          []byte
	closed           bool
}

func (s *RecordingStore) NewOnCPUWriter(taskID string, node *observation.Metadata) (*RecordingWriter, error) {
	key, err := onCPUKey(taskID)
	if err != nil {
		return nil, err
	}
	w := &RecordingWriter{store: s, key: key, digest: sha256.New()}
	if node != nil {
		w.region, w.hostname = node.Region, node.Hostname
	}
	return w, nil
}

func (w *RecordingWriter) Append(ctx context.Context, data []byte) error {
	if w.closed {
		return errors.New("recording writer closed")
	}
	if int64(len(data)) > profiling.MaxRecordingBytes-w.total {
		w.closed = true
		return ErrRecordingTooLarge
	}
	_, _ = w.digest.Write(data)
	w.total += int64(len(data))
	for len(data) > 0 {
		n := min(len(data), recordingBlockSize-len(w.pending))
		if len(w.pending)+n > cap(w.pending) {
			// Avoid retaining more than a block, even when append would round up.
			buf := make([]byte, len(w.pending), min(recordingBlockSize, max(2*cap(w.pending), len(w.pending)+n)))
			copy(buf, w.pending)
			w.pending = buf
		}
		w.pending = append(w.pending, data[:n]...)
		data = data[n:]
		if len(w.pending) == recordingBlockSize {
			if err := w.flush(ctx); err != nil {
				w.closed = true
				return err
			}
		}
	}
	return nil
}

func (w *RecordingWriter) flush(ctx context.Context) error {
	if err := w.store.create(ctx, &recordingDocument{
		recordingKey: w.key, BlockNo: &w.blocks, Payload: w.pending,
	}); err != nil {
		return err
	}
	w.blocks++
	w.pending = w.pending[:0]
	return nil
}

func validTimeRange(bounds *profiling.RecordingTimeRange) bool {
	return bounds == nil || (bounds.StartUnixNS >= 0 && bounds.StartUnixNS <= bounds.EndUnixNS)
}

func (w *RecordingWriter) Commit(ctx context.Context, commit profiling.RecordingCommit) error {
	if w.closed {
		return errors.New("recording writer closed")
	}
	w.closed = true
	if w.total == 0 || w.total != commit.TotalBytes || hex.EncodeToString(w.digest.Sum(nil)) != commit.SHA256 {
		return errors.New("recording length or SHA-256 mismatch")
	}
	if !validTimeRange(commit.TimeRange) {
		return errors.New("invalid recording time range")
	}
	if len(w.pending) > 0 {
		if err := w.flush(ctx); err != nil {
			return err
		}
	}
	return w.store.create(ctx, &recordingDocument{
		Region: w.region, Hostname: w.hostname,
		recordingKey: w.key, BlockCount: w.blocks, RecordingCommit: &commit,
	})
}

func (d *recordingDocument) info() RecordingInfo {
	return RecordingInfo{TaskID: d.TaskID, Region: d.Region, Hostname: d.Hostname, TimeRange: d.TimeRange}
}

// OnCPUInfo reads the publication directly, even before an index refresh.
func (s *RecordingStore) OnCPUInfo(ctx context.Context, taskID string) (*RecordingInfo, error) {
	publication, err := s.onCPUPublication(ctx, taskID)
	if err != nil {
		return nil, err
	}
	info := publication.info()
	return &info, nil
}

// SearchOnCPU visits only publications intersecting [start, end). Capture end
// is inclusive. Blocks and captures without a wall-clock projection cannot match.
func (s *RecordingStore) SearchOnCPU(ctx context.Context, filter *Filter, visit func([]RecordingInfo) error) error {
	q := driver.Query{
		Limit: filter.Limit, BatchSize: 200,
		Sorts: []driver.Sort{{Field: "time_range.start_unix_ns", Desc: true, UnmappedType: "long"}},
		Filters: []driver.Filter{
			{Field: "source", Op: driver.OpEq, Value: "native.oncpu"},
			{Field: "version", Op: driver.OpEq, Value: 1},
			{Field: "block_count", Op: driver.OpExists},
			{Field: "time_range.start_unix_ns", Op: driver.OpLt, Value: filter.EndTime.UnixNano()},
			{Field: "time_range.end_unix_ns", Op: driver.OpGte, Value: filter.StartTime.UnixNano()},
		},
	}
	if filter.Region != "" {
		q.Filters = append(q.Filters, driver.Filter{Field: "region", Op: driver.OpEq, Value: filter.Region})
	}
	if filter.Hostname != "" {
		q.Filters = append(q.Filters, driver.Filter{Field: "hostname", Op: driver.OpEq, Value: filter.Hostname})
	}
	return s.documents.Query(ctx, q, func(docs []*recordingDocument) error {
		batch := make([]RecordingInfo, 0, len(docs))
		for _, d := range docs {
			if d.BlockNo == nil && d.TimeRange != nil && d.Hostname != "" && d.Region != "" {
				batch = append(batch, d.info())
			}
		}
		if len(batch) == 0 {
			return nil
		}
		return visit(batch)
	})
}

func (s *RecordingStore) onCPUPublication(ctx context.Context, taskID string) (*recordingDocument, error) {
	key, err := onCPUKey(taskID)
	if err != nil {
		return nil, err
	}
	prefix := key.prefix()
	publication, err := s.documents.Get(ctx, prefix+"published")
	if errors.Is(err, driver.ErrNotFound) {
		return nil, ErrRecordingNotPublished
	}
	if err != nil {
		return nil, fmt.Errorf("get recording publication: %w", err)
	}
	if publication.recordingKey != key || publication.BlockNo != nil {
		return nil, errors.New("wrong recording publication")
	}
	return publication, nil
}

// ReadOnCPU checks the publication size before fetching any blocks.
// Direct GETs verify the entire recording independently of index refresh.
func (s *RecordingStore) ReadOnCPU(ctx context.Context, taskID string, maxBytes int64) ([]byte, error) {
	publication, err := s.onCPUPublication(ctx, taskID)
	if err != nil {
		return nil, err
	}
	key := publication.recordingKey
	prefix := key.prefix()
	if publication.TotalBytes > maxBytes {
		return nil, ErrRecordingTooLarge
	}
	// Do not reserve memory from an unverified total in storage.
	var data []byte
	for i := 0; i < publication.BlockCount; i++ {
		block, err := s.documents.Get(ctx, prefix+"block:"+strconv.Itoa(i))
		if err != nil {
			return nil, fmt.Errorf("get recording block %d: %w", i, err)
		}
		want := min(int64(recordingBlockSize), publication.TotalBytes-int64(len(data)))
		if block.recordingKey != key || block.BlockNo == nil || *block.BlockNo != i || int64(len(block.Payload)) != want {
			return nil, fmt.Errorf("invalid recording block %d", i)
		}
		data = append(data, block.Payload...)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != publication.SHA256 {
		return nil, errors.New("recording SHA-256 mismatch")
	}
	return data, nil
}
