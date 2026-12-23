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

// StoreServiceName routes profiling windows independently of their source tool.
const StoreServiceName = "profiling_store_service"

// Recording service v1 accepts one native OnCPU recording per connection.
// Its business version is independent of the Toolstream and file formats.
const (
	RecordingServiceName    = "profiling_recording_service"
	RecordingServiceVersion = "1"
	MaxRecordingFrameBytes  = 64 << 10
	// A published task must fit the platform's byte and decoded hit budgets.
	MaxRecordingBytes = 64 << 20
	MaxRecordingHits  = 1_000_000
)

// RecordingCommit is the final JSON control frame. Only the preceding raw
// frames contribute to the byte count and lowercase hexadecimal SHA-256.
type RecordingCommit struct {
	TotalBytes int64               `json:"total_bytes"`
	SHA256     string              `json:"sha256"`
	TimeRange  *RecordingTimeRange `json:"time_range,omitempty"`
}

// RecordingTimeRange gives inclusive bounds in the capture host's wall clock.
// Omit it when the recording has no reliable mapping to Unix time.
type RecordingTimeRange struct {
	StartUnixNS int64 `json:"start_unix_ns"`
	EndUnixNS   int64 `json:"end_unix_ns"`
}
