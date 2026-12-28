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

package toolstream

import "github.com/ccfos/huatuo/internal/toolstream/transport"

// SyncMode declares the storage acknowledgement contract for a connection.
type SyncMode = transport.SyncMode

const (
	SyncModeAsync = transport.SyncMode_async
	SyncModeSync  = transport.SyncMode_sync
)

type (
	CommitStatus  = transport.CommitStatus
	CommitAck     = transport.CommitAck
	FinalizeError = transport.FinalizeError
)

const (
	StatusCommitted  = transport.CommitStatus_committed
	StatusIncomplete = transport.CommitStatus_incomplete
	StatusFailed     = transport.CommitStatus_failed
)

// Values for tracing event Source fields.
const (
	SourceTypeEvent = "events"
	SourceTypeTool  = "tools"
)
