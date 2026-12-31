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

package retransmit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

const textEventBufferSize = 512

// writer is the single write destination for a tcpshark session.
type writer interface {
	Write(ev *types.TCPRetransmitTracing) error
}

type textWriter struct{ w io.Writer }

func (s *textWriter) Write(ev *types.TCPRetransmitTracing) error {
	// Full events are normally below 512 bytes, so one allocation covers the
	// common hot path without retaining an unbounded buffer between events.
	line := make([]byte, 0, textEventBufferSize+len(ev.DropStack)+6*strings.Count(ev.DropStack, "\n"))
	line = append(line, ev.ObservedTimestamp.FormatUTC()...)
	line = append(line, " ["...)
	line = append(line, ev.Phase...)
	line = append(line, '/')
	line = append(line, ev.TCPReason...)
	line = append(line, "] "...)
	line = append(line, ev.TCPSaddr...)
	line = append(line, ':')
	line = strconv.AppendUint(line, uint64(ev.TCPSport), 10)
	line = append(line, " > "...)
	line = append(line, ev.TCPDaddr...)
	line = append(line, ':')
	line = strconv.AppendUint(line, uint64(ev.TCPDport), 10)
	line = append(line, " state="...)
	line = append(line, ev.TCPState...)
	line = append(line, " event_type="...)
	line = append(line, ev.EventType...)
	if ev.KernelObservedTimestamp != nil {
		line = append(line, " kernel_observed_timestamp="...)
		line = append(line, ev.KernelObservedTimestamp.FormatUTC()...)
	}
	if ev.EventType == "tcp_retransmit_synack" {
		line = append(line, " [SYNACK]"...)
	}
	if ev.SkbAddr != "" {
		line = append(line, " skb="...)
		line = append(line, ev.SkbAddr...)
	}
	line = append(line, " seq="...)
	line = strconv.AppendUint(line, uint64(ev.TCPSeq), 10)
	if ev.TCPEndSeq != 0 {
		line = append(line, " end="...)
		line = strconv.AppendUint(line, uint64(ev.TCPEndSeq), 10)
	}
	line = append(line, " ack="...)
	line = strconv.AppendUint(line, uint64(ev.TCPAckSeq), 10)
	if ev.TCPFlags != "" {
		line = append(line, " flags="...)
		line = append(line, ev.TCPFlags...)
	}
	line = append(line, " pid="...)
	line = strconv.AppendUint(line, ev.PID, 10)
	line = append(line, " comm="...)
	line = append(line, ev.Comm...)
	line = append(line, " ca="...)
	line = strconv.AppendUint(line, uint64(ev.CaState), 10)
	line = append(line, " retrans="...)
	line = strconv.AppendUint(line, uint64(ev.IcskRetransmits), 10)
	line = append(line, " icsk_pending="...)
	line = strconv.AppendUint(line, uint64(ev.IcskPending), 10)
	if ev.ReordSeen != 0 {
		line = append(line, " reord_seen="...)
		line = strconv.AppendUint(line, uint64(ev.ReordSeen), 10)
	}
	if ev.DsackDups != 0 {
		line = append(line, " dsack_dups="...)
		line = strconv.AppendUint(line, uint64(ev.DsackDups), 10)
	}
	if ev.ContainerID != "" {
		line = append(line, " container_id="...)
		line = append(line, ev.ContainerID...)
	}
	if ev.MemoryCgroupCSSAddr != "" {
		line = append(line, " memory_cgroup_css_addr="...)
		line = append(line, ev.MemoryCgroupCSSAddr...)
	}
	if ev.NetNamespaceCookie != 0 {
		line = append(line, " net_namespace_cookie="...)
		line = strconv.AppendUint(line, ev.NetNamespaceCookie, 10)
	}
	if ev.NetNamespaceInum != 0 {
		line = append(line, " net_namespace_inum="...)
		line = strconv.AppendUint(line, uint64(ev.NetNamespaceInum), 10)
	}
	if ev.DropLocation != "" {
		line = append(line, " drop_location="...)
		line = append(line, ev.DropLocation...)
	}
	if ev.DropSource != "" {
		line = append(line, " drop_source="...)
		line = append(line, ev.DropSource...)
	}
	if ev.DropReason != "" {
		line = append(line, " drop_reason="...)
		line = append(line, ev.DropReason...)
	}
	if ev.DropReasonGroup != "" {
		line = append(line, " drop_reason_group="...)
		line = append(line, ev.DropReasonGroup...)
	}
	if ev.CorrelationReason != "" {
		line = append(line, " reason="...)
		line = append(line, ev.CorrelationReason...)
	}
	if ev.NetNamespace {
		line = append(line, " matched_net_namespace=true"...)
	}
	if status := ev.DropPerfStatus; status != nil {
		line = append(line, " dropwatch_map_counters_available="...)
		line = strconv.AppendBool(line, status.HasMapCounters)
		line = append(line, " dropwatch_perf_lost="...)
		line = strconv.AppendUint(line, status.PerfLost, 10)
		line = append(line, " dropwatch_lost_samples="...)
		line = strconv.AppendUint(line, status.LostSamples, 10)
		line = append(line, " dropwatch_rate_limited="...)
		line = strconv.AppendUint(line, status.RateLimited, 10)
	}
	line = append(line, '\n')

	line = appendDropStack(line, ev.DropStack)
	n, err := s.w.Write(line)
	if err == nil && n != len(line) {
		return io.ErrShortWrite
	}
	return err
}

// appendDropStack keeps a multiline event together in a single destination write.
func appendDropStack(dst []byte, stack string) []byte {
	i := 0
	for frame := range strings.SplitSeq(stack, "\n") {
		if frame == "" {
			continue
		}
		dst = append(dst, "\t#"...)
		dst = strconv.AppendInt(dst, int64(i), 10)
		if i < 10 {
			dst = append(dst, ' ')
		}
		dst = append(dst, "  "...)
		dst = append(dst, frame...)
		dst = append(dst, '\n')
		i++
	}
	return dst
}

type jsonWriter struct{ w io.Writer }

func (s *jsonWriter) Write(ev *types.TCPRetransmitTracing) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	n, err := s.w.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

type socketWriter struct {
	client    *toolstream.Client
	outputCtx context.Context
}

func (s *socketWriter) Write(ev *types.TCPRetransmitTracing) error {
	return s.client.Send(s.outputCtx, ev, toolstream.SendOptions{})
}

type writerOptions struct {
	tracerType            string
	tracerStartedUnixNano int64
	outputFormat          output.Format
	outputPath            string
	toolName              string
	version               string
	taskID                string
	syncMode              toolstream.SyncMode
}

func newWriter(runCtx context.Context, stdout io.Writer, options *writerOptions) (writer, func(error) error, error) {
	if options.outputFormat == output.Stream {
		id, err := toolcli.TaskIDForStream(options.tracerType, options.taskID)
		if err != nil {
			return nil, nil, err
		}

		metadata, err := json.Marshal(tracingdomain.StreamMetadata{
			TracerType:            options.tracerType,
			TracerStartedUnixNano: options.tracerStartedUnixNano,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("encode tracing stream metadata: %w", err)
		}
		client, err := toolstream.NewClient(&toolstream.ClientOptions{
			SockPath:    options.outputPath,
			ServiceName: tracingdomain.StoreServiceName,
			SyncMode:    options.syncMode,
			ToolName:    options.toolName,
			Version:     options.version,
			ID:          id,
			Metadata:    metadata,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("open stream output: %w", err)
		}
		outputCtx := context.WithoutCancel(runCtx)
		cleanup := func(failure error) error {
			endErr := toolcli.EndOutput(outputCtx, client, options.syncMode, failure)
			if options.syncMode != toolstream.SyncModeSync && runCtx.Err() != nil && errors.Is(endErr, toolstream.ErrOutputTimeout) {
				endErr = nil
			}

			if closeErr := client.Close(); closeErr != nil {
				return errors.Join(endErr, closeErr)
			}

			return endErr
		}

		return &socketWriter{
			client:    client,
			outputCtx: outputCtx,
		}, cleanup, nil
	}
	if output.IsStdout(options.outputPath) && stdout == nil {
		return nil, nil, fmt.Errorf("output is nil")
	}

	if options.outputFormat != output.Text && options.outputFormat != output.JSON {
		return nil, nil, fmt.Errorf("unsupported output %q", options.outputFormat)
	}
	dest := toolcli.OutputOptions{Format: options.outputFormat, Path: options.outputPath}
	w, closeOutput, err := dest.OpenLocal(stdout, "tcpshark", localfile.Append)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func(error) error { return closeOutput() }
	if options.outputFormat == output.JSON {
		return &jsonWriter{w: w}, cleanup, nil
	}
	return &textWriter{w: w}, cleanup, nil
}
