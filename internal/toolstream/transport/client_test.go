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
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	capnp "capnproto.org/go/capnp/v3"
)

func TestClientExpiredSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	listener, err := ListenUDS(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	client, err := NewClient(&ClientOptions{
		SockPath:     path,
		ServiceName:  "test",
		Version:      "test",
		SetupTimeout: 0,
	})
	if client != nil {
		_ = client.Close()
		t.Fatal("NewClient returned a client with an expired setup budget")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewClient = %v, want deadline exceeded", err)
	}
}

func TestClientClearsHandshakeDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handshake.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{
		Name: path,
		Net:  "unix",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}

	const setupTimeout = 200 * time.Millisecond
	client, err := NewClient(&ClientOptions{
		SockPath:     path,
		ServiceName:  "test",
		Version:      "test",
		TaskID:       "task",
		SetupTimeout: setupTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	decoder := capnp.NewDecoder(peer)
	handshake, err := decoder.Decode()
	if err != nil {
		t.Fatal(err)
	}
	handshake.Release()

	// Transport users may send after initialization without installing a deadline.
	time.Sleep(setupTimeout)
	if err := client.Send([]byte("event"), SendOptions{}); err != nil {
		t.Fatalf("handshake deadline leaked into Send: %v", err)
	}
	message, err := decoder.Decode()
	if err != nil {
		t.Fatal(err)
	}
	defer message.Release()
	root, err := ReadRootMessage(message)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := root.Chunk()
	if err != nil {
		t.Fatal(err)
	}
	data, err := chunk.Data()
	if err != nil || string(data) != "event" {
		t.Fatalf("received payload = %q, error = %v", data, err)
	}
}

func TestSendDoesNotOwnConnectionCleanup(t *testing.T) {
	writeErr := errors.New("write failed")
	closeErr := errors.New("close failed")
	conn := &failingConn{
		writeErr: writeErr,
		closeErr: closeErr,
	}
	client := &Client{
		encoder: capnp.NewEncoder(conn),
		conn:    conn,
	}
	err := client.Send(nil, SendOptions{End: true})
	if !errors.Is(err, writeErr) {
		t.Fatalf("Send: %v", err)
	}
	if conn.closeCalls != 0 {
		t.Fatal("Send closed caller-owned connection")
	}
	if err := client.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("repeated Close: %v", err)
	}

	var closers sync.WaitGroup
	for range 20 {
		closers.Add(1)
		go func() {
			defer closers.Done()
			if err := client.Close(); !errors.Is(err, closeErr) {
				t.Errorf("concurrent Close: %v", err)
			}
		}()
	}
	closers.Wait()

	if conn.closeCalls != 1 {
		t.Fatalf("Close calls=%d", conn.closeCalls)
	}
}

type failingConn struct {
	writeErr   error
	closeErr   error
	closeCalls int
}

func (*failingConn) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (c *failingConn) Write([]byte) (int, error) {
	return 0, c.writeErr
}

func (c *failingConn) Close() error {
	c.closeCalls++
	return c.closeErr
}

func (*failingConn) LocalAddr() net.Addr {
	return nil
}

func (*failingConn) RemoteAddr() net.Addr {
	return nil
}

func (*failingConn) SetDeadline(time.Time) error {
	return nil
}

func (*failingConn) SetReadDeadline(time.Time) error {
	return nil
}

func (*failingConn) SetWriteDeadline(time.Time) error {
	return nil
}

func TestCloseInterruptsBlockedWrite(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()
	client := &Client{
		encoder: capnp.NewEncoder(local),
		conn:    local,
	}
	done := make(chan error, 1)
	go func() { done <- client.Send([]byte("payload"), SendOptions{}) }()
	if err := remote.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Reading just one byte leaves the frame write blocked on the pipe.
	if _, err := io.ReadFull(remote, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("Send: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not unblock Send")
	}
}
