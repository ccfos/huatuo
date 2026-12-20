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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ccfos/huatuo/core/metrics/iluvatar/ixml"
)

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
	src := filepath.Join("ixml", "testdata", "fake_ixml.c")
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

func TestMergeMetricsByUUIDDropsReenumeratedDevice(t *testing.T) {
	first := []*Sample{
		gauge("info", 1, "info", map[string]string{"gpu": "0", "uuid": "GPU-A", "model": "A"}),
		gauge("board_power_watts", 40, "power", map[string]string{"gpu": "0"}),
		gauge("info", 1, "info", map[string]string{"gpu": "1", "uuid": "GPU-B", "model": "B"}),
		gauge("board_power_watts", 36, "power", map[string]string{"gpu": "1"}),
	}
	retry := []*Sample{
		gauge("info", 1, "info", map[string]string{"gpu": "0", "uuid": "GPU-B", "model": "B"}),
		gauge("temperature_celsius", 44, "temp", map[string]string{"gpu": "0"}),
	}

	merged := mergeMetricsByUUID(first, retry)
	info := sampleByNameGPU(merged, "info", "0")
	if info == nil || info.Labels["uuid"] != "GPU-B" {
		t.Fatal("retry enumeration should remain the current snapshot")
	}
	power := sampleByNameGPU(merged, "board_power_watts", "0")
	if power == nil {
		t.Fatal("expected GPU-B power to be filled from the first scrape")
	}
	if power.Value != 36 {
		t.Fatalf("merged power = %v, want GPU-B value 36", power.Value)
	}
	for _, item := range merged {
		if item.Labels["uuid"] == "GPU-A" {
			t.Fatal("disappeared GPU-A identity leaked into retry snapshot")
		}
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
	if err := os.Unsetenv("HUATUO_ILUVATAR_IXML_LIB"); err != nil {
		t.Fatal(err)
	}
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
