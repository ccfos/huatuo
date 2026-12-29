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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ccfos/huatuo/internal/procfs"
)

type testProcess struct {
	pid        int
	executable string
	ppid       int
	cmdline    []string
}

func TestExecutableFilterValidate(t *testing.T) {
	tests := []struct {
		name    string
		filter  executableFilter
		wantErr bool
	}{
		{
			name:   "exact name",
			filter: executableFilter{ExecutableName: "java"},
		},
		{
			name:   "name prefix",
			filter: executableFilter{ExecutablePrefix: "python"},
		},
		{
			name:    "missing name",
			filter:  executableFilter{},
			wantErr: true,
		},
		{
			name: "ambiguous name",
			filter: executableFilter{
				ExecutableName:   "java",
				ExecutablePrefix: "java",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.filter.validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("executableFilter.validate() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestFindProcessesMatchesExactExecutableName(t *testing.T) {
	root, procFS := newTestProcFS(t)
	writeTestProcess(t, root, testProcess{pid: 100, executable: "/usr/bin/java", ppid: 1})
	writeTestProcess(t, root, testProcess{pid: 101, executable: "/usr/bin/javac", ppid: 1})

	got, err := findProcessesInFS(
		[]int32{100, 101},
		procFS,
		root,
		executableFilter{ExecutableName: "java"},
	)
	if err != nil {
		t.Fatalf("findProcessesInFS() error = %v", err)
	}
	want := map[int][]int{100: {100}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("findProcessesInFS() = %v, want %v", got, want)
	}
}

func TestFindProcessesIsolatesUnreadableRoot(t *testing.T) {
	root, procFS := newTestProcFS(t)
	marked := filepath.Join(root, "ruby (deleted)")
	if err := os.WriteFile(marked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestProcess(t, root, testProcess{pid: 100, executable: marked, ppid: 1})
	// ENOTDIR makes lookup fail even when tests run as root.
	if err := os.WriteFile(filepath.Join(root, "100", "root"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestProcess(t, root, testProcess{pid: 101, executable: "/usr/bin/python3", ppid: 1})
	got, err := findProcessesInFS([]int32{100, 101}, procFS, root, executableFilter{ExecutablePrefix: "python"})
	if err != nil || !reflect.DeepEqual(got, map[int][]int{101: {101}}) {
		t.Fatalf("findProcessesInFS() = %v, %v, want only PID 101", got, err)
	}
	// The reader can still identify the literal name by inode even though the
	// target root is unreadable. It must not match the shortened name.
	got, err = findProcessesInFS([]int32{100}, procFS, root, executableFilter{ExecutableName: "ruby"})
	if err != nil || len(got) != 0 {
		t.Fatalf("shortened match = %v, %v, want none", got, err)
	}
	got, err = findProcessesInFS([]int32{100}, procFS, root, executableFilter{ExecutableName: "ruby (deleted)"})
	if err != nil || !reflect.DeepEqual(got, map[int][]int{100: {100}}) {
		t.Fatalf("literal match = %v, %v, want PID 100", got, err)
	}
}

func TestFindProcessesMatchesUnlinkedExecutable(t *testing.T) {
	root, procFS := newTestProcFS(t)
	javaPath := filepath.Join(root, "usr", "bin", "java")
	writeTestProcess(t, root, testProcess{pid: 100, executable: javaPath + " (deleted)", ppid: 1})

	got, err := findProcessesInFS(
		[]int32{100},
		procFS,
		root,
		executableFilter{
			ExecutableName: "java",
			ExecutablePath: javaPath,
		},
	)
	if err != nil {
		t.Fatalf("findProcessesInFS() error = %v", err)
	}
	want := map[int][]int{100: {100}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("findProcessesInFS() = %v, want %v", got, want)
	}
}

func TestFindProcessesMatchesExactCommandLineArgument(t *testing.T) {
	root, procFS := newTestProcFS(t)
	writeTestProcess(t, root, testProcess{
		pid:        100,
		executable: "/usr/bin/python3",
		ppid:       1,
		cmdline:    []string{"/usr/bin/python3", "/app/main.py"},
	})
	writeTestProcess(t, root, testProcess{
		pid:        101,
		executable: "/usr/bin/python3",
		ppid:       1,
		cmdline:    []string{"/usr/bin/python3", "/app/main.py.backup"},
	})

	got, err := findProcessesInFS(
		[]int32{100, 101},
		procFS,
		root,
		executableFilter{
			ExecutablePrefix: "python",
			ExecutablePath:   "/app/main.py",
		},
	)
	if err != nil {
		t.Fatalf("findProcessesInFS() error = %v", err)
	}
	want := map[int][]int{100: {100}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("findProcessesInFS() = %v, want %v", got, want)
	}
}

func TestFindProcessesMatchesPlatformPythonExecutable(t *testing.T) {
	root, procFS := newTestProcFS(t)
	writeTestProcess(t, root, testProcess{pid: 100, executable: "/usr/libexec/platform-python3.6", ppid: 1})
	writeTestProcess(t, root, testProcess{pid: 101, executable: "/usr/libexec/platform-python", ppid: 1})
	writeTestProcess(t, root, testProcess{pid: 102, executable: "/usr/bin/git", ppid: 1})

	got, err := findProcessesInFS(
		[]int32{100, 101, 102},
		procFS,
		root,
		executableFilter{ExecutablePrefix: "python"},
	)
	if err != nil {
		t.Fatalf("findProcessesInFS() error = %v", err)
	}
	want := map[int][]int{100: {100}, 101: {101}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("findProcessesInFS() = %v, want %v", got, want)
	}
}

func TestFindProcessesSkipsExitedProcess(t *testing.T) {
	root, procFS := newTestProcFS(t)
	writeTestProcess(t, root, testProcess{pid: 100, executable: "/usr/bin/java", ppid: 1})
	statPath := filepath.Join(root, "100", "stat")
	if err := os.Remove(statPath); err != nil {
		t.Fatalf("Remove(%q) error = %v", statPath, err)
	}

	got, err := findProcessesInFS(
		[]int32{100},
		procFS,
		root,
		executableFilter{ExecutableName: "java"},
	)
	if err != nil {
		t.Fatalf("findProcessesInFS() error = %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("findProcessesInFS() = %v, want empty result", got)
	}
}

func TestFindProcessesReturnsStatParseError(t *testing.T) {
	root, procFS := newTestProcFS(t)
	writeTestProcess(t, root, testProcess{pid: 100, executable: "/usr/bin/java", ppid: 1})
	statPath := filepath.Join(root, "100", "stat")
	if err := os.WriteFile(statPath, []byte("invalid stat"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", statPath, err)
	}

	_, err := findProcessesInFS(
		[]int32{100},
		procFS,
		root,
		executableFilter{ExecutableName: "java"},
	)
	if err == nil {
		t.Fatal("findProcessesInFS() error = nil, want stat parse error")
	}
}

func TestFindProcessesUsesTheGivenProcRoot(t *testing.T) {
	root, procFS := newTestProcFS(t)
	javaPath := filepath.Join(root, "usr", "bin", "java")
	if err := os.MkdirAll(filepath.Dir(javaPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", filepath.Dir(javaPath), err)
	}
	if err := os.WriteFile(javaPath+" (deleted)", nil, 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", javaPath+" (deleted)", err)
	}
	writeTestProcess(t, root, testProcess{pid: 100, executable: javaPath + " (deleted)", ppid: 1})
	if err := os.Symlink("/", filepath.Join(root, "100", "root")); err != nil {
		t.Fatalf("Symlink(root) error = %v", err)
	}

	// The literal file exists only in the test tree. Resolving the marker
	// against the default proc mount would drop it and report the wrong name.
	got, err := findProcessesInFS(
		[]int32{100},
		procFS,
		root,
		executableFilter{ExecutableName: "java (deleted)"},
	)
	if err != nil {
		t.Fatalf("findProcessesInFS() error = %v", err)
	}
	want := map[int][]int{100: {100}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("findProcessesInFS() = %v, want %v", got, want)
	}
}

func TestGroupProcessesByRootTraversesAllAncestors(t *testing.T) {
	processes := []procInfo{
		{pid: 100, ppid: 1},
		{pid: 101, ppid: 100},
		{pid: 102, ppid: 101},
		{pid: 200, ppid: 1},
	}
	got, err := groupProcessesByRoot(processes)
	if err != nil {
		t.Fatalf("groupProcessesByRoot() error = %v", err)
	}
	want := map[int][]int{
		100: {100, 101, 102},
		200: {200},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("groupProcessesByRoot() = %v, want %v", got, want)
	}
}

func TestGroupProcessesByRootRejectsParentCycle(t *testing.T) {
	processes := []procInfo{
		{pid: 100, ppid: 101},
		{pid: 101, ppid: 100},
	}

	if _, err := groupProcessesByRoot(processes); err == nil {
		t.Fatal("groupProcessesByRoot() error = nil, want parent cycle error")
	}
}

func newTestProcFS(t *testing.T) (string, procfs.FS) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "proc")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", root, err)
	}
	procFS, err := procfs.NewFS(root)
	if err != nil {
		t.Fatalf("procfs.NewFS(%q) error = %v", root, err)
	}

	return root, procFS
}

func writeTestProcess(t *testing.T, root string, process testProcess) {
	t.Helper()
	processPath := filepath.Join(root, fmt.Sprintf("%d", process.pid))
	if err := os.MkdirAll(processPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", processPath, err)
	}
	if err := os.Symlink(process.executable, filepath.Join(processPath, "exe")); err != nil {
		t.Fatalf("Symlink(%q) error = %v", process.executable, err)
	}

	stat := fmt.Sprintf("%d (%s) S %d ", process.pid, filepath.Base(process.executable), process.ppid) +
		strings.Repeat("0 ", 40)
	statPath := filepath.Join(processPath, "stat")
	if err := os.WriteFile(statPath, []byte(stat), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", statPath, err)
	}

	if len(process.cmdline) == 0 {
		return
	}
	cmdline := strings.Join(process.cmdline, "\x00") + "\x00"
	cmdlinePath := filepath.Join(processPath, "cmdline")
	if err := os.WriteFile(cmdlinePath, []byte(cmdline), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", cmdlinePath, err)
	}
}

func TestFindProcessesSkipsUnrelatedMarkedPython(t *testing.T) {
	root, fs := newTestProcFS(t)
	original := filepath.Join(root, "python3")
	marked := original + procfs.DeletedMarker
	// Simulate a path that cannot be traversed even when running as root.
	// Reading the procfs link still works, but stat would fail with ELOOP.
	if err := os.Symlink(marked, marked); err != nil {
		t.Fatal(err)
	}
	writeTestProcess(t, root, testProcess{pid: 100, executable: marked, ppid: 1, cmdline: []string{original, "/other.py"}})

	writeTestProcess(t, root, testProcess{pid: 101, executable: "/app/python", ppid: 1})
	filter := executableFilter{ExecutablePrefix: "python", ExecutablePath: "/app/python"}
	got, err := findProcessesInFS([]int32{100, 101}, fs, root, filter)
	if err != nil || !reflect.DeepEqual(got, map[int][]int{101: {101}}) {
		t.Fatalf("unrelated path: got %v, %v", got, err)
	}
	filter.ExecutablePath = original
	if _, err := findProcessesInFS([]int32{100}, fs, root, filter); err == nil {
		t.Fatal("expected error resolving the requested path")
	}
}

// The kernel reports identical exe links for both processes. Start via PATH
// with a relative or overridden argv[0] so neither is the absolute path.
func TestFindProcessesDistinguishesHardLinkLaunchPaths(t *testing.T) {
	image, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"java", "python3"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			original := filepath.Join(dir, name)
			linked := original + procfs.DeletedMarker
			if err := os.WriteFile(original, image, 0o700); err != nil {
				t.Fatal(err)
			}
			start := func(file string) int32 {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), file, "30")
				if name == "python3" {
					cmd.Args[0] = "custom-launcher"
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
				return int32(cmd.Process.Pid)
			}
			first := start(name)
			if err := os.Link(original, linked); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(original); err != nil {
				t.Fatal(err)
			}
			second := start(filepath.Base(linked))
			for pid, want := range map[int32]string{first: original, second: linked} {
				if err := validateExpectedExecPath([]int{int(pid)}, want); err != nil {
					t.Fatal(err)
				}
			}
			if err := validateExpectedExecPath([]int{int(first)}, linked); err != nil {
				t.Fatal(err)
			}
			if err := validateExpectedExecPath([]int{int(second)}, original); err == nil {
				t.Fatal("literal executable matched shortened path")
			}
			for _, path := range []string{"", original, linked} {
				filter := executableFilter{ExecutableName: name, ExecutablePath: path}
				if name == "python3" {
					filter = executableFilter{ExecutablePrefix: "python", ExecutablePath: path}
				}
				if path == linked && name == "java" {
					filter.ExecutableName += procfs.DeletedMarker
				}
				want := map[int][]int{int(first): {int(first)}}
				if path == linked {
					want[int(second)] = []int{int(second)}
				} else if path == "" && name == "python3" {
					want[int(second)] = []int{int(second)}
				}
				got, err := findProcesses([]int32{first, second}, filter)
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("path %q: got %v, %v, want %v", path, got, err, want)
				}
			}
		})
	}
}
