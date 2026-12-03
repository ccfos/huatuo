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

// Resolve IO stacks during capture and render the optional SVG after building
// the diagnostic report.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/urfave/cli/v2"
	"google.golang.org/protobuf/proto"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	cliFlagNoIOProfileSVG          = "no-io-profile-svg"
	cliFlagIOStackMode             = "io-stack-mode"
	cliFlagIOStackPeriod           = "io-stack-period"
	ioProfileCombinedOutputTimeout = 5 * time.Second
	maxIOProfileBytes              = 64 << 20
	maxCombinedReportBytes         = 63 << 20
)

type ioProfileOptions struct {
	config    ioprofile.Config
	isLocal   bool
	exportSVG bool
}

func ioProfileFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:  cliFlagNoIOProfileSVG,
			Usage: "skip exporting local IO profile SVGs",
		},
		&cli.StringFlag{
			Name:  cliFlagIOStackMode,
			Value: string(ioprofile.ModeCount),
			Usage: "profile stack sampling mode: io_time or io_count",
		},
		&cli.StringFlag{
			Name:  cliFlagIOStackPeriod,
			Usage: "stack refresh period: IO count for io_count (default 100), seconds for io_time (default 0.001)",
		},
	}
}

func loadIOProfileOptions(c *cli.Context, duration uint64) (ioProfileOptions, error) {
	options := ioProfileOptions{isLocal: c.String(cliFlagOutputStorage) == ""}
	options.exportSVG = options.isLocal && !c.Bool(cliFlagNoIOProfileSVG)
	if duration > uint64(math.MaxInt64/int64(time.Second)) {
		return options, errors.New("IO profile duration exceeds the supported duration")
	}

	options.config = ioprofile.Config{
		Duration: time.Duration(duration) * time.Second,
		Mode:     ioprofile.SamplingMode(c.String(cliFlagIOStackMode)),
	}
	period := c.String(cliFlagIOStackPeriod)
	switch options.config.Mode {
	case ioprofile.ModeTime:
		options.config.Interval = ioprofile.DefaultStackInterval
		if c.IsSet(cliFlagIOStackPeriod) {
			seconds, err := strconv.ParseFloat(period, 64)
			nanos := seconds * float64(time.Second)
			if err != nil || !(nanos >= 1 && nanos < float64(math.MaxInt64)) {
				return options, errors.New("--io-stack-period requires a positive number of seconds with a representable nanosecond duration")
			}
			options.config.Interval = time.Duration(nanos)
		}
	case ioprofile.ModeCount:
		options.config.Every = ioprofile.DefaultStackEvery
		if c.IsSet(cliFlagIOStackPeriod) {
			count, err := strconv.ParseUint(period, 10, 64)
			if err != nil || count == 0 {
				return options, errors.New("--io-stack-period requires a positive integer IO count")
			}
			options.config.Every = count
		}
	}
	if err := options.config.Validate(); err != nil {
		return options, err
	}
	return options, nil
}

func collectTraceSnapshot(
	ctx context.Context,
	object bpf.BPF,
	reader bpf.PerfEventReader,
	cfg ioConfig,
	options *ioProfileOptions,
	started time.Time,
	profileStarted time.Time,
	profileDeadlineNS uint64,
	stackSymbols *ioprofile.StackSymbols,
) (*types.IOTracingSnapshot, error) {
	fmt.Fprintln(os.Stderr, "iotracing: capture ready")

	// The process table, wait stacks and profile share one hostname per PID.
	hostnames := make(map[uint32]string)
	hostnameForPID := func(pid uint32) string {
		hostname, found := hostnames[pid]
		if !found {
			hostname, _ = process.Hostname(int(pid))
			hostnames[pid] = hostname
		}
		return hostname
	}
	snapshot, traceErr := collectReport(
		object,
		reader,
		cfg,
		started,
		hostnameForPID,
	)
	if snapshot == nil || options == nil {
		return snapshot, traceErr
	}
	// A failed reader can stop probes before the timer while the legacy dump
	// crosses its deadline. Its profile may cover only a partial window.
	if traceErr != nil {
		snapshot.IOProfileError = fmt.Sprintf("IO profile stopped after diagnostic collection failed: %v", traceErr)
		return snapshot, traceErr
	}
	var stop traceStopError
	if cause := context.Cause(ctx); !errors.As(cause, &stop) {
		snapshot.IOProfileError = fmt.Sprintf("determine IO profile stop time: %v", cause)
		return snapshot, traceErr
	}
	if stop.monotonicNS < profileDeadlineNS {
		snapshot.IOProfileError = "IO profile capture stopped before its deadline"
		return snapshot, traceErr
	}
	outputCtx, outputCancel := context.WithTimeout(context.WithoutCancel(ctx), ioProfileCombinedOutputTimeout)
	defer outputCancel()
	data, stackMapDrops, err := ioprofile.ReadProfile(
		outputCtx,
		object,
		options.config,
		profileStarted,
		stackSymbols,
	)
	if err != nil {
		snapshot.IOProfileError = err.Error()
		return snapshot, traceErr
	}
	if options.isLocal {
		if err := ioprofile.AttributeContainers(
			outputCtx,
			data.Profile,
			nil,
			hostnameForPID,
		); err != nil {
			snapshot.IOProfileError = err.Error()
			return snapshot, traceErr
		}
	}
	if err := outputCtx.Err(); err != nil {
		snapshot.IOProfileError = err.Error()
		return snapshot, traceErr
	}
	snapshot.IOProfile = data
	if stackMapDrops != 0 {
		snapshot.IOProfileError = fmt.Sprintf(
			"IO profile stack map rejected %d samples due to hash collisions or unavailable entries, leaving affected IO under unknown user stacks",
			stackMapDrops,
		)
	}
	limitIOProfileSupplement(snapshot, maxCombinedReportBytes)
	if err := outputCtx.Err(); err != nil {
		snapshot.IOProfile = nil
		snapshot.IOProfileError = err.Error()
	}
	return snapshot, traceErr
}

func writeIOProfileSVGs(ctx context.Context, data *types.ProfilingWindow) error {
	if data == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ioProfileCombinedOutputTimeout)
	defer cancel()

	decoded, err := ioprofile.Decode(data.Profile, data.DroppedSamples, nil)
	if err != nil {
		return err
	}

	var exportErr error
	for _, direction := range []string{ioprofile.DirectionRead, ioprofile.DirectionWrite} {
		if err := writeIOProfileSVG(ctx, decoded, direction); err != nil {
			exportErr = errors.Join(exportErr, err)
		}
	}

	return exportErr
}

func writeIOProfileSVG(
	ctx context.Context,
	result *ioprofile.Profile,
	direction string,
) (returnErr error) {
	// Publish only a complete SVG; a timeout must not leave a partial graph
	// or destroy a previously written graph.
	path := "io-profile-" + direction + ".svg"
	output, err := os.CreateTemp(".", ".iotracing-profile-*.svg")
	if err != nil {
		return fmt.Errorf("create IO profile SVG %q: %w", path, err)
	}
	defer func() {
		if err := os.Remove(output.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove temporary IO profile SVG: %w", err))
		}
	}()
	renderErr := ioprofile.RenderSVG(ctx, output, result, direction)
	if err := errors.Join(renderErr, output.Close(), ctx.Err()); err != nil {
		return fmt.Errorf("write IO profile SVG %q: %w", path, err)
	}

	if err := os.Rename(output.Name(), path); err != nil {
		return fmt.Errorf("publish IO profile SVG %q: %w", path, err)
	}
	return nil
}

// The optional result cannot prevent an otherwise valid diagnostic report from
// reaching its output. Reserve framing room below the result's 64 MiB budget.
func limitIOProfileSupplement(snapshot *types.IOTracingSnapshot, maxBytes int) {
	if snapshot.IOProfile == nil {
		return
	}
	if proto.Size(snapshot.IOProfile.Profile) > maxIOProfileBytes {
		snapshot.IOProfile = nil
		snapshot.IOProfileError = "IO profile exceeds its 64 MiB result budget"
		return
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil || len(encoded) > maxBytes {
		snapshot.IOProfile = nil
		snapshot.IOProfileError = "IO profile exceeds the combined report output budget"
	}
}
