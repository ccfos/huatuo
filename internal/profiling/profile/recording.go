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

package profile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"time"

	output "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/perfetto"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

// At 512 busy CPUs and 99 Hz a 100 ms burst takes about 20 full batches.
const recordingQueueCapacity = 32

type recordingTask struct {
	collector   Collector[*pipeline.OnCPUBatch]
	frequencyHz int
	clock       *CaptureClock
}

// OnCPURecording delivers native hits without constructing a window pipeline.
func OnCPURecording(c Collector[*pipeline.OnCPUBatch], frequencyHz int, clock *CaptureClock) Task {
	return &recordingTask{collector: c, frequencyHz: frequencyHz, clock: clock}
}

func (task *recordingTask) run(ctx context.Context, cfg RunConfig, meta *ProfilerMeta, timeout time.Duration) (returnErr error) {
	if cfg.OutputFormat != output.FormatRemoteStore || task.clock == nil {
		return errors.New("OnCPU recording requires remote-store and a capture clock")
	}
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath: cfg.OutputDestination, ServiceName: profiling.RecordingServiceName,
		Version: profiling.RecordingServiceVersion, ToolName: meta.ToolName, TaskID: cfg.ID,
	})
	if err != nil {
		return fmt.Errorf("connect OnCPU recording service: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, client.Close()) }()
	defer task.clock.stopSampling()

	delivery := &recordingOutput{
		task: task, client: client, id: cfg.ID,
		batches: make(chan *pipeline.OnCPUBatch, recordingQueueCapacity), done: make(chan error, 1),
	}
	return runCollection(ctx, cfg, task.collector, delivery, timeout)
}

type recordingOutput struct {
	task    *recordingTask
	client  *toolstream.Client
	id      string
	batches chan *pipeline.OnCPUBatch
	done    chan error
	hits    int
}

func (r *recordingOutput) start(ctx context.Context, cancel context.CancelCauseFunc) {
	go func() {
		err := r.record(ctx)
		if err != nil {
			cancel(err)
		}
		r.done <- err
	}()
}

func (r *recordingOutput) enqueue(ctx context.Context, batch *pipeline.OnCPUBatch) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := batch.Validate(); err != nil {
		return err
	}
	if len(batch.Hits) != 0 && batch.FrequencyHz != r.task.frequencyHz {
		return fmt.Errorf("OnCPU frequency changed from %d to %d Hz", r.task.frequencyHz, batch.FrequencyHz)
	}
	if len(batch.Hits) > profiling.MaxRecordingHits-r.hits {
		return fmt.Errorf("OnCPU recording exceeds %d hits", profiling.MaxRecordingHits)
	}
	select {
	case r.batches <- batch:
		r.hits += len(batch.Hits)
		return nil
	default:
		return errors.New("OnCPU recording queue full")
	}
}

func (r *recordingOutput) finish(ctx context.Context, _ func() error) error {
	close(r.batches)
	err := <-r.done
	if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
		return errors.Join(cause, err)
	}
	return err
}

// recordingWriter coalesces small batches and splits large ones. Frame
// boundaries have no meaning in the trace file. Only the body is hashed.
type recordingWriter struct {
	ctx     context.Context
	client  *toolstream.Client
	pending []byte
	digest  hash.Hash
	total   int64
}

func (w *recordingWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > profiling.MaxRecordingBytes-w.total-int64(len(w.pending)) {
		return 0, fmt.Errorf("OnCPU recording exceeds %d bytes", profiling.MaxRecordingBytes)
	}
	written := 0
	for len(data) > 0 {
		n := min(len(data), cap(w.pending)-len(w.pending))
		w.pending = append(w.pending, data[:n]...)
		written += n
		data = data[n:]
		if len(w.pending) == cap(w.pending) {
			if err := w.flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *recordingWriter) flush() error {
	if len(w.pending) == 0 {
		return nil
	}
	if err := w.client.SendBytes(w.ctx, w.pending, toolstream.SendOptions{}); err != nil {
		return fmt.Errorf("send recording at byte %d: %w", w.total, err)
	}
	_, _ = w.digest.Write(w.pending)
	w.total += int64(len(w.pending))
	w.pending = w.pending[:0]
	return nil
}

func (r *recordingOutput) record(ctx context.Context) error {
	meta, err := recordingIdentity(r.id)
	if err != nil {
		return fmt.Errorf("read recording identity: %w", err)
	}
	w := &recordingWriter{
		ctx: ctx, client: r.client, digest: sha256.New(),
		pending: make([]byte, 0, profiling.MaxRecordingFrameBytes),
	}
	encoder, err := perfetto.NewOnCPUEncoder(w, r.task.frequencyHz)
	if err != nil {
		return err
	}

consume:
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case batch, ok := <-r.batches:
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if !ok {
				break consume
			}
			if err := encoder.WriteBatch(batch.Hits, batch.DroppedSamples[types.DropReasonCollection]); err != nil {
				return fmt.Errorf("encode OnCPU batch: %w", err)
			}
		}
	}

	clock := r.task.clock
	if err := errors.Join(clock.startErr, clock.endErr); err != nil {
		return fmt.Errorf("read capture bounds: %w", err)
	}
	if clock.end == 0 {
		return errors.New("missing OnCPU capture end")
	}
	meta.StartNS, meta.EndNS, meta.Clocks = clock.start, clock.end, clock.clocks
	if err := encoder.Finish(meta); err != nil {
		return fmt.Errorf("finish recording: %w", err)
	}
	if err := w.flush(); err != nil {
		return err
	}
	commit := profiling.RecordingCommit{
		TotalBytes: w.total,
		SHA256:     hex.EncodeToString(w.digest.Sum(nil)),
		TimeRange:  meta.UnixTimeRange(),
	}
	return r.client.Send(ctx, commit, toolstream.SendOptions{End: true, Commit: true})
}
