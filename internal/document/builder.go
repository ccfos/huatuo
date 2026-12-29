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

// Package document constructs metadata shared by persisted observations.
package document

import (
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

// Input contains fields supplied by an observation producer.
type Input struct {
	TracerTaskID            string
	TracerName              string
	TracerID                string
	ContainerID             string
	ContainerMetadata       *observation.Metadata // Use the captured metadata without looking up ContainerID.
	StartedTimestamp        timeutil.Timestamp
	ObservedTimestamp       timeutil.Timestamp
	KernelObservedTimestamp timeutil.Timestamp
	TracerRunType           string
}

// Builder enriches observation metadata with Node and container fields.
type Builder struct {
	metadata observation.Metadata
}

// New binds node metadata shared with metric collection.
func New(metadata *observation.Metadata) *Builder {
	return &Builder{metadata: observation.Metadata{
		Region:   metadata.Region,
		Hostname: metadata.Hostname,
	}}
}

// Build creates shared document metadata and resolves optional container fields.
func (b *Builder) Build(input *Input) (types.Document, error) {
	if b == nil {
		return types.Document{}, errors.New("document builder is required")
	}
	if input == nil {
		return types.Document{}, errors.New("document input is required")
	}
	metadata := types.Document{
		Metadata:      b.metadata,
		TracerTaskID:  input.TracerTaskID,
		TracerName:    input.TracerName,
		TracerID:      input.TracerID,
		TracerRunType: input.TracerRunType,
	}
	if !input.StartedTimestamp.IsZero() {
		startedTimestamp := input.StartedTimestamp
		metadata.StartedTimestamp = &startedTimestamp
	}
	if !input.ObservedTimestamp.IsZero() {
		observedTimestamp := input.ObservedTimestamp
		metadata.ObservedTimestamp = &observedTimestamp
	}
	if !input.KernelObservedTimestamp.IsZero() {
		kernelObservedTimestamp := input.KernelObservedTimestamp
		metadata.KernelObservedTimestamp = &kernelObservedTimestamp
	}
	switch {
	case input.ContainerMetadata != nil:
		metadata.Metadata = *input.ContainerMetadata
	case input.ContainerID != "":
		container, err := pod.ContainerByID(input.ContainerID)
		if err != nil {
			return types.Document{}, fmt.Errorf("get container %q: %w", input.ContainerID, err)
		}
		if container == nil {
			return types.Document{}, fmt.Errorf("container %q not found", input.ContainerID)
		}

		metadata.Metadata = container.ObservationMetadata()
	default:
		return metadata, nil
	}

	metadata.Region = b.metadata.Region
	metadata.Hostname = b.metadata.Hostname

	return metadata, nil
}
