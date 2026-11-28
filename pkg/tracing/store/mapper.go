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
	"encoding/json"
	"fmt"

	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	// Collection is the storage collection for tracing documents.
	Collection = "tracing_documents"

	// fieldRecordID mirrors tracer_id for compatibility with existing queries.
	fieldRecordID = "record_id"
)

type mapper struct{}

func (mapper) ID(document *Document) string {
	return document.TracerID
}

func (mapper) Encode(document *Document) ([]byte, error) {
	return json.Marshal(document)
}

func (mapper) Decode(record driver.Record) (*Document, error) {
	// Keep raw payload bytes so decoding heterogeneous data cannot round integers.
	var stored struct {
		types.Document
		TracerData json.RawMessage `json:"tracer_data"`
	}
	if err := json.Unmarshal(record.Data, &stored); err != nil {
		return nil, err
	}
	document := Document{
		Document:   stored.Document,
		TracerData: stored.TracerData,
	}

	if err := document.validate(); err != nil {
		return nil, err
	}
	var value any
	switch stored.TracerName {
	case types.TracerNameDropwatch:
		value = &types.DropWatchTracing{}
	case types.TracerNameTCPRetransmit:
		value = &types.TCPRetransmitTracing{}
	case types.TracerNameBlkDeviceHealth:
		value = &types.BlkDeviceHealthEvent{}
	case types.TracerNameIOTracing:
		value = &types.IOPayload{}
	default:
		return nil, fmt.Errorf("%w: tracing payload %q", driver.ErrUnsupported, stored.TracerName)
	}
	if len(stored.TracerData) == 0 || bytes.Equal(bytes.TrimSpace(stored.TracerData), []byte("null")) {
		return nil, fmt.Errorf("stored %s tracing data is missing", stored.TracerName)
	}
	if err := json.Unmarshal(stored.TracerData, value); err != nil {
		return nil, fmt.Errorf("decode %s tracing data: %w", stored.TracerName, err)
	}
	return &document, nil
}

func (mapper) Fields(document *Document) (map[string]any, error) {
	fields := map[string]any{
		fieldRecordID:                        document.TracerID,
		types.DocumentFieldUploadedTimestamp: document.UploadedTimestamp,
		types.DocumentFieldTracerName:        document.TracerName,
		types.DocumentFieldTracerID:          document.TracerID,
		types.DocumentFieldTracerType:        document.TracerRunType,
	}
	document.Metadata.AddFields(fields)
	if document.StartedTimestamp != nil {
		fields[types.DocumentFieldStartedTimestamp] = *document.StartedTimestamp
	}
	if document.ObservedTimestamp != nil {
		fields[types.DocumentFieldObservedTimestamp] = *document.ObservedTimestamp
	}
	if document.KernelObservedTimestamp != nil {
		fields[types.DocumentFieldKernelObservedTimestamp] = *document.KernelObservedTimestamp
	}
	return fields, nil
}

func (mapper) Indexes() []driver.Index {
	return []driver.Index{
		{Field: fieldRecordID},
		{Field: observation.FieldHostname},
		{Field: observation.FieldRegion},
		{Field: types.DocumentFieldUploadedTimestamp},
		{Field: types.DocumentFieldStartedTimestamp},
		{Field: types.DocumentFieldObservedTimestamp},
		{Field: types.DocumentFieldKernelObservedTimestamp},
		{Field: observation.FieldContainerID},
		{Field: observation.FieldContainerName},
		{Field: observation.FieldContainerHostname},
		{Field: observation.FieldContainerNamespace},
		{Field: observation.FieldContainerType},
		{Field: observation.FieldContainerQoS},
		{Field: types.DocumentFieldTracerName},
		{Field: types.DocumentFieldTracerID},
		{Field: types.DocumentFieldTracerType},
	}
}
