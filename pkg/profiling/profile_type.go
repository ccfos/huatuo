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
	ProfileTypeIOBytes          = "filesystem_io:bytes:bytes:bytes:bytes"
	ProfileTypeIOLatency        = "filesystem_io:mean_latency:nanoseconds:mean_latency:nanoseconds"
	ProfileTypeIRQTracingSample = "irqtracing:irq:count:irq:count"
	ProfileTypeDloadSample      = "dload:tasks:count:tasks:count"
	ProfileTypePhysicalUsage    = "memory:physical_usage:bytes:space:bytes"
)

// Additional metrics share the primary pprof. For a mean, the first
// column is the count and meanOf names the column holding the total.
var additionalMetrics = []struct {
	primary string
	columns []types.SampleType
	id      string
	meanOf  string
}{
	{
		primary: ProfileTypeIOBytes,
		columns: types.IOProfileSampleTypes(),
		id:      ProfileTypeIOLatency,
		meanOf:  types.IOProfileDuration,
	},
}

var dloadSampleLabels = [...]string{types.ProfileLabelComm, types.ProfileLabelPID, types.ProfileLabelStackScope}

// SupportsStoredSampleLabel limits Dload queries to producer-defined labels.
// Other profile types also accept custom labels from stored profiles.
func SupportsStoredSampleLabel(profileTypeID, name string) bool {
	return profileTypeID != ProfileTypeDloadSample || slices.Contains(dloadSampleLabels[:], name)
}

// QueryTypes lists the metrics served by one pprof in registration order.
func QueryTypes(primary string, columns []types.SampleType) ([]string, error) {
	ids := []string{primary}
	if len(columns) <= 1 {
		return ids, nil
	}
	for _, metric := range additionalMetrics {
		if metric.primary != primary {
			continue
		}
		if !slices.Equal(columns, metric.columns) {
			return nil, fmt.Errorf(
				"profile %q requires ordered sample columns %v, got %v",
				primary,
				metric.columns,
				columns,
			)
		}
		ids = append(ids, metric.id)
	}
	return ids, nil
}

// SampleLabels selects producer-defined labels for a stored profile type.
func SampleLabels(profileTypeID string) ([]types.ProfileLabelDefinition, error) {
	var names []string
	var containers []types.ProfileLabelDefinition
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
	case ProfileTypeIOBytes, ProfileTypeIOLatency:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelIODirection}
		var err error
		containers, err = types.ProfileContainerSampleLabels()
		if err != nil {
			return nil, err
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
	return append(result, containers...), nil
}

// Column selects a pprof value. A mean uses the first column as the event count.
type Column struct {
	Index   int
	useMean bool
}

func (c Column) Weight(values []int64) int64 {
	value := values[c.Index]
	if c.useMean {
		if values[0] == 0 {
			return 0
		}
		value /= values[0]
	}
	return value
}

// SampleColumn prefers a stored metric over a derived one.
func SampleColumn(id string, columns []types.SampleType) (Column, bool) {
	_, _, name, unit, err := DescribeType(id)
	if err != nil {
		return Column{}, false
	}
	metric := types.SampleType{
		Type: name,
		Unit: unit,
	}
	if index := slices.Index(columns, metric); index >= 0 {
		return Column{Index: index}, true
	}

	for _, view := range additionalMetrics {
		if view.id == id && view.meanOf != "" {
			metric.Type = view.meanOf
			index := slices.Index(columns, metric)
			return Column{Index: index, useMean: true}, index >= 0
		}
	}
	return Column{}, false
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
