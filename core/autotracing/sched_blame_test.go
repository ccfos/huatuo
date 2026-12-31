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
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	domain "github.com/ccfos/huatuo/pkg/tracing"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/kernaddr"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestSchedBlameContentionMetrics(t *testing.T) {
	registration, err := newSchedBlameTracing()
	require.NoError(t, err)
	require.Equal(t, tracing.FlagTracing|tracing.FlagMetric, registration.Flag)
	collector, ok := registration.TracingData.(*schedBlameTracing)
	require.True(t, ok, "unexpected SchedBlame registration type %T", registration.TracingData)

	ids := []string{"0123456789abcdef", "1123456789abcdef", "2123456789abcdef"}
	containers := make(map[cgroups.CSSRef]*pod.Container)
	for i, id := range ids {
		containers[cgroups.CSSRef{CSSAddr: uint64(i + 1), CgroupID: 1}] = &pod.Container{ID: id, Labels: map[string]any{observation.FieldContainerNamespace: "default"}}
	}
	previousLookup := schedBlameLookup
	schedBlameLookup = func(ref cgroups.CSSRef, _ string) (*pod.Container, bool) { c, ok := containers[ref]; return c, ok }
	t.Cleanup(func() { schedBlameLookup = previousLookup })
	data, err := collector.Update()
	require.ErrorIs(t, err, metric.ErrNoData)
	assert.Empty(t, data)

	samples := schedblame.Snapshot{{Ref: cgroups.CSSRef{CSSAddr: 1, CgroupID: 1}, ExternalPercent: 25, InternalValid: true, InternalPercent: 50}, {Ref: cgroups.CSSRef{CSSAddr: 2, CgroupID: 1}, ExternalPercent: 100}, {Ref: cgroups.CSSRef{CSSAddr: 3, CgroupID: 1}, InternalValid: true}}
	collector.publish(&samples)
	data, err = collector.Update()
	require.NoError(t, err)
	require.Len(t, data, 5)
	for index, expected := range []struct {
		name  string
		id    string
		value float64
	}{
		{"container_external_contention_percent", ids[0], 25},
		{"container_internal_contention_percent", ids[0], 50},
		{"container_external_contention_percent", ids[1], 100},
		{"container_external_contention_percent", ids[2], 0},
		{"container_internal_contention_percent", ids[2], 0},
	} {
		assert.Equal(t, expected.name, data[index].Name())
		assert.Equal(t, expected.value, data[index].Value)
		assert.Equal(t, expected.id, data[index].Labels()[observation.FieldContainerID])
		assert.Equal(t, "default", data[index].Labels()[observation.FieldContainerNamespace])
	}

	// An in-flight scrape can keep reading the old snapshot during publication.
	previous := collector.latest.Load()
	next := samples[2:]
	collector.publish(&next)
	data, err = collector.Update()
	require.NoError(t, err)
	require.Len(t, data, 2)
	for _, datum := range data {
		assert.Equal(t, ids[2], datum.Labels()[observation.FieldContainerID])
	}
	assert.Len(t, *previous, 3)
	assert.Equal(t, 25.0, (*previous)[0].externalPercent)

	collector.publish(&schedblame.Snapshot{})
	data, err = collector.Update()
	require.ErrorIs(t, err, metric.ErrNoData)
	assert.Empty(t, data)
}

func TestSchedBlameReportRejectsReusedCSSAddress(t *testing.T) {
	old := schedBlameLookup
	schedBlameLookup = func(ref cgroups.CSSRef, _ string) (*pod.Container, bool) {
		if ref.CgroupID == 2 {
			return &pod.Container{ID: "new-owner", Hostname: "new"}, true
		}
		return nil, false
	}
	t.Cleanup(func() { schedBlameLookup = old })
	raw := schedblame.Observation{ObservedTimestamp: timeutil.Now(), TracerName: types.TracerNameSchedBlameExternal, ContainerID: "untrusted", TracerData: schedblame.Contention{BootID: schedBlameBootID(), CPUCSSAddr: "0x100", CgroupID: "0x1", TargetContainerName: "untrusted", TopExternalCompetitors: []schedblame.Competitor{{CPUCSSAddr: "0x100", CgroupID: "0x2"}}}}
	result, err := prepareSchedBlame(tracing.OutputMeta{}, &raw)
	require.NoError(t, err)
	require.Empty(t, result.Event.ContainerID)
	data := result.Event.TracerData.(*schedblame.Contention)
	require.Empty(t, data.TargetContainerName)
	require.Equal(t, "new", data.TopExternalCompetitors[0].ContainerName)
	require.Empty(t, data.TopExternalCompetitors[0].Metadata.ContainerNamespace)
	raw.TracerData.BootID = "different-boot"
	result, err = prepareSchedBlame(tracing.OutputMeta{}, &raw)
	require.NoError(t, err)
	require.Nil(t, result.Event.TracerData.(*schedblame.Contention).TopExternalCompetitors[0].Metadata)
}

func TestSchedBlamePriorityContainerMatches(t *testing.T) {
	const containerID = "0123456789abcdef"
	const hostname = "workload-a"

	assert.True(t, schedBlamePriorityContainerMatches(
		containerID, containerID, hostname,
	))
	assert.True(t, schedBlamePriorityContainerMatches(
		"0123456789ab", containerID, hostname,
	))
	assert.True(t, schedBlamePriorityContainerMatches(
		hostname, containerID, hostname,
	))
	assert.False(t, schedBlamePriorityContainerMatches(
		"", containerID, hostname,
	))
	assert.False(t, schedBlamePriorityContainerMatches(
		"other", containerID, hostname,
	))
}

func useSchedBlameCSSRefsForTest(t *testing.T, containers map[string]*pod.Container) {
	t.Helper()
	previous := schedBlameContainerCSSRef
	schedBlameContainerCSSRef = func(containerID, subsys string) (cgroups.CSSRef, error) {
		container := containers[containerID]
		if container == nil {
			return cgroups.CSSRef{}, nil
		}
		return cgroups.CSSRef{CSSAddr: container.CgroupCss[subsys], CgroupID: 1}, nil
	}
	t.Cleanup(func() { schedBlameContainerCSSRef = previous })
}

func TestSchedBlameFindPriorityTarget(t *testing.T) {
	containers := map[string]*pod.Container{
		"0123456789abcdef": {
			Hostname:   "workload-a",
			CgroupPath: "/workload-a",
			CgroupCss:  map[string]uint64{"cpu": 101},
		},
		"012345ffffffffff": {
			Hostname:   "workload-b",
			CgroupPath: "/workload-b",
			CgroupCss:  map[string]uint64{"cpu": 102},
		},
	}

	useSchedBlameCSSRefsForTest(t, containers)
	target, exists, err := schedBlameFindPriorityTarget(containers, "", true)
	require.NoError(t, err)
	assert.False(t, exists)
	assert.False(t, target.active())

	_, _, err = schedBlameFindPriorityTarget(containers, "missing", true)
	assert.EqualError(t, err,
		`sched-blame: priority container "missing" not found`)

	_, _, err = schedBlameFindPriorityTarget(containers, "012345", true)
	assert.EqualError(t, err,
		`sched-blame: priority container "012345" matched 2 containers`)

	target, exists, err = schedBlameFindPriorityTarget(
		containers,
		"workload-a",
		true,
	)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, uint64(101), target.cssAddr)
	assert.Equal(t, "0123456789abcdef", target.containerID)
	assert.Equal(t, "workload-a", target.name)
	assert.Equal(t, "/workload-a", target.cgroupPath)
}

func TestSchedBlameSelectTargetsUsesSlotZeroWithoutPriority(t *testing.T) {
	oldConfig := configSnapshot()
	t.Cleanup(func() { Set(oldConfig) })
	config := &Config{}
	config.SchedBlame.Filter = &matcher.ContainerFilter{Included: []*matcher.Rule{{Field: observation.FieldContainerType, Pattern: ".*"}}}
	Set(config)
	runtimeConfig, err := configSnapshot().SchedBlame.selectionConfig()
	require.NoError(t, err)

	containers := map[string]*pod.Container{
		"survivor-id": {
			Hostname:  "survivor",
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 101},
		},
		"new-id": {
			Hostname:  "new",
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 102},
		},
	}
	useSchedBlameCSSRefsForTest(t, containers)
	var oldTargets [schedBlameMaxTargets]schedBlameTarget
	oldTargets[0], _ = schedBlameTargetFromContainer(
		"survivor-id",
		containers["survivor-id"],
	)

	targets, err := schedBlameSelectTargets(
		containers,
		&oldTargets,
		&runtimeConfig,
		true,
		func(_ int, _ func(int, int)) error { return nil },
	)
	require.NoError(t, err)
	assert.Equal(t, "survivor-id", targets[0].containerID)
	assert.Equal(t, "new-id", targets[1].containerID)
	active := 0
	for i := range targets {
		if targets[i].active() {
			active++
		}
	}
	assert.Equal(t, 2, active)
}

func TestSchedBlameSelectTargetsReservesMissingPrioritySlot(t *testing.T) {
	previous := schedBlameContainerCSSRef
	schedBlameContainerCSSRef = func(_, _ string) (cgroups.CSSRef, error) {
		return cgroups.CSSRef{CSSAddr: 101, CgroupID: 1}, nil
	}
	t.Cleanup(func() { schedBlameContainerCSSRef = previous })
	oldConfig := configSnapshot()
	t.Cleanup(func() { Set(oldConfig) })
	config := &Config{}
	config.SchedBlame.PriorityContainer = "missing"
	config.SchedBlame.Filter = &matcher.ContainerFilter{Included: []*matcher.Rule{{Field: observation.FieldContainerType, Pattern: ".*"}}}
	Set(config)
	runtimeConfig, err := configSnapshot().SchedBlame.selectionConfig()
	require.NoError(t, err)

	targets, err := schedBlameSelectTargets(
		map[string]*pod.Container{
			"candidate-id": {
				Hostname:  "candidate",
				CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 101},
			},
		},
		&[schedBlameMaxTargets]schedBlameTarget{},
		&runtimeConfig,
		false,
		func(_ int, _ func(int, int)) error { return nil },
	)
	require.NoError(t, err)
	assert.False(t, targets[0].active())
	assert.Equal(t, "candidate-id", targets[1].containerID)
}

func TestSchedBlameSelectTargetsPreservesSurvivingSlots(t *testing.T) {
	oldConfig := configSnapshot()
	t.Cleanup(func() { Set(oldConfig) })
	config := &Config{}
	config.SchedBlame.PriorityContainer = "priority"
	Set(config)
	runtimeConfig, err := configSnapshot().SchedBlame.selectionConfig()
	require.NoError(t, err)

	containers := map[string]*pod.Container{
		"priority-id": {
			Hostname:  "priority",
			Type:      pod.ContainerTypeDaemonSet,
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 100},
		},
		"survivor-id": {
			Hostname:  "survivor",
			Type:      pod.ContainerTypeNormal,
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 101},
		},
		"new-id": {
			Hostname:  "new",
			Type:      pod.ContainerTypeNormal,
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 102},
		},
		"excluded-id": {
			Hostname:  "excluded",
			Type:      pod.ContainerTypeDaemonSet,
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: 103},
		},
	}
	useSchedBlameCSSRefsForTest(t, containers)
	var oldTargets [schedBlameMaxTargets]schedBlameTarget
	oldTargets[3], _ = schedBlameTargetFromContainer(
		"survivor-id",
		containers["survivor-id"],
	)

	targets, err := schedBlameSelectTargets(
		containers,
		&oldTargets,
		&runtimeConfig,
		true,
		func(_ int, _ func(int, int)) error { return nil },
	)
	require.NoError(t, err)
	assert.Equal(t, "priority-id",
		targets[schedBlamePriorityIndex].containerID)
	assert.Equal(t, "new-id", targets[1].containerID)
	assert.Equal(t, "survivor-id", targets[3].containerID)
	for _, target := range targets {
		assert.NotEqual(t, "excluded-id", target.containerID)
	}
}

func TestSchedBlameCandidateFilter(t *testing.T) {
	qos := &matcher.Rule{Field: observation.FieldContainerQoS, Pattern: "^(guaranteed|burstable)$"}
	cfg := SchedBlameConfig{Filter: &matcher.ContainerFilter{Included: []*matcher.Rule{qos}}}
	selection, err := cfg.selectionConfig()
	require.NoError(t, err)
	require.True(t, selection.normalOnly)

	cfg.Filter.Included = append(cfg.Filter.Included, &matcher.Rule{Field: observation.FieldContainerType, Pattern: ".*"})
	selection, err = cfg.selectionConfig()
	require.NoError(t, err)
	require.False(t, selection.normalOnly)
	for _, class := range []string{"guaranteed", "burstable", "besteffort"} {
		t.Run(class, func(t *testing.T) {
			c := &pod.Container{Type: pod.ContainerTypeSidecar}
			require.NoError(t, c.Qos.UnmarshalJSON([]byte(strconv.Quote(class))))
			require.Equal(t, class != "besteffort", selection.filter.Match(c))
		})
	}
}

func TestSchedBlameSelectTargetsCapsTargetCount(t *testing.T) {
	oldConfig := configSnapshot()
	t.Cleanup(func() { Set(oldConfig) })
	config := &Config{}
	config.SchedBlame.PriorityContainer = "priority"
	config.SchedBlame.Filter = &matcher.ContainerFilter{Included: []*matcher.Rule{{Field: observation.FieldContainerType, Pattern: ".*"}}}
	Set(config)
	runtimeConfig, err := configSnapshot().SchedBlame.selectionConfig()
	require.NoError(t, err)

	containers := make(map[string]*pod.Container)
	for index := 0; index < schedBlameMaxTargets+10; index++ {
		containerID := fmt.Sprintf("container-%02d", index)
		if index == 0 {
			containerID = "priority"
		}
		containers[containerID] = &pod.Container{
			Hostname:  containerID,
			CgroupCss: map[string]uint64{subsystem.SubsystemCPU: uint64(index + 1)},
		}
	}

	useSchedBlameCSSRefsForTest(t, containers)
	targets, err := schedBlameSelectTargets(
		containers,
		&[schedBlameMaxTargets]schedBlameTarget{},
		&runtimeConfig,
		true,
		func(_ int, _ func(int, int)) error { return nil },
	)
	require.NoError(t, err)
	active := 0
	for i := range targets {
		if targets[i].active() {
			active++
		}
	}
	assert.Equal(t, schedBlameMaxTargets, active)
	assert.Equal(t, "priority",
		targets[schedBlamePriorityIndex].containerID)
}

func TestSchedBlameStreamStoresUnknownGroup(t *testing.T) {
	dir := t.TempDir()
	store, err := tracingstore.NewFromConfig(t.Context(), tracingstore.Config{
		LocalFile: &tracingstore.LocalFileConfig{Path: dir, RotationSizeMiB: 1, MaxRotatedFiles: 1},
	})
	require.NoError(t, err)
	t.Cleanup(func() { tracing.DisableDocumentWriter(); require.NoError(t, store.Close(context.Background())) })
	writer, err := tracing.EnableDocumentWriter(store, document.New(&observation.Metadata{Hostname: "test-node", Region: "test"}))
	require.NoError(t, err)
	socket := filepath.Join(t.TempDir(), "tracing.sock")
	server, err := toolstream.NewServer(socket)
	require.NoError(t, err)
	require.NoError(t, tracing.RegisterStoreService(server, writer))
	require.NoError(t, server.Start())
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	observed := timeutil.Now()
	session, err := json.Marshal(domain.StreamMetadata{TracerType: types.TracerRunTypeTracing, TracerStartedUnixNano: observed.UnixNano()})
	require.NoError(t, err)
	client, err := toolstream.NewClient(&toolstream.ClientOptions{SockPath: socket, ServiceName: domain.StoreServiceName, ToolName: "sched-blame", Version: "1", ID: observation.NewID(), SyncMode: toolstream.SyncModeSync, Metadata: session})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	raw := schedblame.Observation{TracerName: types.TracerNameSchedBlameExternal, ObservedTimestamp: observed, ContainerID: "unverified", TracerData: schedblame.Contention{BootID: "previous-boot", CPUCSSAddr: kernaddr.Format(100), CgroupID: kernaddr.Format(42), CgroupPath: "/example", ExternalContentionNs: 123}}
	ack, err := client.Commit(t.Context(), &raw)
	require.NoError(t, err)
	require.NoError(t, ack.Err())
	data, err := os.ReadFile(filepath.Join(dir, types.TracerNameSchedBlameExternal))
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	require.Equal(t, "test-node", doc["hostname"])
	require.NotContains(t, doc, "container_id")
	require.Equal(t, "/example", doc["tracer_data"].(map[string]any)["cgroup_path"])
	require.Equal(t, float64(123), doc["tracer_data"].(map[string]any)["external_contention_ns"])
}

func validSchedBlameConfigForTest() SchedBlameConfig {
	return SchedBlameConfig{Config: schedblame.DefaultConfig()}
}

func TestSchedBlameConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*SchedBlameConfig)
		wantErr string
	}{
		{
			name: "filter field",
			mutate: func(config *SchedBlameConfig) {
				config.Filter = &matcher.ContainerFilter{Included: []*matcher.Rule{{Field: "unknown", Pattern: ".*"}}}
			},
			wantErr: "unsupported container filter field",
		},
		{
			name: "drop percent",
			mutate: func(config *SchedBlameConfig) {
				config.SliceDropPercent = 100
			},
			wantErr: "slice drop percent",
		},
		{
			name: "anomaly multiplier",
			mutate: func(config *SchedBlameConfig) {
				config.ExternalContentionP99Factor = math.NaN()
			},
			wantErr: "external contention P99 factor",
		},
		{
			name: "batch size",
			mutate: func(config *SchedBlameConfig) {
				config.SliceBatchMaxSize = 129
			},
			wantErr: "slice batch max size",
		},
		{
			name: "watermark after capacity normalization",
			mutate: func(config *SchedBlameConfig) {
				config.PerfPerCPUBufferBytes = 4097
				config.PerfWakeupWatermarkBytes = 8192
			},
			wantErr: "must be smaller than effective per-CPU buffer bytes 8192",
		},
		{
			name: "queue capacity",
			mutate: func(config *SchedBlameConfig) {
				config.PerfQueueMaxRecords = 0
			},
			wantErr: "perf queue max records",
		},
		{
			name: "perf queue drain interval",
			mutate: func(config *SchedBlameConfig) {
				config.PerfQueueDrainIntervalMs = 1001
			},
			wantErr: "perf queue drain interval",
		},
	}

	config := validSchedBlameConfigForTest()
	require.NoError(t, config.Validate())
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			invalid := validSchedBlameConfigForTest()
			test.mutate(&invalid)
			assert.ErrorContains(t, invalid.Validate(), test.wantErr)
		})
	}
}

func TestSchedBlameRuntimeConfigIsImmutable(t *testing.T) {
	oldConfig := configSnapshot()
	t.Cleanup(func() { Set(oldConfig) })
	config := &Config{}
	config.SchedBlame = SchedBlameConfig{
		Config: schedblame.Config{
			SliceDropPercent:            25,
			ExternalContentionP99Factor: 2,
			SliceBatchMaxSize:           64,
			PerfPerCPUBufferBytes:       256 * 1024,
			PerfWakeupWatermarkBytes:    4 * 1024,
			PerfQueueMaxRecords:         4096,
			PerfQueueDrainIntervalMs:    50,
		},
		Filter:            &matcher.ContainerFilter{Included: []*matcher.Rule{{Field: observation.FieldContainerType, Pattern: "^normal$"}}},
		PriorityContainer: " target ",
	}
	Set(config)
	config.SchedBlame.Filter.Included[0].Pattern = "^sidecar$"
	runtimeConfig, err := configSnapshot().SchedBlame.selectionConfig()
	require.NoError(t, err)

	Set(&Config{})
	assert.True(t, runtimeConfig.filter.Match(&pod.Container{Type: pod.ContainerTypeNormal}))
	assert.False(t, runtimeConfig.filter.Match(&pod.Container{Type: pod.ContainerTypeSidecar}))
	assert.Equal(t, "target", runtimeConfig.priorityContainer)
	engine := config.SchedBlame.Config
	assert.Equal(t, uint32(25), engine.SliceDropPercent)
	assert.Equal(t, 2.0, engine.ExternalContentionP99Factor)
	assert.Equal(t, uint32(64), engine.SliceBatchMaxSize)
	assert.Equal(t, 50*time.Millisecond, time.Duration(engine.PerfQueueDrainIntervalMs)*time.Millisecond)
}

func BenchmarkSchedBlameContentionMetrics(b *testing.B) {
	b.Run("scrape_snapshot", func(b *testing.B) {
		collector := &schedBlameMetricCollector{}
		snapshot := make(schedBlameContentionSnapshot, schedBlameMaxTargets)
		for index := range snapshot {
			snapshot[index] = schedBlameContentionSample{
				container:       &pod.Container{ID: strconv.Itoa(index), Labels: map[string]any{observation.FieldContainerNamespace: "default"}},
				externalPercent: 25,
				internalPercent: 50,
				internalValid:   true,
			}
		}
		collector.latest.Store(&snapshot)
		b.ReportAllocs()
		for b.Loop() {
			data, err := collector.Update()
			if err != nil || len(data) != 2*schedBlameMaxTargets {
				b.Fatalf("scrape: got %d samples, error %v", len(data), err)
			}
		}
	})
}
