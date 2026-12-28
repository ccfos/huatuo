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

package jobquery

import (
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/job"
)

var (
	ErrWindowExceeded = errors.New("raw query exceeds the storage window")
	ErrNotReady       = errors.New("job is still active")
	ErrUnavailable    = errors.New("job outcome does not allow reading raw data")
)

// CheckRawState checks an authorized Job before reading its observations.
func CheckRawState(current *job.Job) error {
	switch current.Status {
	case job.StatusPending, job.StatusRunning, job.StatusStopping:
		return ErrNotReady
	case job.StatusTerminal:
		if current.Terminal == nil {
			return ErrUnavailable
		}
	default:
		return fmt.Errorf("unsupported job status %q", current.Status)
	}

	switch current.Terminal.Outcome {
	case job.OutcomeCompleted, job.OutcomeUnknown:
		return nil
	case job.OutcomeFailed, job.OutcomeStopped:
		return ErrUnavailable
	default:
		return fmt.Errorf("unsupported job outcome %q", current.Terminal.Outcome)
	}
}
