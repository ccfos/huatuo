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

package formatter

import (
	"os"

	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

// NewLocalDestination selects the file naming and publication policy for a profile.
func NewLocalDestination(cfg Config) (*localfile.Destination, error) {
	prefix, extension := "perf", ".folded"
	mode := localfile.Replace
	switch cfg.Format {
	case output.FlameGraph, output.SVG:
		prefix, extension = "flamegraph", ".svg"
	case output.Speedscope:
		prefix, extension = "profile", ".speedscope.json"
	case output.ChromeTrace:
		prefix, extension = "profile", ".chrometrace.json"
	case output.JSON:
		prefix, extension = "profile", ".json"
	case output.TUI:
		prefix, extension = "profile", ".gob"
		mode = localfile.Atomic
	}
	destination, err := localfile.NewDestination(cfg.Destination, prefix, extension, mode, os.Stdout)
	if err != nil {
		return nil, err
	}
	if cfg.Display != nil {
		destination.CheckFile = cfg.Display.CheckOutputFile
	}
	return destination, nil
}
