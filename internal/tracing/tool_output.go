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
	TaskID     string
	TracerType string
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

// Decode the metadata and the registered native type in one JSON pass.
func decodeOutput[T any](req *toolstream.Request[json.RawMessage], prepare func(OutputMeta, *T) (PreparedOutput, error)) (PreparedOutput, error) {
	var frame domain.Output[*T]
	if err := json.Unmarshal(*req.Data, &frame); err != nil {
		return PreparedOutput{}, fmt.Errorf("decode %s output: %w", req.ToolName, err)
	}
	if err := domain.ValidateTracerType(frame.TracerType); err != nil {
		return PreparedOutput{}, err
	}
	if frame.Sample == nil {
		return PreparedOutput{}, errors.New("tracing output requires a native sample")
	}
	out, err := prepare(OutputMeta{TaskID: req.TaskID, TracerType: frame.TracerType}, frame.Sample)
	if err != nil || out.Event == nil {
		return out, err
	}
	if frame.TracerType != types.TracerRunTypeEvent && frame.TracerStartedUnixNano <= 0 {
		return out, errors.New("tracing output requires an execution start timestamp")
	}
	if frame.TracerType == types.TracerRunTypeEvent && frame.TracerStartedUnixNano != 0 {
		return out, errors.New("event output cannot carry an execution start timestamp")
	}
	event := out.Event
	event.TaskID = req.TaskID
	event.TracerRunType = frame.TracerType
	if event.ObservedTimestamp.IsZero() {
		return out, fmt.Errorf("%s output requires a sample observation timestamp", req.ToolName)
	}
	if frame.TracerType == types.TracerRunTypeEvent {
		event.StartedTimestamp = timeutil.Timestamp{}
	} else {
		event.StartedTimestamp = timeutil.Timestamp{Time: time.Unix(0, frame.TracerStartedUnixNano).UTC()}
	}
	return out, nil
}

// A running receiver sees the converter table that was complete when it started.
func registeredOutputs() map[string]prepareOutput {
	outputMu.Lock()
	defer outputMu.Unlock()
	return maps.Clone(toolOutputs)
}
