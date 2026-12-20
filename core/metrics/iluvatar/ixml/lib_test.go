// Copyright 2026 The HuaTuo Authors
// Copyright 2026 The Iluvatar CoreX Authors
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

package ixml

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func resetLibrary(t *testing.T) {
	t.Helper()
	_ = Shutdown()
	libixml.Lock()
	libixml.candidates = nil
	libixml.Unlock()
}

func compileFakeLibrary(t *testing.T, extraCFlags ...string) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("fake IXML library tests require linux")
	}
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc is required to build the fake IXML library")
	}

	dir := t.TempDir()
	out := filepath.Join(dir, "libixml.so")
	args := []string{"-shared", "-fPIC", "-o", out, filepath.Join("testdata", "fake_ixml.c")}
	args = append(args, extraCFlags...)
	cmd := exec.Command("gcc", args...)
	cmd.Dir = "."
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake library: %v\n%s", err, output)
	}
	return out
}

func useFakeLibrary(t *testing.T, path string) {
	t.Helper()
	resetLibrary(t)
	libixml.Lock()
	libixml.candidates = []string{path}
	libixml.Unlock()
}

func TestInitMissingLibrary(t *testing.T) {
	resetLibrary(t)
	libixml.Lock()
	libixml.candidates = []string{filepath.Join(t.TempDir(), "missing-libixml.so")}
	libixml.Unlock()

	err := Init()
	if err == nil {
		t.Fatal("Init() succeeded with a missing library")
	}
	if !strings.Contains(err.Error(), "failed to load IXML library") {
		t.Fatalf("Init() error = %v, want load failure", err)
	}
	if IsReady() {
		t.Fatal("library marked ready after missing library")
	}
}

func TestInitMissingSymbol(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "missing.c")
	if err := os.WriteFile(src, []byte("int ixmlShutdown(void) { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "libixml.so")
	cmd := exec.Command("gcc", "-shared", "-fPIC", "-o", out, src)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile incomplete library: %v\n%s", err, output)
	}

	useFakeLibrary(t, out)
	err := Init()
	if err == nil {
		t.Fatal("Init() succeeded with a symbol-incomplete library")
	}
	if !strings.Contains(err.Error(), "required symbol not found") {
		t.Fatalf("Init() error = %v, want missing symbol", err)
	}
	if IsReady() || LoadedPath() != "" {
		t.Fatal("incomplete library was retained after symbol failure")
	}
}

func TestInitFailureRollsBack(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	t.Setenv("IXML_FAKE_INIT_FAIL", "1")

	err := Init()
	if err == nil {
		t.Fatal("Init() succeeded when fake init failed")
	}
	if IsReady() || LoadedPath() != "" {
		t.Fatal("failed Init left the library loaded")
	}
}

func TestInitIdempotentAndShutdown(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)

	if err := Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	if err := Init(); err != nil {
		t.Fatalf("second Init() error = %v", err)
	}
	if !IsReady() {
		t.Fatal("library not ready after Init")
	}
	if LoadedPath() != path {
		t.Fatalf("LoadedPath() = %q, want %q", LoadedPath(), path)
	}

	count, err := GetDeviceCount()
	if err != nil {
		t.Fatalf("GetDeviceCount() error = %v", err)
	}
	if count != 2 {
		t.Fatalf("GetDeviceCount() = %d, want 2", count)
	}

	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if IsReady() || LoadedPath() != "" {
		t.Fatal("library still loaded after Shutdown")
	}

	if err := Init(); err != nil {
		t.Fatalf("re-Init() error = %v", err)
	}
	if err := Shutdown(); err != nil {
		t.Fatalf("second Shutdown() error = %v", err)
	}
}

func TestInitNVMLAliases(t *testing.T) {
	path := compileFakeLibrary(t, "-DIXML_FAKE_NVML_ONLY")
	useFakeLibrary(t, path)

	if err := Init(); err != nil {
		t.Fatalf("Init() with nvml aliases error = %v", err)
	}
	defer Shutdown()

	version, err := GetSDKVersion(t.Context())
	if err != nil {
		t.Fatalf("GetSDKVersion() error = %v", err)
	}
	if version != "fake-sdk" {
		t.Fatalf("GetSDKVersion() = %q, want fake-sdk", version)
	}
}

func TestLiveLibrarySmoke(t *testing.T) {
	resetLibrary(t)
	if err := Init(); err != nil {
		t.Skipf("live IXML library not available: %v", err)
	}
	defer Shutdown()

	count, err := GetDeviceCount()
	if err != nil {
		t.Fatalf("GetDeviceCount() error = %v", err)
	}
	if count == 0 {
		t.Fatal("live IXML library reported zero devices")
	}
}
