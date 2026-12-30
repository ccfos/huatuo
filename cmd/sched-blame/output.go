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

	"github.com/ccfos/huatuo/core/autotracing"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/tracing"
)

func localEventWriter(w io.Writer, format output.Format) func(context.Context, *tracing.WriteRequest) error {
	encode := func(event *tracing.WriteRequest) error { return writeEventText(w, event) }
	if format == output.JSON {
		enc := json.NewEncoder(w)
		encode = func(event *tracing.WriteRequest) error {
			return enc.Encode(struct {
				ObservedTimestamp timeutil.Timestamp `json:"observed_timestamp"`
				TracerName        string             `json:"tracer_name"`
				ContainerID       string             `json:"container_id"`
				TracerData        any                `json:"tracer_data"`
			}{
				ObservedTimestamp: event.ObservedTimestamp,
				TracerName:        event.TracerName,
				ContainerID:       event.ContainerID,
				TracerData:        event.TracerData,
			})
		}
	}
	return func(ctx context.Context, event *tracing.WriteRequest) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return encode(event)
	}
}

func writeEventText(w io.Writer, request *tracing.WriteRequest) error {
	data, ok := request.TracerData.(*autotracing.SchedBlameExternalData)
	if !ok {
		return fmt.Errorf("unexpected sched-blame event data type %T", request.TracerData)
	}
	internalPercent := "N/A"
	if data.CurrentInternalContentionPercent != nil {
		internalPercent = fmt.Sprintf("%.4f%%", *data.CurrentInternalContentionPercent)
	}
	event := fmt.Appendf(
		nil,
		"time=%s tracer=%s target_name=%q target_id=%s target_short_id=%s interval=%ds slice_drop_percent=%d%% current_external_contention_percent=%.4f%% current_internal_contention_percent=%s historical_p99_percent=%.4f%% external_anomaly_k=%.3f external_contention_threshold_percent=%.4f%% target_runtime_ns=%d internal_contention_ns=%d external_contention_ns=%d throttled_time_ns=%d\n",
		request.ObservedTimestamp.Format(time.RFC3339Nano),
		request.TracerName, data.TargetContainerName, request.ContainerID,
		data.TargetContainerID, data.IntervalSecs, data.SliceDropPercent,
		data.CurrentExternalContentionPercent, internalPercent,
		data.HistoricalP99Percent, data.ExternalAnomalyK,
		data.ExternalContentionThresholdPercent, data.TargetRuntimeNs,
		data.InternalContentionNs, data.ExternalContentionNs, data.ThrottledTimeNs,
	)
	for _, competitor := range data.TopExternalCompetitors {
		event = fmt.Appendf(event, "  competitor_name=%q competitor_id=%s charge_ns=%d\n",
			competitor.ContainerName, competitor.ContainerID, competitor.ChargeNs)
	}
	event = append(event, '\n')
	_, err := w.Write(event)
	return err
}
