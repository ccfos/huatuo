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
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

func localEventWriter(w io.Writer, format output.Format) func(context.Context, *schedblame.Observation) error {
	encode := func(event *schedblame.Observation) error { return writeEventText(w, event) }
	if format == output.JSON {
		enc := json.NewEncoder(w)
		encode = func(event *schedblame.Observation) error {
			return enc.Encode(event)
		}
	}
	return func(ctx context.Context, event *schedblame.Observation) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return encode(event)
	}
}

func writeEventText(w io.Writer, request *schedblame.Observation) error {
	data := &request.TracerData
	internalPercent := "N/A"
	if data.CurrentInternalContentionPercent != nil {
		internalPercent = fmt.Sprintf("%.4f%%", *data.CurrentInternalContentionPercent)
	}
	event := fmt.Appendf(
		nil,
		"time=%s tracer=%s boot_id=%s cpu_css_addr=%s cgroup_id=%s cgroup_path=%q target_name=%q target_id=%s target_short_id=%s interval=%ds slice_drop_percent=%d%% current_external_contention_percent=%.4f%% current_internal_contention_percent=%s historical_p99_percent=%.4f%% external_contention_p99_factor=%.3f external_contention_threshold_percent=%.4f%% target_runtime_ns=%d internal_contention_ns=%d external_contention_ns=%d throttled_time_ns=%d\n",
		request.ObservedTimestamp.Format(time.RFC3339Nano),
		request.TracerName, data.BootID, data.CPUCSSAddr, data.CgroupID, data.CgroupPath, data.TargetContainerName, request.ContainerID,
		data.TargetContainerID, data.IntervalSecs, data.SliceDropPercent,
		data.CurrentExternalContentionPercent, internalPercent,
		data.HistoricalP99Percent, data.ExternalContentionP99Factor,
		data.ExternalContentionThresholdPercent, data.TargetRuntimeNs,
		data.InternalContentionNs, data.ExternalContentionNs, data.ThrottledTimeNs,
	)
	for _, competitor := range data.TopExternalCompetitors {
		event = fmt.Appendf(event, "  cpu_css_addr=%s cgroup_id=%s cgroup_path=%q competitor_name=%q competitor_id=%s charge_ns=%d\n",
			competitor.CPUCSSAddr, competitor.CgroupID, competitor.CgroupPath, competitor.ContainerName, competitor.ContainerID, competitor.ChargeNs)
	}
	event = append(event, '\n')
	_, err := w.Write(event)
	return err
}
