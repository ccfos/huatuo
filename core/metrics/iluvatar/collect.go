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
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ccfos/huatuo/core/metrics/iluvatar/ixml"
)

// Sample is one Iluvatar GPU metric before Prometheus conversion.
type Sample struct {
	Name    string
	Value   float64
	Help    string
	Counter bool
	Labels  map[string]string
}

func gauge(name string, value float64, help string, labels map[string]string) *Sample {
	return &Sample{Name: name, Value: value, Help: help, Labels: labels}
}

func counter(name string, value float64, help string, labels map[string]string) *Sample {
	return &Sample{Name: name, Value: value, Help: help, Counter: true, Labels: labels}
}

// Update collects Iluvatar GPU metrics and retries once after a
// session-level IXML failure. Retry results are merged by device UUID.
func Update() ([]*Sample, error) {
	ctx := context.Background()
	if !ixml.IsReady() {
		if err := ixml.Init(); err != nil {
			return nil, fmt.Errorf("ixml not ready and re-init failed: %w", err)
		}
	}

	metrics, err := CollectMetrics(ctx)
	if err == nil || !ixml.IsRecoverable(err) {
		return metrics, err
	}

	if serr := ixml.Shutdown(); serr != nil {
		return metrics, fmt.Errorf("recoverable error %w; shutdown failed: %w", err, serr)
	}
	if ierr := ixml.Init(); ierr != nil {
		return metrics, fmt.Errorf("recoverable error %w; re-init failed: %w", err, ierr)
	}

	retryMetrics, retryErr := CollectMetrics(ctx)
	return mergeMetricsByUUID(metrics, retryMetrics), retryErr
}

func mergeMetricsByUUID(first, retry []*Sample) []*Sample {
	if len(retry) == 0 {
		return retry
	}

	retryGPUByUUID := gpuIndexByUUID(retry)
	firstGPUByUUID := gpuIndexByUUID(first)
	retryUUIDByGPU := invertGPUIndex(retryGPUByUUID)

	merged := make([]*Sample, 0, len(first)+len(retry))
	seen := make(map[string]struct{}, len(retry))
	for _, item := range retry {
		if item == nil {
			continue
		}
		merged = append(merged, item)
		seen[metricIdentityKey(item, retryUUIDByGPU)] = struct{}{}
	}

	firstUUIDByGPU := invertGPUIndex(firstGPUByUUID)
	for _, item := range first {
		if item == nil {
			continue
		}
		gpu, hasGPU := item.Labels["gpu"]
		if !hasGPU {
			key := metricIdentityKey(item, firstUUIDByGPU)
			if _, ok := seen[key]; ok {
				continue
			}
			merged = append(merged, item)
			seen[key] = struct{}{}
			continue
		}

		uuid := firstUUIDByGPU[gpu]
		retryGPU, ok := retryGPUByUUID[uuid]
		if uuid == "" || !ok {
			continue
		}
		key := uuid + "|" + metricSampleKey(item)
		if _, exists := seen[key]; exists {
			continue
		}
		merged = append(merged, rewriteGPULabel(item, retryGPU))
		seen[key] = struct{}{}
	}
	return merged
}

func gpuIndexByUUID(metrics []*Sample) map[string]string {
	index := make(map[string]string)
	for _, item := range metrics {
		if item == nil || item.Name != "info" {
			continue
		}
		uuid := item.Labels["uuid"]
		gpu := item.Labels["gpu"]
		if uuid == "" || gpu == "" {
			continue
		}
		index[uuid] = gpu
	}
	return index
}

func invertGPUIndex(gpuByUUID map[string]string) map[string]string {
	uuidByGPU := make(map[string]string, len(gpuByUUID))
	for uuid, gpu := range gpuByUUID {
		uuidByGPU[gpu] = uuid
	}
	return uuidByGPU
}

func metricIdentityKey(item *Sample, uuidByGPU map[string]string) string {
	if gpu, ok := item.Labels["gpu"]; ok {
		if uuid := uuidByGPU[gpu]; uuid != "" {
			return uuid + "|" + metricSampleKey(item)
		}
	}
	return metricSampleKey(item)
}

func metricSampleKey(item *Sample) string {
	// Device identity is the UUID. Serial, BDF, and model can change
	// between the first scrape and a retry without creating a second series.
	if item.Name == "info" {
		return "info"
	}

	keys := make([]string, 0, len(item.Labels))
	for key := range item.Labels {
		if key == "gpu" {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(item.Name)
	for _, key := range keys {
		b.WriteByte('|')
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(item.Labels[key])
	}
	return b.String()
}

func rewriteGPULabel(item *Sample, gpu string) *Sample {
	labels := make(map[string]string, len(item.Labels))
	for key, value := range item.Labels {
		labels[key] = value
	}
	labels["gpu"] = gpu
	clone := *item
	clone.Labels = labels
	return &clone
}

// clockIpMap maps a logical clock name to its IXML clock domain.
var clockIpMap = map[string]ixml.ClockType{
	"graphics": ixml.ClockGraphics,
	"sm":       ixml.ClockSM,
	"memory":   ixml.ClockMem,
	"video":    ixml.ClockVideo,
}

// eccErrorTypeMap maps a label value to its IXML ECC correctability.
var eccErrorTypeMap = map[string]ixml.MemoryErrorType{
	"ce": ixml.MemoryErrorCorrected,
	"ue": ixml.MemoryErrorUncorrected,
}

// CollectMetrics gathers one IXML snapshot of Iluvatar GPU metrics.
func CollectMetrics(ctx context.Context) ([]*Sample, error) {
	var (
		metrics []*Sample
		errs    []error
	)

	sdkVersion, err := ixml.GetSDKVersion(ctx)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			errs = append(errs, fmt.Errorf("get sdk version: %w", err))
		}
	} else {
		metrics = append(
			metrics,
			gauge("sdk_info", 1, "Iluvatar IXML SDK version in labels; always 1.", map[string]string{
				"version": sdkVersion,
			}),
		)
	}

	driverVersion, err := ixml.GetDriverVersion(ctx)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			errs = append(errs, fmt.Errorf("get driver version: %w", err))
		}
	} else {
		metrics = append(
			metrics,
			gauge("driver_info", 1, "Iluvatar GPU driver version in labels; always 1.", map[string]string{
				"version": driverVersion,
			}),
		)
	}

	count, err := ixml.GetDeviceCount()
	if err != nil {
		errs = append(errs, fmt.Errorf("get device count: %w", err))
		return metrics, errors.Join(errs...)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := uint32(0); i < count; i++ {
		gpuId := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			gpuMetrics, gpuErr := collectGpuMetrics(ctx, gpuId)
			mu.Lock()
			defer mu.Unlock()
			metrics = append(metrics, gpuMetrics...)
			if gpuErr != nil {
				errs = append(errs, fmt.Errorf("gpu %d: %w", gpuId, gpuErr))
			}
		}()
	}
	wg.Wait()

	return metrics, errors.Join(errs...)
}

func appendOptionalMetric(metrics []*Sample, err error, operation string, build func() []*Sample) ([]*Sample, error) {
	if err == nil {
		return append(metrics, build()...), nil
	}
	if ixml.IsNotSupported(err) {
		return metrics, nil
	}
	return metrics, fmt.Errorf("%s: %w", operation, err)
}

func collectGpuMetrics(ctx context.Context, gpuId uint32) ([]*Sample, error) {
	var (
		metrics []*Sample
		errs    []error
	)

	device, err := ixml.GetHandleByIndex(ctx, gpuId)
	if err != nil {
		return nil, fmt.Errorf("get device handle: %w", err)
	}

	gpuLabel := strconv.Itoa(int(gpuId))

	info, err := ixml.GetDeviceInfo(ctx, device)
	if info.Model != "" || info.UUID != "" {
		metrics = append(
			metrics,
			gauge("info", 1, "Iluvatar GPU identity in labels; always 1.", map[string]string{
				"gpu":    gpuLabel,
				"model":  info.Model,
				"uuid":   info.UUID,
				"serial": info.Serial,
				"bdf":    info.BDF,
			}),
		)
	}
	if err != nil && !ixml.IsNotSupported(err) {
		errs = append(errs, fmt.Errorf("get gpu info: %w", err))
	}

	power, err := ixml.GetPowerUsage(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get power usage", func() []*Sample {
		return []*Sample{
			gauge("board_power_watts", power, "current Iluvatar GPU board power consumption in watts.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	pcieLink, err := ixml.GetPcieLink(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get pcie link", func() []*Sample {
		return []*Sample{
			gauge("pcie_link_generation", float64(pcieLink.Generation), "current Iluvatar GPU PCIe link generation.", map[string]string{
				"gpu": gpuLabel,
			}),
			gauge("pcie_link_width_lanes", float64(pcieLink.Width), "current Iluvatar GPU PCIe link width in lanes.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	pcieThroughput, err := ixml.GetPcieThroughput(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get pcie throughput", func() []*Sample {
		return []*Sample{
			gauge("pcie_receive_bytes_per_second", pcieThroughput.ReceiveBytesPerSecond, "Iluvatar GPU PCIe receive throughput in bytes per second, as reported by IXML.", map[string]string{
				"gpu": gpuLabel,
			}),
			gauge("pcie_transmit_bytes_per_second", pcieThroughput.TransmitBytesPerSecond, "Iluvatar GPU PCIe transmit throughput in bytes per second, as reported by IXML.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	temperature, err := ixml.GetTemperature(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get temperature", func() []*Sample {
		return []*Sample{
			gauge("temperature_celsius", temperature, "current Iluvatar GPU temperature in degrees Celsius.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	fanSpeed, err := ixml.GetFanSpeed(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get fan speed", func() []*Sample {
		return []*Sample{
			gauge("fan_speed_percent", float64(fanSpeed), "current Iluvatar GPU fan speed as a percentage of the maximum.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	utilization, err := ixml.GetUtilization(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get utilization", func() []*Sample {
		return []*Sample{
			gauge("utilization_percent", float64(utilization.GPU), "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.", map[string]string{
				"gpu": gpuLabel,
				"ip":  "gpu",
			}),
			gauge("utilization_percent", float64(utilization.Memory), "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.", map[string]string{
				"gpu": gpuLabel,
				"ip":  "memory",
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	memoryInfo, err := ixml.GetMemoryInfo(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get memory info", func() []*Sample {
		return []*Sample{
			gauge("memory_total_bytes", float64(memoryInfo.Total), "total Iluvatar GPU memory capacity in bytes.", map[string]string{
				"gpu": gpuLabel,
			}),
			gauge("memory_used_bytes", float64(memoryInfo.Used), "current allocated Iluvatar GPU memory in bytes.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	for ip, clockType := range clockIpMap {
		value, clockErr := ixml.GetClock(ctx, device, clockType)
		operation := fmt.Sprintf("get %s clock", ip)
		metrics, clockErr = appendOptionalMetric(metrics, clockErr, operation, func() []*Sample {
			return []*Sample{
				gauge("clock_mhz", float64(value), "current Iluvatar GPU clock frequency in megahertz, by IP block.", map[string]string{
					"gpu": gpuLabel,
					"ip":  ip,
				}),
			}
		})
		if clockErr != nil {
			errs = append(errs, clockErr)
		}
	}

	for errorTypeLabel, errorType := range eccErrorTypeMap {
		value, eccErr := ixml.GetTotalEccErrors(ctx, device, errorType)
		operation := fmt.Sprintf("get %s ecc errors", errorTypeLabel)
		metrics, eccErr = appendOptionalMetric(metrics, eccErr, operation, func() []*Sample {
			return []*Sample{
				counter("ecc_memory_errors_total", float64(value), "cumulative Iluvatar GPU aggregate ECC errors by error type, as reported by IXML.", map[string]string{
					"gpu":        gpuLabel,
					"error_type": errorTypeLabel,
				}),
			}
		})
		if eccErr != nil {
			errs = append(errs, eccErr)
		}
	}

	return metrics, errors.Join(errs...)
}
