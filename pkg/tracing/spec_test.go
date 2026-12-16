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

package tracing

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/pkg/types"
)

func TestSpecValidate(t *testing.T) {
	t.Parallel()
	validSpecs := []Spec{
		{Command: "dropwatch", Args: []string{}},
		{Command: "tcp_shark-1.2", Args: []string{"--duration", "10"}},
		{Command: strings.Repeat("a", maxCommandLength), Args: []string{""}},
	}
	for _, spec := range validSpecs {
		require.NoError(t, spec.Validate())
	}

	invalidSpecs := []struct {
		name    string
		spec    Spec
		wantErr string
	}{
		{
			name:    "empty command",
			spec:    Spec{Command: "", Args: []string{}},
			wantErr: "tracing command is required",
		},
		{
			name:    "command exceeds 255 bytes",
			spec:    Spec{Command: strings.Repeat("a", maxCommandLength+1), Args: []string{}},
			wantErr: "exceeds 255 bytes",
		},
		{
			name:    "leading dot",
			spec:    Spec{Command: ".hidden", Args: []string{}},
			wantErr: "invalid tracing command",
		},
		{
			name:    "leading dash",
			spec:    Spec{Command: "-flag", Args: []string{}},
			wantErr: "invalid tracing command",
		},
		{
			name:    "path separator",
			spec:    Spec{Command: "../escape", Args: []string{}},
			wantErr: "invalid tracing command",
		},
		{
			name:    "subpath",
			spec:    Spec{Command: "dir/cmd", Args: []string{}},
			wantErr: "invalid tracing command",
		},
		{
			name:    "whitespace",
			spec:    Spec{Command: "cmd arg", Args: []string{}},
			wantErr: "invalid tracing command",
		},
		{
			name:    "nil args",
			spec:    Spec{Command: "dropwatch", Args: nil},
			wantErr: "tracing args must not be nil",
		},
		{
			name:    "arg contains nul byte",
			spec:    Spec{Command: "dropwatch", Args: []string{"ok", "bad\x00arg"}},
			wantErr: "contains a NUL byte",
		},
	}
	for _, tc := range invalidSpecs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.spec.Validate()
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestObservationDefinitions(t *testing.T) {
	t.Parallel()
	definitions := ObservationDefinitions()
	require.NotEmpty(t, definitions)
	seen := make(map[[2]string]bool, len(definitions))
	for _, definition := range definitions {
		require.NotEmpty(t, definition.Name)
		require.Contains(t, []string{types.TracerRunTypeEvent, types.TracerRunTypeAutotracing}, definition.RunType)
		key := [2]string{definition.RunType, definition.Name}
		require.False(t, seen[key], "duplicate observation: %v", definition)
		seen[key] = true
	}
	require.True(t, seen[[2]string{types.TracerRunTypeEvent, types.TracerNameLACP}])
	require.True(t, seen[[2]string{types.TracerRunTypeEvent, types.TracerNameSchedBlameExternal}])
	require.True(t, seen[[2]string{types.TracerRunTypeAutotracing, types.TracerNameCPUSys}])
	original := definitions[0]
	definitions[0].Name = "mutated"
	require.Equal(t, original, ObservationDefinitions()[0])
}
