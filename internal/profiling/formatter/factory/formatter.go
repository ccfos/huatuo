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

// Package factory constructs profiling output formats.
package factory

import (
	"fmt"

	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/chrometrace"
	"github.com/ccfos/huatuo/internal/profiling/formatter/collapsed"
	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
	"github.com/ccfos/huatuo/internal/profiling/formatter/json"
	"github.com/ccfos/huatuo/internal/profiling/formatter/remotestore"
	"github.com/ccfos/huatuo/internal/profiling/formatter/speedscope"
	tuioutput "github.com/ccfos/huatuo/internal/profiling/formatter/tui"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

// NewFormatter initializes one task's output. The caller must Close it on every exit path.
func NewFormatter(cfg profilefmt.Config) (profilefmt.Formatter, error) {
	switch cfg.Format {
	case "", output.Collapsed:
		return collapsed.NewFormatter(cfg)
	case output.FlameGraph, output.SVG:
		return flamegraph.NewFormatter(cfg)
	case output.TUI:
		return tuioutput.NewFormatter(cfg)
	case output.JSON:
		return json.NewFormatter(cfg)
	case output.Speedscope:
		return speedscope.NewFormatter(cfg)
	case output.ChromeTrace:
		return chrometrace.NewFormatter(cfg)
	case output.Stream:
		return remotestore.NewFormatter(cfg)
	default:
		return nil, fmt.Errorf("unsupported profiling output format %q", cfg.Format)
	}
}
