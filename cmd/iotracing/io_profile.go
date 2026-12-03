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
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v2"
	"google.golang.org/protobuf/proto"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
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
	config           ioprofile.Config
	isLocal          bool
	exportSVG        bool
	maxSnapshotBytes int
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
	if !options.isLocal || c.String(cliFlagOutput) == outputJSON {
		options.maxSnapshotBytes = maxCombinedReportBytes
	}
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
	object ioprofile.Maps,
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
	var localHostname func(uint32) string
	if options.isLocal {
		localHostname = hostnameForPID
	}
	data, warnings, err := ioprofile.ReadProfile(
		outputCtx,
		object,
		options.config,
		profileStarted,
		stackSymbols,
		localHostname,
	)
	if err != nil {
		snapshot.IOProfileError = err.Error()
		return snapshot, traceErr
	}
	if err := outputCtx.Err(); err != nil {
		snapshot.IOProfileError = err.Error()
		return snapshot, traceErr
	}
	// The remaining entries include still-running IO as well as missed returns.
	var pending int
	var threads map[uint64]struct{}
	err = object.VisitMap(outputCtx, "io_inflight", func(item bpf.MapItem) error {
		// A thread can have more than one outstanding call. Count it once.
		var key abi.IotracingProfileInflightKey
		if len(item.Key) == binary.Size(key) {
			if _, err := binary.Decode(item.Key, binary.NativeEndian, &key); err != nil {
				return err
			}
			if threads == nil {
				threads = make(map[uint64]struct{})
			}
			threads[key.PIDTGID] = struct{}{}
		} else {
			pending++
		}
		return nil
	})
	pending += len(threads)
	if outputErr := outputCtx.Err(); outputErr != nil {
		snapshot.IOProfileError = outputErr.Error()
		return snapshot, traceErr
	}

	if err != nil {
		warnings = append(warnings, fmt.Sprintf("check IO profile for unmatched file IO: %v", err))
	} else if pending != 0 {
		warnings = append(warnings, fmt.Sprintf(
			"IO profile has %d threads with file IO lacking an observed return within the capture window; "+
				"IO may extend past the cutoff or return probes may have been missed",
			pending,
		))
	}
	snapshot.IOProfile = data
	snapshot.IOProfileError = strings.Join(warnings, ". ")
	limitIOProfileSupplement(snapshot, options.maxSnapshotBytes)
	if err := outputCtx.Err(); err != nil {
		snapshot.IOProfile = nil
		snapshot.IOProfileError = err.Error()
	}
	return snapshot, traceErr
}

func writeIOProfileSVGs(ctx context.Context, snapshot *types.IOTracingSnapshot) error {
	data := snapshot.IOProfile
	if data == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ioProfileCombinedOutputTimeout)
	defer cancel()

	decoded, err := ioprofile.Decode(
		ctx,
		data.Profile,
		data.DroppedSamples,
		ioprofile.DecodeOptions{},
	)
	if err != nil {
		return err
	}

	var exportErr error
	for _, direction := range []string{ioprofile.DirectionRead, ioprofile.DirectionWrite} {
		if err := writeIOProfileSVG(ctx, decoded, direction, snapshot.IOProfileError); err != nil {
			exportErr = errors.Join(exportErr, err)
		}
	}

	return exportErr
}

func writeIOProfileSVG(
	ctx context.Context,
	result *ioprofile.Profile,
	direction string,
	warning string,
) (returnErr error) {
	path := "io-profile-" + direction + ".svg"
	// Stage privately so the normal output mode can respect umask without
	// exposing a partial SVG while it is being written.
	dir, err := os.MkdirTemp(".", ".iotracing-profile-")
	if err != nil {
		return fmt.Errorf("create temporary directory for IO profile SVG %q: %w", path, err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove temporary IO profile SVG: %w", err))
		}
	}()

	output, err := os.OpenFile(filepath.Join(dir, path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return fmt.Errorf("create IO profile SVG %q: %w", path, err)
	}
	renderErr := ioprofile.RenderSVG(ctx, output, result, direction, warning)
	if err := errors.Join(renderErr, output.Close(), ctx.Err()); err != nil {
		return fmt.Errorf("write IO profile SVG %q: %w", path, err)
	}

	// Linking publishes the complete file only if the destination is unused.
	if err := os.Link(output.Name(), path); err != nil {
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
	if maxBytes == 0 {
		return
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil || len(encoded) > maxBytes {
		snapshot.IOProfile = nil
		snapshot.IOProfileError = "IO profile exceeds the combined report output budget"
	}
}
