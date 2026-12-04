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

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cilium/ebpf"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
)

// loadIOTracingBPF selects the entry points before verification and map creation.
func loadIOTracingBPF(path string, filters map[string]any, withProfile bool) (bpf.BPF, error) {
	spec, err := ebpf.LoadCollectionSpec(path)
	if err != nil {
		return nil, err
	}
	if spec.Programs["io_profile_return"] == nil {
		if withProfile {
			return nil, errors.New("BPF object does not provide IO profiling")
		}
		return bpf.LoadBPFFromCollectionSpec(filepath.Base(path), spec, filters)
	}

	if withProfile {
		overflow := spec.Maps["io_overflow"]
		buckets := uint32(abi.IotracingProfileDirectionMax) * uint32(abi.IotracingProfileResultMax)
		if overflow == nil || overflow.MaxEntries != buckets {
			return nil, errors.New("incompatible IO overflow map; use the BPF object built with this iotracing binary")
		}
		dropped := spec.Maps["io_dropped"]
		if dropped == nil || dropped.Type != ebpf.PerCPUArray || dropped.MaxEntries != uint32(abi.IotracingProfileDropMax) {
			return nil, errors.New("incompatible IO drop counter map; use the BPF object built with this iotracing binary")
		}
	}

	for _, direction := range []string{"read", "write"} {
		diagnostic := "bpf_anyfs_diagnostic_" + direction + "_iter"
		if !withProfile {
			program := spec.Programs[diagnostic]
			if program == nil {
				return nil, fmt.Errorf("missing diagnostic BPF program %q", diagnostic)
			}
			entry := "bpf_anyfs_file_" + direction + "_iter"
			program.Name = entry
			spec.Programs[entry] = program
		}
		delete(spec.Programs, diagnostic)
	}

	if !withProfile {
		// An unsupported profile map must not prevent a diagnostics-only load.
		for name := range spec.Programs {
			if strings.HasPrefix(name, "io_profile_") {
				delete(spec.Programs, name)
			}
		}
		for _, name := range []string{
			"io_profile_control", "stack_map_a", "io_stack_backup", "io_stack_events",
			"io_inflight",
			"io_representatives", "io_refresh_claims", "io_counts", "io_overflow", "io_dropped",
		} {
			delete(spec.Maps, name)
		}
	}

	return bpf.LoadBPFFromCollectionSpec(filepath.Base(path), spec, filters)
}

// attachAndEventPipe attaches all programs found in the BPF object and
// returns a perf reader for iodelay events. The reader is closed if any
// later attach step fails so the caller cannot leak the pipe on error.
func attachAndEventPipe(ctx context.Context, b bpf.BPF) (reader bpf.PerfEventReader, err error) {
	reader, err = b.EventPipeByName(ctx, bpfPerfMapName, bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return nil, fmt.Errorf("get event pipe: %w", err)
	}

	// Capture the opened reader before an error return clears the result.
	defer func(reader bpf.PerfEventReader) {
		if err != nil {
			if closeErr := reader.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close event pipe: %w", closeErr))
			}
		}
	}(reader)

	infos, _ := b.Info()

	options, err := buildAttachOptions(infos.ProgramsInfo)
	if err != nil {
		return nil, err
	}

	if err = b.AttachWithOptions(options); err != nil {
		return nil, fmt.Errorf("attach with options: %w", err)
	}

	return reader, nil
}

// buildAttachOptions resolves attach points for every BPF program in the
// object.
//
// rq_qos_issue / rq_qos_done were renamed to __rq_qos_issue /
// __rq_qos_done between kernel 4.19 and 5.0. CentOS 8 (4.18-based) only
// triggers the underscored variants when q->rq_qos is non-nil, which is
// the default for queues built via blk_register_queue → wbt_enable_default
// → wbt_init → rq_qos_add (requires CONFIG_BLK_WBT_MQ=y + blk-mq). We pick
// the symbol that exists on this kernel; with another qos strategy enabled
// either symbol works.
//
// kretprobe of io_schedule must be installed before its kprobe so the
// stack capture in the kprobe sees a populated return-side context.
func buildAttachOptions(programs []bpf.ProgramInfo) ([]bpf.AttachOption, error) {
	requestQosIssue, requestQosDone := "__rq_qos_issue", "__rq_qos_done"
	if bpf.HasKprobeFunction("rq_qos_issue") {
		requestQosIssue, requestQosDone = "rq_qos_issue", "rq_qos_done"
	}

	var options []bpf.AttachOption
	hasIOProfileReturn := false

	for _, p := range programs {
		if p.Name == "io_profile_return" {
			hasIOProfileReturn = true
			continue
		}
		if isAnyfsProgram(p.Name) {
			continue
		}

		switch p.Name {
		case "bpf_rq_qos_issue":
			options = append(options, bpf.AttachOption{
				ProgramName: p.Name,
				Symbol:      requestQosIssue,
			})
		case "bpf_rq_qos_done":
			options = append(options, bpf.AttachOption{
				ProgramName: p.Name,
				Symbol:      requestQosDone,
			})
		default:
			secParts := strings.Split(p.SectionName, "/")
			if len(secParts) != 2 {
				return nil, fmt.Errorf("invalid section name: %s", p.SectionName)
			}

			opt := bpf.AttachOption{ProgramName: p.Name, Symbol: secParts[1]}
			if secParts[0] == "kretprobe" {
				options = append([]bpf.AttachOption{opt}, options...)
			} else {
				options = append(options, opt)
			}
		}
	}

	filesystemOptions := anyfsAttachOptions()
	if hasIOProfileReturn {
		if len(filesystemOptions) == 0 {
			return nil, errors.New("IO profile requires ext4 or xfs")
		}
		returns := make([]bpf.AttachOption, 0, len(filesystemOptions))
		for _, probe := range filesystemOptions {
			switch probe.ProgramName {
			case "bpf_anyfs_file_read_iter", "bpf_anyfs_file_write_iter":
				returns = append(returns, bpf.AttachOption{
					ProgramName: "io_profile_return",
					Symbol:      probe.Symbol,
				})
			}
		}
		options = append(returns, options...)
	}
	options = append(options, filesystemOptions...)

	return options, nil
}

// isAnyfsProgram is true for filesystem-agnostic stub programs that
// buildAttachOptions skips: their attach points are decided later by
// anyfsAttachOptions based on which filesystems the host actually has.
func isAnyfsProgram(name string) bool {
	return strings.HasPrefix(name, "bpf_anyfs")
}

// hasFilesystem returns whether /proc/filesystems advertises name as a
// supported filesystem on this host.
func hasFilesystem(name string) bool {
	file, err := os.Open("/proc/filesystems")
	if err != nil {
		return false
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) > 0 && fields[len(fields)-1] == name {
			return true
		}
	}

	return false
}

// anyfsAttachOptions enumerates the bpf_anyfs_* attach points for each
// filesystem present on the host. Probing only what /proc/filesystems
// advertises avoids attach errors on hosts that ship without ext4 or xfs.
func anyfsAttachOptions() []bpf.AttachOption {
	var opts []bpf.AttachOption

	if hasFilesystem("ext4") {
		opts = append(
			opts,
			bpf.AttachOption{ProgramName: "bpf_anyfs_file_read_iter", Symbol: "ext4_file_read_iter"},
			bpf.AttachOption{ProgramName: "bpf_anyfs_file_write_iter", Symbol: "ext4_file_write_iter"},
			bpf.AttachOption{ProgramName: "bpf_anyfs_filemap_page_mkwrite", Symbol: "ext4_page_mkwrite"},
		)
	}

	if hasFilesystem("xfs") {
		opts = append(
			opts,
			bpf.AttachOption{ProgramName: "bpf_anyfs_file_read_iter", Symbol: "xfs_file_read_iter"},
			bpf.AttachOption{ProgramName: "bpf_anyfs_file_write_iter", Symbol: "xfs_file_write_iter"},
			bpf.AttachOption{ProgramName: "bpf_anyfs_filemap_page_mkwrite", Symbol: "xfs_filemap_page_mkwrite"},
		)
	}

	return opts
}
