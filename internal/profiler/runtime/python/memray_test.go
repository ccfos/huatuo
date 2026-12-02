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

package python

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPythonVersion(t *testing.T) {
	version := PythonVersion{Major: 3, Minor: 9}
	if got := version.String(); got != "3.9" {
		t.Fatalf("String() = %q, want %q", got, "3.9")
	}
	if got := version.RuntimeKey(); got != "py3.9" {
		t.Fatalf("RuntimeKey() = %q, want %q", got, "py3.9")
	}
}

func TestListMemrayRuntimePaths(t *testing.T) {
	bundle := t.TempDir()
	pythonPath := filepath.Join(bundle, "runtimes", "py3.9", "python")
	if err := os.MkdirAll(filepath.Join(pythonPath, "memray"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bundle, "runtimes", "incomplete"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := listMemrayRuntimePaths(bundle)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"py3.9": pythonPath}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listMemrayRuntimePaths() = %#v, want %#v", got, want)
	}
}

func TestResolveMemrayPythonPathRejectsUnknownVersion(t *testing.T) {
	for _, layout := range []string{"legacy", "single runtime", "multiple runtimes"} {
		t.Run(layout, func(t *testing.T) {
			bundle := t.TempDir()
			paths := []string{"python/memray"}
			if layout != "legacy" {
				paths = []string{"runtimes/py3.9/python/memray"}
			}
			if layout == "multiple runtimes" {
				paths = append(paths, "runtimes/py3.12/python/memray")
			}
			for _, path := range paths {
				if err := os.MkdirAll(filepath.Join(bundle, path), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// The Go test process has neither a mapped libpython nor a Python
			// executable name. Installed bundles cannot establish its Python ABI.
			path, _, known, err := ResolveMemrayPythonPath(os.Getpid(), bundle)
			if err == nil || path != "" || known || !strings.Contains(err.Error(), "cannot detect target Python version") {
				t.Fatalf("ResolveMemrayPythonPath() = %q, known=%v, %v, want unknown-version rejection", path, known, err)
			}
		})
	}
}

func TestMemrayRelativePathsUseProfilerWorkingDirectory(t *testing.T) {
	profilerDir, targetDir := t.TempDir(), t.TempDir()
	want := filepath.Join(profilerDir, "bundle", "python")
	if err := os.MkdirAll(filepath.Join(want, "memray"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(profilerDir)
	bundle, err := ResolveMemrayBundlePath("bundle")
	if err != nil || bundle != filepath.Dir(want) {
		t.Fatalf("ResolveMemrayBundlePath() = %q, %v, want %q", bundle, err, filepath.Dir(want))
	}
	targetPath, err := EnsureMemrayPython(t.Context(), os.Getpid(), "bundle/python", "", "", PythonVersion{}, false)
	if err != nil || targetPath != want {
		t.Fatalf("EnsureMemrayPython() = %q, %v, want %q", targetPath, err, want)
	}
	t.Chdir(targetDir)
	if _, err := os.Stat(filepath.Join(targetPath, "memray")); err != nil {
		t.Fatalf("runtime path depends on the target working directory: %v", err)
	}
}

func TestMemrayRuntimeVisibilityUsesTargetRoot(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "runtime.so"), []byte("runtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		root    string
		uid     uint64
		visible bool
	}{
		{name: "shared root", root: "/", uid: uint64(os.Geteuid()), visible: true},
		{name: "private runtime in shared root", root: "/", uid: uint64(os.Geteuid()) + 1},
		{name: "different root", root: t.TempDir(), uid: uint64(os.Geteuid())},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := os.OpenRoot(test.root)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			visible, err := memrayRuntimeVisible(source, root, test.uid)
			if err != nil || visible != test.visible {
				t.Fatalf("memrayRuntimeVisible() = %v, %v, want %v", visible, err, test.visible)
			}
		})
	}
}

func TestMemrayRuntimeVisibilityChecksTargetReadAccess(t *testing.T) {
	bundle, err := os.MkdirTemp("/tmp", "huatuo-memray-visible-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(bundle)
	source := filepath.Join(bundle, "python")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0o755); err != nil { // #nosec G302 -- publish the test directory.
		t.Fatal(err)
	}
	filePath := filepath.Join(source, "runtime.py")
	if err := os.WriteFile(filePath, []byte("# runtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	otherUID := uint64(os.Geteuid()) + 1
	check := func(want bool) {
		t.Helper()
		visible, err := memrayRuntimeVisible(source, root, otherUID)
		if err != nil || visible != want {
			t.Fatalf("runtime access for another UID: %t, %v; want %t", visible, err, want)
		}
	}
	check(false)                                    // The private bundle ancestor prevents traversal.
	if err := os.Chmod(bundle, 0o755); err != nil { // #nosec G302 -- allow test traversal.
		t.Fatal(err)
	}
	check(false)                                      // The runtime file itself is still private.
	if err := os.Chmod(filePath, 0o644); err != nil { // #nosec G302 -- model a readable bundle file.
		t.Fatal(err)
	}
	check(true)
}

func TestEnsureMemrayPythonChroot(t *testing.T) {
	if rootPath := os.Getenv("HUATUO_MEMRAY_TEST_CHROOT"); rootPath != "" {
		if err := unix.Chroot(rootPath); err != nil {
			if err == unix.EPERM {
				os.Exit(77)
			}
			t.Fatal(err)
		}
		if err := os.Chdir("/"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stdout.WriteString("ready\n"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rootPath := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, executable, "-test.run=^TestEnsureMemrayPythonChroot$")
	child.Env = append(os.Environ(), "HUATUO_MEMRAY_TEST_CHROOT="+rootPath)
	child.Stderr = os.Stderr
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	if ready, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || ready != "ready\n" {
		var exitErr *exec.ExitError
		if errors.As(child.Wait(), &exitErr) && exitErr.ExitCode() == 77 {
			t.Skip("chroot requires CAP_SYS_CHROOT")
		}
		t.Fatalf("chroot child readiness = %q, %v", ready, err)
	}
	agentNamespace, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	targetNamespace, err := os.Readlink("/proc/" + strconv.Itoa(child.Process.Pid) + "/ns/mnt")
	if err != nil || agentNamespace != targetNamespace {
		t.Fatalf("child mount namespace = %q, %v, want %q", targetNamespace, err, agentNamespace)
	}
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "memray"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"_inject.abi3.so": "memray_schedule_client_direct",
		"_memray.so":      "extension",
	} {
		if err := os.WriteFile(filepath.Join(source, "memray", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pythonPath, err := EnsureMemrayPython(t.Context(), child.Process.Pid, source, "", "_inject.abi3.so", PythonVersion{3, 12}, true)
	if err != nil || !strings.HasPrefix(pythonPath, "/tmp/memray/py3.12/") {
		t.Fatalf("EnsureMemrayPython() = %q, %v, want a staged target-visible path", pythonPath, err)
	}
	data, err := os.ReadFile(filepath.Join(rootPath, strings.TrimPrefix(pythonPath, "/"), "memray", "_memray.so"))
	if err != nil || string(data) != "extension" {
		t.Fatalf("runtime inside the chroot = %q, %v", data, err)
	}
	reusedPath, err := EnsureMemrayPython(t.Context(), child.Process.Pid, source, "", "_inject.abi3.so", PythonVersion{3, 12}, true)
	if err != nil || reusedPath != pythonPath {
		t.Fatalf("chroot runtime reuse = %q, %v, want %q", reusedPath, err, pythonPath)
	}
}

func openTestMemrayRuntime(t *testing.T, path string) *os.File {
	t.Helper()
	runtime, err := openMemrayRuntime(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func TestMemrayRuntimeRejectsSourceLinks(t *testing.T) {
	for _, name := range []string{"relative file", "absolute file", "directory", "runtime root"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			source := filepath.Join(parent, "python")
			if err := os.MkdirAll(filepath.Join(source, "memray"), 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(source, "dependency.py")
			if err := os.WriteFile(file, []byte("# dependency"), 0o600); err != nil {
				t.Fatal(err)
			}
			link, target := filepath.Join(source, "link"), "dependency.py"
			switch name {
			case "absolute file":
				target = file
			case "directory":
				target = "memray"
			case "runtime root":
				link, target = filepath.Join(parent, "linked-python"), "python"
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if name == "runtime root" {
				source = link
			}
			if _, err := EnsureMemrayPython(t.Context(), os.Getpid(), source, "", "", PythonVersion{}, false); err == nil {
				t.Fatal("host runtime accepted a source link")
			}
			if name == "runtime root" {
				if runtime, err := openMemrayRuntime(source); err == nil {
					_ = runtime.Close()
					t.Fatal("opened a symlink as the source runtime root")
				}
				return
			}
			runtime := openTestMemrayRuntime(t, source)
			if _, err := memrayRuntimeContentID(runtime, false); err == nil {
				t.Fatal("runtime fingerprint accepted a source link")
			}
			destination, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer destination.Close()
			if err := copyMemrayRuntime(runtime, destination, maxMemrayCacheBytes); err == nil {
				t.Fatal("runtime copy accepted a source link")
			}
		})
	}
}

func TestSelectMemrayInjector(t *testing.T) {
	const (
		abi3Injector = "_inject.abi3.so"
		py39Injector = "_inject.cpython-39-x86_64-linux-gnu.so"
		py37Injector = "_inject.cpython-37m-x86_64-linux-gnu.so"
	)
	for _, test := range []struct {
		name    string
		version PythonVersion
		known   bool
		files   []string
		want    string
	}{
		{"exact before abi3", PythonVersion{3, 9}, true, []string{abi3Injector, py39Injector}, py39Injector},
		{"legacy pymalloc tag", PythonVersion{3, 7}, true, []string{py37Injector}, py37Injector},
		{"stable ABI minimum", PythonVersion{3, 7}, true, []string{abi3Injector}, abi3Injector},
		{"stable ABI fallback", PythonVersion{3, 8}, true, []string{abi3Injector, py39Injector}, abi3Injector},
		{"wrong version", PythonVersion{3, 8}, true, []string{py39Injector}, ""},
		{"near version", PythonVersion{3, 9}, true, []string{"_inject.cpython-390-x86_64-linux-gnu.so"}, ""},
		{"free threaded tag", PythonVersion{3, 13}, true, []string{"_inject.cpython-313t-x86_64-linux-gnu.so"}, ""},
		{"unversioned", PythonVersion{3, 9}, true, []string{"_inject.so"}, ""},
		{"below stable ABI minimum", PythonVersion{3, 6}, true, []string{abi3Injector}, ""},
		{"different major", PythonVersion{4, 0}, true, []string{abi3Injector}, ""},
		{"unknown legacy runtime", PythonVersion{}, false, []string{abi3Injector, py39Injector}, ""},
		{"unknown stable ABI runtime", PythonVersion{}, false, []string{abi3Injector}, ""},
		{"missing", PythonVersion{3, 9}, true, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			pythonPath := t.TempDir()
			memrayPath := filepath.Join(pythonPath, "memray")
			if err := os.Mkdir(memrayPath, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range test.files {
				if err := os.WriteFile(filepath.Join(memrayPath, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := SelectMemrayInjector(pythonPath, test.version, test.known)
			if test.want == "" {
				if err == nil || got != "" {
					t.Fatalf("SelectMemrayInjector() = %q, %v, want error", got, err)
				}
				if !test.known {
					if !strings.Contains(err.Error(), "known target Python version") {
						t.Fatalf("unexpected unknown-version error: %v", err)
					}
					return
				}
				if len(test.files) > 0 && (!strings.Contains(err.Error(), test.version.String()) ||
					!strings.Contains(err.Error(), test.files[0])) {
					t.Fatalf("error must identify target version and available injector: %v", err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("SelectMemrayInjector() = %q, %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestStageMemrayRuntimeConfinesPaths(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "memray"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"_inject.abi3.so": "memray_schedule_client_direct",
		"_memray.so":      "extension",
	} {
		if err := os.WriteFile(filepath.Join(source, "memray", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtime := openTestMemrayRuntime(t, source)
	contentID, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		link      string
		target    string
		wantError bool
	}{
		{name: "ordinary"},
		{name: "relative within root", link: "tmp", target: "scratch"},
		{name: "absolute parent", link: "tmp", target: "absolute", wantError: true},
		{name: "relative escape", link: "tmp", target: "outside", wantError: true},
		{name: "absolute bundle", link: "tmp/memray", target: "absolute", wantError: true},
		{name: "absolute runtime", link: "tmp/memray/python", target: "absolute", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rootPath, outside := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(rootPath, "scratch"), 0o755); err != nil {
				t.Fatal(err)
			}
			if test.link != "" {
				link := filepath.Join(rootPath, test.link)
				if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
					t.Fatal(err)
				}
				target := test.target
				switch target {
				case "absolute":
					target = outside
				case "outside":
					var err error
					target, err = filepath.Rel(filepath.Dir(link), outside)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(rootPath)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			err = stageMemrayRuntime(t.Context(), runtime, root, "tmp/memray", "tmp/memray/python", "_inject.abi3.so", contentID)
			if (err != nil) != test.wantError {
				t.Fatalf("stageMemrayRuntime() = %v, wantError %v", err, test.wantError)
			}
			if !test.wantError {
				if !stagedMemrayRuntimeValid(root, "tmp/memray/python", "_inject.abi3.so", contentID) {
					t.Fatal("staged runtime is invalid")
				}
				if err := stageMemrayRuntime(t.Context(), runtime, root, "tmp/memray", "tmp/memray/python", "_inject.abi3.so", contentID); err != nil {
					t.Fatalf("reuse runtime: %v", err)
				}
			}
			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("staging wrote outside the target root: %v", entries)
			}
		})
	}
}

func TestStageMemrayRuntimeVerifiesCachedContents(t *testing.T) {
	const cachedDependency = "__pycache__/dependency.cpython.pyc"
	source := t.TempDir()
	files := map[string]string{
		"memray/_inject.abi3.so": "memray_schedule_client_direct",
		"memray/_memray.so":      "extension",
		"dependency.py":          "# dependency",
	}
	for path, content := range files {
		path = filepath.Join(source, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtime := openTestMemrayRuntime(t, source)
	contentID, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		path      string
		content   string
		mode      os.FileMode
		remove    bool
		wantError bool
	}{
		{name: "unchanged"},
		{name: "truncated extension", path: "memray/_memray.so", wantError: true},
		{name: "replaced injector", path: "memray/_inject.abi3.so", content: "memray_schedule_client_direct changed", wantError: true},
		{name: "missing dependency", path: "dependency.py", remove: true, wantError: true},
		{name: "same size changed dependency", path: "dependency.py", content: "# DEPENDENCY", wantError: true},
		{name: "unreadable dependency", path: "dependency.py", mode: 0o600, wantError: true},
		{name: "unsearchable package", path: "memray", mode: 0o700, wantError: true},
		{name: "extra source file", path: "unexpected.py", content: "# unexpected", wantError: true},
		{name: "regenerated bytecode", path: cachedDependency, content: "regenerated"},
		{name: "new bytecode", path: "__pycache__/dependency.cpython.opt-1.pyc", content: "optimized"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rootPath := t.TempDir()
			root, err := os.OpenRoot(rootPath)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if err := stageMemrayRuntime(t.Context(), runtime, root, "tmp/memray", "tmp/memray/python", "_inject.abi3.so", contentID); err != nil {
				t.Fatal(err)
			}
			if test.path != "" {
				stagedPython := filepath.Join(rootPath, "tmp/memray/python")
				if filepath.Dir(test.path) == "__pycache__" {
					// Python, not staging, creates the initial bytecode cache.
					bytecode := filepath.Join(stagedPython, cachedDependency)
					if err := os.Mkdir(filepath.Dir(bytecode), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(bytecode, []byte("initial bytecode"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				path := filepath.Join(stagedPython, test.path)
				if test.remove {
					err = os.Remove(path)
				} else if test.mode != 0 {
					err = os.Chmod(path, test.mode)
				} else {
					err = os.WriteFile(path, []byte(test.content), 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			err = stageMemrayRuntime(t.Context(), runtime, root, "tmp/memray", "tmp/memray/python", "_inject.abi3.so", contentID)
			if (err != nil) != test.wantError {
				t.Fatalf("cache reuse = %v, wantError %v", err, test.wantError)
			}
			if test.wantError && !strings.Contains(err.Error(), "differs from the source bundle") {
				t.Fatalf("unexpected cache validation error: %v", err)
			}
		})
	}
}

func TestStageMemrayRuntimePermissions(t *testing.T) {
	const helperEnv = "HUATUO_MEMRAY_TEST_STAGE_UMASK"
	if os.Getenv(helperEnv) == "" {
		// umask applies to the whole process, not just the current test.
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, executable, "-test.run=^TestStageMemrayRuntimePermissions$")
		child.Env = append(os.Environ(), helperEnv+"=1")
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("stage with a restrictive umask: %v\n%s", err, output)
		}
		return
	}

	previousUmask := unix.Umask(0o077)
	defer unix.Umask(previousUmask)
	source := t.TempDir()
	packagePath := filepath.Join(source, "memray")
	if err := os.Mkdir(packagePath, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"_inject.abi3.so": "memray_schedule_client_direct",
		"_memray.so":      "extension",
		"__init__.py":     "# package",
	} {
		if err := os.WriteFile(filepath.Join(packagePath, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtime := openTestMemrayRuntime(t, source)
	contentID, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	// The different-UID reader must be able to traverse the fixture root.
	rootPath, err := os.MkdirTemp("/tmp", "huatuo-memray-permissions-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(rootPath)
	if err := os.Chmod(rootPath, 0o755); err != nil { // #nosec G302 -- allow the different-UID reader to traverse the fixture.
		t.Fatal(err)
	}
	targetRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer targetRoot.Close()
	const cachePath = "tmp/memray"
	pythonPath := filepath.Join(cachePath, "py3.12", contentID, "python")
	stage := func() error {
		return stageMemrayRuntime(t.Context(), runtime, targetRoot, cachePath, pythonPath, "_inject.abi3.so", contentID)
	}
	if err := stage(); err != nil {
		t.Fatal(err)
	}
	const extension = "memray/_memray.so"
	for path, want := range map[string]os.FileMode{
		"tmp":                                0o755,
		cachePath:                            0o755,
		filepath.Join(cachePath, "py3.12"):   0o755,
		filepath.Dir(pythonPath):             0o755,
		pythonPath:                           0o755,
		filepath.Join(pythonPath, "memray"):  0o755,
		filepath.Join(pythonPath, extension): 0o644,
		filepath.Join(pythonPath, "memray/__init__.py"): 0o644,
	} {
		info, err := targetRoot.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != want {
			t.Fatalf("staged mode for %s = %04o, want %04o", path, mode, want)
		}
	}
	t.Run("different UID can read the runtime", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("changing to a different UID requires root")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		reader := exec.CommandContext(ctx, "/bin/cat", filepath.Join(rootPath, pythonPath, extension))
		reader.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: 65534, Gid: 65534},
		}
		output, err := reader.CombinedOutput()
		if errors.Is(err, syscall.EPERM) {
			t.Skip("test process cannot change UID")
		}
		if err != nil || string(output) != "extension" {
			t.Fatalf("read runtime as another UID: %q, %v", output, err)
		}
	})

	ancestor := filepath.Join(rootPath, filepath.Dir(pythonPath))
	if err := os.Chmod(ancestor, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := stage(); err == nil || !strings.Contains(err.Error(), "not searchable by other UIDs") {
		t.Fatalf("reuse with a private cache ancestor: %v", err)
	}
	info, err := os.Stat(ancestor)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatal("reuse widened existing cache permissions")
	}
}

func TestStageMemrayRuntimeBoundsCache(t *testing.T) {
	source := t.TempDir()
	if err := os.Mkdir(filepath.Join(source, "memray"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"_inject.abi3.so": "memray_schedule_client_direct",
		"_memray.so":      "extension",
	} {
		if err := os.WriteFile(filepath.Join(source, "memray", name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtime := openTestMemrayRuntime(t, source)
	contentID, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	cachePath := "tmp/memray"
	pythonPath := filepath.Join(cachePath, "py3.12", contentID, "python")
	if err := stageMemrayRuntime(t.Context(), runtime, root, cachePath, pythonPath, "_inject.abi3.so", contentID); err != nil {
		t.Fatal(err)
	}
	cache, err := root.OpenRoot(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	usedBytes, err := memrayTreeBytes(cache.FS(), maxMemrayCacheBytes)
	if err != nil {
		t.Fatal(err)
	}
	// Sparse contents exercise the real limit without allocating or reading 1 GiB.
	oldRuntime, err := cache.OpenFile("old-runtime.so", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer oldRuntime.Close()
	if err := oldRuntime.Truncate(maxMemrayCacheBytes - usedBytes); err != nil {
		t.Fatal(err)
	}
	if err := stageMemrayRuntime(t.Context(), runtime, root, cachePath, pythonPath, "_inject.abi3.so", contentID); err != nil {
		t.Fatalf("reuse at the cache limit: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "memray", "_memray.so"), []byte("new extension"), 0o600); err != nil {
		t.Fatal(err)
	}
	newContentID, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	newPythonPath := filepath.Join(cachePath, "py3.12", newContentID, "python")
	err = stageMemrayRuntime(t.Context(), runtime, root, cachePath, newPythonPath, "_inject.abi3.so", newContentID)
	if err == nil || !strings.Contains(err.Error(), "1 GiB") {
		t.Fatalf("staging over the cache limit: %v", err)
	}
	if _, err := root.Stat(newPythonPath); !os.IsNotExist(err) {
		t.Fatalf("rejected runtime was published: %v", err)
	}
	if !stagedMemrayRuntimeValid(root, pythonPath, "_inject.abi3.so", contentID) {
		t.Fatal("rejected upgrade changed the previous runtime")
	}
	cacheDir, err := cache.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer cacheDir.Close()
	if err := unix.Flock(int(cacheDir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = stageMemrayRuntime(waitCtx, runtime, root, cachePath, newPythonPath, "_inject.abi3.so", newContentID)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "lock Memray runtime cache tmp/memray") {
		t.Fatalf("staging did not observe the shared cache lock deadline: %v", err)
	}
	if err := unix.Flock(int(cacheDir.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentStageMemrayRuntimeReusesColdCache(t *testing.T) {
	source := t.TempDir()
	packagePath := filepath.Join(source, "memray")
	if err := os.Mkdir(packagePath, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"_inject.abi3.so": "memray_schedule_client_direct",
		"_memray.so":      "extension",
	} {
		if err := os.WriteFile(filepath.Join(packagePath, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sourceDir := openTestMemrayRuntime(t, source)
	contentID, err := memrayRuntimeContentID(sourceDir, false)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const cachePath = "tmp/memray"
	pythonPath := filepath.Join(cachePath, "py3.12", contentID, "python")
	if err := ensureMemrayPath(ctx, root, cachePath, true); err != nil {
		t.Fatal(err)
	}
	lock, err := root.Open(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			results <- stageMemrayRuntime(ctx, sourceDir, root, cachePath, pythonPath, "_inject.abi3.so", contentID)
		}()
	}
	select {
	case err := <-results:
		t.Fatalf("cold-cache staging completed before lock release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("stage or reuse shared cold cache: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if !stagedMemrayRuntimeValid(root, pythonPath, "_inject.abi3.so", contentID) {
		t.Fatal("shared cache did not publish a valid runtime")
	}
}

func TestCopyMemrayRuntimeEnforcesBudget(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "runtime.so"), []byte("runtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := copyMemrayRuntime(openTestMemrayRuntime(t, source), root, 3); err == nil {
		t.Fatal("copy exceeded its remaining byte budget")
	}
	if _, err := root.Stat("python/runtime.so"); !os.IsNotExist(err) {
		t.Fatalf("oversized file was copied: %v", err)
	}
}

func TestCopyMemrayRuntimeRejectsReplacedSourceEntries(t *testing.T) {
	for _, name := range []string{"file", "directory"} {
		t.Run(name, func(t *testing.T) {
			source, fixture := t.TempDir(), t.TempDir()
			entryPath := filepath.Join(source, name)
			replacement := filepath.Join(fixture, "replacement")
			for _, path := range []string{entryPath, replacement} {
				if name == "directory" {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(path, "fixture.py")
				}
				if err := os.WriteFile(path, []byte("# fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runtime := openTestMemrayRuntime(t, source)
			entries, err := os.ReadDir(memrayDescriptorPath(runtime))
			if err != nil || len(entries) != 1 {
				t.Fatalf("list source entries: %v, %v", entries, err)
			}
			// Retain the type discovered by the walker, then replace the name
			// before the same opener used by the copy gets to it.
			if err := os.Rename(entryPath, filepath.Join(fixture, "original")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(replacement, entryPath); err != nil {
				t.Fatal(err)
			}
			if file, _, err := openMemrayRuntimeEntry(runtime, entries[0]); err == nil {
				_ = file.Close()
				t.Fatal("opened a link replacing a discovered source entry")
			}
			destination, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer destination.Close()
			if err := copyMemrayRuntime(runtime, destination, maxMemrayCacheBytes); err == nil {
				t.Fatal("copy accepted a replaced source entry")
			}
			if _, err := destination.Lstat(filepath.Join("python", name)); !os.IsNotExist(err) {
				t.Fatalf("rejected source entry was staged: %v", err)
			}
		})
	}
}

func TestCopyMemrayRuntimePinsDirectories(t *testing.T) {
	parent, outside := t.TempDir(), t.TempDir()
	source := filepath.Join(parent, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "runtime.so"), []byte("runtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := openTestMemrayRuntime(t, source)
	contentID, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(source, filepath.Join(parent, "moved-source")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, source); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "stage")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	destination, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	moved := filepath.Join(parent, "moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if err := copyMemrayRuntime(runtime, destination, maxMemrayCacheBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(moved, "python", "runtime.so")); err != nil {
		t.Fatalf("copy did not use the opened directory: %v", err)
	}
	copied := openTestMemrayRuntime(t, filepath.Join(moved, "python"))
	if got, err := memrayRuntimeContentID(copied, false); err != nil || got != contentID {
		t.Fatalf("fingerprint of staged runtime = %q, %v; want %q", got, err, contentID)
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatal("copy followed a replaced staging path")
	}
}

func TestPythonVersionFromRuntimeNames(t *testing.T) {
	tests := []struct {
		name  string
		match []string
		want  PythonVersion
	}{
		{
			name:  "shared library",
			match: libpythonVersionRe.FindStringSubmatch("/usr/lib/libpython3.8.so.1.0"),
			want:  PythonVersion{Major: 3, Minor: 8},
		},
		{
			name:  "executable",
			match: pythonExecutableVersionRe.FindStringSubmatch("python3.9"),
			want:  PythonVersion{Major: 3, Minor: 9},
		},
		{
			name:  "debug executable",
			match: pythonExecutableVersionRe.FindStringSubmatch("python3.11d"),
			want:  PythonVersion{Major: 3, Minor: 11},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok, err := pythonVersionFromMatch(test.match)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Fatal("version was not detected")
			}
			if got != test.want {
				t.Fatalf("version = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestMemrayRuntimeKey(t *testing.T) {
	if got := memrayRuntimeKey(
		"/bundle/runtimes/py3.8/python",
		PythonVersion{},
		false,
	); got != "py3.8" {
		t.Fatalf("versioned runtime key = %q, want py3.8", got)
	}
	if got := memrayRuntimeKey(
		"/bundle/python",
		PythonVersion{Major: 3, Minor: 9},
		true,
	); got != "py3.9" {
		t.Fatalf("detected runtime key = %q, want py3.9", got)
	}
	if got := memrayRuntimeKey("/bundle/python", PythonVersion{}, false); got != "legacy" {
		t.Fatalf("legacy runtime key = %q, want legacy", got)
	}
}

func TestMemrayRuntimeContentIDChangesWithContent(t *testing.T) {
	runtimePath := t.TempDir()
	filePath := filepath.Join(runtimePath, "runtime.so")
	if err := os.WriteFile(filePath, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := openTestMemrayRuntime(t, runtimePath)
	first, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := memrayRuntimeContentID(runtime, false)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("runtime content ID did not change")
	}
}

func TestCopyMemrayRuntime(t *testing.T) {
	source := t.TempDir()
	sourceFile := filepath.Join(source, "memray", "runtime.so")
	if err := os.MkdirAll(filepath.Dir(sourceFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sourceFile, []byte("runtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	bytecodePath := filepath.Join(filepath.Dir(sourceFile), "__pycache__")
	if err := os.Mkdir(bytecodePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bytecodePath, "fixture.pyc"), []byte("cache"), 0o600); err != nil {
		t.Fatal(err)
	}

	destinationRoot, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer destinationRoot.Close()
	if err := copyMemrayRuntime(openTestMemrayRuntime(t, source), destinationRoot, maxMemrayCacheBytes); err != nil {
		t.Fatal(err)
	}
	destinationFile := filepath.Join(destinationRoot.Name(), "python", "memray", "runtime.so")
	data, err := os.ReadFile(destinationFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "runtime" {
		t.Fatalf("copied content = %q, want runtime", data)
	}
	info, err := os.Stat(destinationFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("copied mode = %o, want 644", got)
	}
	if _, err := destinationRoot.Lstat("python/memray/__pycache__"); !os.IsNotExist(err) {
		t.Fatalf("staging copied bytecode excluded from the fingerprint: %v", err)
	}
}
