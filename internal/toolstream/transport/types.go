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

package transport

import (
	"context"
	"fmt"
)

const protocolVersion = 6

//go:generate sh -c "capnp compile -I$(GOFLAGS=-mod=mod go list -m -f '{{.Dir}}' capnproto.org/go/capnp/v3)/std -ogo:. event.capnp"

// ChunkMsg carries a data payload or end-of-stream/error signal.
//
// Data points into the Cap'n Proto segment that produced this message. It is
// valid for the duration of the synchronous handler call only; the next frame
// decoded on the same connection may reuse the underlying buffer. Callers that
// queue Data, hand it to another goroutine, or retain it past the handler
// return must copy it first.
type ChunkMsg struct {
	Data   []byte
	Commit bool
	End    bool
	Err    string
}

// Session holds per-connection state populated from the Connect frame.
type Session struct {
	ServiceName string
	ToolName    string
	Version     string
	ID          string
	SyncMode    SyncMode
	// Own the metadata independently of the Connect frame's buffers.
	Metadata []byte
	// PriorFailed describes the connection before the current callback.
	PriorFailed bool
	// Context is canceled when the connection ends or the transport shuts down.
	Context context.Context
}

// CommitAck acknowledges one stream. Each failed payload counts once.
type CommitAck struct {
	Status           CommitStatus
	FailedDataFrames uint64
}

// Err reports a remote failure after a valid acknowledgement has arrived.
func (a CommitAck) Err() error {
	if a.Status == CommitStatus_committed {
		return nil
	}
	return fmt.Errorf("remote commit %s: failed data frames: %d", a.Status, a.FailedDataFrames)
}

// FinalizeError distinguishes publication failure from failure to store a final payload.
type FinalizeError struct{ Err error }

func (e *FinalizeError) Error() string { return e.Err.Error() }
func (e *FinalizeError) Unwrap() error { return e.Err }
