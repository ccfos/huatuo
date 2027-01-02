// Copyright 2026, 2027 The HuaTuo Authors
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
	for _, tc := range []struct {
		spec  Spec
		valid bool
	}{
		{Spec{
			Cli:  "dropwatch",
			Args: []string{},
		}, true},
		{Spec{
			Cli:  "../dropwatch",
			Args: []string{},
		}, false},
		{Spec{Cli: "dropwatch"}, false},
		{Spec{
			Cli:  "dropwatch",
			Args: []string{"bad\x00argument"},
		}, false},
	} {
		if err := tc.spec.Validate(); (err == nil) != tc.valid {
			t.Fatalf("Validate(%+v) = %v", tc.spec, err)
		}
	}
	for _, data := range []string{`{"cli":"dropwatch","args":null}`, `{"type":"networking_drop"}`, `{"cli":"dropwatch","args":[]} {}`} {
		if _, err := DecodeSpec([]byte(data)); err == nil {
			t.Fatalf("accepted %s", data)
		}
	}
}

func TestCaptureArgs(t *testing.T) {
	for _, args := range [][]string{
		{"help"},
		{"h", "dropwatch"},
		{"--help"},
		{"-help"},
		{"--h"},
		{"-h"},
		{"--version"},
		{"-version"},
		{"--v"},
		{"-v"},
		{"--duration", "3", "--help=true"},
		{"-v=false"},
	} {
		require.ErrorContains(t, Spec{Cli: "dropwatch", Args: args}.Validate(), "run the tool directly", "%q", args)
	}
	for _, args := range [][]string{
		{}, {"--label", "help"}, {"--label", "h"}, {"--label=--help"}, {"--duration", "3", "help"},
	} {
		require.NoError(t, Spec{Cli: "dropwatch", Args: args}.Validate(), "%q", args)
	}
}

func TestSpecBoundaries(t *testing.T) {
	spec := Spec{Cli: strings.Repeat("a", 255), Args: make([]string, MaxArgs)}
	spec.Args[0] = strings.Repeat("界", MaxArgLength)
	require.NoError(t, spec.Validate())
	spec.Args[0] += "界"
	require.Error(t, spec.Validate())
	spec.Args[0] = string([]byte{0xff})
	require.Error(t, spec.Validate())
	require.Error(t, Spec{Cli: "cli", Args: make([]string, MaxArgs+1)}.Validate())
	require.Error(t, Spec{Cli: spec.Cli + "a", Args: []string{}}.Validate())
	_, err := DecodeSpec([]byte("{\"cli\":\"cli\",\"args\":[\"\xff\"]}"))
	require.Error(t, err)
}

func TestObservationDefinitions(t *testing.T) {
	t.Parallel()
	definitions := ObservationDefinitions()
	require.NotEmpty(t, definitions)
	seen := make(map[[2]string]bool, len(definitions))
	for _, definition := range definitions {
		require.NotEmpty(t, definition.Name)
		require.Regexp(t, `^[a-z][a-z0-9]*(_[a-z0-9]+)*$`, definition.Name)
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
