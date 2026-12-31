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

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/dropwatch"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/types"
)

type dropwatchOptions struct {
	kernelLineMode        symbol.KernelLineMode
	bpfPath               string
	filterExpression      string
	device                string
	deviceExcluded        string
	durationSeconds       int
	outputFormat          output.Format
	outputPath            string
	syncMode              toolstream.SyncMode
	taskID                string
	maxEventsPerSecond    uint64
	tracerType            string
	tracerStartedUnixNano int64
	version               string
	output                io.Writer
}

func mainAction(ctx context.Context, options *dropwatchOptions) (returnErr error) {
	if ctx.Err() != nil {
		if options.syncMode == toolstream.SyncModeSync {
			return ctx.Err()
		}
		return nil
	}

	resolver := symbol.NewResolver(options.kernelLineMode)
	defer func() { returnErr = errors.Join(returnErr, resolver.Close()) }()
	names, err := dropwatch.LoadReasonNames()
	if err != nil {
		log.WithError(err).Warn("kernel drop-reason names unavailable; using numeric drop reasons")
	}
	duration := options.durationSeconds

	if err := bpf.Init(&bpf.Option{KeepaliveTimeout: duration}); err != nil {
		return fmt.Errorf("init bpf: %w", err)
	}
	defer bpf.Shutdown()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if duration > 0 {
		var durationCancel context.CancelFunc
		runCtx, durationCancel = context.WithTimeout(
			runCtx, time.Duration(duration)*time.Second,
		)
		defer durationCancel()
	}

	sink, sinkCleanup, err := newWriter(runCtx, options.output, &writerOptions{
		outputFormat:          options.outputFormat,
		outputPath:            options.outputPath,
		toolName:              dropwatchToolName,
		version:               options.version,
		taskID:                options.taskID,
		syncMode:              options.syncMode,
		tracerType:            options.tracerType,
		tracerStartedUnixNano: options.tracerStartedUnixNano,
	})
	if err != nil {
		return err
	}
	defer func() {
		if options.syncMode == toolstream.SyncModeSync && ctx.Err() != nil {
			returnErr = errors.Join(returnErr, ctx.Err())
		}
		if err := sinkCleanup(returnErr); err != nil && !errors.Is(returnErr, err) {
			returnErr = errors.Join(returnErr, fmt.Errorf("close event sink: %w", err))
		}
	}()

	var included, excluded []string
	if options.device != "" {
		included = strings.Split(options.device, ",")
	}
	if options.deviceExcluded != "" {
		excluded = strings.Split(options.deviceExcluded, ",")
	}
	tracer, err := dropwatch.Open(runCtx, &dropwatch.Config{
		BPFPath:            options.bpfPath,
		FilterExpression:   options.filterExpression,
		IncludeDevices:     included,
		ExcludeDevices:     excluded,
		MaxEventsPerSecond: options.maxEventsPerSecond,
		HardwareMode:       dropwatch.HardwareAuto,
	})
	if err != nil {
		if err == dropwatch.ErrOpenCanceled { //nolint:errorlint // Only the direct marker guarantees successful rollback.
			return nil
		}
		return err
	}
	defer func() {
		if err := tracer.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close dropwatch tracer: %w", err))
		}
	}()
	if runCtx.Err() != nil {
		return nil
	}
	if !tracer.HardwareEnabled() {
		log.Warn("devlink trap tracepoint unsupported; hardware drop tracing disabled")
	}

	return streamDropwatchEvents(runCtx, tracer.ReadInto, sink, names, resolver)
}

func streamDropwatchEvents(
	ctx context.Context,
	readInto func(*abi.DropwatchPacketEvent) error,
	sink writer,
	names dropwatch.ReasonNames,
	resolver *symbol.Resolver,
) error {
	for ctx.Err() == nil {
		var ev abi.DropwatchPacketEvent
		if err := readInto(&ev); err != nil {
			if err == types.ErrExitByCancelCtx { //nolint:errorlint // Only the direct stop marker is expected; joined failures must propagate.
				return nil
			}
			if errors.Is(err, bpf.ErrPerfEventSamplesLost) {
				log.WithError(err).Warn("perf event samples lost")
				continue
			}
			return fmt.Errorf("read event: %w", err)
		}

		observedTimestamp := timeutil.Now()
		event, err := formatEvent(&ev, names, observedTimestamp)
		if err != nil {
			return err
		}

		event.Stack = resolver.Symbolize(0, ev.Stack[:], int64(ev.StackSize)).FormatFramesByPC()
		if err := sink.Write(event); err != nil {
			return fmt.Errorf("write event: %w", err)
		}
	}
	return nil
}
