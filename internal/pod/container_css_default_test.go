// Copyright 2025, 2026 The HuaTuo Authors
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

package pod

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cilium/ebpf/btf"
	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/css"
	"github.com/ccfos/huatuo/pkg/types"
)

type cssSyncReaderTest struct {
	bpf.PerfEventReader
	readBatch func(func() any, ...bpf.ReadBatchOption) (bpf.PerfEventBatch, error)
}

func (r *cssSyncReaderTest) ReadBatch(newEvent func() any, opts ...bpf.ReadBatchOption) (bpf.PerfEventBatch, error) {
	return r.readBatch(newEvent, opts...)
}

func TestCgroupRootNotifyDrainsEveryNotification(t *testing.T) {
	root := t.TempDir()
	previous := cgroupCssID2SubSysNameMap
	cgroupCssID2SubSysNameMap = map[int]string{0: "blkio"}
	t.Cleanup(func() { cgroupCssID2SubSysNameMap = previous })
	const count = 128
	for index := range count {
		directory := filepath.Join(root, fmt.Sprintf("%064x", index+1))
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, cgroupv1NotifyFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reads := 0
	reader := &cssSyncReaderTest{readBatch: func(newEvent func() any, opts ...bpf.ReadBatchOption) (bpf.PerfEventBatch, error) {
		reads++
		data := newEvent().(*containerCssPerfEvent)
		data.Operation = abi.CgroupCSSOperationUpdate
		data.CgroupID = uint64(reads)
		data.CSS[0] = uint64(reads)
		copy(data.KnodeName[:], fmt.Sprintf("%064x", reads))
		return bpf.PerfEventBatch{Events: []any{data}}, nil
	}}
	t.Cleanup(func() {
		for index := range count {
			cgroupCssMetaDataMap.Delete(uint64(index + 1))
		}
	})
	if err := cgroupRootNotify(root, cgroupv1NotifyFile, reader); err != nil {
		t.Fatal(err)
	}
	if reads != count {
		t.Fatalf("drained %d notifications, want %d", reads, count)
	}
	for index := range count {
		if entries := cgroupListCssDataByKnode(fmt.Sprintf("%064x", index+1)); len(entries) != 1 || entries[0].SubSys != "blkio" {
			t.Fatalf("container %d CSS was not populated before scan returned: %v", index+1, entries)
		}
	}
}

func TestSyncCgroupCSSFilePropagatesReadFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), cgroupv1NotifyFile)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	readFailure := errors.New("reader failed")
	for _, failure := range []error{readFailure, bpf.ErrPerfEventSamplesLost} {
		t.Run(failure.Error(), func(t *testing.T) {
			reader := &cssSyncReaderTest{readBatch: func(func() any, ...bpf.ReadBatchOption) (bpf.PerfEventBatch, error) {
				if errors.Is(failure, bpf.ErrPerfEventSamplesLost) {
					return bpf.PerfEventBatch{LostSamples: 1}, nil
				}
				return bpf.PerfEventBatch{}, readFailure
			}}
			if err := syncCgroupCSSFile(path, reader); !errors.Is(err, failure) {
				t.Fatalf("CSS sync error=%v, want %v", err, failure)
			}
		})
	}
}

func TestCgroupSubSysIDNameMap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		values    []btf.EnumValue
		want      map[int]string
		wantError string
	}{
		{
			name: "maps valid values and ignores unrelated or out-of-range values",
			values: []btf.EnumValue{
				{Name: "cpuset_cgrp_id", Value: 0},
				{Name: "cpu_cgrp_id", Value: 1},
				{Name: "unrelated", Value: 2},
				{Name: "io_cgrp_id", Value: 3},
				{Name: "memory_cgrp_id", Value: 4},
				{Name: "CGROUP_SUBSYS_COUNT", Value: 13},
				{Name: "future_cgrp_id", Value: 13},
			},
			want: map[int]string{
				0: "cpuset",
				1: "cpu",
				3: "blkio",
				4: "memory",
			},
		},
		{
			name:   "accepts a sparse kernel configuration",
			values: []btf.EnumValue{{Name: "memory_cgrp_id", Value: 4}},
			want:   map[int]string{4: "memory"},
		},
		{
			name: "rejects no subsystem values",
			values: []btf.EnumValue{
				{Name: "CGROUP_SUBSYS_COUNT", Value: 13},
				{Name: "future_cgrp_id", Value: 13},
			},
			wantError: "cgroup_subsys_id has no subsystem values",
		},
		{
			name: "rejects duplicate IDs",
			values: []btf.EnumValue{
				{Name: "cpu_cgrp_id", Value: 1},
				{Name: "memory_cgrp_id", Value: 1},
			},
			wantError: `cgroup subsystem id 1 maps to both "cpu" and "memory"`,
		},
		{
			name: "rejects duplicate normalized names",
			values: []btf.EnumValue{
				{Name: "io_cgrp_id", Value: 3},
				{Name: "blkio_cgrp_id", Value: 4},
			},
			wantError: `cgroup subsystem "blkio" maps to both ids 3 and 4`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := css.SubsystemNames(tt.values)
			if tt.wantError != "" {
				if err == nil {
					t.Fatalf("css.SubsystemNames() error = nil, want %q", tt.wantError)
				}
				if !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("css.SubsystemNames() error = %q, want %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("css.SubsystemNames() error = %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("css.SubsystemNames() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestExtractContainerID(t *testing.T) {
	for _, tc := range []struct {
		input    string
		expected string
	}{
		{ // docker container cgroup name
			input:    "c2b95e61271060bef9a8b832e50c81f5eed60b788ff8a42b173c4a694c284a77",
			expected: "c2b95e61271060bef9a8b832e50c81f5eed60b788ff8a42b173c4a694c284a77",
		},
		{ // docker pod cgroup name
			input:    "pod66384b12-8f16-45f5-b520-f378e0f491fe",
			expected: "",
		},
		{ // containerd pod cgroup name
			input:    "kubepods-burstable-pod44e9d203_d0d2_4d44_a5da_702190080eb4.slice",
			expected: "",
		},
		{ // containerd container cgroup name
			input:    "cri-containerd-bd23762346b2af6261d285e8c2bdf82f9abeb427338c086cca27da98fee4dfa5.scope",
			expected: "bd23762346b2af6261d285e8c2bdf82f9abeb427338c086cca27da98fee4dfa5",
		},
	} {
		actual := extractContainerID(tc.input)
		if actual != tc.expected {
			t.Errorf("parseContainerID input %s want %s  actual %s", tc.input, tc.expected, actual)
		}
	}
}

func TestCgroupMembershipForSubsystem(t *testing.T) {
	paths := &cgroups.ProcessPaths{
		Controllers: map[string]string{"cpu": "/cpu/container", "memory": "/memory/container"},
		Unified:     "/unified/container",
	}
	tests := []struct {
		name          string
		paths         *cgroups.ProcessPaths
		mode          cgroups.Mode
		subsystem     string
		expectedPath  string
		expectedError string
	}{
		{name: "v1 memory uses its own hierarchy", paths: paths, mode: cgroups.Legacy, subsystem: "memory", expectedPath: "/memory/container"},
		{name: "v1 CPU uses its own hierarchy", paths: paths, mode: cgroups.Legacy, subsystem: "cpu", expectedPath: "/cpu/container"},
		{name: "hybrid memory ignores unified membership", paths: paths, mode: cgroups.Hybrid, subsystem: "memory", expectedPath: "/memory/container"},
		{name: "v2 uses unified membership", paths: paths, mode: cgroups.Unified, subsystem: "memory", expectedPath: "/unified/container"},
		{
			name:  "missing v1 memory does not fall back to CPU or v2",
			paths: &cgroups.ProcessPaths{Controllers: map[string]string{"cpu": "/cpu/container"}, Unified: "/unified/container"},
			mode:  cgroups.Legacy, subsystem: "memory", expectedError: "no memory cgroup v1 membership",
		},
		{
			name:  "missing v2 membership does not fall back to v1",
			paths: &cgroups.ProcessPaths{Controllers: map[string]string{"memory": "/memory/container"}},
			mode:  cgroups.Unified, subsystem: "memory", expectedError: "no cgroup v2 membership",
		},
		{name: "missing paths", mode: cgroups.Legacy, subsystem: "memory", expectedError: "missing process cgroup membership"},
		{name: "unsupported mode", paths: paths, mode: cgroups.Mode(255), subsystem: "memory", expectedError: "unsupported cgroup mode"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actualPath, actualErr := cgroupMembershipForSubsystem(test.paths, test.mode, test.subsystem)
			if test.expectedError != "" {
				if actualErr == nil || !strings.Contains(actualErr.Error(), test.expectedError) {
					t.Fatalf("expected error %q, got path %q and error %v", test.expectedError, actualPath, actualErr)
				}
				return
			}
			if actualErr != nil || actualPath != test.expectedPath {
				t.Fatalf("expected path %q, got %q and error %v", test.expectedPath, actualPath, actualErr)
			}
		})
	}
}

func TestResolveCgroupFilesystemPath(t *testing.T) {
	realRoot := t.TempDir()
	symlinkParent := t.TempDir()
	symlinkRoot := filepath.Join(symlinkParent, "cpu")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}

	membershipPath := "/kubepods/container"
	cgroupPath := filepath.Join(realRoot, "kubepods", "container")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(cgroupPath, cgroupv1NotifyFile), nil, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	got, err := resolveCgroupFilesystemPath(symlinkRoot, membershipPath, cgroupv1NotifyFile)
	if err != nil {
		t.Fatalf("resolveCgroupFilesystemPath() error = %v", err)
	}
	if got != cgroupPath {
		t.Fatalf("resolveCgroupFilesystemPath() = %q, want %q", got, cgroupPath)
	}
}

func TestResolveCgroupFilesystemPathRejectsMissingNotificationFile(t *testing.T) {
	root := t.TempDir()
	cgroupPath := filepath.Join(root, "kubepods", "container")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	_, err := resolveCgroupFilesystemPath(root, "/kubepods/container", cgroupv2NotifyFile)
	if err == nil {
		t.Fatal("resolveCgroupFilesystemPath() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), filepath.Join(cgroupPath, cgroupv2NotifyFile)) {
		t.Fatalf("resolveCgroupFilesystemPath() error = %q, want notification path", err)
	}
}

func TestCgroupSubsystemInitializationRetries(t *testing.T) {
	oldIDs, oldLoader := cgroupCssID2SubSysNameMap, cgroupSubSysLoader
	t.Cleanup(func() { cgroupCssID2SubSysNameMap, cgroupSubSysLoader = oldIDs, oldLoader })
	cgroupCssID2SubSysNameMap = nil
	calls := 0
	cgroupSubSysLoader = func() error {
		calls++
		if calls == 1 {
			return errors.New("temporary BTF failure")
		}
		cgroupCssID2SubSysNameMap = map[int]string{0: "memory"}
		return nil
	}
	if cgroupInitSubSysIDs() == nil || cgroupInitSubSysIDs() != nil || cgroupInitSubSysIDs() != nil || calls != 2 {
		t.Fatalf("initialization did not retry failure and cache success: calls=%d", calls)
	}
}

type lifecycleReaderTest struct {
	bpf.PerfEventReader
	event  *containerCssPerfEvent
	closed chan struct{}
	once   sync.Once
	fail   bool
}

func (r *lifecycleReaderTest) ReadInto(dst any) error {
	if r.fail {
		return errors.New("reader failed")
	}
	if r.event != nil {
		*dst.(*containerCssPerfEvent) = *r.event
		r.event = nil
		return nil
	}
	<-r.closed
	return context.Canceled
}

func (r *lifecycleReaderTest) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

type cgroupCSSBenchmarkReader struct {
	bpf.PerfEventReader
	event     containerCssPerfEvent
	remaining int
}

func (r *cgroupCSSBenchmarkReader) ReadInto(dst any) error {
	if r.remaining == 0 {
		return types.ErrExitByCancelCtx
	}
	r.remaining--
	*dst.(*containerCssPerfEvent) = r.event
	return nil
}

func BenchmarkCgroupCSSEventLoop(b *testing.B) {
	controller := newContainerController(newTestContainerStore(), nil)
	containerManagerMu.Lock()
	previous := containerManager
	containerManager = controller
	containerManagerMu.Unlock()
	b.Cleanup(func() {
		containerManagerMu.Lock()
		containerManager = previous
		containerManagerMu.Unlock()
	})
	reader := &cgroupCSSBenchmarkReader{remaining: b.N}
	reader.event.Operation = abi.CgroupCSSOperationUpdate
	copy(reader.event.KnodeName[:], strings.Repeat("a", 64))
	b.ReportAllocs()
	b.ResetTimer()
	<-cgroupCssEventSyncHandler(b.Context(), reader)
	b.StopTimer()
	if reader.remaining != 0 {
		b.Fatalf("event loop left %d events unread", reader.remaining)
	}
}

func TestCgroupReaderRecoversAndStops(t *testing.T) {
	controller := newContainerController(newTestContainerStore(), nil)
	containerManagerMu.Lock()
	previous := containerManager
	containerManager = controller
	containerManagerMu.Unlock()
	t.Cleanup(func() { containerManagerMu.Lock(); containerManager = previous; containerManagerMu.Unlock() })
	id := strings.Repeat("a", 64)
	event := &containerCssPerfEvent{Operation: abi.CgroupCSSOperationUpdate}
	copy(event.KnodeName[:], id)
	first := &lifecycleReaderTest{closed: make(chan struct{}), fail: true}
	next := &lifecycleReaderTest{closed: make(chan struct{}), event: event}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseCgroupCssEventLoop(ctx, first, func() (bpf.PerfEventReader, error) { return next, nil })
	}()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case <-controller.wake:
		case <-timeout:
			t.Fatal("reader did not recover")
		}
		controller.mu.Lock()
		_, received := controller.hints[id]
		full := controller.full
		controller.mu.Unlock()
		if received {
			if !full {
				t.Fatal("reconnection did not request full view")
			}
			break
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reader did not stop")
	}
}

func TestContainerCSSCachePairsHierarchyAndRejectsStaleRemoval(t *testing.T) {
	oldIDs := cgroupCssID2SubSysNameMap
	cgroupCssID2SubSysNameMap = map[int]string{0: "cpu", 1: "memory"}
	t.Cleanup(func() { cgroupCssID2SubSysNameMap = oldIDs })
	const containerID = "container"
	first := &containerCssPerfEvent{CgroupID: 11}
	first.CSS[0] = 0x100
	second := &containerCssPerfEvent{CgroupID: 22}
	second.CSS[1] = 0x200
	t.Cleanup(func() {
		cgroupCssMetaDataMap.Delete(uint64(0x100))
		cgroupCssMetaDataMap.Delete(uint64(0x200))
	})
	if err := cgroupUpdateOrCreateCssData(first, containerID); err != nil {
		t.Fatal(err)
	}
	if err := cgroupUpdateOrCreateCssData(second, containerID); err != nil {
		t.Fatal(err)
	}
	for subsystem, want := range map[string]cgroups.CSSRef{
		"cpu":    {CSSAddr: 0x100, CgroupID: 11},
		"memory": {CSSAddr: 0x200, CgroupID: 22},
	} {
		for _, css := range cgroupListCssDataByKnode(containerID) {
			if css.SubSys != subsystem {
				continue
			}
			got, err := containerCSSRef(css, containerID)
			if err != nil || got != want {
				t.Fatalf("%s CSS = %+v, %v; want %+v", subsystem, got, err, want)
			}
		}
	}
	newInstance := &containerCssPerfEvent{CgroupID: 33}
	newInstance.CSS[0] = 0x100
	if err := cgroupUpdateOrCreateCssData(newInstance, containerID); err != nil {
		t.Fatal(err)
	}
	if err := cgroupDeleteCssData(first, containerID); err != nil {
		t.Fatal(err)
	}
	value, exists := cgroupCssMetaDataMap.Load(uint64(0x100))
	if !exists || value.(*containerCssMetaData).CgroupID != 33 {
		t.Fatalf("stale deletion removed replacement CSS: %v, %v", value, exists)
	}
	candidates := map[uint64]string{0x100: containerID}
	stale := cgroups.CSSRef{CSSAddr: 0x100, CgroupID: 11}
	if id, err := ContainerIDByCSSRef(stale, candidates, "cpu"); err != nil || id != "" {
		t.Fatalf("stale CSS resolved to %q, error %v", id, err)
	}
	live := cgroups.CSSRef{CSSAddr: 0x100, CgroupID: 33}
	if id, err := ContainerIDByCSSRef(live, candidates, "cpu"); err != nil || id != containerID {
		t.Fatalf("live CSS resolved to %q, error %v; want %q", id, err, containerID)
	}
	if _, err := containerCSSRef(&containerCssMetaData{CSS: 0x100, SubSys: "cpu"}, containerID); err == nil {
		t.Fatal("zero cgroup ID accepted")
	}
}

func TestContainerByCSSRefRequiresUniqueCurrentOwner(t *testing.T) {
	previous := containerView
	containerView = newTestContainerStore()
	t.Cleanup(func() { containerView = previous })
	const addr = 0x1aabbcc
	ref := cgroups.CSSRef{CSSAddr: addr, CgroupID: 42}
	cgroupCssMetaDataMap.Store(uint64(addr), &containerCssMetaData{CSS: addr, CgroupID: 42, SubSys: "cpu", ContainerID: "a"})
	t.Cleanup(func() { cgroupCssMetaDataMap.Delete(uint64(addr)) })
	a := &containerRecord{container: &Container{ID: "a", CgroupCss: map[string]uint64{"cpu": addr}}}
	publish := func(records map[string]*containerRecord, err error) {
		containerView.commit(containerSnapshot{isComplete: true, records: records}, err)
	}
	publish(map[string]*containerRecord{"a": a}, nil)
	_, ok := ContainerByCSSRef(ref, "cpu")
	require.True(t, ok)
	_, ok = ContainerByCSSRef(cgroups.CSSRef{CSSAddr: addr, CgroupID: 43}, "cpu")
	require.False(t, ok)
	b := &containerRecord{container: &Container{ID: "b", CgroupCss: map[string]uint64{"cpu": addr}}}
	publish(map[string]*containerRecord{"a": a, "b": b}, nil)
	_, ok = ContainerByCSSRef(ref, "cpu")
	require.False(t, ok)
	publish(map[string]*containerRecord{"a": a}, ErrContainersUnavailable)
	_, ok = ContainerByCSSRef(ref, "cpu")
	require.False(t, ok)
	publish(map[string]*containerRecord{"a": a}, nil)
	_, ok = ContainerByCSSRef(ref, "cpu")
	require.True(t, ok)
}
