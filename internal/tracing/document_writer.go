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
	"errors"
	"sync/atomic"

	"github.com/ccfos/huatuo/internal/timeutil"

	"github.com/rs/xid"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

// WriteRequest carries one heterogeneous tracing event.
type WriteRequest struct {
	TaskID                  string
	TracerName              string
	TracerID                string
	ContainerID             string
	ContainerMetadata       *observation.Metadata // Use the captured metadata without looking up ContainerID.
	StartedTimestamp        timeutil.Timestamp
	ObservedTimestamp       timeutil.Timestamp
	KernelObservedTimestamp timeutil.Timestamp
	TracerData              any
	TracerRunType           string
}

type documentWriter struct {
	store     *tracingstore.Store
	documents *document.Builder
}

var configuredWriter atomic.Pointer[documentWriter]

// EnableDocumentWriter installs the process-wide writer used by registered tracers.
func EnableDocumentWriter(store *tracingstore.Store, documents *document.Builder) error {
	if store == nil {
		return errors.New("enable tracing document writer: store is required")
	}
	if documents == nil {
		return errors.New("enable tracing document writer: document builder is required")
	}
	configuredWriter.Store(&documentWriter{store: store, documents: documents})
	return nil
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
	if request == nil {
		return errors.New("save tracing event: write request is required")
	}
	tracerID := request.TracerID
	if tracerID == "" {
		tracerID = xid.New().String()
	}
	runType := request.TracerRunType
	if runType == "" {
		runType = types.TracerRunTypeEvent
	}
	metadata, err := current.documents.Build(&document.Input{
		TaskID:                  request.TaskID,
		TracerName:              request.TracerName,
		TracerID:                tracerID,
		ContainerID:             request.ContainerID,
		ContainerMetadata:       request.ContainerMetadata,
		StartedTimestamp:        request.StartedTimestamp,
		ObservedTimestamp:       request.ObservedTimestamp,
		KernelObservedTimestamp: request.KernelObservedTimestamp,
		TracerRunType:           runType,
	})
	if err != nil {
		return err
	}
	return current.store.SaveContext(ctx, &tracingstore.Document{
		Document:   metadata,
		TracerData: request.TracerData,
	})
}
