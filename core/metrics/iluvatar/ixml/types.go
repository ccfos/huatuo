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

// Device is an opaque IXML device handle (ixmlDevice_t).
type Device uintptr

// ClockType identifies a clock domain (ixmlClockType_t).
type ClockType uint32

const (
	ClockGraphics ClockType = iota // IXML_CLOCK_GRAPHICS.
	ClockSM                        // IXML_CLOCK_SM.
	ClockMem                       // IXML_CLOCK_MEM.
	ClockVideo                     // IXML_CLOCK_VIDEO.
)

// TemperatureSensor identifies a temperature sensor (ixmlTemperatureSensors_t).
type TemperatureSensor uint32

const (
	TemperatureGPU TemperatureSensor = iota // IXML_TEMPERATURE_GPU.
)

// PcieUtilCounter selects a PCIe throughput counter (ixmlPcieUtilCounter_t).
type PcieUtilCounter uint32

const (
	PcieUtilTxBytes PcieUtilCounter = iota // IXML_PCIE_UTIL_TX_BYTES.
	PcieUtilRxBytes                        // IXML_PCIE_UTIL_RX_BYTES.
)

// MemoryErrorType selects an ECC error correctability (ixmlMemoryErrorType_t).
type MemoryErrorType uint32

const (
	MemoryErrorCorrected   MemoryErrorType = iota // IXML_MEMORY_ERROR_TYPE_CORRECTED.
	MemoryErrorUncorrected                        // IXML_MEMORY_ERROR_TYPE_UNCORRECTED.
)

// EccCounterType selects an ECC counter scope (ixmlEccCounterType_t).
type EccCounterType uint32

const (
	VolatileECC  EccCounterType = iota // IXML_VOLATILE_ECC.
	AggregateECC                       // IXML_AGGREGATE_ECC.
)

// pciBusIDBufferSize mirrors IXML_DEVICE_PCI_BUS_ID_BUFFER_SIZE.
const pciBusIDBufferSize = 32

// pciBusIDLegacyBufferSize mirrors IXML_DEVICE_PCI_BUS_ID_BUFFER_V2_SIZE.
const pciBusIDLegacyBufferSize = 16

// PciInfo mirrors ixmlPciInfo_t.
type PciInfo struct {
	BusIDLegacy    [pciBusIDLegacyBufferSize]byte
	Domain         uint32
	Bus            uint32
	Device         uint32
	PciDeviceID    uint32
	PciSubSystemID uint32
	BusID          [pciBusIDBufferSize]byte
}

// Utilization mirrors ixmlUtilization_t.
type Utilization struct {
	GPU    uint32 // GPU core utilization percent.
	Memory uint32 // Memory utilization percent.
}

// Memory mirrors ixmlMemory_t. All fields are in bytes.
type Memory struct {
	Total uint64
	Free  uint64
	Used  uint64
}

// IXML raw symbols, bound from libixml.so at load time.
var (
	// Lifecycle and error symbols.
	ixmlInit        func() Return
	ixmlShutdown    func() Return
	ixmlErrorString func(Return) string

	// System symbols.
	ixmlSystemGetDriverVersion func(*byte, uint32) Return
	ixmlSystemGetIXMLVersion   func(*byte, uint32) Return

	// Device enumeration and identity symbols.
	ixmlDeviceGetCount         func(*uint32) Return
	ixmlDeviceGetHandleByIndex func(uint32, *Device) Return
	ixmlDeviceGetName          func(Device, *byte, uint32) Return
	ixmlDeviceGetUUID          func(Device, *byte, uint32) Return
	ixmlDeviceGetSerial        func(Device, *byte, uint32) Return
	ixmlDeviceGetPciInfo       func(Device, *PciInfo) Return
	pciInfoSymbol              string

	// Telemetry symbols.
	ixmlDeviceGetPowerUsage             func(Device, *uint32) Return
	ixmlDeviceGetCurrPcieLinkGeneration func(Device, *uint32) Return
	ixmlDeviceGetCurrPcieLinkWidth      func(Device, *uint32) Return
	ixmlDeviceGetPcieThroughput         func(Device, PcieUtilCounter, *uint32) Return
	ixmlDeviceGetTemperature            func(Device, TemperatureSensor, *uint32) Return
	ixmlDeviceGetFanSpeed               func(Device, *uint32) Return
	ixmlDeviceGetUtilizationRates       func(Device, *Utilization) Return
	ixmlDeviceGetMemoryInfo             func(Device, *Memory) Return
	ixmlDeviceGetClockInfo              func(Device, ClockType, *uint32) Return
	ixmlDeviceGetTotalEccErrors         func(Device, MemoryErrorType, EccCounterType, *uint64) Return
)
