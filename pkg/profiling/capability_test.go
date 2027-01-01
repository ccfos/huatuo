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
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/pkg/observation"
)

func TestCapabilities(t *testing.T) {
	nativeModes := []Mode{
		ModeVirtualAlloc,
		ModePhysicalAlloc,
		ModePhysicalUsage,
	}
	tests := []struct {
		language       Language
		implementation Implementation
		types          []Type
		cpuModes       []Mode
		memoryModes    []Mode
	}{
		{
			LanguageC,
			ImplementationNative,
			[]Type{TypeCPU, TypeMemory},
			[]Mode{ModeOnCPU, ModeOffCPU},
			nativeModes,
		},
		{
			LanguageCPP,
			ImplementationNative,
			[]Type{TypeCPU, TypeMemory},
			[]Mode{ModeOnCPU, ModeOffCPU},
			nativeModes,
		},
		{
			LanguageGo,
			ImplementationNative,
			[]Type{TypeCPU, TypeMemory},
			[]Mode{ModeOnCPU, ModeOffCPU},
			nativeModes,
		},
		{
			LanguageJava,
			ImplementationJava,
			[]Type{TypeCPU, TypeMemory},
			[]Mode{ModeOnCPU},
			[]Mode{ModeObjectAlloc, ModeObjectUsage},
		},
		{
			LanguagePython,
			ImplementationPython,
			[]Type{TypeCPU},
			[]Mode{ModeOnCPU},
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(string(tt.language), func(t *testing.T) {
			for _, typ := range []Type{TypeCPU, TypeMemory, TypeLock} {
				supported := slices.Contains(tt.types, typ)
				require.Equal(t, supported, IsSupported(tt.language, typ))

				implementation, ok := ImplementationFor(tt.language, typ)
				require.Equal(t, supported, ok)
				if supported {
					require.Equal(t, tt.implementation, implementation)
				}
			}
			require.Equal(t, tt.cpuModes, ModesFor(tt.language, TypeCPU))
			memoryModes := ModesFor(tt.language, TypeMemory)
			require.Equal(t, tt.memoryModes, memoryModes)
			for _, mode := range allMemoryModes() {
				require.Equal(
					t,
					slices.Contains(tt.memoryModes, mode),
					SupportsMode(tt.language, TypeMemory, mode),
				)
			}
		})
	}
}

func TestModesForReturnsCopy(t *testing.T) {
	modes := ModesFor(LanguageJava, TypeMemory)
	modes[0] = ModePhysicalUsage

	require.Equal(t, ModeObjectAlloc, ModesFor(LanguageJava, TypeMemory)[0])
}

func TestCapabilityDefinitionsAreUnique(t *testing.T) {
	keys := map[struct {
		typ      Type
		language Language
	}]bool{}
	for i := range capabilities {
		capability := &capabilities[i]
		key := struct {
			typ      Type
			language Language
		}{typ: capability.Type, language: capability.Language}

		require.NotEqual(t, TypeUnknown, capability.Type)
		if capability.Type == TypeIRQ {
			require.Equal(t, LanguageUnknown, capability.Language)
			require.Equal(t, ImplementationUnknown, capability.implementation)
		} else {
			require.NotEqual(t, LanguageUnknown, capability.Language)
			require.NotEqual(t, ImplementationUnknown, capability.implementation)
		}
		require.False(t, keys[key], "duplicate capability %q/%q", capability.Type, capability.Language)
		keys[key] = true
		require.NotEmpty(t, capability.Modes)
		require.NotEmpty(t, capability.SupportedScopes)
		require.Equal(t, len(capability.Modes), len(unique(capability.Modes)))
		require.Equal(t, len(capability.SupportedScopes), len(unique(capability.SupportedScopes)))
	}
}

func TestCapabilitiesReturnsDeepCopy(t *testing.T) {
	got := Capabilities()
	require.NotEmpty(t, got)

	got[0].Type = TypeMemory
	got[0].Modes[0] = Mode("changed")
	got[0].SupportedScopes[0] = "changed"

	fresh := Capabilities()
	require.Equal(t, TypeCPU, fresh[0].Type)
	require.Equal(t, ModeOnCPU, fresh[0].Modes[0])
	require.Equal(t, "host", string(fresh[0].SupportedScopes[0]))
}

func TestCapabilitiesExposeSupportedScopeAndBinaryMatch(t *testing.T) {
	containerOnly := []observation.Scope{observation.ScopeTypeContainer}
	hostAndContainer := []observation.Scope{observation.ScopeTypeHost, observation.ScopeTypeContainer}

	for _, capability := range Capabilities() {
		switch {
		case capability.Type == TypeCPU && capability.implementation == ImplementationNative:
			require.Equal(t, hostAndContainer, capability.SupportedScopes)
			require.False(t, capability.SupportsBinaryMatch)
		case capability.Type == TypeCPU:
			require.Equal(t, containerOnly, capability.SupportedScopes)
			require.True(t, capability.SupportsBinaryMatch)
		case capability.Type == TypeIRQ:
			require.Equal(t, []observation.Scope{observation.ScopeTypeHost}, capability.SupportedScopes)
			require.False(t, capability.SupportsBinaryMatch)
		case capability.Type == TypeMemory:
			require.Equal(t, containerOnly, capability.SupportedScopes)
			require.False(t, capability.SupportsBinaryMatch)
		default:
			t.Fatalf("unexpected capability type %q", capability.Type)
		}
	}
}

func TestParsers(t *testing.T) {
	for _, typ := range []Type{TypeCPU, TypeMemory, TypeIRQ} {
		parsed, err := ParseType(string(typ))
		require.NoError(t, err)
		require.Equal(t, typ, parsed)
	}
	for _, language := range []Language{
		LanguageC,
		LanguageCPP,
		LanguageGo,
		LanguageJava,
		LanguagePython,
	} {
		parsed, err := ParseLanguage(string(language))
		require.NoError(t, err)
		require.Equal(t, language, parsed)
	}
	_, err := ParseLanguage("rust")
	require.EqualError(t, err, `unsupported language "rust"`)

	for _, mode := range []Mode{
		ModeSoftIRQ,
		ModeOnCPU,
		ModeOffCPU,
		ModeObjectAlloc,
		ModeObjectUsage,
		ModeVirtualAlloc,
		ModePhysicalAlloc,
		ModePhysicalUsage,
	} {
		parsed, err := ParseMode(string(mode))
		require.NoError(t, err)
		require.Equal(t, mode, parsed)
	}
	_, err = ParseMode("wall_clock")
	require.EqualError(t, err, `unsupported profiling mode "wall_clock"`)
}

func TestParseTypeRejectsLegacyMemoryValue(t *testing.T) {
	_, err := ParseType("mem")
	require.EqualError(t, err, `unsupported profiling type "mem"`)
}

func TestDescribeTypeIRQTracingSample(t *testing.T) {
	kind, mode := DescribeType(ProfileNameIRQ, IRQCount)
	require.Equal(t, TypeIRQ, kind)
	require.Equal(t, ModeSoftIRQ, mode)
}

func unique[T comparable](values []T) map[T]bool {
	result := make(map[T]bool, len(values))
	for _, value := range values {
		result[value] = true
	}
	return result
}
