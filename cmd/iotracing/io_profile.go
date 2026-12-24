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

// File IO shares the diagnostic collector and submits one multi-column profile.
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
			ProfileType: profiling.ProfileTypeIOBytes,
			SampleTypes: types.IOProfileSampleTypes(),
		},
	}
	if !s.options.isProfileDisabled && s.options.output.OutputFormat == formatter.FormatSVG {
		meta.SVG = ioSVGOptions()
	}
	return meta
}

func (s *traceSession) enqueueProfile(ctx context.Context, enqueue func(*pipeline.SampleBatch) error) error {
	dropped, warnings, err := ioprofile.ReadDroppedSamples(s.object)
	if err != nil {
		return err
	}
	s.diagnostics.IOProfileError = strings.Join(warnings, ". ")

	remote := s.options.output.OutputFormat == formatter.FormatRemoteStore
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
	if errors.Is(err, errNoIOSamples) {
		return nil
	}
	if err == nil {
		s.diagnostics.ProfileStatus = "ready"
		return nil
	}

	// A later batch can fail to decode after earlier batches were queued.
	// Only expose the collector's own error. Backend errors may contain credentials.
	message := "publish IO profile: check bamai Toolstream and Elasticsearch profiling storage"
	if s.sampleErr != nil {
		message = s.sampleErr.Error()
	}
	if s.diagnostics.IOProfileError != "" {
		s.diagnostics.IOProfileError += ". "
	}
	s.diagnostics.IOProfileError += message
	return nil
}

func ioSVGOptions() *formatter.SVGOptions {
	return &formatter.SVGOptions{
		ProfileTypes: []string{profiling.ProfileTypeIOBytes, profiling.ProfileTypeIOLatency},
		Labels:       ioSVGLabels,
	}
}

// Group by direction and process without introducing a hostname level.
func ioSVGLabels(metric string, labels []types.ProfileLabel) []types.ProfileLabel {
	title := "bytes"
	if metric == profiling.ProfileTypeIOLatency {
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
