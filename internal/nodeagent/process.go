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

package nodeagent

import (
	"context"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/executil"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
)

// Process adapts the CLI lifecycle to node operations.
type Process struct {
	Command *executil.Process
}

func (e *Process) Start(ctx context.Context) error {
	if err := e.Command.Start(ctx); err != nil {
		closeErr := e.Command.Close()
		if !errors.Is(err, executil.ErrProcessAlreadyStarted) {
			select {
			case <-e.Command.Done():
				err = e.Command.Wait()
			default:
			}
		}
		return e.withOutput("start CLI tool", errors.Join(err, closeErr))
	}
	return nil
}

func (e *Process) Wait() error {
	err := e.Command.Wait()
	if err == executil.ErrStopped { //nolint:errorlint // Wrapped or joined stop markers can contain independent failures.
		err = errors.Join(operation.ErrStopped, err)
	}
	return e.withOutput("wait for CLI tool", err)
}

func (e *Process) Stop(ctx context.Context) error {
	return e.withOutput("stop CLI tool", e.Command.Stop(ctx))
}

func (e *Process) Finalize(ctx context.Context) error {
	return errors.Join(ctx.Err(), e.Command.Close())
}

func (e *Process) withOutput(action string, err error) error {
	if err == nil {
		return nil
	}
	output := e.Command.Stdout()
	if stderr := e.Command.Stderr(); len(stderr) > 0 {
		if len(output) > 0 {
			output = append(output, '\n')
		}
		output = append(output, stderr...)
	}
	if len(output) == 0 {
		return fmt.Errorf("%s: %w", action, err)
	}
	return fmt.Errorf("%s: %w; output: %s", action, err, output)
}
