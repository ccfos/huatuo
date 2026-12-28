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

package autotracing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	cadvisorV1 "github.com/google/cadvisor/info/v1"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/paths"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"

	"golang.org/x/sys/unix"
)

func TestNewDloadTracing(t *testing.T) {
	validConfig := &Config{}
	validConfig.Dload.Interval = 10
	validConfig.Dload.IntervalTracing = 30
	validConfig.Dload.ThresholdLoad = 5

	tests := []struct {
		name        string
		update      func(*Config)
		expectedErr string
	}{
		{
			name: "valid config",
		},
		{
			name: "non-positive sampling interval",
			update: func(config *Config) {
				config.Dload.Interval = 0
			},
			expectedErr: "dload sampling interval must be positive",
		},
		{
			name: "negative tracing interval",
			update: func(config *Config) {
				config.Dload.IntervalTracing = -1
			},
			expectedErr: "dload tracing interval must be non-negative",
		},
		{
			name: "negative load threshold",
			update: func(config *Config) {
				config.Dload.ThresholdLoad = -1
			},
			expectedErr: "dload threshold must be non-negative",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := *validConfig
			if test.update != nil {
				test.update(&config)
			}

			tracer, err := newDloadTracing(&config)
			if test.expectedErr != "" {
				if err == nil || err.Error() != test.expectedErr {
					t.Fatalf("newDloadTracing() error = %v, want %q", err, test.expectedErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("newDloadTracing() error = %v", err)
			}
			if tracer.containers == nil {
				t.Fatal("newDloadTracing() returned a nil container map")
			}
		})
	}
}

func TestDloadTracingStateIsPerInstance(t *testing.T) {
	config := &Config{}
	config.Dload.Interval = 10

	first, err := newDloadTracing(config)
	if err != nil {
		t.Fatalf("newDloadTracing() error = %v", err)
	}
	second, err := newDloadTracing(config)
	if err != nil {
		t.Fatalf("newDloadTracing() error = %v", err)
	}

	first.containers["container"] = &containerDloadInfo{}
	if len(second.containers) != 0 {
		t.Fatalf("second tracer has %d containers, want 0", len(second.containers))
	}
}

func TestDloadTracingReconcileContainers(t *testing.T) {
	lastTraceAt := time.Unix(100, 0)
	tracer := &dloadTracing{
		containers: map[string]*containerDloadInfo{
			"existing": {
				cgroupName:  "old-path",
				lastTraceAt: lastTraceAt,
				isSeen:      true,
			},
			"removed": {
				isSeen: true,
			},
		},
	}
	existing := &pod.Container{
		ID:         "existing",
		CgroupPath: "new-path",
	}
	added := &pod.Container{
		ID:         "added",
		CgroupPath: "added-path",
	}

	tracer.reconcileContainers(map[string]*pod.Container{
		existing.ID: existing,
		added.ID:    added,
	})

	if len(tracer.containers) != 2 {
		t.Fatalf("container count = %d, want 2", len(tracer.containers))
	}
	if _, ok := tracer.containers["removed"]; ok {
		t.Fatal("removed container remains in tracer state")
	}
	existingInfo := tracer.containers["existing"]
	if existingInfo.container != existing || existingInfo.cgroupName != "new-path" {
		t.Fatalf("existing container was not refreshed: %+v", existingInfo)
	}
	if existingInfo.lastTraceAt != lastTraceAt {
		t.Fatalf("lastTraceAt = %v, want %v", existingInfo.lastTraceAt, lastTraceAt)
	}
	if addedInfo := tracer.containers["added"]; addedInfo == nil || addedInfo.container != added {
		t.Fatalf("added container state = %+v", addedInfo)
	}
}

func TestDloadTracingShouldTrace(t *testing.T) {
	sampledAt := time.Unix(100, 0)

	tests := []struct {
		name        string
		threshold   dloadThreshold
		load        float64
		lastTraceAt time.Time
		expected    bool
	}{
		{
			name: "threshold exceeded after interval",
			threshold: dloadThreshold{
				load:             5,
				minTraceInterval: 10 * time.Second,
			},
			load:        6,
			lastTraceAt: sampledAt.Add(-10 * time.Second),
			expected:    true,
		},
		{
			name: "threshold boundary is not exceeded",
			threshold: dloadThreshold{
				load: 5,
			},
			load:        5,
			lastTraceAt: sampledAt.Add(-time.Hour),
		},
		{
			name: "minimum interval has not elapsed",
			threshold: dloadThreshold{
				load:             5,
				minTraceInterval: 10 * time.Second,
			},
			load:        6,
			lastTraceAt: sampledAt.Add(-9 * time.Second),
		},
		{
			name: "debug bypasses threshold",
			threshold: dloadThreshold{
				load:    5,
				isDebug: true,
			},
			load:     0,
			expected: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tracer := &dloadTracing{threshold: test.threshold}
			container := &containerDloadInfo{
				dLoad:       [2]float64{test.load},
				lastTraceAt: test.lastTraceAt,
			}

			if actual := tracer.shouldTrace(container, sampledAt); actual != test.expected {
				t.Fatalf("shouldTrace() = %t, want %t", actual, test.expected)
			}
		})
	}
}

func TestDloadSelectTraceTargetSamplesEveryContainer(t *testing.T) {
	first := &containerDloadInfo{
		cgroupName: "first",
		container:  &pod.Container{ID: "first"},
	}
	second := &containerDloadInfo{
		cgroupName: "second",
		container:  &pod.Container{ID: "second"},
	}
	tracer := &dloadTracing{
		containers: map[string]*containerDloadInfo{
			"first":  first,
			"second": second,
		},
	}
	reads := make(map[string]int)
	statsByCgroup := map[string]cadvisorV1.LoadStats{
		"first":  {NrUninterruptible: 1},
		"second": {NrUninterruptible: 2},
	}

	selected, stats, err := tracer.selectTraceTargetFromSamples(
		time.Unix(100, 0),
		func(cgroupName, _ string) (cadvisorV1.LoadStats, error) {
			reads[cgroupName]++
			return statsByCgroup[cgroupName], nil
		},
	)
	if err != nil {
		t.Fatalf("selectTraceTargetFromSamples() error = %v", err)
	}
	if reads["first"] != 1 || reads["second"] != 1 {
		t.Fatalf("sample counts = %v, want one read per container", reads)
	}
	if first.dLoadAvg[0] == 0 || second.dLoadAvg[0] == 0 {
		t.Fatalf("dLoad averages = %d, %d, want both updated",
			first.dLoadAvg[0], second.dLoadAvg[0])
	}
	if selected != second || stats.NrUninterruptible != 2 {
		t.Fatalf("selected = %p with stats %+v, want second container", selected, stats)
	}
}

func TestDloadSelectTraceTargetBreaksTiesByID(t *testing.T) {
	tracer := &dloadTracing{
		containers: map[string]*containerDloadInfo{
			"second": {
				cgroupName: "second",
				container:  &pod.Container{ID: "second"},
			},
			"first": {
				cgroupName: "first",
				container:  &pod.Container{ID: "first"},
			},
		},
	}

	selected, _, err := tracer.selectTraceTargetFromSamples(
		time.Unix(100, 0),
		func(_, _ string) (cadvisorV1.LoadStats, error) {
			return cadvisorV1.LoadStats{NrUninterruptible: 1}, nil
		},
	)
	if err != nil {
		t.Fatalf("selectTraceTargetFromSamples() error = %v", err)
	}
	if selected != tracer.containers["first"] {
		t.Fatalf("selected = %p, want first container", selected)
	}
}

func TestUpdateLoad(t *testing.T) {
	info := &containerDloadInfo{}

	updateLoad(info, 1, 0)

	expectedRunnableAvg := [2]uint64{164, 34}
	if info.runnableAvg != expectedRunnableAvg {
		t.Fatalf("runnableAvg = %v, want %v", info.runnableAvg, expectedRunnableAvg)
	}
	expectedLoadAvg := [2]float64{0.08, 0.02}
	if info.loadAvg != expectedLoadAvg {
		t.Fatalf("loadAvg = %v, want %v", info.loadAvg, expectedLoadAvg)
	}
}

func TestDloadProfilePreservesRawStackIdentity(t *testing.T) {
	raw := "  [<ff0011>] io_schedule+0x12/0x40 [disk_mod]\t\n[<ff0022>] worker+0x44/0xae\n"
	target := []dloadTaskStack{{raw: raw}, {raw: raw}}
	// Every difference must survive instead of being normalized to a function name.
	for _, changed := range []string{
		strings.ReplaceAll(raw, "ff0011", "ff0012"),
		strings.ReplaceAll(raw, "0x12/", "0x13/"),
		strings.ReplaceAll(raw, "/0x40", "/0x41"),
		strings.ReplaceAll(raw, "disk_mod", "other_mod"),
		strings.TrimPrefix(raw, " "),
		"unrecognized frame\n" + raw,
	} {
		target = append(target, dloadTaskStack{raw: changed})
	}
	started := time.Unix(100, 0)
	w, err := buildDloadProfile(t.Context(), "target-id", "redis-cache", started, target,
		[]dloadTaskStack{
			{
				tid: 1,
				raw: raw,
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	if w.ContainerID != "target-id" || w.ProfileType != profiling.ProfileTypeDloadSample ||
		w.Aggregated.TimeNanos != started.UnixNano() || w.Aggregated.DurationNanos != 0 {
		t.Fatalf("window metadata = %+v", w)
	}
	if len(w.Aggregated.Samples) != 8 {
		t.Fatalf("sample identities = %d, want 7 target paths and 1 host path", len(w.Aggregated.Samples))
	}
	first := &w.Aggregated.Samples[0]
	var frames []string
	for _, id := range w.Aggregated.Stacks[first.KernelStack-1] {
		frames = append(frames, w.Aggregated.Frames[id].Name)
	}
	want := []string{"[<ff0022>] worker+0x44/0xae", "  [<ff0011>] io_schedule+0x12/0x40 [disk_mod]\t"}
	if !reflect.DeepEqual(frames, want) || first.Value != 2 || first.LabelSet == 0 {
		t.Fatalf("frames = %q, sample = %+v", frames, first)
	}
	totals := map[string]int64{}
	for i := range w.Aggregated.Samples {
		sample := &w.Aggregated.Samples[i]
		prefix := w.Aggregated.Stacks[sample.UserStack-1]
		root := w.Aggregated.Frames[prefix[0]].Name
		totals[root] += sample.Value
		scope := "container"
		if root == "host" {
			scope = "host"
		}
		if labels := profilewindow.Labels(&w.Aggregated, sample); !reflect.DeepEqual(labels,
			[]types.ProfileLabel{types.ProfileStringLabel(types.ProfileLabelStackScope, scope)}) {
			t.Fatalf("scope %q labels = %+v", scope, labels)
		}
	}
	if totals["redis-cache"] != 8 || totals["host"] != 1 {
		t.Fatalf("scope weights = %v", totals)
	}
	profile, err := profilewindow.BuildProfile(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	labelWeights := make(map[string]int64)
	for _, sample := range profile.Sample {
		if len(sample.Label) != 1 || profile.StringTable[sample.Label[0].Key] != "stack_scope" {
			t.Fatalf("pprof lost collection scope: %+v", sample.Label)
		}
		labelWeights[profile.StringTable[sample.Label[0].Str]] += sample.Value[0]
	}
	if !reflect.DeepEqual(labelWeights, map[string]int64{"container": 8, "host": 1}) {
		t.Fatalf("pprof scope weights = %v", labelWeights)
	}
	for _, name := range want {
		found := false
		for _, str := range profile.StringTable {
			found = found || str == name+"_[k]"
		}
		if !found {
			t.Fatalf("pprof lost original frame %q", name)
		}
	}
}

func TestDloadProfileTaskLabels(t *testing.T) {
	tasks := []dloadTaskStack{
		{tid: 41, tgid: 40, comm: "worker", raw: "wait"},
		{tid: 42, tgid: 40, comm: "worker", raw: "wait"},
		{tid: 43, tgid: 40, comm: "reader", raw: "wait"},
		{tid: 50, tgid: 50, comm: "worker", raw: "wait"},
		{tid: 61, tgid: 60, raw: "wait"},
		{tid: 70, comm: "worker", raw: "wait"},
		{tid: 80, raw: "wait"},
	}
	w, err := buildDloadProfile(t.Context(), "target", "pod", time.Unix(100, 0), tasks, tasks[:1])
	if err != nil {
		t.Fatal(err)
	}
	profile, err := profilewindow.BuildProfile(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}

	weights := make(map[string]int64)
	for _, sample := range profile.Sample {
		var labels []string
		for _, label := range sample.Label {
			if label.Str == 0 {
				t.Fatalf("sample label %q is not a string", profile.StringTable[label.Key])
			}
			labels = append(labels, profile.StringTable[label.Key]+"="+profile.StringTable[label.Str])
		}
		key := strings.Join(labels, ",")
		if _, exists := weights[key]; exists {
			t.Fatalf("identical stack and labels were not aggregated: %s", key)
		}
		weights[key] = sample.Value[0]
	}
	want := map[string]int64{
		"comm=worker,pid=40,stack_scope=container": 2,
		"comm=reader,pid=40,stack_scope=container": 1,
		"comm=worker,pid=50,stack_scope=container": 1,
		"pid=60,stack_scope=container":             1,
		"comm=worker,stack_scope=container":        1,
		"stack_scope=container":                    1,
		"comm=worker,pid=40,stack_scope=host":      1,
	}
	if !reflect.DeepEqual(weights, want) {
		t.Fatalf("pprof sample weights = %v, want %v", weights, want)
	}
}

func TestDloadProfileEmptyAndLimits(t *testing.T) {
	started := time.Unix(100, 0)
	for _, raw := range []string{"", "\n\n"} {
		w, err := buildDloadProfile(t.Context(), "", "", started,
			[]dloadTaskStack{{raw: raw}}, nil)
		if err != nil || len(w.Aggregated.Samples) != 0 {
			t.Fatalf("empty stack produced a sample: %+v, %v", w, err)
		}
	}
	for _, raw := range []string{
		strings.Repeat("x", pipeline.MaxBatchTextBytes+1),
		strings.Repeat("x\n", pipeline.MaxSampleFrames+1),
	} {
		if _, err := dloadKernelFrames(raw); err == nil {
			t.Fatal("oversized input accepted without an error")
		}
	}
	frames, err := dloadKernelFrames(" \n\t\n")
	if err != nil || len(frames) != 2 || frames[0].Name != "\t" || frames[1].Name != " " {
		t.Fatalf("whitespace was trimmed: %q, %v", frames, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := buildDloadProfile(ctx, "", "", started, []dloadTaskStack{{raw: "stack"}}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled build = %v", err)
	}
	if _, err := buildDloadProfile(t.Context(), "", "", time.Unix(0, 0), nil, nil); err == nil {
		t.Fatal("invalid snapshot timestamp accepted")
	}
	for _, test := range []struct {
		name string
		want string
	}{
		{
			name: "redis-cache",
			want: "redis-cache",
		},
		{
			name: "host",
			want: "host (container)",
		},
		{
			name: "",
			want: "target-id",
		},
	} {
		tasks := []dloadTaskStack{{raw: "same stack\n"}}
		w, err := buildDloadProfile(t.Context(), "target-id", test.name, started, tasks, tasks)
		if err != nil {
			t.Fatal(err)
		}
		if len(w.Aggregated.Samples) != 2 {
			t.Fatalf("container %q merged with host: %+v", test.name, w.Aggregated.Samples)
		}
		for i, want := range []string{test.want, "host"} {
			prefix := w.Aggregated.Stacks[w.Aggregated.Samples[i].UserStack-1]
			if got := w.Aggregated.Frames[prefix[0]].Name; got != want {
				t.Fatalf("container %q root = %q, want %q", test.name, got, want)
			}
		}
	}
}

func TestDloadProfileContainerNames(t *testing.T) {
	for _, test := range []struct {
		name      string
		container *pod.Container
		want      string
	}{
		{
			name: "pod-name",
			container: &pod.Container{
				ID:       "id",
				Name:     "redis",
				Hostname: "redis-cache-0",
			},
			want: "redis-cache-0",
		},
		{
			name: "container-name",
			container: &pod.Container{
				ID:   "id",
				Name: "redis",
			},
			want: "redis",
		},
		{
			name:      "container-id",
			container: &pod.Container{ID: "id"},
			want:      "id",
		},
		{
			name: "host-name",
			container: &pod.Container{
				ID:       "id",
				Name:     "redis",
				Hostname: "host",
			},
			want: "host (container)",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			received := make(chan *types.AggregationWindow, 1)
			socket := startDloadToolstream(t, func(_ context.Context, request *toolstream.Request[types.AggregationWindow]) error {
				if request.Data != nil {
					received <- request.Data
				}
				return nil
			})
			stacks := []dloadTaskStack{{raw: "same stack\n"}}
			test.container.Labels = map[string]any{observation.FieldContainerNamespace: "test"}
			metadata := test.container.ObservationMetadata()
			published, err := publishDloadSnapshot(t.Context(), socket, "task", &metadata, time.Now(), stacks, stacks)
			if err != nil || !published {
				t.Fatalf("publish container profile: published=%v, err=%v", published, err)
			}
			if len(received) != 1 {
				t.Fatalf("received %d profiles, want 1", len(received))
			}
			w := <-received
			if len(w.Aggregated.Samples) != 2 {
				t.Fatalf("target and host stacks merged: %+v", w.Aggregated.Samples)
			}
			for i, want := range []string{test.want, "host"} {
				prefix := w.Aggregated.Stacks[w.Aggregated.Samples[i].UserStack-1]
				if got := w.Aggregated.Frames[prefix[0]].Name; got != want {
					t.Fatalf("profile root = %q, want %q", got, want)
				}
			}
		})
	}
}

func startDloadToolstream(t *testing.T, handler func(context.Context, *toolstream.Request[types.AggregationWindow]) error) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "d.sock")
	server, err := toolstream.NewServer(socket)
	if err != nil {
		t.Fatal(err)
	}
	toolstream.Register(server, profiling.StoreServiceName, handler)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	return socket
}

func subscribeAutotracingEvents(t *testing.T) <-chan *tracingstore.Document {
	t.Helper()
	store, err := tracingstore.NewFromConfig(t.Context(), tracingstore.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(t.Context()); err != nil {
			t.Errorf("close tracing store: %v", err)
		}
	})
	if _, err := tracing.EnableDocumentWriter(store, document.New(&observation.Metadata{
		Hostname: "node",
		Region:   "test",
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracing.DisableDocumentWriter)
	events, unsubscribe := store.Subscribe()
	t.Cleanup(unsubscribe)
	return events
}

func readAutotracingEvent(t *testing.T, events <-chan *tracingstore.Document) *tracingstore.Document {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Second):
		t.Fatal("autotracing event was not published")
		return nil
	}
}

func TestDloadTextAndEventPublication(t *testing.T) {
	config := &Config{}
	config.Dload.Interval = 1
	for _, state := range []dloadProfileStatus{dloadProfileReady, dloadProfileEmpty, dloadProfileFailed, dloadProfileDisabled} {
		t.Run(string(state), func(t *testing.T) {
			d, err := newDloadTracing(config)
			if err != nil {
				t.Fatal(err)
			}
			events := subscribeAutotracingEvents(t)
			target := []dloadTaskStack{{
				tid: 7, tgid: 5, eventName: "kube-controller-manager", comm: "kube-controller",
				raw: "[<0>] leaf+0x1/0x2\n[<0>] root+0x3/0x4\n",
			}}
			var socket, wantProfileError string
			var received chan *toolstream.Request[types.AggregationWindow]
			switch state {
			case dloadProfileEmpty:
				target[0].raw = "\n"
				// An empty profile must succeed without connecting to a receiver.
				socket = filepath.Join(t.TempDir(), "missing.sock")
			case dloadProfileDisabled:
				target[0].raw = strings.Repeat("x", pipeline.MaxBatchTextBytes+1)
			default:
				received = make(chan *toolstream.Request[types.AggregationWindow], 2)
				if state == dloadProfileFailed {
					wantProfileError = "dload profile commit: check bamai Toolstream and Elasticsearch profiling storage"
				}
				socket = startDloadToolstream(t, func(_ context.Context, request *toolstream.Request[types.AggregationWindow]) error {
					received <- request
					if request.Commit && state == dloadProfileFailed {
						return errors.New("secret endpoint password")
					}
					return nil
				})
			}

			container := &pod.Container{
				ID:       "container",
				Name:     "redis",
				Hostname: "redis-cache-0",
				Labels:   map[string]any{observation.FieldContainerNamespace: "test"},
			}
			started := timeutil.Now()
			if err := d.publishAndSaveDloadEvent(t.Context(), container, &DloadLoadStats{NrUninterruptible: 1}, started, started.Add(-time.Second), target, nil, socket); err != nil {
				t.Fatal(err)
			}
			saved := readAutotracingEvent(t, events)
			if saved.TracerID == "" {
				t.Fatal("saved event has no task ID")
			}
			data := saved.TracerData.(*DloadTracingData)
			wantText := "\nstacktrace of D task in cgroup:\nComm: kube-controller-manager\tPid: 7\n" + target[0].raw + "\n"
			if data.Stack != wantText || data.NrUninterruptible != 1 || data.ProfileStatus != state || data.ProfileType != profiling.ProfileTypeDloadSample {
				t.Fatalf("saved data = %+v", data)
			}
			if received != nil {
				if len(received) != 2 {
					t.Fatalf("received %d Toolstream requests, want data and commit", len(received))
				}
				sample := <-received
				commit := <-received
				if sample.ToolName != types.TracerNameDLoad || sample.TaskID != saved.TracerID ||
					!commit.Commit || commit.TaskID != saved.TracerID {
					t.Fatalf("unexpected Toolstream requests: sample=%+v, commit=%+v", sample, commit)
				}
				w := sample.Data
				if w == nil || w.ContainerID != "container" || len(w.Aggregated.Samples) != 1 {
					t.Fatalf("unexpected publication: %+v", w)
				}
				labels := w.Aggregated.LabelSets[w.Aggregated.Samples[0].LabelSet-1]
				if !slices.Contains(labels, types.ProfileStringLabel(types.ProfileLabelComm, "kube-controller")) {
					t.Fatalf("profile labels omit kernel comm: %+v", labels)
				}
				prefix := w.Aggregated.Stacks[w.Aggregated.Samples[0].UserStack-1]
				if name := w.Aggregated.Frames[prefix[0]].Name; name != "redis-cache-0" {
					t.Fatalf("container root = %q, want redis-cache-0", name)
				}
			}
			if saved.StartedTimestamp == nil || !saved.StartedTimestamp.Equal(started.Time) || saved.UploadedTimestamp.Before(started.Time) {
				t.Fatalf("unexpected event timestamps: started=%v uploaded=%v", saved.StartedTimestamp, saved.UploadedTimestamp)
			}

			if data.ProfileError != wantProfileError {
				t.Errorf("status %q has error %q, want %q", state, data.ProfileError, wantProfileError)
			}
			encoded, err := json.Marshal(data)
			if err != nil || strings.Contains(string(encoded), "secret") {
				t.Fatalf("unsafe event error: %s, %v", encoded, err)
			}
			if !strings.Contains(string(encoded), `"nr_running":0`) {
				t.Fatalf("missing measured zero in load statistics: %s", encoded)
			}
			var decoded DloadTracingData
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.DloadLoadStats == nil || decoded.NrUninterruptible != 1 {
				t.Fatalf("decoded load statistics = %+v, want one uninterruptible task", decoded.DloadLoadStats)
			}
		})
	}
	if got := formatDloadTaskStacks(observation.ScopeTypeHost, []dloadTaskStack{{tid: 8, eventName: "host", raw: "raw\n"}}); got != "\nstacktrace of D task in host:\nComm: host\tPid: 8\nraw\n\n" {
		t.Fatalf("host text changed: %q", got)
	}
}

func TestDloadSavesCapturedMetadataAfterPublishing(t *testing.T) {
	events := subscribeAutotracingEvents(t)
	config := &Config{}
	config.Dload.Interval = 1
	d, err := newDloadTracing(config)
	if err != nil {
		t.Fatal(err)
	}
	container := &pod.Container{
		ID:       "exited-container",
		Name:     "worker",
		Hostname: "worker-pod",
		Labels:   map[string]any{observation.FieldContainerNamespace: "test"},
	}
	socket := filepath.Join(t.TempDir(), "unavailable.sock")
	if err := d.publishAndSaveDloadEvent(t.Context(), container, nil, timeutil.Now(), time.Time{},
		[]dloadTaskStack{{raw: "kernel_frame\n"}}, nil, socket); err != nil {
		t.Fatal(err)
	}
	event := readAutotracingEvent(t, events)
	data := event.TracerData.(*DloadTracingData)
	if event.ContainerID != container.ID || event.ContainerHostname != container.Hostname ||
		event.ContainerNamespace != "test" || data.ProfileStatus != dloadProfileFailed ||
		!strings.Contains(data.Stack, "kernel_frame") {
		t.Fatalf("saved event lost the captured data: %+v, %+v", event, data)
	}
	want := "dload profile connect: check bamai Toolstream and Elasticsearch profiling storage"
	if data.ProfileError != want {
		t.Fatalf("connect error = %q, want %q", data.ProfileError, want)
	}

	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"nr_sleeping", "nr_running", "nr_stopped", "nr_uninterruptible", "nr_iowait", "load_avg", "dload_avg"} {
		if _, ok := fields[field]; ok {
			t.Errorf("unmeasured statistic %s was serialized: %s", field, encoded)
		}
	}
}

func TestDloadProfileFinishesPublicationOnStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	socket := startDloadToolstream(t, func(_ context.Context, request *toolstream.Request[types.AggregationWindow]) error {
		if request.Data != nil {
			cancel()
		}
		if request.Commit && !errors.Is(ctx.Err(), context.Canceled) {
			return errors.New("sampler still running during commit")
		}
		return nil
	})
	target := []dloadTaskStack{{raw: "kernel_frame\n"}}
	published, err := publishDloadSnapshot(ctx, socket, "task", &observation.Metadata{ContainerID: "container"}, time.Now(), target, nil)
	if err != nil || !published || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("stop interrupted snapshot publication: published=%v, err=%v, context=%v", published, err, ctx.Err())
	}

	published, err = publishDloadSnapshot(ctx, socket, "canceled", &observation.Metadata{}, time.Now(), target, nil)
	if published || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled publication: published=%v, err=%v", published, err)
	}
}

func TestDloadCaptureFailuresAndEmptyTarget(t *testing.T) {
	const (
		fixtureRootEnv = "HUATUO_TEST_DLOAD_CAPTURE_ROOT"
		fixtureCgroup  = "/cgroup"
		fixtureTempDir = "tmp"
		emptyCgroup    = "/empty"
		chrootSkip     = "Dload proc fixture requires chroot"
	)
	if root := os.Getenv(fixtureRootEnv); root != "" {
		// Cache the running kernel's cgroup mode before replacing its filesystem view.
		if cgroups.CgroupMode() == cgroups.Unavailable {
			t.Fatal("cgroup mode unavailable")
		}
		if err := unix.Chroot(root); err != nil {
			if errors.Is(err, unix.EPERM) {
				t.Skipf("%s: %v", chrootSkip, err)
			}
			t.Fatal(err)
		}
		if err := os.Chdir("/"); err != nil {
			t.Fatal(err)
		}
		paths.RootfsDefaultPath = fixtureCgroup
		checkDloadCaptureFailuresAndEmptyTarget(t, emptyCgroup)
		return
	}

	// The child gets real cgroup files and an absent /proc without changing the daemon's procfs path.
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, fixtureTempDir), 0o700); err != nil {
		t.Fatalf("create temporary directory for the Dload subprocess: %v", err)
	}
	for _, taskFile := range []string{
		filepath.Join(root, fixtureCgroup, subsystem.SubsystemCPU, emptyCgroup, "tasks"),
		filepath.Join(root, fixtureCgroup, emptyCgroup, "cgroup.threads"),
	} {
		if err := os.MkdirAll(filepath.Dir(taskFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(taskFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^"+t.Name()+"$", "-test.v")
	// Coverage uses the same writable directory before and after the child changes root.
	cmd.Dir = root
	cmd.Env = append(cmd.Environ(), fixtureRootEnv+"="+root, "TMPDIR="+fixtureTempDir, "GOCOVERDIR="+fixtureTempDir)
	if os.Geteuid() != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  unix.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
	}
	output, err := cmd.CombinedOutput()
	if errors.Is(err, unix.EPERM) || err == nil && strings.Contains(string(output), chrootSkip) {
		t.Skipf("%s or user namespaces: %v\n%s", chrootSkip, err, output)
	}
	if err != nil {
		t.Fatalf("run isolated Dload capture test: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "--- PASS: "+t.Name()+" ") {
		t.Fatalf("isolated Dload capture test did not run:\n%s", output)
	}
}

func checkDloadCaptureFailuresAndEmptyTarget(t *testing.T, emptyCgroup string) {
	t.Helper()
	for _, test := range []struct {
		name, cgroup, errorPrefix string
		debug                     bool
		withoutLoad               bool
	}{
		{name: "container read failure", cgroup: "/missing", errorPrefix: "capture container task stacks:"},
		{name: "empty container skips host capture", cgroup: emptyCgroup},
		{name: "host read failure", cgroup: emptyCgroup, debug: true, errorPrefix: "capture host task stacks:"},
		{name: "debug skips a removed v2 cgroup", cgroup: "/missing", debug: true, withoutLoad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := &Config{}
			cfg.Dload.Interval = 1
			cfg.Dload.EnableDebug = test.debug
			d, err := newDloadTracing(cfg)
			if err != nil {
				t.Fatal(err)
			}
			events := subscribeAutotracingEvents(t)
			container := &pod.Container{
				ID:         "container",
				Name:       "worker",
				Hostname:   "worker-pod",
				CgroupPath: test.cgroup,
				Labels:     map[string]any{observation.FieldContainerNamespace: "test"},
			}
			stats := &DloadLoadStats{}
			if test.withoutLoad {
				stats = nil
			}

			err = d.buildAndSave(t.Context(), container, stats, time.Now(), "")
			if test.errorPrefix == "" {
				if err != nil {
					t.Fatalf("empty target reached host capture: %v", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), test.errorPrefix) {
				t.Fatalf("capture error = %v, want %s followed by a missing file error", err, test.errorPrefix)
			}
			select {
			case event := <-events:
				t.Fatalf("capture unexpectedly saved an event: %+v", event)
			default:
			}
		})
	}
}

func BenchmarkDloadProfile(b *testing.B) {
	for _, count := range []int{100, 1000, 10000} {
		for _, distinct := range []bool{false, true} {
			b.Run(fmt.Sprintf("tasks=%d/distinct=%v", count, distinct), func(b *testing.B) {
				tasks := make([]dloadTaskStack, count)
				for i := range tasks {
					id := 0
					if distinct {
						id = i
					}
					tasks[i].tgid = int32(1000 + i)
					tasks[i].comm = "worker"
					tasks[i].raw = fmt.Sprintf("[<%x>] leaf+0x12/0x40 [module]\n[<0>] caller+0x44/0xae\n", id)
				}
				started := time.Unix(100, 0)
				w, err := buildDloadProfile(b.Context(), "target", "redis-cache", started, tasks, tasks)
				if err != nil {
					b.Fatal(err)
				}
				for _, phase := range []string{"aggregate", "json"} {
					b.Run(phase, func(b *testing.B) {
						b.ReportAllocs()
						var encoded []byte
						for b.Loop() {
							if phase == "json" {
								encoded, err = json.Marshal(w)
							} else {
								w, err = buildDloadProfile(b.Context(), "target", "redis-cache", started, tasks, tasks)
							}
							if err != nil {
								b.Fatal(err)
							}
						}
						b.ReportMetric(float64(len(w.Aggregated.Samples)), "samples")
						if encoded != nil {
							b.ReportMetric(float64(len(encoded)), "bytes")
							profile, err := profilewindow.BuildProfile(b.Context(), w)
							if err != nil {
								b.Fatal(err)
							}
							stored, err := json.Marshal(profile)
							if err != nil {
								b.Fatal(err)
							}
							b.ReportMetric(float64(len(stored)), "pprof-json-bytes")
						}
					})
				}
			})
		}
	}
}
