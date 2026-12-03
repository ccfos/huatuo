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

package profiling

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ccfos/huatuo/pkg/types"
)

const (
	// ProfileTypeCpuSample is the profile type for CPU sample.
	ProfileTypeCpuSample        = "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
	ProfileTypeOffCpuSample     = "process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"
	ProfileTypeVirtualAlloc     = "memory:virtual_alloc:bytes:space:bytes"
	ProfileTypePhysicalAlloc    = "memory:physical_alloc:bytes:space:bytes"
	ProfileTypeObjectAlloc      = "memory:object_alloc:bytes:space:bytes"
	ProfileTypeObjectUsage      = "memory:object_usage:bytes:space:bytes"
	ProfileTypeLockCountSample  = "process_lock:lock:count:lock:count"
	ProfileTypeLockTimeSample   = "process_lock:lock:nanoseconds:lock:nanoseconds"
	ProfileTypeFilesystemIO     = "filesystem_io:bytes:bytes:operations:count"
	ProfileTypeIRQTracingSample = "irqtracing:irq:count:irq:count"
	ProfileTypeDloadSample      = "dload:tasks:count:tasks:count"
	ProfileTypePhysicalUsage    = "memory:physical_usage:bytes:space:bytes"
)

var dloadSampleLabels = [...]string{types.ProfileLabelComm, types.ProfileLabelPID, types.ProfileLabelStackScope}

// SupportsStoredSampleLabel limits Dload queries to producer-defined labels.
// Other profile types also accept custom labels from stored profiles.
func SupportsStoredSampleLabel(profileTypeID, name string) bool {
	return profileTypeID != ProfileTypeDloadSample || slices.Contains(dloadSampleLabels[:], name)
}

// SampleLabels selects producer-defined labels for a stored profile type.
func SampleLabels(profileTypeID string) ([]types.ProfileLabelDefinition, error) {
	var names []string
	switch profileTypeID {
	case ProfileTypeCpuSample:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelJavaEntry, types.ProfileLabelPythonEntry}
	case ProfileTypeOffCpuSample:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelOffCPUReason}
	case ProfileTypeVirtualAlloc, ProfileTypePhysicalAlloc, ProfileTypeObjectAlloc, ProfileTypeObjectUsage:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelJavaEntry}
	case ProfileTypePhysicalUsage:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm}
	case ProfileTypeLockCountSample, ProfileTypeLockTimeSample:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelLockAddress}
	case ProfileTypeFilesystemIO:
		names = []string{
			types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelSampleContainerID,
			types.ProfileLabelIODirection, types.ProfileLabelIOAttribution, types.ProfileLabelIOResult,
		}
	case ProfileTypeIRQTracingSample:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelIRQContext, types.ProfileLabelIRQType, types.ProfileLabelIRQVector}
	case ProfileTypeDloadSample:
		names = dloadSampleLabels[:]
	default:
		return nil, fmt.Errorf("sample label definitions unavailable for profile type %q", profileTypeID)
	}
	var result []types.ProfileLabelDefinition
	for _, definition := range types.ProfileSampleLabelDefinitions() {
		if slices.Contains(names, definition.Name) {
			result = append(result, definition)
		}
	}
	return result, nil
}

// DescribeType returns only metadata that is unambiguous in the persisted type.
func DescribeType(id string) (Type, Mode, string, string, error) {
	parts := strings.Split(id, ":")
	if len(parts) != 5 || slices.Contains(parts, "") {
		return TypeUnknown, ModeUnknown, "", "", fmt.Errorf("invalid profile type %q", id)
	}
	kind, mode := TypeUnknown, ModeUnknown
	switch id {
	case ProfileTypeCpuSample:
		kind, mode = TypeCPU, ModeOnCPU
	case ProfileTypeOffCpuSample:
		kind, mode = TypeCPU, ModeOffCPU
	case ProfileTypeVirtualAlloc:
		kind, mode = TypeMemory, ModeVirtualAlloc
	case ProfileTypePhysicalAlloc:
		kind, mode = TypeMemory, ModePhysicalAlloc
	case ProfileTypeObjectAlloc:
		kind, mode = TypeMemory, ModeObjectAlloc
	case ProfileTypeObjectUsage:
		kind, mode = TypeMemory, ModeObjectUsage
	case ProfileTypePhysicalUsage:
		kind, mode = TypeMemory, ModePhysicalUsage
	case ProfileTypeLockCountSample, ProfileTypeLockTimeSample:
		kind = TypeLock
	}
	return kind, mode, parts[1], parts[2], nil
}
