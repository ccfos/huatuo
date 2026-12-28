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

package pod

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func useContainerdForTest(t *testing.T) {
	t.Helper()
	initMu.Lock()
	previous := currContainerProvider
	currContainerProvider = containerProviderContainerd
	initMu.Unlock()
	t.Cleanup(func() { initMu.Lock(); currContainerProvider = previous; initMu.Unlock() })
}

func runningPodListForTest(ids ...string) corev1.PodList {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "default", UID: "workload-uid"}}
	for _, id := range ids {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: id})
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: id, ContainerID: "containerd://" + id,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		})
	}
	return corev1.PodList{Items: []corev1.Pod{p}}
}

func TestContainerControllerRetriesRuntimeOncePerRefresh(t *testing.T) {
	var calls atomic.Int32
	var available atomic.Bool
	endpoint := startCRIProbeServer(t, &criProbeServer{
		config: `{"stateDir":"/run/containerd/io.containerd.grpc.v1.cri"}`,
	}, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		calls.Add(1)
		if !available.Load() {
			return nil, status.Error(codes.Unavailable, "runtime unavailable")
		}
		return handler(ctx, req)
	}))

	initMu.Lock()
	previousProvider, previousEndpoint, previousStateDir := currContainerProvider, kubeletRuntimeEndpoint, containerdStateDir
	currContainerProvider, kubeletRuntimeEndpoint = containerProviderNoop, endpoint
	initMu.Unlock()
	t.Cleanup(func() {
		initMu.Lock()
		currContainerProvider, kubeletRuntimeEndpoint, containerdStateDir = previousProvider, previousEndpoint, previousStateDir
		initMu.Unlock()
	})

	controller := newContainerController(newTestContainerStore(), nil)
	controller.fetch = func(context.Context) (corev1.PodList, error) {
		return runningPodListForTest(strings.Repeat("a", 64), strings.Repeat("b", 64)), nil
	}
	controller.resolve = func(id string, _ *corev1.Container, _ *corev1.ContainerStatus, _ *corev1.Pod) (*containerRecord, error) {
		return containerRecordForTest(id), nil
	}

	snapshot, err, retry := controller.refresh(t.Context(), nil, true)
	if status.Code(err) != codes.Unavailable || !retry || snapshot.isComplete || calls.Load() != 1 {
		t.Fatalf("failed refresh: complete=%t, retry=%t, probes=%d, err=%v",
			snapshot.isComplete, retry, calls.Load(), err)
	}

	available.Store(true)
	snapshot, err, retry = controller.refresh(t.Context(), nil, false)
	if err != nil || retry || !snapshot.isComplete || len(snapshot.records) != 2 || calls.Load() != 2 {
		t.Fatalf("recovered refresh: complete=%t, retry=%t, containers=%d, probes=%d, err=%v",
			snapshot.isComplete, retry, len(snapshot.records), calls.Load(), err)
	}
}

func TestContainerControllerReloadsFallbackConfigurationOnRuntimeFailure(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fallbackWorks bool
		wantRequests  int32
	}{
		{name: "recover using configz", wantRequests: 2},
		{name: "working file fallback", fallbackWorks: true, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := startCRIProbeServer(t, &criProbeServer{
				config: `{"stateDir":"/run/containerd/io.containerd.grpc.v1.cri"}`,
			})
			dir := t.TempDir()
			fallbackEndpoint := "unix://" + filepath.Join(dir, "missing.sock")
			if tc.fallbackWorks {
				fallbackEndpoint = endpoint
			}
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte("cgroupDriver: systemd\ncontainerRuntimeEndpoint: "+fallbackEndpoint+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			paths, driver := kubeletDefaultConfigPath, kubeletPodCgroupDriver
			kubeletDefaultConfigPath = []string{path}
			t.Cleanup(func() {
				kubeletDefaultConfigPath, kubeletPodCgroupDriver = paths, driver
			})

			initMu.Lock()
			provider, runtimeEndpoint, stateDir := currContainerProvider, kubeletRuntimeEndpoint, containerdStateDir
			currContainerProvider = containerProviderNoop
			initMu.Unlock()
			t.Cleanup(func() {
				initMu.Lock()
				currContainerProvider, kubeletRuntimeEndpoint, containerdStateDir = provider, runtimeEndpoint, stateDir
				initMu.Unlock()
			})

			// The test exercises controller startup without starting kernel listeners.
			cgroupPodLifecycleMu.Lock()
			lifecycleOwned := cgroupPodLifecycleOwned
			cgroupPodLifecycleOwned = true
			cgroupPodLifecycleMu.Unlock()
			running := kubeletPodListRunningEnabled.Load()
			t.Cleanup(func() {
				cgroupPodLifecycleMu.Lock()
				cgroupPodLifecycleOwned = lifecycleOwned
				cgroupPodLifecycleMu.Unlock()
				kubeletPodListRunningEnabled.Store(running)
			})

			var configReady atomic.Bool
			var configRequests atomic.Int32
			list := runningPodListForTest(strings.Repeat("a", 64), strings.Repeat("b", 64))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/pods":
					_ = json.NewEncoder(w).Encode(list)
				case "/configz":
					configRequests.Add(1)
					if !configReady.Load() {
						http.Error(w, "configuration unavailable", http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(kubeletConfigz{KubeletConfig: &kubeletConfiguration{
						ContainerRuntimeEndpoint: endpoint,
					}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			controller := newContainerController(newTestContainerStore(), &kubeletSyncClient{
				mode: KubeletSyncServiceAccount, baseURL: server.URL, client: server.Client(),
			})
			controller.resolve = func(id string, _ *corev1.Container, _ *corev1.ContainerStatus, _ *corev1.Pod) (*containerRecord, error) {
				return containerRecordForTest(id), nil
			}
			snapshot, err, retry := controller.refresh(t.Context(), nil, true)
			if (err == nil) != tc.fallbackWorks || snapshot.isComplete != tc.fallbackWorks ||
				retry == tc.fallbackWorks || configRequests.Load() != 1 {
				t.Fatalf("first refresh: complete=%t, retry=%t, configz requests=%d, err=%v",
					snapshot.isComplete, retry, configRequests.Load(), err)
			}

			configReady.Store(true)
			for range 2 {
				snapshot, err, retry := controller.refresh(t.Context(), nil, false)
				if err != nil || retry || !snapshot.isComplete || len(snapshot.records) != 2 || configRequests.Load() != tc.wantRequests {
					t.Fatalf("refresh after configz recovered: complete=%t, retry=%t, records=%d, configz requests=%d, err=%v",
						snapshot.isComplete, retry, len(snapshot.records), configRequests.Load(), err)
				}
				controller.store.commit(snapshot, err)
			}
			if !tc.fallbackWorks && kubeletPodCgroupDriver != defaultKubeletCgroupDriver {
				t.Fatalf("recovered cgroup driver = %q, want default %q", kubeletPodCgroupDriver, defaultKubeletCgroupDriver)
			}
		})
	}
}

func TestContainerControllerKubeletSnapshotCompleteness(t *testing.T) {
	for _, tc := range []struct {
		name         string
		body         string
		wantComplete bool
	}{
		{
			name: "missing items",
			body: `{}`,
		},
		{
			name: "null response",
			body: `null`,
		},
		{
			name: "wrong items type",
			body: `{"items":{}}`,
		},
		{
			name: "null Pod",
			body: `{"items":[null]}`,
		},
		{
			name: "empty Pod",
			body: `{"items":[{}]}`,
		},
		{
			name: "invalid Pod following a valid Pod",
			body: `{"items":[{"metadata":{"name":"workload","namespace":"default","uid":"workload-uid"}},{"metadata":{"name":"other","namespace":"default"}}]}`,
		},
		{
			name: "null container status",
			body: `{"items":[{
				"metadata":{"name":"workload","namespace":"default","uid":"workload-uid"},
				"status":{"phase":"Running","containerStatuses":[null]}
			}]}`,
		},
		{
			name: "empty container status",
			body: `{"items":[{
				"metadata":{"name":"workload","namespace":"default","uid":"workload-uid"},
				"status":{"phase":"Running","containerStatuses":[{}]}
			}]}`,
		},
		{
			name: "empty init container status",
			body: `{"items":[{
				"metadata":{"name":"workload","namespace":"default","uid":"workload-uid"},
				"status":{"phase":"Pending","initContainerStatuses":[{}]}
			}]}`,
		},
		{
			name: "valid Pending Pod with a waiting container",
			body: `{"items":[{
				"metadata":{"name":"workload","namespace":"default","uid":"workload-uid"},
				"status":{"phase":"Pending","containerStatuses":[{"name":"app","state":{"waiting":{}}}]}
			}]}`,
			wantComplete: true,
		},
		{
			name: "valid Pod with a terminated container",
			body: `{"items":[{
				"metadata":{"name":"workload","namespace":"default","uid":"workload-uid"},
				"status":{"phase":"Failed","containerStatuses":[{"name":"app","state":{"terminated":{"exitCode":1}}}]}
			}]}`,
			wantComplete: true,
		},
		{
			name:         "empty items",
			body:         `{"items":[]}`,
			wantComplete: true,
		},
		{
			name:         "null items",
			body:         `{"items":null}`,
			wantComplete: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var recovered atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if recovered.Load() {
					_, _ = w.Write([]byte(`{"items":[]}`))
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			id := strings.Repeat("a", 64)
			store := newTestContainerStore()
			store.commit(containerSnapshot{
				records:    map[string]*containerRecord{id: containerRecordForTest(id)},
				isComplete: true,
			}, nil)
			controller := newContainerController(store, nil)
			controller.fetch = func(ctx context.Context) (corev1.PodList, error) {
				return kubeletFetchPodList(ctx, server.Client(), server.URL)
			}

			snapshot, err, retry := controller.refresh(t.Context(), nil, true)
			if (err == nil) != tc.wantComplete || snapshot.isComplete != tc.wantComplete || retry == tc.wantComplete {
				t.Fatalf("refresh complete=%t, retry=%t, error=%v", snapshot.isComplete, retry, err)
			}
			store.commit(snapshot, err)
			if present := store.records[id] != nil; present != !tc.wantComplete {
				t.Fatalf("record retained = %t, want %t", present, !tc.wantComplete)
			}
			if tc.wantComplete {
				return
			}

			recovered.Store(true)
			snapshot, err, retry = controller.refresh(t.Context(), nil, false)
			if err != nil || !snapshot.isComplete || retry {
				t.Fatalf("recovered refresh complete=%t, retry=%t, error=%v", snapshot.isComplete, retry, err)
			}
			store.commit(snapshot, err)
			if store.records[id] != nil {
				t.Fatal("complete snapshot did not delete the absent container")
			}
		})
	}
}

func TestContainerControllerIndependentOfGetters(t *testing.T) {
	useContainerdForTest(t)
	store := newContainerStore()
	controller := newContainerController(store, nil)
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var mu sync.Mutex
	list := runningPodListForTest(first)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	controller.fetch = func(ctx context.Context) (corev1.PodList, error) {
		once.Do(func() {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		mu.Lock()
		defer mu.Unlock()
		return list, nil
	}
	controller.resolve = func(id string, _ *corev1.Container, _ *corev1.ContainerStatus, _ *corev1.Pod) (*containerRecord, error) {
		return containerRecordForTest(id), nil
	}
	controller.start()
	t.Cleanup(func() { controller.cancel(); <-controller.done })
	sub := subscribeForTest(t, store)
	<-entered
	mu.Lock()
	list = runningPodListForTest(first, second)
	mu.Unlock()
	controller.request(second, false)
	close(release)
	waitContainerViewForTest(t, sub, 2)
	mu.Lock()
	list = runningPodListForTest(second)
	mu.Unlock()
	controller.request(first, true)
	timeout := time.After(time.Second)
	for {
		select {
		case <-sub.Notify():
		case <-timeout:
			t.Fatal("container deletion required a getter")
		}
		update, err := sub.DrainEvents()
		if err != nil {
			t.Fatal(err)
		}
		if update.Mode == ContainerUpdateFull && len(update.Events) == 1 {
			return
		}
		for _, event := range update.Events {
			if event.Kind == ContainerDeleted && event.Container.Key.ID == first {
				return
			}
		}
	}
}

func waitContainerViewForTest(t *testing.T, sub *ContainerSubscription, count int) {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case <-sub.Notify():
		case <-timeout:
			t.Fatal("container view did not become available")
		}
		update, err := sub.DrainEvents()
		if errors.Is(err, ErrContainersUnavailable) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if update.Mode == ContainerUpdateFull && len(update.Events) == count {
			return
		}
	}
}

func TestContainerControllerScopeAndPartialFailure(t *testing.T) {
	useContainerdForTest(t)
	first, second, sidecar, initID := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	list := runningPodListForTest(first, second)
	list.Items[0].Status.ContainerStatuses[1].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
	always := corev1.ContainerRestartPolicyAlways
	list.Items[0].Spec.InitContainers = []corev1.Container{{Name: sidecar, RestartPolicy: &always}, {Name: initID}}
	list.Items[0].Status.InitContainerStatuses = runningPodListForTest(sidecar, initID).Items[0].Status.ContainerStatuses
	store := newTestContainerStore()
	c := newContainerController(store, nil)
	c.fetch = func(context.Context) (corev1.PodList, error) { return list, nil }
	counts := make(map[string]int)
	c.resolve = func(id string, _ *corev1.Container, _ *corev1.ContainerStatus, _ *corev1.Pod) (*containerRecord, error) {
		counts[id]++
		return containerRecordForTest(id), nil
	}
	snapshot, err, retry := c.refresh(t.Context(), nil, true)
	if err != nil || retry || len(snapshot.records) != 2 || snapshot.records[first] == nil || snapshot.records[sidecar] == nil {
		t.Fatalf("scope=%v, err=%v", snapshot.records, err)
	}
	store.commit(snapshot, err)
	snapshot, err, _ = c.refresh(t.Context(), map[string]bool{sidecar: false}, false)
	if err != nil || counts[first] != 1 || counts[sidecar] != 2 {
		t.Fatal("increment resolved unrelated containers")
	}
	store.commit(snapshot, err)
	c.fetch = func(context.Context) (corev1.PodList, error) { return corev1.PodList{}, errors.New("query failed") }
	snapshot, err, retry = c.refresh(t.Context(), nil, false)
	store.commit(snapshot, err)
	if err == nil || !retry || len(store.records) != 2 {
		t.Fatal("failed query deleted cached containers")
	}
}

func TestContainerControllerReadinessRetriesAreBounded(t *testing.T) {
	useContainerdForTest(t)
	id := strings.Repeat("a", 64)
	store := newTestContainerStore()
	c := newContainerController(store, nil)
	c.fetch = func(context.Context) (corev1.PodList, error) { return runningPodListForTest(id), nil }
	attempts := 0
	c.resolve = func(string, *corev1.Container, *corev1.ContainerStatus, *corev1.Pod) (*containerRecord, error) {
		attempts++
		return nil, errors.New("init pid not ready")
	}
	for i := 0; i < 4; i++ {
		snapshot, err, retry := c.refresh(t.Context(), nil, i == 0)
		store.commit(snapshot, err)
		if err == nil || retry != (i < 2) {
			t.Fatalf("attempt %d: err=%v retry=%t", i, err, retry)
		}
	}
	if attempts != 3 {
		t.Fatalf("attempts=%d", attempts)
	}
	c.resolve = func(string, *corev1.Container, *corev1.ContainerStatus, *corev1.Pod) (*containerRecord, error) {
		return containerRecordForTest(id), nil
	}
	snapshot, err, retry := c.refresh(t.Context(), map[string]bool{id: false}, false)
	if err != nil || retry || snapshot.records[id] == nil {
		t.Fatal("new hint did not recover readiness")
	}
}

func TestContainerControllerShutdownCancelsFetch(t *testing.T) {
	store := newContainerStore()
	c := newContainerController(store, nil)
	entered := make(chan struct{})
	c.fetch = func(ctx context.Context) (corev1.PodList, error) {
		close(entered)
		<-ctx.Done()
		return corev1.PodList{}, ctx.Err()
	}
	c.start()
	sub := subscribeForTest(t, store)
	<-entered
	c.cancel()
	select {
	case <-c.done:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not join I/O")
	}
	if _, err := sub.DrainEvents(); !errors.Is(err, ErrContainerSubscriptionClosed) {
		t.Fatal(err)
	}
}

func TestContainerControllerDeletionBeforeKubeletUpdate(t *testing.T) {
	for _, name := range []string{"metadata available", "runtime already removed"} {
		t.Run(name, func(t *testing.T) {
			useContainerdForTest(t)
			id := strings.Repeat("a", 64)
			store := newTestContainerStore()
			c := newContainerController(store, nil)
			list := runningPodListForTest(id)
			c.fetch = func(context.Context) (corev1.PodList, error) { return list, nil }
			c.resolve = func(string, *corev1.Container, *corev1.ContainerStatus, *corev1.Pod) (*containerRecord, error) {
				return containerRecordForTest(id), nil
			}
			snapshot, err, _ := c.refresh(t.Context(), nil, true)
			store.commit(snapshot, err)
			sub := subscribeForTest(t, store)
			if _, err := sub.DrainEvents(); err != nil {
				t.Fatal(err)
			}
			if name == "runtime already removed" {
				c.resolve = func(string, *corev1.Container, *corev1.ContainerStatus, *corev1.Pod) (*containerRecord, error) {
					return nil, errors.New("init pid file no longer exists")
				}
			}
			hints := map[string]bool{id: true}
			for range 4 {
				snapshot, err, retry := c.refresh(t.Context(), hints, false)
				store.commit(snapshot, err)
				if !retry || store.records[id] == nil {
					t.Fatalf("unconfirmed deletion: retry=%t, cached=%t", retry, store.records[id] != nil)
				}
				if update, err := sub.DrainEvents(); err != nil || len(update.Events) != 0 {
					t.Fatalf("deletion hint changed the view: update=%+v, err=%v", update, err)
				}
				hints = nil
			}
			list = corev1.PodList{}
			snapshot, err, retry := c.refresh(t.Context(), nil, false)
			store.commit(snapshot, err)
			if err != nil || retry || store.records[id] != nil {
				t.Fatalf("confirmed deletion: cached=%t, retry=%t, err=%v", store.records[id] != nil, retry, err)
			}
			update, err := sub.DrainEvents()
			if err != nil || len(update.Events) != 1 || update.Events[0].Kind != ContainerDeleted || update.Events[0].Container.Key.ID != id {
				t.Fatalf("missing deletion event: update=%+v, err=%v", update, err)
			}
		})
	}
}

func TestContainerControllerUnmatchedCreationHintExpires(t *testing.T) {
	useContainerdForTest(t)
	id, unmatched := strings.Repeat("a", 64), strings.Repeat("b", 64)
	store := newTestContainerStore()
	store.commit(containerSnapshot{records: map[string]*containerRecord{id: containerRecordForTest(id)}, isComplete: true}, nil)
	sub := subscribeForTest(t, store)
	if _, err := sub.DrainEvents(); err != nil {
		t.Fatal(err)
	}
	c := newContainerController(store, nil)
	c.fetch = func(context.Context) (corev1.PodList, error) { return corev1.PodList{}, nil }
	hints := map[string]bool{unmatched: false}
	for attempt := range 4 {
		snapshot, err, retry := c.refresh(t.Context(), hints, false)
		store.commit(snapshot, err)
		if len(store.records) != 0 {
			t.Fatal("unmatched hint retained a container absent from a complete list")
		}
		if retry != (attempt < 2) || (err != nil) != (attempt < 2) {
			t.Fatalf("attempt=%d, retry=%t, err=%v", attempt, retry, err)
		}
		hints = nil
	}
	update, err := sub.DrainEvents()
	if err != nil || update.Mode != ContainerUpdateFull || len(update.Events) != 0 {
		t.Fatalf("expired hint blocked recovery: update=%+v, err=%v", update, err)
	}
}

func TestContainerControllerMetadataFailureDoesNotPreventDeletion(t *testing.T) {
	useContainerdForTest(t)
	deleted, healthy, unresolved := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	store := newTestContainerStore()
	previousView := containerView
	containerView = store
	t.Cleanup(func() { containerView = previousView })
	store.commit(containerSnapshot{records: map[string]*containerRecord{
		deleted: containerRecordForTest(deleted), healthy: containerRecordForTest(healthy),
	}, isComplete: true}, nil)
	sub := subscribeForTest(t, store)
	if _, err := sub.DrainEvents(); err != nil {
		t.Fatal(err)
	}
	c := newContainerController(store, nil)
	c.fetch = func(context.Context) (corev1.PodList, error) { return runningPodListForTest(healthy, unresolved), nil }
	c.resolve = func(string, *corev1.Container, *corev1.ContainerStatus, *corev1.Pod) (*containerRecord, error) {
		return nil, errors.New("init pid not ready")
	}
	snapshot, err, _ := c.refresh(t.Context(), nil, false)
	if err == nil || !snapshot.isComplete {
		t.Fatalf("metadata failure changed membership completeness: complete=%t, err=%v", snapshot.isComplete, err)
	}
	store.commit(snapshot, err)
	if cached, err := ContainerByID(deleted); err != nil || cached != nil {
		t.Fatalf("deleted container still available: cached=%v, err=%v", cached, err)
	}
	if store.records[healthy] == nil || store.records[unresolved] != nil {
		t.Fatal("partial metadata resolution lost a healthy container or published a nil record")
	}
	if _, err := sub.DrainEvents(); !errors.Is(err, ErrContainersUnavailable) {
		t.Fatalf("incomplete metadata view became available: %v", err)
	}
	c.resolve = func(id string, _ *corev1.Container, _ *corev1.ContainerStatus, _ *corev1.Pod) (*containerRecord, error) {
		return containerRecordForTest(id), nil
	}
	snapshot, err, _ = c.refresh(t.Context(), nil, false)
	store.commit(snapshot, err)
	update, err := sub.DrainEvents()
	if err != nil || update.Mode != ContainerUpdateFull || len(update.Events) != 2 {
		t.Fatalf("recovery did not publish a full view: update=%+v, err=%v", update, err)
	}
	for _, event := range update.Events {
		if event.Container.Key.ID == deleted {
			t.Fatal("recovery resurrected the deleted container")
		}
	}
}

func TestContainerControllerIncompleteListPreservesMetadata(t *testing.T) {
	for _, name := range []string{"request failure", "missing spec", "invalid container id"} {
		t.Run(name, func(t *testing.T) {
			useContainerdForTest(t)
			id, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
			store := newTestContainerStore()
			store.commit(containerSnapshot{records: map[string]*containerRecord{id: containerRecordForTest(id)}, isComplete: true}, nil)
			c := newContainerController(store, nil)
			list := runningPodListForTest(other)
			switch name {
			case "missing spec":
				list.Items[0].Spec.Containers = nil
			case "invalid container id":
				list.Items[0].Status.ContainerStatuses[0].ContainerID = "containerd://invalid"
			}
			c.fetch = func(context.Context) (corev1.PodList, error) {
				if name == "request failure" {
					return corev1.PodList{}, errors.New("kubelet unavailable")
				}
				return list, nil
			}
			snapshot, err, _ := c.refresh(t.Context(), nil, false)
			if err == nil || snapshot.isComplete {
				t.Fatalf("invalid list accepted: complete=%t, err=%v", snapshot.isComplete, err)
			}
			store.commit(snapshot, err)
			if store.records[id] == nil {
				t.Fatal("incomplete list deleted cached metadata")
			}
		})
	}
}

func TestContainerControllerReconcilesWithoutHint(t *testing.T) {
	useContainerdForTest(t)
	id := strings.Repeat("a", 64)
	store := newContainerStore()
	c := newContainerController(store, nil)
	c.resyncInterval = 25 * time.Millisecond
	var mu sync.Mutex
	list := runningPodListForTest(id)
	c.fetch = func(context.Context) (corev1.PodList, error) {
		mu.Lock()
		defer mu.Unlock()
		return list, nil
	}
	c.resolve = func(string, *corev1.Container, *corev1.ContainerStatus, *corev1.Pod) (*containerRecord, error) {
		return containerRecordForTest(id), nil
	}
	c.start()
	t.Cleanup(func() { c.cancel(); <-c.done })
	sub := subscribeForTest(t, store)
	waitContainerViewForTest(t, sub, 1)
	mu.Lock()
	list = corev1.PodList{}
	mu.Unlock()
	select {
	case <-sub.Notify():
	case <-time.After(2 * time.Second):
		t.Fatal("missing CSS hint prevented periodic reconciliation")
	}
	update, err := sub.DrainEvents()
	if err != nil || len(update.Events) != 1 || update.Events[0].Kind != ContainerDeleted || update.Events[0].Container.Key.ID != id {
		t.Fatalf("missing deletion event: update=%+v, err=%v", update, err)
	}
}

func TestReleaseManagerClearsPreviousKubeletRecords(t *testing.T) {
	store := newContainerStore()
	store.records["old"] = &containerRecord{}
	controller := newContainerController(store, nil)
	entered := make(chan struct{})
	controller.fetch = func(ctx context.Context) (corev1.PodList, error) {
		close(entered)
		<-ctx.Done()
		return corev1.PodList{}, ctx.Err()
	}

	containerManagerMu.Lock()
	if containerManager != nil {
		containerManagerMu.Unlock()
		t.Fatal("another container manager is running")
	}
	containerManager = controller
	previous := kubeletPodListRunningEnabled.Swap(true)
	controller.start()
	containerManagerMu.Unlock()
	t.Cleanup(func() {
		ReleaseManager()
		kubeletPodListRunningEnabled.Store(previous)
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("controller did not start fetching pods")
	}

	ReleaseManager()
	select {
	case <-controller.done:
	default:
		t.Fatal("release returned before the pending fetch exited")
	}
	if KubeletPodListRunningEnabled() {
		t.Fatal("kubelet discovery remained enabled after release")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.isActive || len(store.records) != 0 || !errors.Is(store.err, ErrContainerManagerDisabled) {
		t.Fatalf("released store: active=%t, records=%d, err=%v", store.isActive, len(store.records), store.err)
	}
}
