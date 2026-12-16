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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
)

const maxStdoutBytes = 64 << 20

type limitedOutputBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedOutputBuffer(limit int) *limitedOutputBuffer {
	return &limitedOutputBuffer{limit: limit}
}

func (b *limitedOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	remaining := b.limit - b.buf.Len()
	if len(p) > remaining {
		if remaining > 0 {
			_, _ = b.buf.Write(p[:remaining])
		}
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedOutputBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func (b *limitedOutputBuffer) Limit() int {
	return b.limit
}

func (b *limitedOutputBuffer) Take() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	data := b.buf.Bytes()
	b.buf = bytes.Buffer{}
	return data
}

func (b *limitedOutputBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = bytes.Buffer{}
}

type executor struct {
	process *executil.Process
	stdout  *limitedOutputBuffer
	result  json.RawMessage
}

func newExecutor(process *executil.Process, stdout *limitedOutputBuffer) *executor {
	return &executor{
		process: process,
		stdout:  stdout,
	}
}

func (e *executor) Start(ctx context.Context) error {
	if err := e.process.Start(ctx); err != nil {
		closeErr := e.process.Close()
		if !errors.Is(err, executil.ErrProcessAlreadyStarted) {
			select {
			case <-e.process.Done():
				err = e.process.Wait()
			default:
			}
		}
		e.stdout.Reset()
		return e.withStderr("start tracing command", errors.Join(err, closeErr))
	}
	return nil
}

func (e *executor) Wait() error {
	err := e.process.Wait()
	if err == executil.ErrStopped { //nolint:errorlint // Wrapped or joined stop markers can contain independent failures.
		err = errors.Join(operation.ErrStopped, err)
	}
	if err != nil {
		e.stdout.Reset()
	}
	return e.withStderr("wait for tracing command", err)
}

func (e *executor) Stop(ctx context.Context) error {
	return e.withStderr("stop tracing command", e.process.Stop(ctx))
}

func (e *executor) Finalize(ctx context.Context, mode operation.FinalizeMode) (err error) {
	defer func() {
		e.stdout.Reset()
		err = errors.Join(err, e.process.Close())
	}()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("finalize tracing command: %w", err)
	}
	switch mode {
	case operation.FinalizeDiscard:
		e.result = nil
		return nil
	case operation.FinalizePublish:
		if e.stdout.Truncated() {
			return e.withStderr(
				"finalize tracing command",
				fmt.Errorf("stdout exceeded %d bytes", e.stdout.Limit()),
			)
		}
		raw := bytes.TrimSpace(e.stdout.Take())
		if !json.Valid(raw) {
			return e.withStderr(
				"finalize tracing command",
				errors.New("stdout is not valid JSON"),
			)
		}
		e.result = json.RawMessage(raw)
		return nil
	default:
		return fmt.Errorf("finalize tracing command: unsupported mode %d", mode)
	}
}

func (e *executor) Result() json.RawMessage {
	return e.result
}

func (e *executor) withStderr(action string, err error) error {
	if err == nil {
		return nil
	}
	stderr := bytes.TrimSpace(e.process.Stderr())
	if len(stderr) == 0 {
		return fmt.Errorf("%s: %w", action, err)
	}
	return fmt.Errorf("%s: %w; stderr: %s", action, err, stderr)
}
