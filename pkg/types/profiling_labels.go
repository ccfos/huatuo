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

package types

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/ccfos/huatuo/pkg/observation"
)

type ProfileLabelKind uint8

const (
	ProfileLabelUnknown ProfileLabelKind = iota
	ProfileLabelString
	ProfileLabelNumber
)

type ProfileLabel struct {
	Name        string           `json:"name"`
	Kind        ProfileLabelKind `json:"kind"`
	StringValue string           `json:"string_value,omitempty"`
	NumberValue int64            `json:"number_value,omitempty"`
	NumberUnit  string           `json:"number_unit,omitempty"`
}

const (
	ProfileLabelPID          = "pid"
	ProfileLabelCPU          = "cpu"
	ProfileLabelComm         = "comm"
	ProfileLabelOffCPUReason = "offcpu_reason"
	ProfileLabelLockAddress  = "lock_address"
	ProfileLabelIODirection  = "direction"
	ProfileLabelIRQContext   = "irq_context"
	ProfileLabelIRQType      = "irq_type"
	ProfileLabelIRQVector    = "irq_vector"
	ProfileLabelStackScope   = "stack_scope"
	ProfileLabelJavaEntry    = "java_entry"
	ProfileLabelPythonEntry  = "python_entry"

	// ProfileLabelTimestampMS records the hit time in Unix milliseconds.
	// At f Hz, hits on one busy CPU are about 1000/f ms apart on average.
	ProfileLabelTimestampMS = "__ts_ms"
)

// ProfileLabelSampleContainerID keeps sample ownership separate from the document's container_id.
const (
	ProfileLabelSampleContainerID = "sample_container_id"
	ProfileLabelAttribution       = "attribution"
)

// ProfileLabelDefinition describes sample data independently of query protocols.
type ProfileLabelDefinition struct {
	Name string
	Kind ProfileLabelKind
	Help string
}

// ProfileSampleLabelDefinitions returns owned descriptions of producer-defined labels.
func ProfileSampleLabelDefinitions() []ProfileLabelDefinition {
	return []ProfileLabelDefinition{
		{
			Name: ProfileLabelPID,
			Kind: ProfileLabelString,
			Help: "Process ID as a decimal string",
		},
		{
			Name: ProfileLabelCPU,
			Kind: ProfileLabelString,
			Help: "Logical CPU ID as a decimal string",
		},
		{
			Name: ProfileLabelComm,
			Kind: ProfileLabelString,
			Help: "Process or thread name",
		},
		{
			Name: ProfileLabelOffCPUReason,
			Kind: ProfileLabelString,
			Help: "Off-CPU scheduling reason",
		},
		{
			Name: ProfileLabelLockAddress,
			Kind: ProfileLabelString,
			Help: "Lock address as hexadecimal",
		},
		{
			Name: ProfileLabelIODirection,
			Kind: ProfileLabelString,
			Help: "File IO direction",
		},
		{
			Name: ProfileLabelIRQContext,
			Kind: ProfileLabelString,
			Help: "IRQ source or victim role",
		},
		{
			Name: ProfileLabelIRQType,
			Kind: ProfileLabelString,
			Help: "Interrupt type: softirq or hardirq",
		},
		{
			Name: ProfileLabelIRQVector,
			Kind: ProfileLabelString,
			Help: "IRQ vector as a decimal string",
		},
		{
			Name: ProfileLabelStackScope,
			Kind: ProfileLabelString,
			Help: "Stack collection scope: container or host",
		},
		{
			Name: ProfileLabelJavaEntry,
			Kind: ProfileLabelString,
			Help: "Java entry point",
		},
		{
			Name: ProfileLabelPythonEntry,
			Kind: ProfileLabelString,
			Help: "Python entry point",
		},
	}
}

// ProfileContainerSampleLabels describes container identity within a host profile.
func ProfileContainerSampleLabels() ([]ProfileLabelDefinition, error) {
	fields, err := observation.MetadataLabels(observation.ScopeTypeContainer)
	if err != nil {
		return nil, err
	}
	labels := []ProfileLabelDefinition{
		{
			Name: ProfileLabelAttribution,
			Kind: ProfileLabelString,
			Help: "Sample ownership in a host profile (container or other)",
		},
		{
			Name: ProfileLabelSampleContainerID,
			Kind: ProfileLabelString,
			Help: "Container ID attributed to a sample in a host profile",
		},
	}
	for i := range fields {
		if IsSampleContainerMetadata(fields[i].Name) {
			labels = append(labels, ProfileLabelDefinition{
				Name: fields[i].Name,
				Kind: ProfileLabelString,
				Help: fields[i].Help,
			})
		}
	}
	return labels, nil
}

// IsSampleContainerMetadata identifies container fields that can also be sample labels.
func IsSampleContainerMetadata(name string) bool {
	switch name {
	case observation.FieldContainerHostname, observation.FieldContainerNamespace,
		observation.FieldContainerType, observation.FieldContainerQoS:
		return true
	default:
		return false
	}
}

func ProfileStringLabel(name, value string) ProfileLabel {
	return ProfileLabel{
		Name:        name,
		Kind:        ProfileLabelString,
		StringValue: value,
	}
}

// ProfileProcessLabels keeps the common process identity together. Callers
// normalize the set after adding any provider-specific labels.
func ProfileProcessLabels(pid uint32, comm string, extra ...ProfileLabel) []ProfileLabel {
	labels := make([]ProfileLabel, 0, 2+len(extra))
	labels = append(labels, ProfileStringLabel(ProfileLabelComm, comm), ProfilePIDLabel(pid))
	return append(labels, extra...)
}

func ProfilePIDLabel(pid uint32) ProfileLabel {
	return ProfileStringLabel(ProfileLabelPID, strconv.FormatUint(uint64(pid), 10))
}

func ProfileCPULabel(cpu uint32) ProfileLabel {
	return ProfileStringLabel(ProfileLabelCPU, strconv.FormatUint(uint64(cpu), 10))
}

func ProfileLockAddressLabel(address uint64) ProfileLabel {
	return ProfileStringLabel(ProfileLabelLockAddress, "0x"+strconv.FormatUint(address, 16))
}

func compareProfileLabels(a, b ProfileLabel) int {
	if n := cmp.Compare(a.Name, b.Name); n != 0 {
		return n
	}

	if n := cmp.Compare(a.Kind, b.Kind); n != 0 {
		return n
	}

	if n := cmp.Compare(a.StringValue, b.StringValue); n != 0 {
		return n
	}

	if n := cmp.Compare(a.NumberValue, b.NumberValue); n != 0 {
		return n
	}

	return cmp.Compare(a.NumberUnit, b.NumberUnit)
}

// NormalizeLabels mutates exclusively owned input, including on failure.
// Callers must use the returned slice and must not submit rejected input.
func NormalizeLabels(labels []ProfileLabel) ([]ProfileLabel, error) {
	slices.SortFunc(labels, compareProfileLabels)
	labels = slices.Compact(labels)
	if err := ValidateLabels(labels); err != nil {
		return nil, err
	}

	return labels, nil
}

// ValidateLabels checks canonical order without repairing borrowed input.
func ValidateLabels(labels []ProfileLabel) error {
	for i := range labels {
		label := &labels[i]
		if err := validateProfileLabel(label); err != nil {
			return err
		}

		if i == 0 {
			continue
		}

		previous := &labels[i-1]
		if compareProfileLabels(*previous, *label) >= 0 {
			return fmt.Errorf("profiling labels must be strictly sorted and deduplicated: %q", label.Name)
		}

		if previous.Name == label.Name && singleProfileLabel(label.Name) {
			return fmt.Errorf("profiling label %q permits only one value", label.Name)
		}
	}

	return nil
}

func singleProfileLabel(name string) bool {
	switch name {
	case ProfileLabelTimestampMS, ProfileLabelPID, ProfileLabelCPU, ProfileLabelComm, ProfileLabelLockAddress, ProfileLabelIRQContext, ProfileLabelIRQType, ProfileLabelIRQVector, ProfileLabelOffCPUReason, ProfileLabelStackScope:
		return true
	default:
		return false
	}
}

func validateProfileLabel(label *ProfileLabel) error {
	if label.Name == "" {
		return fmt.Errorf("profiling label name is required")
	}

	switch label.Kind {
	case ProfileLabelString:
		if label.NumberValue != 0 || label.NumberUnit != "" {
			return fmt.Errorf("string label %q contains numeric fields", label.Name)
		}
	case ProfileLabelNumber:
		if label.StringValue != "" {
			return fmt.Errorf("numeric label %q contains a string value", label.Name)
		}
	default:
		return fmt.Errorf("profiling label %q has invalid kind %d", label.Name, label.Kind)
	}

	if label.Name == ProfileLabelTimestampMS {
		if label.Kind != ProfileLabelNumber || label.NumberValue <= 0 || label.NumberUnit != "" {
			return fmt.Errorf("label %q requires a positive Unix millisecond value", label.Name)
		}
		return nil
	}
	if !singleProfileLabel(label.Name) {
		return nil
	}

	if label.Kind != ProfileLabelString {
		return fmt.Errorf("built-in label %q requires a string", label.Name)
	}

	value := label.StringValue
	var digits [20]byte // Enough for a uint64 in decimal or hexadecimal without heap allocation.
	switch label.Name {
	case ProfileLabelPID, ProfileLabelCPU, ProfileLabelIRQVector:
		n, err := strconv.ParseUint(value, 10, 32)
		if err != nil || string(strconv.AppendUint(digits[:0], n, 10)) != value {
			return fmt.Errorf("label %q requires a canonical unsigned decimal: %q", label.Name, value)
		}
	case ProfileLabelLockAddress:
		if len(value) < 3 || value[:2] != "0x" {
			return fmt.Errorf("lock_address requires canonical 0x-prefixed hexadecimal: %q", value)
		}

		n, err := strconv.ParseUint(value[2:], 16, 64)
		if err != nil || string(strconv.AppendUint(digits[:0], n, 16)) != value[2:] {
			return fmt.Errorf("lock_address requires canonical hexadecimal: %q", value)
		}
	case ProfileLabelIRQContext:
		if value != "source" && value != "victim" {
			return fmt.Errorf("irq_context requires source or victim: %q", value)
		}
	case ProfileLabelIRQType:
		if value != "softirq" && value != "hardirq" {
			return fmt.Errorf("irq_type requires softirq or hardirq: %q", value)
		}
	case ProfileLabelStackScope:
		if _, err := observation.ParseScope(value); err != nil {
			return fmt.Errorf("invalid stack_scope: %w", err)
		}
	case ProfileLabelOffCPUReason:
		if value == "" {
			return fmt.Errorf("offcpu_reason must not be empty")
		}
	}

	return nil
}
