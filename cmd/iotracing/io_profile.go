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

// File IO shares the diagnostic collector and submits one multi-metric profile.
package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

var errNoIOSamples = errors.New("no IO profile window to publish")

type ioProfileOptions struct {
	stackEvery        uint64
	stackInterval     time.Duration
	output            profile.RunConfig
	isProfileDisabled bool
}

func (s *traceSession) profiler() *profile.ProfilerMeta {
	meta := &profile.ProfilerMeta{
		ToolName:        iotracingToolName,
		Impl:            s,
		AggregationMode: pipeline.AggregationModeOneShot,
		AggregationConfig: pipeline.AggregationConfig{
			ProfileName: profiling.ProfileNameIO,
			SampleTypes: types.IOProfileSampleTypes(),
		},
	}
	if !s.options.isProfileDisabled && s.options.output.OutputFormat == output.SVG {
		meta.DefaultDisplay = formatter.DisplayOptions{
			SampleTypes: []types.SampleType{types.IOBytes, types.IODuration},
			SVGLabels:   ioSVGLabels,
		}
	}
	return meta
}

func (s *traceSession) enqueueProfile(ctx context.Context, enqueue func(*pipeline.SampleBatch) error) error {
	dropped, warnings, err := ioprofile.ReadDroppedSamples(s.object)
	if err != nil {
		return err
	}
	s.diagnostics.IOProfileError = strings.Join(warnings, ". ")

	remote := s.options.output.OutputFormat == output.Stream
	hasSamples := false
	deliver := func(batch *pipeline.SampleBatch) error {
		hasSamples = hasSamples || len(batch.Samples) > 0
		return enqueue(batch)
	}
	if err := ioprofile.EnqueueSamples(ctx, s.object, remote, s.stackResolver, deliver); err != nil {
		return err
	}
	if remote && !hasSamples {
		// The remote formatter commits on completion, even without a window.
		return errNoIOSamples
	}
	if len(dropped) != 0 {
		return enqueue(&pipeline.SampleBatch{DroppedSamples: dropped})
	}
	return nil
}

// Only advertise a profile after the commit ACK. An empty collection still
// has a diagnostic event, but no profile to link to.
func (s *traceSession) finishRemote(err error) error {
	if s.diagnostics == nil {
		return err
	}
	if err == nil {
		s.diagnostics.ProfileStatus = "ready"
		return nil
	}

	// Only an empty window and its resulting pipeline cancellation are benign.
	// The runner joins those with independent failures from Stop and Close.
	if errors.Is(err, errNoIOSamples) && onlyEmptyWindow(err) {
		return nil
	}

	// Backend errors may contain credentials. Keep the collector's own
	// diagnostic, and identify the failed stage for all other errors.
	var message string
	switch {
	case errors.Is(err, pipeline.ErrAggregation):
		message = "aggregate IO profile: invalid sample or counter overflow"
	case errors.Is(err, context.DeadlineExceeded):
		message = "IO profile finalization timed out"
	case s.sampleErr != nil && !errors.Is(s.sampleErr, errNoIOSamples):
		message = s.sampleErr.Error()
	case s.stopErr == nil && errors.Is(err, errNoIOSamples):
		message = "close empty IO profile output failed"
	case s.stopErr == nil:
		message = "publish IO profile: check bamai Toolstream and Elasticsearch profiling storage"
	}
	if s.stopErr != nil {
		if message != "" {
			message += ". "
		}
		message += "close iotracing resources: " + s.stopErr.Error()
	}
	if s.diagnostics.IOProfileError != "" {
		s.diagnostics.IOProfileError += ". "
	}
	s.diagnostics.IOProfileError += message
	return nil
}

func onlyEmptyWindow(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !onlyEmptyWindow(cause) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, errNoIOSamples) || errors.Is(err, context.Canceled)
}

// Group by direction and process without introducing a hostname level.
func ioSVGLabels(metric types.SampleType, labels []types.ProfileLabel) []types.ProfileLabel {
	title := "bytes"
	switch metric {
	case types.IOOperations:
		title = "operations"
	case types.IODuration:
		title = "mean latency (ns)"
	}
	var direction, comm, pid string
	for _, label := range labels {
		switch label.Name {
		case types.ProfileLabelIODirection:
			direction = label.StringValue
		case types.ProfileLabelComm:
			comm = label.StringValue
		case types.ProfileLabelPID:
			pid = label.StringValue
		}
	}
	visible := []types.ProfileLabel{types.ProfileStringLabel(strings.ToUpper(direction), title)}
	if pid != "" {
		visible = append(visible, types.ProfileStringLabel("process", comm+" (PID "+pid+")"))
	}
	return visible
}
