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

package schedblame

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
)

const schedBlameRatioDebugTimeLayout = "2006-01-02T15:04:05.999999999-07:00"

var schedBlameRatioDebugHeader = []string{
	"time",
	"target_dense_id",
	"target_container_id",
	"target_container_name",
	"target_css_id",
	"external_sample_valid",
	"internal_sample_valid",
	"supermonitor_waitrate_percent",
	"current_external_contention_percent",
	"current_internal_contention_percent",
	"historical_p99_percent",
	"external_contention_p99_factor",
	"external_contention_threshold_percent",
	"history_samples",
	"ready",
	"emitted",
	"target_runtime_ns",
	"internal_contention_ns",
	"external_contention_ns",
	"throttled_time_ns",
	"boot_id",
	"cpu_css_addr",
	"cgroup_id",
	"cgroup_path",
	"breached",
}

type schedBlameExternalRatioDebugSample struct {
	ref                         cgroups.CSSRef
	path                        string
	targetIndex                 int
	cssID                       uint16
	cssKnown                    bool
	containerID                 string
	containerName               string
	externalSampleValid         bool
	internalSampleValid         bool
	currentExternalRatio        float64
	currentInternalRatio        float64
	historicalP99               float64
	externalContentionP99Factor float64
	threshold                   float64
	historySamples              int
	ready                       bool
	targetRuntimeNs             uint64
	internalContentionNs        uint64
	externalContentionNs        uint64
	throttledTimeNs             uint64
	breached                    bool
	emitted                     bool
	superMonitorSample          schedBlameSuperMonitorSample
}

type IntervalBatch struct {
	bootID    string
	timestamp time.Time
	samples   []schedBlameExternalRatioDebugSample
}

type CSVWriter struct {
	buffer *bufio.Writer
	csv    *csv.Writer
}

func (writer *CSVWriter) flush() error {
	writer.csv.Flush()
	if err := writer.csv.Error(); err != nil {
		return err
	}
	return writer.buffer.Flush()
}

func schedBlameOptionalPercent(value float64, available bool) string {
	if !available {
		return ""
	}
	return strconv.FormatFloat(schedBlameRatioToPercent(value), 'g', -1, 64)
}

func schedBlameSuperMonitorDebugField(
	sample *schedBlameSuperMonitorSample,
) string {
	if !sample.valid {
		return ""
	}
	return schedBlameOptionalPercent(sample.waitrate, true)
}

func (writer *CSVWriter) Write(
	batch *IntervalBatch,
) error {
	timestamp := batch.timestamp.Format(schedBlameRatioDebugTimeLayout)
	for sampleIndex := range batch.samples {
		sample := &batch.samples[sampleIndex]
		cssID := ""
		if sample.cssKnown {
			cssID = strconv.FormatUint(uint64(sample.cssID), 10)
		}
		row := []string{
			timestamp,
			strconv.Itoa(sample.targetIndex),
			sample.containerID,
			sample.containerName,
			cssID,
			strconv.FormatBool(sample.externalSampleValid),
			strconv.FormatBool(sample.internalSampleValid),
			schedBlameSuperMonitorDebugField(
				&sample.superMonitorSample,
			),
			schedBlameOptionalPercent(
				sample.currentExternalRatio,
				sample.externalSampleValid,
			),
			schedBlameOptionalPercent(
				sample.currentInternalRatio,
				sample.internalSampleValid,
			),
			schedBlameOptionalPercent(
				sample.historicalP99,
				sample.ready,
			),
			strconv.FormatFloat(sample.externalContentionP99Factor, 'g', -1, 64),
			schedBlameOptionalPercent(
				sample.threshold,
				sample.ready,
			),
			strconv.Itoa(sample.historySamples),
			strconv.FormatBool(sample.ready),
			strconv.FormatBool(sample.emitted),
			strconv.FormatUint(sample.targetRuntimeNs, 10),
			strconv.FormatUint(sample.internalContentionNs, 10),
			strconv.FormatUint(sample.externalContentionNs, 10),
			strconv.FormatUint(sample.throttledTimeNs, 10),
			batch.bootID,
			kernaddr.Format(sample.ref.CSSAddr),
			kernaddr.Format(sample.ref.CgroupID),
			sample.path,
			strconv.FormatBool(sample.breached),
		}
		if err := writer.csv.Write(row); err != nil {
			return err
		}
	}
	return writer.flush()
}

func (state *schedBlameState) newExternalRatioDebugSample(
	targetIndex int,
	runtime, internal, external, throttled uint64,
	currentExternal, currentInternal, historicalP99, threshold float64,
	externalContentionP99Factor float64,
	historySamples int,
	externalSampleValid, internalSampleValid, ready, breached, emitted bool,
	superMonitorSample *schedBlameSuperMonitorSample,
) schedBlameExternalRatioDebugSample {
	target := state.targets[targetIndex]
	return schedBlameExternalRatioDebugSample{
		targetIndex:                 targetIndex,
		ref:                         cgroups.CSSRef{CSSAddr: target.cssAddr, CgroupID: target.cgroupID},
		path:                        target.cgroupPath,
		cssID:                       target.cssID,
		cssKnown:                    target.cssKnown,
		containerID:                 target.containerID,
		containerName:               target.name,
		externalSampleValid:         externalSampleValid,
		internalSampleValid:         internalSampleValid,
		currentExternalRatio:        currentExternal,
		currentInternalRatio:        currentInternal,
		historicalP99:               historicalP99,
		externalContentionP99Factor: externalContentionP99Factor,
		threshold:                   threshold,
		historySamples:              historySamples,
		ready:                       ready,
		targetRuntimeNs:             runtime,
		internalContentionNs:        internal,
		externalContentionNs:        external,
		throttledTimeNs:             throttled,
		emitted:                     emitted,
		breached:                    breached,
		superMonitorSample:          *superMonitorSample,
	}
}

func newCSVWriter(out io.Writer, header bool) (*CSVWriter, error) {
	buf := bufio.NewWriterSize(out, 64*1024)
	w := &CSVWriter{buffer: buf, csv: csv.NewWriter(buf)}
	if header {
		if err := w.csv.Write(schedBlameRatioDebugHeader); err != nil {
			return nil, err
		}
		if err := w.flush(); err != nil {
			return nil, err
		}
	}
	return w, nil
}

func validateCSVHeader(in io.Reader) error {
	cols, err := csv.NewReader(in).Read()
	if err != nil {
		return fmt.Errorf("read sched-blame CSV header: %w", err)
	}
	if !slices.Equal(cols, schedBlameRatioDebugHeader) {
		return errors.New("incompatible sched-blame CSV header: choose a new output file")
	}
	return nil
}

// OpenCSV appends windows to the selected CLI output destination.
func OpenCSV(path string, stdout io.Writer, check localfile.FileCheck) (io.Closer, *CSVWriter, error) {
	d, err := localfile.NewDestination(path, "sched-blame", ".csv", localfile.AppendLines, stdout)
	if err != nil {
		return nil, nil, err
	}
	d.CheckFile = check
	header := true
	var guard *os.File
	if !output.IsStdout(path) {
		// Hold the inode lock from the header inspection until its first flush.
		// Concurrent sessions must never append a second header or a different schema.
		d.CheckFile = func(name string, info os.FileInfo) error {
			if check != nil {
				if err := check(name, info); err != nil {
					return err
				}
			}
			file, err := os.Open(name)
			if errors.Is(err, os.ErrPermission) && info.Size() == 0 {
				file, err = os.OpenFile(name, os.O_WRONLY, 0)
			}
			if err != nil {
				return err
			}
			guard = file
			if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				return fmt.Errorf("lock CSV header in %q; retry when the file is available: %w", name, err)
			}
			current, err := file.Stat()
			if err != nil {
				return err
			}
			if !os.SameFile(info, current) {
				return fmt.Errorf("CSV destination %q changed while opening", name)
			}
			header = current.Size() == 0
			if header {
				return nil
			}
			return validateCSVHeader(file)
		}
	}
	w, err := d.Open()
	if guard != nil {
		defer guard.Close()
	}
	if err != nil {
		return nil, nil, err
	}
	writer, err := newCSVWriter(w, header)
	if err != nil {
		return nil, nil, errors.Join(err, d.Close())
	}
	return d, writer, nil
}
