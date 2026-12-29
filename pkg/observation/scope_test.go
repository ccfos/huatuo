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

package observation

import (
	"strings"
	"testing"
)

func TestParseScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		want    Scope
		wantErr string
	}{
		{name: "host", value: "host", want: ScopeTypeHost},
		{name: "container", value: "container", want: ScopeTypeContainer},
		{
			name:    "empty",
			want:    ScopeTypeUnknown,
			wantErr: `unsupported observation scope ""`,
		},
		{
			name:    "unknown",
			value:   "process",
			want:    ScopeTypeUnknown,
			wantErr: `unsupported observation scope "process"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseScope(tt.value)
			if got != tt.want {
				t.Errorf("ParseScope(%q) = %q, want %q", tt.value, got, tt.want)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ParseScope(%q) error = %v, want nil", tt.value, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ParseScope(%q) error = nil, want %q", tt.value, tt.wantErr)
			}
			if err.Error() != tt.wantErr {
				t.Errorf("ParseScope(%q) error = %q, want %q", tt.value, err, tt.wantErr)
			}
		})
	}
}

func TestValidateScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		scope       Scope
		containerID string
		wantErr     string
	}{
		{name: "host", scope: ScopeTypeHost},
		{name: "container", scope: ScopeTypeContainer, containerID: "container-2026"},
		{
			name:        "host with container",
			scope:       ScopeTypeHost,
			containerID: "container-2026",
			wantErr:     "container id must be empty for host scope",
		},
		{
			name:    "container without id",
			scope:   ScopeTypeContainer,
			wantErr: "container id is required for container scope",
		},
		{
			name:    "unknown scope",
			scope:   ScopeTypeUnknown,
			wantErr: `unsupported observation scope ""`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateScope(tt.scope, tt.containerID)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateScope(%q, %q) error = %v, want nil", tt.scope, tt.containerID, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateScope(%q, %q) error = nil, want %q", tt.scope, tt.containerID, tt.wantErr)
			}
			if err.Error() != tt.wantErr {
				t.Errorf(
					"ValidateScope(%q, %q) error = %q, want %q",
					tt.scope,
					tt.containerID,
					err,
					tt.wantErr,
				)
			}
		})
	}
}

func TestValidateID(t *testing.T) {
	for _, id := range []string{NewID(), "0000000000000000000g", "vvvvvvvvvvvvvvvvvvvg"} {
		if err := ValidateID(id); err != nil {
			t.Errorf("ValidateID(%q): %v", id, err)
		}
	}
	for _, id := range []string{
		"", "nightly#12", "job-1", "All", "550e8400-e29b-41d4-a716-446655440000",
		strings.Repeat("0", 20), strings.Repeat("A", 19) + "0", "d0000000000000000011",
	} {
		if err := ValidateID(id); err == nil {
			t.Errorf("ValidateID(%q) accepted an invalid XID", id)
		}
	}
}
