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
	"regexp"
	"strings"
)

const maxCommandLength = 255

var validCommandPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Spec contains on-demand tracing command parameters.
type Spec struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// Validate checks whether the command name and argument list satisfy the protocol.
func (s Spec) Validate() error {
	if s.Command == "" {
		return errors.New("tracing command is required")
	}
	if len(s.Command) > maxCommandLength {
		return fmt.Errorf("tracing command %q exceeds %d bytes", s.Command, maxCommandLength)
	}
	if !validCommandPattern.MatchString(s.Command) {
		return fmt.Errorf("invalid tracing command %q", s.Command)
	}
	if s.Args == nil {
		return errors.New("tracing args must not be nil")
	}
	for i, arg := range s.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			return fmt.Errorf("tracing arg %d contains a NUL byte", i)
		}
	}
	return nil
}
