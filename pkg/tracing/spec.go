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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	MaxArgs      = 256
	MaxArgLength = 4096
)

var cliNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Spec describes an on-demand CLI invocation without its execution lifecycle.
type Spec struct {
	Cli  string   `json:"cli"`
	Args []string `json:"args"`
}

// Validate checks whether the spec can start a capture.
func (s Spec) Validate() error {
	if err := s.validateFields(); err != nil {
		return err
	}
	for i, arg := range s.Args {
		if i == 0 && (arg == "help" || arg == "h") {
			return fmt.Errorf("args[%d]: %q requests CLI help; run the tool directly", i, arg)
		}
		name, _, _ := strings.Cut(arg, "=")
		switch name {
		case "--help", "-help", "--h", "-h", "--version", "-version", "--v", "-v":
			return fmt.Errorf("args[%d]: %q is unavailable for capture; run the tool directly", i, name)
		}
	}
	return nil
}

func (s Spec) validateFields() error {
	if len(s.Cli) > 255 || !cliNamePattern.MatchString(s.Cli) {
		return fmt.Errorf("invalid CLI name %q", s.Cli)
	}
	if s.Args == nil || len(s.Args) > MaxArgs {
		return errors.New("args must be an array with at most 256 entries")
	}
	for i, arg := range s.Args {
		if !utf8.ValidString(arg) || utf8.RuneCountInString(arg) > MaxArgLength || strings.ContainsRune(arg, 0) {
			return fmt.Errorf("invalid argument %d: require valid UTF-8, no NUL and at most 4096 characters", i)
		}
	}
	return nil
}

// DecodeSpec checks field integrity so saved jobs remain readable as admission rules change.
func DecodeSpec(data []byte) (Spec, error) {
	var spec Spec
	if !utf8.Valid(data) {
		return spec, errors.New("CLI specification must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return spec, fmt.Errorf("decode CLI specification: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return spec, errors.New("CLI specification must contain exactly one JSON object")
	}
	return spec, spec.validateFields()
}
