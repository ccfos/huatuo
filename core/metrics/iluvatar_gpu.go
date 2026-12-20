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

package collector

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ccfos/huatuo/core/metrics/iluvatar/ixml"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing("iluvatar_gpu", newIluvatarGpuCollector)
}

type iluvatarGpuCollector struct{}

func newIluvatarGpuCollector() (*tracing.EventTracingAttr, error) {
	if err := ixml.Init(); err != nil {
		log.Warnf("iluvatar: GPU collector disabled (ixml init failed: %v)", err)
		return nil, types.ErrNotSupported
	}

	return &tracing.EventTracingAttr{
		TracingData: &iluvatarGpuCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (m *iluvatarGpuCollector) Update() ([]*metric.Data, error) {
	ctx := context.Background()
	if !ixml.IsReady() {
		if err := ixml.Init(); err != nil {
			return nil, fmt.Errorf("ixml not ready and re-init failed: %w", err)
		}
	}

	metrics, err := iluvatarCollectMetrics(ctx)
	if err == nil || !ixml.IsRecoverable(err) {
		return metrics, err
	}

	log.Warnf("iluvatar: recoverable IXML error, re-initing library: %v", err)
	if serr := ixml.Shutdown(); serr != nil {
		return metrics, fmt.Errorf("recoverable error %w; shutdown failed: %w", err, serr)
	}
	if ierr := ixml.Init(); ierr != nil {
		return metrics, fmt.Errorf("recoverable error %w; re-init failed: %w", err, ierr)
	}

	retryMetrics, retryErr := iluvatarCollectMetrics(ctx)
	return mergeIluvatarMetrics(metrics, retryMetrics), retryErr
}

func mergeIluvatarMetrics(first, retry []*metric.Data) []*metric.Data {
	merged := make([]*metric.Data, 0, len(first)+len(retry))
	index := make(map[string]int, len(first)+len(retry))
	add := func(items []*metric.Data) {
		for _, item := range items {
			if item == nil {
				continue
			}
			key := iluvatarMetricKey(item)
			if i, ok := index[key]; ok {
				merged[i] = item
				continue
			}
			index[key] = len(merged)
			merged = append(merged, item)
		}
	}
	add(first)
	add(retry)
	return merged
}

func iluvatarMetricKey(item *metric.Data) string {
	labels := item.Labels()
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(item.Name())
	for _, key := range keys {
		b.WriteByte('|')
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(labels[key])
	}
	return b.String()
}

// iluvatarClockIpMap maps a logical clock name to its IXML clock domain.
var iluvatarClockIpMap = map[string]ixml.ClockType{
	"graphics": ixml.ClockGraphics,
	"sm":       ixml.ClockSM,
	"memory":   ixml.ClockMem,
	"video":    ixml.ClockVideo,
}

// iluvatarEccErrorTypeMap maps a label value to its IXML ECC correctability.
var iluvatarEccErrorTypeMap = map[string]ixml.MemoryErrorType{
	"ce": ixml.MemoryErrorCorrected,
	"ue": ixml.MemoryErrorUncorrected,
}

func iluvatarCollectMetrics(ctx context.Context) ([]*metric.Data, error) {
	var (
		metrics []*metric.Data
		errs    []error
	)

	sdkVersion, err := ixml.GetSDKVersion(ctx)
	if err != nil {
		if ixml.IsNotSupported(err) {
			log.Debugf("operation get sdk version not supported")
		} else {
			log.Warnf("iluvatar: get sdk version failed: %v", err)
			errs = append(errs, fmt.Errorf("get sdk version: %w", err))
		}
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("sdk_info", 1, "Iluvatar IXML SDK version in labels; always 1.", map[string]string{
				"version": sdkVersion,
			}),
		)
	}

	driverVersion, err := ixml.GetDriverVersion(ctx)
	if err != nil {
		if ixml.IsNotSupported(err) {
			log.Debugf("operation get driver version not supported")
		} else {
			log.Warnf("iluvatar: get driver version failed: %v", err)
			errs = append(errs, fmt.Errorf("get driver version: %w", err))
		}
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("driver_info", 1, "Iluvatar GPU driver version in labels; always 1.", map[string]string{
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
			gpuMetrics, gpuErr := iluvatarCollectGpuMetrics(ctx, gpuId)
			mu.Lock()
			defer mu.Unlock()
			metrics = append(metrics, gpuMetrics...)
			if gpuErr != nil {
				log.Warnf("iluvatar: collect gpu %d metrics failed: %v", gpuId, gpuErr)
				errs = append(errs, fmt.Errorf("gpu %d: %w", gpuId, gpuErr))
			}
		}()
	}
	wg.Wait()

	return metrics, errors.Join(errs...)
}

func appendOptionalMetric(metrics []*metric.Data, err error, gpuId uint32, operation string, build func() []*metric.Data) ([]*metric.Data, error) {
	if err == nil {
		return append(metrics, build()...), nil
	}
	if ixml.IsNotSupported(err) {
		log.Debugf("operation %s not supported on gpu %d", operation, gpuId)
		return metrics, nil
	}
	log.Warnf("iluvatar: %s failed on gpu %d: %v", operation, gpuId, err)
	return metrics, fmt.Errorf("%s: %w", operation, err)
}

// iluvatarCollectGpuMetrics gathers raw metrics for a single GPU.
// Optional metric failures are isolated so later queries still run.
func iluvatarCollectGpuMetrics(ctx context.Context, gpuId uint32) ([]*metric.Data, error) {
	var (
		metrics []*metric.Data
		errs    []error
	)

	device, err := ixml.GetHandleByIndex(ctx, gpuId)
	if err != nil {
		return nil, fmt.Errorf("get device handle: %w", err)
	}

	gpuLabel := strconv.Itoa(int(gpuId))

	info, err := ixml.GetDeviceInfo(ctx, device)
	if err != nil {
		if ixml.IsNotSupported(err) {
			log.Debugf("operation get gpu info not supported on gpu %d", gpuId)
		} else {
			log.Warnf("iluvatar: get gpu info failed on gpu %d: %v", gpuId, err)
			errs = append(errs, fmt.Errorf("get gpu info: %w", err))
		}
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("info", 1, "Iluvatar GPU identity in labels; always 1.", map[string]string{
				"gpu":    gpuLabel,
				"model":  info.Model,
				"uuid":   info.UUID,
				"serial": info.Serial,
				"bdf":    info.BDF,
			}),
		)
	}

	power, err := ixml.GetPowerUsage(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get power usage", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("board_power_watts", power, "current Iluvatar GPU board power consumption in watts.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	pcieLink, err := ixml.GetPcieLink(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get pcie link", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("pcie_link_generation", float64(pcieLink.Generation), "current Iluvatar GPU PCIe link generation.", map[string]string{
				"gpu": gpuLabel,
			}),
			metric.NewGaugeData("pcie_link_width_lanes", float64(pcieLink.Width), "current Iluvatar GPU PCIe link width in lanes.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	pcieThroughput, err := ixml.GetPcieThroughput(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get pcie throughput", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("pcie_receive_bytes_per_second", pcieThroughput.ReceiveBytesPerSecond, "Iluvatar GPU PCIe receive throughput in bytes per second, as reported by IXML.", map[string]string{
				"gpu": gpuLabel,
			}),
			metric.NewGaugeData("pcie_transmit_bytes_per_second", pcieThroughput.TransmitBytesPerSecond, "Iluvatar GPU PCIe transmit throughput in bytes per second, as reported by IXML.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	temperature, err := ixml.GetTemperature(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get temperature", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("temperature_celsius", temperature, "current Iluvatar GPU temperature in degrees Celsius.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	fanSpeed, err := ixml.GetFanSpeed(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get fan speed", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("fan_speed_percent", float64(fanSpeed), "current Iluvatar GPU fan speed as a percentage of the maximum.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	utilization, err := ixml.GetUtilization(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get utilization", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("utilization_percent", float64(utilization.GPU), "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.", map[string]string{
				"gpu": gpuLabel,
				"ip":  "gpu",
			}),
			metric.NewGaugeData("utilization_percent", float64(utilization.Memory), "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.", map[string]string{
				"gpu": gpuLabel,
				"ip":  "memory",
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	memoryInfo, err := ixml.GetMemoryInfo(ctx, device)
	metrics, err = appendOptionalMetric(metrics, err, gpuId, "get memory info", func() []*metric.Data {
		return []*metric.Data{
			metric.NewGaugeData("memory_total_bytes", float64(memoryInfo.Total), "total Iluvatar GPU memory capacity in bytes.", map[string]string{
				"gpu": gpuLabel,
			}),
			metric.NewGaugeData("memory_used_bytes", float64(memoryInfo.Used), "current allocated Iluvatar GPU memory in bytes.", map[string]string{
				"gpu": gpuLabel,
			}),
		}
	})
	if err != nil {
		errs = append(errs, err)
	}

	for ip, clockType := range iluvatarClockIpMap {
		value, clockErr := ixml.GetClock(ctx, device, clockType)
		operation := fmt.Sprintf("get %s clock", ip)
		metrics, clockErr = appendOptionalMetric(metrics, clockErr, gpuId, operation, func() []*metric.Data {
			return []*metric.Data{
				metric.NewGaugeData("clock_mhz", float64(value), "current Iluvatar GPU clock frequency in megahertz, by IP block.", map[string]string{
					"gpu": gpuLabel,
					"ip":  ip,
				}),
			}
		})
		if clockErr != nil {
			errs = append(errs, clockErr)
		}
	}

	for errorTypeLabel, errorType := range iluvatarEccErrorTypeMap {
		value, eccErr := ixml.GetTotalEccErrors(ctx, device, errorType)
		operation := fmt.Sprintf("get %s ecc errors", errorTypeLabel)
		metrics, eccErr = appendOptionalMetric(metrics, eccErr, gpuId, operation, func() []*metric.Data {
			return []*metric.Data{
				metric.NewCounterData("ecc_memory_errors_total", float64(value), "cumulative Iluvatar GPU aggregate ECC errors by error type, as reported by IXML.", map[string]string{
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
