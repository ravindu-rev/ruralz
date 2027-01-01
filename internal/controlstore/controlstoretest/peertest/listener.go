// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package peertest

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Listener is an 8092 in memory, for tests in a bubble of testing/synctest,
// where nothing may wait for a network.
type Listener struct {
	conns chan net.Conn
	once  sync.Once
	over  chan struct{}
}

// Listen returns a Listener.
func Listen() *Listener {
	return &Listener{conns: make(chan net.Conn), over: make(chan struct{})}
}

// Accept returns the next connection of Dial.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.over:
		return nil, net.ErrClosed
	}
}

// Close ends Accept, and Dial with it.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.over) })
	return nil
}

// Addr is no address that anybody can dial.
func (*Listener) Addr() net.Addr { return &net.TCPAddr{} }

// Closed reports whether the listener is closed.
func (l *Listener) Closed() bool {
	select {
	case <-l.over:
		return true
	default:
		return false
	}
}

// Dial opens a connection, once somebody accepts it. It fails with
// net.ErrClosed once the listener is closed.
func (l *Listener) Dial(ctx context.Context) (net.Conn, error) {
	there, back := newPipe(), newPipe()
	select {
	case l.conns <- &wire{in: there, out: back}:
		return &wire{in: back, out: there}, nil
	case <-l.over:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pipe is one direction of a connection in memory, which takes what is written
// at once.
type pipe struct {
	mu   sync.Mutex
	cond *sync.Cond
	data bytes.Buffer
	over bool
}

// newPipe returns an open pipe.
func newPipe() *pipe {
	p := &pipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// Read waits for data.
func (p *pipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.data.Len() == 0 {
		if p.over {
			return 0, io.EOF
		}
		p.cond.Wait()
	}
	return p.data.Read(b)
}

// Write keeps b for the reader.
func (p *pipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over {
		return 0, net.ErrClosed
	}
	p.cond.Broadcast()
	return p.data.Write(b)
}

// close ends the pipe once what it has is read.
func (p *pipe) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	p.cond.Broadcast()
}

// wire is one side of a connection in memory. Deadlines do nothing there.
type wire struct {
	in, out *pipe
}

func (w *wire) Read(b []byte) (int, error)       { return w.in.Read(b) }
func (w *wire) Write(b []byte) (int, error)      { return w.out.Write(b) }
func (w *wire) Close() error                     { w.in.close(); w.out.close(); return nil }
func (w *wire) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (w *wire) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (w *wire) SetDeadline(time.Time) error      { return nil }
func (w *wire) SetReadDeadline(time.Time) error  { return nil }
func (w *wire) SetWriteDeadline(time.Time) error { return nil }

// Call opens a connection of a class over conn to a replica at 127.0.0.1, with
// the certificates certs, or with none. It closes conn when that fails.
func (p *PKI) Call(ctx context.Context, t testing.TB, conn net.Conn, class controlstore.Class, certs ...tls.Certificate) (*tls.Conn, error) {
	t.Helper()
	tc := tls.Client(conn, &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: p.Peer.Pool(), ServerName: "127.0.0.1", NextProtos: []string{string(class)}, Certificates: certs,
	})
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tc, nil
}
