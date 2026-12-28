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
	"encoding/json"
	"fmt"

	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	// Collection is the storage collection for profiling aggregation windows.
	Collection = "profiling_metadata"

	fieldID          = "id"
	fieldProfileType = "profile_data.profile_type"
)

type mapper struct{}

func (mapper) ID(document *Document) string {
	return document.ID
}

func (mapper) Encode(document *Document) ([]byte, error) {
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	if len(encoded) > types.MaxDocumentBytes {
		return nil, fmt.Errorf("profiling document exceeds the %d-byte limit", types.MaxDocumentBytes)
	}
	return encoded, nil
}

func (mapper) Decode(record driver.Record) (*Document, error) {
	var document Document
	if err := json.Unmarshal(record.Data, &document); err != nil {
		return nil, err
	}
	if err := document.validate(); err != nil {
		return nil, err
	}
	return &document, nil
}

func (mapper) Fields(document *Document) (map[string]any, error) {
	if err := document.validate(); err != nil {
		return nil, err
	}
	fields := map[string]any{
		fieldID:                              document.ID,
		types.DocumentFieldUploadedTimestamp: document.UploadedTimestamp,
		types.DocumentFieldStartedTimestamp:  *document.StartedTimestamp,
		types.DocumentFieldObservedTimestamp: *document.ObservedTimestamp,
		types.DocumentFieldTracerName:        document.TracerName,
		types.DocumentFieldTracerID:          document.TracerID,
		types.DocumentFieldTracerType:        document.TracerRunType,
		fieldProfileType:                     document.ProfileData.ProfileType,
	}
	if document.TaskID != "" {
		fields[types.DocumentFieldTaskID] = document.TaskID
	}
	document.Metadata.AddFields(fields)

	return fields, nil
}

func (mapper) Indexes() []driver.Index {
	return []driver.Index{
		{Field: fieldID},
		{Field: types.DocumentFieldTaskID},
		{Field: types.DocumentFieldTracerID},
		{Field: observation.FieldHostname},
		{Field: observation.FieldRegion},
		{Field: types.DocumentFieldUploadedTimestamp},
		{Field: types.DocumentFieldStartedTimestamp},
		{Field: types.DocumentFieldObservedTimestamp},
		{Field: observation.FieldContainerID},
		{Field: observation.FieldContainerName},
		{Field: observation.FieldContainerHostname},
		{Field: observation.FieldContainerNamespace},
		{Field: observation.FieldContainerType},
		{Field: observation.FieldContainerQoS},
		{Field: types.DocumentFieldTracerName},
		{Field: types.DocumentFieldTracerType},
		{Field: fieldProfileType},
	}
}
