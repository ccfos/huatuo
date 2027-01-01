// Copyright 2026 The HuaTuo Authors
// Copyright 2026 The Ascend Authors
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
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ccfos/huatuo/core/metrics/ascend/dcmi"
	"github.com/ccfos/huatuo/core/metrics/ascend/hccn"
	"github.com/ccfos/huatuo/core/metrics/ascend/pcie"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing("ascend_npu", newAscendNpuCollector)
}

// deviceKey identifies a single NPU device.
type deviceKey struct {
	cardId, deviceId uint32
}

// npuCache holds topology data that is static after DcInit.
// It is invalidated and rebuilt when DcInit is re-called.
type npuCache struct {
	devices []deviceKey
}

type ascendTopologyProvider interface {
	cardList(ctx context.Context) ([]int32, error)
	deviceCount(ctx context.Context, cardID int32) (int32, error)
}

type dcmiTopologyProvider struct{}

func (dcmiTopologyProvider) cardList(ctx context.Context) ([]int32, error) {
	_, cards, err := dcmi.DcGetCardList(ctx)
	return cards, err
}

func (dcmiTopologyProvider) deviceCount(ctx context.Context, cardID int32) (int32, error) {
	return dcmi.DcGetDeviceNumInCard(ctx, cardID)
}

type ascendNpuCollector struct {
	cache    atomic.Pointer[npuCache]
	topology ascendTopologyProvider
}

func newAscendNpuCollector() (*tracing.EventTracingAttr, error) {
	if err := dcmi.DcInit(); err != nil {
		log.Errorf("ascend: DcInit failed: %v", err)
		return nil, types.ErrNotSupported
	}

	c := newAscendNpuCollectorWithTopology(dcmiTopologyProvider{})
	return &tracing.EventTracingAttr{
		TracingData: c,
		Flag:        tracing.FlagMetric,
	}, nil
}

func newAscendNpuCollectorWithTopology(topology ascendTopologyProvider) *ascendNpuCollector {
	c := &ascendNpuCollector{topology: topology}
	if _, err := c.refreshCache(context.Background()); err != nil {
		// Keep the collector registered so a transient startup failure can be
		// retried by the first metric scrape.
		log.Errorf("ascend: failed to discover NPU topology: %v", err)
	}
	return c
}

func (a *ascendNpuCollector) Update() ([]*metric.Data, error) {
	ctx := context.Background()
	devices, err := a.getDevices(ctx)
	if err != nil {
		return nil, err
	}

	metrics, err := ascendCollectMetrics(ctx, devices)
	if err != nil {
		var dcmiErr *dcmi.Error
		if ok := errors.As(err, &dcmiErr); ok {
			log.Errorf("ascend_npu: dcmi error, re-initing and retrying: %v", err)

			if err := dcmi.DcInit(); err != nil {
				return nil, fmt.Errorf("failed to re-init dcmi: %w", err)
			}
			a.cache.Store(nil)
			devices, discoveryErr := a.getDevices(ctx)
			if discoveryErr != nil {
				return nil, fmt.Errorf("rediscover NPU topology after DCMI re-init: %w", discoveryErr)
			}
			return ascendCollectMetrics(ctx, devices)
		}

		return nil, err
	}

	return metrics, nil
}

func (a *ascendNpuCollector) getDevices(ctx context.Context) ([]deviceKey, error) {
	if c := a.cache.Load(); c != nil {
		return c.devices, nil
	}
	return a.refreshCache(ctx)
}

func (a *ascendNpuCollector) refreshCache(ctx context.Context) ([]deviceKey, error) {
	cardList, err := a.topology.cardList(ctx)
	if err != nil {
		return nil, fmt.Errorf("discover Ascend card list: %w", err)
	}

	var devices []deviceKey
	for _, cardId := range cardList {
		deviceNum, err := a.topology.deviceCount(ctx, cardId)
		if err != nil {
			return nil, fmt.Errorf("discover devices for Ascend card %d: %w", cardId, err)
		}
		for devId := int32(0); devId < deviceNum; devId++ {
			devices = append(devices, deviceKey{uint32(cardId), uint32(devId)})
		}
	}

	a.cache.Store(&npuCache{devices: devices})
	return devices, nil
}

func ascendCollectMetrics(ctx context.Context, devices []deviceKey) ([]*metric.Data, error) {
	if len(devices) == 0 {
		return nil, fmt.Errorf("no npu devices found")
	}

	var (
		metrics []*metric.Data
		mu      sync.Mutex
	)
	eg, subCtx := errgroup.WithContext(ctx)
	for _, dev := range devices {
		eg.Go(func() error {
			npuMetrics, err := ascendCollectNpuMetrics(subCtx, dev.cardId, dev.deviceId)
			if err != nil {
				return fmt.Errorf("failed to collect npu metrics for card %d device %d: %w",
					dev.cardId, dev.deviceId, err)
			}
			mu.Lock()
			metrics = append(metrics, npuMetrics...)
			mu.Unlock()
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}

	return metrics, nil
}

// ascendCollectNpuMetrics collects all metrics for a single NPU device.
// All groups run in parallel and are best-effort — individual failures
// do not block other groups.
func ascendCollectNpuMetrics(ctx context.Context, cardId, deviceId uint32) ([]*metric.Data, error) {
	metrics := make([]*metric.Data, 0, 32)
	cfg := configSnapshot()

	npuLabels := map[string]string{
		"card":   strconv.Itoa(int(cardId)),
		"device": strconv.Itoa(int(deviceId)),
	}

	t := time.Now()
	type metricResult struct {
		data []*metric.Data
	}
	ch := make(chan metricResult, 11)
	var wg sync.WaitGroup

	if cfg.AscendNPU.EnableDCMI {
		// Health
		wg.Add(1)
		go func() {
			defer wg.Done()
			if h, err := dcmi.DcGetDeviceHealth(ctx, cardId, deviceId); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: health for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_device_health", float64(h),
						"NPU health code: 0 normal, 1 minor, 2 major, 3 critical, 4294967295 absent or not started.", npuLabels),
				}}
			}
		}()

		// Power
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p, err := dcmi.DcGetDevicePowerInfo(ctx, cardId, deviceId); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: power for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_power", float64(p),
						"NPU device power consumption in watts.", npuLabels),
				}}
			}
		}()

		// Temperature
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tmp, err := dcmi.DcGetDeviceTemperature(ctx, cardId, deviceId); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: temperature for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_temperature", float64(tmp),
						"NPU device temperature in degrees Celsius.", npuLabels),
				}}
			}
		}()

		// Voltage
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := dcmi.DcGetDeviceVoltage(ctx, cardId, deviceId); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: voltage for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_voltage", float64(v),
						"NPU device voltage in volts.", npuLabels),
				}}
			}
		}()

		// Utilization rates
		wg.Add(1)
		go func() {
			defer wg.Done()
			utilTypes := []struct {
				metricName string
				help       string
				devType    dcmi.DeviceType
			}{
				{
					metricName: "npu_util_rate_hbm",
					help:       "NPU HBM memory utilization reported by DCMI; percent (0-100).",
					devType:    dcmi.DeviceTypeHBM,
				},
				{
					metricName: "npu_util_rate_ai_core",
					help:       "NPU AI core utilization reported by DCMI; percent (0-100).",
					devType:    dcmi.DeviceTypeAICore,
				},
				{
					metricName: "npu_util_rate_vector_core",
					help:       "NPU vector core utilization reported by DCMI; percent (0-100).",
					devType:    dcmi.DeviceTypeVectorCore,
				},
				{
					metricName: "npu_util_rate_ai_cpu",
					help:       "NPU AI CPU utilization reported by DCMI; percent (0-100).",
					devType:    dcmi.DeviceTypeAICPU,
				},
				{
					metricName: "npu_util_rate_ctrl_cpu",
					help:       "NPU control CPU utilization reported by DCMI; percent (0-100).",
					devType:    dcmi.DeviceTypeCtrlCPU,
				},
			}
			var data []*metric.Data
			for _, ut := range utilTypes {
				rate, err := dcmi.DcGetDeviceUtilizationRate(ctx, cardId, deviceId, ut.devType)
				if err != nil {
					if !dcmi.IsNotSupported(err) {
						log.Debugf("ascend: utilization %s for card %d device %d failed: %v", ut.devType.Name, cardId, deviceId, err)
					}
					continue
				}
				data = append(
					data,
					metric.NewGaugeData(ut.metricName, float64(rate),
						ut.help, npuLabels),
				)
			}
			ch <- metricResult{data}
		}()

		// Frequencies
		wg.Add(1)
		go func() {
			defer wg.Done()
			freqTypes := []struct {
				metricName string
				help       string
				devType    dcmi.DeviceType
			}{
				{
					metricName: "npu_freq_ai_core",
					help:       "NPU AI-core clock frequency in megahertz.",
					devType:    dcmi.FreqTypeAICore,
				},
				{
					metricName: "npu_freq_ctrl_cpu",
					help:       "NPU control-CPU clock frequency in megahertz.",
					devType:    dcmi.FreqTypeCtrlCPU,
				},
				{
					metricName: "npu_freq_ai_core_rated",
					help:       "NPU rated AI-core clock frequency in megahertz.",
					devType:    dcmi.FreqTypeAICoreRated,
				},
			}
			var data []*metric.Data
			for _, ft := range freqTypes {
				freq, err := dcmi.DcGetDeviceFrequency(ctx, cardId, deviceId, ft.devType)
				if err != nil {
					if !dcmi.IsNotSupported(err) {
						log.Debugf("ascend: frequency %s for card %d device %d failed: %v", ft.devType.Name, cardId, deviceId, err)
					}
					continue
				}
				data = append(
					data,
					metric.NewGaugeData(ft.metricName, float64(freq),
						ft.help, npuLabels),
				)
			}
			ch <- metricResult{data}
		}()

		// Network health
		wg.Add(1)
		go func() {
			defer wg.Done()
			if netHealth, err := dcmi.DcGetDeviceNetWorkHealth(ctx, cardId, deviceId); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: network health for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_device_network_health", float64(netHealth),
						"NPU RoCE connectivity: 0 OK, 1 socket failure, 2 receive timeout, 3 unreachable, 4 probe timeout, 5 send failure, 6 initializing, 7 thread failure, 8 setting IP.", npuLabels),
				}}
			}
		}()

		// HBM info
		wg.Add(1)
		go func() {
			defer wg.Done()
			if hbmInfo, err := dcmi.DcGetHbmInfo(ctx, cardId, deviceId); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: HBM info for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_hbm_mem_capacity", float64(hbmInfo.MemorySize), "total NPU HBM capacity in MB as reported by DCMI.", npuLabels),
					metric.NewGaugeData("npu_hbm_freq", float64(hbmInfo.Frequency), "NPU HBM frequency in MHz.", npuLabels),
					metric.NewGaugeData("npu_freq_hbm", float64(hbmInfo.Frequency), "NPU HBM frequency in MHz.", npuLabels),
					metric.NewGaugeData("npu_hbm_usage", float64(hbmInfo.Usage), "current NPU HBM memory usage in MB as reported by DCMI.", npuLabels),
					metric.NewGaugeData("npu_hbm_temperature", float64(hbmInfo.Temp), "NPU HBM temperature in degrees Celsius.", npuLabels),
					metric.NewGaugeData("npu_hbm_bandwidth_util", float64(hbmInfo.BandWidthUtilRate), "NPU HBM bandwidth utilization reported by DCMI; percent (0-100).", npuLabels),
					metric.NewGaugeData("npu_util_rate_hbm_bw", float64(hbmInfo.BandWidthUtilRate), "NPU HBM bandwidth utilization reported by DCMI; percent (0-100).", npuLabels),
				}}
			}
		}()

		// ECC info
		wg.Add(1)
		go func() {
			defer wg.Done()
			if eccInfo, err := dcmi.DcGetDeviceEccInfo(ctx, cardId, deviceId, dcmi.DcmiDeviceTypeHBM); err != nil {
				if !dcmi.IsNotSupported(err) {
					log.Debugf("ascend: ECC info for card %d device %d failed: %v", cardId, deviceId, err)
				}
			} else {
				ch <- metricResult{[]*metric.Data{
					metric.NewGaugeData("npu_hbm_ecc_enable", float64(eccInfo.EnableFlag), "NPU HBM ECC status reported by DCMI: 0 disabled, 1 enabled.", npuLabels),
					metric.NewCounterData("npu_hbm_single_bit_error_cnt", float64(eccInfo.SingleBitErrorCnt), "cumulative NPU HBM single-bit ECC errors since system restart.", npuLabels),
					metric.NewCounterData("npu_hbm_double_bit_error_cnt", float64(eccInfo.DoubleBitErrorCnt), "cumulative NPU HBM double-bit ECC errors since system restart.", npuLabels),
					metric.NewCounterData("npu_hbm_total_single_bit_error_cnt", float64(eccInfo.TotalSingleBitErrorCnt), "lifetime HBM single-bit ECC errors reported by DCMI.", npuLabels),
					metric.NewCounterData("npu_hbm_total_double_bit_error_cnt", float64(eccInfo.TotalDoubleBitErrorCnt), "lifetime HBM double-bit ECC errors reported by DCMI.", npuLabels),
					metric.NewCounterData("npu_hbm_single_bit_isolated_pages_cnt", float64(eccInfo.SingleBitIsolatedPagesCnt), "HBM pages isolated because of single-bit ECC errors reported by DCMI.", npuLabels),
					metric.NewCounterData("npu_hbm_double_bit_isolated_pages_cnt", float64(eccInfo.DoubleBitIsolatedPagesCnt), "HBM pages isolated because of double-bit ECC errors reported by DCMI.", npuLabels),
				}}
			}
		}()
	}

	// PCIe link info
	if cfg.AscendNPU.EnablePCIe {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch <- metricResult{collectPCIeMetrics(ctx, cardId, deviceId)}
		}()
	}

	// HCCN network metrics
	if cfg.AscendNPU.EnableHCCN {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch <- metricResult{collectHccnMetrics(int32(cardId), int32(deviceId), npuLabels)}
		}()
	}

	go func() {
		wg.Wait()
		close(ch)
	}()

	for r := range ch {
		metrics = append(metrics, r.data...)
	}

	log.Debugf("ascend: card %d device %d took %v", cardId, deviceId, time.Since(t))
	return metrics, nil
}

func collectPCIeMetrics(ctx context.Context, cardId, deviceId uint32) []*metric.Data {
	bdf, err := dcmi.DcGetPCIeBusInfo(ctx, cardId, deviceId)
	if err != nil {
		if !dcmi.IsNotSupported(err) {
			log.Debugf("ascend: PCIe BDF for card %d device %d failed: %v", cardId, deviceId, err)
		}
		return nil
	}
	linkInfo, err := pcie.GetPCIeLinkInfo(bdf)
	if err != nil {
		log.Debugf("ascend: PCIe link info for %s failed: %v", bdf, err)
		return nil
	}
	labels := map[string]string{
		"card":   strconv.Itoa(int(cardId)),
		"device": strconv.Itoa(int(deviceId)),
		"bdf":    bdf,
	}
	return []*metric.Data{
		metric.NewGaugeData("npu_link_cap_speed", linkInfo.CapSpeed,
			"NPU PCIe link maximum speed in GT/s.", labels),
		metric.NewGaugeData("npu_link_cap_width", float64(linkInfo.CapWidth),
			"NPU PCIe link maximum width in lanes.", labels),
		metric.NewGaugeData("npu_link_status_speed", linkInfo.StatusSpeed,
			"NPU PCIe link current speed in GT/s.", labels),
		metric.NewGaugeData("npu_link_status_width", float64(linkInfo.StatusWidth),
			"NPU PCIe link current width in lanes.", labels),
	}
}

// hccnStatMetrics maps hccn_tool stat keys to Prometheus metric names.
var hccnStatMetrics = map[string]struct {
	name string
	help string
}{
	"mac_tx_mac_pause_num": {
		name: "npu_mac_tx_mac_pause_num",
		help: "cumulative NPU MAC pause frames transmitted, as reported by hccn_tool.",
	},
	"mac_rx_mac_pause_num": {
		name: "npu_mac_rx_mac_pause_num",
		help: "cumulative NPU MAC pause frames received, as reported by hccn_tool.",
	},
	"mac_tx_pfc_pkt_num": {
		name: "npu_mac_tx_pfc_pkt_num",
		help: "cumulative NPU priority flow-control frames transmitted, as reported by hccn_tool.",
	},
	"mac_rx_pfc_pkt_num": {
		name: "npu_mac_rx_pfc_pkt_num",
		help: "cumulative NPU priority flow-control frames received, as reported by hccn_tool.",
	},
	"mac_tx_bad_pkt_num": {
		name: "npu_mac_tx_bad_pkt_num",
		help: "cumulative NPU bad MAC packets transmitted, as reported by hccn_tool.",
	},
	"mac_rx_bad_pkt_num": {
		name: "npu_mac_rx_bad_pkt_num",
		help: "cumulative NPU bad MAC packets received, as reported by hccn_tool.",
	},
	"roce_tx_err_pkt_num": {
		name: "npu_roce_tx_err_pkt_num",
		help: "cumulative NPU erroneous RoCE packets transmitted, as reported by hccn_tool.",
	},
	"roce_rx_err_pkt_num": {
		name: "npu_roce_rx_err_pkt_num",
		help: "cumulative NPU erroneous RoCE packets received, as reported by hccn_tool.",
	},
	"roce_tx_all_pkt_num": {
		name: "npu_roce_tx_all_pkt_num",
		help: "cumulative NPU RoCE packets transmitted, as reported by hccn_tool.",
	},
	"roce_rx_all_pkt_num": {
		name: "npu_roce_rx_all_pkt_num",
		help: "cumulative NPU RoCE packets received, as reported by hccn_tool.",
	},
	"roce_new_pkt_rty_num": {
		name: "npu_roce_new_pkt_rty_num",
		help: "cumulative NPU RoCE packet retries reported by hccn_tool.",
	},
	"roce_out_of_order_num": {
		name: "npu_roce_out_of_order_num",
		help: "cumulative NPU out-of-order RoCE packets reported by hccn_tool.",
	},
	"roce_rx_cnp_pkt_num": {
		name: "npu_roce_rx_cnp_pkt_num",
		help: "cumulative NPU RoCE congestion-notification packets received, as reported by hccn_tool.",
	},
	"roce_tx_cnp_pkt_num": {
		name: "npu_roce_tx_cnp_pkt_num",
		help: "cumulative NPU RoCE congestion-notification packets transmitted, as reported by hccn_tool.",
	},
}

// hccnOptMetrics maps hccn_tool optical keys to Prometheus metric names.
var hccnOptMetrics = map[string]struct {
	name string
	help string
}{
	"Temperature": {
		name: "npu_opt_temperature",
		help: "NPU optical-module temperature; raw hccn_tool value, device-defined units or encoding.",
	},
	"Temp_High_Thres": {
		name: "npu_opt_temperature_high_thres",
		help: "NPU optical-module high temperature threshold; raw hccn_tool value, device-defined units or encoding.",
	},
	"Temp_Low_Thres": {
		name: "npu_opt_temperature_low_thres",
		help: "NPU optical-module low temperature threshold; raw hccn_tool value, device-defined units or encoding.",
	},
	"Vcc": {
		name: "npu_opt_voltage",
		help: "NPU optical-module supply voltage; raw hccn_tool value, device-defined units or encoding.",
	},
	"Vcc_High_Thres": {
		name: "npu_opt_voltage_high_thres",
		help: "NPU optical-module high supply-voltage threshold; raw hccn_tool value, device-defined units or encoding.",
	},
	"Vcc_Low_Thres": {
		name: "npu_opt_voltage_low_thres",
		help: "NPU optical-module low supply-voltage threshold; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Power0": {
		name: "npu_opt_tx_power_lane0",
		help: "NPU transmit optical power on lane 0; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Power1": {
		name: "npu_opt_tx_power_lane1",
		help: "NPU transmit optical power on lane 1; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Power2": {
		name: "npu_opt_tx_power_lane2",
		help: "NPU transmit optical power on lane 2; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Power3": {
		name: "npu_opt_tx_power_lane3",
		help: "NPU transmit optical power on lane 3; raw hccn_tool value, device-defined units or encoding.",
	},
	"Rx_Power0": {
		name: "npu_opt_rx_power_lane0",
		help: "NPU receive optical power on lane 0; raw hccn_tool value, device-defined units or encoding.",
	},
	"Rx_Power1": {
		name: "npu_opt_rx_power_lane1",
		help: "NPU receive optical power on lane 1; raw hccn_tool value, device-defined units or encoding.",
	},
	"Rx_Power2": {
		name: "npu_opt_rx_power_lane2",
		help: "NPU receive optical power on lane 2; raw hccn_tool value, device-defined units or encoding.",
	},
	"Rx_Power3": {
		name: "npu_opt_rx_power_lane3",
		help: "NPU receive optical power on lane 3; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Bias0": {
		name: "npu_opt_tx_bias_lane0",
		help: "NPU laser bias current on lane 0; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Bias1": {
		name: "npu_opt_tx_bias_lane1",
		help: "NPU laser bias current on lane 1; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Bias2": {
		name: "npu_opt_tx_bias_lane2",
		help: "NPU laser bias current on lane 2; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Bias3": {
		name: "npu_opt_tx_bias_lane3",
		help: "NPU laser bias current on lane 3; raw hccn_tool value, device-defined units or encoding.",
	},
	"Tx_Los_Flag": {
		name: "npu_opt_tx_los",
		help: "NPU optical-module transmit loss-of-signal code; raw hccn_tool value, device-defined units or encoding.",
	},
	"Rx_Los_Flag": {
		name: "npu_opt_rx_los",
		help: "NPU optical-module receive loss-of-signal code; raw hccn_tool value, device-defined units or encoding.",
	},
	"Media_SNR_Lane0": {
		name: "npu_opt_media_snr_lane0",
		help: "NPU media signal-to-noise ratio on lane 0; raw hccn_tool value, device-defined units or encoding.",
	},
	"Media_SNR_Lane1": {
		name: "npu_opt_media_snr_lane1",
		help: "NPU media signal-to-noise ratio on lane 1; raw hccn_tool value, device-defined units or encoding.",
	},
	"Media_SNR_Lane2": {
		name: "npu_opt_media_snr_lane2",
		help: "NPU media signal-to-noise ratio on lane 2; raw hccn_tool value, device-defined units or encoding.",
	},
	"Media_SNR_Lane3": {
		name: "npu_opt_media_snr_lane3",
		help: "NPU media signal-to-noise ratio on lane 3; raw hccn_tool value, device-defined units or encoding.",
	},
}

func collectHccnMetrics(cardId, deviceId int32, npuLabels map[string]string) []*metric.Data {
	phyID := cardId
	if logicID, err := dcmi.DcGetDeviceLogicID(cardId, deviceId); err != nil {
		if !dcmi.IsNotSupported(err) {
			log.Debugf("ascend: DcGetDeviceLogicID(%d, %d) failed, using cardId as phyID: %v", cardId, deviceId, err)
		}
	} else if phy, err := dcmi.DcGetPhysicIDFromLogicID(uint32(logicID)); err != nil {
		if !dcmi.IsNotSupported(err) {
			log.Debugf("ascend: DcGetPhysicIDFromLogicID(%d) failed, using cardId as phyID: %v", logicID, err)
		}
	} else {
		phyID = phy
	}

	type hccnResult struct {
		data []*metric.Data
	}
	ch := make(chan hccnResult, 4)
	var wg sync.WaitGroup

	// Link status
	wg.Add(1)
	go func() {
		defer wg.Done()
		status, err := hccn.GetLinkStatus(phyID)
		if err != nil {
			log.Debugf("ascend: hccn link status for phy %d failed: %v", phyID, err)
			return
		}
		linkVal := float64(0)
		if status == "UP" {
			linkVal = 1
		}
		ch <- hccnResult{[]*metric.Data{
			metric.NewGaugeData("npu_network_port_link_status", linkVal,
				"NPU network-port link flag: 1 when hccn_tool reports UP, otherwise 0.", npuLabels),
		}}
	}()

	// Bandwidth
	wg.Add(1)
	go func() {
		defer wg.Done()
		tx, rx, err := hccn.GetInterfaceTraffic(phyID)
		if err != nil {
			log.Debugf("ascend: hccn bandwidth for phy %d failed: %v", phyID, err)
			return
		}
		ch <- hccnResult{[]*metric.Data{
			metric.NewGaugeData("npu_roce_tx_rate", tx, "NPU RoCE transmit rate in MB/sec.", npuLabels),
			metric.NewGaugeData("npu_roce_rx_rate", rx, "NPU RoCE receive rate in MB/sec.", npuLabels),
		}}
	}()

	// Stat counters
	wg.Add(1)
	go func() {
		defer wg.Done()
		statInfo, err := hccn.GetStatInfo(phyID)
		if err != nil {
			log.Debugf("ascend: hccn stat for phy %d failed: %v", phyID, err)
			return
		}
		var data []*metric.Data
		for key, definition := range hccnStatMetrics {
			if val, ok := statInfo[key]; ok {
				data = append(
					data,
					metric.NewCounterData(definition.name, float64(val), definition.help, npuLabels),
				)
			}
		}
		ch <- hccnResult{data}
	}()

	// Optical info
	wg.Add(1)
	go func() {
		defer wg.Done()
		optInfo, err := hccn.GetOpticalInfo(phyID)
		if err != nil {
			log.Debugf("ascend: hccn optical for phy %d failed: %v", phyID, err)
			return
		}
		var data []*metric.Data
		for key, definition := range hccnOptMetrics {
			if val, ok := optInfo[key]; ok {
				data = append(
					data,
					metric.NewGaugeData(definition.name, val, definition.help, npuLabels),
				)
			}
		}
		ch <- hccnResult{data}
	}()

	go func() {
		wg.Wait()
		close(ch)
	}()

	var metrics []*metric.Data
	for r := range ch {
		metrics = append(metrics, r.data...)
	}

	return metrics
}
