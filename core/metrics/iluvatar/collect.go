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
	"strconv"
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

// Update collects Iluvatar GPU metrics and retries once after a
// session-level IXML failure. When the retry runs, its snapshot is the
// scrape result; samples from the failed first attempt are not reused.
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

	return CollectMetrics(ctx)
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
			&Sample{
				Name:  "sdk_info",
				Value: 1,
				Help:  "Iluvatar IXML SDK version in labels; always 1.",
				Labels: map[string]string{
					"version": sdkVersion,
				},
			},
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
			&Sample{
				Name:  "driver_info",
				Value: 1,
				Help:  "Iluvatar GPU driver version in labels; always 1.",
				Labels: map[string]string{
					"version": driverVersion,
				},
			},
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
			&Sample{
				Name:  "info",
				Value: 1,
				Help:  "Iluvatar GPU identity in labels; always 1.",
				Labels: map[string]string{
					"gpu":    gpuLabel,
					"model":  info.Model,
					"uuid":   info.UUID,
					"serial": info.Serial,
					"bdf":    info.BDF,
				},
			},
		)
	}
	if err != nil && !ixml.IsNotSupported(err) {
		errs = append(errs, fmt.Errorf("get gpu info: %w", err))
	}

	power, err := ixml.GetPowerUsage(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get power usage", func() []*Sample {
		return []*Sample{{
			Name:  "board_power_watts",
			Value: power,
			Help:  "current Iluvatar GPU board power consumption in watts.",
			Labels: map[string]string{
				"gpu": gpuLabel,
			},
		}}
	})
	if err != nil {
		errs = append(errs, err)
	}

	pcieLink, err := ixml.GetPcieLink(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get pcie link", func() []*Sample {
		return []*Sample{
			{
				Name:  "pcie_link_generation",
				Value: float64(pcieLink.Generation),
				Help:  "current Iluvatar GPU PCIe link generation.",
				Labels: map[string]string{
					"gpu": gpuLabel,
				},
			},
			{
				Name:  "pcie_link_width_lanes",
				Value: float64(pcieLink.Width),
				Help:  "current Iluvatar GPU PCIe link width in lanes.",
				Labels: map[string]string{
					"gpu": gpuLabel,
				},
			},
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	pcieThroughput, err := ixml.GetPcieThroughput(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get pcie throughput", func() []*Sample {
		return []*Sample{
			{
				Name:  "pcie_receive_bytes_per_second",
				Value: pcieThroughput.ReceiveBytesPerSecond,
				Help:  "Iluvatar GPU PCIe receive throughput in bytes per second, as reported by IXML.",
				Labels: map[string]string{
					"gpu": gpuLabel,
				},
			},
			{
				Name:  "pcie_transmit_bytes_per_second",
				Value: pcieThroughput.TransmitBytesPerSecond,
				Help:  "Iluvatar GPU PCIe transmit throughput in bytes per second, as reported by IXML.",
				Labels: map[string]string{
					"gpu": gpuLabel,
				},
			},
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	temperature, err := ixml.GetTemperature(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get temperature", func() []*Sample {
		return []*Sample{{
			Name:  "temperature_celsius",
			Value: temperature,
			Help:  "current Iluvatar GPU temperature in degrees Celsius.",
			Labels: map[string]string{
				"gpu": gpuLabel,
			},
		}}
	})
	if err != nil {
		errs = append(errs, err)
	}

	fanSpeed, err := ixml.GetFanSpeed(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get fan speed", func() []*Sample {
		return []*Sample{{
			Name:  "fan_speed_percent",
			Value: float64(fanSpeed),
			Help:  "current Iluvatar GPU fan speed as a percentage of the maximum.",
			Labels: map[string]string{
				"gpu": gpuLabel,
			},
		}}
	})
	if err != nil {
		errs = append(errs, err)
	}

	utilization, err := ixml.GetUtilization(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get utilization", func() []*Sample {
		return []*Sample{
			{
				Name:  "utilization_percent",
				Value: float64(utilization.GPU),
				Help:  "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.",
				Labels: map[string]string{
					"gpu": gpuLabel,
					"ip":  "gpu",
				},
			},
			{
				Name:  "utilization_percent",
				Value: float64(utilization.Memory),
				Help:  "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.",
				Labels: map[string]string{
					"gpu": gpuLabel,
					"ip":  "memory",
				},
			},
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	memoryInfo, err := ixml.GetMemoryInfo(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, "get memory info", func() []*Sample {
		return []*Sample{
			{
				Name:  "memory_total_bytes",
				Value: float64(memoryInfo.Total),
				Help:  "total Iluvatar GPU memory capacity in bytes.",
				Labels: map[string]string{
					"gpu": gpuLabel,
				},
			},
			{
				Name:  "memory_used_bytes",
				Value: float64(memoryInfo.Used),
				Help:  "current allocated Iluvatar GPU memory in bytes.",
				Labels: map[string]string{
					"gpu": gpuLabel,
				},
			},
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	for ip, clockType := range clockIpMap {
		value, clockErr := ixml.GetClock(ctx, device, clockType)
		operation := fmt.Sprintf("get %s clock", ip)
		metrics, clockErr = appendOptionalMetric(metrics, clockErr, operation, func() []*Sample {
			return []*Sample{{
				Name:  "clock_mhz",
				Value: float64(value),
				Help:  "current Iluvatar GPU clock frequency in megahertz, by IP block.",
				Labels: map[string]string{
					"gpu": gpuLabel,
					"ip":  ip,
				},
			}}
		})
		if clockErr != nil {
			errs = append(errs, clockErr)
		}
	}

	for errorTypeLabel, errorType := range eccErrorTypeMap {
		value, eccErr := ixml.GetTotalEccErrors(ctx, device, errorType)
		operation := fmt.Sprintf("get %s ecc errors", errorTypeLabel)
		metrics, eccErr = appendOptionalMetric(metrics, eccErr, operation, func() []*Sample {
			return []*Sample{{
				Name:    "ecc_memory_errors_total",
				Value:   float64(value),
				Help:    "cumulative Iluvatar GPU aggregate ECC errors by error type, as reported by IXML.",
				Counter: true,
				Labels: map[string]string{
					"gpu":        gpuLabel,
					"error_type": errorTypeLabel,
				},
			}}
		})
		if eccErr != nil {
			errs = append(errs, eccErr)
		}
	}

	return metrics, errors.Join(errs...)
}
