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

package profiling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

type recordingReceiver struct {
	node   *observation.Metadata
	store  *profilingstore.RecordingStore
	writer *profilingstore.RecordingWriter
}

func (r *recordingReceiver) handle(ctx context.Context, req *toolstream.Request[[]byte]) error {
	// Toolstream reports the first failure on commit. Drain without further writes.
	if req.PriorErr != nil || req.Err != nil {
		return nil
	}
	if r.writer == nil {
		if req.ToolName != "profiler" || req.Version != profiling.RecordingServiceVersion {
			return fmt.Errorf("unsupported recording source %q version %q", req.ToolName, req.Version)
		}
		writer, err := r.store.NewOnCPUWriter(req.TaskID, r.node)
		if err != nil {
			return err
		}
		r.writer = writer
	}
	if req.End != req.Commit {
		return errors.New("recording requires end and commit together")
	}
	if req.Data == nil || len(*req.Data) == 0 || len(*req.Data) > profiling.MaxRecordingFrameBytes {
		return fmt.Errorf("recording frame must contain 1 to %d bytes", profiling.MaxRecordingFrameBytes)
	}
	// Session cancellation covers server shutdown but not a disconnected peer.
	ctx, cancel := context.WithTimeout(ctx, toolstream.DefaultSendTimeout)
	defer cancel()
	if !req.Commit {
		return r.writer.Append(ctx, *req.Data)
	}
	var commit profiling.RecordingCommit
	if err := json.Unmarshal(*req.Data, &commit); err != nil {
		return fmt.Errorf("decode recording commit: %w", err)
	}
	return r.writer.Commit(ctx, commit)
}
