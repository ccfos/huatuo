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

// Package formatter defines profiling output contracts.
package formatter

import (
	"context"

	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/types"
)

// Formatter borrows immutable windows until Add returns. Add errors are not
// retried. The runner calls Complete at most once, after collection, collector
// cleanup, and pipeline processing all succeed. The runner calls Close on every
// exit path after workers finish; Close releases resources without publishing.
// Add and Complete return context.Canceled or context.DeadlineExceeded unwrapped
// when cancellation or timeout is the only failure. Independent I/O or cleanup
// failures must remain visible, including when joined with cancellation.
type Formatter interface {
	// Name returns the canonical format, independent of constructor aliases.
	Name() output.Format
	Add(ctx context.Context, window *types.AggregationWindow) error
	Complete(ctx context.Context) error
	Close() error
}

// Viewer optionally displays output prepared by Complete. View runs only after
// Complete succeeds and the runner ends the finalization timeout.
type Viewer interface {
	View(ctx context.Context) error
}

// DisplayOptions configures local output. JSON and storage retain all metrics.
type DisplayOptions struct {
	CheckOutputFile localfile.FileCheck
	SampleTypes     []types.SampleType
	// SVGLabels borrows the original labels and returns their order for one graph.
	SVGLabels func(types.SampleType, []types.ProfileLabel) []types.ProfileLabel
}

// Config selects the representation and its filesystem destination.
// Existing paths retain their type. A missing path denotes a file unless it
// ends in a separator, which requests a directory. "stdout" or "-" denotes standard output.
type Config struct {
	Format       output.Format
	Destination  string
	TracerTaskID string
	ToolName     string
	Display      *DisplayOptions
}
