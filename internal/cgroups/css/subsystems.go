// Copyright 2026 The HuaTuo Authors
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

package css

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cilium/ebpf/btf"

	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
)

func Subsystems() (map[int]string, error) {
	spec, err := btf.LoadKernelSpec()
	if err != nil {
		return nil, fmt.Errorf("load kernel BTF: %w", err)
	}

	var subsystems *btf.Enum
	if err := spec.TypeByName("cgroup_subsys_id", &subsystems); err != nil {
		return nil, fmt.Errorf("find cgroup_subsys_id in kernel BTF: %w", err)
	}

	return SubsystemNames(subsystems.Values)
}

func SubsystemNames(values []btf.EnumValue) (map[int]string, error) {
	ids := make(map[int]string, len(values))
	nameIDs := make(map[string]int, len(values))
	for _, value := range values {
		name, ok := strings.CutSuffix(value.Name, "_cgrp_id")
		if !ok {
			continue
		}
		if value.Value >= uint64(len(abi.CgroupCSSEvent{}.CSS)) {
			continue
		}

		// Kernel BTF calls this controller io, while cgroup v1 paths and the
		// project's canonical subsystem key use blkio.
		if name == "io" {
			name = subsystem.SubsystemBlkIO
		}

		id := int(value.Value)
		if previous, ok := ids[id]; ok {
			return nil, fmt.Errorf(
				"cgroup subsystem id %d maps to both %q and %q",
				id,
				previous,
				name,
			)
		}
		if previous, ok := nameIDs[name]; ok {
			return nil, fmt.Errorf(
				"cgroup subsystem %q maps to both ids %d and %d",
				name,
				previous,
				id,
			)
		}

		ids[id] = name
		nameIDs[name] = id
	}

	if len(ids) == 0 {
		return nil, errors.New("cgroup_subsys_id has no subsystem values")
	}

	return ids, nil
}
