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
	"fmt"
	"time"

	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
)

type streamReceiver struct {
	writer  *DocumentWriter
	outputs map[string]prepareOutput
}

func (r *streamReceiver) HandleStream(ctx context.Context, req *toolstream.Request[json.RawMessage]) error {
	if req.ToolName == "" {
		return errors.New("tracing output requires a tool name")
	}
	if req.ID != "" {
		if err := observation.ValidateID(req.ID); err != nil {
			return fmt.Errorf("tracing tracer_task_id: %w", err)
		}
	}
	switch req.SyncMode {
	case toolstream.SyncModeAsync:
		if req.Commit {
			return errors.New("asynchronous tracing output cannot commit")
		}
	case toolstream.SyncModeSync:
		if req.End && !req.Commit {
			return errors.New("synchronous tracing output ended without commit")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid tracing sync mode %d: expected async or sync", req.SyncMode)
	}
	if req.Err != nil {
		return nil
	}
	var out PreparedOutput
	var err error
	if req.Data != nil {
		out, err = r.prepare(req)
	} else {
		_, err = decodeStreamMetadata(req.Metadata, req.ID)
	}
	if err == nil {
		switch {
		case out.Event != nil:
			err = r.save(ctx, out.Event, req.SyncMode)
		case req.Commit && !req.PriorFailed:
			if failure := r.writer.store.RequireBackend(); failure != nil {
				err = &toolstream.FinalizeError{Err: failure}
			}
		}
	}
	if out.AfterSave != nil {
		out.AfterSave(err)
	}
	return err
}

func (r *streamReceiver) prepare(req *toolstream.Request[json.RawMessage]) (PreparedOutput, error) {
	if prepare := r.outputs[req.ToolName]; prepare != nil {
		return prepare(req)
	}
	return decodeOutput(req, func(_ OutputMeta, sample *json.RawMessage) (PreparedOutput, error) {
		var metadata struct {
			ObservedTimestamp timeutil.Timestamp `json:"observed_timestamp"`
		}
		if err := json.Unmarshal(*sample, &metadata); err != nil {
			return PreparedOutput{}, fmt.Errorf("decode %s sample timestamp: %w", req.ToolName, err)
		}
		return PreparedOutput{Event: &WriteRequest{TracerName: req.ToolName, ObservedTimestamp: metadata.ObservedTimestamp, TracerData: *sample}}, nil
	})
}

func (r *streamReceiver) save(ctx context.Context, event *WriteRequest, mode toolstream.SyncMode) error {
	doc, err := r.writer.buildDocument(event)
	if err != nil {
		return err
	}
	if mode == toolstream.SyncModeSync {
		writeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return r.writer.store.SaveSync(writeCtx, doc)
	}
	return r.writer.store.SaveContext(ctx, doc)
}
