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

// Package profiling constructs and persists profiling results.
package profiling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/log"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"
)

// DocumentWriter persists profiling documents received over Toolstream.
type DocumentWriter struct {
	store     *profilingstore.Store
	documents *document.Builder
}

// NewDocumentWriter creates a profiling document writer.
func NewDocumentWriter(
	store *profilingstore.Store,
	documents *document.Builder,
) (*DocumentWriter, error) {
	if store == nil {
		return nil, errors.New("create profiling document writer: store is required")
	}

	if documents == nil {
		return nil, errors.New("create profiling document writer: document builder is required")
	}

	return &DocumentWriter{
		store:     store,
		documents: documents,
	}, nil
}

// Handle persists each supplied window even after earlier failures. Only an
// error-free task may publish its completion marker.
func (w *DocumentWriter) Handle(ctx context.Context, request *toolstream.Request[types.ProfilingWindow]) error {
	if request == nil {
		return errors.New("profiling result request is required")
	}

	if request.ToolName == "" {
		return errors.New("profiling result tool name is required")
	}

	if err := observation.ValidateID(request.ID); err != nil {
		return fmt.Errorf("profiling tracer_task_id: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if request.Data != nil {
		if err := w.writeWindow(ctx, request); err != nil {
			return err
		}
	}

	if request.End && !request.Commit {
		return errors.New("profiling result stream ended without commit")
	}

	if !request.Commit || request.PriorFailed || request.Err != nil {
		return nil
	}

	if !request.End {
		return errors.New("profiling commit requires end")
	}

	started := time.Now()
	err := w.store.Commit(ctx, request.ID)
	log.Debugf("profiling publication commit: tracer_task_id=%s elapsed=%s error=%v", request.ID, time.Since(started), err)
	if err != nil {
		return &toolstream.FinalizeError{Err: err}
	}
	return nil
}

func (w *DocumentWriter) writeWindow(ctx context.Context, request *toolstream.Request[types.ProfilingWindow]) error {
	window := request.Data

	if err := observation.ValidateID(window.TracerID); err != nil {
		return fmt.Errorf("profiling window tracer_id: %w", err)
	}
	if window.ProfileType == "" {
		return errors.New("profiling window profile type is required")
	}

	if window.Profile == nil {
		return errors.New("profiling window profile is required")
	}

	if window.TracerStartedUnixNano <= 0 {
		return errors.New("profiling execution start timestamp is required")
	}
	if window.Profile.TimeNanos <= 0 {
		return errors.New("profiling window observation timestamp is required")
	}

	metadata, err := w.documents.Build(&document.Input{
		TracerName:        request.ToolName,
		TracerID:          window.TracerID,
		TracerTaskID:      request.ID,
		ContainerID:       window.ContainerID,
		StartedTimestamp:  timeutil.Timestamp{Time: time.Unix(0, window.TracerStartedUnixNano).UTC()},
		ObservedTimestamp: timeutil.Timestamp{Time: time.Unix(0, window.Profile.TimeNanos).UTC()},
		TracerRunType:     types.TracerRunTypeProfiling,
	})
	if err != nil {
		return err
	}

	document := &profilingstore.Document{
		Document: metadata,
		ProfileData: &profilingstore.ProfileData{
			ProfileType: window.ProfileType,
			Profile:     window.Profile,
			Metrics: &profilingstore.Metrics{
				DroppedSamples: window.DroppedSamples,
			},
		},
	}

	started := time.Now()
	err = w.store.SaveSync(ctx, document)
	log.Debugf("profiling window storage: tracer_task_id=%s elapsed=%s error=%v", request.ID, time.Since(started), err)
	return err
}

// HandleStream dispatches business schemas independently of Toolstream framing.
func (w *DocumentWriter) HandleStream(ctx context.Context, request *toolstream.Request[json.RawMessage]) error {
	if request == nil {
		return errors.New("profiling result request is required")
	}

	if request.Version != profiling.AggregationWindowVersion {
		return fmt.Errorf("unsupported profiling business version %q", request.Version)
	}

	decoded := &toolstream.Request[types.ProfilingWindow]{
		ServiceName: request.ServiceName,
		ToolName:    request.ToolName,
		Version:     request.Version,
		ID:          request.ID,
		End:         request.End,
		Commit:      request.Commit,
		PriorFailed: request.PriorFailed,
		Err:         request.Err,
	}
	if request.Data != nil {
		if err := observation.ValidateID(request.ID); err != nil {
			return fmt.Errorf("profiling tracer_task_id: %w", err)
		}
		started := time.Now()
		log.Debugf("profiling window received: tracer_task_id=%s bytes=%d", request.ID, len(*request.Data))
		decoder := json.NewDecoder(bytes.NewReader(*request.Data))
		decoder.DisallowUnknownFields()
		var window types.AggregationWindow
		if err := decoder.Decode(&window); err != nil {
			return fmt.Errorf("decode profiling aggregation window: %w", err)
		}

		if err := observation.ValidateID(window.TracerID); err != nil {
			return fmt.Errorf("profiling window tracer_id: %w", err)
		}
		if err := profilewindow.Validate(&window); err != nil {
			return err
		}

		profile, err := profilewindow.BuildProfile(ctx, &window)
		if err != nil {
			return err
		}

		decoded.Data = &types.ProfilingWindow{
			TracerID:              window.TracerID,
			TracerStartedUnixNano: window.TracerStartedUnixNano,
			ContainerID:           window.ContainerID,
			ProfileType:           window.ProfileType,
			Profile:               profile,
			DroppedSamples:        window.DroppedSamples,
		}
		log.Debugf("profiling window decoded: tracer_task_id=%s elapsed=%s", request.ID, time.Since(started))
	}

	return w.Handle(ctx, decoded)
}
