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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func resetLibrary(t *testing.T) {
	t.Helper()
	t.Setenv(libraryPathEnv, "")
	_ = Shutdown()
	libixml.Lock()
	_ = libixml.unloadLocked()
	libixml.candidates = nil
	libixml.Unlock()
}

func fakeLibrarySource(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve fake IXML source path")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "integration", "testdata", "test_iluvatar_ixml.c")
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
	args := []string{"-shared", "-fPIC", "-o", out, fakeLibrarySource(t)}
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
	t.Setenv(libraryPathEnv, path)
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

func TestInitMissingLibraryWithExternalLibraryEnv(t *testing.T) {
	path := compileFakeLibrary(t)
	t.Setenv(libraryPathEnv, path)
	resetLibrary(t)
	libixml.Lock()
	libixml.candidates = []string{filepath.Join(t.TempDir(), "missing-libixml.so")}
	libixml.Unlock()

	err := Init()
	if err == nil {
		t.Fatal("Init() succeeded with a missing library while process env pointed at a fake library")
	}
	if !strings.Contains(err.Error(), "failed to load IXML library") {
		t.Fatalf("Init() error = %v, want load failure", err)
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
	if got := err.Error(); got == "" {
		t.Fatal("Init() error formatted to an empty string")
	}
	if IsReady() {
		t.Fatal("failed Init left the SDK session ready")
	}
	if _, countErr := GetDeviceCount(); !errors.Is(countErr, ErrNotReady) {
		t.Fatalf("GetDeviceCount() after failed Init = %v, want ErrNotReady", countErr)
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
	if IsReady() {
		t.Fatal("SDK session still ready after Shutdown")
	}
	if LoadedPath() != path {
		t.Fatalf("LoadedPath() after Shutdown = %q, want mapping retained at %q", LoadedPath(), path)
	}
	if _, err := GetDeviceCount(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("GetDeviceCount() after Shutdown = %v, want ErrNotReady", err)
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

	assertFakePowerWatts(t)
}

func TestFailedReinitDoesNotCallNative(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)

	if err := Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	t.Setenv("IXML_FAKE_INIT_FAIL", "1")
	if err := Init(); err == nil {
		t.Fatal("re-Init() succeeded when fake init failed")
	}
	if IsReady() {
		t.Fatal("failed re-Init left the SDK session ready")
	}
	if _, err := GetDeviceCount(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("GetDeviceCount() after failed re-Init = %v, want ErrNotReady", err)
	}

	if err := os.Unsetenv("IXML_FAKE_INIT_FAIL"); err != nil {
		t.Fatalf("unset IXML_FAKE_INIT_FAIL: %v", err)
	}
	if err := Init(); err != nil {
		t.Fatalf("recovery Init() error = %v", err)
	}
	count, err := GetDeviceCount()
	if err != nil {
		t.Fatalf("GetDeviceCount() after recovery error = %v", err)
	}
	if count != 2 {
		t.Fatalf("GetDeviceCount() after recovery = %d, want 2", count)
	}
}

func TestMissingOptionalFanSymbol(t *testing.T) {
	path := compileFakeLibrary(t, "-DIXML_FAKE_OMIT_FAN")
	useFakeLibrary(t, path)

	if err := Init(); err != nil {
		t.Fatalf("Init() with missing fan symbol error = %v", err)
	}
	defer Shutdown()

	count, err := GetDeviceCount()
	if err != nil {
		t.Fatalf("GetDeviceCount() error = %v", err)
	}
	if count != 2 {
		t.Fatalf("GetDeviceCount() = %d, want 2", count)
	}

	device, err := GetHandleByIndex(t.Context(), 0)
	if err != nil {
		t.Fatalf("GetHandleByIndex() error = %v", err)
	}
	if _, err := GetFanSpeed(t.Context(), device); !IsNotSupported(err) {
		t.Fatalf("GetFanSpeed() error = %v, want not supported", err)
	}
	assertFakePowerWatts(t)
}

func TestPowerUsageWatts(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	defer Shutdown()
	assertFakePowerWatts(t)
}

func assertFakePowerWatts(t *testing.T) {
	t.Helper()
	device, err := GetHandleByIndex(t.Context(), 0)
	if err != nil {
		t.Fatalf("GetHandleByIndex() error = %v", err)
	}
	power, err := GetPowerUsage(t.Context(), device)
	if err != nil {
		t.Fatalf("GetPowerUsage() error = %v", err)
	}
	if power != 40 {
		t.Fatalf("GetPowerUsage() = %v, want 40 watts", power)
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

	device, err := GetHandleByIndex(t.Context(), 0)
	if err != nil {
		t.Fatalf("GetHandleByIndex() error = %v", err)
	}
	power, err := GetPowerUsage(t.Context(), device)
	if err != nil {
		t.Fatalf("GetPowerUsage() error = %v", err)
	}
	if power < 1 || power > 1000 {
		t.Fatalf("GetPowerUsage() = %v, want live board power in watts", power)
	}

	info, err := GetDeviceInfo(t.Context(), device)
	if err != nil {
		t.Fatalf("GetDeviceInfo() error = %v", err)
	}
	if info.UUID == "" || info.BDF == "" {
		t.Fatalf("GetDeviceInfo() = %+v, want UUID and BDF", info)
	}

	ixsmiPower, err := liveIXSMIPowerWatts()
	if err != nil {
		t.Fatalf("read ixsmi power: %v", err)
	}
	if power != ixsmiPower {
		t.Fatalf("GetPowerUsage() = %v, ixsmi = %v watts", power, ixsmiPower)
	}
}

func liveIXSMIPowerWatts() (float64, error) {
	if _, err := exec.LookPath("ixsmi"); err != nil {
		return 0, err
	}
	output, err := exec.Command("ixsmi", "-q", "-d", "POWER").CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("ixsmi: %w\n%s", err, output)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if !strings.Contains(line, "GPU Power Draw") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value := strings.TrimSuffix(fields[len(fields)-2], "W")
		if fields[len(fields)-1] == "W" {
			return strconv.ParseFloat(fields[len(fields)-2], 64)
		}
		return strconv.ParseFloat(value, 64)
	}
	return 0, fmt.Errorf("ixsmi output did not contain GPU Power Draw")
}

func TestIsRecoverable(t *testing.T) {
	if IsRecoverable(nil) {
		t.Fatal("IsRecoverable(nil) = true, want false")
	}
	if IsRecoverable(MakeError("ixmlDeviceGetPowerUsage", ErrorNoPermission)) {
		t.Fatal("permission errors must stay isolated")
	}
	if IsRecoverable(MakeError("ixmlDeviceGetPowerUsage", ErrorInvalidArgument)) {
		t.Fatal("invalid argument errors must stay isolated")
	}
	if !IsRecoverable(MakeError("ixmlDeviceGetCount", ErrorUninitialized)) {
		t.Fatal("uninitialized session should be recoverable")
	}
	if !IsRecoverable(MakeError("ixmlDeviceGetCount", ErrorDriverNotLoaded)) {
		t.Fatal("driver-not-loaded should be recoverable")
	}
	joined := errors.Join(
		MakeError("ixmlDeviceGetPowerUsage", ErrorNoPermission),
		MakeError("ixmlDeviceGetCount", ErrorGPULost),
	)
	if !IsRecoverable(joined) {
		t.Fatal("joined GPU-lost error should be recoverable")
	}

	wrappedPermThenUninit := fmt.Errorf("gpu 0: %w", errors.Join(
		MakeError("ixmlDeviceGetSerial", ErrorNoPermission),
		MakeError("ixmlDeviceGetPowerUsage", ErrorUninitialized),
	))
	if !IsRecoverable(wrappedPermThenUninit) {
		t.Fatal("wrapped permission-then-uninitialized join should be recoverable")
	}
	wrappedUninitThenPerm := fmt.Errorf("gpu 0: %w", errors.Join(
		MakeError("ixmlDeviceGetPowerUsage", ErrorUninitialized),
		MakeError("ixmlDeviceGetSerial", ErrorNoPermission),
	))
	if !IsRecoverable(wrappedUninitThenPerm) {
		t.Fatal("wrapped uninitialized-then-permission join should be recoverable")
	}
	wrappedPerm := fmt.Errorf("gpu 0: %w", errors.Join(
		MakeError("ixmlDeviceGetSerial", ErrorNoPermission),
		MakeError("ixmlDeviceGetPowerUsage", ErrorNoPermission),
	))
	if IsRecoverable(wrappedPerm) {
		t.Fatal("wrapped permission-only join must stay isolated")
	}
}

func TestDeviceInfoKeepsIdentityWhenOptionalFieldsFail(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	defer Shutdown()

	device, err := GetHandleByIndex(t.Context(), 0)
	if err != nil {
		t.Fatalf("GetHandleByIndex() error = %v", err)
	}

	t.Setenv("IXML_FAKE_SERIAL_PERM", "1")
	info, err := GetDeviceInfo(t.Context(), device)
	if err == nil {
		t.Fatal("GetDeviceInfo() succeeded when serial returned permission error")
	}
	if info.Model == "" || info.UUID == "" {
		t.Fatalf("GetDeviceInfo() = %+v, want name and UUID preserved", info)
	}
	if info.Serial != "" {
		t.Fatalf("serial = %q, want empty after permission error", info.Serial)
	}

	if err := os.Unsetenv("IXML_FAKE_SERIAL_PERM"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IXML_FAKE_PCI_PERM", "1")
	info, err = GetDeviceInfo(t.Context(), device)
	if err == nil {
		t.Fatal("GetDeviceInfo() succeeded when PCI returned permission error")
	}
	if info.Model == "" || info.UUID == "" {
		t.Fatalf("GetDeviceInfo() = %+v, want name and UUID preserved", info)
	}
	if info.BDF != "" {
		t.Fatalf("bdf = %q, want empty after permission error", info.BDF)
	}
}

func TestPciBusIDFromV3AndLegacySymbols(t *testing.T) {
	v3Path := compileFakeLibrary(t)
	useFakeLibrary(t, v3Path)
	if err := Init(); err != nil {
		t.Fatalf("Init() v3 error = %v", err)
	}
	device, err := GetHandleByIndex(t.Context(), 0)
	if err != nil {
		t.Fatalf("GetHandleByIndex() error = %v", err)
	}
	info, err := GetDeviceInfo(t.Context(), device)
	if err != nil {
		t.Fatalf("GetDeviceInfo() v3 error = %v", err)
	}
	if info.BDF != "00000000:01:00.0" {
		t.Fatalf("v3 BDF = %q, want 00000000:01:00.0", info.BDF)
	}
	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	legacyPath := compileFakeLibrary(t, "-DIXML_FAKE_NVML_ONLY", "-DIXML_FAKE_PCI_LEGACY")
	useFakeLibrary(t, legacyPath)
	if err := Init(); err != nil {
		t.Fatalf("Init() legacy error = %v", err)
	}
	defer Shutdown()
	device, err = GetHandleByIndex(t.Context(), 0)
	if err != nil {
		t.Fatalf("GetHandleByIndex() legacy error = %v", err)
	}
	info, err = GetDeviceInfo(t.Context(), device)
	if err != nil {
		t.Fatalf("GetDeviceInfo() legacy error = %v", err)
	}
	if info.BDF != "0000:01:00.0" {
		t.Fatalf("legacy BDF = %q, want 0000:01:00.0", info.BDF)
	}
}
