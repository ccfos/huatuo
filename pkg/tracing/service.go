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
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/pkg/types"
)

// StoreServiceName routes remote output independently of its source tool.
const StoreServiceName = "tracing_store_service"

// StreamMetadata fixes execution identity for all samples on one connection.
type StreamMetadata struct {
	TracerType            string `json:"tracer_type"`
	TracerStartedUnixNano int64  `json:"started_unix_nano,omitempty"`
}

func (m StreamMetadata) Validate() error {
	if err := ValidateTracerType(m.TracerType); err != nil {
		return err
	}
	if m.TracerType == types.TracerRunTypeEvent {
		if m.TracerStartedUnixNano != 0 {
			return errors.New("event stream cannot carry an execution start timestamp")
		}
		return nil
	}
	if m.TracerStartedUnixNano <= 0 {
		return errors.New("tracing stream requires a positive execution start timestamp")
	}
	return nil
}

// ValidateTracerType checks the classifications accepted from tracing tools.
func ValidateTracerType(value string) error {
	switch value {
	case types.TracerRunTypeTracing, types.TracerRunTypeAutotracing, types.TracerRunTypeEvent:
		return nil
	default:
		return fmt.Errorf("invalid tracer type %q: expected tracing, event or autotracing", value)
	}
}
