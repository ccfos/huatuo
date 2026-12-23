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

package iluvatar

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ccfos/huatuo/core/metrics/iluvatar/ixml"
)

func fakeLibrarySource(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve fake IXML source path")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "integration", "testdata", "test_iluvatar_ixml.c")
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
	src := fakeLibrarySource(t)
	args := []string{"-shared", "-fPIC", "-o", out, src}
	args = append(args, extraCFlags...)
	cmd := exec.Command("gcc", args...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake library: %v\n%s", err, output)
	}
	return out
}

func useFakeLibrary(t *testing.T, path string) {
	t.Helper()
	_ = ixml.Close()
	t.Setenv("HUATUO_ILUVATAR_IXML_LIB", path)
}

func sampleByNameGPU(metrics []*Sample, name, gpu string) *Sample {
	for _, item := range metrics {
		if item == nil || item.Name != name {
			continue
		}
		if gpu == "" || item.Labels["gpu"] == gpu {
			return item
		}
	}
	return nil
}

func TestCollectMetricsPartialIdentityAndPermission(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_SERIAL_PERM", "1")
	t.Setenv("IXML_FAKE_POWER_PERM", "1")
	metrics, err := CollectMetrics(context.Background())
	if err == nil {
		t.Fatal("CollectMetrics() succeeded with injected permission errors")
	}
	if ixml.IsRecoverable(err) {
		t.Fatalf("permission errors should not be recoverable: %v", err)
	}

	info0 := sampleByNameGPU(metrics, "info", "0")
	info1 := sampleByNameGPU(metrics, "info", "1")
	if info0 == nil || info1 == nil {
		t.Fatal("expected info metrics for both fake GPUs")
	}
	if info0.Labels["uuid"] == "" || info1.Labels["uuid"] == "" {
		t.Fatal("expected UUID labels after serial permission failure")
	}
	if sampleByNameGPU(metrics, "board_power_watts", "1") == nil {
		t.Fatal("healthy GPU power metric missing after peer permission error")
	}
	if sampleByNameGPU(metrics, "temperature_celsius", "0") == nil {
		t.Fatal("temperature missing after power permission error")
	}
}

func TestUpdateDoesNotReinitOnPermissionError(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_POWER_PERM", "1")
	metrics, err := Update()
	if err == nil {
		t.Fatal("Update() succeeded with injected permission error")
	}
	if ixml.IsRecoverable(err) {
		t.Fatalf("Update() treated permission error as recoverable: %v", err)
	}
	if sampleByNameGPU(metrics, "board_power_watts", "1") == nil {
		t.Fatal("healthy GPU metrics missing after permission error")
	}
}

func TestUpdateRecoversFromUninitializedSession(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_POWER_UNINIT_ONCE", "1")
	metrics, err := Update()
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if sampleByNameGPU(metrics, "board_power_watts", "0") == nil {
		t.Fatal("expected power metric after session recovery")
	}
}

func TestUpdateRecoversWrappedPermissionAndUninitialized(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_SERIAL_PERM", "1")
	t.Setenv("IXML_FAKE_POWER_UNINIT_ONCE", "1")
	metrics, err := Update()
	if err == nil {
		t.Fatal("Update() succeeded with remaining serial permission errors")
	}
	if sampleByNameGPU(metrics, "board_power_watts", "0") == nil {
		t.Fatal("expected power metric after recovering the uninitialized session")
	}
	if sampleByNameGPU(metrics, "info", "0") == nil || sampleByNameGPU(metrics, "info", "0").Labels["uuid"] == "" {
		t.Fatal("expected UUID identity after mixed permission and session errors")
	}

	wrapped := fmt.Errorf("gpu 0: %w", errors.Join(
		ixml.MakeError("ixmlDeviceGetSerial", ixml.ErrorNoPermission),
		ixml.MakeError("ixmlDeviceGetPowerUsage", ixml.ErrorUninitialized),
	))
	if !ixml.IsRecoverable(wrapped) {
		t.Fatal("collector error wrapping must still see the uninitialized leaf")
	}
}

func TestUpdateRetryDoesNotBackfillFailedPower(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_TEMP_UNINIT_ONCE", "1")
	t.Setenv("IXML_FAKE_POWER_PERM_AFTER_REINIT", "1")
	metrics, err := Update()
	if err == nil {
		t.Fatal("Update() succeeded after retry power permission failure")
	}
	if sampleByNameGPU(metrics, "board_power_watts", "0") != nil {
		t.Fatal("retry permission failure must not reuse first-scrape GPU 0 power")
	}
	if sampleByNameGPU(metrics, "board_power_watts", "1") == nil {
		t.Fatal("healthy GPU power missing after retry permission failure")
	}
	if sampleByNameGPU(metrics, "info", "0") == nil {
		t.Fatal("GPU 0 identity missing after retry permission failure")
	}
}

func TestUpdateRetryOmitsUnsupportedPower(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_TEMP_UNINIT_ONCE", "1")
	t.Setenv("IXML_FAKE_POWER_NS_AFTER_REINIT", "1")
	metrics, err := Update()
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	if sampleByNameGPU(metrics, "board_power_watts", "0") != nil {
		t.Fatal("retry not-supported power must not reuse first-scrape GPU 0 power")
	}
	if sampleByNameGPU(metrics, "board_power_watts", "1") == nil {
		t.Fatal("healthy GPU power missing after retry not-supported power")
	}
}

func TestUpdateRetryUsesReenumeratedIdentity(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_TEMP_UNINIT_ONCE", "1")
	t.Setenv("IXML_FAKE_SWAP_UUID_AFTER_REINIT", "1")
	metrics, err := Update()
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	info := sampleByNameGPU(metrics, "info", "0")
	if info == nil {
		t.Fatal("expected GPU 0 identity after reenumeration")
	}
	if info.Labels["uuid"] != "GPU-fake-1" {
		t.Fatalf("GPU 0 uuid = %q, want retry identity GPU-fake-1", info.Labels["uuid"])
	}
	for _, item := range metrics {
		if item != nil && item.Name == "info" && item.Labels["uuid"] == "GPU-fake-0" && item.Labels["gpu"] == "0" {
			t.Fatal("first-scrape GPU 0 identity leaked into retry snapshot")
		}
	}
}

func TestUpdateRetryCountFailureDropsFirstSnapshot(t *testing.T) {
	path := compileFakeLibrary(t)
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	t.Setenv("IXML_FAKE_TEMP_UNINIT_ONCE", "1")
	t.Setenv("IXML_FAKE_COUNT_PERM_AFTER_REINIT", "1")
	metrics, err := Update()
	if err == nil {
		t.Fatal("Update() succeeded after retry enumeration failure")
	}
	if sampleByNameGPU(metrics, "info", "0") != nil || sampleByNameGPU(metrics, "board_power_watts", "0") != nil {
		t.Fatal("retry enumeration failure must not keep first-scrape GPU samples")
	}
}

func TestCollectMetricsOmitsMissingOptionalFan(t *testing.T) {
	path := compileFakeLibrary(t, "-DIXML_FAKE_OMIT_FAN")
	useFakeLibrary(t, path)
	if err := ixml.Init(); err != nil {
		t.Fatalf("Init() error = %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	metrics, err := CollectMetrics(context.Background())
	if err != nil {
		t.Fatalf("CollectMetrics() error = %v", err)
	}
	if sampleByNameGPU(metrics, "board_power_watts", "0") == nil {
		t.Fatal("expected power metric when fan symbol is absent")
	}
	if sampleByNameGPU(metrics, "fan_speed_percent", "0") != nil {
		t.Fatal("fan metric should be omitted when the symbol is absent")
	}
}

func TestLiveCollectSmoke(t *testing.T) {
	_ = ixml.Close()
	t.Setenv("HUATUO_ILUVATAR_IXML_LIB", "")
	if err := ixml.Init(); err != nil {
		t.Skipf("live IXML library not available: %v", err)
	}
	t.Cleanup(func() { _ = ixml.Close() })

	metrics, err := CollectMetrics(context.Background())
	if err != nil {
		t.Fatalf("CollectMetrics() error = %v", err)
	}
	power := sampleByNameGPU(metrics, "board_power_watts", "0")
	if power == nil {
		t.Fatal("expected live board power metric")
	}
	if power.Value < 1 || power.Value > 1000 {
		t.Fatalf("live power = %v, want watts", power.Value)
	}
}
