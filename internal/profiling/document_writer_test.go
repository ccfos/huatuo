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

package profiling

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
)

func TestNewDocumentWriterRequiresConcreteDependencies(t *testing.T) {
	if _, err := NewDocumentWriter(nil, nil); err == nil {
		t.Fatal("NewDocumentWriter(nil, nil) error = nil")
	}
}

func TestProfileSampleContainers(t *testing.T) {
	const host = observation.FieldContainerHostname
	ref := types.ProfileCgroup{Subsystem: "memory", CSSAddr: 9999999999991111, CgroupID: 42}
	other := ref
	other.CgroupID++
	sample := aggregation.Sample{
		UserFrames: []types.ProfileFrame{{Name: "shared"}},
		Labels:     []types.ProfileLabel{types.ProfileStringLabel(host, "stale")},
		Value:      []int64{1, 200},
	}
	agg := aggregation.New()
	for _, group := range []types.ProfileCgroup{ref, other, other} {
		sample.Cgroup = group
		if err := agg.Add(&sample); err != nil {
			t.Fatal(err)
		}
	}
	a := agg.Drain()
	a.TimeNanos, a.DurationNanos = 1, 10
	if len(a.Samples) != 2 || len(a.Cgroups) != 2 {
		t.Fatalf("cgroup identities combined before attribution: %+v", a)
	}
	wire, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}

	for _, container := range []*pod.Container{
		{
			ID:       "worker",
			Hostname: "pod-a",
			Labels:   map[string]any{observation.FieldContainerNamespace: "ns"},
		},
		{
			ID:     "worker",
			Labels: map[string]any{observation.FieldContainerNamespace: "ns"},
		},
		nil,
	} {
		var received types.AggregatedProfile
		if err := json.Unmarshal(wire, &received); err != nil {
			t.Fatal(err)
		}
		lookup := func(group types.ProfileCgroup) *pod.Container {
			if group == ref {
				return container
			}
			return nil
		}
		if err := resolveSampleContainers(t.Context(), &received, lookup); err != nil {
			t.Fatal(err)
		}
		if received.Cgroups != nil || received.TimeNanos != 1 || received.DurationNanos != 10 {
			t.Fatalf("unexpected profile metadata after attribution: %+v", received)
		}
		if container == nil {
			if len(received.Samples) != 1 || !slices.Equal(received.Samples[0].Value, []int64{3, 600}) {
				t.Fatalf("unresolved samples did not merge: %+v", received.Samples)
			}
			continue
		}
		if len(received.Samples) != 2 {
			t.Fatalf("expected two container groups: %+v", received)
		}
		for i := range received.Samples {
			row := &received.Samples[i]
			labels := window.Labels(&received, row)
			hasID := slices.Contains(labels, types.ProfileStringLabel(types.ProfileLabelSampleContainerID, "worker"))
			names := []string{}
			for j := range labels {
				if labels[j].Name == host {
					names = append(names, labels[j].StringValue)
				}
			}
			want := []string{}
			if i == 0 && container.Hostname != "" {
				want = append(want, container.Hostname)
			}
			if hasID != (i == 0) || !slices.Equal(names, want) ||
				!slices.Equal(row.Value, []int64{int64(i + 1), int64(i+1) * 200}) {
				t.Fatalf("sample %d: labels=%v values=%v", i, labels, row.Value)
			}
		}
	}
}

func TestDocumentWriterRequiresRequest(t *testing.T) {
	writer, _ := newPersistentDocumentWriter(t)
	if err := writer.Handle(t.Context(), nil); err == nil {
		t.Fatal("nil request accepted")
	}

	if err := writer.Handle(t.Context(), &toolstream.Request[types.ProfilingWindow]{}); err == nil {
		t.Fatal("empty task ID accepted")
	}
}

func TestDocumentWriterPersistsWindowSynchronously(t *testing.T) {
	const toolName = "custom-profiler"
	writer, backend := newPersistentDocumentWriter(t)
	session := &toolstream.Request[types.ProfilingWindow]{
		ToolName: toolName,
		TaskID:   "profile-task-1",
	}

	session.Data = validProfilingWindow()
	if err := writer.Handle(t.Context(), session); err != nil {
		t.Fatalf("DocumentWriter.Handle() error = %v", err)
	}

	if backend.syncWrites != 1 || backend.asyncWrites != 0 {
		t.Fatalf(
			"profile writes = (sync=%d, async=%d), want (1, 0)",
			backend.syncWrites,
			backend.asyncWrites,
		)
	}

	if got := backend.lastRecord.Fields[types.DocumentFieldTracerID]; got != "profile-task-1" {
		t.Fatalf("document tracer ID = %q, want %q", got, "profile-task-1")
	}

	if got := backend.lastRecord.Fields[types.DocumentFieldTracerName]; got != toolName {
		t.Fatalf("document tracer name = %q, want %q", got, toolName)
	}

	if got := backend.lastRecord.Fields[types.DocumentFieldTracerType]; got != types.TracerRunTypeProfiling {
		t.Fatalf("document tracer type = %q, want %q", got, types.TracerRunTypeProfiling)
	}

	var document profilingstore.Document
	if err := json.Unmarshal(backend.lastRecord.Data, &document); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if got := document.ProfileData.ProfileTypes[0]; got != "process_cpu:cpu:nanoseconds:cpu:nanoseconds" {
		t.Fatalf("document profile type = %q", got)
	}

	if got := document.ProfileData.Metrics.DroppedSamples[types.DropReasonAggregationQueue]; got != 7 {
		t.Fatalf("document dropped sample count = %d, want 7", got)
	}
}

func TestDocumentWriterPersistsEveryWindowSynchronously(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	session := &toolstream.Request[types.ProfilingWindow]{
		ToolName: "profiler",
		TaskID:   "profile-task-1",
	}

	for i := range 2 {
		window := validProfilingWindow()
		window.Profile.TimeNanos += int64(time.Duration(i) * time.Minute)
		session.Data = window
		if err := writer.Handle(t.Context(), session); err != nil {
			t.Fatalf("DocumentWriter.Handle() error = %v", err)
		}
	}

	if backend.syncWrites != 2 || backend.asyncWrites != 0 {
		t.Fatalf(
			"profile writes = (sync=%d, async=%d), want (2, 0)",
			backend.syncWrites,
			backend.asyncWrites,
		)
	}
}

func TestDocumentWriterRejectsIncompleteWindow(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*types.ProfilingWindow)
		want   string
	}{
		{
			name: "missing profile type",
			modify: func(window *types.ProfilingWindow) {
				window.ProfileType = ""
			},
			want: "profile type is required",
		},
		{
			name: "missing profile",
			modify: func(window *types.ProfilingWindow) {
				window.Profile = nil
			},
			want: "profile is required",
		},
		{
			name: "missing profile start timestamp",
			modify: func(window *types.ProfilingWindow) {
				window.Profile.TimeNanos = 0
			},
			want: "profile start timestamp is required",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer, backend := newPersistentDocumentWriter(t)
			session := &toolstream.Request[types.ProfilingWindow]{
				ToolName: "profiler",
				TaskID:   "profile-task-1",
			}
			window := validProfilingWindow()
			test.modify(window)

			session.Data = window
			err := writer.Handle(t.Context(), session)
			if err == nil {
				t.Fatal("DocumentWriter.Handle() error = nil")
			}

			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DocumentWriter.Handle() error = %q, want containing %q", err, test.want)
			}

			if backend.syncWrites != 0 || backend.asyncWrites != 0 {
				t.Fatalf(
					"profile writes = (sync=%d, async=%d), want (0, 0)",
					backend.syncWrites,
					backend.asyncWrites,
				)
			}
		})
	}
}

func validProfilingWindow() *types.ProfilingWindow {
	return &types.ProfilingWindow{
		ProfileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
		Profile: &profilev1.Profile{
			TimeNanos: time.Date(
				2026,
				8,
				28,
				2,
				30,
				0,
				0,
				time.UTC,
			).UnixNano(),
		},
		DroppedSamples: map[string]uint64{types.DropReasonAggregationQueue: 7},
	}
}

type profileBackend struct {
	saveErr     error
	commitErr   error
	commits     int
	asyncWrites int
	syncWrites  int
	lastRecord  driver.Record
}

func (*profileBackend) Init(context.Context, string, []driver.Index) error { return nil }

func (b *profileBackend) Save(
	_ context.Context,
	record driver.Record,
	options driver.SaveOptions,
) error {
	if strings.HasPrefix(record.ID, "profiling-publication:") {
		b.commits++
		return b.commitErr
	}

	if options.WaitForVisibility {
		b.syncWrites++
	} else {
		b.asyncWrites++
	}

	b.lastRecord = record

	return b.saveErr
}

func (*profileBackend) Get(context.Context, string) (driver.Record, error) {
	return driver.Record{}, driver.ErrNotFound
}

func (*profileBackend) Delete(context.Context, string) error { return nil }

func (*profileBackend) DeleteByQuery(context.Context, driver.DeleteQuery) (int64, error) {
	return 0, nil
}

func (*profileBackend) Query(context.Context, driver.Query, func([]driver.Record) error) error {
	return nil
}

func (*profileBackend) Count(context.Context, driver.Query) (int64, error) { return 0, nil }

func (*profileBackend) Values(context.Context, string, driver.Query, int) ([]string, error) {
	return nil, nil
}

func (*profileBackend) Close(context.Context) error { return nil }

func newPersistentDocumentWriter(t *testing.T) (*DocumentWriter, *profileBackend) {
	t.Helper()
	backend := &profileBackend{}
	driver.RegisterBackend("elasticsearch", func(*driver.Config) (driver.Backend, error) {
		return backend, nil
	})

	store, err := profilingstore.NewFromConfig(t.Context(), profilingstore.Config{
		Index: "profiling-results-test",
	})
	if err != nil {
		t.Fatalf("profilingstore.NewFromConfig() error = %v", err)
	}

	writer, err := NewDocumentWriter(
		store,
		document.New(&observation.Metadata{
			Region:   "test",
			Hostname: "test-node",
		}),
	)
	if err != nil {
		t.Fatalf("NewDocumentWriter() error = %v", err)
	}

	return writer, backend
}

func TestHandleStoresFinalWindowBeforeConditionalCommit(t *testing.T) {
	for _, failure := range []string{"", "prior", "current", "write", "commit", "missing-commit"} {
		t.Run(failure, func(t *testing.T) {
			writer, backend := newPersistentDocumentWriter(t)
			request := &toolstream.Request[types.ProfilingWindow]{
				ToolName: "profiler",
				TaskID:   "task",
				Data:     validProfilingWindow(),
				End:      true,
				Commit:   true,
			}
			sentinel := errors.New("storage failure")
			switch failure {
			case "prior":
				request.PriorErr = sentinel
			case "current":
				request.Err = sentinel
			case "write":
				backend.saveErr = sentinel
			case "commit":
				backend.commitErr = sentinel
			case "missing-commit":
				request.Commit = false
			}

			err := writer.Handle(t.Context(), request)
			wantErr := failure == "write" || failure == "commit" || failure == "missing-commit"
			if (err != nil) != wantErr {
				t.Fatalf("Handle: %v", err)
			}

			if backend.syncWrites != 1 {
				t.Fatalf("window writes=%d", backend.syncWrites)
			}

			wantCommits := 0
			if failure == "" || failure == "commit" {
				wantCommits = 1
			}

			if backend.commits != wantCommits {
				t.Fatalf("commits=%d want=%d", backend.commits, wantCommits)
			}
		})
	}
}

func TestDocumentWriterRequiresToolName(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	request := &toolstream.Request[types.ProfilingWindow]{
		TaskID: "task",
		Data:   validProfilingWindow(),
		End:    true,
		Commit: true,
	}
	err := writer.Handle(t.Context(), request)
	if err == nil || !strings.Contains(err.Error(), "tool name is required") {
		t.Fatalf("Handle() error = %v", err)
	}

	if backend.syncWrites != 0 || backend.commits != 0 {
		t.Fatalf("writes=%d commits=%d", backend.syncWrites, backend.commits)
	}
}

func TestDocumentWriterRejectsInvalidAggregatesBeforeStorage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		modify  func(*types.AggregationWindow)
	}{
		{
			name:    "old protocol",
			version: "1",
			modify:  func(*types.AggregationWindow) {},
		},
		{
			name:    "old aggregate protocol",
			version: "2",
			modify:  func(*types.AggregationWindow) {},
		},
		{
			name:    "missing primary type",
			version: "4",
			modify: func(w *types.AggregationWindow) {
				w.SampleTypes = []types.SampleType{{Type: "other", Unit: "nanoseconds"}}
			},
		},
		{
			name:    "wrong primary unit",
			version: "4",
			modify: func(w *types.AggregationWindow) {
				w.SampleTypes = []types.SampleType{{Type: "cpu", Unit: "bytes"}}
			},
		},
		{
			name:    "cgroup references missing label set",
			version: "4",
			modify: func(w *types.AggregationWindow) {
				w.Aggregated.Cgroups = map[uint32]types.ProfileCgroup{1: {Subsystem: "cpu"}}
			},
		},
		{
			name:    "misordered IO count",
			version: "4",
			modify: func(w *types.AggregationWindow) {
				w.ProfileType = profiling.ProfileTypeIOBytes
				w.SampleTypes = types.IOProfileSampleTypes()
				w.SampleTypes[0], w.SampleTypes[2] = w.SampleTypes[2], w.SampleTypes[0]
				w.Aggregated.Samples[0].Value = []int64{512, 4000, 2}
			},
		},
		{
			name:    "wrong IO duration unit",
			version: "4",
			modify: func(w *types.AggregationWindow) {
				w.ProfileType = profiling.ProfileTypeIOBytes
				w.SampleTypes = types.IOProfileSampleTypes()
				w.SampleTypes[1].Unit = "seconds"
				w.Aggregated.Samples[0].Value = []int64{2, 4, 512}
			},
		},
		{
			name:    "missing frame",
			version: "4",
			modify:  func(w *types.AggregationWindow) { w.Aggregated.Stacks = [][]uint32{{3}} },
		},
		{
			name:    "missing stack",
			version: "4",
			modify:  func(w *types.AggregationWindow) { w.Aggregated.Samples[0].UserStack = 2 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, backend := newPersistentDocumentWriter(t)
			w := &types.AggregationWindow{
				ProfileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
				Aggregated: types.AggregatedProfile{
					TimeNanos: 123,
					Frames:    []types.ProfileFrame{{Name: "work"}},
					Stacks:    [][]uint32{{0}},
					Samples: []types.AggregatedSample{{
						UserStack: 1,
						Value:     []int64{7},
					}},
				},
			}
			tc.modify(w)
			raw, err := json.Marshal(w)
			if err != nil {
				t.Fatal(err)
			}

			payload := json.RawMessage(raw)
			if err := writer.HandleStream(t.Context(), &toolstream.Request[json.RawMessage]{
				ToolName: "profiler",
				TaskID:   "task",
				Version:  tc.version,
				Data:     &payload,
				End:      true,
				Commit:   true,
			}); err == nil {
				t.Fatal("invalid aggregate accepted")
			}

			if backend.syncWrites != 0 || backend.commits != 0 {
				t.Fatal("invalid aggregate reached storage")
			}
		})
	}
}

func TestIOViewsShareOneDocument(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	w := types.AggregationWindow{
		ProfileType: profiling.ProfileTypeIOBytes,
		SampleTypes: []types.SampleType{
			{Type: "operations", Unit: "count"},
			{Type: "duration", Unit: "nanoseconds"},
			{Type: "bytes", Unit: "bytes"},
		},
		Aggregated: types.AggregatedProfile{
			TimeNanos: 1,
			Cgroups:   map[uint32]types.ProfileCgroup{1: {Subsystem: "cpu", CSSAddr: 9999999999991111, CgroupID: 123}},
			LabelSets: [][]types.ProfileLabel{{types.ProfilePIDLabel(42)}},
			Samples:   []types.AggregatedSample{{LabelSet: 1, Value: []int64{2, 4000, 512}}},
		},
	}
	raw, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	data := json.RawMessage(raw)
	if err := writer.HandleStream(t.Context(), &toolstream.Request[json.RawMessage]{
		ToolName: "iotracing",
		TaskID:   "io",
		Version:  "4",
		Data:     &data,
		End:      true,
		Commit:   true,
	}); err != nil {
		t.Fatal(err)
	}
	var doc profilingstore.Document
	if err := json.Unmarshal(backend.lastRecord.Data, &doc); err != nil {
		t.Fatal(err)
	}
	stored := string(backend.lastRecord.Data)
	if strings.Contains(stored, "9999999999991111") || strings.Contains(stored, "cgroup_id") ||
		!slices.Contains(doc.ProfileData.Profile.StringTable, "other") {
		t.Fatalf("unexpected container metadata in stored profile: %s", stored)
	}
	want := []string{profiling.ProfileTypeIOBytes, profiling.ProfileTypeIOLatency}
	if backend.syncWrites != 1 || backend.commits != 1 || !slices.Equal(doc.ProfileData.ProfileTypes, want) ||
		!slices.Equal(doc.ProfileData.Profile.Sample[0].Value, w.Aggregated.Samples[0].Value) {
		t.Fatalf("writes=%d commits=%d data=%v", backend.syncWrites, backend.commits, doc.ProfileData)
	}
}
