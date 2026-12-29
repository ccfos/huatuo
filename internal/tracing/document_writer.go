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
	"errors"
	"sync/atomic"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

// WriteRequest carries one heterogeneous tracing event.
type WriteRequest struct {
	TracerTaskID            string                `json:"tracer_task_id,omitempty"`
	TracerName              string                `json:"tracer_name,omitempty"`
	TracerID                string                `json:"tracer_id,omitempty"`
	ContainerID             string                `json:"container_id,omitempty"`
	ContainerMetadata       *observation.Metadata `json:"container_metadata,omitempty"` // Use the captured metadata without looking up ContainerID.
	StartedTimestamp        timeutil.Timestamp    `json:"started_timestamp,omitempty"`
	ObservedTimestamp       timeutil.Timestamp    `json:"observed_timestamp,omitempty"`
	KernelObservedTimestamp timeutil.Timestamp    `json:"kernel_observed_timestamp,omitempty"`
	TracerData              any                   `json:"tracer_data,omitempty"`
	TracerRunType           string                `json:"tracer_type,omitempty"`
}

// UnmarshalJSON preserves arbitrary event payloads without converting integer values to floats.
func (r *WriteRequest) UnmarshalJSON(data []byte) error {
	type event WriteRequest
	decoded := struct {
		*event
		TracerData json.RawMessage `json:"tracer_data"`
	}{event: (*event)(r)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	r.TracerData = decoded.TracerData
	return nil
}

// DocumentWriter enriches observations for the configured tracing store.
type DocumentWriter struct {
	store     *tracingstore.Store
	documents *document.Builder
}

var configuredWriter atomic.Pointer[DocumentWriter]

// EnableDocumentWriter installs the process-wide writer used by registered tracers.
func EnableDocumentWriter(store *tracingstore.Store, documents *document.Builder) (*DocumentWriter, error) {
	if store == nil {
		return nil, errors.New("enable tracing document writer: store is required")
	}
	if documents == nil {
		return nil, errors.New("enable tracing document writer: document builder is required")
	}
	writer := &DocumentWriter{
		store:     store,
		documents: documents,
	}
	configuredWriter.Store(writer)
	return writer, nil
}

// DisableDocumentWriter disables tracing document persistence.
func DisableDocumentWriter() {
	configuredWriter.Store(nil)
}

// Save enriches and publishes tracing data when the process-wide writer is enabled.
func Save(request *WriteRequest) error {
	return SaveContext(context.Background(), request)
}

// SaveContext enriches and publishes tracing data with caller cancellation.
func SaveContext(ctx context.Context, request *WriteRequest) error {
	current := configuredWriter.Load()
	if current == nil {
		return nil
	}
	doc, err := current.buildDocument(request)
	if err != nil {
		return err
	}
	return current.store.SaveContext(ctx, doc)
}

func (current *DocumentWriter) buildDocument(request *WriteRequest) (*tracingstore.Document, error) {
	if request == nil {
		return nil, errors.New("save tracing event: write request is required")
	}
	tracerID := request.TracerID
	if tracerID == "" {
		tracerID = observation.NewID()
	}
	runType := request.TracerRunType
	if runType == "" {
		runType = types.TracerRunTypeEvent
	}
	taskID := request.TracerTaskID
	switch runType {
	case types.TracerRunTypeEvent:
		taskID = tracerID
	case types.TracerRunTypeAutotracing:
		if taskID == "" {
			taskID = tracerID
		}
	case types.TracerRunTypeTracing:
		if taskID == "" {
			return nil, errors.New("tracing output requires a tracer task ID")
		}
	}
	metadata, err := current.documents.Build(&document.Input{
		TracerName:              request.TracerName,
		TracerTaskID:            taskID,
		TracerID:                tracerID,
		ContainerID:             request.ContainerID,
		ContainerMetadata:       request.ContainerMetadata,
		StartedTimestamp:        request.StartedTimestamp,
		ObservedTimestamp:       request.ObservedTimestamp,
		KernelObservedTimestamp: request.KernelObservedTimestamp,
		TracerRunType:           runType,
	})
	if err != nil {
		return nil, err
	}
	return &tracingstore.Document{
		Document:   metadata,
		TracerData: request.TracerData,
	}, nil
}
