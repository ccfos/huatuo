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

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/ccfos/huatuo/internal/toolstream/transport"
)

// DefaultSendTimeout bounds connection setup and each send by default.
const DefaultSendTimeout = 5 * time.Second

var (
	// ErrOutputTimeout indicates output interrupted by an expired deadline.
	ErrOutputTimeout = errors.New("toolstream: output timed out")
	// ErrOutputCanceled indicates output interrupted by cancellation.
	ErrOutputCanceled = errors.New("toolstream: output canceled")
)

// ClientOptions configures a Client connection.
type ClientOptions struct {
	SockPath    string
	ServiceName string // Required handler route.
	ToolName    string // Optional business source; never used for routing.
	Version     string
	TaskID      string
	SyncMode    SyncMode
	// Metadata is sent once during setup; its format belongs to the service.
	Metadata []byte

	// SendTimeout bounds connection setup (dial and handshake) and each Send,
	// including Commit acknowledgement. Each operation gets its own budget.
	// Zero selects DefaultSendTimeout; negative values are invalid.
	SendTimeout time.Duration
}

// Client is the tool-side peer; use NewClient to create one.
// Serialize Send calls; Close may interrupt an in-flight send.
type Client struct {
	inner       *transport.Client
	sendTimeout time.Duration

	// terminalErr records the first failure that ends this protocol session.
	// Once set, Send performs no further I/O; the caller must Close.
	terminalErr error
}

// NewClient connects and handshakes within SendTimeout, then returns a ready Client.
func NewClient(opts *ClientOptions) (*Client, error) {
	if opts.SockPath == "" {
		return nil, fmt.Errorf("SockPath must not be empty")
	}
	if opts.ServiceName == "" {
		return nil, fmt.Errorf("ServiceName must not be empty")
	}
	if opts.Version == "" {
		return nil, fmt.Errorf("Version must not be empty")
	}

	if opts.SendTimeout < 0 {
		return nil, errors.New("SendTimeout must not be negative")
	}

	sendTimeout := opts.SendTimeout
	if sendTimeout == 0 {
		sendTimeout = DefaultSendTimeout
	}

	conn, err := transport.NewClient(&transport.ClientOptions{
		SockPath:     opts.SockPath,
		ServiceName:  opts.ServiceName,
		ToolName:     opts.ToolName,
		Version:      opts.Version,
		TaskID:       opts.TaskID,
		SyncMode:     opts.SyncMode,
		Metadata:     opts.Metadata,
		SetupTimeout: sendTimeout,
	})
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.Join(err, ErrOutputTimeout, context.DeadlineExceeded)
		}

		return nil, err
	}

	return &Client{
		inner:       conn,
		sendTimeout: sendTimeout,
	}, nil
}

// SendOptions controls the protocol flags on a payload frame.
type SendOptions = transport.SendOptions

// Send writes one ordinary frame. End closes the sending side of the session.
func (c *Client) Send(ctx context.Context, event any, opts SendOptions) error {
	_, err := c.send(ctx, event, opts.End, false)
	return err
}

// Commit sends the last payload and waits for a single acknowledgement.
func (c *Client) Commit(ctx context.Context, finalData any) (*CommitAck, error) {
	return c.send(ctx, finalData, true, true)
}

func (c *Client) send(ctx context.Context, event any, end, commit bool) (*CommitAck, error) {
	started := time.Now()
	if c.terminalErr != nil {
		return nil, c.terminalErr
	}
	if err := outputContextError(ctx); err != nil {
		return nil, err
	}
	var payload []byte
	if event != nil {
		var err error
		payload, err = json.Marshal(event)
		if err != nil {
			return nil, fmt.Errorf("marshal: %w", err)
		}
	}
	deadline, err := c.deadline(ctx, started)
	if err != nil {
		return nil, err
	}
	if err := c.inner.SetDeadline(deadline); err != nil {
		c.terminalErr = fmt.Errorf("set send deadline: %w", err)
		return nil, c.terminalErr
	}

	var cancelCause, interruptErr error
	var stop func() bool
	var done chan struct{}
	if ctx.Done() != nil {
		done = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(done)
			now := time.Now()
			if now.Before(deadline) {
				cancelCause = outputContextError(ctx)
			}
			interruptErr = c.inner.SetDeadline(now)
		})
	}
	var ack *CommitAck
	if commit {
		ack, err = c.inner.Commit(payload)
	} else {
		err = c.inner.Send(payload, SendOptions{End: end})
	}
	if stop != nil && !stop() {
		<-done
	}
	if interruptErr != nil {
		err = errors.Join(err, fmt.Errorf("interrupt send: %w", interruptErr))
	}
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if cancelCause == nil {
				cancelCause = outputDeadlineError(ctx, deadline)
			}
			err = errors.Join(err, cancelCause)
		}
		c.terminalErr = err
		return nil, err
	}
	if end {
		c.terminalErr = errors.New("toolstream: stream already ended")
	}
	return ack, nil
}

func (c *Client) deadline(ctx context.Context, started time.Time) (time.Time, error) {
	if err := outputContextError(ctx); err != nil {
		return time.Time{}, err
	}

	deadline := started.Add(c.sendTimeout)
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}

	if !time.Now().Before(deadline) {
		return time.Time{}, outputDeadlineError(ctx, deadline)
	}

	return deadline, nil
}

func outputDeadlineError(ctx context.Context, deadline time.Time) error {
	var cause error
	if parent, ok := ctx.Deadline(); ok && parent.Equal(deadline) {
		// The socket timer may fire before the context timer publishes its cause.
		<-ctx.Done()
		cause = context.Cause(ctx)
	}

	return errors.Join(ErrOutputTimeout, context.DeadlineExceeded, cause)
}

func outputContextError(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}

	cause := context.Cause(ctx)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded) {
		return errors.Join(ErrOutputTimeout, context.DeadlineExceeded, cause)
	}

	return errors.Join(ErrOutputCanceled, context.Canceled, cause)
}

// Close releases the connection without sending a protocol frame.
// Repeated calls return the original close result.
func (c *Client) Close() error { return c.inner.Close() }
