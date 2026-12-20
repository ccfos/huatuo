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
	"strconv"
	"sync"

	"golang.org/x/sync/errgroup"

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
	// Init Iluvatar IXML lib.
	if err := ixml.Init(); err != nil {
		return nil, types.ErrNotSupported
	}

	return &tracing.EventTracingAttr{
		TracingData: &iluvatarGpuCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (m *iluvatarGpuCollector) Update() ([]*metric.Data, error) {
	ctx := context.Background()
	metrics, err := iluvatarCollectMetrics(ctx)
	if err != nil {
		var ixmlError *ixml.Error
		if errors.As(err, &ixmlError) {
			log.Errorf("re-initing ixml and retrying because ixml error: %v", err)

			if err := ixml.Init(); err != nil {
				return nil, fmt.Errorf("failed to re-init ixml: %w", err)
			}
			return iluvatarCollectMetrics(ctx)
		}

		return nil, err
	}

	return metrics, nil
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
	var metrics []*metric.Data

	// SDK version.
	operationGetSdkVersion := "get sdk version"
	sdkVersion, err := ixml.GetSDKVersion(ctx)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetSdkVersion, err)
		}
		log.Debugf("operation %s not supported", operationGetSdkVersion)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("sdk_info", 1, "Iluvatar IXML SDK version in labels; always 1.", map[string]string{
				"version": sdkVersion,
			}),
		)
	}

	// Driver version.
	operationGetDriverVersion := "get driver version"
	driverVersion, err := ixml.GetDriverVersion(ctx)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetDriverVersion, err)
		}
		log.Debugf("operation %s not supported", operationGetDriverVersion)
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
		return nil, fmt.Errorf("failed to get device count: %w", err)
	}

	eg, subCtx := errgroup.WithContext(ctx)
	var mu sync.Mutex
	for i := uint32(0); i < count; i++ {
		// Since Go 1.22, loop variables are scoped per iteration,
		// so closures capture the correct index without rebinding.
		gpuId := i
		eg.Go(func() error {
			gpuMetrics, err := iluvatarCollectGpuMetrics(subCtx, gpuId)
			if err != nil {
				return fmt.Errorf("failed to collect gpu %d metrics: %w", gpuId, err)
			}
			mu.Lock()
			metrics = append(metrics, gpuMetrics...)
			mu.Unlock()
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return nil, err
	}

	return metrics, nil
}

// iluvatarCollectGpuMetrics gathers raw metrics for a single GPU.
func iluvatarCollectGpuMetrics(ctx context.Context, gpuId uint32) ([]*metric.Data, error) {
	var metrics []*metric.Data

	device, err := ixml.GetHandleByIndex(ctx, gpuId)
	if err != nil {
		return nil, fmt.Errorf("failed to get device handle: %w", err)
	}

	gpuLabel := strconv.Itoa(int(gpuId))

	// GPU info.
	info, err := ixml.GetDeviceInfo(ctx, device)
	if err != nil {
		return nil, fmt.Errorf("failed to get gpu info: %w", err)
	}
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

	// Board power.
	operationGetPowerUsage := "get power usage"
	power, err := ixml.GetPowerUsage(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetPowerUsage, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetPowerUsage, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("board_power_watts", power, "current Iluvatar GPU board power consumption in watts.", map[string]string{
				"gpu": gpuLabel,
			}),
		)
	}

	// PCIe link.
	operationGetPcieLink := "get pcie link"
	pcieLink, err := ixml.GetPcieLink(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetPcieLink, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetPcieLink, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("pcie_link_generation", float64(pcieLink.Generation), "current Iluvatar GPU PCIe link generation.", map[string]string{
				"gpu": gpuLabel,
			}),
			metric.NewGaugeData("pcie_link_width_lanes", float64(pcieLink.Width), "current Iluvatar GPU PCIe link width in lanes.", map[string]string{
				"gpu": gpuLabel,
			}),
		)
	}

	// PCIe throughput.
	operationGetPcieThroughput := "get pcie throughput"
	pcieThroughput, err := ixml.GetPcieThroughput(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetPcieThroughput, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetPcieThroughput, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("pcie_receive_bytes_per_second", pcieThroughput.ReceiveBytesPerSecond, "Iluvatar GPU PCIe receive throughput in bytes per second, as reported by IXML.", map[string]string{
				"gpu": gpuLabel,
			}),
			metric.NewGaugeData("pcie_transmit_bytes_per_second", pcieThroughput.TransmitBytesPerSecond, "Iluvatar GPU PCIe transmit throughput in bytes per second, as reported by IXML.", map[string]string{
				"gpu": gpuLabel,
			}),
		)
	}

	// Temperature.
	operationGetTemperature := "get temperature"
	temperature, err := ixml.GetTemperature(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetTemperature, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetTemperature, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("temperature_celsius", temperature, "current Iluvatar GPU temperature in degrees Celsius.", map[string]string{
				"gpu": gpuLabel,
			}),
		)
	}

	// Fan speed.
	operationGetFanSpeed := "get fan speed"
	fanSpeed, err := ixml.GetFanSpeed(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetFanSpeed, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetFanSpeed, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("fan_speed_percent", float64(fanSpeed), "current Iluvatar GPU fan speed as a percentage of the maximum.", map[string]string{
				"gpu": gpuLabel,
			}),
		)
	}

	// Utilization.
	operationGetUtilization := "get utilization"
	utilization, err := ixml.GetUtilization(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetUtilization, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetUtilization, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("utilization_percent", float64(utilization.GPU), "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.", map[string]string{
				"gpu": gpuLabel,
				"ip":  "gpu",
			}),
			metric.NewGaugeData("utilization_percent", float64(utilization.Memory), "Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block.", map[string]string{
				"gpu": gpuLabel,
				"ip":  "memory",
			}),
		)
	}

	// Memory.
	operationGetMemoryInfo := "get memory info"
	memoryInfo, err := ixml.GetMemoryInfo(ctx, device)
	if err != nil {
		if !ixml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetMemoryInfo, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetMemoryInfo, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("memory_total_bytes", float64(memoryInfo.Total), "total Iluvatar GPU memory capacity in bytes.", map[string]string{
				"gpu": gpuLabel,
			}),
			metric.NewGaugeData("memory_used_bytes", float64(memoryInfo.Used), "current allocated Iluvatar GPU memory in bytes.", map[string]string{
				"gpu": gpuLabel,
			}),
		)
	}

	// Clock.
	for ip, clockType := range iluvatarClockIpMap {
		operationGetClock := fmt.Sprintf("get %s clock", ip)
		value, err := ixml.GetClock(ctx, device, clockType)
		if err != nil {
			if !ixml.IsNotSupported(err) {
				return nil, fmt.Errorf("failed to %s: %w", operationGetClock, err)
			}
			log.Debugf("operation %s not supported on gpu %d", operationGetClock, gpuId)
		} else {
			metrics = append(
				metrics,
				metric.NewGaugeData("clock_mhz", float64(value), "current Iluvatar GPU clock frequency in megahertz, by IP block.", map[string]string{
					"gpu": gpuLabel,
					"ip":  ip,
				}),
			)
		}
	}

	// Ecc memory.
	for errorTypeLabel, errorType := range iluvatarEccErrorTypeMap {
		operationGetEccErrors := fmt.Sprintf("get %s ecc errors", errorTypeLabel)
		value, err := ixml.GetTotalEccErrors(ctx, device, errorType)
		if err != nil {
			if !ixml.IsNotSupported(err) {
				return nil, fmt.Errorf("failed to %s: %w", operationGetEccErrors, err)
			}
			log.Debugf("operation %s not supported on gpu %d", operationGetEccErrors, gpuId)
		} else {
			metrics = append(
				metrics,
				metric.NewCounterData("ecc_memory_errors_total", float64(value), "cumulative Iluvatar GPU aggregate ECC errors by error type, as reported by IXML.", map[string]string{
					"gpu":        gpuLabel,
					"error_type": errorTypeLabel,
				}),
			)
		}
	}

	return metrics, nil
}
