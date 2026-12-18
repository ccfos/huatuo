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

package metric

import (
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"testing"

	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestDefaultHostnameAndRegion(t *testing.T) {
	defaultRegion = "huatuo-region"
	defaultHostname = "huatuo-dev"

	if DefaultHostname() != "huatuo-dev" {
		t.Errorf("DefaultHostname()=%q, want %q", DefaultHostname(), "huatuo-dev")
	}
	if DefaultRegion() != "huatuo-region" {
		t.Errorf("DefaultRegion()=%q, want %q", DefaultRegion(), "huatuo-region")
	}

	defaultRegion = ""
	defaultHostname = ""
	if DefaultHostname() != "" {
		t.Errorf("DefaultHostname()=%q, want empty", DefaultHostname())
	}
	if DefaultRegion() != "" {
		t.Errorf("DefaultRegion()=%q, want empty", DefaultRegion())
	}
}

func TestIsNoDataError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		validate func(t *testing.T, got bool)
	}{
		{
			name: "direct no data",
			err:  ErrNoData,
			validate: func(t *testing.T, got bool) {
				if !got {
					t.Errorf("IsNoDataError(ErrNoData) = false, want true")
				}
			},
		},
		{
			name: "wrapped no data",
			err:  errors.Join(errors.New("wrapped"), ErrNoData),
			validate: func(t *testing.T, got bool) {
				if !got {
					t.Errorf("IsNoDataError(wrapped ErrNoData) = false, want true")
				}
			},
		},
		{
			name: "other error",
			err:  errors.New("other"),
			validate: func(t *testing.T, got bool) {
				if got {
					t.Errorf("IsNoDataError(other) = true, want false")
				}
			},
		},
	}

	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			tests[i].validate(t, IsNoDataError(tests[i].err))
		})
	}
}

func TestNewGaugeData(t *testing.T) {
	defaultRegion = "huatuo-region"
	defaultHostname = "huatuo-dev"

	tests := []struct {
		name     string
		build    func() *Data
		validate func(t *testing.T, d *Data)
	}{
		{
			name: "valid gauge with sorted labels",
			build: func() *Data {
				return NewGaugeData("cpu_usage", 1.25, "cpu usage", map[string]string{
					"z": "2",
					"a": "1",
				})
			},
			validate: func(t *testing.T, d *Data) {
				if d == nil {
					t.Errorf("NewGaugeData() = nil, want non-nil")
					return
				}
				if d.valueType != MetricTypeGauge {
					t.Errorf("valueType=%d, want %d", d.valueType, MetricTypeGauge)
				}
				if d.Value != 1.25 {
					t.Errorf("Value=%f, want %f", d.Value, 1.25)
				}
				if len(d.labelKey) != 4 || len(d.labelValue) != 4 {
					t.Errorf("labels length=%d/%d, want 4/4", len(d.labelKey), len(d.labelValue))
					return
				}
				if d.labelKey[0] != observation.FieldRegion || d.labelValue[0] != "huatuo-region" {
					t.Errorf("label[0]=%q:%q, want %q:%q", d.labelKey[0], d.labelValue[0], observation.FieldRegion, "huatuo-region")
				}
				if d.labelKey[1] != observation.FieldHostname || d.labelValue[1] == "" {
					t.Errorf("label[1]=%q:%q, want host with non-empty value", d.labelKey[1], d.labelValue[1])
				}
				if d.labelKey[2] != "a" || d.labelKey[3] != "z" {
					t.Errorf("custom label keys=%v, want sorted [a z]", d.labelKey[2:])
				}
			},
		},
	}

	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			tests[i].validate(t, tests[i].build())
		})
	}
}

func TestDataMetadata(t *testing.T) {
	data := NewGaugeData(
		"cpu_usage",
		1.25,
		"cpu usage",
		map[string]string{"device": "sda"},
	)

	if data.Name() != "cpu_usage" {
		t.Errorf("Name()=%q, want %q", data.Name(), "cpu_usage")
	}
	if data.Type() != MetricTypeGauge {
		t.Errorf("Type()=%d, want %d", data.Type(), MetricTypeGauge)
	}
	if data.Help() != "cpu usage" {
		t.Errorf("Help()=%q, want %q", data.Help(), "cpu usage")
	}

	labels := data.Labels()
	if labels["device"] != "sda" {
		t.Errorf("Labels()[device]=%q, want %q", labels["device"], "sda")
	}
	labels["device"] = "changed"
	if data.Labels()["device"] != "sda" {
		t.Error("Labels() returned mutable internal state")
	}
}

func TestNewCounterData_DiffPoint(t *testing.T) {
	tests := []struct {
		name     string
		build    func() *Data
		validate func(t *testing.T, d *Data)
	}{
		{
			name: "counter type",
			build: func() *Data {
				return NewCounterData("cpu_total", 9, "cpu total", map[string]string{"k": "v"})
			},
			validate: func(t *testing.T, d *Data) {
				if d == nil {
					t.Errorf("NewCounterData() = nil, want non-nil")
					return
				}
				if d.valueType != MetricTypeCounter {
					t.Errorf("valueType=%d, want %d", d.valueType, MetricTypeCounter)
				}
				if d.Value != 9 {
					t.Errorf("Value=%f, want %f", d.Value, 9.0)
				}
			},
		},
	}

	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			tests[i].validate(t, tests[i].build())
		})
	}
}

func TestDataLabelsKeepTargetMetadata(t *testing.T) {
	defaultRegion = "huatuo-region"
	defaultHostname = "huatuo-dev"

	tests := []struct {
		name  string
		build func() *Data
		want  map[string]string
	}{
		{
			name: "host metric",
			build: func() *Data {
				return NewGaugeData("cpu_usage", 1, "cpu usage", map[string]string{
					observation.FieldRegion:   "custom-region",
					observation.FieldHostname: "custom-host",
					"device":                  "sda",
				})
			},
			want: map[string]string{
				observation.FieldRegion:   "huatuo-region",
				observation.FieldHostname: "huatuo-dev",
				"device":                  "sda",
			},
		},
		{
			name: "container metric",
			build: func() *Data {
				return NewContainerGaugeData(&pod.Container{
					Name:     "container",
					Hostname: "node",
					Type:     pod.ContainerTypeNormal,
					Labels:   map[string]any{observation.FieldContainerNamespace: "host-ns"},
				}, "latency", 1, "latency", map[string]string{
					observation.FieldContainerName: "custom-container",
					"device":                       "sda",
					observation.FieldHostname:      "custom-host",
				})
			},
			want: map[string]string{
				observation.FieldContainerName: "container",
				observation.FieldHostname:      "huatuo-dev",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := tt.build()
			seen := make(map[string]string, len(d.labelKey))
			for i, key := range d.labelKey {
				if _, ok := seen[key]; ok {
					t.Fatalf("duplicate label %q in %v", key, d.labelKey)
				}
				seen[key] = d.labelValue[i]
			}
			for key, want := range tt.want {
				if got := seen[key]; got != want {
					t.Errorf("label %q = %q, want %q", key, got, want)
				}
			}
			if got := d.prometheusMetric("collector"); got == nil {
				t.Error("prometheusMetric() = nil, want non-nil")
			}
		})
	}
}

func TestNewContainerGaugeData(t *testing.T) {
	defaultRegion = "huatuo-region"
	defaultHostname = "huatuo-dev"

	container := &pod.Container{
		Name:     "container",
		Hostname: "huatuo-dev",
		Type:     pod.ContainerTypeNormal,
		Labels: map[string]any{
			observation.FieldContainerNamespace: "host-ns-1001",
		},
	}

	d := NewContainerGaugeData(container, "latency", 5, "latency help", map[string]string{
		"k2": "v2",
		"k1": "v1",
	})
	if d == nil {
		t.Errorf("NewContainerGaugeData() = nil, want non-nil")
		return
	}
	if d.valueType != MetricTypeGauge {
		t.Errorf("valueType=%d, want %d", d.valueType, MetricTypeGauge)
	}
	if len(d.name) < len("container_") || d.name[:len("container_")] != "container_" {
		t.Errorf("name=%q, want prefix %q", d.name, "container_")
	}
	if len(d.labelKey) < 9 {
		t.Errorf("label keys length=%d, want >= 9", len(d.labelKey))
		return
	}
	if d.labelKey[len(d.labelKey)-2] != "k1" || d.labelKey[len(d.labelKey)-1] != "k2" {
		t.Errorf("custom label keys=%v, want suffix [k1 k2]", d.labelKey)
	}
}

func TestPrometheusMetric(t *testing.T) {
	defaultRegion = "huatuo-region"
	metricDescCache = sync.Map{}

	tests := []struct {
		name     string
		build    func() *Data
		validate func(t *testing.T, got any)
	}{
		{
			name: "gauge creates first desc",
			build: func() *Data {
				return &Data{
					name:       "cache_test",
					valueType:  MetricTypeGauge,
					Value:      1,
					help:       "help",
					labelKey:   []string{observation.FieldRegion, observation.FieldHostname},
					labelValue: []string{"huatuo-region", "huatuo-dev"},
				}
			},
			validate: func(t *testing.T, got any) {
				if got == nil {
					t.Errorf("prometheusMetric() = nil, want non-nil")
				}
				count := 0
				metricDescCache.Range(func(_, _ any) bool {
					count++
					return true
				})
				if count != 1 {
					t.Errorf("metricDescCache count=%d, want 1", count)
				}
			},
		},
		{
			name: "counter reuses same desc",
			build: func() *Data {
				return &Data{
					name:       "cache_test",
					valueType:  MetricTypeCounter,
					Value:      1,
					help:       "help",
					labelKey:   []string{observation.FieldRegion, observation.FieldHostname},
					labelValue: []string{"huatuo-region", "huatuo-dev"},
				}
			},
			validate: func(t *testing.T, got any) {
				if got == nil {
					t.Errorf("prometheusMetric() = nil, want non-nil")
				}
				count := 0
				metricDescCache.Range(func(_, _ any) bool {
					count++
					return true
				})
				if count != 1 {
					t.Errorf("metricDescCache count=%d, want 1", count)
				}
			},
		},
		{
			name: "different metric adds desc",
			build: func() *Data {
				return &Data{
					name:       "cache_test_2",
					valueType:  MetricTypeGauge,
					Value:      1,
					help:       "help",
					labelKey:   []string{observation.FieldRegion, observation.FieldHostname},
					labelValue: []string{"huatuo-region", "huatuo-dev"},
				}
			},
			validate: func(t *testing.T, got any) {
				if got == nil {
					t.Errorf("prometheusMetric() = nil, want non-nil")
				}
				count := 0
				metricDescCache.Range(func(_, _ any) bool {
					count++
					return true
				})
				if count != 2 {
					t.Errorf("metricDescCache count=%d, want 2", count)
				}
			},
		},
		{
			name: "invalid value type",
			build: func() *Data {
				return &Data{
					name:       "cache_test_2",
					valueType:  -1,
					Value:      1,
					help:       "help",
					labelKey:   []string{observation.FieldRegion, observation.FieldHostname},
					labelValue: []string{"huatuo-region", "huatuo-dev"},
				}
			},
			validate: func(t *testing.T, got any) {
				if got != nil {
					t.Errorf("prometheusMetric() with invalid type = %v, want nil", got)
				}
				count := 0
				metricDescCache.Range(func(_, _ any) bool {
					count++
					return true
				})
				if count != 2 {
					t.Errorf("metricDescCache count=%d, want 2", count)
				}
			},
		},
	}

	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			tests[i].validate(t, tests[i].build().prometheusMetric("collector"))
		})
	}
}

func BenchmarkDataMetadata(b *testing.B) {
	container := &pod.Container{
		ID:       "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Name:     "worker",
		Hostname: "worker-pod",
		Type:     pod.ContainerTypeNormal,
		Labels:   map[string]any{observation.FieldContainerNamespace: "production"},
	}
	labels := map[string]string{
		"device":    "sda",
		"operation": "read",
	}
	b.Run("host", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = NewGaugeData("test", 1, "test", labels)
		}
	})
	b.Run("container", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = NewContainerGaugeData(container, "test", 1, "test", labels)
		}
	})
}

func TestPublicMetadataMatchesDocumentJSON(t *testing.T) {
	defaultRegion = "region-a"
	defaultHostname = "node-a"
	container := &pod.Container{
		ID:       "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Name:     "worker",
		Hostname: "worker-pod",
		Type:     pod.ContainerTypeNormal,
		Labels:   map[string]any{observation.FieldContainerNamespace: "production"},
	}
	metadata := container.ObservationMetadata()
	metadata.Region = defaultRegion
	metadata.Hostname = defaultHostname
	data := NewContainerGaugeData(container, "metadata_contract", 1, "Metadata contract.", nil)
	labels := data.Labels()
	expected := map[string]string{
		"region":              "region-a",
		"hostname":            "node-a",
		"container_id":        container.ID,
		"container_name":      "worker",
		"container_hostname":  "worker-pod",
		"container_namespace": "production",
		"container_type":      "normal",
		"container_qos":       container.Qos.String(),
	}
	if !maps.Equal(labels, expected) {
		t.Fatalf("metric metadata = %v, want %v", labels, expected)
	}
	encoded, err := json.Marshal(&types.Document{Metadata: metadata})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	for key, expectedValue := range expected {
		var value string
		if err := json.Unmarshal(fields[key], &value); err != nil {
			t.Fatalf("document field %q: %v", key, err)
		}
		if value != expectedValue {
			t.Fatalf("document %s = %q, want %q", key, value, expectedValue)
		}
	}
}

func TestHostMetricOmitsContainerMetadata(t *testing.T) {
	defaultRegion = "region-a"
	defaultHostname = "node-a"
	data := NewGaugeData("host_metadata", 1, "Host metadata.", map[string]string{
		observation.FieldContainerID:   "unrelated-container",
		observation.FieldContainerName: "unrelated-name",
		"device":                       "sda",
	})
	expected := map[string]string{
		"region":   "region-a",
		"hostname": "node-a",
		"device":   "sda",
	}
	if !maps.Equal(data.Labels(), expected) {
		t.Fatalf("host metadata = %v, want %v", data.Labels(), expected)
	}
}

func TestQueryLabelsMatchProducedMetadata(t *testing.T) {
	metadata := observation.Metadata{
		Region:      "test",
		Hostname:    "node-a",
		ContainerID: "container-a",
	}
	for _, scope := range []observation.Scope{observation.ScopeTypeHost, observation.ScopeTypeContainer} {
		definitions, err := QueryLabels(scope)
		if err != nil {
			t.Fatal(err)
		}
		data := newMetadataData("value", 1, MetricTypeGauge, "value", &metadata, scope, nil)
		produced := data.Labels()
		if len(produced) != len(definitions) {
			t.Fatalf("scope %s: labels=%v declarations=%v", scope, produced, definitions)
		}
		for i := range definitions {
			definition := &definitions[i]
			if _, ok := produced[definition.Name]; !ok {
				t.Fatalf("scope %s advertises absent metadata key %q", scope, definition.Name)
			}
			if definition.ValueKind != "string" || len(definition.Operators) == 0 {
				t.Fatalf("invalid selector declaration: %+v", definition)
			}
		}
	}
}
