// Copyright 2026, 2027 The HuaTuo Authors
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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolcli"
)

func TestStandaloneEventFileAppendsCurrentPercentages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events", "contention.txt")
	var eventData schedblame.Contention
	require.NoError(t, json.Unmarshal([]byte(`{
"target_container_id":"0123456789abc",
"target_container_name":"target workload",
"interval_secs":1,
"current_external_contention_percent":75,
"current_internal_contention_percent":50,
"historical_p99_percent":20,
"external_contention_p99_factor":1.2,
"external_contention_threshold_percent":24,
"target_runtime_ns":100,
"internal_contention_ns":50,
"external_contention_ns":300,
"throttled_time_ns":400,
"top_external_competitors":[{
"container_id":"fedcba9876543","container_name":"competitor","charge_ns":300
}]
}`), &eventData))
	request := &schedblame.Observation{
		TracerName:        "sched_blame_external",
		ContainerID:       "0123456789abcdef",
		ObservedTimestamp: timeutil.Timestamp{Time: time.Date(2026, 10, 23, 8, 0, 1, 2, time.UTC)},
		TracerData:        eventData,
	}
	for range 2 {
		w, closeOutput, err := (toolcli.OutputOptions{Format: "text", Path: path}).OpenLocal(io.Discard, "sched-blame", localfile.Append)
		require.NoError(t, err)
		require.NoError(t, localEventWriter(w, "text")(context.Background(), request))
		require.NoError(t, closeOutput())
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	actualOutput := string(raw)
	assert.Equal(t, 2, strings.Count(actualOutput, "tracer=sched_blame_external"))
	assert.Contains(t, actualOutput, "time=2026-10-23T08:00:01.000000002Z")
	assert.Contains(t, actualOutput, "current_external_contention_percent=75.0000%")
	assert.Contains(t, actualOutput, "current_internal_contention_percent=50.0000%")
	assert.Contains(t, actualOutput, "throttled_time_ns=400")
	assert.Contains(t, actualOutput, `competitor_name="competitor" competitor_id=fedcba9876543 charge_ns=300`)
}

func TestStandaloneEventFileInternalRatioAvailability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.txt")
	w, closeOutput, err := (toolcli.OutputOptions{Format: "text", Path: path}).OpenLocal(io.Discard, "sched-blame", localfile.Append)
	require.NoError(t, err)
	eventData := schedblame.Contention{}
	request := &schedblame.Observation{TracerData: eventData}
	require.NoError(t, localEventWriter(w, "text")(context.Background(), request))
	zero := 0.0
	request.TracerData.CurrentInternalContentionPercent = &zero
	require.NoError(t, localEventWriter(w, "text")(context.Background(), request))
	require.NoError(t, closeOutput())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "current_internal_contention_percent=N/A")
	assert.Contains(t, string(raw), "current_internal_contention_percent=0.0000%")
}

func TestStandaloneEventFileRejectsCancelledAndInvalidWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.txt")
	w, closeOutput, err := (toolcli.OutputOptions{Format: "text", Path: path}).OpenLocal(io.Discard, "sched-blame", localfile.Append)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := &schedblame.Observation{TracerData: schedblame.Contention{}}
	require.ErrorIs(t, localEventWriter(w, "text")(ctx, request), context.Canceled)
	require.NoError(t, closeOutput())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, raw)
}

func TestStandaloneJSONMatchesFile(t *testing.T) {
	var stdout bytes.Buffer
	path := filepath.Join(t.TempDir(), "events.jsonl")
	event := &schedblame.Observation{
		ObservedTimestamp: timeutil.Now(),
		TracerName:        "sched_blame_external",
		ContainerID:       strings.Repeat("a", 64),
		TracerData:        schedblame.Contention{IntervalSecs: 1},
	}
	for _, target := range []string{"stdout", path} {
		w, closeOutput, err := (toolcli.OutputOptions{Format: "json", Path: target}).OpenLocal(&stdout, "sched-blame", localfile.Append)
		require.NoError(t, err)
		require.NoError(t, localEventWriter(w, "json")(t.Context(), event))
		require.NoError(t, closeOutput())
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, stdout.Bytes(), raw)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	require.Len(t, fields, 4)
	require.Equal(t, event.ObservedTimestamp.FormatUTC(), fields["observed_timestamp"])
	require.Equal(t, event.TracerName, fields["tracer_name"])
	require.Equal(t, event.ContainerID, fields["container_id"])
	require.IsType(t, map[string]any{}, fields["tracer_data"])
	require.Equal(t, float64(1), fields["tracer_data"].(map[string]any)["interval_secs"])
}

func TestStandaloneJSONAppendRecords(t *testing.T) {
	for _, existing := range []string{"", `{"id":1}`, "{\"id\":1}\n"} {
		t.Run(existing, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events")
			require.NoError(t, os.WriteFile(path, []byte(existing), 0o600))
			out := toolcli.OutputOptions{Format: "json", Path: path}
			var encoders [2]*json.Encoder
			for i := range encoders {
				w, closeFile, err := out.OpenLocal(io.Discard, "sched-blame", localfile.Append)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, closeFile()) })
				encoders[i] = json.NewEncoder(w)
			}

			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, existing, string(data))

			// Both handles saw the original tail. Let one finish any repair
			// before concurrent appends because the repair lock is nonblocking.
			require.NoError(t, encoders[0].Encode(map[string]int{"id": 2}))
			var wg sync.WaitGroup
			for i, enc := range encoders {
				wg.Go(func() {
					assert.NoError(t, enc.Encode(map[string]int{"id": i + 3}))
				})
			}
			wg.Wait()

			data, err = os.ReadFile(path)
			require.NoError(t, err)
			require.True(t, bytes.HasSuffix(data, []byte{'\n'}))
			var ids []int
			for line := range bytes.SplitSeq(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'}) {
				var record struct {
					ID int `json:"id"`
				}
				require.NoError(t, json.Unmarshal(line, &record))
				ids = append(ids, record.ID)
			}
			want := []int{2, 3, 4}
			if existing != "" {
				want = append(want, 1)
			}
			require.ElementsMatch(t, want, ids)
		})
	}
}

func TestStandaloneOutputDirectoryNamedStdout(t *testing.T) {
	t.Chdir(t.TempDir())
	var stdout bytes.Buffer
	for range 2 { // Exercise both a new directory and an existing one.
		out := toolcli.OutputOptions{Format: "json", Path: "stdout/"}
		w, closeFile, err := out.OpenLocal(&stdout, "sched-blame", localfile.Append)
		require.NoError(t, err)
		_, err = io.WriteString(w, "{}\n")
		require.NoError(t, err)
		require.NoError(t, closeFile())
	}
	require.Empty(t, stdout.String())
	files, err := filepath.Glob("stdout/sched-blame_*.jsonl")
	require.NoError(t, err)
	require.Len(t, files, 2)
	for _, f := range files {
		data, err := os.ReadFile(f)
		require.NoError(t, err)
		require.Equal(t, "{}\n", string(data))
	}
}

func TestStandaloneCSVRejectsRenamedLogBeforeHeader(t *testing.T) {
	dir := t.TempDir()
	diagnostic, path := filepath.Join(dir, "run.log"), filepath.Join(dir, "windows.csv")
	app := newApp()
	app.Action = func(ctx *cli.Context) error {
		out, err := toolcli.ParseOutput(ctx, schedOutput)
		require.NoError(t, err)
		closeLog, err := toolcli.ConfigureLogging(ctx, log.DefaultConfig(), io.Discard, &out)
		require.NoError(t, err)
		defer func() { require.NoError(t, closeLog()) }()
		require.NoError(t, os.Rename(diagnostic, path))
		_, _, err = schedblame.OpenCSV(out.Path, ctx.App.Writer, out.CheckFile)
		return err
	}
	require.ErrorContains(t, app.Run([]string{"sched-blame", "--output-format", "csv", "--output-path", path, "--log-file", diagnostic}), "same destination")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Empty(t, data)
}
