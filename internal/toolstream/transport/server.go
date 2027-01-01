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
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	capnp "capnproto.org/go/capnp/v3"

	"github.com/ccfos/huatuo/internal/log"
)

// Server accepts connections and dispatches ChunkMsg events to a caller-supplied handler.
type Server struct {
	mutex       sync.Mutex
	waitGroup   sync.WaitGroup
	connections map[net.Conn]struct{}
	tasks       map[[2]string]*Session
	listener    net.Listener
	handler     func(*Session, ChunkMsg) error
	cancel      context.CancelFunc
	closing     bool
}

// Serve starts accepting connections from l in the background.
func Serve(l net.Listener, handler func(*Session, ChunkMsg) error) (*Server, error) {
	srv := &Server{
		listener:    l,
		connections: make(map[net.Conn]struct{}),
		handler:     handler,
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv.cancel = cancel
	srv.waitGroup.Add(1)

	go func() {
		defer srv.waitGroup.Done()
		srv.acceptLoop(ctx)
	}()

	return srv, nil
}

func (s *Server) acceptLoop(ctx context.Context) {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			log.Warnf("accept: %v", err)
			continue
		}

		s.mutex.Lock()
		if s.closing {
			s.mutex.Unlock()
			// Close already snapshotted the connection map; registering here
			// would leak this connection past shutdown and keep waitGroup
			// blocked while handleConn waits for a frame that never arrives.
			_ = conn.Close()
			return
		}
		s.connections[conn] = struct{}{}
		s.waitGroup.Add(1)
		s.mutex.Unlock()

		go func() {
			defer func() {
				s.mutex.Lock()
				_, ok := s.connections[conn]
				delete(s.connections, conn)
				s.mutex.Unlock()

				if ok {
					_ = conn.Close()
				}

				s.waitGroup.Done()
			}()

			s.handleConn(ctx, conn)
		}()
	}
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	// Close cancels the context before draining connections. Check first so a
	// peer accepted during shutdown does not start a session or block in Decode.
	if ctx.Err() != nil {
		return
	}

	frameDecoder := capnp.NewDecoder(conn)

	firstMsg, err := frameDecoder.Decode()
	if err != nil {
		if !errors.Is(err, io.EOF) {
			log.Warnf("connect: %v", err)
		}

		return
	}

	sess, err := parseSession(firstMsg)
	firstMsg.Release()
	if err != nil {
		log.Warnf("connect: %v", err)
		return
	}

	// Empty ServiceName violates the protocol: with no name the connection cannot
	// be routed to any handler. Log at Error level so the producer side notices.
	if sess.ServiceName == "" {
		log.Errorf("connect: empty service name, closing connection")
		return
	}

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess.Context = connCtx

	// Ownership lasts through handler completion and ACK, including a peer disconnect.
	var ownershipErr error
	if sess.ID != "" {
		key := [2]string{sess.ServiceName, sess.ID}
		s.mutex.Lock()
		if s.tasks == nil {
			s.tasks = make(map[[2]string]*Session)
		}
		if s.tasks[key] != nil {
			ownershipErr = fmt.Errorf("toolstream: session %s/%s already belongs to another connection", sess.ServiceName, sess.ID)
			log.Warn(ownershipErr)
		} else {
			s.tasks[key] = sess
		}
		s.mutex.Unlock()
		if ownershipErr == nil {
			defer func() {
				s.mutex.Lock()
				delete(s.tasks, key)
				s.mutex.Unlock()
			}()
		}
	}

	log.Debugf("connected service=%s version=%s id=%s",
		sess.ServiceName, sess.Version, sess.ID)
	defer log.Debugf("disconnected service=%s id=%s",
		sess.ServiceName, sess.ID)

	ack := CommitAck{Status: CommitStatus_committed}

	for {
		if ctx.Err() != nil {
			return
		}

		msg, err := frameDecoder.Decode()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				log.Warnf("%s: recv: %v", sess.ServiceName, err)
			}

			return
		}

		chunk, err := parseChunk(msg)
		if err != nil {
			msg.Release()
			log.Warnf("%s: recv: %v", sess.ServiceName, err)
			return
		}

		switch {
		case ownershipErr != nil:
			ack.Status = CommitStatus_failed
		case chunk.Commit && (!chunk.End || chunk.Err != ""):
			log.Warnf("service=%s id=%s: commit requires end and no tool error", sess.ServiceName, sess.ID)
			ack.Status = CommitStatus_failed
		default:
			sess.PriorFailed = ack.Status != CommitStatus_committed
			if err := s.handler(sess, chunk); err != nil {
				log.Warnf("service=%s id=%s: %v", sess.ServiceName, sess.ID, err)
				var finalize *FinalizeError
				if len(chunk.Data) == 0 || errors.As(err, &finalize) {
					ack.Status = CommitStatus_failed
				} else {
					ack.FailedDataFrames++
					if chunk.Commit {
						ack.Status = CommitStatus_failed
					} else if ack.Status == CommitStatus_committed {
						ack.Status = CommitStatus_incomplete
					}
				}
			}
		}
		// Data belongs to the frame and remains valid until the handler returns.
		msg.Release()
		if chunk.Commit {
			if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return
			}
			if err := sendCommitAck(conn, ack); err != nil {
				log.Warnf("%s: commit acknowledgement: %v", sess.ServiceName, err)
			}
		}

		if chunk.End || chunk.Commit {
			return
		}
	}
}

// parseSession parses the Connect frame and returns the session metadata.
func parseSession(msg *capnp.Message) (*Session, error) {
	root, err := ReadRootMessage(msg)
	if err != nil {
		return nil, fmt.Errorf("transport: decode: %w", err)
	}

	if root.Which() != Message_Which_connect {
		return nil, fmt.Errorf("transport: unexpected frame type %s", root.Which())
	}

	connect, err := root.Connect()
	if err != nil {
		return nil, fmt.Errorf("transport: decode connect: %w", err)
	}

	if connect.ProtoVersion() != protocolVersion {
		return nil, fmt.Errorf("unsupported toolstream protocol %d; require %d", connect.ProtoVersion(), protocolVersion)
	}
	serviceName, _ := connect.ServiceName()
	toolName, _ := connect.ToolName()
	version, _ := connect.Version()
	id, _ := connect.ID()
	metadata, err := connect.Metadata()
	if err != nil {
		return nil, fmt.Errorf("transport: decode connect metadata: %w", err)
	}

	return &Session{
		ServiceName: serviceName,
		ToolName:    toolName,
		Version:     version,
		ID:          id,
		SyncMode:    connect.SyncMode(),
		Metadata:    bytes.Clone(metadata),
	}, nil
}

// parseChunk parses a Chunk message from a decoded frame.
func parseChunk(msg *capnp.Message) (ChunkMsg, error) {
	root, err := ReadRootMessage(msg)
	if err != nil {
		return ChunkMsg{}, fmt.Errorf("transport: chunk root: %w", err)
	}

	if root.Which() != Message_Which_chunk {
		return ChunkMsg{}, fmt.Errorf("transport: expected chunk, got %s", root.Which())
	}

	chunk, err := root.Chunk()
	if err != nil {
		return ChunkMsg{}, fmt.Errorf("transport: decode chunk: %w", err)
	}

	data, err := chunk.Data()
	if err != nil {
		return ChunkMsg{}, fmt.Errorf("transport: chunk data: %w", err)
	}

	errStr, err := chunk.Error()
	if err != nil {
		return ChunkMsg{}, fmt.Errorf("transport: chunk error: %w", err)
	}

	return ChunkMsg{
		Data:   data,
		Commit: chunk.Commit(),
		End:    chunk.End(),
		Err:    errStr,
	}, nil
}

// Close shuts down the server and waits for all goroutines to finish.
func (s *Server) Close() error {
	if s.cancel != nil {
		s.cancel()
	}

	var errs []error

	if err := s.listener.Close(); err != nil {
		errs = append(errs, err)
	}

	// snapshot under lock, close outside to avoid holding the lock during I/O
	s.mutex.Lock()
	// Setting closing under the same lock makes registration and the snapshot
	// mutually ordered: any connection accepted after this point is rejected
	// by acceptLoop instead of being added after the snapshot.
	s.closing = true
	conns := make([]net.Conn, 0, len(s.connections))

	for c := range s.connections {
		conns = append(conns, c)
		delete(s.connections, c)
	}

	s.mutex.Unlock()

	// closing each conn unblocks handleConn goroutines stuck in Decode
	for _, c := range conns {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	s.waitGroup.Wait()

	return errors.Join(errs...)
}

func sendCommitAck(conn net.Conn, ack CommitAck) error {
	msg, seg, err := capnp.NewMessage(capnp.SingleSegment(nil))
	if err != nil {
		return err
	}
	defer msg.Release()
	root, err := NewRootMessage(seg)
	if err != nil {
		return err
	}
	wire, err := root.NewAck()
	if err != nil {
		return err
	}
	wire.SetStatus(ack.Status)
	wire.SetFailedDataFrames(ack.FailedDataFrames)
	return capnp.NewEncoder(conn).Encode(msg)
}
