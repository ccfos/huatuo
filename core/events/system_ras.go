// Copyright 2025, 2026 The HuaTuo Authors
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

package events

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/cloudflare/backoff"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/system_ras.c -o $BPF_DIR/system_ras.o

// Hardware error type identifiers — must stay in sync with bpf/system_ras.c.
const (
	HW_ERR_MCE       = 0
	HW_ERR_EDAC      = 1
	HW_ERR_ACPI_GHES = 2
	HW_ERR_PCIE_AER  = 3
	HW_ERR_THR       = 4 // MCE threshold (local-APIC) interrupt
	HW_ERR_ARM_GHES  = 5 // ARM processor error section (CPER §N.2.4.4, arm64 only)
)

// maxNumHWErrTypes is the total number of distinct hardware error source types.
// Any new HW_ERR_* constant must increment this value and extend hwErrTypeLabels.
const maxNumHWErrTypes = 6

// hwErrTypeLabels maps each HW_ERR_* index to its Prometheus "type" label value.
// Index must align 1:1 with the HW_ERR_* constants above.
var hwErrTypeLabels = [maxNumHWErrTypes]string{
	HW_ERR_MCE:       "mce",
	HW_ERR_EDAC:      "edac",
	HW_ERR_ACPI_GHES: "acpi",
	HW_ERR_PCIE_AER:  "aer",
	HW_ERR_THR:       "thr",
	HW_ERR_ARM_GHES:  "arm_ghes",
}

const labelType = "type"

// Error severity labels written into RasTracingData.ErrType.
const (
	ErrTypeCorrected              = "Corrected"
	ErrTypeUncorrectedRecoverable = "UncorrectedRecoverable"
	ErrTypeUncorrectedDeferred    = "UncorrectedDeferred"
	ErrTypeUncorrectedFatal       = "UncorrectedFatal"
	ErrTypeInfo                   = "Info"
	ErrTypeUnknown                = "unknown"
)

// The dynamic_array info always lives at the very end of each tracepoint
// event struct.  We read the full 512-byte buffer so the kernel never needs
// to truncate the payload.
//
// Fixed-portion byte counts (the static fields, excluding the 4-byte
// __data_loc field that precedes the dynamic area):
//
//	trace_event_raw_mc_event:           64 − 4 = 60
//	trace_event_raw_non_standard_event: 60 − 4 = 56
//	trace_event_raw_aer_event:          40 − 4 = 36
const (
	RAS_PERFEVENT_INFO_SIZE = len(abi.RASEvent{}.Info)
	DETAIL_INFO_SIZE_EDAC   = RAS_PERFEVENT_INFO_SIZE - 60
	DETAIL_INFO_SIZE_ACPI   = RAS_PERFEVENT_INFO_SIZE - 56
	DETAIL_INFO_SIZE_AER    = RAS_PERFEVENT_INFO_SIZE - 36
)

type rasEvent = abi.RASEvent

// RasTracingData is the structured record persisted by tracing.Save.
type RasTracingData struct {
	Device                  string `json:"dev"`
	Event                   string `json:"event"`
	ErrType                 string `json:"type"`
	Info                    string `json:"info"`
	kernelObservedTimestamp timeutil.Timestamp
}

const defaultThrEventBackoff = 30 * time.Minute

type rasTracing struct {
	counts     [maxNumHWErrTypes]atomic.Uint64
	thrBackoff *backoff.Backoff // THR event save cooldown
}

func init() {
	tracing.RegisterEventTracing(types.TracerNameRAS, newRasTracing)
}

func newRasTracing() (*tracing.EventTracingAttr, error) {
	if !hasRasTracepoint() {
		log.Infof("ras: kernel tracepoint subsystem absent, disabling")
		return nil, types.ErrNotSupported
	}

	backoffDur := defaultThrEventBackoff
	cfg := configSnapshot()
	if cfg.Ras.MceThrBackoff > 0 {
		backoffDur = time.Duration(cfg.Ras.MceThrBackoff) * time.Second
	}

	// max == interval so Duration() always returns a flat, non-exponential value.
	thrBO := backoff.NewWithoutJitter(backoffDur, backoffDur)
	thrBO.SetDecay(backoffDur)

	return &tracing.EventTracingAttr{
		TracingData: &rasTracing{thrBackoff: thrBO},
		Interval:    60,
		Flag:        tracing.FlagTracing | tracing.FlagMetric,
	}, nil
}

// hasRasTracepoint reports whether the running kernel exposes the tracepoints
// required by the RAS BPF object. Without them, loading or attaching fails on
// stripped VM kernels.
func hasRasTracepoint() bool {
	for _, root := range []string{
		"/sys/kernel/tracing/events",
		"/sys/kernel/debug/tracing/events",
	} {
		if _, err := os.Stat(root + "/ras"); err != nil {
			continue
		}
		if _, err := os.Stat(root + "/mce/mce_record"); err == nil {
			return true
		}
	}
	return false
}

func decodePayload[T any](info []byte) (*T, error) {
	var payload T
	if err := binary.Read(bytes.NewReader(info), binary.LittleEndian, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

// dynamicWindow resolves a kernel-supplied data-location offset/length pair
// into a sub-slice of dyn. Both values are read straight from the tracepoint
// record, so they are device/driver controlled and must be treated as
// untrusted: a non-standard CPER section (NVDIMM, CXL, or a vendor payload)
// routinely claims an offset or length larger than the fixed window that
// bpf/system_ras.c copies into userspace (RAS_PERFEVENT_INFO_SIZE). Trusting
// either value directly turns a malformed hardware event into a slice-bounds
// panic that escapes the event loop and takes down the agent, so every window
// is clamped here instead:
//
//   - only the low 16 bits of rawOffset are used, matching the __data_loc
//     encoding the kernel writes (16-bit offset);
//   - an offset below base means "no dynamic data" and yields nil;
//   - an offset at or beyond len(dyn) yields nil;
//   - the requested length is clamped to what remains, which also avoids the
//     uint32 addition wrapping when the kernel reports a wrapped length.
//
// The result aliases dyn rather than copying it, so callers must not retain it
// past the lifetime of dyn.
func dynamicWindow(dyn []byte, rawOffset, base, length uint32) []byte {
	absOff := rawOffset & 0xffff
	if absOff < base {
		return nil
	}
	off := absOff - base
	if off >= uint32(len(dyn)) {
		return nil
	}
	if remaining := uint32(len(dyn)) - off; length > remaining {
		length = remaining
	}
	return dyn[off : off+length]
}

// dataLocWindow resolves a __data_loc descriptor into a sub-slice of dyn. The
// kernel packs the absolute start of the dynamic data into the low 16 bits and
// the length of the tracepoint dynamic field into the high 16 bits. limit is an
// independent upper bound supplied by the record (the CPER section length
// here); the shorter of the two wins, and dynamicWindow still caps the result
// at the copied window.
func dataLocWindow(dyn []byte, dataLoc, base, limit uint32) []byte {
	length := dataLoc >> 16
	if limit < length {
		length = limit
	}
	return dynamicWindow(dyn, dataLoc, base, length)
}

// cstring returns the NUL-terminated string that starts at the kernel-supplied
// offset inside buf, or "" when the offset is outside the window. It is built
// on dynamicWindow so the offset is bounds-checked exactly like the raw hex
// dump path.
func cstring(buf []byte, rawOffset, base uint32) string {
	win := dynamicWindow(buf, rawOffset, base, uint32(len(buf)))
	if win == nil {
		return ""
	}
	if end := bytes.IndexByte(win, 0); end >= 0 {
		return string(win[:end])
	}
	return string(win)
}

// Bank's MCi_STATUS MSR
//
// #define MCI_STATUS_DEFERRED     BIT_ULL(44)  /* uncorrected error, deferred exception */
// #define MCI_STATUS_UC           BIT_ULL(61)  /* uncorrected error */

const (
	MCI_STATUS_DEFERRED = 1 << 44
	MCI_STATUS_UC       = 1 << 61
)

func mceErrType(status uint64) string {
	if status&MCI_STATUS_DEFERRED != 0 {
		return ErrTypeUncorrectedDeferred
	}
	if status&MCI_STATUS_UC != 0 {
		return ErrTypeUncorrectedRecoverable
	}
	return ErrTypeCorrected
}

// copy from linux kernel include/linux/edac.h
//
//   - enum hw_event_mc_err_type - type of the detected error
//   - @HW_EVENT_ERR_CORRECTED:     Corrected Error
//   - @HW_EVENT_ERR_UNCORRECTED:   Uncorrected Error (non-fatal)
//   - @HW_EVENT_ERR_DEFERRED:      Deferred Error (uncorrectable but not urgent)
//   - @HW_EVENT_ERR_FATAL:         Fatal Error (uncorrectable, unrecoverable)
//   - @HW_EVENT_ERR_INFO:          Informational (CPER informational logs)
func edacErrType(errType uint32) string {
	switch errType {
	case 0x0:
		return ErrTypeCorrected
	case 0x01:
		return ErrTypeUncorrectedRecoverable
	case 0x02:
		return ErrTypeUncorrectedDeferred
	case 0x03:
		return ErrTypeUncorrectedFatal
	case 0x04:
		return ErrTypeInfo
	default:
		return ErrTypeUnknown
	}
}

// acpiErrType maps an ACPI non-standard event severity to an error type.
//
// linux kernel include/acpi/ghes.h
//
//	enum {
//	        GHES_SEV_NO = 0x0,
//	        GHES_SEV_CORRECTED = 0x1,
//	        GHES_SEV_RECOVERABLE = 0x2,
//	        GHES_SEV_PANIC = 0x3,
//	};
//
// ghes_edac_report_mem_error()
//
// GHES_SEV_CORRECTED  → HW_EVENT_ERR_CORRECTED
// GHES_SEV_RECOVERABLE → HW_EVENT_ERR_UNCORRECTED
// GHES_SEV_PANIC      → HW_EVENT_ERR_FATAL
// GHES_SEV_NO         → HW_EVENT_ERR_INFO
func acpiErrType(sev uint8) string {
	switch sev {
	case 0x0:
		return ErrTypeInfo
	case 0x1:
		return ErrTypeCorrected
	case 0x2:
		return ErrTypeUncorrectedRecoverable
	case 0x3:
		return ErrTypeUncorrectedFatal
	default:
		return ErrTypeUnknown
	}
}

// aerErrType maps a PCIe AER severity value to an error type.
//
// linux kernel include/linux/aer.h
//
// AER_CORRECTABLE 2
// AER_FATAL 1
// AER_NONFATAL 0
func aerErrType(severity uint8) string {
	switch severity {
	case 2:
		return ErrTypeCorrected
	case 1:
		return ErrTypeUncorrectedFatal
	case 0:
		return ErrTypeUncorrectedRecoverable
	default:
		return ErrTypeUnknown
	}
}

// ---------------------------------------------------------------------------
// PCI AER error status bits (PCIe Base Spec §7.8.4)
// ---------------------------------------------------------------------------

// Correctable error status bits.
const (
	PciErrCorRcvr     uint32 = 0x00000001 /* Receiver Error */
	PciErrCorBadTlp   uint32 = 0x00000040 /* Bad TLP */
	PciErrCorBadDllp  uint32 = 0x00000080 /* Bad DLLP */
	PciErrCorRepRoll  uint32 = 0x00000100 /* REPLAY_NUM Rollover */
	PciErrCorRepTimer uint32 = 0x00001000 /* Replay Timer Timeout */
	PciErrCorAdvNfat  uint32 = 0x00002000 /* Advisory Non-Fatal */
	PciErrCorInternal uint32 = 0x00004000 /* Corrected Internal */
	PciErrCorLogOver  uint32 = 0x00008000 /* Header Log Overflow */
)

// Uncorrectable error status bits.
const (
	PciErrUncUnd       uint32 = 0x00000001 /* Undefined */
	PciErrUncDlp       uint32 = 0x00000010 /* Data Link Protocol */
	PciErrUncSurpdn    uint32 = 0x00000020 /* Surprise Down */
	PciErrUncPoisonTlp uint32 = 0x00001000 /* Poisoned TLP */
	PciErrUncFcp       uint32 = 0x00002000 /* Flow Control Protocol */
	PciErrUncCompTime  uint32 = 0x00004000 /* Completion Timeout */
	PciErrUncCompAbort uint32 = 0x00008000 /* Completer Abort */
	PciErrUncUnxComp   uint32 = 0x00010000 /* Unexpected Completion */
	PciErrUncRxOver    uint32 = 0x00020000 /* Receiver Overflow */
	PciErrUncMalfTlp   uint32 = 0x00040000 /* Malformed TLP */
	PciErrUncEcrc      uint32 = 0x00080000 /* ECRC Error */
	PciErrUncUnsup     uint32 = 0x00100000 /* Unsupported Request */
	PciErrUncAscv      uint32 = 0x00200000 /* ACS Violation */
	PciErrUncIntn      uint32 = 0x00400000 /* Uncorrectable Internal */
	PciErrUncMcptlp    uint32 = 0x00800000 /* MC Blocked TLP */
	PciErrUncAtomeg    uint32 = 0x01000000 /* AtomicOp Egress Blocked */
	PciErrUncTlpPre    uint32 = 0x02000000 /* TLP Prefix Blocked */
)

var aerCorrectableErrors = map[uint32]string{
	PciErrCorRcvr:     "Receiver Error",
	PciErrCorBadTlp:   "Bad TLP",
	PciErrCorBadDllp:  "Bad DLLP",
	PciErrCorRepRoll:  "REPLAY_NUM Rollover",
	PciErrCorRepTimer: "Replay Timer Timeout",
	PciErrCorAdvNfat:  "Advisory Non-Fatal Error",
	PciErrCorInternal: "Corrected Internal Error",
	PciErrCorLogOver:  "Header Log Overflow",
}

var aerUncorrectableErrors = map[uint32]string{
	PciErrUncUnd:       "Undefined",
	PciErrUncDlp:       "Data Link Protocol Error",
	PciErrUncSurpdn:    "Surprise Down Error",
	PciErrUncPoisonTlp: "Poisoned TLP",
	PciErrUncFcp:       "Flow Control Protocol Error",
	PciErrUncCompTime:  "Completion Timeout",
	PciErrUncCompAbort: "Completer Abort",
	PciErrUncUnxComp:   "Unexpected Completion",
	PciErrUncRxOver:    "Receiver Overflow",
	PciErrUncMalfTlp:   "Malformed TLP",
	PciErrUncEcrc:      "ECRC Error",
	PciErrUncUnsup:     "Unsupported Request Error",
	PciErrUncAscv:      "ACS Violation",
	PciErrUncIntn:      "Uncorrectable Internal Error",
	PciErrUncMcptlp:    "MC Blocked TLP",
	PciErrUncAtomeg:    "AtomicOp Egress Blocked",
	PciErrUncTlpPre:    "TLP Prefix Blocked Error",
}

func pciErrReason(status uint32, correctable bool) string {
	m := aerUncorrectableErrors
	if correctable {
		m = aerCorrectableErrors
	}
	if name, ok := m[status]; ok {
		return name
	}
	return "unknown"
}

func newRasTracingData[T any](ev *rasEvent, device, event, errType string, info T) (*RasTracingData, error) {
	b, err := json.Marshal(info)
	if err != nil {
		return nil, fmt.Errorf("marshal %s info: %w", event, err)
	}
	observedAt, err := timeutil.KtimeToTimestamp(ev.KernelObservedNS)
	if err != nil {
		return nil, fmt.Errorf("convert %s event time: %w", event, err)
	}
	return &RasTracingData{
		Device:                  device,
		Event:                   event,
		ErrType:                 errType,
		Info:                    string(b),
		kernelObservedTimestamp: observedAt,
	}, nil
}

// ---------------------------------------------------------------------------
// Per-event-type builder functions
// ---------------------------------------------------------------------------

func buildRasMceTracerData(data *rasEvent) (*RasTracingData, error) {
	// tracepointMcePayload mirrors struct trace_event_raw_mce_record.
	// https://git.kernel.org/pub/scm/linux/kernel/git/netdev/net-next.git/tree/arch/x86/include/uapi/asm/mce.h
	type tracepointMcePayload struct {
		Pad       uint64 `json:"-"`
		MCGCap    uint64 `json:"mcg_cpu_cap"`
		MCGStatus uint64 `json:"mcg_msr_status"`
		Status    uint64 `json:"banks_msr_status"`
		Addr      uint64 `json:"banks_msr_addr"`
		Misc      uint64 `json:"banks_msr_misc"`
		Synd      uint64 `json:"mca_synd_msr"`
		IPID      uint64 `json:"mca_ipid_msr"`
		IP        uint64 `json:"instr_pointer"`
		TSC       uint64 `json:"tsc_timestamp"`
		WallTime  uint64 `json:"walltime"`
		CPU       uint32 `json:"cpu"`
		CPUID     uint32 `json:"cpuid"`
		APICID    uint32 `json:"apicid"`
		SocketID  uint32 `json:"socketid"`
		CS        uint8  `json:"code_seg"`
		Bank      uint8  `json:"bank"`
		CPUVendor uint8  `json:"cpuvendor"`
	}

	payload, err := decodePayload[tracepointMcePayload](data.Info[:])
	if err != nil {
		return nil, fmt.Errorf("parse MCE payload: %w", err)
	}
	return newRasTracingData(data, "CPU/MEM", "MCE", mceErrType(payload.Status), payload)
}

func buildRasEdacTracerData(data *rasEvent) (*RasTracingData, error) {
	// tracepointEdacPayload mirrors struct trace_event_raw_mc_event.
	type tracepointEdacPayload struct {
		Pad            uint64
		ErrType        uint32
		ErrorMsgOffset uint32
		LabelOffset    uint32
		ErrCount       uint16
		MCIndex        uint8
		TopLayer       int8
		MidLayer       int8
		LowLayer       int8
		ReserveA       [6]uint8
		Addr           uint64
		GrainBits      uint8
		ReserveB       [7]uint8
		Syndrome       uint64
		DriverDetail   uint32
		MsgDetail      [DETAIL_INFO_SIZE_EDAC]byte
	}

	payload, err := decodePayload[tracepointEdacPayload](data.Info[:])
	if err != nil {
		return nil, fmt.Errorf("parse EDAC payload: %w", err)
	}

	const edacBase uint32 = 60
	dyn := payload.MsgDetail[:]
	errType := edacErrType(payload.ErrType)

	return newRasTracingData(data, "MEM", "EDAC", errType, struct {
		ErrCount uint16 `json:"err_count"`
		ErrType  string `json:"err_type"`
		Msg      string `json:"err_msg"`
		Label    string `json:"label"`
		MCIndex  uint8  `json:"mc_index"`
		TopLayer int8   `json:"top_layer"`
		MidLayer int8   `json:"mid_layer"`
		LowLayer int8   `json:"low_layer"`
		Addr     uint64 `json:"addr"`
		Grain    uint64 `json:"grain"`
		Syndrome uint64 `json:"syndrome"`
		Driver   string `json:"driver"`
	}{
		ErrCount: payload.ErrCount,
		ErrType:  errType,
		Msg:      cstring(dyn, payload.ErrorMsgOffset, edacBase),
		Label:    cstring(dyn, payload.LabelOffset, edacBase),
		MCIndex:  payload.MCIndex,
		TopLayer: payload.TopLayer,
		MidLayer: payload.MidLayer,
		LowLayer: payload.LowLayer,
		Addr:     payload.Addr,
		Grain:    uint64(1) << payload.GrainBits,
		Syndrome: payload.Syndrome,
		Driver:   cstring(dyn, payload.DriverDetail, edacBase),
	})
}

func buildRasAcpiTracerData(data *rasEvent) (*RasTracingData, error) {
	// tracepointAcpiNonStandardPayload mirrors
	// struct trace_event_raw_non_standard_event.
	type tracepointAcpiNonStandardPayload struct {
		Pad          uint64
		SecType      [16]uint8
		FRUID        [16]uint8
		FRUTxtOffset uint32
		Sev          uint8
		Pattern      [3]uint8
		Len          uint32
		BufOffset    uint32
		Msg          [DETAIL_INFO_SIZE_ACPI]byte
	}

	payload, err := decodePayload[tracepointAcpiNonStandardPayload](data.Info[:])
	if err != nil {
		return nil, fmt.Errorf("parse ACPI non-standard payload: %w", err)
	}

	const nonStandardBase uint32 = 56
	fru := cstring(payload.Msg[:], payload.FRUTxtOffset, nonStandardBase)

	// payload.BufOffset is __data_loc_buf: the low 16 bits hold the absolute
	// start of the section payload and the high 16 bits hold the length the
	// tracepoint declares for that dynamic field. payload.Len is the section
	// length reported when the record was emitted, and bpf/system_ras.c copies
	// at most RAS_PERFEVENT_INFO_SIZE bytes of the record. Non-standard
	// sections (NVDIMM, CXL, vendor payloads) routinely declare more than the
	// fixed window kept in userspace, so the dump is capped by the declared
	// length, the section length, and the copied window.
	rawData := dataLocWindow(payload.Msg[:], payload.BufOffset, nonStandardBase, payload.Len)

	return newRasTracingData(data, "ACPI", "NON_STANDARD", acpiErrType(payload.Sev), struct {
		Severity uint8  `json:"severity"`
		SecType  string `json:"sec_type"`
		FRUID    string `json:"fru_id"`
		FRUText  string `json:"fru_text"`
		DataLen  uint32 `json:"data_len"`
		RawData  string `json:"raw_data"`
	}{
		Severity: payload.Sev,
		SecType:  fmt.Sprintf("%x", payload.SecType),
		FRUID:    fmt.Sprintf("%x", payload.FRUID),
		FRUText:  fru,
		DataLen:  payload.Len,
		RawData:  fmt.Sprintf("% x", rawData),
	})
}

func buildRasAerTracerData(data *rasEvent) (*RasTracingData, error) {
	// tracepointAerEventPayload mirrors struct trace_event_raw_aer_event.
	type tracepointAerEventPayload struct {
		Pad            uint64
		DevNameOffset  uint32 // __data_loc_dev_name
		Status         uint32
		Severity       uint8
		TLPHeaderValid uint8
		Pattern        [2]uint8
		TLPHeader      [4]uint32
		Msg            [DETAIL_INFO_SIZE_AER]byte
	}

	payload, err := decodePayload[tracepointAerEventPayload](data.Info[:])
	if err != nil {
		return nil, fmt.Errorf("parse PCIe AER payload: %w", err)
	}

	const aerBase uint32 = 36
	dev := cstring(payload.Msg[:], payload.DevNameOffset, aerBase)

	errType := aerErrType(payload.Severity)
	errReason := pciErrReason(payload.Status, payload.Severity == 2)

	tlpHeader := "not available"
	if payload.TLPHeaderValid != 0 {
		tlpHeader = fmt.Sprintf("{%#x,%#x,%#x,%#x}",
			payload.TLPHeader[0], payload.TLPHeader[1],
			payload.TLPHeader[2], payload.TLPHeader[3])
	}

	return newRasTracingData(data, "PCIe "+dev, "AER", errType, struct {
		DevName   string `json:"dev_name"`
		ErrType   string `json:"err_type"`
		ErrReason string `json:"err_reason"`
		TLPHeader string `json:"tlp_header"`
	}{
		DevName:   dev,
		ErrType:   errType,
		ErrReason: errReason,
		TLPHeader: tlpHeader,
	})
}

func buildRasThrTracerData(data *rasEvent) (*RasTracingData, error) {
	payload, err := decodePayload[abi.RASThrInfo](data.Info[:])
	if err != nil {
		return nil, fmt.Errorf("parse THR payload: %w", err)
	}
	return newRasTracingData(data, "CPU", "MCE_THRESHOLD", ErrTypeCorrected, struct {
		Vector uint32 `json:"vector"`
		CPU    uint32 `json:"cpu"`
	}{
		Vector: payload.Vector,
		CPU:    payload.CPU,
	})
}

func buildRasArmGhesTracerData(data *rasEvent) (*RasTracingData, error) {
	// tracepointArmEventPayload mirrors struct trace_event_raw_arm_event (UEFI v2.7 §N.2.4.4).
	// Layout: trace_entry(8) | mpidr(8) | midr(8) | running_state(4) | psci_state(4) | affinity(1)
	type tracepointArmEventPayload struct {
		Pad          uint64 `json:"-"`
		MPIDR        uint64 `json:"mpidr"`
		MIDR         uint64 `json:"midr"`
		RunningState uint32 `json:"running_state"`
		PSCIState    uint32 `json:"psci_state"`
		Affinity     uint8  `json:"affinity"`
	}
	payload, err := decodePayload[tracepointArmEventPayload](data.Info[:])
	if err != nil {
		return nil, fmt.Errorf("parse ARM GHES payload: %w", err)
	}
	runState, psciState := armRunningState(payload.RunningState, payload.PSCIState)
	return newRasTracingData(data, "CPU", "ARM_GHES", ErrTypeUnknown, struct {
		MPIDR         string `json:"mpidr"`
		MIDR          string `json:"midr"`
		RunningState  string `json:"running_state"`
		PSCIState     string `json:"psci_state"`
		AffinityLevel string `json:"affinity_level"`
	}{
		// MPIDR is 0x0 when CPER_ARM_VALID_MPIDR is absent (kernel fills 0ULL,
		// not ~0), so 0x0 is ambiguous: it may mean "not present".
		MPIDR:         fmt.Sprintf("%#x", payload.MPIDR),
		MIDR:          fmt.Sprintf("%#x", payload.MIDR),
		RunningState:  runState,
		PSCIState:     psciState,
		AffinityLevel: armU8Field(payload.Affinity),
	})
}

// armRunningState decodes the CPER running_state field (UEFI v2.7 §N.2.4.4).
// The kernel sets both fields to ^0 when CPER_ARM_VALID_RUNNING_STATE is absent.
// Bit 0: 1 = processor running (psci_state is meaningless); 0 = stopped.
func armRunningState(runningState, psciState uint32) (state, psci string) {
	if runningState == ^uint32(0) {
		return "N/A", "N/A"
	}
	if runningState&1 == 1 {
		return "running", "N/A"
	}
	return "stopped", fmt.Sprintf("%#x", psciState)
}

// armU8Field formats an optional u8 CPER field; ^0 means not present.
func armU8Field(v uint8) string {
	if v == ^uint8(0) {
		return "N/A"
	}
	return fmt.Sprintf("%d", v)
}

func dispatchRasTracerData(data *rasEvent) (*RasTracingData, error) {
	switch data.Type {
	case HW_ERR_MCE:
		return buildRasMceTracerData(data)
	case HW_ERR_EDAC:
		return buildRasEdacTracerData(data)
	case HW_ERR_ACPI_GHES:
		return buildRasAcpiTracerData(data)
	case HW_ERR_PCIE_AER:
		return buildRasAerTracerData(data)
	case HW_ERR_THR:
		return buildRasThrTracerData(data)
	case HW_ERR_ARM_GHES:
		return buildRasArmGhesTracerData(data)
	default:
		return nil, fmt.Errorf("unsupported hardware error type %d", data.Type)
	}
}

func (ras *rasTracing) Start(ctx context.Context) (retErr error) {
	b, err := bpf.LoadBPF(bpf.ThisBpfOBJ(), nil)
	if err != nil {
		return fmt.Errorf("load bpf: %w", err)
	}
	defer b.Close()

	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	reader, err := b.AttachAndEventPipe(childCtx, "ras_event_map", bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return fmt.Errorf("attach ras event pipe: %w", err)
	}
	defer reader.Close()

	cleanup := b.DetachOnContextDone(childCtx)
	defer func() {
		retErr = errors.Join(retErr, cleanup())
	}()

	return ras.rasEventLoop(childCtx, reader)
}

func (ras *rasTracing) rasEventLoop(ctx context.Context, reader bpf.PerfEventReader) error {
	var nextThrAllowed time.Time

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			var ev rasEvent
			if err := reader.ReadInto(&ev); err != nil {
				if errors.Is(err, bpf.ErrPerfEventSamplesLost) {
					log.WithError(err).Warn("lost BPF perf event samples")
					continue
				}
				return fmt.Errorf("read ras event: %w", err)
			}

			observedTimestamp := timeutil.Now()

			if int(ev.Type) < maxNumHWErrTypes {
				ras.counts[ev.Type].Add(1)
			}

			// THR: backoff to suppress interrupt storms.
			if ev.Type == HW_ERR_THR {
				now := time.Now()
				if now.Before(nextThrAllowed) {
					continue
				}
				nextThrAllowed = now.Add(ras.thrBackoff.Duration())
			}

			tracerData, err := dispatchRasTracerData(&ev)
			if err != nil {
				continue
			}

			if err := tracing.Save(&tracing.WriteRequest{
				TracerName:              types.TracerNameRAS,
				ObservedTimestamp:       observedTimestamp,
				KernelObservedTimestamp: tracerData.kernelObservedTimestamp,
				TracerData:              tracerData,
			}); err != nil {
				log.Warnf("failed to save tracing data: %v", err)
			}
		}
	}
}

func (ras *rasTracing) Update() ([]*metric.Data, error) {
	metrics := make([]*metric.Data, maxNumHWErrTypes)
	for i, typeLabel := range hwErrTypeLabels {
		metrics[i] = metric.NewCounterData(
			"hw_err_total",
			float64(ras.counts[i].Load()),
			"cumulative RAS hardware-error events observed by this collector, by source type.",
			map[string]string{labelType: typeLabel},
		)
	}
	return metrics, nil
}
