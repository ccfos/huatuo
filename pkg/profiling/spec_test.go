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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSpecValidateAcceptsEveryCapabilityMode(t *testing.T) {
	t.Parallel()

	for _, capability := range Capabilities() {
		for _, mode := range capability.Modes {
			spec := Spec{
				Type:     capability.Type,
				Language: capability.Language,
				Mode:     mode,
			}
			require.NoError(t, spec.Validate(), "%q/%q/%q", spec.Type, spec.Language, spec.Mode)

			if capability.SupportsBinaryMatch {
				spec.BinaryMatchPath = "/usr/bin/service"
				require.NoError(t, spec.Validate(), "%q/%q/%q", spec.Type, spec.Language, spec.Mode)
			}
		}
	}
}

func TestSpecValidateRejectsInvalidCombination(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		spec    Spec
		wantErr string
	}{
		{
			name:    "unknown type",
			spec:    Spec{Type: "lock", Language: LanguageGo, Mode: ModeOnCPU},
			wantErr: `unsupported profiling type "lock"`,
		},
		{
			name:    "unknown language",
			spec:    Spec{Type: TypeCPU, Language: "rust", Mode: ModeOnCPU},
			wantErr: `unsupported language "rust"`,
		},
		{
			name:    "unknown mode",
			spec:    Spec{Type: TypeCPU, Language: LanguageGo, Mode: "wall_clock"},
			wantErr: `unsupported profiling mode "wall_clock"`,
		},
		{
			name:    "unsupported type",
			spec:    Spec{Type: TypeMemory, Language: LanguagePython, Mode: ModeObjectAlloc},
			wantErr: `profiling type "memory" is not supported for language "python"`,
		},
		{
			name:    "CPU with memory mode",
			spec:    Spec{Type: TypeCPU, Language: LanguageGo, Mode: ModeObjectAlloc},
			wantErr: `profiling mode "object_alloc" is not supported for type "cpu" and language "go"`,
		},
		{
			name:    "Java with off CPU mode",
			spec:    Spec{Type: TypeCPU, Language: LanguageJava, Mode: ModeOffCPU},
			wantErr: `profiling mode "offcpu" is not supported for type "cpu" and language "java"`,
		},
		{
			name: "memory with binary match",
			spec: Spec{
				Type:            TypeMemory,
				Language:        LanguageJava,
				Mode:            ModeObjectAlloc,
				BinaryMatchPath: "/usr/bin/service",
			},
			wantErr: `binary match path is not supported for type "memory" and language "java"`,
		},
		{
			name: "native CPU with binary match",
			spec: Spec{
				Type:            TypeCPU,
				Language:        LanguageGo,
				Mode:            ModeOnCPU,
				BinaryMatchPath: "/usr/bin/service",
			},
			wantErr: `binary match path is not supported for type "cpu" and language "go"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.EqualError(t, tt.spec.Validate(), tt.wantErr)
		})
	}
}

func TestIRQSpecValidation(t *testing.T) {
	tests := []struct {
		name      string
		spec      Spec
		wantError bool
	}{
		{
			name: "softirq without language",
			spec: Spec{
				Type: TypeIRQ,
				Mode: ModeSoftIRQ,
			},
		},
		{
			name: "irq with language",
			spec: Spec{
				Type:     TypeIRQ,
				Mode:     ModeSoftIRQ,
				Language: LanguageC,
			},
			wantError: true,
		},
		{
			name: "irq with cpu mode",
			spec: Spec{
				Type: TypeIRQ,
				Mode: ModeOnCPU,
			},
			wantError: true,
		},
		{
			name: "irq with binary match",
			spec: Spec{
				Type:            TypeIRQ,
				Mode:            ModeSoftIRQ,
				BinaryMatchPath: "/usr/bin/worker",
			},
			wantError: true,
		},
		{
			name: "cpu without language",
			spec: Spec{
				Type: TypeCPU,
				Mode: ModeOnCPU,
			},
			wantError: true,
		},
		{
			name: "memory without language",
			spec: Spec{
				Type: TypeMemory,
				Mode: ModePhysicalUsage,
			},
			wantError: true,
		},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			err := tt.spec.Validate()
			if (err != nil) != tt.wantError {
				t.Fatalf("Validate() = %v, want error %v", err, tt.wantError)
			}
		})
	}
	if _, err := ParseLanguage(""); err == nil {
		t.Fatal("ParseLanguage accepted an empty language")
	}
	if _, ok := ImplementationFor(LanguageUnknown, TypeIRQ); ok {
		t.Fatal("IRQ was exposed as a profiler implementation")
	}
}

func TestSpecCPUListValidation(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		wantErr    bool
	}{
		{name: "all"}, {
			name: "range",
			list: "1,3-10",
		}, {
			name:    "invalid",
			list:    "3-1",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := Spec{
				Type:        TypeIRQ,
				Mode:        ModeSoftIRQ,
				HostCPUList: tc.list,
			}
			if err := spec.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

func TestParseHostCPUList(t *testing.T) {
	for _, tc := range []struct {
		name    string
		spec    Spec
		wantErr bool
	}{
		{
			name: "IRQ all",
			spec: Spec{Type: TypeIRQ},
		},
		{
			name: "IRQ singleton",
			spec: Spec{
				Type:        TypeIRQ,
				HostCPUList: "1,1-1",
			},
		},
		{
			name: "IRQ multiple",
			spec: Spec{
				Type:        TypeIRQ,
				HostCPUList: "1-3",
			},
			wantErr: true,
		},
		{
			name: "native range",
			spec: Spec{
				Type:        TypeCPU,
				Language:    LanguageGo,
				HostCPUList: "1-3",
			},
		},
		{
			name: "Java",
			spec: Spec{
				Type:        TypeCPU,
				Language:    LanguageJava,
				HostCPUList: "1",
			},
			wantErr: true,
		},
		{
			name: "Python",
			spec: Spec{
				Type:        TypeCPU,
				Language:    LanguagePython,
				HostCPUList: "1",
			},
			wantErr: true,
		},
		{
			name: "memory",
			spec: Spec{
				Type:        TypeMemory,
				Language:    LanguageGo,
				HostCPUList: "1",
			},
			wantErr: true,
		},
		{
			name: "syntax",
			spec: Spec{
				Type:        TypeIRQ,
				HostCPUList: "-1",
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.spec.ParseHostCPUList()
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseHostCPUList() error = %v", err)
			}
		})
	}
}

func TestSpecValidateRecording(t *testing.T) {
	for _, capability := range Capabilities() {
		for _, mode := range capability.Modes {
			spec := Spec{Type: capability.Type, Language: capability.Language, Mode: mode}
			spec.ResultKind = "both"
			require.ErrorContains(t, spec.Validate(), "result_kind")
			spec.ResultKind = ResultSummary
			require.NoError(t, spec.Validate())
			spec.ResultKind = ResultRecording
			switch {
			case spec.Type == TypeCPU && mode == ModeOnCPU &&
				(spec.Language == LanguageC || spec.Language == LanguageCPP || spec.Language == LanguageGo):
				require.NoError(t, spec.Validate())
			default:
				require.ErrorContains(t, spec.Validate(), "result_kind")
			}
		}
	}
}
