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

// This CLI supplies controlled output and failures through the real tool protocol.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolstream"
	tracingdomain "github.com/ccfos/huatuo/pkg/tracing"
)

func main() {
	tracerType := flag.String("tracer-type", "tracing", "document tracer type")
	format := flag.String("output-format", "", "fixture output format: stream")
	socket := flag.String("output-path", "", "toolstream socket")
	taskID := flag.String(toolcli.TracerTaskIDFlagName, "", "task ID to associate with remote observations")
	mode := flag.String("output-sync-mode", "sync", "remote output confirmation: sync or async")
	metadata := flag.String("stream-metadata", "", "override tracing stream metadata JSON")
	count := flag.Int("events", 3, "events to emit")
	payloadBytes := flag.Int("payload-bytes", 0, "padding bytes per event")
	delay := flag.Duration("delay", 0, "wait before sending")
	behavior := flag.String("mode", "commit", "commit, fail, invalid-storage, or stdin")
	flag.Parse()
	if *format != "stream" || *socket == "" {
		fmt.Fprintln(os.Stderr, "fixture requires --output-format stream --output-path SOCKET")
		os.Exit(2)
	}
	if err := tracingdomain.ValidateTracerType(*tracerType); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *mode != "sync" && *mode != "async" {
		fmt.Fprintf(os.Stderr, "invalid --output-sync-mode %q: expected sync or async\n", *mode)
		os.Exit(2)
	}
	syncMode := toolstream.SyncModeAsync
	if *mode == "sync" {
		syncMode = toolstream.SyncModeSync
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *socket, *taskID, *count, *payloadBytes, *delay, *behavior, *tracerType, syncMode, *metadata); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, socket, taskID string, count, payloadBytes int, delay time.Duration, mode string, tracerType string, syncMode toolstream.SyncMode, metadataJSON string) error {
	var tracerStartedUnixNano int64
	if tracerType != "event" {
		tracerStartedUnixNano = time.Now().UnixNano()
	}
	if count < 0 || count > 1000 || payloadBytes < 0 || payloadBytes > 4<<20 || delay < 0 {
		return errors.New("invalid fixture event count, padding, or delay")
	}
	id, err := toolcli.TaskIDForStream(tracerType, taskID)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(tracingdomain.StreamMetadata{
		TracerType:            tracerType,
		TracerStartedUnixNano: tracerStartedUnixNano,
	})
	if err != nil {
		return fmt.Errorf("encode tracing stream metadata: %w", err)
	}
	if metadataJSON != "" {
		metadata = []byte(metadataJSON)
	}
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath:    socket,
		ServiceName: tracingdomain.StoreServiceName,
		SyncMode:    syncMode,
		ToolName:    "tracing-fixture",
		ID:          id,
		Version:     "1",
		SendTimeout: 10 * time.Second,
		Metadata:    metadata,
	})
	if err != nil {
		return err
	}
	defer client.Close()
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if mode == "stdin" {
		var frame json.RawMessage
		if err := json.NewDecoder(os.Stdin).Decode(&frame); err != nil {
			return fmt.Errorf("read tracing frame: %w", err)
		}
		if err := client.Send(ctx, frame, toolstream.SendOptions{}); err != nil {
			return err
		}
		return toolcli.EndOutput(ctx, client, syncMode, nil)
	}
	for i := range count {
		payload := struct {
			Observed timeutil.Timestamp `json:"observed_timestamp"`
			Sequence int                `json:"sequence"`
			Value    json.Number        `json:"value"`
			Padding  string             `json:"padding,omitempty"`
		}{
			Sequence: i,
			Observed: timeutil.Now(),
			Value:    json.Number("9007199254740993"),
			Padding:  strings.Repeat("x", payloadBytes),
		}
		if mode == "invalid-storage" && i == count-1 {
			payload.Value = json.Number("18446744073709551615")
		}
		if err := client.Send(ctx, payload, toolstream.SendOptions{}); err != nil {
			return err
		}
	}
	switch mode {
	case "fail":
		return errors.New("fixture execution failed after sending data")
	case "commit", "invalid-storage":
		return toolcli.EndOutput(ctx, client, syncMode, nil)
	default:
		return fmt.Errorf("invalid fixture mode %q", mode)
	}
}
