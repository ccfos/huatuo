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

package tui

import (
	"bufio"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	flamegraphtui "github.com/ccfos/huatuo/internal/profiling/flamegraph/tui"
	profilefmt "github.com/ccfos/huatuo/internal/profiling/formatter"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	tuiGobVersion = 2
	tuiGobMagic   = "HUATUO TUI GOB\n"
)

type tuiProfile struct {
	Version        int
	ProfileName    string
	SampleType     types.SampleType
	Aggregated     types.AggregatedProfile
	DroppedSamples map[string]uint64
}

// Both gob versions store a single weight and only the public dictionaries.
type tuiFile struct {
	Version        int
	ProfileType    string
	Aggregated     gobAggregate
	DroppedSamples map[string]uint64
}

type gobAggregate struct {
	TimeNanos     int64
	DurationNanos int64
	Frames        []types.ProfileFrame
	Stacks        [][]uint32
	LabelSets     [][]types.ProfileLabel
	Samples       []gobSample
}

type gobSample struct {
	UserStack   uint32
	KernelStack uint32
	LabelSet    uint32
	Value       int64
}

func writeTUIGob(ctx context.Context, writer io.Writer, profile *tuiProfile) error {
	w := contextWriter{ctx: ctx, writer: writer}
	if _, err := io.WriteString(w, tuiGobMagic); err != nil {
		return fmt.Errorf("write report header: %w", err)
	}
	// Keep the on-disk format readable by existing TUI viewers.
	a := &profile.Aggregated
	saved := tuiFile{
		Version:        profile.Version,
		ProfileType:    profiling.ProfileTypeID(profile.ProfileName, profile.SampleType),
		DroppedSamples: profile.DroppedSamples,
		Aggregated: gobAggregate{
			TimeNanos:     a.TimeNanos,
			DurationNanos: a.DurationNanos,
			Frames:        a.Frames,
			Stacks:        a.Stacks,
			LabelSets:     a.LabelSets,
		},
	}
	for _, s := range a.Samples {
		saved.Aggregated.Samples = append(saved.Aggregated.Samples, gobSample{
			UserStack:   s.UserStack,
			KernelStack: s.KernelStack,
			LabelSet:    s.LabelSet,
			Value:       s.Value[0],
		})
	}
	if err := gob.NewEncoder(w).Encode(&saved); err != nil {
		return fmt.Errorf("encode gob report: %w", err)
	}
	return nil
}

type contextWriter struct {
	ctx    context.Context
	writer io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	var written int
	for written < len(p) {
		if err := w.ctx.Err(); err != nil {
			return written, err
		}

		end := written + min(len(p)-written, 64*1024)
		n, err := w.writer.Write(p[written:end])
		written += n
		if err != nil {
			return written, err
		}
		if written != end {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// RunTerminalViewer loads a saved report and runs the viewer until it exits.
func RunTerminalViewer(ctx context.Context, path string) error {
	if err := profilefmt.ValidateTUITerminal(); err != nil {
		return err
	}
	decoded, err := readTUIGob(ctx, path)
	if err != nil {
		return fmt.Errorf("read report %q: %w", path, err)
	}

	if err := profilewindow.ValidateAggregated(ctx, &decoded.Aggregated); err != nil {
		return fmt.Errorf("read report %q: %w", path, err)
	}
	model, err := buildViewerModel(ctx, &decoded)
	if err != nil {
		return fmt.Errorf("prepare report %q: %w", path, err)
	}
	if model == nil {
		return fmt.Errorf("report %q has no displayable samples", path)
	}

	return flamegraphtui.Run(ctx, model, flamegraphtui.ViewerManagedSignals)
}

func readTUIGob(ctx context.Context, path string) (_ tuiProfile, returnErr error) {
	if err := ctx.Err(); err != nil {
		return tuiProfile{}, err
	}

	// Opening a FIFO without O_NONBLOCK could wait before the file type check.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return tuiProfile{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return tuiProfile{}, err
	}
	if !info.Mode().IsRegular() {
		return tuiProfile{}, fmt.Errorf("report must be a regular file")
	}

	return decodeTUIGob(ctx, file)
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	// Bound reads so a large gob buffer cannot delay the next cancellation check.
	return r.reader.Read(p[:min(len(p), 64*1024)])
}

func decodeTUIGob(ctx context.Context, source io.Reader) (tuiProfile, error) {
	reader := bufio.NewReader(contextReader{ctx: ctx, reader: source})
	var header [len(tuiGobMagic)]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return tuiProfile{}, fmt.Errorf("read gob report header: %w", err)
	}
	if string(header[:]) != tuiGobMagic {
		return tuiProfile{}, fmt.Errorf("unsupported report format, expected a HuaTuo gob report")
	}

	var saved tuiFile
	// The gob decoder shares this buffered reader, so trailing bytes remain visible.
	if err := gob.NewDecoder(reader).Decode(&saved); err != nil {
		return tuiProfile{}, fmt.Errorf("decode gob report: %w", err)
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		if err == nil {
			return tuiProfile{}, fmt.Errorf("unexpected data after gob report")
		}
		return tuiProfile{}, fmt.Errorf("check end of gob report: %w", err)
	}

	name, metric, _, err := profiling.ParseProfileTypeID(saved.ProfileType)
	if err != nil {
		return tuiProfile{}, err
	}
	profile := tuiProfile{
		Version:        saved.Version,
		ProfileName:    name,
		SampleType:     metric,
		DroppedSamples: saved.DroppedSamples,
		Aggregated: types.AggregatedProfile{
			TimeNanos:     saved.Aggregated.TimeNanos,
			DurationNanos: saved.Aggregated.DurationNanos,
			Frames:        saved.Aggregated.Frames,
			Stacks:        saved.Aggregated.Stacks,
			LabelSets:     saved.Aggregated.LabelSets,
		},
	}
	for _, s := range saved.Aggregated.Samples {
		profile.Aggregated.Samples = append(profile.Aggregated.Samples, types.AggregatedSample{
			UserStack:   s.UserStack,
			KernelStack: s.KernelStack,
			LabelSet:    s.LabelSet,
			Value:       []int64{s.Value},
		})
	}
	if profile.Version != 1 && profile.Version != tuiGobVersion {
		return tuiProfile{}, fmt.Errorf("unsupported report version %d, expected %d", profile.Version, tuiGobVersion)
	}
	if profile.Version == tuiGobVersion {
		if err := profilewindow.ValidateDropReasons(profile.DroppedSamples); err != nil {
			return tuiProfile{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return tuiProfile{}, err
	}
	return profile, nil
}
