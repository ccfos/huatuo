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
	ProfileNameCPU    = "process_cpu"
	ProfileNameOffCPU = "process_offcpu"
	ProfileNameMemory = "memory"
	ProfileNameLock   = "process_lock"
	ProfileNameIRQ    = "irqtracing"
	ProfileNameDload  = "dload"
	ProfileNameIO     = "filesystem_io"
)

var (
	CPUTime = types.SampleType{
		Type: "cpu",
		Unit: "nanoseconds",
	}
	OffCPUTime = types.SampleType{
		Type: "offcpu",
		Unit: "nanoseconds",
	}
	LockTime = types.SampleType{
		Type: "lock",
		Unit: "nanoseconds",
	}
	IRQCount = types.SampleType{
		Type: "irq",
		Unit: "count",
	}
	DloadTasks = types.SampleType{
		Type: "tasks",
		Unit: "count",
	}
)

var dloadSampleLabels = [...]string{types.ProfileLabelComm, types.ProfileLabelPID, types.ProfileLabelStackScope}

// SupportsStoredSampleLabel limits Dload queries to producer-defined labels.
// Other profile types also accept custom labels from stored profiles.
func SupportsStoredSampleLabel(profileName, label string) bool {
	return profileName != ProfileNameDload || slices.Contains(dloadSampleLabels[:], label)
}

// MemorySampleType returns the zero value for an unsupported memory mode.
func MemorySampleType(mode Mode) types.SampleType {
	switch mode {
	case ModeVirtualAlloc, ModePhysicalAlloc, ModePhysicalUsage, ModeObjectAlloc, ModeObjectUsage:
		return types.SampleType{
			Type: string(mode),
			Unit: "bytes",
		}
	default:
		return types.SampleType{}
	}
}

// Preserve the period fields of historical ES IDs even for periodless pprof data.
func profilePeriod(name string, sample types.SampleType) types.SampleType {
	switch name {
	case ProfileNameMemory:
		return types.SampleType{
			Type: "space",
			Unit: "bytes",
		}
	case ProfileNameCPU, ProfileNameOffCPU, ProfileNameLock, ProfileNameIRQ, ProfileNameDload:
		return sample
	default:
		return types.SampleType{}
	}
}

func ProfileTypeID(name string, sample types.SampleType) string {
	period := profilePeriod(name, sample)
	return name + ":" + sample.Type + ":" + sample.Unit + ":" + period.Type + ":" + period.Unit
}

// IsPhysicalUsageID identifies snapshots in raw ES filters and stored documents.
func IsPhysicalUsageID(id string) bool {
	return id == ProfileTypeID(ProfileNameMemory, MemorySampleType(ModePhysicalUsage))
}

// QueryTypes indexes every metric while keeping the pprof default first for links.
func QueryTypes(name string, sampleTypes []types.SampleType) []string {
	ids := make([]string, 0, len(sampleTypes))
	if len(sampleTypes) == 0 {
		return ids
	}

	primary := types.DefaultSampleType(sampleTypes)
	ids = append(ids, ProfileTypeID(name, primary))
	for _, metric := range sampleTypes {
		if metric != primary {
			ids = append(ids, ProfileTypeID(name, metric))
		}
	}
	return ids
}

// ParseProfileTypeID accepts an absent period only when both period fields are empty.
func ParseProfileTypeID(id string) (name string, sample, period types.SampleType, err error) {
	parts := strings.Split(id, ":")
	if len(parts) != 5 || slices.Contains(parts[:3], "") || (parts[3] == "") != (parts[4] == "") {
		return "", sample, period, fmt.Errorf("invalid profile type %q", id)
	}

	sample.Type, sample.Unit = parts[1], parts[2]
	period.Type, period.Unit = parts[3], parts[4]
	return parts[0], sample, period, nil
}

// LookupProfile keeps undeclared metrics queryable without applying a built-in
// profile's labels, grouping or snapshot semantics.
func LookupProfile(id string) (string, types.SampleType, error) {
	name, sample, period, err := ParseProfileTypeID(id)
	if err != nil || period != profilePeriod(name, sample) {
		return "", sample, err
	}

	var isKnown bool
	switch name {
	case ProfileNameCPU:
		isKnown = sample == CPUTime
	case ProfileNameOffCPU:
		isKnown = sample == OffCPUTime
	case ProfileNameMemory:
		isKnown = sample == MemorySampleType(Mode(sample.Type))
	case ProfileNameLock:
		// Older lock profiles counted acquisitions instead of elapsed time.
		isKnown = sample == LockTime || (sample.Type == "lock" && sample.Unit == "count")
	case ProfileNameIRQ:
		isKnown = sample == IRQCount
	case ProfileNameDload:
		isKnown = sample == DloadTasks
	case ProfileNameIO:
		isKnown = slices.Contains(types.IOProfileSampleTypes(), sample)
	}
	if !isKnown {
		return "", sample, nil
	}
	return name, sample, nil
}

// SampleLabels selects producer-defined labels for a declared metric.
func SampleLabels(name string, sample types.SampleType) ([]types.ProfileLabelDefinition, error) {
	var names []string
	var containers []types.ProfileLabelDefinition
	switch name {
	case ProfileNameCPU:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelJavaEntry, types.ProfileLabelPythonEntry}
	case ProfileNameOffCPU:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelOffCPUReason}
	case ProfileNameMemory:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm}
		if sample != MemorySampleType(ModePhysicalUsage) {
			names = append(names, types.ProfileLabelJavaEntry)
		}
	case ProfileNameLock:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelLockAddress}
	case ProfileNameIO:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelIODirection}
		var err error
		containers, err = types.ProfileContainerSampleLabels()
		if err != nil {
			return nil, err
		}
	case ProfileNameIRQ:
		names = []string{types.ProfileLabelPID, types.ProfileLabelComm, types.ProfileLabelCPU, types.ProfileLabelIRQContext, types.ProfileLabelIRQType, types.ProfileLabelIRQVector}
	case ProfileNameDload:
		names = dloadSampleLabels[:]
	default:
		return nil, fmt.Errorf("sample label definitions unavailable for %q (%s)", sample.Type, sample.Unit)
	}
	var result []types.ProfileLabelDefinition
	for _, definition := range types.ProfileSampleLabelDefinitions() {
		if slices.Contains(names, definition.Name) {
			result = append(result, definition)
		}
	}
	return append(result, containers...), nil
}

// DescribeType returns the job kind and mode known for a declared metric.
func DescribeType(name string, sample types.SampleType) (Type, Mode) {
	switch name {
	case ProfileNameCPU:
		return TypeCPU, ModeOnCPU
	case ProfileNameOffCPU:
		return TypeCPU, ModeOffCPU
	case ProfileNameMemory:
		return TypeMemory, Mode(sample.Type)
	case ProfileNameLock:
		return TypeLock, ModeUnknown
	case ProfileNameIRQ:
		return TypeIRQ, ModeSoftIRQ
	default:
		return TypeUnknown, ModeUnknown
	}
}
