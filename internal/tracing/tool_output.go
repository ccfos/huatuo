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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	domain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

// OutputMeta identifies the producer's task and capture type.
type OutputMeta struct {
	TracerTaskID string
	TracerType   string
}

// PreparedOutput carries an observation and an optional notification for a waiting producer.
type PreparedOutput struct {
	Event     *WriteRequest
	AfterSave func(error)
}

type prepareOutput func(*toolstream.Request[json.RawMessage]) (PreparedOutput, error)

var (
	outputMu    sync.Mutex
	toolOutputs = make(map[string]prepareOutput)
)

// Register binds a tool's native sample type to its observation converter during startup.
func Register[T any](name string, prepare func(OutputMeta, *T) (PreparedOutput, error)) {
	outputMu.Lock()
	defer outputMu.Unlock()
	if name == "" || prepare == nil {
		panic("tracing: tool output registration requires a name and converter")
	}
	if _, exists := toolOutputs[name]; exists {
		panic("tracing: duplicate tool output registration: " + name)
	}
	toolOutputs[name] = func(req *toolstream.Request[json.RawMessage]) (PreparedOutput, error) {
		return decodeOutput(req, prepare)
	}
}

func decodeStreamMetadata(data []byte, taskID string) (domain.StreamMetadata, error) {
	var metadata domain.StreamMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return metadata, fmt.Errorf("decode tracing stream metadata: %w", err)
	}
	if err := metadata.Validate(); err != nil {
		return metadata, fmt.Errorf("validate tracing stream metadata: %w", err)
	}
	if metadata.TracerType == types.TracerRunTypeEvent && taskID != "" {
		return metadata, errors.New("event stream cannot carry a task ID")
	}
	if metadata.TracerType != types.TracerRunTypeEvent && taskID == "" {
		return metadata, errors.New("tracing stream requires a task ID")
	}
	return metadata, nil
}

func decodeOutput[T any](req *toolstream.Request[json.RawMessage], prepare func(OutputMeta, *T) (PreparedOutput, error)) (PreparedOutput, error) {
	metadata, err := decodeStreamMetadata(req.Metadata, req.ID)
	if err != nil {
		return PreparedOutput{}, err
	}
	// Toolstream owns the raw JSON, so raw converters can retain it directly.
	sample, isRaw := any(req.Data).(*T)
	if !isRaw {
		if err := json.Unmarshal(*req.Data, &sample); err != nil {
			return PreparedOutput{}, fmt.Errorf("decode %s sample: %w", req.ToolName, err)
		}
	}
	if sample == nil {
		return PreparedOutput{}, errors.New("tracing output requires a native sample")
	}
	out, err := prepare(OutputMeta{TracerTaskID: req.ID, TracerType: metadata.TracerType}, sample)
	if err != nil || out.Event == nil {
		return out, err
	}
	event := out.Event
	event.TracerTaskID = req.ID
	event.TracerRunType = metadata.TracerType
	if event.ObservedTimestamp.IsZero() {
		return out, fmt.Errorf("%s output requires a sample observation timestamp", req.ToolName)
	}
	if metadata.TracerType == types.TracerRunTypeEvent {
		event.StartedTimestamp = timeutil.Timestamp{}
	} else {
		event.StartedTimestamp = timeutil.Timestamp{Time: time.Unix(0, metadata.TracerStartedUnixNano).UTC()}
	}
	return out, nil
}

// A running receiver sees the converter table that was complete when it started.
func registeredOutputs() map[string]prepareOutput {
	outputMu.Lock()
	defer outputMu.Unlock()
	return maps.Clone(toolOutputs)
}
