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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/pkg/types"
)

func TestSpecValidate(t *testing.T) {
	t.Parallel()
	require.NoError(t, (Spec{Command: "dropwatch", Args: []string{}}).Validate())
	require.NoError(t, (Spec{Command: "sched-blame", Args: []string{"--duration", "5"}}).Validate())
	for _, spec := range []Spec{
		{Command: "", Args: []string{}},
		{Command: "../dropwatch", Args: []string{}},
		{Command: "dropwatch", Args: nil},
		{Command: "dropwatch", Args: []string{"a\x00b"}},
	} {
		require.Error(t, spec.Validate())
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
