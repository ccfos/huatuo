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

//go:build integration && !didi

package pod

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf/abi"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/css"
)

func TestValidateContainerRefKernelAndRuntimeBindings(t *testing.T) {
	useContainerdForTest(t)
	root := t.TempDir()
	initMu.Lock()
	previousRoot := containerdStateDir
	containerdStateDir = root
	initMu.Unlock()
	t.Cleanup(func() { initMu.Lock(); containerdStateDir = previousRoot; initMu.Unlock() })
	previousView := containerView
	containerView = newTestContainerStore()
	t.Cleanup(func() { containerView = previousView })

	id := strings.Repeat("a", 64)
	directory := filepath.Join(root, "io.containerd.runtime.v2.task", "k8s.io", id)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(directory, "init.pid")
	for _, change := range []string{"unchanged", "runtime pid", "start time", "directory", "generation", "deleted", "unavailable"} {
		t.Run(change, func(t *testing.T) {
			if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
				t.Fatal(err)
			}
			record, err := containerMemoryBinding(&Container{ID: id, InitPid: os.Getpid()})
			if err != nil {
				t.Fatal(err)
			}
			records := map[string]*containerRecord{id: record}
			containerView.commit(containerSnapshot{records: records, isComplete: true}, nil)
			ref := record.ref
			info, err := MemoryCgroupDirectory(ref)
			if err != nil || !os.SameFile(info, record.directory) {
				t.Fatalf("published directory lookup: %v", err)
			}
			switch change {
			case "runtime pid":
				if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid()+1)), 0o600); err != nil {
					t.Fatal(err)
				}
			case "start time", "directory", "generation":
				updated := *record
				if change == "directory" {
					updated.directory, err = os.Stat(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
				} else {
					updated.startTime++
				}
				containerView.commit(containerSnapshot{records: map[string]*containerRecord{id: &updated}, isComplete: true}, nil)
				if change != "generation" {
					// Use the new reference to exercise live binding validation.
					ref = updated.ref
				}
			case "deleted":
				containerView.commit(containerSnapshot{isComplete: true}, nil)
			case "unavailable":
				containerView.commit(containerSnapshot{records: records}, ErrContainersUnavailable)
			}
			err = ValidateContainerRef(ref)
			if (err == nil) != (change == "unchanged") {
				t.Fatalf("validate %s binding: %v", change, err)
			}
		})
	}
}

// Exercise the temporary CSS probe against real kernfs handles and controller state.
func TestContainerCSSProbe(t *testing.T) {
	root := cgroups.RootfsDefaultPath()
	unified := cgroups.CgroupMode() == cgroups.Unified
	if !unified {
		root = cgroups.RootFsFilePath("cpu")
	}
	if unified {
		controllers, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"cpu", "memory"} {
			if !slices.Contains(strings.Fields(string(controllers)), name) {
				t.Skipf("root has not delegated %s to child cgroups", name)
			}
		}
	} else {
		for _, name := range []string{"cpu", "memory"} {
			if _, err := os.Stat(cgroups.RootFsFilePath(name)); errors.Is(err, os.ErrNotExist) {
				t.Skipf("v1 %s hierarchy unavailable", name)
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
	newDir := func(parent, pattern string) string {
		t.Helper()
		d, err := os.MkdirTemp(parent, pattern)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(d); err != nil {
				t.Error(err)
			}
		})
		return d
	}
	fixture := newDir(root, "huatuo-probe-")
	group := func(parent, name string) string {
		t.Helper()
		if unified {
			if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+cpu +memory"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		d := filepath.Join(parent, name)
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(d); err != nil {
				t.Error(err)
			}
		})
		return d
	}
	containers := group(fixture, "kubepods")
	id := strings.Repeat("a", 64)
	a := group(group(containers, "pod"+strings.Repeat("1", 32)), id)
	b := group(group(containers, "pod"+strings.Repeat("2", 32)), id)
	var discovered []string
	if err := WalkKubeletContainerCgroups(t.Context(), fixture, func(path, containerID string) {
		if containerID != id {
			t.Fatalf("unexpected container ID %q", containerID)
		}
		discovered = append(discovered, path)
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(discovered, []string{a, b}) {
		t.Fatalf("unexpected container snapshot: %v", discovered)
	}
	obj, err := filepath.Abs("../../bpf/cgroup_css_sync.o")
	if err != nil {
		t.Fatal(err)
	}
	if err := bpf.Init(&bpf.Option{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bpf.Shutdown)
	probe, err := css.New(&css.Options{ObjectPath: obj})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := probe.Close(); err != nil {
			t.Error(err)
		}
	})
	read := func(path string) cgroups.CSSRef {
		t.Helper()
		ref, err := probe.Path(t.Context(), path, "cpu")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		id, err := cgroups.DirectoryID(dir)
		if err != nil || ref.CgroupID != id || ref.CSSAddr == 0 {
			t.Fatalf("invalid CPU CSS for %q: %+v, id=%#x, err=%v", path, ref, id, err)
		}
		return ref
	}
	if unified {
		cpu := read(a)
		memory, err := probe.Path(t.Context(), a, "memory")
		if err != nil || memory.CgroupID != cpu.CgroupID || memory.CSSAddr == cpu.CSSAddr {
			t.Fatalf("distinct memory and CPU CSS for %q: memory=%+v CPU=%+v error=%v", a, memory, cpu, err)
		}
		parent := newDir(root, "huatuo-memory-only-")
		if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+memory"), 0o600); err != nil {
			t.Fatal(err)
		}
		child := newDir(parent, strings.Repeat("a", 64))
		if _, err := probe.Path(t.Context(), child, "cpu"); !errors.Is(err, css.ErrControllerUnavailable) {
			t.Fatalf("expected missing local CPU controller, got %v", err)
		}
	} else {
		memParent := newDir(cgroups.RootFsFilePath("memory"), "huatuo-probe-")
		memPath := group(memParent, id)
		ref, err := probe.Path(t.Context(), memPath, "memory")
		if err != nil || ref.CSSAddr == 0 || ref.CgroupID == 0 {
			t.Fatalf("memory hierarchy %q: %+v, %v", memPath, ref, err)
		}
	}
	old, other := read(a), read(b)
	if old == other {
		t.Fatal("sibling paths resolved to the same CPU CSS")
	}
	var wg sync.WaitGroup
	for _, path := range []string{a, b} {
		wg.Go(func() {
			ref, err := probe.Path(t.Context(), path, "cpu")
			if err != nil || (path == a && ref != old) || (path == b && ref != other) {
				t.Errorf("concurrent CPU CSS for %q: %+v, %v", path, ref, err)
			}
		})
	}
	wg.Wait()
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(a, 0o700); err != nil {
		t.Fatal(err)
	}
	if next := read(a); next.CgroupID == old.CgroupID {
		t.Fatalf("recreated directory retained kernfs ID %#x", old.CgroupID)
	}
	t.Run("lost perf records", func(t *testing.T) {
		// Perf loss is reported on the next successful write to the same CPU ring.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		var allowed, pinned unix.CPUSet
		if err := unix.SchedGetaffinity(0, &allowed); err != nil {
			t.Fatal(err)
		}
		for cpu := 0; ; cpu++ {
			if allowed.IsSet(cpu) {
				pinned.Set(cpu)
				break
			}
		}
		if err := unix.SchedSetaffinity(0, &pinned); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := unix.SchedSetaffinity(0, &allowed); err != nil {
				t.Error(err)
			}
		}()
		notify := "cgroup.clone_children"
		if unified {
			notify = "memory.current"
		}
		n := 2 * max(os.Getpagesize(), bpf.DefaultPerfEventBufferBytes) / abi.CgroupCSSEventSize
		for range n {
			if _, err := os.ReadFile(filepath.Join(a, notify)); err != nil {
				t.Fatal(err)
			}
		}
		_, err := probe.Path(t.Context(), b, "cpu")
		if err == nil {
			t.Fatal("accepted another cgroup's records while the perf ring was full")
		}
		var lost *bpf.PerfEventSamplesLostError
		if !errors.As(err, &lost) {
			_, err = probe.Path(t.Context(), b, "cpu")
			if !errors.As(err, &lost) {
				t.Fatalf("expected reported perf loss, got %v", err)
			}
		}
		if lost.Count == 0 {
			t.Fatal("expected at least one lost sample")
		}
		if next, err := probe.Path(t.Context(), b, "cpu"); err != nil || next != other {
			t.Fatalf("unexpected identity after draining loss: %+v, %v", next, err)
		}
	})
}
