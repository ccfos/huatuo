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

package provider

import (
	"reflect"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/profiling/pipeline"
	"github.com/ccfos/huatuo/internal/profiling/profile"
	"github.com/ccfos/huatuo/pkg/profiling"
)

func requireCollector[C profile.Collector[B], B pipeline.Batch](t *testing.T, task *profile.ProfilerMeta) C {
	t.Helper()
	collection, ok := task.Impl.(*profile.Collection[B])
	if !ok {
		t.Fatalf("task type %T, want %T", task.Impl, collection)
	}
	collector, ok := collection.Collector.(C)
	if !ok {
		t.Fatalf("collector type %T, want %T", collection.Collector, collector)
	}
	return collector
}

func TestNewSelectsAggregationPolicy(t *testing.T) {
	for _, tc := range []struct {
		name           string
		implementation profiling.Implementation
		typ            profiling.Type
		mode           profiling.Mode
		aggregation    pipeline.AggregationMode
	}{
		{
			name:           "native oncpu",
			implementation: profiling.ImplementationNative,
			typ:            profiling.TypeCPU,
			mode:           profiling.ModeOnCPU,
		},
		{
			name:           "native offcpu",
			implementation: profiling.ImplementationNative,
			typ:            profiling.TypeCPU,
			mode:           profiling.ModeOffCPU,
		},
		{
			name:           "native virtual allocation",
			implementation: profiling.ImplementationNative,
			typ:            profiling.TypeMemory,
			mode:           profiling.ModeVirtualAlloc,
		},
		{
			name:           "native physical allocation",
			implementation: profiling.ImplementationNative,
			typ:            profiling.TypeMemory,
			mode:           profiling.ModePhysicalAlloc,
		},
		{
			name:           "native physical usage",
			implementation: profiling.ImplementationNative,
			typ:            profiling.TypeMemory,
			mode:           profiling.ModePhysicalUsage,
			aggregation:    pipeline.AggregationModeStreaming,
		},
		{
			name:           "java cpu",
			implementation: profiling.ImplementationJava,
			typ:            profiling.TypeCPU,
			aggregation:    pipeline.AggregationModeStreaming,
		},
		{
			name:           "java object allocation",
			implementation: profiling.ImplementationJava,
			typ:            profiling.TypeMemory,
			mode:           profiling.ModeObjectAlloc,
			aggregation:    pipeline.AggregationModeStreaming,
		},
		{
			name:           "java object usage",
			implementation: profiling.ImplementationJava,
			typ:            profiling.TypeMemory,
			mode:           profiling.ModeObjectUsage,
			aggregation:    pipeline.AggregationModeStreaming,
		},
		{
			name:           "python cpu",
			implementation: profiling.ImplementationPython,
			typ:            profiling.TypeCPU,
			aggregation:    pipeline.AggregationModeOneShot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Type:                tc.typ,
				Mode:                tc.mode,
				Freq:                100,
				Duration:            time.Second,
				AggregationInterval: time.Second,
			}
			before := cfg
			task, err := New(tc.implementation, &cfg)
			if err != nil {
				t.Fatal(err)
			}

			nativeHits := tc.implementation == profiling.ImplementationNative && tc.mode == profiling.ModeOnCPU
			if nativeHits {
				requireCollector[*onCPUProfiler](t, task)
			} else if _, ok := task.Impl.(*profile.Collection[*pipeline.SampleBatch]); !ok {
				t.Fatalf("expected weighted stack input, got %T", task.Impl)
			}

			if task.AggregationMode != tc.aggregation {
				t.Fatalf("mode = %v, want %v", task.AggregationMode, tc.aggregation)
			}

			if !reflect.DeepEqual(cfg, before) {
				t.Fatalf("construction modified configuration: %+v", cfg)
			}
		})
	}
}

func TestNewOwnsConfigurationAndCollectorState(t *testing.T) {
	cfg := Config{
		Type:        profiling.TypeCPU,
		Mode:        profiling.ModeOnCPU,
		PIDs:        []int{123},
		CPUIDs:      []int{0},
		Freq:        100,
		ContainerID: "first",
	}
	first, err := New(profiling.ImplementationNative, &cfg)
	if err != nil {
		t.Fatal(err)
	}

	cfg.PIDs[0] = 456
	cfg.CPUIDs[0] = 1
	cfg.ContainerID = "second"
	second, err := New(profiling.ImplementationNative, &cfg)
	if err != nil {
		t.Fatal(err)
	}

	a := requireCollector[*onCPUProfiler](t, first)
	b := requireCollector[*onCPUProfiler](t, second)

	if a == b || a.config.PID() != 123 || b.config.PID() != 456 || a.config.CPUIDs[0] != 0 {
		t.Fatalf("tasks share collector or configuration: first=%+v second=%+v", a.config, b.config)
	}

	for _, tc := range []struct {
		name      string
		aggr      pipeline.AggregationConfig
		container string
	}{
		{
			name:      "first",
			aggr:      first.AggregationConfig,
			container: "first",
		}, {
			name:      "second",
			aggr:      second.AggregationConfig,
			container: "second",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := tc.aggr
			if window.ContainerID != tc.container {
				t.Fatalf("container = %q, want %q", window.ContainerID, tc.container)
			}
		})
	}
}

func TestNewRecording(t *testing.T) {
	capabilities := profiling.Capabilities()
	for i := range capabilities {
		capability := &capabilities[i]
		impl, ok := profiling.ImplementationFor(capability.Language, capability.Type)
		if !ok {
			continue
		}
		for _, mode := range capability.Modes {
			cfg := Config{Type: capability.Type, Mode: mode, ResultKind: profiling.ResultRecording, ContainerID: "demo", Freq: 100}
			task, err := New(impl, &cfg)
			if capability.Type != profiling.TypeCPU || mode != profiling.ModeOnCPU || impl != profiling.ImplementationNative {
				if err == nil || task != nil {
					t.Fatalf("accepted recording for %s/%s/%s", impl, cfg.Type, mode)
				}
				continue
			}
			if err != nil || task == nil || task.Impl == nil || task.AggregationConfig != (pipeline.AggregationConfig{}) {
				t.Fatalf("recording task=%+v, err=%v", task, err)
			}
		}
	}
	cfg := Config{Type: profiling.TypeCPU, Mode: profiling.ModeOnCPU, ResultKind: "unknown"}
	if task, err := New(profiling.ImplementationNative, &cfg); err == nil || task != nil {
		t.Fatal("unknown result fell back to a summary")
	}
}

func TestNewRejectsUnsupportedProvider(t *testing.T) {
	for _, tc := range []struct {
		name string
		impl profiling.Implementation
		typ  profiling.Type
	}{
		{
			name: "unknown implementation",
			impl: "unknown",
			typ:  profiling.TypeCPU,
		},
		{
			name: "unsupported type",
			impl: profiling.ImplementationPython,
			typ:  profiling.TypeMemory,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.impl, &Config{Type: tc.typ}); err == nil {
				t.Fatal("expected unsupported provider error")
			}
		})
	}
}

func TestMemorySampleType(t *testing.T) {
	for _, tc := range []struct {
		mode profiling.Mode
		want string
	}{
		{mode: profiling.ModeVirtualAlloc, want: "memory:virtual_alloc:bytes:space:bytes"},
		{mode: profiling.ModePhysicalAlloc, want: "memory:physical_alloc:bytes:space:bytes"},
		{mode: profiling.ModePhysicalUsage, want: "memory:physical_usage:bytes:space:bytes"},
		{mode: profiling.ModeObjectAlloc, want: "memory:object_alloc:bytes:space:bytes"},
		{mode: profiling.ModeObjectUsage, want: "memory:object_usage:bytes:space:bytes"},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			got, err := sampleType(&Config{Type: profiling.TypeMemory, Mode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("profile type = %q, want %q", got, tc.want)
			}
		})
	}

	for _, mode := range []profiling.Mode{profiling.ModeUnknown, "unsupported"} {
		if _, err := sampleType(&Config{Type: profiling.TypeMemory, Mode: mode}); err == nil {
			t.Errorf("expected an error for memory mode %q", mode)
		}
	}
}
