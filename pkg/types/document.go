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

package types

import (
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
)

// MaxDocumentBytes bounds a stored on-demand observation after business conversion.
// The page budget reserves the same amount for normalized metadata and framing.
const MaxDocumentBytes = 32 << 20

// MaxPageBytes leaves room for one bounded document and response metadata.
const MaxPageBytes = 2 * MaxDocumentBytes

const (
	// TracerRunTypeProfiling identifies an API-requested profiling observation.
	TracerRunTypeProfiling = "profiling"
	// TracerRunTypeTracing identifies stored observations explicitly classified as tracing.
	TracerRunTypeTracing = "tracing"
	// TracerRunTypeAutotracing identifies an automatically triggered observation.
	TracerRunTypeAutotracing = "autotracing"
	// TracerRunTypeEvent identifies an event-triggered observation.
	TracerRunTypeEvent = "event"
)

// Document field names are shared so storage indexes cannot drift from the
// serialized contract.
const (
	DocumentFieldUploadedTimestamp       = "uploaded_timestamp"
	DocumentFieldStartedTimestamp        = "started_timestamp"
	DocumentFieldObservedTimestamp       = "observed_timestamp"
	DocumentFieldKernelObservedTimestamp = "kernel_observed_timestamp"
	DocumentFieldTracerName              = "tracer_name"
	DocumentFieldTracerID                = "tracer_id"
	DocumentFieldTaskID                  = "task_id"
	DocumentFieldTracerType              = "tracer_type"
)

// Document contains fields shared by persisted tracing and profiling documents.
//
// Its timestamps have distinct owners and must not be used as fallbacks for one
// another:
//   - UploadedTimestamp is assigned by storage immediately before persistence.
//   - StartedTimestamp is supplied by profiling, tracing, and autotracing
//     producers and identifies the start of the execution shared by its outputs.
//   - ObservedTimestamp marks the observation time of an event, snapshot or profile window.
//   - KernelObservedTimestamp is optional and marks when the kernel observed the
//     event, converted from the host monotonic clock to UTC by the producer.
//
// TracerRunType determines which producer-owned timestamp is required.
type Document struct {
	observation.Metadata

	UploadedTimestamp       timeutil.Timestamp  `json:"uploaded_timestamp"`
	StartedTimestamp        *timeutil.Timestamp `json:"started_timestamp,omitempty"`
	ObservedTimestamp       *timeutil.Timestamp `json:"observed_timestamp,omitempty"`
	KernelObservedTimestamp *timeutil.Timestamp `json:"kernel_observed_timestamp,omitempty"`

	TaskID        string `json:"task_id,omitempty"`
	TracerName    string `json:"tracer_name,omitempty"`
	TracerID      string `json:"tracer_id,omitempty"`
	TracerRunType string `json:"tracer_type,omitempty"`
}

// Validate checks the timestamp invariant selected by TracerRunType.
func (d *Document) Validate() error {
	if d == nil {
		return errors.New("document is required")
	}
	if d.UploadedTimestamp.IsZero() {
		return errors.New("document uploaded timestamp is required")
	}

	switch d.TracerRunType {
	case TracerRunTypeProfiling, TracerRunTypeTracing, TracerRunTypeAutotracing:
		if d.StartedTimestamp == nil || d.StartedTimestamp.IsZero() {
			return fmt.Errorf("document started timestamp is required for tracer type %q", d.TracerRunType)
		}
	case TracerRunTypeEvent:
		if d.StartedTimestamp != nil {
			return errors.New("event document cannot carry an execution start timestamp")
		}
	default:
		return fmt.Errorf("document tracer type %q is not supported", d.TracerRunType)
	}
	if d.TracerRunType != TracerRunTypeAutotracing && (d.ObservedTimestamp == nil || d.ObservedTimestamp.IsZero()) {
		return fmt.Errorf("document observed timestamp is required for tracer type %q", d.TracerRunType)
	}

	return nil
}
