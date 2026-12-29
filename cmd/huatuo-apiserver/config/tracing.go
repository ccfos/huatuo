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

package config

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// TracingConfig controls admission to POST /v1/tracing.
type TracingConfig struct {
	Tools []string
}

var tracingToolName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

func (c TracingConfig) Validate() error {
	if len(c.Tools) == 1 && c.Tools[0] == "*" {
		return nil
	}
	for _, name := range c.Tools {
		if name == "*" {
			return errors.New("Tracing.Tools cannot mix * with tool names")
		}
		if !tracingToolName.MatchString(name) {
			return fmt.Errorf("invalid Tracing.Tools entry %q", name)
		}
		if err := validateTracingToolOwnership(name); err != nil {
			return fmt.Errorf("invalid Tracing.Tools: %w", err)
		}
	}
	return nil
}

// CheckTool applies API ownership even when the configured list permits every tool.
func (c TracingConfig) CheckTool(cli string) error {
	if err := validateTracingToolOwnership(cli); err != nil {
		return err
	}
	if (len(c.Tools) == 1 && c.Tools[0] == "*") || slices.Contains(c.Tools, cli) {
		return nil
	}
	return fmt.Errorf("tool %q is not allowed by Tracing.Tools", cli)
}

func validateTracingToolOwnership(cli string) error {
	switch cli {
	case "profiler", "irqtracing":
		return fmt.Errorf("tool %q must use /v1/profiling", cli)
	default:
		return nil
	}
}
