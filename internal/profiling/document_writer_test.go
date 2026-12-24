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
	profilingapi "github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"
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
	for _, group := range []types.ProfileCgroup{other, ref, other} {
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
		want := map[string][]int64{"other": {3, 600}}
		if container != nil {
			want = map[string][]int64{"container": {1, 200}, "other": {2, 400}}
		}
		for i := range received.Samples {
			row := &received.Samples[i]
			labels := window.Labels(&received, row)
			fields := make(map[string]string)
			for _, label := range labels {
				if _, exists := fields[label.Name]; exists {
					t.Fatalf("duplicate container label: %v", labels)
				}
				fields[label.Name] = label.StringValue
			}
			group := fields[types.ProfileLabelAttribution]
			if expected, ok := want[group]; !ok || !slices.Equal(row.Value, expected) {
				t.Fatalf("unexpected %q sample: %v", group, row.Value)
			}
			delete(want, group)
			id, hasID := fields[types.ProfileLabelSampleContainerID]
			name, hasName := fields[host]
			if group == "container" {
				if id != container.ID || name != container.Hostname || hasName != (container.Hostname != "") {
					t.Fatalf("unexpected container labels: %v", labels)
				}
			} else if hasID || hasName {
				t.Fatalf("unresolved sample retained container labels: %v", labels)
			}
		}
		if len(want) != 0 {
			t.Fatalf("missing sample groups: %v", want)
		}
	}
}

func TestDocumentWriterRequiresRequest(t *testing.T) {
	writer, _ := newPersistentDocumentWriter(t)
	if err := writer.HandleStream(t.Context(), nil); err == nil {
		t.Fatal("nil request accepted")
	}

	request := windowRequest(t, nil)
	request.ID = ""
	if err := writer.HandleStream(t.Context(), request); err == nil {
		t.Fatal("empty task ID accepted")
	}
}

func TestDocumentWriterPersistsWindowSynchronously(t *testing.T) {
	const toolName = "custom-profiler"
	writer, backend := newPersistentDocumentWriter(t)
	session := windowRequest(t, validProfilingWindow())
	session.ToolName = toolName
	if err := writer.HandleStream(t.Context(), session); err != nil {
		t.Fatalf("DocumentWriter.HandleStream() error = %v", err)
	}

	if backend.syncWrites != 1 || backend.asyncWrites != 0 {
		t.Fatalf(
			"profile writes = (sync=%d, async=%d), want (1, 0)",
			backend.syncWrites,
			backend.asyncWrites,
		)
	}

	if got := backend.lastRecord.Fields[types.DocumentFieldTracerTaskID]; got != "d0000000000000000010" {
		t.Fatalf("document tracer ID = %q, want %q", got, "d0000000000000000010")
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

func TestDocumentWriterIndexesEverySampleType(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	w := validProfilingWindow()
	w.ProfileName = "heap"
	w.SampleTypes = []types.SampleType{
		{
			Type: "object_alloc",
			Unit: "bytes",
		},
		{
			Type: "objects",
			Unit: "count",
		},
	}
	w.Aggregated.Samples[0].Value = []int64{4096, 2}
	if err := writer.HandleStream(t.Context(), windowRequest(t, w)); err != nil {
		t.Fatal(err)
	}

	var doc profilingstore.Document
	if err := json.Unmarshal(backend.lastRecord.Data, &doc); err != nil {
		t.Fatal(err)
	}

	want := []string{"heap:objects:count::", "heap:object_alloc:bytes::"}
	if !slices.Equal(doc.ProfileData.ProfileTypes, want) ||
		!slices.Equal(doc.ProfileData.Profile.Sample[0].Value, w.Aggregated.Samples[0].Value) {
		t.Fatalf("unexpected stored metrics: %v", doc.ProfileData)
	}
}

func TestDocumentWriterPersistsEveryWindowSynchronously(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	for i := range 2 {
		window := validProfilingWindow()
		window.TracerID = observation.NewID()
		window.Aggregated.TimeNanos += int64(time.Duration(i) * time.Minute)
		session := windowRequest(t, window)
		if err := writer.HandleStream(t.Context(), session); err != nil {
			t.Fatalf("DocumentWriter.HandleStream() error = %v", err)
		}
		var doc profilingstore.Document
		if err := json.Unmarshal(backend.lastRecord.Data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.TracerTaskID != session.ID || doc.TracerID != window.TracerID || backend.lastRecord.ID != window.TracerID {
			t.Fatalf("window %d identity = %q, %q, key %q", i, doc.TracerTaskID, doc.TracerID, backend.lastRecord.ID)
		}
		if doc.StartedTimestamp == nil || doc.ObservedTimestamp == nil ||
			doc.StartedTimestamp.UnixNano() != window.TracerStartedUnixNano ||
			doc.ObservedTimestamp.UnixNano() != window.Aggregated.TimeNanos {
			t.Fatalf("window %d has start %v and observation %v", i, doc.StartedTimestamp, doc.ObservedTimestamp)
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

func TestDocumentWriterRejectsInvalidTaskIDBeforePublication(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	for _, window := range []*types.AggregationWindow{validProfilingWindow(), nil} {
		request := windowRequest(t, window)
		request.ID = "all"
		request.End, request.Commit = true, true
		err := writer.HandleStream(t.Context(), request)
		if err == nil || !strings.Contains(err.Error(), "tracer_task_id") {
			t.Fatalf("HandleStream() with reserved task ID: %v", err)
		}
	}
	if backend.syncWrites != 0 || backend.commits != 0 {
		t.Fatalf("rejected ID wrote %d windows and %d publications", backend.syncWrites, backend.commits)
	}
}

func TestDocumentWriterRejectsIncompleteWindow(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*types.AggregationWindow)
		want   string
	}{
		{
			name:   "missing window ID",
			modify: func(window *types.AggregationWindow) { window.TracerID = "" },
			want:   "tracer_id: must be a non-zero 20-character XID",
		},
		{
			name: "missing profile name",
			modify: func(window *types.AggregationWindow) {
				window.ProfileName = ""
			},
			want: "invalid profile name",
		},
		{
			name:   "missing execution start timestamp",
			modify: func(window *types.AggregationWindow) { window.TracerStartedUnixNano = 0 },
			want:   "execution start timestamp is required",
		},
		{
			name: "missing window observation timestamp",
			modify: func(window *types.AggregationWindow) {
				window.Aggregated.TimeNanos = 0
			},
			want: "positive timestamp",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer, backend := newPersistentDocumentWriter(t)
			window := validProfilingWindow()
			test.modify(window)

			session := windowRequest(t, window)
			err := writer.HandleStream(t.Context(), session)
			if err == nil {
				t.Fatal("DocumentWriter.HandleStream() error = nil")
			}

			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("DocumentWriter.HandleStream() error = %q, want containing %q", err, test.want)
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

func validProfilingWindow() *types.AggregationWindow {
	return &types.AggregationWindow{
		TracerID:              "d0000000000000000020",
		TracerStartedUnixNano: time.Date(2026, 8, 28, 2, 0, 0, 0, time.UTC).UnixNano(),
		ProfileName:           "process_cpu",
		SampleTypes:           []types.SampleType{{Type: "cpu", Unit: "nanoseconds"}},
		Aggregated: types.AggregatedProfile{
			TimeNanos: time.Date(2026, 8, 28, 2, 30, 0, 0, time.UTC).UnixNano(),
			Frames:    []types.ProfileFrame{{Name: "main"}, {Name: "work"}},
			Stacks:    [][]uint32{{0, 1}},
			Samples: []types.AggregatedSample{{
				UserStack: 1,
				Value:     []int64{70000000},
			}},
		},
		DroppedSamples: map[string]uint64{types.DropReasonAggregationQueue: 7},
	}
}

func windowRequest(t *testing.T, w *types.AggregationWindow) *toolstream.Request[json.RawMessage] {
	t.Helper()
	request := &toolstream.Request[json.RawMessage]{
		ToolName: "profiler",
		ID:       "d0000000000000000010",
		Version:  profilingapi.AggregationWindowVersion,
	}
	if w != nil {
		raw, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		payload := json.RawMessage(raw)
		request.Data = &payload
	}
	return request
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

	store, err := profilingstore.NewFromConfig(t.Context(), &profilingstore.Config{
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
	for _, failure := range []string{"", "prior", "current", "write", "duplicate", "commit", "missing-commit"} {
		t.Run(failure, func(t *testing.T) {
			writer, backend := newPersistentDocumentWriter(t)
			request := windowRequest(t, validProfilingWindow())
			request.End, request.Commit = true, true
			sentinel := errors.New("storage failure")
			switch failure {
			case "prior":
				request.PriorFailed = true
			case "current":
				request.Err = sentinel
			case "duplicate":
				backend.saveErr = driver.ErrAlreadyExists
			case "write":
				backend.saveErr = sentinel
			case "commit":
				backend.commitErr = sentinel
			case "missing-commit":
				request.Commit = false
			}

			err := writer.HandleStream(t.Context(), request)
			wantErr := failure == "write" || failure == "commit" || failure == "missing-commit"
			if (err != nil) != wantErr {
				t.Fatalf("HandleStream: %v", err)
			}

			if backend.syncWrites != 1 {
				t.Fatalf("window writes=%d", backend.syncWrites)
			}

			wantCommits := 0
			if failure == "" || failure == "duplicate" || failure == "commit" {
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
	request := windowRequest(t, validProfilingWindow())
	request.ToolName = ""
	request.End, request.Commit = true, true
	err := writer.HandleStream(t.Context(), request)
	if err == nil || !strings.Contains(err.Error(), "tool name is required") {
		t.Fatalf("HandleStream() error = %v", err)
	}

	if backend.syncWrites != 0 || backend.commits != 0 {
		t.Fatalf("writes=%d commits=%d", backend.syncWrites, backend.commits)
	}
}

func TestDocumentWriterRejectsInvalidAggregatesBeforeStorage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		want    string
		modify  func(*types.AggregationWindow)
	}{
		{
			name:    "old protocol",
			version: "1",
			want:    "unsupported profiling business version",
			modify:  func(*types.AggregationWindow) {},
		},
		{
			name:    "old aggregate protocol",
			version: "5",
			want:    "unsupported profiling business version",
			modify:  func(*types.AggregationWindow) {},
		},
		{
			name:    "missing sample types",
			version: profilingapi.AggregationWindowVersion,
			want:    "requires sample types",
			modify:  func(w *types.AggregationWindow) { w.SampleTypes = nil },
		},
		{
			name:    "missing sample unit",
			version: profilingapi.AggregationWindowVersion,
			want:    "invalid sample type",
			modify: func(w *types.AggregationWindow) {
				w.SampleTypes[0].Unit = ""
			},
		},
		{
			name:    "cgroup references missing label set",
			version: profilingapi.AggregationWindowVersion,
			want:    "invalid profiling cgroup for label set",
			modify: func(w *types.AggregationWindow) {
				w.Aggregated.Cgroups = map[uint32]types.ProfileCgroup{1: {Subsystem: "cpu"}}
			},
		},
		{
			name:    "missing frame",
			version: profilingapi.AggregationWindowVersion,
			want:    "references missing frame",
			modify:  func(w *types.AggregationWindow) { w.Aggregated.Stacks = [][]uint32{{3}} },
		},
		{
			name:    "missing stack",
			version: profilingapi.AggregationWindowVersion,
			want:    "references a missing dictionary entry",
			modify:  func(w *types.AggregationWindow) { w.Aggregated.Samples[0].UserStack = 2 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, backend := newPersistentDocumentWriter(t)
			w := validProfilingWindow()
			tc.modify(w)
			request := windowRequest(t, w)
			request.Version = tc.version
			request.End, request.Commit = true, true
			err := writer.HandleStream(t.Context(), request)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("HandleStream() error = %v, want %q", err, tc.want)
			}

			if backend.syncWrites != 0 || backend.commits != 0 {
				t.Fatal("invalid aggregate reached storage")
			}
		})
	}
}

func TestDocumentWriterRejectsOversizedProfile(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	window := validProfilingWindow()
	window.Aggregated.Frames[0].Name = strings.Repeat("x", types.MaxDocumentBytes)
	err := writer.HandleStream(t.Context(), windowRequest(t, window))
	if err == nil || !strings.Contains(err.Error(), "profiling document exceeds") {
		t.Fatalf("oversized profile: %v", err)
	}
	if backend.syncWrites != 0 || backend.asyncWrites != 0 {
		t.Fatal("oversized profile was published")
	}
}

func TestIOViewsShareOneDocument(t *testing.T) {
	writer, backend := newPersistentDocumentWriter(t)
	w := types.AggregationWindow{
		TracerID:              "d0000000000000000020",
		TracerStartedUnixNano: time.Second.Nanoseconds(),
		ProfileName:           profilingapi.ProfileNameIO,
		SampleTypes:           types.IOProfileSampleTypes(),
		Aggregated: types.AggregatedProfile{
			TimeNanos: 2 * time.Second.Nanoseconds(),
			Cgroups:   map[uint32]types.ProfileCgroup{1: {Subsystem: "cpu", CSSAddr: 9999999999991111, CgroupID: 123}},
			LabelSets: [][]types.ProfileLabel{{types.ProfilePIDLabel(42)}},
			Samples:   []types.AggregatedSample{{LabelSet: 1, Value: []int64{2, 4000, 512}}},
		},
	}
	request := windowRequest(t, &w)
	request.ToolName = "iotracing"
	request.End, request.Commit = true, true
	if err := writer.HandleStream(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	var doc profilingstore.Document
	if err := json.Unmarshal(backend.lastRecord.Data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.TracerTaskID != request.ID || doc.TracerID != w.TracerID ||
		doc.StartedTimestamp == nil || doc.StartedTimestamp.UnixNano() != w.TracerStartedUnixNano ||
		doc.ObservedTimestamp == nil || doc.ObservedTimestamp.UnixNano() != w.Aggregated.TimeNanos {
		t.Fatalf("unexpected IO window identity or timestamps: %+v", doc.Document)
	}

	stored := string(backend.lastRecord.Data)
	if strings.Contains(stored, "9999999999991111") || strings.Contains(stored, "cgroup_id") ||
		!slices.Contains(doc.ProfileData.Profile.StringTable, "other") {
		t.Fatalf("unexpected container metadata in stored profile: %s", stored)
	}
	want := []string{
		"filesystem_io:bytes:bytes::",
		"filesystem_io:operations:count::",
		"filesystem_io:duration:nanoseconds::",
	}
	if backend.syncWrites != 1 || backend.commits != 1 || !slices.Equal(doc.ProfileData.ProfileTypes, want) ||
		!slices.Equal(doc.ProfileData.Profile.Sample[0].Value, w.Aggregated.Samples[0].Value) {
		t.Fatalf("writes=%d commits=%d data=%v", backend.syncWrites, backend.commits, doc.ProfileData)
	}
}
