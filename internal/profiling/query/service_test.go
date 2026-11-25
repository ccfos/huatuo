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

package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	typesv1 "github.com/grafana/pyroscope/api/gen/proto/go/types/v1"
	"github.com/grafana/pyroscope/pkg/pprof"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"google.golang.org/protobuf/proto"

	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestApplyProfileMatcherRegion(t *testing.T) {
	filter := &profilingstore.Filter{}
	matcher := &labels.Matcher{
		Name:  "region",
		Value: "cn-beijing",
		Type:  labels.MatchEqual,
	}

	if err := applyProfileMatcher(filter, matcher); err != nil {
		t.Fatalf("applyProfileMatcher() error = %v", err)
	}
	if filter.Region != "cn-beijing" {
		t.Errorf("filter.Region = %q, want %q", filter.Region, "cn-beijing")
	}
}

func TestApplyProfileMatcherRejectsUnknownLabel(t *testing.T) {
	filter := &profilingstore.Filter{}
	matcher := &labels.Matcher{
		Name:  "unknown",
		Value: "x",
		Type:  labels.MatchEqual,
	}

	if err := applyProfileMatcher(filter, matcher); err == nil {
		t.Fatal("applyProfileMatcher() error = nil, want error for unknown label")
	}
}

func TestProfileStringRejectsInvalidIndex(t *testing.T) {
	table := []string{"", "samples"}
	if got, ok := profileString(table, 1); !ok || got != "samples" {
		t.Fatalf("profileString(1)=(%q,%t), want (samples,true)", got, ok)
	}
	for _, index := range []int64{-1, 2, 100} {
		if got, ok := profileString(table, index); ok || got != "" {
			t.Errorf("profileString(%d)=(%q,%t), want empty,false", index, got, ok)
		}
	}
}

// The fake exercises the production mapper, batched storage, and aggregation together.
func newProfileQueryStore(t testing.TB, total int, fail bool, documents ...json.RawMessage) *profilingstore.Store {
	t.Helper()
	return newProfileQueryStoreWithHandler(t, total, fail, nil, documents...)
}

func newProfileQueryStoreWithHandler(t testing.TB, total int, fail bool, extra func(http.ResponseWriter, *http.Request) bool, documents ...json.RawMessage) *profilingstore.Store {
	t.Helper()
	var searched atomic.Bool
	var cleared atomic.Bool
	position, size := 0, 0
	document := json.RawMessage(`{"hostname":"node-1","region":"test","uploaded_timestamp":"2026-10-08T00:00:00Z","started_timestamp":"2026-10-08T00:00:00Z","tracer_type":"profiling","tracer_id":"job-1","profile_data":{"profile_type":"process_cpu:cpu:nanoseconds:cpu:nanoseconds","profile":{"string_table":["","cpu","nanoseconds","work"],"sample_type":[{"type":1,"unit":2}],"period_type":{"type":1,"unit":2},"function":[{"id":1,"name":3}],"location":[{"id":1,"line":[{"function_id":1}]}],"sample":[{"location_id":[1],"value":[1]}]}}}`)
	if len(documents) == 0 {
		documents = []json.RawMessage{document}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/" {
			_, _ = w.Write([]byte(`{"version":{"number":"8.15.5"}}`))
			return
		}
		if extra != nil && extra(w, r) {
			return
		}
		if r.Method == http.MethodDelete {
			cleared.Store(true)
			_, _ = w.Write([]byte(`{"succeeded":true,"num_freed":1}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/_search") {
			searched.Store(true)
			var request struct {
				Size int `json:"size"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			size = request.Size
			position = 0
		} else if r.URL.Path != "/_search/scroll" {
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if fail && position > 0 {
			http.Error(w, `{"error":{"type":"search_context_missing_exception","reason":"expired scroll"}}`, http.StatusNotFound)
			return
		}
		hits := make([]map[string]any, 0, size)
		for len(hits) < size && position < total {
			hits = append(hits, map[string]any{
				"_id":     fmt.Sprint(position),
				"_source": documents[position%len(documents)],
			})
			position++
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"_scroll_id": "profiles",
			"timed_out":  false,
			"_shards":    map[string]any{"failed": 0},
			"hits":       map[string]any{"hits": hits},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	store, err := profilingstore.NewFromConfig(context.Background(), profilingstore.Config{
		Addresses: []string{server.URL},
		Index:     "profiles",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(context.Background()); err != nil {
			t.Error(err)
		}
		if (extra == nil || searched.Load()) && !cleared.Load() {
			t.Error("query did not release its scroll")
		}
	})
	return store
}

func TestSelectMergeStacktracesConsumesAllBatches(t *testing.T) {
	for _, tc := range []struct {
		name    string
		total   int
		fail    bool
		wantErr bool
	}{
		{"hour of one-second windows", 3600, false, false},
		{"beyond result window", 10001, false, false},
		{"at total budget", maxProfileQueryRecords, false, false},
		{"over total budget", maxProfileQueryRecords + 1, false, true},
		{"later page fails", 200, true, true},
		{"empty", 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newProfileQueryStore(t, tc.total, tc.fail)
			service, err := NewProfileQueryService(store)
			if err != nil {
				t.Fatal(err)
			}
			result, err := service.SelectMergeStacktraces(context.Background(), &querierv1.SelectMergeStacktracesRequest{
				LabelSelector: `{scope="host",id="job-1"}`,
				ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			})
			if tc.wantErr {
				if err == nil || result != nil {
					t.Fatalf("result=%v, error=%v; want error without partial flamegraph", result, err)
				}
				if tc.total > maxProfileQueryRecords && !errors.Is(err, ErrInvalidQuery) {
					t.Fatalf("error=%v, want invalid query", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.Flamegraph.Total != int64(tc.total) {
				t.Fatalf("flamegraph total=%d, want %d", result.Flamegraph.Total, tc.total)
			}
		})
	}
}

func TestSelectMergeStacktracesProfileCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name                string
		profileType         string
		legacy              [2]bool
		differentPeriodUnit bool
		emptyPeriod         bool
		selector            string
		declaredType        string
		sampleName          string
		sampleUnit          string
		wantErr             error
	}{
		{name: "periodless CPU", profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds"},
		{name: "periodless off-CPU", profileType: "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"},
		{name: "periodless virtual allocation", profileType: "memory:virtual_alloc:bytes:space:bytes"},
		{name: "periodless physical allocation", profileType: "memory:physical_alloc:bytes:space:bytes"},
		{name: "periodless Java object allocation", profileType: "memory:object_alloc:bytes:space:bytes"},
		{name: "periodless Java live objects", profileType: "memory:object_usage:bytes:space:bytes"},
		{name: "periodless memory count", profileType: "memory:alloc_objects:count:space:bytes"},
		{
			name:        "legacy CPU",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			legacy:      [2]bool{true, true},
		},
		{
			name:        "legacy then periodless",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			legacy:      [2]bool{true, false},
		},
		{
			name:        "periodless then legacy",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			legacy:      [2]bool{false, true},
		},
		{
			name:                "different period metadata",
			profileType:         "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			legacy:              [2]bool{false, true},
			differentPeriodUnit: true,
		},
		{
			name:                "different legacy periods",
			profileType:         "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			legacy:              [2]bool{true, true},
			differentPeriodUnit: true,
		},
		{
			name:        "mixed memory count windows",
			profileType: "memory:alloc_objects:count:space:bytes",
			legacy:      [2]bool{true, false},
		},
		{
			name:        "empty period metadata",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			emptyPeriod: true,
		},
		{
			name:        "matching selector",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			selector:    `{scope="host",id="job-1",__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds"}`,
		},
		{
			name:        "matching repeated selector",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			selector: `{scope="host",id="job-1",__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds",` +
				`__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds"}`,
		},
		{
			name:         "wrong document type",
			profileType:  "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			declaredType: "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds",
			wantErr:      ErrBackendUnavailable,
		},
		{
			name:        "wrong sample name",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			sampleName:  "offcpu",
			wantErr:     ErrBackendUnavailable,
		},
		{
			name:        "wrong sample unit",
			profileType: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			sampleUnit:  "milliseconds",
			wantErr:     ErrBackendUnavailable,
		},
		{
			name:         "physical usage wrong document type",
			profileType:  "memory:physical_usage:bytes:space:bytes",
			declaredType: "memory:physical_alloc:bytes:space:bytes",
			wantErr:      ErrBackendUnavailable,
		},
		{
			name:        "physical usage wrong sample name",
			profileType: "memory:physical_usage:bytes:space:bytes",
			sampleName:  "physical_alloc",
			wantErr:     ErrBackendUnavailable,
		},
		{
			name:        "physical usage wrong sample unit",
			profileType: "memory:physical_usage:bytes:space:bytes",
			sampleUnit:  "count",
			wantErr:     ErrBackendUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var documents []json.RawMessage
			for i, value := range []int64{7, 11} {
				profile, err := window.BuildProfile(t.Context(), &types.AggregationWindow{
					ProfileType: tc.profileType,
					Aggregated: types.AggregatedProfile{
						TimeNanos:     1,
						DurationNanos: 100,
						Frames:        []types.ProfileFrame{{Name: "work"}},
						Stacks:        [][]uint32{{0}},
						Samples: []types.AggregatedSample{{
							UserStack: 1,
							Value:     value,
						}},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				if tc.legacy[i] {
					parts := strings.Split(tc.profileType, ":")
					if tc.differentPeriodUnit && i == 1 {
						parts[4] = "milliseconds"
					}
					profile.PeriodType = &googlev1.ValueType{
						Type: int64(len(profile.StringTable)),
						Unit: int64(len(profile.StringTable) + 1),
					}
					profile.StringTable = append(profile.StringTable, parts[3], parts[4])
					profile.Period = 10000000
				}
				if tc.emptyPeriod {
					profile.PeriodType = &googlev1.ValueType{}
				}
				declaredType := tc.profileType
				if i == 1 {
					if tc.declaredType != "" {
						declaredType = tc.declaredType
					}
					if tc.sampleName != "" {
						profile.StringTable[profile.SampleType[0].Type] = tc.sampleName
					}
					if tc.sampleUnit != "" {
						profile.StringTable[profile.SampleType[0].Unit] = tc.sampleUnit
					}
				}
				document, err := json.Marshal(map[string]any{
					"hostname":           "node-1",
					"region":             "test",
					"tracer_id":          "job-1",
					"uploaded_timestamp": "2026-10-08T00:00:00Z",
					"started_timestamp":  "2026-10-08T00:00:00Z",
					"tracer_type":        "profiling",
					"profile_data": profilingstore.ProfileData{
						ProfileType: declaredType,
						Profile:     profile,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				documents = append(documents, document)
			}
			store := newProfileQueryStore(
				t,
				2,
				false,
				documents...,
			)
			service, err := NewProfileQueryService(store)
			if err != nil {
				t.Fatal(err)
			}
			selector := tc.selector
			if selector == "" {
				selector = `{scope="host",id="job-1"}`
			}
			result, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				LabelSelector: selector,
				ProfileTypeID: tc.profileType,
			})
			if tc.wantErr != nil {
				matchesError := errors.Is(err, tc.wantErr)
				if !matchesError || result != nil {
					t.Errorf("result=%v, error=%v; want %v without partial flamegraph", result, err, tc.wantErr)
				}
				if errors.Is(err, ErrInvalidQuery) {
					t.Errorf("stored data error classified as invalid query: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.GetFlamegraph().GetTotal() != 18 {
				t.Errorf("flamegraph total=%d, want 18 without rescaling", result.GetFlamegraph().GetTotal())
			}
		})
	}
}

func TestSelectMergeStacktracesRejectsConflictingProfileTypes(t *testing.T) {
	const cpuType = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	const offCPUType = "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"
	for _, tc := range []struct {
		name        string
		profileType string
		selector    string
	}{
		{
			name:     "empty request type",
			selector: `{scope="host",id="job-1"}`,
		},
		{
			name:        "conflicting selector",
			profileType: cpuType,
			selector:    `{scope="host",id="job-1",__profile_type__="` + offCPUType + `"}`,
		},
		{
			name:        "conflicting repeated selector",
			profileType: cpuType,
			selector:    `{scope="host",id="job-1",__profile_type__="` + offCPUType + `",__profile_type__="` + cpuType + `"}`,
		},
		{
			name:        "empty selector type",
			profileType: cpuType,
			selector:    `{scope="host",id="job-1",__profile_type__=""}`,
		},
		{
			name:        "wildcard selector type",
			profileType: cpuType,
			selector:    `{scope="host",id="job-1",__profile_type__="*"}`,
		},
		{
			name:        "regex selector type",
			profileType: cpuType,
			selector:    `{scope="host",id="job-1",__profile_type__=~".*"}`,
		},
		{
			name:        "negative selector type",
			profileType: cpuType,
			selector:    `{scope="host",id="job-1",__profile_type__!="` + cpuType + `"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An uninitialized store also proves invalid types fail before a search.
			service, err := NewProfileQueryService(&profilingstore.Store{})
			if err != nil {
				t.Fatal(err)
			}
			result, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: tc.profileType,
				LabelSelector: tc.selector,
			})
			if !errors.Is(err, ErrInvalidQuery) || result != nil {
				t.Errorf("result=%v, error=%v; want invalid query without a search", result, err)
			}
		})
	}
	for i := range 5 {
		t.Run(fmt.Sprintf("empty component %d", i), func(t *testing.T) {
			parts := strings.Split(cpuType, ":")
			parts[i] = ""
			service, err := NewProfileQueryService(&profilingstore.Store{})
			if err != nil {
				t.Fatal(err)
			}
			result, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: strings.Join(parts, ":"),
				LabelSelector: `{scope="host",id="job-1"}`,
			})
			if !errors.Is(err, ErrInvalidQuery) || result != nil {
				t.Errorf("result=%v, error=%v; want invalid query for empty component %d", result, err, i)
			}
		})
	}
}

// Compare equal workloads; the former collect-then-merge strategy retained every
// decoded input profile until the query finished.
func BenchmarkProfileQueryMerge(b *testing.B) {
	for _, collect := range []bool{true, false} {
		name := "batches"
		if collect {
			name = "collect"
		}
		b.Run(name, func(b *testing.B) {
			store := newProfileQueryStore(b, 10001, false)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var merger pprof.ProfileMerge
				var documents []*profilingstore.Document
				err := store.Search(b.Context(), &profilingstore.Filter{Limit: 10001}, func(batch []*profilingstore.Document) error {
					if collect {
						documents = append(documents, batch...)
						return nil
					}
					for _, document := range batch {
						if err := merger.Merge(document.ProfileData.Profile); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
				for _, document := range documents {
					if err := merger.Merge(document.ProfileData.Profile); err != nil {
						b.Fatal(err)
					}
				}
				if merger.Profile() == nil {
					b.Fatal("merged profile is missing")
				}
			}
		})
	}
}

func TestSelectMergeStacktracesPhysicalUsageSelectsLatestIncludingZero(t *testing.T) {
	for _, latestValue := range []int64{0, 4096} {
		t.Run(fmt.Sprint(latestValue), func(t *testing.T) {
			document := func(observed, uploaded, value int64) json.RawMessage {
				return json.RawMessage(fmt.Sprintf(`{"hostname":"node-1","uploaded_timestamp":"2026-10-08T00:00:0%dZ","started_timestamp":"2026-10-08T00:00:0%dZ","tracer_type":"profiling","tracer_id":"job-1","profile_data":{"profile_type":"memory:physical_usage:bytes:space:bytes","profile":{"time_nanos":%d,"string_table":["","physical_usage","bytes","work"],"sample_type":[{"type":1,"unit":2}],"function":[{"id":1,"name":3}],"location":[{"id":1,"line":[{"function_id":1}]}],"sample":[{"location_id":[1],"value":[%d]}]}}}`, uploaded, observed, observed*1000000000, value))
			}
			// Delivery order differs from observation order. The latest zero must win.
			store := newProfileQueryStore(t, 3, false,
				document(1, 5, 8192), document(3, 3, latestValue), document(2, 4, 4096))
			service, err := NewProfileQueryService(store)
			if err != nil {
				t.Fatal(err)
			}

			response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				LabelSelector: `{scope="host",id="job-1"}`,
				ProfileTypeID: "memory:physical_usage:bytes:space:bytes",
			})
			if err != nil {
				t.Fatal(err)
			}

			if response.Flamegraph.Total != latestValue {
				t.Fatalf("total=%d, want latest %d", response.Flamegraph.Total, latestValue)
			}
		})
	}
}

func TestSelectMergeStacktracesPhysicalUsageRequiresTask(t *testing.T) {
	service := &ProfileQueryService{}
	for _, selector := range []string{`{scope="host",hostname="node-1"}`, `{scope="host",hostname="node-1",__profile_type__="memory:physical_usage:bytes:space:bytes"}`} {
		_, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
			LabelSelector: selector,
			ProfileTypeID: "memory:physical_usage:bytes:space:bytes",
		})
		if !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("error=%v", err)
		}
	}
}

func TestSelectMergeStacktracesRejectsInvalidScope(t *testing.T) {
	service := &ProfileQueryService{}
	for _, selector := range []string{
		`{id="job"}`,
		`{scope="other",id="job"}`,
		`{scope="host",scope="container",id="job"}`,
		`{scope="host",container_id="container",id="job"}`,
		`{scope="host",container_namespace="team-a",id="job"}`,
		`{scope="host",container_name="worker",id="job"}`,
		`{scope="host",container_hostname="worker-pod",id="job"}`,
		`{scope="host",container_type="normal",id="job"}`,
		`{scope="host",container_qos="burstable",id="job"}`,
		`{scope="container",hostname="node"}`,
	} {
		t.Run(selector, func(t *testing.T) {
			_, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				LabelSelector: selector,
				ProfileTypeID: "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
			})
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("error = %v, want invalid query before storage access", err)
			}
		})
	}
}

// equalMatcher builds an equality matcher, the only operator the profile query
// accepts.
func equalMatcher(label, value string) *labels.Matcher {
	return &labels.Matcher{
		Name:  label,
		Value: value,
		Type:  labels.MatchEqual,
	}
}

func TestProfileMatcherSetAppliesEverySupportedLabel(t *testing.T) {
	tests := []struct {
		name   string
		label  string
		value  string
		stored func(*profilingstore.Filter) string
	}{
		{
			name:   "id",
			label:  "id",
			value:  "tracer-1",
			stored: func(filter *profilingstore.Filter) string { return filter.ID },
		},
		{
			name:   "region",
			label:  "region",
			value:  "cn-beijing",
			stored: func(filter *profilingstore.Filter) string { return filter.Region },
		},
		{
			name:   "hostname",
			label:  "hostname",
			value:  "host-a",
			stored: func(filter *profilingstore.Filter) string { return filter.Hostname },
		},
		{
			name:   "container id",
			label:  "container_id",
			value:  "9f4c2f1a8b7d",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerID },
		},
		{
			name:   "container name",
			label:  "container_name",
			value:  "worker",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerName },
		},
		{
			name:   "container type",
			label:  "container_type",
			value:  "normal",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerType },
		},
		{
			name:   "container qos",
			label:  "container_qos",
			value:  "burstable",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerQoS },
		},
		{
			name:   "container namespace",
			label:  "container_namespace",
			value:  "team-a",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerNamespace },
		},
		{
			name:   "container hostname",
			label:  "container_hostname",
			value:  "container-a",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerHostname },
		},
		{
			name:   "profile type",
			label:  "__profile_type__",
			value:  "cpu:samples:cpu:nanoseconds:nanoseconds",
			stored: func(filter *profilingstore.Filter) string { return filter.ProfileType },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			filter := &profilingstore.Filter{}
			matcher := equalMatcher(test.label, test.value)

			if err := newProfileMatcherSet(filter).apply(matcher); err != nil {
				t.Fatalf("apply(%q) error = %v", test.label, err)
			}
			if got := test.stored(filter); got != test.value {
				t.Errorf("filter value after apply(%q) = %q, want %q", test.label, got, test.value)
			}
		})
	}
}

func TestProfileMatcherSetAcceptsRepeatedValues(t *testing.T) {
	filter := &profilingstore.Filter{}
	set := newProfileMatcherSet(filter)

	for i := 0; i < 3; i++ {
		if err := set.apply(equalMatcher("hostname", "host-a")); err != nil {
			t.Fatalf("apply() call %d error = %v, want repeated values to be accepted", i, err)
		}
	}
	if filter.Hostname != "host-a" {
		t.Errorf("filter.Hostname = %q, want %q", filter.Hostname, "host-a")
	}
}

func TestProfileMatcherSetRejectsConflictingValues(t *testing.T) {
	tests := []struct {
		name   string
		label  string
		stored func(*profilingstore.Filter) string
	}{
		{
			name:   "hostname",
			label:  "hostname",
			stored: func(filter *profilingstore.Filter) string { return filter.Hostname },
		},
		{
			name:   "id",
			label:  "id",
			stored: func(filter *profilingstore.Filter) string { return filter.ID },
		},
		{
			name:   "region",
			label:  "region",
			stored: func(filter *profilingstore.Filter) string { return filter.Region },
		},
		{
			name:   "container id",
			label:  "container_id",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerID },
		},
		{
			name:   "container name",
			label:  "container_name",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerName },
		},
		{
			name:   "container type",
			label:  "container_type",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerType },
		},
		{
			name:   "container qos",
			label:  "container_qos",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerQoS },
		},
		{
			name:   "container namespace",
			label:  "container_namespace",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerNamespace },
		},
		{
			name:   "container hostname",
			label:  "container_hostname",
			stored: func(filter *profilingstore.Filter) string { return filter.ContainerHostname },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			filter := &profilingstore.Filter{}
			set := newProfileMatcherSet(filter)

			if err := set.apply(equalMatcher(test.label, "host-a")); err != nil {
				t.Fatalf("apply(%q) error = %v", test.label, err)
			}

			err := set.apply(equalMatcher(test.label, "host-b"))
			if err == nil {
				t.Fatalf("apply(%q) error = nil, want conflicting values to be rejected", test.label)
			}
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("apply(%q) error = %v, want ErrInvalidQuery", test.label, err)
			}
			for _, value := range []string{"host-a", "host-b"} {
				if !strings.Contains(err.Error(), value) {
					t.Errorf("apply() error = %v, want it to mention %q", err, value)
				}
			}
			if got := test.stored(filter); got != "host-a" {
				t.Errorf("filter value = %q, want the first matcher value %q", got, "host-a")
			}
		})
	}
}

// The conflict must be reported for either matcher order, because the caller
// controls the order of the parsed selector.
func TestProfileMatcherSetConflictDoesNotDependOnOrder(t *testing.T) {
	for _, values := range [][2]string{{"host-a", "host-b"}, {"host-b", "host-a"}} {
		filter := &profilingstore.Filter{}
		set := newProfileMatcherSet(filter)

		if err := set.apply(equalMatcher("hostname", values[0])); err != nil {
			t.Fatalf("apply(%q) error = %v", values[0], err)
		}

		err := set.apply(equalMatcher("hostname", values[1]))
		if !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("apply(%q) after %q error = %v, want ErrInvalidQuery", values[1], values[0], err)
		}
		if filter.Hostname != values[0] {
			t.Errorf("filter.Hostname = %q, want the first matcher value %q", filter.Hostname, values[0])
		}
	}
}

func TestProfileMatcherSetRejectsUnsupportedOperator(t *testing.T) {
	filter := &profilingstore.Filter{}
	matcher := &labels.Matcher{
		Name:  "hostname",
		Value: "host-.*",
		Type:  labels.MatchRegexp,
	}

	err := newProfileMatcherSet(filter).apply(matcher)
	if !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("apply() error = %v, want ErrInvalidQuery", err)
	}
	if !strings.Contains(err.Error(), "only supports equality") {
		t.Errorf("apply() error = %v, want an equality-only error", err)
	}
	if filter.Hostname != "" {
		t.Errorf("filter.Hostname = %q, want the filter to stay empty", filter.Hostname)
	}
}

func TestProfileMatcherSetRejectsUnknownLabel(t *testing.T) {
	filter := &profilingstore.Filter{}

	err := newProfileMatcherSet(filter).apply(equalMatcher("unknown", "x"))
	if !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("apply() error = %v, want ErrInvalidQuery", err)
	}
	if !strings.Contains(err.Error(), "unknown") {
		t.Errorf("apply() error = %v, want it to mention the rejected label", err)
	}
}

// newQueryServiceWithoutStorage builds a query service whose storage is never
// reached: request validation rejects the conflicting selector before the store
// is queried, so these tests need no Elasticsearch.
func newQueryServiceWithoutStorage(t *testing.T) *ProfileQueryService {
	t.Helper()

	service, err := NewProfileQueryService(&profilingstore.Store{})
	if err != nil {
		t.Fatalf("NewProfileQueryService() error = %v", err)
	}
	return service
}

func TestSelectMergeStacktracesRejectsConflictingMatchers(t *testing.T) {
	service := newQueryServiceWithoutStorage(t)

	_, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID: "cpu:samples:cpu:nanoseconds:nanoseconds",
		LabelSelector: `{hostname="host-a",hostname="host-b"}`,
		Start:         1_000,
		End:           2_000,
	})
	if !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("SelectMergeStacktraces() error = %v, want ErrInvalidQuery", err)
	}
	for _, value := range []string{"host-a", "host-b"} {
		if !strings.Contains(err.Error(), value) {
			t.Errorf("SelectMergeStacktraces() error = %v, want it to mention %q", err, value)
		}
	}
}

func TestResolveProfileMatchersAcceptsRepeatedValues(t *testing.T) {
	filter := &profilingstore.Filter{}
	matchers, err := parser.ParseMetricSelector(`{scope="host",hostname="host-a",hostname="host-a"}`)
	if err != nil {
		t.Fatalf("ParseMetricSelector() error = %v", err)
	}

	if err := resolveProfileMatchers(filter, matchers, "cpu:samples:cpu:nanoseconds:nanoseconds"); err != nil {
		t.Fatalf("resolveProfileMatchers() error = %v, want repeated values to be accepted", err)
	}
	if filter.Hostname != "host-a" {
		t.Errorf("Hostname = %q, want %q", filter.Hostname, "host-a")
	}
	if filter.Scope != observation.ScopeTypeHost {
		t.Errorf("Scope = %v, want %v", filter.Scope, observation.ScopeTypeHost)
	}
}

// A wildcard value means "all values" and only drops its own restriction, so
// it must not turn a later matcher for the same label into a conflict.
func TestResolveProfileMatchersSkipsWildcardValue(t *testing.T) {
	filter := &profilingstore.Filter{}
	matchers, err := parser.ParseMetricSelector(`{scope="host",hostname="*",hostname="host-b"}`)
	if err != nil {
		t.Fatalf("ParseMetricSelector() error = %v", err)
	}

	if err := resolveProfileMatchers(filter, matchers, "cpu:samples:cpu:nanoseconds:nanoseconds"); err != nil {
		t.Fatalf("resolveProfileMatchers() error = %v, want the wildcard matcher to be skipped", err)
	}
	if filter.Hostname != "host-b" {
		t.Errorf("Hostname = %q, want %q", filter.Hostname, "host-b")
	}
}

// Non-equality operators must be rejected even when the value happens to be
// the wildcard "*", which the wildcard skip would otherwise swallow.
func TestResolveProfileMatchersRejectsNonEqualityMatcher(t *testing.T) {
	for _, selector := range []string{
		`{scope="host",hostname!="*"}`,
		`{scope="host",hostname=~"host-.*"}`,
	} {
		t.Run(selector, func(t *testing.T) {
			filter := &profilingstore.Filter{}
			matchers, err := parser.ParseMetricSelector(selector)
			if err != nil {
				t.Fatalf("ParseMetricSelector() error = %v", err)
			}

			err = resolveProfileMatchers(filter, matchers, "cpu:samples:cpu:nanoseconds:nanoseconds")
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("resolveProfileMatchers() error = %v, want ErrInvalidQuery", err)
			}
			if !strings.Contains(err.Error(), "only supports equality") {
				t.Errorf("resolveProfileMatchers() error = %v, want an equality-only error", err)
			}
		})
	}
}

// LabelValues feeds the same single-value aggregation filter, so a conflicting
// selector must be rejected there as well.
func TestLabelValuesRejectsConflictingMatchers(t *testing.T) {
	service := newQueryServiceWithoutStorage(t)

	_, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
		Name: "hostname",
		Matchers: []string{
			`{__profile_type__="cpu:samples:cpu:nanoseconds:nanoseconds",hostname="host-a",hostname="host-b"}`,
		},
		Start: 1_000,
		End:   2_000,
	})
	if !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("LabelValues() error = %v, want ErrInvalidQuery", err)
	}
	if !strings.Contains(err.Error(), "hostname") {
		t.Errorf("LabelValues() error = %v, want it to mention the conflicting label", err)
	}
}

func TestLabelNamesIncludesPublicMetadata(t *testing.T) {
	service := newQueryServiceWithoutStorage(t)
	response, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{})
	if err != nil {
		t.Fatal(err)
	}

	for _, field := range []string{
		"region", "hostname", "container_id", "container_name",
		"container_hostname", "container_namespace", "container_type", "container_qos",
	} {
		if !slices.Contains(response.Names, field) {
			t.Errorf("label names = %v, missing public metadata %q", response.Names, field)
		}
	}
}

func TestLabelValuesRejectsHostScopeWithContainerMetadata(t *testing.T) {
	service := newQueryServiceWithoutStorage(t)
	for _, field := range []string{
		"container_id", "container_name", "container_hostname",
		"container_namespace", "container_type", "container_qos",
	} {
		t.Run(field, func(t *testing.T) {
			_, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
				Name: "hostname",
				Matchers: []string{
					fmt.Sprintf(`{__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds",scope="host",%s="worker"}`, field),
				},
			})
			if !errors.Is(err, ErrInvalidQuery) || !strings.Contains(err.Error(), "host scope") {
				t.Fatalf("LabelValues() error = %v, want host scope conflict before storage access", err)
			}
		})
	}
}

func TestSelectMergeStacktracesIRQRoots(t *testing.T) {
	for _, tc := range []struct {
		name, profileType, selector            string
		existingRoots, missingContext          bool
		details, existingGroups, distinct      bool
		splitSources, zeroSourcePID            bool
		missingComm, missingPID, missingVector bool
		vector, irqType                        string
		function                               string
		wantDepth                              int
		wantRoots                              map[string]int64
		wantGroups                             map[string]int64
	}{
		{
			name:      "current labels",
			wantRoots: map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
		},
		{
			name:          "preserve raw category names",
			existingRoots: true,
			wantDepth:     4,
			wantRoots:     map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
		},
		{
			name:           "missing classification preserves raw category names",
			missingContext: true,
			existingRoots:  true,
			wantRoots:      map[string]int64{"source": 7, "victim": 11},
		},
		{
			name:      "source filter",
			selector:  `,irq_context="source"`,
			wantRoots: map[string]int64{"[irq_context=source]": 7},
		},
		{
			name:           "missing classification",
			missingContext: true,
			wantRoots:      map[string]int64{"work": 18},
		},
		{
			name:        "other profile type",
			profileType: profiling.ProfileTypeCpuSample,
			wantRoots:   map[string]int64{"work": 18},
		},
		{
			name:       "current detail labels",
			details:    true,
			wantRoots:  map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:          "preserve raw category names below details",
			details:       true,
			existingRoots: true,
			wantDepth:     5,
			wantRoots:     map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups:    map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:           "preserve raw category and detail names",
			details:        true,
			existingRoots:  true,
			existingGroups: true,
			wantDepth:      6,
			wantRoots:      map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups:     map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:           "preserve raw detail names",
			details:        true,
			existingGroups: true,
			wantDepth:      5,
			wantRoots:      map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups:     map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:       "source function matches category",
			details:    true,
			function:   "[irq_context=source]",
			selector:   `,irq_context="source"`,
			wantRoots:  map[string]int64{"[irq_context=source]": 7},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7},
		},
		{
			name:       "source function matches detail",
			details:    true,
			function:   "[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]",
			selector:   `,irq_context="source"`,
			wantRoots:  map[string]int64{"[irq_context=source]": 7},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7},
		},
		{
			name:       "victim function matches category",
			details:    true,
			function:   "[irq_context=victim]",
			selector:   `,irq_context="victim"`,
			wantRoots:  map[string]int64{"[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:       "victim function matches detail",
			details:    true,
			function:   "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]",
			selector:   `,irq_context="victim"`,
			wantRoots:  map[string]int64{"[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:       "different victim PIDs retain separate stacks",
			details:    true,
			distinct:   true,
			wantRoots:  map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 24},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11, "[irq_context=victim,comm=worker,pid=33,irq_vector=NET_RX]": 13},
		},
		{
			name:         "different source PIDs retain separate stacks",
			details:      true,
			splitSources: true,
			wantRoots:    map[string]int64{"[irq_context=source]": 56, "[irq_context=victim]": 11},
			wantGroups:   map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7, "[irq_context=source,comm=other,pid=33,irq_vector=NET_RX]": 13, "[irq_context=source,comm=raiser,pid=44,irq_vector=TIMER]": 17, "[irq_context=source,comm=raiser,pid=55,irq_vector=NET_RX]": 19, "[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:       "detail source filter",
			details:    true,
			selector:   `,irq_context="source"`,
			wantRoots:  map[string]int64{"[irq_context=source]": 7},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]": 7},
		},
		{
			name:       "detail victim filter",
			details:    true,
			selector:   `,irq_context="victim"`,
			wantRoots:  map[string]int64{"[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]": 11},
		},
		{
			name:       "first unknown softirq vector",
			details:    true,
			vector:     "10",
			wantRoots:  map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=10]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=10]": 11},
		},
		{
			name:       "unknown softirq vector",
			details:    true,
			vector:     "99",
			wantRoots:  map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=99]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=99]": 11},
		},
		{
			name:       "other IRQ type preserves vector",
			details:    true,
			irqType:    "hardirq",
			wantRoots:  map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
			wantGroups: map[string]int64{"[irq_context=source,comm=raiser,pid=11,irq_vector=3]": 7, "[irq_context=victim,comm=worker,pid=22,irq_vector=3]": 11},
		},
		{
			name:        "missing comm retains classification",
			details:     true,
			missingComm: true,
			wantRoots:   map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
		},
		{
			name:          "missing vector retains classification",
			details:       true,
			missingVector: true,
			wantRoots:     map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
		},
		{
			name:         "source PID filter",
			details:      true,
			splitSources: true,
			selector:     `,irq_context="source",pid="55"`,
			wantRoots:    map[string]int64{"[irq_context=source]": 19},
			wantGroups:   map[string]int64{"[irq_context=source,comm=raiser,pid=55,irq_vector=NET_RX]": 19},
		},
		{
			name:          "zero source PID is present",
			details:       true,
			zeroSourcePID: true,
			selector:      `,irq_context="source",pid="0"`,
			wantRoots:     map[string]int64{"[irq_context=source]": 7},
			wantGroups:    map[string]int64{"[irq_context=source,comm=raiser,pid=0,irq_vector=NET_RX]": 7},
		},
		{
			name:       "missing PID retains both categories",
			details:    true,
			missingPID: true,
			wantRoots:  map[string]int64{"[irq_context=source]": 7, "[irq_context=victim]": 11},
		},
		{
			name:        "other profile ignores detail labels",
			details:     true,
			profileType: profiling.ProfileTypeCpuSample,
			wantRoots:   map[string]int64{"[comm=raiser,pid=11]": 7, "[comm=worker,pid=22]": 11},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profileType := tc.profileType
			if profileType == "" {
				profileType = profiling.ProfileTypeIRQTracingSample
			}
			function := tc.function
			if function == "" {
				function = "work"
			}
			aggregated := types.AggregatedProfile{
				Frames: []types.ProfileFrame{{Name: function}, {Name: "source"}, {Name: "victim"}},
				Stacks: [][]uint32{{0}, {0}},
				Samples: []types.AggregatedSample{
					{UserStack: 1, Value: 7},
					{UserStack: 2, Value: 11},
				},
			}
			if tc.existingRoots {
				aggregated.Stacks = [][]uint32{{1, 0}, {2, 0}}
			}
			if tc.existingGroups {
				aggregated.Frames = append(aggregated.Frames, types.ProfileFrame{Name: "source[comm=raiser,pid=11,irq_vector=NET_RX]"}, types.ProfileFrame{Name: "victim[comm=worker,pid=22,irq_vector=NET_RX]"})
				aggregated.Stacks = [][]uint32{{3, 0}, {4, 0}}
				if tc.existingRoots {
					aggregated.Stacks = [][]uint32{{1, 3, 0}, {2, 4, 0}}
				}
			}
			roles := []string{"source", "victim"}
			if tc.distinct {
				roles = append(roles, "victim")
				aggregated.Stacks = append(aggregated.Stacks, []uint32{0})
				aggregated.Samples = append(aggregated.Samples, types.AggregatedSample{UserStack: 3, Value: 13})
			}
			if tc.splitSources {
				for _, weight := range []int64{13, 17, 19} {
					roles = append(roles, "source")
					aggregated.Stacks = append(aggregated.Stacks, []uint32{0})
					aggregated.Samples = append(aggregated.Samples, types.AggregatedSample{UserStack: uint32(len(roles)), Value: weight})
				}
			}
			if !tc.missingContext {
				for i, role := range roles {
					labels := []types.ProfileLabel{types.ProfileStringLabel(types.ProfileLabelIRQContext, role)}
					if tc.details {
						comm := "worker"
						if role == "source" {
							comm = "raiser"
						}
						if tc.splitSources && i == 2 {
							comm = "other"
						}
						if !tc.missingComm {
							labels = append(labels, types.ProfileStringLabel(types.ProfileLabelComm, comm))
						}
						if !tc.missingPID {
							pid := uint32(11 * (i + 1))
							if tc.zeroSourcePID && role == "source" {
								pid = 0
							}
							labels = append(labels, types.ProfilePIDLabel(pid))
						}
						if !tc.missingVector {
							vector, irqType := tc.vector, tc.irqType
							if vector == "" {
								vector = "3"
							}
							if tc.splitSources && i == 3 {
								vector = "1"
							}
							if irqType == "" {
								irqType = "softirq"
							}
							labels = append(labels, types.ProfileStringLabel(types.ProfileLabelIRQVector, vector), types.ProfileStringLabel(types.ProfileLabelIRQType, irqType))
						}
					}
					labels, err := types.NormalizeLabels(labels)
					if err != nil {
						t.Fatal(err)
					}
					aggregated.LabelSets = append(aggregated.LabelSets, labels)
					aggregated.Samples[i].LabelSet = uint32(i + 1)
				}
			}
			profile, err := window.BuildProfile(t.Context(), &types.AggregationWindow{
				ProfileType: profileType,
				Aggregated:  aggregated,
			})
			if err != nil {
				t.Fatal(err)
			}
			document, err := json.Marshal(map[string]any{
				"hostname": "node-1", "region": "test", "tracer_id": "job-1",
				"uploaded_timestamp": "2026-10-08T00:00:00Z", "started_timestamp": "2026-10-08T00:00:00Z",
				"tracer_type":  "profiling",
				"profile_data": profilingstore.ProfileData{ProfileType: profileType, Profile: profile},
			})
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewProfileQueryService(newProfileQueryStore(t, 1, false, document))
			if err != nil {
				t.Fatal(err)
			}
			response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: `{scope="host",id="job-1"` + tc.selector + `}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			graph := response.Flamegraph
			if len(graph.Levels) < 2 {
				t.Fatalf("flame graph has %d levels, want sample roots", len(graph.Levels))
			}
			roots := make(map[string]int64)
			for i := 0; i < len(graph.Levels[1].Values); i += 4 {
				values := graph.Levels[1].Values[i:]
				roots[graph.Names[values[3]]] += values[1]
			}
			if len(roots) != len(tc.wantRoots) {
				t.Fatalf("roots=%v, want %v", roots, tc.wantRoots)
			}
			var total int64
			for root, weight := range tc.wantRoots {
				if roots[root] != weight {
					t.Errorf("root %q weight=%d, want %d", root, roots[root], weight)
				}
				total += weight
			}
			if graph.Total != total {
				t.Errorf("total=%d, want %d", graph.Total, total)
			}
			wantDepth := 3
			if len(tc.wantGroups) > 0 {
				wantDepth = 4
			}
			if _, flat := tc.wantRoots["work"]; flat {
				wantDepth = 2
			}
			if tc.wantDepth != 0 {
				wantDepth = tc.wantDepth
			}
			if len(graph.Levels) != wantDepth {
				t.Fatalf("flame graph depth=%d, want %d", len(graph.Levels), wantDepth)
			}
			if len(tc.wantGroups) > 0 {
				groups := make(map[string]int64)
				values := graph.Levels[2].Values
				for i := 0; i < len(values); i += 4 {
					groups[graph.Names[values[i+3]]] += values[i+1]
				}
				if len(groups) != len(tc.wantGroups) || len(values) != 4*len(tc.wantGroups) {
					t.Fatalf("groups=%v, want %v", groups, tc.wantGroups)
				}
				for group, weight := range tc.wantGroups {
					if groups[group] != weight {
						t.Errorf("group %q weight=%d, want %d", group, groups[group], weight)
					}
				}
			}
			var leafWeight, leafSelfWeight int64
			leaf := graph.Levels[len(graph.Levels)-1].Values
			for i := 0; i < len(leaf); i += 4 {
				if name := graph.Names[leaf[i+3]]; name != function {
					t.Errorf("leaf=%q, want original function %q", name, function)
				}
				leafWeight += leaf[i+1]
				leafSelfWeight += leaf[i+2]
			}
			if leafWeight != total {
				t.Errorf("leaf weight=%d, want %d", leafWeight, total)
			}
			if leafSelfWeight != total {
				t.Errorf("leaf self weight=%d, want %d", leafSelfWeight, total)
			}
		})
	}
}

func TestSelectMergeStacktracesCPUGroups(t *testing.T) {
	for _, tc := range []struct {
		name        string
		profileType string
		filter      string
		numericPID  bool
		labelSets   [][]types.ProfileLabel
		want        map[string]int64
	}{
		{
			name:        "oncpu and Java share the same profile type",
			profileType: profiling.ProfileTypeCpuSample,
			labelSets: [][]types.ProfileLabel{
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker"), types.ProfileCPULabel(2), types.ProfilePIDLabel(123)},
				{types.ProfileStringLabel(types.ProfileLabelComm, "java"), types.ProfileStringLabel(types.ProfileLabelJavaEntry, "com.example.Main"), types.ProfilePIDLabel(456)},
				{types.ProfilePIDLabel(789)},
			},
			want: map[string]int64{"[comm=worker,pid=123]": 1, "[comm=java,pid=456,java_entry=com.example.Main]": 2, "work": 3},
		},
		{
			name:        "Java samples retain all entries in the grouping",
			profileType: profiling.ProfileTypeCpuSample,
			labelSets: [][]types.ProfileLabel{
				{types.ProfileStringLabel(types.ProfileLabelComm, "java"), types.ProfileStringLabel(types.ProfileLabelJavaEntry, "com.example.One"), types.ProfileStringLabel(types.ProfileLabelJavaEntry, "com.example.Two"), types.ProfilePIDLabel(456)},
				{types.ProfileStringLabel(types.ProfileLabelComm, "java"), types.ProfileStringLabel(types.ProfileLabelJavaEntry, "com.example.Two"), types.ProfilePIDLabel(456)},
			},
			want: map[string]int64{
				"[comm=java,pid=456,java_entry=com.example.One,java_entry=com.example.Two]": 1,
				"[comm=java,pid=456,java_entry=com.example.Two]":                            2,
			},
		},
		{
			name:        "offcpu reasons split identical stacks",
			profileType: profiling.ProfileTypeOffCpuSample,
			labelSets: [][]types.ProfileLabel{
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker"), types.ProfileStringLabel(types.ProfileLabelOffCPUReason, "blocked"), types.ProfilePIDLabel(123)},
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker"), types.ProfileStringLabel(types.ProfileLabelOffCPUReason, "runqueue"), types.ProfilePIDLabel(123)},
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker"), types.ProfilePIDLabel(123)},
			},
			want: map[string]int64{"[comm=worker,pid=123,offcpu_reason=blocked]": 1, "[comm=worker,pid=123,offcpu_reason=runqueue]": 2, "[comm=worker,pid=123]": 3},
		},
		{
			name:        "legacy numeric PID grouping",
			profileType: profiling.ProfileTypeCpuSample,
			numericPID:  true,
			labelSets: [][]types.ProfileLabel{
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker,main"), types.ProfilePIDLabel(123)},
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker,main"), types.ProfilePIDLabel(456)},
			},
			want: map[string]int64{`[comm="worker,main",pid=123]`: 1, `[comm="worker,main",pid=456]`: 2},
		},
		{
			name:        "legacy numeric PID filtered before grouping",
			profileType: profiling.ProfileTypeCpuSample,
			filter:      `,pid="456"`,
			numericPID:  true,
			labelSets: [][]types.ProfileLabel{
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker"), types.ProfilePIDLabel(123)},
				{types.ProfileStringLabel(types.ProfileLabelComm, "worker"), types.ProfilePIDLabel(456)},
			},
			want: map[string]int64{"[comm=worker,pid=456]": 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			samples := make([]types.AggregatedSample, len(tc.labelSets))
			for i := range samples {
				samples[i] = types.AggregatedSample{UserStack: 1, LabelSet: uint32(i + 1), Value: int64(i + 1)}
			}
			profile, err := window.BuildProfile(t.Context(), &types.AggregationWindow{
				ProfileType: tc.profileType,
				Aggregated: types.AggregatedProfile{
					TimeNanos: 1,
					Frames:    []types.ProfileFrame{{Name: "work"}},
					Stacks:    [][]uint32{{0}},
					LabelSets: tc.labelSets,
					Samples:   samples,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.numericPID {
				for _, sample := range profile.Sample {
					for _, label := range sample.Label {
						if profile.StringTable[label.Key] == types.ProfileLabelPID {
							pid, err := strconv.ParseInt(profile.StringTable[label.Str], 10, 64)
							if err != nil {
								t.Fatal(err)
							}
							label.Str = 0
							label.Num = pid
						}
					}
				}
			}
			var document profilingstore.Document
			if err := json.Unmarshal(labelQueryDocument(t, tc.profileType, 1), &document); err != nil {
				t.Fatal(err)
			}
			document.ProfileData.Profile = profile
			raw, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewProfileQueryService(newProfileQueryStore(t, 1, false, raw))
			if err != nil {
				t.Fatal(err)
			}
			response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: tc.profileType,
				LabelSelector: `{scope="host",id="job-1"` + tc.filter + `}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			graph := response.Flamegraph
			if len(graph.Levels) != 3 || graph.Names[graph.Levels[0].Values[3]] != "total" {
				t.Fatalf("unexpected CPU flame graph: %+v", graph)
			}
			roots := make(map[string]int64)
			values := graph.Levels[1].Values
			for i := 0; i < len(values); i += 4 {
				roots[graph.Names[values[i+3]]] += values[i+1]
			}
			if !maps.Equal(roots, tc.want) {
				t.Fatalf("CPU groups = %v, want %v", roots, tc.want)
			}
			var total int64
			for _, weight := range tc.want {
				total += weight
			}
			leafWeight := roots["work"]
			values = graph.Levels[2].Values
			for i := 0; i < len(values); i += 4 {
				if name := graph.Names[values[i+3]]; name != "work" {
					t.Fatalf("leaf = %q, want work", name)
				}
				leafWeight += values[i+2]
			}
			if graph.Total != total || leafWeight != total {
				t.Fatalf("graph total=%d leaf total=%d, want %d", graph.Total, leafWeight, total)
			}
		})
	}
}

func TestSelectMergeStacktracesDloadScopes(t *testing.T) {
	const profileType = profiling.ProfileTypeDloadSample
	const selector = `{scope="container",container_id="container-1",id="job-1"`
	const containerGroup = "[stack_scope=container,container=redis-cache-0]"
	const hostGroup = "[stack_scope=host]"
	for _, tc := range []struct {
		name          string
		filter        string
		storedLabel   string
		containerRoot string
		kernelOnly    bool
		processLabels bool
		wantGroups    map[string]int64
		wantError     error
		wantRoots     map[string]int64
	}{
		{
			name:      "both scopes",
			wantRoots: map[string]int64{containerGroup: 3, hostGroup: 5},
		},
		{
			name:      "container",
			filter:    `,stack_scope="container"`,
			wantRoots: map[string]int64{containerGroup: 3},
		},
		{
			name:      "host within container profile",
			filter:    `,stack_scope="host"`,
			wantRoots: map[string]int64{hostGroup: 5},
		},
		{
			name:      "both scopes by regexp",
			filter:    `,stack_scope=~"container|host"`,
			wantRoots: map[string]int64{containerGroup: 3, hostGroup: 5},
		},
		{
			name:          "all process groups and partial metadata",
			processLabels: true,
			wantRoots:     map[string]int64{containerGroup: 28, hostGroup: 5},
			wantGroups: map[string]int64{
				"[comm=writer,pid=20]": 8, "[comm=writer,pid=30]": 2,
				"[comm=reader,pid=20]": 4, "[pid=20]": 6, "[comm=reader]": 12, "work_[k]": 1,
			},
		},
		{
			name:          "task name across processes and scopes",
			processLabels: true,
			filter:        `,comm="writer"`,
			wantRoots:     map[string]int64{containerGroup: 5, hostGroup: 5},
			wantGroups:    map[string]int64{"[comm=writer,pid=20]": 8, "[comm=writer,pid=30]": 2},
		},
		{
			name:          "process across thread names and scopes",
			processLabels: true,
			filter:        `,pid="20"`,
			wantRoots:     map[string]int64{containerGroup: 13, hostGroup: 5},
			wantGroups:    map[string]int64{"[comm=writer,pid=20]": 8, "[comm=reader,pid=20]": 4, "[pid=20]": 6},
		},
		{
			name:          "task name and process within container stacks",
			processLabels: true,
			filter:        `,stack_scope="container",comm=~"writ.*",pid="20"`,
			wantRoots:     map[string]int64{containerGroup: 3},
			wantGroups:    map[string]int64{"[comm=writer,pid=20]": 3},
		},
		{
			name:   "historical scope-only profile by process",
			filter: `,pid="20"`,
		},
		{
			name:   "unknown scope",
			filter: `,stack_scope="other"`,
		},
		{
			name:        "unsupported sample label filter",
			filter:      `,dload_scope="host"`,
			storedLabel: "dload_scope",
			wantError:   ErrInvalidQuery,
		},
		{
			name:        "profile without stack_scope retains original roots",
			storedLabel: "dload_scope",
			wantRoots:   map[string]int64{"redis-cache-0": 3, "host": 5},
		},
		{
			name:          "container named host",
			containerRoot: "host (container)",
			wantRoots:     map[string]int64{"[stack_scope=container,container=host (container)]": 3, hostGroup: 5},
		},
		{
			name:          "container name with delimiters",
			containerRoot: "worker,blue",
			wantRoots:     map[string]int64{`[stack_scope=container,container="worker,blue"]`: 3, hostGroup: 5},
		},
		{
			name:       "raw kernel root stays untouched",
			kernelOnly: true,
			wantRoots:  map[string]int64{"work_[k]": 3, hostGroup: 5},
		},
		{
			name:        "historical profile by new label",
			filter:      `,stack_scope="host"`,
			storedLabel: "dload_scope",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: selector + tc.filter + `}`,
			}
			if tc.wantError != nil {
				_, err := (&ProfileQueryService{}).SelectMergeStacktraces(t.Context(), request)
				if !errors.Is(err, tc.wantError) {
					t.Fatalf("query error = %v, want %v", err, tc.wantError)
				}
				return
			}
			labelName := tc.storedLabel
			if labelName == "" {
				labelName = types.ProfileLabelStackScope
			}

			containerRoot := tc.containerRoot
			if containerRoot == "" {
				containerRoot = "redis-cache-0"
			}
			userStack := uint32(1)
			if tc.kernelOnly {
				userStack = 0
			}
			w := &types.AggregationWindow{
				ProfileType: profileType,
				Aggregated: types.AggregatedProfile{
					TimeNanos: 1,
					Frames:    []types.ProfileFrame{{Name: containerRoot}, {Name: "host"}, {Name: "work"}},
					Stacks:    [][]uint32{{0}, {1}, {2}},
					LabelSets: [][]types.ProfileLabel{
						{types.ProfileStringLabel(labelName, "container")},
						{types.ProfileStringLabel(labelName, "host")},
					},
					Samples: []types.AggregatedSample{
						{
							UserStack:   userStack,
							KernelStack: 3,
							LabelSet:    1,
							Value:       3,
						},
						{
							UserStack:   2,
							KernelStack: 3,
							LabelSet:    2,
							Value:       5,
						},
					},
				},
			}
			if tc.processLabels {
				a := &w.Aggregated
				writer := types.ProfileStringLabel(types.ProfileLabelComm, "writer")
				reader := types.ProfileStringLabel(types.ProfileLabelComm, "reader")
				pid := types.ProfilePIDLabel(20)
				for i, labels := range a.LabelSets {
					a.LabelSets[i] = append([]types.ProfileLabel{writer, pid}, labels...)
				}
				for _, task := range []struct {
					labels []types.ProfileLabel
					weight int64
				}{
					{[]types.ProfileLabel{writer, types.ProfilePIDLabel(30)}, 2},
					{[]types.ProfileLabel{reader, pid}, 4},
					{[]types.ProfileLabel{pid}, 6},
					{[]types.ProfileLabel{reader}, 12},
					{nil, 1},
				} {
					a.LabelSets = append(a.LabelSets, append(task.labels, types.ProfileStringLabel(labelName, "container")))
					a.Samples = append(a.Samples, types.AggregatedSample{
						UserStack: 1, KernelStack: 3, LabelSet: uint32(len(a.LabelSets)), Value: task.weight,
					})
				}
			}
			profile, err := window.BuildProfile(t.Context(), w)
			if err != nil {
				t.Fatal(err)
			}
			document, err := json.Marshal(map[string]any{
				"hostname":           "node-1",
				"region":             "test",
				"tracer_id":          "job-1",
				"container_id":       "container-1",
				"uploaded_timestamp": "2026-10-08T00:00:00Z",
				"started_timestamp":  "2026-10-08T00:00:00Z",
				"tracer_type":        "profiling",
				"profile_data": profilingstore.ProfileData{
					ProfileType: profileType,
					Profile:     profile,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			service, err := NewProfileQueryService(newProfileQueryStore(t, 1, false, document))
			if err != nil {
				t.Fatal(err)
			}
			response, err := service.SelectMergeStacktraces(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			graph := response.Flamegraph
			wantDepth := 3
			if tc.processLabels {
				wantDepth = 4
			}
			if len(tc.wantRoots) > 0 && len(graph.Levels) != wantDepth {
				t.Fatalf("Dload graph depth = %d, want %d", len(graph.Levels), wantDepth)
			}
			roots := make(map[string]int64)
			if len(graph.Levels) > 1 {
				values := graph.Levels[1].Values
				for i := 0; i < len(values); i += 4 {
					roots[graph.Names[values[i+3]]] += values[i+1]
				}
			}
			if len(roots) != len(tc.wantRoots) {
				t.Fatalf("roots=%v, want %v", roots, tc.wantRoots)
			}
			var total int64
			for root, weight := range tc.wantRoots {
				if roots[root] != weight {
					t.Errorf("root %q weight=%d, want %d", root, roots[root], weight)
				}
				total += weight
			}
			if graph.Total != total {
				t.Errorf("total=%d, want %d", graph.Total, total)
			}
			if tc.processLabels {
				groups := make(map[string]int64)
				values := graph.Levels[2].Values
				for i := 0; i < len(values); i += 4 {
					groups[graph.Names[values[i+3]]] += values[i+1]
				}
				if !maps.Equal(groups, tc.wantGroups) {
					t.Errorf("process groups = %v, want %v", groups, tc.wantGroups)
				}
			}
			if len(graph.Levels) > 2 {
				values := graph.Levels[wantDepth-1].Values
				for i := 0; i < len(values); i += 4 {
					if name := graph.Names[values[i+3]]; name != "work_[k]" {
						t.Errorf("kernel frame = %q, want work_[k]", name)
					}
				}
			}
			if tc.filter == "" {
				matchers := []string{selector + `,__profile_type__="` + profileType + `"}`}
				names, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{Matchers: matchers})
				if err != nil || slices.Contains(names.GetNames(), "dload_scope") ||
					slices.Contains(names.GetNames(), types.ProfileLabelStackScope) != (tc.storedLabel == "") ||
					slices.Contains(names.GetNames(), types.ProfileLabelComm) != tc.processLabels ||
					slices.Contains(names.GetNames(), types.ProfileLabelPID) != tc.processLabels {
					t.Fatalf("scope label discovery: names=%v error=%v", names, err)
				}
				if tc.storedLabel != "" {
					return
				}
				values, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
					Name:     types.ProfileLabelStackScope,
					Matchers: matchers,
				})
				if err != nil || !slices.Equal(values.GetNames(), []string{"container", "host"}) {
					t.Fatalf("scope value discovery: values=%v error=%v", values, err)
				}
			}
		})
	}

	t.Run("an untyped selector cannot match dload_scope", func(t *testing.T) {
		var document profilingstore.Document
		if err := json.Unmarshal(labelQueryDocument(t, profileType, 1), &document); err != nil {
			t.Fatal(err)
		}
		document.ContainerID = "container-1"
		profile := document.ProfileData.Profile
		index := int64(len(profile.StringTable))
		profile.StringTable = append(profile.StringTable, types.ProfileLabelStackScope, "dload_scope", "host")
		profile.Sample[0].Label = []*googlev1.Label{{Key: index, Str: index + 2}, {Key: index + 1, Str: index + 2}}
		raw, err := json.Marshal(&document)
		if err != nil {
			t.Fatal(err)
		}
		service, err := NewProfileQueryService(newProfileQueryStore(t, 1, false, raw))
		if err != nil {
			t.Fatal(err)
		}
		for matcher, want := range map[string]bool{`stack_scope="host"`: true, `dload_scope="host"`: false, `dload_scope=~"host|container"`: false} {
			names, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{Matchers: []string{selector + "," + matcher + "}"}})
			if err != nil || slices.Contains(names.GetNames(), types.ProfileLabelStackScope) != want {
				t.Errorf("untyped selector %s: names=%v, error=%v, want stack_scope: %v", matcher, names, err, want)
			}
		}
	})
}

func labelQueryDocument(t testing.TB, profileType string, observed int64) json.RawMessage {
	t.Helper()
	profile := &googlev1.Profile{
		TimeNanos:   observed,
		StringTable: []string{"", "cpu", "nanoseconds", "work", "pid", "123", "456", "789", "comm", "worker", "all", "cpu", "0", "1", "custom", "a+b", "size", "bytes", "physical_usage", "role", "reader", "writer"},
		SampleType: []*googlev1.ValueType{{
			Type: 1,
			Unit: 2,
		}},
		Function: []*googlev1.Function{{
			Id:   1,
			Name: 3,
		}},
		Location: []*googlev1.Location{{
			Id:   1,
			Line: []*googlev1.Line{{FunctionId: 1}},
		}},
		Sample: []*googlev1.Sample{
			{
				LocationId: []uint64{1},
				Value:      []int64{7},
				Label: []*googlev1.Label{{
					Key: 4,
					Str: 5,
				}, {
					Key: 8,
					Str: 9,
				}, {
					Key: 11,
					Str: 12,
				}, {
					Key: 14,
					Str: 15,
				}, {
					Key:     16,
					Num:     4096,
					NumUnit: 17,
				}, {
					Key: 19,
					Str: 20,
				}, {
					Key: 19,
					Str: 21,
				}},
			},
			{
				LocationId: []uint64{1},
				Value:      []int64{11},
				Label: []*googlev1.Label{{
					Key: 4,
					Str: 6,
				}, {
					Key: 8,
					Str: 10,
				}, {
					Key: 11,
					Str: 13,
				}, {
					Key:     16,
					Num:     8192,
					NumUnit: 17,
				}},
			},
			{
				LocationId: []uint64{1},
				Value:      []int64{13},
				Label: []*googlev1.Label{{
					Key: 4,
					Str: 7,
				}, {
					Key: 8,
					Str: 9,
				}},
			},
		},
	}
	if profileType == "memory:physical_usage:bytes:space:bytes" {
		profile.SampleType = []*googlev1.ValueType{{
			Type: 18,
			Unit: 17,
		}}
		if observed > 1 {
			profile.Sample = profile.Sample[1:]
		}
	}
	data, err := json.Marshal(map[string]any{
		"hostname":           "node-1",
		"region":             "test",
		"tracer_id":          "job-1",
		"uploaded_timestamp": "2026-10-08T00:00:00Z",
		"started_timestamp":  "2026-10-08T00:00:00Z",
		"tracer_type":        "profiling",
		"profile_data": profilingstore.ProfileData{
			ProfileType: profileType,
			Profile:     profile,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestProfileQuerySampleLabels(t *testing.T) {
	const profileType = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	for _, tc := range []struct {
		name, selector string
		total          int64
	}{
		{
			"unfiltered",
			"",
			31,
		},
		{
			"pid",
			`,pid="123"`,
			7,
		},
		{
			"comm",
			`,comm="worker"`,
			20,
		},
		{
			"cpu zero",
			`,cpu="0"`,
			7,
		},
		{
			"all includes missing cpu",
			`,cpu=~".*"`,
			31,
		},
		{
			"literal all",
			`,comm="all"`,
			11,
		},
		{
			"new label",
			`,custom="a+b"`,
			7,
		},
		{
			"escaped regexp",
			`,custom=~"a\\+b"`,
			7,
		},
		{
			"numeric with unit",
			`,size="4096 bytes"`,
			7,
		},
		{
			"and",
			`,comm="worker",cpu="0"`,
			7,
		},
		{
			"unknown label",
			`,future_label="value"`,
			0,
		},
		{
			"multi value",
			`,role="writer"`,
			7,
		},
		{
			"multiple values of one label",
			`,role="reader",role="writer"`,
			7,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newProfileQueryStore(t, 1, false, labelQueryDocument(t, profileType, 1))
			service, err := NewProfileQueryService(store)
			if err != nil {
				t.Fatal(err)
			}
			response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: `{scope="host",id="job-1"` + tc.selector + `}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			if response.GetFlamegraph().GetTotal() != tc.total {
				t.Fatalf("total=%d, want %d", response.GetFlamegraph().GetTotal(), tc.total)
			}
		})
	}
}

func TestProfileQuerySampleLabelDiscovery(t *testing.T) {
	const profileType = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	store := newProfileQueryStore(t, 2, false, labelQueryDocument(t, profileType, 1))
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	base := `{__profile_type__="` + profileType + `",id="job-1"`
	for _, tc := range []struct {
		name, label, selector string
		want                  []string
	}{
		{
			"pid",
			"pid",
			"",
			[]string{"123", "456", "789"},
		},
		{
			"comm filters pid",
			"pid",
			`,comm="worker"`,
			[]string{"123", "789"},
		},
		{
			"numeric label",
			"size",
			"",
			[]string{"4096 bytes", "8192 bytes"},
		},
		{
			"new label",
			"custom",
			"",
			[]string{"a+b"},
		},
		{
			"multi label",
			"role",
			"",
			[]string{"reader", "writer"},
		},
		{
			"unknown",
			"future",
			"",
			[]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
				Name:     tc.label,
				Matchers: []string{base + tc.selector + `}`},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(response.Names, tc.want) {
				t.Fatalf("values=%v, want %v", response.Names, tc.want)
			}
		})
	}

	response, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{Matchers: []string{base + `,pid="123"}`}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pid", "cpu", "comm", "custom", "size", "role"} {
		if !slices.Contains(response.Names, name) {
			t.Errorf("names=%v, missing %q", response.Names, name)
		}
	}
}

func TestProfileQueryOffCPUReasons(t *testing.T) {
	const profileType = "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"
	var document profilingstore.Document
	if err := json.Unmarshal(labelQueryDocument(t, profileType, 1), &document); err != nil {
		t.Fatal(err)
	}

	profile := document.ProfileData.Profile
	profile.StringTable[1] = "offcpu"
	key := int64(len(profile.StringTable))
	profile.StringTable = append(
		profile.StringTable,
		"offcpu_reason",
		"blocked",
		"runqueue",
		"runqueue_preempted",
	)
	for i, sample := range profile.Sample {
		sample.Label = append(sample.Label, &googlev1.Label{
			Key: key,
			Str: key + int64(i) + 1,
		})
	}

	data, err := json.Marshal(&document)
	if err != nil {
		t.Fatal(err)
	}

	store := newProfileQueryStore(
		t,
		1,
		false,
		data,
	)
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}

	base := `{__profile_type__="` + profileType + `",scope="host",id="job-1"`
	names, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{Matchers: []string{base + `}`}})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"pid", "comm", "cpu", "offcpu_reason"} {
		if !slices.Contains(names.Names, name) {
			t.Fatalf("label names = %v, missing %s", names.Names, name)
		}
	}

	values, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
		Name:     "offcpu_reason",
		Matchers: []string{base + `}`},
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"blocked", "runqueue", "runqueue_preempted"}; !slices.Equal(values.Names, want) {
		t.Fatalf("off-CPU reasons = %v, want %v", values.Names, want)
	}

	for _, tc := range []struct {
		name, selector string
		total          int64
	}{
		{
			name:  "all",
			total: 31,
		},
		{
			name:     "blocked",
			selector: `,offcpu_reason="blocked"`,
			total:    7,
		},
		{
			name:     "runqueue",
			selector: `,offcpu_reason="runqueue"`,
			total:    11,
		},
		{
			name:     "runqueue regexp",
			selector: `,offcpu_reason=~"runqueue.*"`,
			total:    24,
		},
		{
			name:     "CPU zero excludes missing CPU",
			selector: `,cpu="0"`,
			total:    7,
		},
		{
			name:     "CPU regexp excludes missing CPU",
			selector: `,cpu=~"0|1"`,
			total:    18,
		},
		{
			name:     "CPU regexp includes missing CPU",
			selector: `,cpu=~".*"`,
			total:    31,
		},
		{
			name:     "combined process CPU and reason",
			selector: `,pid="123",comm="worker",cpu="0",offcpu_reason="blocked"`,
			total:    7,
		},
		{
			name:     "absent",
			selector: `,offcpu_reason="unknown"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: base + tc.selector + `}`,
			})
			if err != nil {
				t.Fatal(err)
			}

			if got := response.GetFlamegraph().GetTotal(); got != tc.total {
				t.Fatalf("off-CPU nanoseconds = %d, want %d", got, tc.total)
			}
		})
	}
}

func TestProfileQuerySampleLabelsUseLatestSnapshot(t *testing.T) {
	const profileType = "memory:physical_usage:bytes:space:bytes"
	store := newProfileQueryStore(t, 2, false, labelQueryDocument(t, profileType, 1), labelQueryDocument(t, profileType, 2))
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID: profileType,
		LabelSelector: `{scope="host",id="job-1",pid="123"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetFlamegraph().GetTotal() != 0 {
		t.Fatalf("total=%d, want no samples in latest snapshot", response.GetFlamegraph().GetTotal())
	}
	values, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
		Name:     "pid",
		Matchers: []string{`{__profile_type__="` + profileType + `",id="job-1"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(values.Names, []string{"456", "789"}) {
		t.Fatalf("values=%v, want only latest snapshot PIDs", values.Names)
	}
}

func TestProfileQueryRejectsInvalidSampleLabels(t *testing.T) {
	for _, expression := range []string{`{scope="host",id="job-1",__future__="x"}`, `{scope="host",id="job-1",pid!="123"}`} {
		if _, err := ParseSelector(expression, "process_cpu:cpu:nanoseconds:cpu:nanoseconds"); !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("selector=%s, error=%v, want invalid query", expression, err)
		}
	}

	profile := &googlev1.Profile{StringTable: []string{"", "pid"}}
	for _, label := range []*googlev1.Label{{
		Key: 1,
		Str: 2,
	}, {
		Key:     1,
		NumUnit: 2,
	}} {
		if _, err := profileLabelValue(profile, label); err == nil {
			t.Errorf("label=%v, want corrupt string table error", label)
		}
	}
}

func BenchmarkMatchSampleLabels(b *testing.B) {
	var document profilingstore.Document
	if err := json.Unmarshal(labelQueryDocument(b, "process_cpu:cpu:nanoseconds:cpu:nanoseconds", 1), &document); err != nil {
		b.Fatal(err)
	}
	for _, expression := range []string{`{pid="123",cpu="0"}`, `{comm=~"work.*",cpu=~".*"}`} {
		b.Run(expression, func(b *testing.B) {
			selector, err := ParseSelector(expression, "")
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				matched, err := matchSampleLabels(document.ProfileData.Profile, document.ProfileData.Profile.Sample[0], selector.SampleMatchers)
				if err != nil || !matched {
					b.Fatalf("matched=%v,error=%v", matched, err)
				}
			}
		})
	}
}

func TestProfileQueryFiltersNumericLabelsBeforeMerge(t *testing.T) {
	const profileType = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	var document profilingstore.Document
	if err := json.Unmarshal(labelQueryDocument(t, profileType, 1), &document); err != nil {
		t.Fatal(err)
	}
	profile := document.ProfileData.Profile
	profile.Sample = profile.Sample[:2]
	// These samples differ only in numeric label values, which the merger ignores.
	profile.Sample[0].Label = []*googlev1.Label{{
		Key:     16,
		Num:     4096,
		NumUnit: 17,
	}}
	profile.Sample[1].Label = []*googlev1.Label{{
		Key:     16,
		Num:     8192,
		NumUnit: 17,
	}}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	store := newProfileQueryStore(t, 1, false, data)
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
		ProfileTypeID: profileType,
		LabelSelector: `{scope="host",id="job-1",size="4096 bytes"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.GetFlamegraph().GetTotal() != 7 {
		t.Fatalf("total=%d, want 7 before numeric labels collapse", result.GetFlamegraph().GetTotal())
	}
}

func profilePublicationHandler(rejectCommit bool) func(http.ResponseWriter, *http.Request) bool {
	var marker atomic.Pointer[json.RawMessage]
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/_doc/profiling-publication:job-1") {
			return false
		}
		if r.Method == http.MethodPut {
			if rejectCommit {
				http.Error(w, `{"error":{"type":"validation_exception","reason":"commit rejected"}}`, http.StatusBadRequest)
				return true
			}
			var body json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return true
			}
			marker.Store(&body)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"result":"created","_shards":{"total":1,"successful":1,"failed":0}}`)
			return true
		}
		published := marker.Load()
		if published == nil {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"found": true, "_source": *published})
		return true
	}
}

func TestSelectMergeProfileRequiresPublishedTask(t *testing.T) {
	for _, state := range []string{"pending", "commit failed", "committed"} {
		t.Run(state, func(t *testing.T) {
			var searched atomic.Bool
			publication := profilePublicationHandler(state == "commit failed")
			store := newProfileQueryStoreWithHandler(t, 1, false, func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/_search") {
					searched.Store(true)
				}
				return publication(w, r)
			})
			if state != "pending" {
				if err := store.Commit(t.Context(), "job-1"); (err != nil) != (state == "commit failed") {
					t.Fatalf("commit with state %q returned %v", state, err)
				}
			}
			service, err := NewProfileQueryService(store)
			if err != nil {
				t.Fatal(err)
			}
			request := &querierv1.SelectMergeProfileRequest{
				ProfileTypeID: profiling.ProfileTypeCpuSample,
				Start:         1,
				End:           2,
			}
			for _, selector := range []string{
				`{scope="host",hostname="node-1"}`,
				`{scope="host",hostname="node-1",tracer_id="*"}`,
				`{scope="container",container_id="container-1"}`,
			} {
				request.LabelSelector = selector
				result, err := service.SelectMergeProfile(t.Context(), request)
				if result != nil || !errors.Is(err, ErrInvalidQuery) || searched.Load() {
					t.Fatalf("selector without task ID got profile=%v error=%v searched=%v", result, err, searched.Load())
				}
			}
			request.LabelSelector = `{scope="host",tracer_id="job-1"}`
			result, err := service.SelectMergeProfile(t.Context(), request)
			if state != "committed" {
				if result != nil || !errors.Is(err, ErrProfilesAbsent) || searched.Load() {
					t.Fatalf("unpublished task got profile=%v error=%v searched=%v", result, err, searched.Load())
				}
				return
			}
			if err != nil || len(result.GetSample()) != 1 || result.Sample[0].Value[0] != 1 {
				t.Fatalf("published task got profile=%v error=%v", result, err)
			}
		})
	}
}

func TestSelectMergeProfileReturnsSingleWindow(t *testing.T) {
	var document profilingstore.Document
	raw := labelQueryDocument(t, profiling.ProfileTypeCpuSample, 100)
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	profile := document.ProfileData.Profile
	profile.DurationNanos = 60
	profile.DefaultSampleType = profile.SampleType[0].Type
	profile.Comment = []int64{int64(len(profile.StringTable))}
	profile.StringTable = append(profile.StringTable, "Window contains a collection warning.")
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}

	store := newProfileQueryStoreWithHandler(t, 1, false, profilePublicationHandler(false), raw)
	if err := store.Commit(t.Context(), "job-1"); err != nil {
		t.Fatal(err)
	}
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		matcher string
		samples []*googlev1.Sample
	}{
		{name: "unfiltered", samples: profile.Sample},
		{name: "filtered", matcher: `,pid="123"`, samples: profile.Sample[:1]},
		{name: "empty", matcher: `,pid="12345"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := service.SelectMergeProfile(t.Context(), &querierv1.SelectMergeProfileRequest{
				ProfileTypeID: profiling.ProfileTypeCpuSample,
				LabelSelector: `{scope="host",id="job-1"` + tc.matcher + `}`,
				Start:         1,
				End:           2,
			})
			if err != nil {
				t.Fatal(err)
			}
			want := proto.CloneOf(profile)
			want.Sample = tc.samples
			if !proto.Equal(got, want) {
				t.Fatalf("pprof window changed: got %v, want %v", got, want)
			}
		})
	}
}

func TestSelectMergeProfileValidatesUnfilteredWindow(t *testing.T) {
	for _, field := range []string{"sample type", "label"} {
		t.Run(field, func(t *testing.T) {
			var document profilingstore.Document
			if err := json.Unmarshal(labelQueryDocument(t, profiling.ProfileTypeCpuSample, 1), &document); err != nil {
				t.Fatal(err)
			}
			p := document.ProfileData.Profile
			if field == "sample type" {
				p.SampleType[0].Type = 17 // bytes in a CPU document
			} else {
				p.Sample[0].Label[0].Str = int64(len(p.StringTable))
			}
			raw, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			store := newProfileQueryStoreWithHandler(t, 1, false, profilePublicationHandler(false), raw)
			if err := store.Commit(t.Context(), "job-1"); err != nil {
				t.Fatal(err)
			}
			service, err := NewProfileQueryService(store)
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.SelectMergeProfile(t.Context(), &querierv1.SelectMergeProfileRequest{
				ProfileTypeID: profiling.ProfileTypeCpuSample,
				LabelSelector: `{scope="host",id="job-1"}`,
				Start:         1, End: 2,
			})
			if got != nil || !errors.Is(err, ErrBackendUnavailable) {
				t.Fatalf("invalid %s returned profile=%v, error=%v", field, got, err)
			}
		})
	}
}

func TestIOContainerSampleLabels(t *testing.T) {
	const profileType = profiling.ProfileTypeFilesystemIO
	var document profilingstore.Document
	if err := json.Unmarshal(labelQueryDocument(t, profileType, 1), &document); err != nil {
		t.Fatal(err)
	}
	p := document.ProfileData.Profile
	p.SampleType = []*googlev1.ValueType{{Type: 17, Unit: 17}}
	// Two container writers and a third sample without container metadata.
	fields := []struct{ name, first, second string }{
		{"sample_container_id", "id-a", "id-b"},
		{"container_hostname", "worker-a", "worker-b"},
		{"container_namespace", "batch", "online"},
		{"container_type", "normal", "sidecar"},
		{"container_qos", "burstable", "guaranteed"},
	}
	for _, field := range fields {
		key := int64(len(p.StringTable))
		p.StringTable = append(p.StringTable, field.name, field.first, field.second)
		for i := range 2 {
			p.Sample[i].Label = append(p.Sample[i].Label, &googlev1.Label{Key: key, Str: key + 1 + int64(i)})
		}
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewProfileQueryService(newProfileQueryStore(t, 1, false, raw))
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := QueryLabels(profileType, observation.ScopeTypeHost)
	if err != nil {
		t.Fatal(err)
	}
	const suffix = `scope="host",id="job-1",__profile_type__="` + profileType + `"}`
	discover := func(pid string) []string {
		t.Helper()
		names, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{
			Matchers: []string{`{pid="` + pid + `",` + suffix},
		})
		if err != nil {
			t.Fatal(err)
		}
		return names.Names
	}
	present, absent := discover("123"), discover("789")
	for _, field := range fields {
		t.Run(field.name, func(t *testing.T) {
			if !slices.ContainsFunc(catalog, func(label QueryLabel) bool {
				return label.Name == field.name && label.Level == LabelQueryLevelSample
			}) || !slices.Contains(present, field.name) || slices.Contains(absent, field.name) {
				t.Fatalf("wrong container label metadata: catalog=%v present=%v absent=%v", catalog, present, absent)
			}
			values, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
				Name:     field.name,
				Matchers: []string{`{container_namespace=~"batch|online",` + suffix},
			})
			if err != nil || !slices.Equal(values.GetNames(), []string{field.first, field.second}) {
				t.Fatalf("values=%v, err=%v", values, err)
			}
			response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
				ProfileTypeID: profileType,
				LabelSelector: fmt.Sprintf(`{scope="host",id="job-1",%s=%q}`, field.name, field.second),
				Start:         1,
				End:           2,
			})
			if err != nil || response.GetFlamegraph().GetTotal() != 11 {
				t.Fatalf("filtered flame graph=%v, err=%v", response, err)
			}
		})
	}
}

func TestSelectStacksIncludesIOWithoutFramesInTotals(t *testing.T) {
	var document profilingstore.Document
	if err := json.Unmarshal(labelQueryDocument(t, profiling.ProfileTypeFilesystemIO, 1), &document); err != nil {
		t.Fatal(err)
	}
	p := document.ProfileData.Profile
	p.StringTable = append(p.StringTable, "operations", "count", "duration", "nanoseconds")
	p.SampleType = []*googlev1.ValueType{{Type: 17, Unit: 17}, {Type: 22, Unit: 23}, {Type: 24, Unit: 25}}
	p.Function[0].Filename = int64(len(p.StringTable))
	p.StringTable = append(p.StringTable, "worker.c")

	selectIO := func(samples ...*googlev1.Sample) StackResult {
		t.Helper()
		p.Sample = samples
		raw, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		store := newProfileQueryStoreWithHandler(t, 1, false, profilePublicationHandler(false), raw)
		if err := store.Commit(t.Context(), "job-1"); err != nil {
			t.Fatal(err)
		}
		service, err := NewProfileQueryService(store)
		if err != nil {
			t.Fatal(err)
		}
		selector := &Selector{DocumentFilter: profilingstore.Filter{
			ProfileType: profiling.ProfileTypeFilesystemIO,
			Window: &observation.TimeRange{
				Start: time.Unix(1, 0),
				End:   time.Unix(2, 0),
			},
		}}
		stacks, err := service.SelectStacks(t.Context(), selector)
		if err != nil {
			t.Fatal(err)
		}

		const selection = `{scope="host",id="job-1"}`
		stored, err := service.SelectMergeProfile(t.Context(), &querierv1.SelectMergeProfileRequest{
			ProfileTypeID: profiling.ProfileTypeFilesystemIO,
			LabelSelector: selection,
			Start:         1000,
			End:           2000,
		})
		if err != nil {
			t.Fatal(err)
		}
		response, err := service.SelectMergeStacktraces(t.Context(), &querierv1.SelectMergeStacktracesRequest{
			ProfileTypeID: profiling.ProfileTypeFilesystemIO,
			LabelSelector: selection,
			Start:         1000,
			End:           2000,
		})
		if err != nil {
			t.Fatal(err)
		}
		var total, unknown int64
		for _, sample := range stored.Sample {
			total += sample.Value[0]
			if len(sample.LocationId) == 0 {
				unknown += sample.Value[0]
			}
		}
		graph := response.GetFlamegraph()
		if graph.GetTotal() != total || stacks.TotalWeight != float64(total) {
			t.Fatalf("bytes from pprof=%d, stacks=%g, flamegraph=%d", total, stacks.TotalWeight, graph.GetTotal())
		}
		var unknownBytes int64
		for _, level := range graph.GetLevels() {
			for row := level.Values; len(row) >= 4; row = row[4:] {
				if graph.Names[row[3]] == "[unknown user stack]" {
					unknownBytes += row[1]
				}
			}
		}
		if unknownBytes != unknown || (unknown == 0 && slices.Contains(graph.Names, "[unknown user stack]")) {
			t.Fatalf("unknown bytes from pprof=%d, flamegraph=%d, names=%v", unknown, unknownBytes, graph.Names)
		}
		return stacks
	}

	known := &googlev1.Sample{
		LocationId: []uint64{1},
		Value:      []int64{19, 1, 200},
	}
	eof := &googlev1.Sample{Value: []int64{0, 1, 30}}
	got := selectIO(known, eof, &googlev1.Sample{Value: []int64{5, 1, 80}})
	hotspots := AggregateHotspots(&got, "self")
	if got.SampleCount != 3 || got.TotalWeight != 24 || len(hotspots) != 1 ||
		hotspots[0].Frame.Function != "work" || hotspots[0].SelfWeight != 19 {
		t.Fatalf("stackless IO changed totals or hotspots: %+v, %+v", got, hotspots)
	}

	baseline := selectIO(&googlev1.Sample{Value: []int64{4096, 1, 80}})
	target := selectIO(&googlev1.Sample{Value: []int64{8192, 1, 90}})
	if _, err := CompareStacks(&baseline, &target, "none"); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("comparison of stackless IO returned %v", err)
	}

	complete := selectIO(known, eof)
	if _, err := CompareStacks(&complete, &got, "none"); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("comparison with partially attributed IO returned %v", err)
	}
	differences, err := CompareStacks(&complete, &complete, "total")
	if err != nil || len(differences) != 1 || differences[0].BaselineWeight != 1 || differences[0].Delta != 0 {
		t.Fatalf("zero-byte IO changed stack comparison: %+v, %v", differences, err)
	}
}

func TestSelectMergeProfileRejectsMultipleWindows(t *testing.T) {
	const profileType = profiling.ProfileTypePhysicalUsage
	store := newProfileQueryStoreWithHandler(t, 2, false, profilePublicationHandler(false),
		labelQueryDocument(t, profileType, 1), labelQueryDocument(t, profileType, 2))
	if err := store.Commit(t.Context(), "job-1"); err != nil {
		t.Fatal(err)
	}
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	got, err := service.SelectMergeProfile(t.Context(), &querierv1.SelectMergeProfileRequest{
		ProfileTypeID: profileType,
		LabelSelector: `{scope="host",id="job-1",pid="12345"}`,
		Start:         1,
		End:           2,
	})
	if got != nil || !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("pprof query spanning two windows returned %v, %v", got, err)
	}
}

func TestProfileQueryLabelValueLimit(t *testing.T) {
	const profileType = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	var document profilingstore.Document
	if err := json.Unmarshal(labelQueryDocument(t, profileType, 1), &document); err != nil {
		t.Fatal(err)
	}
	profile := document.ProfileData.Profile
	profile.Sample = nil
	for i := 0; i <= maxProfileLabelValues; i++ {
		index := int64(len(profile.StringTable))
		profile.StringTable = append(profile.StringTable, fmt.Sprint(i))
		profile.Sample = append(profile.Sample, &googlev1.Sample{
			LocationId: []uint64{1},
			Value:      []int64{1},
			Label: []*googlev1.Label{{
				Key: 4,
				Str: index,
			}},
		})
	}

	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	store := newProfileQueryStore(t, 1, false, data)
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
		Name:     "pid",
		Matchers: []string{`{__profile_type__="` + profileType + `",id="job-1"}`},
	})
	if !errors.Is(err, ErrInvalidQuery) || result != nil {
		t.Fatalf("result=%v, error=%v; want no partial label value list", result, err)
	}
}

func TestProfileQueryDocumentLabelValues(t *testing.T) {
	var field atomic.Value
	field.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/" {
			_, _ = w.Write([]byte(`{"version":{"number":"8.15.5"}}`))
			return
		}

		var request struct {
			Aggregations map[string]struct {
				Terms struct {
					Field string `json:"field"`
				} `json:"terms"`
			} `json:"aggregations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}

		indexedField := request.Aggregations["terms"].Terms.Field
		field.Store(indexedField)
		if indexedField == "" {
			http.Error(w, "expected indexed aggregation", http.StatusBadRequest)
			return
		}

		_, _ = w.Write([]byte(`{"timed_out":false,"_shards":{"failed":0},"hits":{"hits":[]},"aggregations":{"sterms#terms":{"buckets":[{"key":"indexed-value","doc_count":1}]}}}`))
	}))
	t.Cleanup(server.Close)
	store, err := profilingstore.NewFromConfig(t.Context(), profilingstore.Config{
		Addresses: []string{server.URL},
		Index:     "profiles",
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := store.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	service, err := NewProfileQueryService(store)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		"id", "region", "hostname", "container_id", "container_name", "container_hostname", "container_namespace",
		"profile_type", "container_type", "container_qos", "tracer_name", "tracer_id", "tracer_type",
	} {
		t.Run(name, func(t *testing.T) {
			response, err := service.LabelValues(t.Context(), &typesv1.LabelValuesRequest{
				Name:     name,
				Matchers: []string{`{__profile_type__="process_cpu:cpu:nanoseconds:cpu:nanoseconds",id="job-1"}`},
			})
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(response.Names, []string{"indexed-value"}) {
				t.Errorf("values=%v, want indexed values", response.Names)
			}

			wantField := name + ".keyword"
			switch name {
			case "id":
				wantField = "tracer_id.keyword"
			case "profile_type":
				wantField = "profile_data.profile_type.keyword"
			}
			if field.Load() != wantField {
				t.Errorf("aggregation field=%v, want %s", field.Load(), wantField)
			}
		})
	}
}

func TestProfileSelectorPublicMetadata(t *testing.T) {
	metadata, _ := observation.MetadataLabels(observation.ScopeTypeUnknown)
	for _, definition := range metadata {
		field := definition.Name
		t.Run(field, func(t *testing.T) {
			selector, err := ParseSelector(fmt.Sprintf(`{%s="value"}`, field), "")
			if err != nil {
				t.Fatal(err)
			}
			if len(selector.SampleMatchers) != 0 {
				t.Fatalf("public metadata %q classified as sample label", field)
			}
			_, err = ParseSelector(fmt.Sprintf(`{%s=~"value.*"}`, field), "")
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("public metadata regexp error = %v, want invalid query", err)
			}
		})
	}
}

func TestLabelNamesRejectsHostScopeWithContainerMetadata(t *testing.T) {
	service := newQueryServiceWithoutStorage(t)
	for _, field := range []string{
		"container_id", "container_name", "container_hostname",
		"container_namespace", "container_type", "container_qos",
	} {
		t.Run(field, func(t *testing.T) {
			_, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{
				Matchers: []string{fmt.Sprintf(`{scope="host",%s="worker"}`, field)},
			})
			if !errors.Is(err, ErrInvalidQuery) || !strings.Contains(err.Error(), "host scope") {
				t.Fatalf("LabelNames() error = %v, want host scope conflict before storage access", err)
			}
		})
	}
}

func TestCompareStacksUsesIdentityAndCompleteSamples(t *testing.T) {
	frame := Frame{
		ID:       "frame-a",
		Function: "work",
		File:     "main.go",
		Line:     10,
	}
	baseline := StackResult{
		SampleType:  "cpu",
		Unit:        "nanoseconds",
		SampleCount: 1,
		TotalWeight: 100,
		Stacks: []Stack{{
			Frames: []Frame{frame},
			Weight: 100,
		}},
	}
	target := StackResult{
		SampleType:  "cpu",
		Unit:        "nanoseconds",
		SampleCount: 1,
		TotalWeight: 200,
		Stacks: []Stack{{
			Frames: []Frame{frame},
			Weight: 200,
		}},
	}
	differences, err := CompareStacks(&baseline, &target, "none")
	if err != nil {
		t.Fatal(err)
	}
	if len(differences) != 1 || differences[0].Delta != 100 || differences[0].ChangeRatio == nil || *differences[0].ChangeRatio != 1 {
		t.Fatalf("differences=%+v", differences)
	}
	differences[0].Frames[0].Function = "modified"
	if baseline.Stacks[0].Frames[0].Function != "work" {
		t.Fatal("comparison returned caller-owned frame storage")
	}
	normalized, err := CompareStacks(&baseline, &target, "total")
	if err != nil || normalized[0].Delta != 0 {
		t.Fatalf("normalized=%+v error=%v", normalized, err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*StackResult)
	}{
		{"reported loss", func(r *StackResult) { r.HasReportedLoss = true }},
		{"no samples", func(r *StackResult) { r.SampleCount = 0 }},
		{"different unit", func(r *StackResult) { r.Unit = "bytes" }},
		{"unknown symbol identity", func(r *StackResult) {
			r.Stacks = []Stack{{
				Frames: []Frame{{
					ID:       "unknown",
					Function: "work",
				}},
				Weight: 200,
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := target
			tc.mutate(&candidate)
			if _, err := CompareStacks(&baseline, &candidate, "none"); !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("comparison error=%v", err)
			}
		})
	}
}

func TestHotspotsPreserveDistinctFunctionIdentities(t *testing.T) {
	input := StackResult{Stacks: []Stack{
		{
			Frames: []Frame{{
				ID:       "module-a-work",
				Function: "work",
				Module:   "module-a",
			}},
			Weight: 100,
		},
		{
			Frames: []Frame{{
				ID:       "module-b-work",
				Function: "work",
				Module:   "module-b",
			}},
			Weight: 200,
		},
	}}
	hotspots := AggregateHotspots(&input, "total")
	if len(hotspots) != 2 || hotspots[0].Frame.Module != "module-b" || hotspots[0].TotalWeight != 200 {
		t.Fatalf("distinct modules merged or ordered incorrectly: %+v", hotspots)
	}
}

func TestQueryLabelsLevelsAndOperatorContracts(t *testing.T) {
	service := &ProfileQueryService{}
	names, err := service.LabelNames(t.Context(), &typesv1.LabelNamesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"id", "scope", "region", "hostname", "container_id", "container_name", "container_hostname", "container_namespace", "container_type", "container_qos"}
	if !slices.Equal(names.Names, wantNames) {
		t.Fatalf("legacy empty LabelNames order = %v, want %v", names.Names, wantNames)
	}
	declarations, err := QueryLabels("process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds", observation.ScopeTypeHost)
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string]QueryLabel)
	for i := range declarations {
		declaration := &declarations[i]
		found[declaration.Name] = *declaration
	}
	if found["hostname"].Level != LabelQueryLevelDocument || found["offcpu_reason"].Level != LabelQueryLevelSample {
		t.Fatalf("incorrect matching levels: %+v", declarations)
	}
	if len(found["hostname"].Operators) != 1 || found["hostname"].Operators[0] != "eq" {
		t.Fatalf("unsupported document operators advertised: %+v", found["hostname"])
	}
	if _, ok := found["container_id"]; ok {
		t.Fatal("host scope advertised container-only filters")
	}
	if _, ok := found["java_entry"]; ok {
		t.Fatal("off-CPU advertised unsupported runtime entry labels")
	}
	allocationLabels, err := QueryLabels("memory:object_alloc:bytes:space:bytes", observation.ScopeTypeHost)
	if err != nil {
		t.Fatal(err)
	}
	javaEntry := false
	for i := range allocationLabels {
		if allocationLabels[i].Name == "java_entry" {
			javaEntry = true
		}
	}
	if !javaEntry {
		t.Fatal("allocation labels omitted the Java producer entry label")
	}
	dloadLabels, err := QueryLabels(profiling.ProfileTypeDloadSample, observation.ScopeTypeContainer)
	if err != nil {
		t.Fatal(err)
	}
	var sampleNames []string
	for i := range dloadLabels {
		label := &dloadLabels[i]
		if label.Level == LabelQueryLevelSample {
			if !slices.Equal(label.Operators, []string{"eq", "regex"}) {
				t.Errorf("dload label %q operators = %v", label.Name, label.Operators)
			}
			sampleNames = append(sampleNames, label.Name)
		}
	}
	if !slices.Equal(sampleNames, []string{"comm", "pid", "stack_scope"}) {
		t.Fatalf("dload sample labels = %v", sampleNames)
	}
	declarations[0].Operators[0] = "modified"
	again, err := QueryLabels("process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds", observation.ScopeTypeHost)
	if err != nil {
		t.Fatal(err)
	}
	for i := range again {
		for _, operator := range again[i].Operators {
			if operator == "modified" {
				t.Fatal("caller modified shared operators")
			}
		}
	}
	selector, err := ParseSelector(`{region="test",hostname="node-a",id="task-a",tracer_id="task-a",offcpu_reason="blocked"}`, "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds")
	if err != nil {
		t.Fatal(err)
	}
	if selector.DocumentFilter.TracerID != "task-a" || len(selector.SampleMatchers) != 1 {
		t.Fatalf("incorrect selector split: %+v", selector)
	}
	if _, err := ParseSelector(`{id="task-a",tracer_id="task-b"}`, "process_cpu:cpu:nanoseconds:cpu:nanoseconds"); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("conflicting aliases were accepted: %v", err)
	}
}

func TestHotspotsMergeLinesWithoutCountingRecursionTwice(t *testing.T) {
	root := Frame{
		ID:       "root",
		Function: "root",
		Module:   "app",
		File:     "main.go",
		Line:     1,
	}
	first := Frame{
		ID:       "work-10",
		Function: "work",
		Module:   "app",
		File:     "main.go",
		Line:     10,
	}
	second := first
	second.ID, second.Line = "work-20", 20
	input := StackResult{
		TotalWeight: 150,
		Stacks: []Stack{
			{
				Frames: []Frame{root, first, second},
				Weight: 100,
			},
			{
				Frames: []Frame{root},
				Weight: 50,
			},
		},
	}
	nodes := AggregateHotspots(&input, "self")
	if len(nodes) != 2 || nodes[0].Frame.Function != "work" || nodes[0].TotalWeight != 100 || nodes[0].SelfWeight != 100 || nodes[0].Frame.Line != 0 {
		t.Fatalf("function grouping or recursive accounting is incorrect: %+v", nodes)
	}
	byTotal := AggregateHotspots(&input, "total")
	if byTotal[0].Frame.Function != "root" || byTotal[0].TotalWeight != 150 {
		t.Fatalf("total sorting is incorrect: %+v", byTotal)
	}
	if input.Stacks[0].Frames[1].Line != 10 {
		t.Fatal("hotspot aggregation mutated input frames")
	}
}

func TestBuildAutotracingViewURLs(t *testing.T) {
	started := timeutil.Timestamp{Time: time.Unix(1_770_000_000, 400_000)}
	for _, tc := range []struct {
		name        string
		tracer      string
		data        string
		containerID string
		panel       ViewPanel
		profileType string
	}{
		{
			name:        "Dload",
			tracer:      types.TracerNameDLoad,
			data:        `{"profile_status":"ready"}`,
			containerID: "container-1",
			panel:       ViewPanelContinuousProfiling,
			profileType: profiling.ProfileTypeDloadSample,
		},
		{
			name:   "unpublished Dload",
			tracer: types.TracerNameDLoad,
			data:   `{"profile_status":"failed"}`,
		},
		{
			name:        "published IRQ",
			tracer:      types.TracerNameIRQTracing,
			data:        `{"profile_status":"ready"}`,
			panel:       ViewPanelContinuousProfiling,
			profileType: profiling.ProfileTypeIRQTracingSample,
		},
		{
			name:   "unpublished IRQ",
			tracer: types.TracerNameIRQTracing,
			data:   `{"profile_status":"failed"}`,
		},
		{
			name:   "published IO",
			tracer: types.TracerNameIOTracing,
			data:   `{"profile_status":"ready","io_profile":{"started_timestamp":"2025-01-01T00:00:00Z","duration_ns":1000000000}}`,
			panel:  ViewPanelIO,
		},
		{
			name:   "unpublished IO",
			tracer: types.TracerNameIOTracing,
			data:   `{"io_profile":{"started_timestamp":"2025-01-01T00:00:00Z","duration_ns":1000000000}}`,
		},
		{
			name:        "cpuidle profiler",
			tracer:      types.TracerNameCPUIdle,
			data:        `{"profile_tool":"profiler"}`,
			containerID: "container-1",
			panel:       ViewPanelContinuousProfiling,
			profileType: profiling.ProfileTypeCpuSample,
		},
		{
			name:        "cpusys profiler",
			tracer:      types.TracerNameCPUSys,
			data:        `{"profile_tool":"profiler"}`,
			panel:       ViewPanelContinuousProfiling,
			profileType: profiling.ProfileTypeCpuSample,
		},
		{
			name:   "CPU perf",
			tracer: types.TracerNameCPUSys,
			data:   `{"profile_tool":"perf","flamedata":[{"name":"work"}]}`,
			panel:  ViewPanelPerf,
		},
		{
			name:   "empty CPU perf",
			tracer: types.TracerNameCPUIdle,
			data:   `{"profile_tool":"perf","flamedata":[]}`,
		},
		{
			name:   "missing CPU perf frames",
			tracer: types.TracerNameCPUIdle,
			data:   `{"profile_tool":"perf"}`,
		},
		{
			name:   "CPU perf frames must be an array",
			tracer: types.TracerNameCPUSys,
			data:   `{"profile_tool":"perf","flamedata":{"name":"work"}}`,
		},
		{
			name:   "CPU perf requires an explicit tool",
			tracer: types.TracerNameCPUSys,
			data:   `{"flamedata":[{"name":"work"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &tracingstore.Document{
				Document: types.Document{
					Metadata: observation.Metadata{
						Region:      "test",
						Hostname:    "node",
						ContainerID: tc.containerID,
					},
					TracerRunType:     types.TracerRunTypeAutotracing,
					TracerName:        tc.tracer,
					TracerID:          "task",
					StartedTimestamp:  &started,
					UploadedTimestamp: timeutil.Timestamp{Time: started.Add(10 * time.Microsecond)},
				},
				TracerData: json.RawMessage(tc.data),
			}
			grafanaView, err := BuildTraceViewURL(&url.URL{Path: "/d"}, trace)
			if err != nil {
				t.Fatal(err)
			}
			mcpView, err := BuildTraceViewURL(&url.URL{Scheme: "https", Host: "grafana.example", Path: "/d"}, trace)
			if err != nil {
				t.Fatal(err)
			}
			if tc.panel == "" {
				if grafanaView != "" || mcpView != "" {
					t.Fatalf("unexpected links for unavailable flame graph: %q, %q", grafanaView, mcpView)
				}
				return
			}
			if mcpView != "https://grafana.example"+grafanaView {
				t.Fatalf("view parameters differ: %q, %q", grafanaView, mcpView)
			}
			view, err := url.Parse(grafanaView)
			if err != nil {
				t.Fatal(err)
			}
			params := view.Query()
			if view.Path != "/d/"+string(tc.panel) || params.Get("from") != "1770000000000" || params.Get("to") != "1770000000001" {
				t.Fatalf("unexpected view: %s", view)
			}
			if tc.panel == ViewPanelPerf || tc.panel == ViewPanelIO {
				if params.Get("var-id") != "task" {
					t.Fatalf("missing perf document ID: %s", view)
				}
			} else if params.Get("var-task_id") != "task" || params.Get("var-type") != tc.profileType {
				t.Fatalf("missing profile selection: %s", view)
			}
		})
	}
}

func TestIOTraceViewRejectsInvalidEventTimes(t *testing.T) {
	started := timeutil.Timestamp{Time: time.Unix(1_770_000_000, 0)}
	uploaded := timeutil.Timestamp{Time: started.Add(time.Second)}
	for _, tc := range []struct {
		name  string
		start *timeutil.Timestamp
		end   timeutil.Timestamp
	}{
		{name: "missing start", end: uploaded},
		{name: "missing upload", start: &started},
		{name: "inverted", start: &uploaded, end: started},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := &tracingstore.Document{
				Document: types.Document{
					TracerName:        types.TracerNameIOTracing,
					TracerID:          "io",
					TracerRunType:     types.TracerRunTypeAutotracing,
					StartedTimestamp:  tc.start,
					UploadedTimestamp: tc.end,
				},
				TracerData: json.RawMessage(`{"profile_status":"ready","io_profile":{"started_timestamp":"2025-01-01T00:00:00Z","duration_ns":1000000000}}`),
			}
			for _, base := range []*url.URL{{Path: "/d"}, {Scheme: "https", Host: "grafana.example", Path: "/d"}} {
				if view, err := BuildTraceViewURL(base, trace); view != "" || !errors.Is(err, ErrInvalidQuery) {
					t.Fatalf("invalid event timestamps returned view %q, error %v", view, err)
				}
			}
		})
	}
}

func TestBuildIRQDocumentViewURL(t *testing.T) {
	start := timeutil.Timestamp{Time: time.Unix(1_770_000_000, 0)}
	document := &types.Document{
		Metadata: observation.Metadata{
			Region:   "test",
			Hostname: "node",
		},
		TracerID:          "irq",
		StartedTimestamp:  &start,
		UploadedTimestamp: timeutil.Timestamp{Time: start.Add(5 * time.Second)},
	}

	base := &url.URL{Path: "/d"}
	viewURL, err := BuildDocumentViewURL(base, document, ViewPanelContinuousProfiling, profiling.ProfileTypeIRQTracingSample)
	if err != nil {
		t.Fatal(err)
	}
	view, err := url.Parse(viewURL)
	if err != nil {
		t.Fatal(err)
	}
	params := view.Query()
	if params.Get("from") != "1770000000000" || params.Get("to") != "1770000005000" ||
		params.Get("var-type") != profiling.ProfileTypeIRQTracingSample {
		t.Fatalf("unexpected delayed upload range: %s", view)
	}

	document.UploadedTimestamp.Time = start.Add(-time.Nanosecond)
	if viewURL, err := BuildDocumentViewURL(base, document, ViewPanelContinuousProfiling, profiling.ProfileTypeIRQTracingSample); !errors.Is(err, ErrInvalidQuery) || viewURL != "" {
		t.Fatalf("reversed range: link=%q error=%v", viewURL, err)
	}
	document.StartedTimestamp = nil
	if viewURL, err := BuildDocumentViewURL(base, document, ViewPanelContinuousProfiling, profiling.ProfileTypeIRQTracingSample); !errors.Is(err, ErrInvalidQuery) || viewURL != "" {
		t.Fatalf("missing start timestamp: link=%q error=%v", viewURL, err)
	}
}

func TestViewURLPreservesSelectionAndOmitsUnsupportedConditions(t *testing.T) {
	selection, err := ParseSelector(`{region="test",hostname="node-a",scope="host",id="task-a",comm="worker,\"one\""}`, "process_cpu:cpu:nanoseconds:cpu:nanoseconds")
	if err != nil {
		t.Fatal(err)
	}
	selection.DocumentFilter.StartTime = time.UnixMilli(1000)
	selection.DocumentFilter.EndTime = time.UnixMilli(2000)
	raw, err := BuildViewURL("https://profiles.example/d", ViewPanelContinuousProfiling, selection)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	parameters := parsed.Query()
	if parsed.Path != "/d/continuous-profiling" || parameters.Get("var-task_id") != "task-a" || parameters.Get("from") != "1000" || parameters.Get("to") != "2000" || parameters.Get("var-sample_filters") != `,comm="worker,\"one\""` {
		t.Fatalf("view URL changed selection or escaped label incorrectly: %s", raw)
	}
	selection.SampleMatchers = nil
	raw, err = BuildViewURL("https://profiles.example/d?var-sample_filters=stale&var-task_id=old", ViewPanelContinuousProfiling, selection)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err = url.Parse(raw)
	if err != nil || parsed.Query().Has("var-sample_filters") || parsed.Query().Get("var-task_id") != "task-a" {
		t.Fatalf("view URL retained stale selection parameters: %q, %v", raw, err)
	}
	selection.DocumentFilter.Window = &observation.TimeRange{
		Start: time.UnixMilli(1000),
		End:   time.UnixMilli(2000),
	}
	if raw, err := BuildViewURL("https://profiles.example/d", ViewPanelContinuousProfiling, selection); err != nil || raw != "" {
		t.Fatalf("observation window returned a link with upload-time semantics = %q, %v", raw, err)
	}
	selection.DocumentFilter.Window = nil
	selection.DocumentFilter.ContainerNamespace = "cannot-express"
	if raw, err := BuildViewURL("https://profiles.example/d", ViewPanelContinuousProfiling, selection); err != nil || raw != "" {
		t.Fatalf("unrepresentable selection returned a broader link = %q, %v", raw, err)
	}
}

func TestBuildViewURLDashboardBases(t *testing.T) {
	selection, err := ParseSelector(`{region="test",hostname="node-a",scope="host"}`, "process_cpu:cpu:nanoseconds:cpu:nanoseconds")
	if err != nil {
		t.Fatal(err)
	}
	const tracerID = "trace a&b"
	selection.DocumentFilter.TracerID = tracerID
	selection.DocumentFilter.StartTime = time.UnixMilli(1000)
	selection.DocumentFilter.EndTime = time.UnixMilli(2000)
	for _, panel := range []struct {
		kind    ViewPanel
		path    string
		idParam string
	}{
		{ViewPanelPerf, "/autotracing-flame-redirect", "var-id"},
		{ViewPanelContinuousProfiling, "/continuous-profiling", "var-task_id"},
	} {
		t.Run(string(panel.kind), func(t *testing.T) {
			for _, base := range []struct {
				input  string
				prefix string
			}{
				{"https://profiles.example", "/d"},
				{"https://profiles.example/", "/d"},
				{"https://profiles.example/d", "/d"},
				{"https://profiles.example/grafana/d/", "/grafana/d"},
			} {
				raw, err := BuildViewURL(base.input, panel.kind, selection)
				if err != nil {
					t.Fatalf("base %q: %v", base.input, err)
				}
				parsed, err := url.Parse(raw)
				if err != nil || parsed.Path != base.prefix+panel.path || parsed.Query().Get(panel.idParam) != tracerID {
					t.Fatalf("base %q: dashboard URL = %q, %v", base.input, raw, err)
				}
			}
			if raw, err := BuildViewURL("", panel.kind, selection); err != nil || raw != "" {
				t.Fatalf("unconfigured view = %q, %v", raw, err)
			}
			if raw, err := BuildViewURL("ftp://profiles.example", panel.kind, selection); err == nil || raw != "" {
				t.Fatalf("invalid base returned %q, %v", raw, err)
			}
		})
	}
}

func TestProfileQueryErrorContract(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  []error
	}{
		{
			name:  "window",
			cause: driver.ErrResultWindowExceeded,
			want:  []error{ErrResultWindowExceeded},
		},
		{
			name:  "timeout and shard",
			cause: errors.Join(driver.ErrQueryTimeout, driver.ErrShardFailure),
			want:  []error{ErrQueryTimeout, ErrShardFailure},
		},
		{
			name:  "backend credentials",
			cause: driver.ErrAccessDenied,
			want:  []error{ErrBackendAccessDenied},
		},
		{
			name:  "backend invalid query",
			cause: driver.ErrInvalidQuery,
			want:  []error{ErrBackendUnavailable},
		},
		{
			name:  "backend unsupported",
			cause: driver.ErrUnsupported,
			want:  []error{ErrUnsupported},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := fmt.Errorf("private-index private backend diagnostics: %w", tc.cause)
			err := normalizeQueryError(t.Context(), cause)
			for _, want := range tc.want {
				if !errors.Is(err, want) {
					t.Fatalf("query error=%v, want %v", err, want)
				}
			}
			if errors.Is(err, tc.cause) || strings.Contains(err.Error(), "private") {
				t.Fatalf("backend error escaped: %v", err)
			}
		})
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	err := normalizeQueryError(ctx, fmt.Errorf("private diagnostics: %w", ctx.Err()))
	if !errors.Is(err, ErrQueryTimeout) || !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "private") {
		t.Fatalf("query deadline=%v", err)
	}
	err = normalizeQueryError(t.Context(), fmt.Errorf("private diagnostics: %w", context.DeadlineExceeded))
	if !errors.Is(err, ErrQueryTimeout) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("backend deadline misclassified as caller deadline: %v", err)
	}
}
