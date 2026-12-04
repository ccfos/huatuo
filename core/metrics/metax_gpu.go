// Copyright 2026 The HuaTuo Authors
// Copyright 2026 The MetaX Authors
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

	"github.com/ccfos/huatuo/core/metrics/metax/sml"
	"github.com/ccfos/huatuo/core/metrics/metax/sml/device"
	"github.com/ccfos/huatuo/core/metrics/metax/sml/gpu"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing("metax_gpu", newMetaxGpuCollector)
}

type metaxGpuCollector struct{}

func newMetaxGpuCollector() (*tracing.EventTracingAttr, error) {
	// Init MetaX SML lib
	if err := sml.Init(); err != nil {
		return nil, types.ErrNotSupported
	}

	return &tracing.EventTracingAttr{
		TracingData: &metaxGpuCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (m *metaxGpuCollector) Update() ([]*metric.Data, error) {
	ctx := context.Background()
	metrics, err := metaxCollectMetrics(ctx)
	if err != nil {
		var smlError *sml.Error
		if errors.As(err, &smlError) {
			log.Errorf("re-initing sml and retrying because sml error: %v", err)

			if err := sml.Init(); err != nil {
				return nil, fmt.Errorf("failed to re-init sml: %w", err)
			}
			return metaxCollectMetrics(ctx)
		}

		return nil, err
	}

	return metrics, nil
}

func metaxCollectMetrics(ctx context.Context) ([]*metric.Data, error) {
	var metrics []*metric.Data

	// SDK version
	operationGetSdkVersion := "get sdk version"
	sdkVersion, err := sml.GetSDKVersion(ctx)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetSdkVersion, err)
		}
		log.Debugf("operation %s not supported", operationGetSdkVersion)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("sdk_info", 1, "MetaX SML SDK version in labels; always 1.", map[string]string{
				"version": sdkVersion,
			}),
		)
	}

	var gpus []uint32

	// Native and VF GPUs
	nativeAndVfGpuCount := sml.GetNativeAndVFGPUCount()
	for i := uint32(0); i < nativeAndVfGpuCount; i++ {
		gpus = append(gpus, i)
	}

	// PF GPUs
	pfGpuCount := sml.GetPFGPUCount()
	const pfGpuIndexOffset = uint32(100)
	for i := pfGpuIndexOffset; i < pfGpuIndexOffset+pfGpuCount; i++ {
		gpus = append(gpus, i)
	}

	// Driver version
	if len(gpus) > 0 {
		operationGetDriverVersion := "get driver version"
		driverVersion, err := sml.GetGPUVersion(ctx, gpus[0], device.DeviceVersionUnitDriver)
		if err != nil {
			if !sml.IsNotSupported(err) {
				return nil, fmt.Errorf("failed to %s: %w", operationGetDriverVersion, err)
			}
			log.Debugf("operation %s not supported on gpu 0", operationGetDriverVersion)
		} else {
			metrics = append(
				metrics,
				metric.NewGaugeData("driver_info", 1, "MetaX GPU driver version in labels; always 1.", map[string]string{
					"version": driverVersion,
				}),
			)
		}
	}

	// GPU
	eg, subCtx := errgroup.WithContext(ctx)
	var mu sync.Mutex
	for _, gpu := range gpus {
		// Since Go 1.22, loop variables are scoped per iteration,
		// so closures capture the correct gpu value without rebinding.
		eg.Go(func() error {
			gpuMetrics, err := metaxCollectGpuMetrics(subCtx, gpu)
			if err != nil {
				return fmt.Errorf("failed to collect gpu %d metrics: %w", gpu, err)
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

// metaxCollectGpuMetrics gathers raw GPU metrics for a single GPU.
func metaxCollectGpuMetrics(ctx context.Context, gpuId uint32) ([]*metric.Data, error) {
	var metrics []*metric.Data

	// GPU info
	gpuInfo, err := sml.GetGPUInfo(ctx, gpuId)
	if err != nil {
		return nil, fmt.Errorf("failed to get gpu info: %w", err)
	}
	metrics = append(
		metrics,
		metric.NewGaugeData("info", 1, "MetaX GPU identity and topology in labels; always 1.", map[string]string{
			"gpu":          strconv.Itoa(int(gpuId)),
			"model":        gpuInfo.Model,
			"uuid":         gpuInfo.UUID,
			"bios_version": gpuInfo.BiosVersion,
			"bdf":          gpuInfo.BDF,
			"mode":         string(gpuInfo.Mode),
			"die_count":    strconv.Itoa(int(gpuInfo.DieCount)),
		}),
	)

	// Board electric
	operationListBoardWayElectricInfos := "list board way electric infos"
	boardWayElectricInfos, err := sml.ListGPUBoardWayElectricInfos(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationListBoardWayElectricInfos, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationListBoardWayElectricInfos, gpuId)
	} else {
		var totalPower float64
		for _, info := range boardWayElectricInfos {
			totalPower += float64(info.Power)
		}

		metrics = append(
			metrics,
			metric.NewGaugeData("board_power_watts", totalPower/1000, "current MetaX GPU board power consumption in watts.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
			}),
		)
	}

	// PCIe link
	operationGetPcieLinkInfo := "get pcie link info"
	pcieLinkInfo, err := sml.GetGPUPcieLinkInfo(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetPcieLinkInfo, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetPcieLinkInfo, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("pcie_link_speed_gt_per_second", float64(pcieLinkInfo.Speed), "current MetaX GPU PCIe link speed in gigatransfers per second.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
			}),
			metric.NewGaugeData("pcie_link_width_lanes", float64(pcieLinkInfo.Width), "current MetaX GPU PCIe link width in lanes.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
			}),
		)
	}

	// PCIe throughput
	operationGetPcieThroughputInfo := "get pcie throughput info"
	pcieThroughputInfo, err := sml.GetGPUPcieThroughputInfo(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetPcieThroughputInfo, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationGetPcieThroughputInfo, gpuId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("pcie_receive_bytes_per_second", float64(pcieThroughputInfo.ReceiveRate)*1000*1000, "MetaX GPU PCIe receive throughput in bytes per second, as reported by SML.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
			}),
			metric.NewGaugeData("pcie_transmit_bytes_per_second", float64(pcieThroughputInfo.TransmitRate)*1000*1000, "MetaX GPU PCIe transmit throughput in bytes per second, as reported by SML.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
			}),
		)
	}

	// MetaXLink link
	operationListMetaxlinkLinkInfos := "list metaxlink link infos"
	metaxlinkLinkInfos, err := sml.ListGPUMetaXLinkLinkInfos(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationListMetaxlinkLinkInfos, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationListMetaxlinkLinkInfos, gpuId)
	} else {
		for i, info := range metaxlinkLinkInfos {
			metrics = append(
				metrics,
				metric.NewGaugeData("metaxlink_link_speed_gt_per_second", float64(info.Speed), "current MetaX GPU MetaXLink link speed in gigatransfers per second.", map[string]string{
					"gpu":       strconv.Itoa(int(gpuId)),
					"metaxlink": strconv.Itoa(i + 1),
				}),
				metric.NewGaugeData("metaxlink_link_width_lanes", float64(info.Width), "current MetaX GPU MetaXLink link width in lanes.", map[string]string{
					"gpu":       strconv.Itoa(int(gpuId)),
					"metaxlink": strconv.Itoa(i + 1),
				}),
			)
		}
	}

	// MetaXLink throughput
	operationListMetaxlinkThroughputInfos := "list metaxlink throughput infos"
	metaxlinkThroughputInfos, err := sml.ListGPUMetaXLinkThroughputInfos(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationListMetaxlinkThroughputInfos, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationListMetaxlinkThroughputInfos, gpuId)
	} else {
		for i, info := range metaxlinkThroughputInfos {
			metrics = append(
				metrics,
				metric.NewGaugeData("metaxlink_receive_bytes_per_second", float64(info.ReceiveRate)*1000*1000, "MetaX GPU MetaXLink receive throughput in bytes per second, as reported by SML.", map[string]string{
					"gpu":       strconv.Itoa(int(gpuId)),
					"metaxlink": strconv.Itoa(i + 1),
				}),
				metric.NewGaugeData("metaxlink_transmit_bytes_per_second", float64(info.TransmitRate)*1000*1000, "MetaX GPU MetaXLink transmit throughput in bytes per second, as reported by SML.", map[string]string{
					"gpu":       strconv.Itoa(int(gpuId)),
					"metaxlink": strconv.Itoa(i + 1),
				}),
			)
		}
	}

	// MetaXLink traffic stat
	operationListMetaxlinkTrafficStatInfos := "list metaxlink traffic stat infos"
	metaxlinkTrafficStatInfos, err := sml.ListGPUMetaXLinkTrafficStatInfos(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationListMetaxlinkTrafficStatInfos, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationListMetaxlinkTrafficStatInfos, gpuId)
	} else {
		for i, info := range metaxlinkTrafficStatInfos {
			metrics = append(
				metrics,
				metric.NewCounterData("metaxlink_receive_bytes_total", float64(info.Receive), "cumulative MetaXLink bytes received, as reported by SML.", map[string]string{
					"gpu":       strconv.Itoa(int(gpuId)),
					"metaxlink": strconv.Itoa(i + 1),
				}),
				metric.NewCounterData("metaxlink_transmit_bytes_total", float64(info.Transmit), "cumulative MetaXLink bytes transmitted, as reported by SML.", map[string]string{
					"gpu":       strconv.Itoa(int(gpuId)),
					"metaxlink": strconv.Itoa(i + 1),
				}),
			)
		}
	}

	// MetaXLink AER errors
	operationListMetaxlinkAerErrorsInfos := "list metaxlink aer errors infos"
	metaxlinkAerErrorsInfos, err := sml.ListGPUMetaXLinkAerErrorsInfos(ctx, gpuId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationListMetaxlinkAerErrorsInfos, err)
		}
		log.Debugf("operation %s not supported on gpu %d", operationListMetaxlinkAerErrorsInfos, gpuId)
	} else {
		for i, info := range metaxlinkAerErrorsInfos {
			metrics = append(
				metrics,
				metric.NewCounterData("metaxlink_aer_errors_total", float64(info.CorrectableErrorsCount), "cumulative MetaXLink PCIe advanced error reports by correctability, as reported by SML.", map[string]string{
					"gpu":        strconv.Itoa(int(gpuId)),
					"metaxlink":  strconv.Itoa(i + 1),
					"error_type": "ce",
				}),
				metric.NewCounterData("metaxlink_aer_errors_total", float64(info.UncorrectableErrorsCount), "cumulative MetaXLink PCIe advanced error reports by correctability, as reported by SML.", map[string]string{
					"gpu":        strconv.Itoa(int(gpuId)),
					"metaxlink":  strconv.Itoa(i + 1),
					"error_type": "ue",
				}),
			)
		}
	}

	// Die
	eg, subCtx := errgroup.WithContext(ctx)
	var mu sync.Mutex
	for die := uint32(0); die < gpuInfo.DieCount; die++ {
		// Since Go 1.22, loop variables are scoped per iteration,
		// so closures capture the correct gpu value without rebinding.
		eg.Go(func() error {
			dieMetrics, err := metaxCollectDieMetrics(subCtx, gpuId, die, gpuInfo.Series)
			if err != nil {
				return fmt.Errorf("failed to collect die %d metrics: %w", die, err)
			}
			mu.Lock()
			metrics = append(metrics, dieMetrics...)
			mu.Unlock()
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return nil, err
	}

	return metrics, nil
}

// metaxCollectDieMetrics collects raw metrics for a specific GPU die.
func metaxCollectDieMetrics(ctx context.Context, gpuId, dieId uint32, series gpu.Series) ([]*metric.Data, error) {
	var metrics []*metric.Data

	// Die status
	operationGetDieStatus := "get die status"
	dieStatus, err := sml.GetDieStatus(ctx, gpuId, dieId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetDieStatus, err)
		}
		log.Debugf("operation %s not supported on gpu %d die %d", operationGetDieStatus, gpuId, dieId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("status", float64(dieStatus), "MetaX GPU die health code: 0 for normal; other codes identify SDK-defined faults.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
				"die": strconv.Itoa(int(dieId)),
			}),
		)
	}

	// Temperature
	operationGetTemperature := "get temperature"
	value, err := sml.GetDieTemperature(ctx, gpuId, dieId, gpu.TemperatureSensorHotspot)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetTemperature, err)
		}
		log.Debugf("operation %s not supported on gpu %d die %d", operationGetTemperature, gpuId, dieId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("temperature_celsius", value, "current MetaX GPU die temperature in degrees Celsius.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
				"die": strconv.Itoa(int(dieId)),
			}),
		)
	}

	// Utilization
	for ip, ipC := range gpu.UtilizationIpMap {
		operationGetUtilization := fmt.Sprintf("get %s utilization", ip)
		value, err := sml.GetDieUtilization(ctx, gpuId, dieId, ipC)
		if err != nil {
			if !sml.IsNotSupported(err) {
				return nil, fmt.Errorf("failed to %s: %w", operationGetUtilization, err)
			}
			log.Debugf("operation %s not supported on gpu %d die %d", operationGetUtilization, gpuId, dieId)
		} else {
			metrics = append(
				metrics,
				metric.NewGaugeData("utilization_percent", float64(value), "MetaX GPU die utilization reported by SML; percent (0-100), by IP block.", map[string]string{
					"gpu": strconv.Itoa(int(gpuId)),
					"die": strconv.Itoa(int(dieId)),
					"ip":  ip,
				}),
			)
		}
	}

	// Memory
	operationGetMemoryInfo := "get memory info"
	memoryInfo, err := sml.GetDieMemoryInfo(ctx, gpuId, dieId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetMemoryInfo, err)
		}
		log.Debugf("operation %s not supported on gpu %d die %d", operationGetMemoryInfo, gpuId, dieId)
	} else {
		metrics = append(
			metrics,
			metric.NewGaugeData("memory_total_bytes", float64(memoryInfo.Total)*1024, "total MetaX GPU die memory capacity in bytes.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
				"die": strconv.Itoa(int(dieId)),
			}),
			metric.NewGaugeData("memory_used_bytes", float64(memoryInfo.Used)*1024, "current allocated MetaX GPU die memory in bytes.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
				"die": strconv.Itoa(int(dieId)),
			}),
		)
	}

	// Clock
	for ip, ipC := range gpu.ClockIpMap {
		// For metaxGpuSeriesN, use metaxSmlClockIpMc instead of metaxSmlClockIpMc0 for memory clock
		if ip == "memory" && series == gpu.SeriesN {
			ipC = gpu.ClockIpMc
		}

		operationListClocks := fmt.Sprintf("list %s clocks", ip)
		values, err := sml.ListDieClocks(ctx, gpuId, dieId, ipC)
		if err != nil {
			if !sml.IsNotSupported(err) {
				return nil, fmt.Errorf("failed to %s: %w", operationListClocks, err)
			}
			log.Debugf("operation %s not supported on gpu %d die %d", operationListClocks, gpuId, dieId)
		} else if len(values) > 0 {
			metrics = append(
				metrics,
				metric.NewGaugeData("clock_mhz", float64(values[0]), "current MetaX GPU die clock frequency in megahertz, by IP block.", map[string]string{
					"gpu": strconv.Itoa(int(gpuId)),
					"die": strconv.Itoa(int(dieId)),
					"ip":  ip,
				}),
			)
		}
	}

	// Clocks throttle status
	operationGetClocksThrottleStatus := "get clocks throttle status"
	clocksThrottleStatus, err := sml.GetDieClocksThrottleStatus(ctx, gpuId, dieId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetClocksThrottleStatus, err)
		}
		log.Debugf("operation %s not supported on gpu %d die %d", operationGetClocksThrottleStatus, gpuId, dieId)
	} else {
		bits := getBitsFromLsbToMsb(clocksThrottleStatus)

		for i, v := range bits {
			if v == 0 {
				// Metrics are not exported when not throttling.
				continue
			}

			bit := i + 1

			if _, ok := gpu.ClocksThrottleBitReasonMap[bit]; !ok {
				log.Warnf("gpu %d die %d is clocks throttling for unknown reason bit %d", gpuId, dieId, bit)
				continue
			}

			metrics = append(
				metrics,
				metric.NewGaugeData("clocks_throttling", float64(v), "active MetaX GPU clock-throttling reason in labels; 1 while reported, omitted when inactive.", map[string]string{
					"gpu":    strconv.Itoa(int(gpuId)),
					"die":    strconv.Itoa(int(dieId)),
					"reason": gpu.ClocksThrottleBitReasonMap[bit],
				}),
			)
		}
	}

	// DPM performance level
	for ip, ipC := range gpu.DpmIpMap {
		operationGetDpmPerformanceLevel := fmt.Sprintf("get %s dpm performance level", ip)
		value, err := sml.GetDieDPMPerformanceLevel(ctx, gpuId, dieId, ipC)
		if err != nil {
			if !sml.IsNotSupported(err) {
				return nil, fmt.Errorf("failed to %s: %w", operationGetDpmPerformanceLevel, err)
			}
			log.Debugf("operation %s not supported on gpu %d die %d", operationGetDpmPerformanceLevel, gpuId, dieId)
		} else {
			metrics = append(
				metrics,
				metric.NewGaugeData("dpm_performance_level", float64(value), "current MetaX GPU dynamic power-management performance level, using SML codes by IP block.", map[string]string{
					"gpu": strconv.Itoa(int(gpuId)),
					"die": strconv.Itoa(int(dieId)),
					"ip":  ip,
				}),
			)
		}
	}

	// Ecc memory
	operationGetEccMemoryInfo := "get ecc memory info"
	eccMemoryInfo, err := sml.GetDieECCMemoryInfo(ctx, gpuId, dieId)
	if err != nil {
		if !sml.IsNotSupported(err) {
			return nil, fmt.Errorf("failed to %s: %w", operationGetEccMemoryInfo, err)
		}
		log.Debugf("operation %s not supported on gpu %d die %d", operationGetEccMemoryInfo, gpuId, dieId)
	} else {
		metrics = append(
			metrics,
			metric.NewCounterData("ecc_memory_errors_total", float64(eccMemoryInfo.SramCorrectableErrorsCount), "cumulative MetaX GPU ECC errors by memory location and error type, as reported by SML.", map[string]string{
				"gpu":         strconv.Itoa(int(gpuId)),
				"die":         strconv.Itoa(int(dieId)),
				"memory_type": "sram",
				"error_type":  "ce",
			}),
			metric.NewCounterData("ecc_memory_errors_total", float64(eccMemoryInfo.SramUncorrectableErrorsCount), "cumulative MetaX GPU ECC errors by memory location and error type, as reported by SML.", map[string]string{
				"gpu":         strconv.Itoa(int(gpuId)),
				"die":         strconv.Itoa(int(dieId)),
				"memory_type": "sram",
				"error_type":  "ue",
			}),
			metric.NewCounterData("ecc_memory_errors_total", float64(eccMemoryInfo.DramCorrectableErrorsCount), "cumulative MetaX GPU ECC errors by memory location and error type, as reported by SML.", map[string]string{
				"gpu":         strconv.Itoa(int(gpuId)),
				"die":         strconv.Itoa(int(dieId)),
				"memory_type": "dram",
				"error_type":  "ce",
			}),
			metric.NewCounterData("ecc_memory_errors_total", float64(eccMemoryInfo.DramUncorrectableErrorsCount), "cumulative MetaX GPU ECC errors by memory location and error type, as reported by SML.", map[string]string{
				"gpu":         strconv.Itoa(int(gpuId)),
				"die":         strconv.Itoa(int(dieId)),
				"memory_type": "dram",
				"error_type":  "ue",
			}),
			metric.NewCounterData("ecc_memory_retired_pages_total", float64(eccMemoryInfo.RetiredPagesCount), "cumulative MetaX GPU memory pages retired because of ECC errors, as reported by SML.", map[string]string{
				"gpu": strconv.Itoa(int(gpuId)),
				"die": strconv.Itoa(int(dieId)),
			}),
		)
	}

	return metrics, nil
}

// getBitsFromLsbToMsb extracts each bit of a uint64 value, ordered from LSB to MSB.
func getBitsFromLsbToMsb(x uint64) []uint8 {
	size := 64
	bits := make([]uint8, size)
	for i := 0; i < size; i++ {
		bits[i] = uint8((x >> i) & 1)
	}
	return bits
}
