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
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/dropwatch"
	"github.com/ccfos/huatuo/internal/linkstatus"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

// writer is the single write destination for a dropwatch session.
type writer interface {
	Write(ev *types.DropWatchTracing) error
}

type textWriter struct{ w io.Writer }

func (s *textWriter) Write(ev *types.DropWatchTracing) error {
	line := make([]byte, 0, 256+len(ev.Stack)+6*strings.Count(ev.Stack, "\n"))
	line = append(line, ev.ObservedTimestamp.FormatUTC()...)
	if ev.KernelObservedTimestamp != nil {
		line = append(line, " kernel_observed_timestamp="...)
		line = append(line, ev.KernelObservedTimestamp.FormatUTC()...)
	}
	line = append(line, ' ')
	line = append(line, ev.Layers.String()...)
	line = append(line, " reason="...)
	if ev.DropReasonGroup != "" {
		line = append(line, ev.DropReasonGroup...)
		line = append(line, '/')
	}
	line = append(line, ev.DropReason...)
	if ev.DropSource != "" {
		line = append(line, " drop_source="...)
		line = append(line, ev.DropSource...)
	}
	if ev.DropLocation != "" {
		line = append(line, " drop_location="...)
		line = append(line, ev.DropLocation...)
	}
	line = append(line, " len="...)
	line = strconv.AppendUint(line, uint64(ev.PacketLenBytes), 10)
	line = append(line, " dev="...)
	line = append(line, ev.NetdevName...)
	line = append(line, " pid="...)
	line = strconv.AppendUint(line, ev.PID, 10)
	line = append(line, '[')
	line = append(line, ev.Comm...)
	line = append(line, "] addr="...)
	line = append(line, ev.PacketSkbAddr...)
	line = append(line, '\n')
	line = symbol.AppendStackLines(line, ev.Stack)
	n, err := s.w.Write(line)
	if err == nil && n != len(line) {
		return io.ErrShortWrite
	}
	return err
}

type jsonWriter struct{ w io.Writer }

func (s *jsonWriter) Write(ev *types.DropWatchTracing) error {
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

func (s *socketWriter) Write(ev *types.DropWatchTracing) error {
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
			return nil, nil, fmt.Errorf("create event sink: %w", err)
		}
		outputCtx := context.WithoutCancel(runCtx)
		cleanup := func(failure error) error {
			endErr := toolcli.EndOutput(outputCtx, client, options.syncMode, failure)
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

	if options.outputFormat != output.Text && options.outputFormat != output.JSON {
		return nil, nil, fmt.Errorf("unsupported output %q", options.outputFormat)
	}
	dest := toolcli.OutputOptions{Format: options.outputFormat, Path: options.outputPath}
	w, closeOutput, err := dest.OpenLocal(stdout, "dropwatch", localfile.Append)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func(error) error { return closeOutput() }
	if options.outputFormat == output.JSON {
		return &jsonWriter{w: w}, cleanup, nil
	}
	return &textWriter{w: w}, cleanup, nil
}

func formatEvent(ev *abi.DropwatchPacketEvent, names dropwatch.ReasonNames) (*types.DropWatchTracing, error) {
	observedTimestamp := timeutil.Now()
	kernelObservedTimestamp, err := timeutil.KtimeToTimestamp(ev.Meta.KernelObservedNS)
	if err != nil {
		return nil, fmt.Errorf("convert dropwatch kernel observation time: %w", err)
	}
	p, err := dropwatch.DecodePacket(ev)
	if err != nil {
		log.WithError(err).Debug("parse dropwatch packet")
	}

	frames := symbol.KsymStackStrs(ev.Stack[:], symbol.KsymStackMaxDepth)
	stackStr := strings.Join(frames, "\n")
	metadata := dropwatch.ResolveMetadata(&ev.Meta, names)

	return &types.DropWatchTracing{
		ObservedTimestamp:       observedTimestamp,
		KernelObservedTimestamp: &kernelObservedTimestamp,
		DropSource:              metadata.Source,
		DropReason:              metadata.Reason,
		DropReasonGroup:         metadata.ReasonGroup,
		DropLocation:            kernaddr.Format(ev.Meta.DropLocation),
		Comm:                    bytesutil.ToStr(ev.Meta.Comm[:]),
		PID:                     ev.Meta.TGIDPID >> 32,
		MemoryCgroupCSSAddr:     kernaddr.Format(ev.Meta.MemcgCSSAddr),
		NetNamespaceCookie:      ev.Meta.NetNamespaceCookie,
		NetNamespaceInum:        ev.Meta.NetNamespaceInum,
		NetdevName:              bytesutil.ToStr(ev.Meta.DevName[:]),
		NetdevIfindex:           ev.Meta.Ifindex,
		NetdevQueueMapping:      ev.Meta.QueueMapping,
		NetdevLinkStatus:        linkstatus.FlagsRaw(ev.Meta.DevFlags),
		PacketSkbAddr:           kernaddr.Format(ev.Meta.SKBAddr),
		PacketEthProto:          "0x" + strconv.FormatUint(uint64(ev.PktHdr.EthProto), 16),
		PacketLenBytes:          ev.PktHdr.PacketLenBytes,
		Layers:                  p,
		Stack:                   stackStr,
	}, nil
}
