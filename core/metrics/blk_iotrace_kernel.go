// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Software blk-crypto fallback can split a write or replace its bio before
// dispatch, so latency and size distributions for such IO are unsupported.
// Known raw tracepoint layouts are selected with one boundary probe per event.
package collector

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/cilium/ebpf/btf"
	"golang.org/x/sys/unix"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/blk_iotrace_probe.c -o $BPF_DIR/blk_iotrace_probe.o

const (
	blkIOTraceQueueBioArgument     = "block_bio_queue_bio_arg"
	blkIOTraceRemapBioArgument     = "block_bio_remap_bio_arg"
	blkIOTraceRemapRequestArgument = "block_rq_remap_request_arg"
	blkIOTraceBioTraceFlag         = "blk_iotrace_bio_trace_completion"
	blkIOTraceRootBlkcg            = "blk_iotrace_root_blkcg"
)

type blkIOTraceTracepointDefinition struct {
	program          string
	symbol           string
	constant         string
	boundaryArgument uint32
}

// Queue-less layouts pass bio/rq at slot 0; queue-prefixed layouts use slot 1.
// Remap also carries the source device and sector, giving it 3 or 4 arguments.
var blkIOTraceTracepoints = []blkIOTraceTracepointDefinition{
	{
		program: "trace_request_complete",
		symbol:  "block_rq_complete",
	},
	{
		program:          "trace_bio_queue",
		symbol:           "block_bio_queue",
		constant:         blkIOTraceQueueBioArgument,
		boundaryArgument: 1,
	},
	{
		program:          "trace_bio_remap",
		symbol:           "block_bio_remap",
		constant:         blkIOTraceRemapBioArgument,
		boundaryArgument: 3,
	},
	{
		program:          "trace_request_remap",
		symbol:           "block_rq_remap",
		constant:         blkIOTraceRemapRequestArgument,
		boundaryArgument: 3,
	},
}

func loadBlkIOTraceTracepointArguments() (map[string]any, error) {
	object, err := bpf.LoadBPF("blk_iotrace_probe.o", nil)
	if err != nil {
		return nil, fmt.Errorf("load blk_iotrace argument probe: %w", err)
	}
	constants, probeErr := blkIOTraceTracepointArguments(
		func(symbol string, argument uint32) (bool, error) {
			return probeBlkIOTraceRawArgument(object, symbol, argument)
		},
	)
	if err := object.Close(); err != nil {
		return nil, errors.Join(probeErr, fmt.Errorf("close blk_iotrace argument probe: %w", err))
	}
	return constants, probeErr
}

func probeBlkIOTraceRawArgument(
	object bpf.BPF, symbol string, argument uint32,
) (bool, error) {
	program := fmt.Sprintf("probe_arg%d", argument)
	if err := object.AttachWithOptions([]bpf.AttachOption{{
		ProgramName: program,
		Symbol:      symbol,
	}}); err != nil {
		// The programs have fixed context reads and no pointer accesses.
		// Only attach-time EINVAL marks an argument boundary; load,
		// permission, transport, and cleanup errors remain ordinary errors.
		if errors.Is(err, unix.EINVAL) {
			return false, nil
		}
		return false, err
	}
	if err := object.Detach(); err != nil {
		return false, fmt.Errorf("detach argument probe: %w", err)
	}
	return true, nil
}

func blkIOTraceTracepointArguments(
	probe func(string, uint32) (bool, error),
) (map[string]any, error) {
	constants := make(map[string]any, len(blkIOTraceTracepoints))

	for _, definition := range blkIOTraceTracepoints {
		if definition.constant == "" {
			continue
		}
		// This slot exists only in the queue-prefixed layout.
		available, err := probe(definition.symbol, definition.boundaryArgument)
		if err != nil {
			return nil, fmt.Errorf("probe blk_iotrace %s argument %d: %w",
				definition.symbol, definition.boundaryArgument, err)
		}
		constants[definition.constant] = uint32(0)
		if available {
			constants[definition.constant] = uint32(1)
		}
	}
	return constants, nil
}

func loadBlkIOTraceKernelConstants() (map[string]any, error) {
	btfPath := filepath.Join(procfs.DefaultPathByType("sys"), "kernel", "btf", "vmlinux")
	spec, err := btf.LoadSpec(btfPath)
	if err != nil {
		return nil, fmt.Errorf("%w: blk_iotrace: load kernel BTF %s: %w",
			types.ErrTracingStopped, btfPath, err)
	}
	addresses, err := symbol.KsymbolSearchAddr([]string{"blkcg_root"}, symbol.KsymbolLookupData)
	if err != nil {
		return nil, fmt.Errorf("read blk_iotrace kernel symbols: %w", err)
	}
	flag, err := blkIOTraceBioTraceCompletion(spec)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		blkIOTraceRootBlkcg:    addresses["blkcg_root"].Start,
		blkIOTraceBioTraceFlag: flag,
	}, nil
}

func blkIOTraceBioTraceCompletion(spec *btf.Spec) (uint32, error) {
	// The legacy bio flags were macros: BIO_TRACE_COMPLETION was bit 10.
	// Enum-based flags have moved since then; resolve their actual value,
	// including anonymous enums, without selecting by kernel release.
	flag := uint32(10)
	found := false
	for typ, err := range spec.All() {
		if err != nil {
			return 0, fmt.Errorf("blk_iotrace: iterate kernel BTF: %w", err)
		}

		enum, ok := typ.(*btf.Enum)
		if !ok {
			continue
		}
		for _, value := range enum.Values {
			if value.Name != "BIO_TRACE_COMPLETION" {
				continue
			}
			if value.Value >= 16 || (found && uint64(flag) != value.Value) {
				return 0, fmt.Errorf("blk_iotrace: unsupported BIO_TRACE_COMPLETION value %d", value.Value)
			}
			flag = uint32(value.Value)
			found = true
		}
	}
	return flag, nil
}
