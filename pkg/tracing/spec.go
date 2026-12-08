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

// Package tracing defines the command contract shared by the API server and nodes.
package tracing

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// MaxOutputBytes bounds the complete JSON value returned by a tracing command.
const MaxOutputBytes = 64 << 20

var commandName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Spec preserves the exact argument vector for a deployed diagnostic command.
type Spec struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// ValidateCommand accepts a single executable name in the tracing directory.
func ValidateCommand(name string) error {
	if len(name) > 255 || !commandName.MatchString(name) {
		return fmt.Errorf("invalid tracing command name %q", name)
	}
	return nil
}

// Validate checks the command protocol; each tool owns its argument semantics.
func (s Spec) Validate() error {
	if err := ValidateCommand(s.Command); err != nil {
		return err
	}
	if s.Args == nil {
		return errors.New("args must be a string array; use [] for no arguments")
	}
	for i, arg := range s.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			return fmt.Errorf("args[%d] contains a NUL byte", i)
		}
	}
	return nil
}
