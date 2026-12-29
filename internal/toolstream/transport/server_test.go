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
	"bytes"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	capnp "capnproto.org/go/capnp/v3"
)

// recordedChunk captures the data passed to the mock handler.
type recordedChunk struct {
	Session Session
	Data    []byte
	Commit  bool
	End     bool
	Error   string
}

type recorder struct {
	mu       sync.Mutex
	captured []recordedChunk
	notify   chan struct{}
}

func (r *recorder) handler(sess *Session, chunk ChunkMsg) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.captured = append(r.captured, recordedChunk{
		Session: *sess,
		Data:    append([]byte(nil), chunk.Data...),
		Commit:  chunk.Commit,
		End:     chunk.End,
		Error:   chunk.Err,
	})
	if r.notify != nil {
		select {
		case r.notify <- struct{}{}:
		default:
		}
	}
	return nil
}

func (r *recorder) snapshot() []recordedChunk {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedChunk, len(r.captured))
	copy(out, r.captured)
	return out
}

// newPipedServer wires a Server with a recorder, runs handleConn directly on
// one side of a net.Pipe, and returns the raw client net.Conn (for writing
// raw bytes) and a capnp.Encoder wrapping the same conn (for sending frames).
// The returned wait func blocks until handleConn exits.
func newPipedServer(t *testing.T) (rawClient net.Conn, clientEnc *capnp.Encoder, rec *recorder, wait func()) {
	t.Helper()
	c1, c2 := net.Pipe()
	rec = &recorder{}
	srv := &Server{
		connections: make(map[net.Conn]struct{}),
		handler:     rec.handler,
	}
	done := make(chan struct{})
	go func() {
		srv.handleConn(t.Context(), c2)
		close(done)
	}()
	return c1, capnp.NewEncoder(c1), rec, func() {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("handleConn did not exit within 2s")
		}
	}
}

// handshake sends a Connect frame via enc using Client.handshake.
func handshake(t *testing.T, enc *capnp.Encoder, rawClient net.Conn, serviceName, version, taskID string) error {
	t.Helper()
	return (&Client{
		encoder: enc,
		conn:    rawClient,
	}).handshake(&ClientOptions{ServiceName: serviceName, Version: version, TaskID: taskID})
}

// sendChunk sends a Chunk frame via enc.
func sendChunk(t *testing.T, enc *capnp.Encoder, data []byte, commit, end bool, errStr string) error {
	t.Helper()
	m, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
	if err != nil {
		return fmt.Errorf("send chunk new message: %w", err)
	}
	root, err := NewRootMessage(seg)
	if err != nil {
		return fmt.Errorf("send chunk new root: %w", err)
	}
	chunk, err := root.NewChunk()
	if err != nil {
		return fmt.Errorf("send chunk new chunk: %w", err)
	}
	if len(data) > 0 {
		if err := chunk.SetData(data); err != nil {
			return fmt.Errorf("send chunk set data: %w", err)
		}
	}
	chunk.SetCommit(commit)
	chunk.SetEnd(end)
	if errStr != "" {
		if err := chunk.SetError(errStr); err != nil {
			return fmt.Errorf("send chunk set error: %w", err)
		}
	}
	if err := enc.Encode(m); err != nil {
		return fmt.Errorf("send chunk encode: %w", err)
	}
	return nil
}

func TestNormalPath(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		defer rawClient.Close()
		if err := handshake(t, clientEnc, rawClient, "dropwatch", "1.0", ""); err != nil {
			t.Logf("send connect: %v", err)
			return
		}
		if err := sendChunk(t, clientEnc, []byte(`{"container_id":"c1","x":1}`), false, false, ""); err != nil {
			t.Errorf("sendChunk 1: %v", err)
			return
		}
		if err := sendChunk(t, clientEnc, []byte(`{"container_id":"c2","x":2}`), false, false, ""); err != nil {
			t.Errorf("sendChunk 2: %v", err)
			return
		}
		if err := sendChunk(t, clientEnc, nil, false, true, ""); err != nil {
			t.Errorf("sendChunk end: %v", err)
		}
	}()

	wait()
	got := rec.snapshot()
	if len(got) != 3 {
		t.Fatalf("want 3 handler calls, got %d", len(got))
	}
	for i, c := range got {
		if c.Session.ServiceName != "dropwatch" {
			t.Errorf("call %d ServiceName=%q want %q", i, c.Session.ServiceName, "dropwatch")
		}
		if c.Session.Version != "1.0" {
			t.Errorf("call %d Version=%q want %q", i, c.Session.Version, "1.0")
		}
	}
	if !got[2].End {
		t.Errorf("third call End=false want true")
	}
	if len(got[0].Data) == 0 || len(got[1].Data) == 0 {
		t.Errorf("data chunks should have non-empty Data")
	}
}

func TestErrorEnd(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		defer rawClient.Close()
		if err := handshake(t, clientEnc, rawClient, "tool", "v", ""); err != nil {
			t.Logf("send connect: %v", err)
			return
		}
		if err := sendChunk(t, clientEnc, nil, false, true, "boom"); err != nil {
			t.Errorf("sendChunk: %v", err)
		}
	}()

	wait()
	got := rec.snapshot()
	if len(got) != 1 {
		t.Fatalf("want 1 handler call, got %d", len(got))
	}
	if got[0].Error != "boom" {
		t.Errorf("Error=%q want %q", got[0].Error, "boom")
	}
	if !got[0].End {
		t.Errorf("End=false want true")
	}
}

func TestDataAndEndCombined(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		defer rawClient.Close()
		if err := handshake(t, clientEnc, rawClient, "tool", "v", ""); err != nil {
			t.Logf("send connect: %v", err)
			return
		}
		if err := sendChunk(t, clientEnc, []byte(`{"container_id":"c"}`), false, true, ""); err != nil {
			t.Errorf("sendChunk: %v", err)
		}
	}()

	wait()
	got := rec.snapshot()
	if len(got) != 1 {
		t.Fatalf("want 1 handler call, got %d", len(got))
	}
	if !got[0].End {
		t.Errorf("End=false want true")
	}
	if len(got[0].Data) == 0 {
		t.Errorf("Data should not be empty")
	}
}

func TestUnexpectedClose(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		defer rawClient.Close()
		if err := handshake(t, clientEnc, rawClient, "tool", "v", ""); err != nil {
			t.Logf("send connect: %v", err)
			return
		}
		if err := sendChunk(t, clientEnc, []byte(`{"container_id":"c"}`), false, false, ""); err != nil {
			t.Errorf("sendChunk: %v", err)
		}
	}()

	wait()
	got := rec.snapshot()
	if len(got) != 1 {
		t.Fatalf("want 1 handler call, got %d", len(got))
	}
}

func TestInvalidFirstFrame(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		defer rawClient.Close()
		// Send a chunk frame instead of a connect frame.
		if err := sendChunk(t, clientEnc, []byte("payload"), false, false, ""); err != nil {
			t.Errorf("sendChunk: %v", err)
		}
	}()

	wait()
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("want 0 handler calls, got %d", len(got))
	}
}

func TestEmptyServiceName(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		if err := handshake(t, clientEnc, rawClient, "", "v", ""); err != nil {
			t.Logf("send connect: %v", err)
			return
		}
		rawClient.Close()
	}()

	wait()
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("want 0 handler calls, got %d", len(got))
	}
}

// TestEmptyServiceNameClosesEarly pins that empty ServiceName causes handleConn to
// return immediately rather than entering the Decode loop. Without this guard
// the server would block waiting for a chunk forever; the test deliberately
// omits the client-side close so that "accept-then-loop" behavior would hang
// here until wait() trips its 2s timeout.
func TestEmptyServiceNameClosesEarly(t *testing.T) {
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	if err := handshake(t, clientEnc, rawClient, "", "v", ""); err != nil {
		t.Logf("send connect: %v", err)
		return
	}

	wait()

	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("want 0 handler calls, got %d", len(got))
	}
}

func TestDecodeFailureAfterConnect(t *testing.T) {
	// rawClient gives direct access to the underlying conn, bypassing the
	// Cap'n Proto encoder, so we can write malformed frame bytes.
	rawClient, clientEnc, rec, wait := newPipedServer(t)

	go func() {
		if err := handshake(t, clientEnc, rawClient, "tool", "v", ""); err != nil {
			t.Logf("send connect: %v", err)
			return
		}
		// Write a malformed Cap'n Proto segment header; decoder will fail.
		_, _ = rawClient.Write([]byte{0xff, 0xff, 0xff, 0xff}) //nolint:errcheck
		rawClient.Close()
	}()

	wait()
	// 0 handler calls; decode error is logged and connection is dropped.
	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("want 0 handler calls, got %d", len(got))
	}
}

// TestClientRoundTrip verifies that NewClient + Send round-trip
// produces the expected handler calls through a real UDS socket.
func TestClientRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sockPath := dir + "/test.sock"

	rec := &recorder{notify: make(chan struct{}, 10)}
	l, err := ListenUDS(sockPath)
	if err != nil {
		t.Fatalf("ListenUDS: %v", err)
	}

	srv, err := Serve(l, rec.handler)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}

	t.Cleanup(func() { _ = srv.Close() })

	opts := &ClientOptions{
		SockPath:     sockPath,
		ServiceName:  "client-tool",
		SyncMode:     SyncMode_sync,
		Version:      "9.9",
		TaskID:       "task-rt",
		SetupTimeout: time.Second,
	}
	var c *Client

	for range 20 {
		c, err = NewClient(opts)
		if err == nil {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	if c == nil {
		t.Fatalf("NewClient: %v", err)
	}

	if err := c.Send([]byte(`{"container_id":"abc","k":"v"}`), SendOptions{}); err != nil {
		t.Fatalf("send data: %v", err)
	}
	if err := c.Send(nil, SendOptions{End: true}); err != nil {
		t.Fatalf("send end: %v", err)
	}
	_ = c.Close()

	for i := 0; i < 2; i++ {
		select {
		case <-rec.notify:
		case <-time.After(2 * time.Second):
			t.Fatalf("handler call %d not received within 2s", i+1)
		}
	}

	got := rec.snapshot()
	if len(got) != 2 {
		t.Fatalf("want 2 handler calls, got %d", len(got))
	}
	if got[0].Session.SyncMode != SyncMode_sync {
		t.Fatalf("unexpected sync mode %s", got[0].Session.SyncMode)
	}
	if got[0].Session.ServiceName != "client-tool" {
		t.Errorf("ServiceName=%q want %q", got[0].Session.ServiceName, "client-tool")
	}
	if got[0].Session.Version != "9.9" {
		t.Errorf("Version=%q want %q", got[0].Session.Version, "9.9")
	}
	if got[0].Session.TaskID != "task-rt" {
		t.Errorf("TaskID=%q want %q", got[0].Session.TaskID, "task-rt")
	}
	if string(got[0].Data) != `{"container_id":"abc","k":"v"}` {
		t.Errorf("Data=%q unexpected", string(got[0].Data))
	}
	if got[0].Commit {
		t.Errorf("first chunk Commit=true want false")
	}
	if !got[1].End {
		t.Errorf("second chunk End=false want true")
	}
}

func TestParseSessionRejectsPreviousProtocol(t *testing.T) {
	msg, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer msg.Release()
	root, err := NewRootMessage(seg)
	if err != nil {
		t.Fatal(err)
	}
	connect, err := root.NewConnect()
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []uint32{0, 1, 2, 3, 4, 5, 7} {
		connect.SetProtoVersion(version)
		if _, err := parseSession(msg); err == nil {
			t.Fatalf("accepted unsupported protocol %d", version)
		}
	}
}

func TestTaskOwnershipReleasedAfterConnectionEnds(t *testing.T) {
	for _, abrupt := range []bool{false, true} {
		t.Run(fmt.Sprint(abrupt), func(t *testing.T) {
			rec := &recorder{}
			server := &Server{handler: rec.handler}
			for attempt := range 2 {
				client, peer := net.Pipe()
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer peer.Close()
					server.handleConn(t.Context(), peer)
				}()
				encoder := capnp.NewEncoder(client)
				if err := handshake(t, encoder, client, "profiler", "test", "same-task"); err != nil {
					t.Fatal(err)
				}
				if !abrupt || attempt == 1 {
					if err := sendChunk(t, encoder, nil, true, true, ""); err != nil {
						t.Fatal(err)
					}
					message, err := capnp.NewDecoder(client).Decode()
					if err != nil {
						t.Fatal(err)
					}
					root, err := ReadRootMessage(message)
					if err != nil {
						t.Fatal(err)
					}
					ack, err := root.Ack()
					if err != nil || ack.Status() != CommitStatus_committed || ack.FailedDataFrames() != 0 {
						t.Fatalf("invalid commit ack %v: %v", ack, err)
					}
					message.Release()
				}
				_ = client.Close()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("connection did not finish")
				}
			}
		})
	}
}

// lateAcceptListener lets the test decide exactly when Accept returns. Close
// still unblocks the server's accept loop only through the release channel,
// modeling a connection that was accepted just as shutdown began.
type lateAcceptListener struct {
	conn    net.Conn
	release <-chan struct{}
	closed  chan struct{}
	once    sync.Once
	mu      sync.Mutex
	used    bool
}

func (l *lateAcceptListener) Accept() (net.Conn, error) {
	<-l.release

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.used {
		return nil, net.ErrClosed
	}
	l.used = true
	return l.conn, nil
}

func (l *lateAcceptListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *lateAcceptListener) Addr() net.Addr { return l.conn.LocalAddr() }

// TestCloseRejectsConnectionAcceptedDuringShutdown pins the ordering between
// registering an accepted connection and Close's snapshot. Accept returns only
// after that snapshot, so without a closing flag the connection is inserted
// afterwards, remains open, and its silent peer keeps handleConn blocked in
// Decode forever, which makes Close hang in waitGroup.Wait.
func TestCloseRejectsConnectionAcceptedDuringShutdown(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	listener := &lateAcceptListener{
		conn:    serverConn,
		release: release,
		closed:  make(chan struct{}),
	}
	rec := &recorder{}
	srv, err := Serve(listener, rec.handler)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}

	// A sentinel in the map lets the test observe that Close has taken and
	// cleared its snapshot before accepting the silent connection.
	sentinelServer, sentinelClient := net.Pipe()
	t.Cleanup(func() {
		_ = sentinelClient.Close()
		_ = sentinelServer.Close()
	})
	srv.mutex.Lock()
	srv.connections[sentinelServer] = struct{}{}
	srv.mutex.Unlock()

	closeDone := make(chan error, 1)
	go func() { closeDone <- srv.Close() }()

	select {
	case <-listener.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not close the listener")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.mutex.Lock()
		_, registered := srv.connections[sentinelServer]
		srv.mutex.Unlock()
		if !registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Close did not snapshot connections")
		}
		time.Sleep(time.Millisecond)
	}

	unblock()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on a connection accepted during shutdown")
	}

	if got := rec.snapshot(); len(got) != 0 {
		t.Fatalf("want 0 handler calls, got %d", len(got))
	}
}

func TestParseSessionOwnsMetadata(t *testing.T) {
	for _, test := range []struct {
		name     string
		metadata []byte
	}{
		{name: "absent"},
		{
			name:     "opaque bytes",
			metadata: []byte{0, 255, 1},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
			if err != nil {
				t.Fatal(err)
			}
			defer msg.Release()
			root, err := NewRootMessage(seg)
			if err != nil {
				t.Fatal(err)
			}
			connect, err := root.NewConnect()
			if err != nil {
				t.Fatal(err)
			}
			connect.SetProtoVersion(protocolVersion)
			if err := connect.SetMetadata(test.metadata); err != nil {
				t.Fatal(err)
			}
			session, err := parseSession(msg)
			if err != nil {
				t.Fatal(err)
			}
			wire, err := connect.Metadata()
			if err != nil {
				t.Fatal(err)
			}
			if len(wire) > 0 {
				wire[0] ^= 255
			}
			if !bytes.Equal(session.Metadata, test.metadata) {
				t.Fatalf("session metadata depends on Connect memory: %x", session.Metadata)
			}
		})
	}
}
