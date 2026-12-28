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
	"slices"
)

// Policy controls admission on this node.
type Policy struct {
	Tools []string
}

var toolName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

func (p Policy) Validate() error {
	if len(p.Tools) == 1 && p.Tools[0] == "*" {
		return nil
	}
	for _, name := range p.Tools {
		if name == "*" {
			return errors.New("Tracing.Tools cannot mix * with tool names")
		}
		if !toolName.MatchString(name) {
			return fmt.Errorf("invalid Tracing.Tools entry %q", name)
		}
	}
	return nil
}

// CheckTool applies node restrictions even when the allowlist permits every tool.
func (p Policy) CheckTool(cli string) error {
	if cli == "perf" {
		return errors.New("perf is not supported for on-demand tracing")
	}

	if (len(p.Tools) == 1 && p.Tools[0] == "*") || slices.Contains(p.Tools, cli) {
		return nil
	}
	return fmt.Errorf("CLI %q is not allowed by Tracing.Tools", cli)
}
