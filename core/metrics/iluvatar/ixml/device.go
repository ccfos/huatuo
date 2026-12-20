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
	"context"
	"errors"
)

const stringBufferSize = 96

// DeviceInfo describes basic device identity.
type DeviceInfo struct {
	Model  string // Device product name.
	UUID   string // Device UUID.
	Serial string // Board serial number.
	BDF    string // PCI bus address (domain:bus:device.function).
}

// PcieLink describes the negotiated PCIe link.
type PcieLink struct {
	Generation uint32 // Current PCIe link generation.
	Width      uint32 // Current PCIe link width in lanes.
}

// PcieThroughput describes PCIe throughput in bytes per second.
type PcieThroughput struct {
	ReceiveBytesPerSecond  float64
	TransmitBytesPerSecond float64
}

// getSdkVersion returns the IXML library version.
func (l *library) getSdkVersion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return "", err
	}
	if ixmlSystemGetIXMLVersion == nil {
		return "", notSupportedError("ixmlSystemGetIXMLVersion")
	}

	buf := make([]byte, stringBufferSize)
	if err := checkReturnCode("ixmlSystemGetIXMLVersion",
		ixmlSystemGetIXMLVersion(&buf[0], uint32(len(buf)))); err != nil {
		return "", err
	}

	return cString(buf), nil
}

// getDriverVersion returns the Iluvatar GPU driver version.
func (l *library) getDriverVersion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return "", err
	}
	if ixmlSystemGetDriverVersion == nil {
		return "", notSupportedError("ixmlSystemGetDriverVersion")
	}

	buf := make([]byte, stringBufferSize)
	if err := checkReturnCode("ixmlSystemGetDriverVersion",
		ixmlSystemGetDriverVersion(&buf[0], uint32(len(buf)))); err != nil {
		return "", err
	}

	return cString(buf), nil
}

// getDeviceCount returns the number of IXML-visible devices.
func (l *library) getDeviceCount() (uint32, error) {
	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}

	var count uint32
	if err := checkReturnCode("ixmlDeviceGetCount", ixmlDeviceGetCount(&count)); err != nil {
		return 0, err
	}
	return count, nil
}

// getHandleByIndex resolves a device handle for the given index.
func (l *library) getHandleByIndex(ctx context.Context, index uint32) (Device, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}

	var device Device
	if err := checkReturnCode("ixmlDeviceGetHandleByIndex",
		ixmlDeviceGetHandleByIndex(index, &device)); err != nil {
		return 0, err
	}
	return device, nil
}

// getDeviceInfo returns device identity information.
func (l *library) getDeviceInfo(ctx context.Context, device Device) (DeviceInfo, error) {
	if err := ctx.Err(); err != nil {
		return DeviceInfo{}, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return DeviceInfo{}, err
	}

	name := make([]byte, stringBufferSize)
	if err := checkReturnCode("ixmlDeviceGetName",
		ixmlDeviceGetName(device, &name[0], uint32(len(name)))); err != nil {
		return DeviceInfo{}, err
	}

	uuid := make([]byte, stringBufferSize)
	if err := checkReturnCode("ixmlDeviceGetUUID",
		ixmlDeviceGetUUID(device, &uuid[0], uint32(len(uuid)))); err != nil {
		return DeviceInfo{}, err
	}

	info := DeviceInfo{
		Model: cString(name),
		UUID:  cString(uuid),
	}

	// Serial and PCI info are best-effort: keep name and UUID if they fail.
	var optionalErrs []error
	if ixmlDeviceGetSerial != nil {
		serial := make([]byte, stringBufferSize)
		if err := checkReturnCode("ixmlDeviceGetSerial",
			ixmlDeviceGetSerial(device, &serial[0], uint32(len(serial)))); err == nil {
			info.Serial = cString(serial)
		} else if !IsNotSupported(err) {
			optionalErrs = append(optionalErrs, err)
		}
	}

	if ixmlDeviceGetPciInfo != nil {
		var pci PciInfo
		if err := checkReturnCode("ixmlDeviceGetPciInfo",
			ixmlDeviceGetPciInfo(device, &pci)); err == nil {
			info.BDF = pciBusID(pci)
		} else if !IsNotSupported(err) {
			optionalErrs = append(optionalErrs, err)
		}
	}

	return info, errors.Join(optionalErrs...)
}

func pciBusID(pci PciInfo) string {
	busID := cString(pci.BusID[:])
	legacy := cString(pci.BusIDLegacy[:])
	if pciInfoUsesLegacyBusID(pciInfoSymbol) {
		if legacy != "" {
			return legacy
		}
		return busID
	}
	if busID != "" {
		return busID
	}
	return legacy
}

// getPowerUsage returns the current GPU power draw in watts.
// On this CoreX IXML build, ixmlDeviceGetPowerUsage reports watts, matching ixsmi.
func (l *library) getPowerUsage(ctx context.Context, device Device) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}
	if ixmlDeviceGetPowerUsage == nil {
		return 0, notSupportedError("ixmlDeviceGetPowerUsage")
	}

	var watts uint32
	if err := checkReturnCode("ixmlDeviceGetPowerUsage",
		ixmlDeviceGetPowerUsage(device, &watts)); err != nil {
		return 0, err
	}
	// CoreX IXML and its nvml* aliases report watts, matching ixsmi.
	return float64(watts), nil
}

// getPcieLink returns the current PCIe link generation and width.
func (l *library) getPcieLink(ctx context.Context, device Device) (PcieLink, error) {
	if err := ctx.Err(); err != nil {
		return PcieLink{}, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return PcieLink{}, err
	}
	if ixmlDeviceGetCurrPcieLinkGeneration == nil || ixmlDeviceGetCurrPcieLinkWidth == nil {
		return PcieLink{}, notSupportedError("ixmlDeviceGetCurrPcieLink")
	}

	var generation uint32
	if err := checkReturnCode("ixmlDeviceGetCurrPcieLinkGeneration",
		ixmlDeviceGetCurrPcieLinkGeneration(device, &generation)); err != nil {
		return PcieLink{}, err
	}

	var width uint32
	if err := checkReturnCode("ixmlDeviceGetCurrPcieLinkWidth",
		ixmlDeviceGetCurrPcieLinkWidth(device, &width)); err != nil {
		return PcieLink{}, err
	}

	return PcieLink{Generation: generation, Width: width}, nil
}

// getPcieThroughput returns PCIe RX/TX throughput in bytes per second.
func (l *library) getPcieThroughput(ctx context.Context, device Device) (PcieThroughput, error) {
	if err := ctx.Err(); err != nil {
		return PcieThroughput{}, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return PcieThroughput{}, err
	}
	if ixmlDeviceGetPcieThroughput == nil {
		return PcieThroughput{}, notSupportedError("ixmlDeviceGetPcieThroughput")
	}

	// IXML reports PCIe throughput counters in KB/s.
	const kb = 1024

	var rx uint32
	if err := checkReturnCode("ixmlDeviceGetPcieThroughput",
		ixmlDeviceGetPcieThroughput(device, PcieUtilRxBytes, &rx)); err != nil {
		return PcieThroughput{}, err
	}

	var tx uint32
	if err := checkReturnCode("ixmlDeviceGetPcieThroughput",
		ixmlDeviceGetPcieThroughput(device, PcieUtilTxBytes, &tx)); err != nil {
		return PcieThroughput{}, err
	}

	return PcieThroughput{
		ReceiveBytesPerSecond:  float64(rx) * kb,
		TransmitBytesPerSecond: float64(tx) * kb,
	}, nil
}

// getTemperature returns the GPU temperature in degrees Celsius.
func (l *library) getTemperature(ctx context.Context, device Device) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}
	if ixmlDeviceGetTemperature == nil {
		return 0, notSupportedError("ixmlDeviceGetTemperature")
	}

	var temp uint32
	if err := checkReturnCode("ixmlDeviceGetTemperature",
		ixmlDeviceGetTemperature(device, TemperatureGPU, &temp)); err != nil {
		return 0, err
	}
	return float64(temp), nil
}

// getFanSpeed returns the fan speed as a percentage of the maximum.
func (l *library) getFanSpeed(ctx context.Context, device Device) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}
	if ixmlDeviceGetFanSpeed == nil {
		return 0, notSupportedError("ixmlDeviceGetFanSpeed")
	}

	var speed uint32
	if err := checkReturnCode("ixmlDeviceGetFanSpeed",
		ixmlDeviceGetFanSpeed(device, &speed)); err != nil {
		return 0, err
	}
	return speed, nil
}

// getUtilization returns GPU core and memory utilization rates.
func (l *library) getUtilization(ctx context.Context, device Device) (Utilization, error) {
	if err := ctx.Err(); err != nil {
		return Utilization{}, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return Utilization{}, err
	}
	if ixmlDeviceGetUtilizationRates == nil {
		return Utilization{}, notSupportedError("ixmlDeviceGetUtilizationRates")
	}

	var util Utilization
	if err := checkReturnCode("ixmlDeviceGetUtilizationRates",
		ixmlDeviceGetUtilizationRates(device, &util)); err != nil {
		return Utilization{}, err
	}
	return util, nil
}

// getMemoryInfo returns device memory usage in bytes.
func (l *library) getMemoryInfo(ctx context.Context, device Device) (Memory, error) {
	if err := ctx.Err(); err != nil {
		return Memory{}, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return Memory{}, err
	}
	if ixmlDeviceGetMemoryInfo == nil {
		return Memory{}, notSupportedError("ixmlDeviceGetMemoryInfo")
	}

	var mem Memory
	if err := checkReturnCode("ixmlDeviceGetMemoryInfo",
		ixmlDeviceGetMemoryInfo(device, &mem)); err != nil {
		return Memory{}, err
	}
	return mem, nil
}

// getClock returns the current clock frequency in MHz for a clock domain.
func (l *library) getClock(ctx context.Context, device Device, clock ClockType) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}
	if ixmlDeviceGetClockInfo == nil {
		return 0, notSupportedError("ixmlDeviceGetClockInfo")
	}

	var mhz uint32
	if err := checkReturnCode("ixmlDeviceGetClockInfo",
		ixmlDeviceGetClockInfo(device, clock, &mhz)); err != nil {
		return 0, err
	}
	return mhz, nil
}

// getTotalEccErrors returns the aggregate ECC error count by correctability.
func (l *library) getTotalEccErrors(ctx context.Context, device Device, errorType MemoryErrorType) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	l.Lock()
	defer l.Unlock()
	if err := requireReady(); err != nil {
		return 0, err
	}
	if ixmlDeviceGetTotalEccErrors == nil {
		return 0, notSupportedError("ixmlDeviceGetTotalEccErrors")
	}

	var count uint64
	if err := checkReturnCode("ixmlDeviceGetTotalEccErrors",
		ixmlDeviceGetTotalEccErrors(device, errorType, AggregateECC, &count)); err != nil {
		return 0, err
	}
	return count, nil
}

// cString converts a NUL-terminated byte buffer to a Go string.
func cString(bs []byte) string {
	for i, b := range bs {
		if b == 0 {
			return string(bs[:i])
		}
	}
	return string(bs)
}
