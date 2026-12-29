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
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	capnp "capnproto.org/go/capnp/v3"
)

// ClientOptions configures a client connection and its Connect frame.
type ClientOptions struct {
	SockPath    string
	ServiceName string
	ToolName    string
	Version     string
	TaskID      string
	SyncMode    SyncMode
	Metadata    []byte

	// SetupTimeout is the shared budget for dialing and writing the Connect frame.
	// A nonpositive budget is already expired.
	SetupTimeout time.Duration
}

// Client is the transport-side connection; use NewClient to create one.
type Client struct {
	encoder *capnp.Encoder
	conn    net.Conn

	closeOnce sync.Once
	closeErr  error
}

// handshake writes the one-shot ConnectRequest frame. UDS has no handshake;
// the server reads this frame, parses metadata, and starts dispatching chunks.
// There is no server ack.
func (c *Client) handshake(opts *ClientOptions) error {
	m, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
	if err != nil {
		return err
	}
	defer m.Release()

	root, err := NewRootMessage(seg)
	if err != nil {
		return err
	}

	connect, err := root.NewConnect()
	if err != nil {
		return err
	}

	if err := connect.SetServiceName(opts.ServiceName); err != nil {
		return err
	}

	if err := connect.SetToolName(opts.ToolName); err != nil {
		return err
	}

	if err := connect.SetVersion(opts.Version); err != nil {
		return err
	}

	if err := connect.SetTaskID(opts.TaskID); err != nil {
		return err
	}
	if err := connect.SetMetadata(opts.Metadata); err != nil {
		return err
	}

	connect.SetProtoVersion(protocolVersion)
	connect.SetSyncMode(opts.SyncMode)

	return c.encoder.Encode(m)
}

func (c *Client) writeFrame(setup func(Chunk) error) error {
	m, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
	if err != nil {
		return err
	}
	defer m.Release()

	root, err := NewRootMessage(seg)
	if err != nil {
		return err
	}

	chunk, err := root.NewChunk()
	if err != nil {
		return err
	}

	if err := setup(chunk); err != nil {
		return err
	}

	return c.encoder.Encode(m)
}

// SendOptions controls ordinary end-of-stream signaling.
type SendOptions struct{ End bool }

func (c *Client) Send(data []byte, opts SendOptions) error {
	return c.writeChunk(data, opts.End, false)
}

func (c *Client) writeChunk(data []byte, end, commit bool) error {
	if err := c.writeFrame(func(chunk Chunk) error {
		chunk.SetEnd(end)
		chunk.SetCommit(commit)
		if len(data) != 0 {
			return chunk.SetData(data)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("send frame: %w", err)
	}
	return nil
}

// SetDeadline applies to both pending and subsequent protocol reads and writes.
func (c *Client) SetDeadline(deadline time.Time) error {
	return c.conn.SetDeadline(deadline)
}

// Close releases the connection without sending a protocol frame.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.conn.Close()
	})

	return c.closeErr
}

// Commit sends End with its optional payload and reads the server's acknowledgement.
func (c *Client) Commit(data []byte) (*CommitAck, error) {
	if err := c.writeChunk(data, true, true); err != nil {
		return nil, err
	}
	decoder := capnp.NewDecoder(c.conn)
	decoder.MaxMessageSize = 4096
	msg, err := decoder.Decode()
	if err != nil {
		return nil, fmt.Errorf("receive commit ack (outcome unconfirmed): %w", err)
	}
	defer msg.Release()
	root, err := ReadRootMessage(msg)
	if err != nil {
		return nil, err
	}
	if root.Which() != Message_Which_ack {
		return nil, errors.New("receive commit ack: unexpected frame")
	}
	wire, err := root.Ack()
	if err != nil {
		return nil, err
	}
	ack := &CommitAck{Status: wire.Status(), FailedDataFrames: wire.FailedDataFrames()}
	switch ack.Status {
	case CommitStatus_committed:
		if ack.FailedDataFrames != 0 {
			return nil, errors.New("committed ack contains failed data frames")
		}
	case CommitStatus_incomplete:
		if ack.FailedDataFrames == 0 {
			return nil, errors.New("incomplete ack requires failed data frames")
		}
	case CommitStatus_failed:
	default:
		return nil, fmt.Errorf("invalid commit status %d", ack.Status)
	}
	return ack, nil
}

// NewClient dials the socket and writes the Connect frame within SetupTimeout.
// It clears the setup deadline before returning the client.
func NewClient(opts *ClientOptions) (_ *Client, returnedErr error) {
	deadline := time.Now().Add(opts.SetupTimeout)
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.Dial("unix", opts.SockPath)
	if err != nil {
		return nil, err
	}
	defer func() {
		if returnedErr != nil {
			// Construction owns cleanup until the caller receives a ready client.
			_ = conn.Close()
		}
	}()
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return nil, fmt.Errorf("transport: set handshake deadline: %w", err)
	}

	c := &Client{
		encoder: capnp.NewEncoder(conn),
		conn:    conn,
	}
	if err := c.handshake(opts); err != nil {
		return nil, fmt.Errorf("transport: send connect: %w", err)
	}
	if err := conn.SetWriteDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("transport: clear handshake deadline: %w", err)
	}

	return c, nil
}
