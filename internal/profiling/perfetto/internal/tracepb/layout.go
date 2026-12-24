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

package tracepb

// Perfetto v59.1 sequence flags, built-in clocks, frame kinds and units.
const (
	ResetState  = 1
	NeedsState  = 2
	Realtime    = 1
	Monotonic   = 3
	TraceFile   = 11
	NativeFrame = 1
	KernelFrame = 2
	nanoseconds = 1
	count       = 9
	scopeCPU    = 2
)

func OnCPUDefaults() *TracePacketDefaults {
	return &TracePacketDefaults{StackSampleDefaults: &StackSampleDefaults{
		Source:              "huatuo.oncpu",
		PrimaryDescriptor:   &CounterDescriptor{Name: "Estimated CPU time", Unit: nanoseconds, Scope: scopeCPU},
		FollowerDescriptors: []*CounterDescriptor{{Name: "Sample count", Unit: count, Scope: scopeCPU}},
	}}
}

// Perfetto skips samples with no frames. Kind zero is reserved by this
// producer so a real symbol with the same spelling cannot alias the marker.
const MissingStack = "[stack unavailable]"
