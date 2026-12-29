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

// Package pprof writes one local gzip-compressed profile per completed collection.
package pprof

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	output "github.com/ccfos/huatuo/internal/profiling/formatter"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/types"
)

type formatter struct {
	aggregator  *aggregation.Aggregator
	destination *output.LocalDestination
	taskID      string
	profileType string
	start       int64
	end         int64
}

// NewFormatter delays file creation until all collection windows have succeeded.
func NewFormatter(cfg output.Config) (output.Formatter, error) {
	cfg.Format = output.FormatPprof
	dest, err := output.NewLocalDestination(cfg)
	if err != nil {
		return nil, err
	}
	return &formatter{
		destination: dest,
		taskID:      cfg.TaskID,
		aggregator:  aggregation.New(),
	}, nil
}

func (*formatter) Name() output.OutputFormat { return output.FormatPprof }

func (f *formatter) Add(ctx context.Context, w *types.AggregationWindow) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := profilewindow.Metadata(w.ProfileType); err != nil {
		return err
	}
	if f.profileType != "" && f.profileType != w.ProfileType {
		return fmt.Errorf("pprof: cannot combine profile types %q and %q", f.profileType, w.ProfileType)
	}
	a := &w.Aggregated
	end, err := profilewindow.AddValues(a.TimeNanos, a.DurationNanos)
	if err != nil {
		return fmt.Errorf("pprof: invalid window end: %w", err)
	}
	if err := f.aggregator.AddProfile(ctx, a); err != nil {
		return err
	}
	// Windows from different containers can overlap, so use their time span.
	if f.profileType == "" || a.TimeNanos < f.start {
		f.start = a.TimeNanos
	}
	f.end = max(f.end, end)
	f.profileType = w.ProfileType
	return nil
}

func (f *formatter) Complete(ctx context.Context) error {
	if err := ctx.Err(); err != nil || f.aggregator.Empty() {
		return err
	}
	w := types.AggregationWindow{
		ProfileType: f.profileType,
		Aggregated:  f.aggregator.CopyProfile(),
	}
	w.Aggregated.TimeNanos = f.start
	w.Aggregated.DurationNanos = f.end - f.start
	if err := output.ClampNegativeSamples(ctx, f.taskID, &w.Aggregated); err != nil {
		return err
	}
	profile, err := profilewindow.BuildProfile(ctx, &w)
	if err != nil {
		return err
	}
	data, err := profile.MarshalVT()
	if err != nil {
		return fmt.Errorf("marshal pprof profile: %w", err)
	}
	write := func(dst io.Writer) error {
		gz := gzip.NewWriter(dst)
		if _, err := gz.Write(data); err != nil {
			return fmt.Errorf("write pprof data: %w", err)
		}
		return gz.Close()
	}
	if f.destination.IsStdout() {
		return writeStdout(ctx, os.Stdout, write)
	}
	_, err = f.destination.SaveAtomically(ctx, ".pprof.gz", write)
	return err
}

func (f *formatter) Close() error { return f.destination.Close() }

// A full pipe must not pin finalization after its context expires. Reopen the
// pipe with independent flags so Go can interrupt a blocked write, without
// changing the caller's descriptor or leaving a writer behind on cancellation.
func writeStdout(ctx context.Context, dst *os.File, write func(io.Writer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := dst.Stat()
	if err != nil {
		return fmt.Errorf("inspect pprof stdout: %w", err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return write(dst)
	}
	raw, err := dst.SyscallConn()
	if err != nil {
		return fmt.Errorf("access pprof pipe: %w", err)
	}
	var pipe *os.File
	var openErr error
	if err := raw.Control(func(fd uintptr) {
		path := fmt.Sprintf("/proc/self/fd/%d", fd)
		pipe, openErr = os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	}); err != nil {
		return fmt.Errorf("inspect pprof pipe: %w", err)
	}
	if openErr != nil {
		return fmt.Errorf("open pprof pipe: %w", openErr)
	}
	defer pipe.Close()
	if err := pipe.SetWriteDeadline(time.Time{}); err != nil {
		return fmt.Errorf("enable pprof pipe cancellation: %w", err)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = pipe.SetWriteDeadline(time.Now())
	})
	defer stop()
	err = write(pipe)
	if errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
