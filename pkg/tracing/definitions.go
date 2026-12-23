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

import "github.com/ccfos/huatuo/pkg/types"

// ObservationDefinition describes a persisted event or automatic tracing type.
type ObservationDefinition struct {
	Name    string
	RunType string
}

var observationDefinitions = [...]ObservationDefinition{
	{
		Name:    types.TracerNameDropwatch,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameTCPRetransmit,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameBlkDeviceHealth,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameNetdevEvents,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameMemoryOOMKill,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameRAS,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameNetRXLatency,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameSoftLockup,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameLACP,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameHungTask,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameSchedTick,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameNetdevTXQueueTimeout,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameMthreadsXID,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameMemoryReclaim,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameSchedBlameExternal,
		RunType: types.TracerRunTypeEvent,
	},
	{
		Name:    types.TracerNameIOTracing,
		RunType: types.TracerRunTypeAutotracing,
	},
	{
		Name:    types.TracerNameCPUIdle,
		RunType: types.TracerRunTypeAutotracing,
	},
	{
		Name:    types.TracerNameCPUSys,
		RunType: types.TracerRunTypeAutotracing,
	},
	{
		Name:    types.TracerNameDLoad,
		RunType: types.TracerRunTypeAutotracing,
	},
	{
		Name:    types.TracerNameMemBurst,
		RunType: types.TracerRunTypeAutotracing,
	},
	{
		Name:    types.TracerNameMemoryThresholdSnapshot,
		RunType: types.TracerRunTypeAutotracing,
	},
}

// ObservationDefinitions returns a copy so callers cannot mutate the catalog.
func ObservationDefinitions() []ObservationDefinition {
	definitions := make([]ObservationDefinition, len(observationDefinitions))
	copy(definitions, observationDefinitions[:])
	return definitions
}
