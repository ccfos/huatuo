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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/pod"
	output "github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	profilewindow "github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"

	cadvisorV1 "github.com/google/cadvisor/info/v1"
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
	target := []dloadTaskStack{
		{
			pid:  1,
			comm: "one",
			raw:  raw,
		},
		{
			pid:  2,
			comm: "two",
			raw:  raw,
		},
	}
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
				pid: 1,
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
	cfg := &Config{}
	cfg.Dload.Interval = 1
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
			d, err := newDloadTracing(cfg)
			if err != nil {
				t.Fatal(err)
			}
			d.capture = func(taskScope, string, bool) ([]dloadTaskStack, error) {
				return []dloadTaskStack{{raw: "same stack\n"}}, nil
			}
			published := false
			publish := func(_ context.Context, _ string, w *types.AggregationWindow) error {
				published = true
				if len(w.Aggregated.Samples) != 2 {
					t.Fatalf("target and host stacks merged: %+v", w.Aggregated.Samples)
				}
				for i, want := range []string{test.want, "host"} {
					prefix := w.Aggregated.Stacks[w.Aggregated.Samples[i].UserStack-1]
					if got := w.Aggregated.Frames[prefix[0]].Name; got != want {
						t.Fatalf("profile root = %q, want %q", got, want)
					}
				}
				return nil
			}
			test.container.Labels = map[string]any{observation.FieldContainerNamespace: "test"}
			d.save = func(*tracing.WriteRequest) error { return nil }
			if err := d.buildAndSave(t.Context(), &containerDloadInfo{container: test.container}, cadvisorV1.LoadStats{}, publish); err != nil {
				t.Fatal(err)
			}
			if !published {
				t.Fatal("container profile was not published")
			}
		})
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
			target := []dloadTaskStack{
				{
					pid:  7,
					comm: "worker",
					raw:  "[<0>] leaf+0x1/0x2\n[<0>] root+0x3/0x4\n",
				},
			}
			if state == dloadProfileEmpty {
				target[0].raw = "\n"
			} else if state == dloadProfileDisabled {
				target[0].raw = strings.Repeat("x", pipeline.MaxBatchTextBytes+1)
			}

			captures := 0
			d.capture = func(scope taskScope, path string, all bool) ([]dloadTaskStack, error) {
				captures++
				if all || scope != taskScopeCgroup && scope != taskScopeHost ||
					scope == taskScopeCgroup && path != "/target" || scope == taskScopeHost && path != "" {
					t.Fatalf("capture arguments: %d, %q, %v", scope, path, all)
				}
				if scope == taskScopeHost {
					return nil, nil
				}
				return target, nil
			}
			var published string
			var wantProfileError string
			var publish func(context.Context, string, *types.AggregationWindow) error
			if state != dloadProfileDisabled {
				formatter := &dloadTestFormatter{onAdd: func(w *types.AggregationWindow) {
					if w.ContainerID != "container" || len(w.Aggregated.Samples) != 1 {
						t.Fatalf("unexpected publication: %+v", w)
					}
					prefix := w.Aggregated.Stacks[w.Aggregated.Samples[0].UserStack-1]
					if name := w.Aggregated.Frames[prefix[0]].Name; name != "redis-cache-0" {
						t.Fatalf("container root = %q, want redis-cache-0", name)
					}
				}}
				if state == dloadProfileFailed {
					formatter.commitErr = errors.New("secret endpoint password")
					wantProfileError = "dload profile commit: check bamai Toolstream and Elasticsearch profiling storage"
				}
				publish = newDloadProfilePublisher(func(cfg output.Config) (output.Formatter, error) {
					if state == dloadProfileEmpty {
						t.Fatal("empty profile opened a connection")
					}
					published = cfg.TaskID
					return formatter, nil
				})
			}

			var saved *tracing.WriteRequest
			d.save = func(request *tracing.WriteRequest) error { saved = request; return nil }
			container := &containerDloadInfo{
				cgroupName: "/target",
				container: &pod.Container{
					ID:       "container",
					Name:     "redis",
					Hostname: "redis-cache-0",
					Labels:   map[string]any{observation.FieldContainerNamespace: "test"},
				},
			}
			if err := d.buildAndSave(t.Context(), container, cadvisorV1.LoadStats{NrUninterruptible: 1}, publish); err != nil {
				t.Fatal(err)
			}
			if captures != 2 || saved == nil || saved.TracerID == "" {
				t.Fatalf("captures = %d, saved = %+v", captures, saved)
			}
			data := saved.TracerData.(*DloadTracingData)
			wantText := "\nstacktrace of D task in cgroup:\nComm: worker\tPid: 7\n" + target[0].raw + "\n"
			if data.Stack != wantText || data.NrUninterruptible != 1 || data.ProfileStatus != state || data.ProfileType != profiling.ProfileTypeDloadSample {
				t.Fatalf("saved data = %+v", data)
			}
			if state == dloadProfileReady {
				if data.ProfileID != saved.TracerID || published != saved.TracerID {
					t.Fatal("event and published profile do not share a task ID")
				}
				started := saved.StartedTimestamp.Time
				if data.ProfileFromMS != started.Add(-time.Second).UnixMilli() || data.ProfileToMS <= started.UnixMilli() {
					t.Fatalf("profile query range [%d, %d] does not cover capture at %d", data.ProfileFromMS, data.ProfileToMS, started.UnixMilli())
				}
			} else if data.ProfileID != "" || data.ProfileFromMS != 0 || data.ProfileToMS != 0 {
				t.Fatal("unconfirmed profile has a display link")
			}

			if data.ProfileError != wantProfileError {
				t.Errorf("status %q has error %q, want %q", state, data.ProfileError, wantProfileError)
			}
			encoded, err := json.Marshal(data)
			if err != nil || strings.Contains(string(encoded), "secret") {
				t.Fatalf("unsafe event error: %s, %v", encoded, err)
			}
		})
	}
	if got := formatDloadTaskStacks(taskScopeHost, []dloadTaskStack{
		{
			pid:  8,
			comm: "host",
			raw:  "raw\n",
		},
	}); got != "\nstacktrace of D task in host:\nComm: host\tPid: 8\nraw\n\n" {
		t.Fatalf("host text changed: %q", got)
	}
}

func TestDloadSavesCapturedMetadataAfterPublishing(t *testing.T) {
	store, err := tracingstore.NewFromConfig(t.Context(), tracingstore.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(t.Context()); err != nil {
			t.Errorf("close tracing store: %v", err)
		}
	})
	if err := tracing.EnableDocumentWriter(store, document.New(&observation.Metadata{
		Hostname: "node",
		Region:   "test",
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tracing.DisableDocumentWriter)
	events, unsubscribe := store.Subscribe()
	defer unsubscribe()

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
	d.capture = func(taskScope, string, bool) ([]dloadTaskStack, error) {
		return []dloadTaskStack{{raw: "kernel_frame\n"}}, nil
	}
	publish := func(_ context.Context, _ string, _ *types.AggregationWindow) error {
		// The writer has no live registration for this capture.
		return errors.New("profile unavailable")
	}

	if err := d.buildAndSave(t.Context(), &containerDloadInfo{container: container}, cadvisorV1.LoadStats{}, publish); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		data := event.TracerData.(*DloadTracingData)
		if event.ContainerID != container.ID || event.ContainerHostname != container.Hostname ||
			event.ContainerNamespace != "test" || data.ProfileStatus != dloadProfileFailed ||
			!strings.Contains(data.Stack, "kernel_frame") {
			t.Fatalf("saved event lost the captured data: %+v, %+v", event, data)
		}
	case <-time.After(time.Second):
		t.Fatal("captured event was not published")
	}
}

type dloadTestFormatter struct {
	addErr, commitErr, closeErr error
	calls                       []string
	context                     context.Context
	onAdd                       func(*types.AggregationWindow)
}

func (*dloadTestFormatter) Name() output.OutputFormat { return output.FormatRemoteStore }

func (f *dloadTestFormatter) Add(ctx context.Context, w *types.AggregationWindow) error {
	f.calls = append(f.calls, "add")
	f.context = ctx
	if f.onAdd != nil {
		f.onAdd(w)
	}
	return f.addErr
}

func (f *dloadTestFormatter) Complete(ctx context.Context) error {
	f.calls = append(f.calls, "commit")
	if ctx != f.context || ctx.Err() != nil {
		return errors.New("publication interrupted before commit")
	}
	return f.commitErr
}

func (f *dloadTestFormatter) Close() error {
	f.calls = append(f.calls, "close")
	return f.closeErr
}

func TestDloadProfilePublicationLifecycle(t *testing.T) {
	storageErr := errors.New("endpoint-with-private-credentials")
	for _, name := range []string{"success", "connect", "send", "commit", "commit-timeout", "close"} {
		t.Run(name, func(t *testing.T) {
			f := &dloadTestFormatter{}
			wantCalls := []string{"add", "commit", "close"}
			var wantErrorStage string
			switch name {
			case "connect":
				wantCalls = nil
				wantErrorStage = "connect"
			case "send":
				f.addErr = storageErr
				wantCalls = []string{"add", "close"}
				wantErrorStage = "send"
			case "commit":
				f.commitErr = storageErr
				wantErrorStage = "commit"
			case "commit-timeout":
				f.commitErr = errors.Join(toolstream.ErrOutputTimeout, storageErr)
				wantErrorStage = "commit"
			case "close":
				f.closeErr = storageErr
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			publish := newDloadProfilePublisher(func(cfg output.Config) (output.Formatter, error) {
				if cfg.ToolName != "dload" || cfg.TaskID != "task" || cfg.Destination != toolstream.DefaultSockPath {
					t.Fatalf("formatter config = %+v", cfg)
				}
				if name == "connect" {
					return nil, storageErr
				}
				return f, nil
			})
			err := publish(ctx, "task", &types.AggregationWindow{})
			if !reflect.DeepEqual(f.calls, wantCalls) || (err == nil) != (wantErrorStage == "") {
				t.Fatalf("calls = %v, error = %v", f.calls, err)
			}
			if err != nil {
				wantError := "dload profile " + wantErrorStage + ": check bamai Toolstream and Elasticsearch profiling storage"
				if err.Error() != wantError {
					t.Fatalf("publication error = %q, want %q", err, wantError)
				}
			}
		})
	}
}

func TestDloadProfileFinishesPublicationOnStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &dloadTestFormatter{onAdd: func(*types.AggregationWindow) { cancel() }}
	publish := newDloadProfilePublisher(func(output.Config) (output.Formatter, error) {
		return f, nil
	})
	err := publish(ctx, "task", &types.AggregationWindow{})
	if err != nil || !reflect.DeepEqual(f.calls, []string{"add", "commit", "close"}) {
		t.Fatalf("stop interrupted snapshot publication: calls=%v, error=%v", f.calls, err)
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("test did not stop the sampler during publication")
	}
}

func TestDloadCaptureFailuresAndEmptyTarget(t *testing.T) {
	cfg := &Config{}
	cfg.Dload.Interval = 1
	for _, failScope := range []taskScope{taskScopeCgroup, taskScopeHost, 0} {
		d, err := newDloadTracing(cfg)
		if err != nil {
			t.Fatal(err)
		}
		wantErr := errors.New("capture failed")
		calls := 0
		d.capture = func(scope taskScope, _ string, _ bool) ([]dloadTaskStack, error) {
			calls++
			if scope == failScope {
				return nil, wantErr
			}
			if failScope == 0 {
				return nil, nil
			}
			return []dloadTaskStack{{raw: "raw\n"}}, nil
		}
		publish := func(context.Context, string, *types.AggregationWindow) error {
			t.Fatal("failed or empty capture was published")
			return nil
		}
		d.save = func(*tracing.WriteRequest) error {
			t.Fatal("failed or empty capture saved an event")
			return nil
		}
		err = d.buildAndSave(t.Context(), &containerDloadInfo{container: &pod.Container{}}, cadvisorV1.LoadStats{}, publish)
		if failScope == 0 {
			if err != nil || calls != 1 {
				t.Fatalf("empty target continued to host capture: calls=%d, error=%v", calls, err)
			}
		} else if !errors.Is(err, wantErr) {
			t.Fatalf("capture failure = %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	publish := newDloadProfilePublisher(func(output.Config) (output.Formatter, error) {
		t.Fatal("canceled publication opened a connection")
		return nil, nil
	})
	if err := publish(ctx, "task", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled publication = %v", err)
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
						}
					})
				}
			})
		}
	}
}
