// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wiretest

import (
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// wide returns both ends of a connection in memory that takes what nobody reads yet, as one
// over TCP does and that of net.Pipe does not. What one side wrote before it closed, the other
// one still reads.
func wide() (net.Conn, net.Conn) {
	l := &line{changed: make(chan struct{})}
	a, b := &end{line: l}, &end{line: l}
	a.peer, b.peer = b, a
	return a, b
}

// line is what both ends have in common.
type line struct {
	mu sync.Mutex
	// changed is closed at each change of an end.
	changed chan struct{}
}

func (l *line) change(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
	close(l.changed)
	l.changed = make(chan struct{})
}

// end is one end. The mu of the line guards what is below peer.
type end struct {
	line *line
	peer *end

	// arrived is what the peer wrote and nobody has read.
	arrived []byte
	closed  bool
	// until is the deadline of reads, zero for none.
	until time.Time
}

// Read implements net.Conn.
func (e *end) Read(p []byte) (int, error) {
	for {
		n, changed, wait, err := e.read(p)
		if n > 0 || err != nil {
			return n, err
		}
		if wait == 0 {
			<-changed
			continue
		}
		late := time.NewTimer(wait)
		select {
		case <-changed:
		case <-late.C:
		}
		late.Stop()
	}
}

// read is Read where there is something to return. Else the caller waits for changed, and no
// longer than wait if that is not 0.
func (e *end) read(p []byte) (n int, changed <-chan struct{}, wait time.Duration, err error) {
	e.line.mu.Lock()
	defer e.line.mu.Unlock()
	if !e.until.IsZero() {
		if wait = time.Until(e.until); wait <= 0 {
			return 0, nil, 0, os.ErrDeadlineExceeded
		}
	}
	switch {
	case e.closed:
		return 0, nil, 0, net.ErrClosed
	case len(e.arrived) > 0:
		n = copy(p, e.arrived)
		e.arrived = e.arrived[n:]
		return n, nil, 0, nil
	case e.peer.closed:
		return 0, nil, 0, io.EOF
	}
	return 0, e.line.changed, wait, nil
}

// Write implements net.Conn. It waits for nobody.
func (e *end) Write(p []byte) (n int, err error) {
	e.line.change(func() {
		if e.closed || e.peer.closed {
			err = net.ErrClosed
			return
		}
		n = len(p)
		e.peer.arrived = append(e.peer.arrived, p...)
	})
	return n, err
}

// Close implements net.Conn.
func (e *end) Close() error {
	e.line.change(func() { e.closed = true })
	return nil
}

// SetReadDeadline implements net.Conn.
func (e *end) SetReadDeadline(t time.Time) error {
	e.line.change(func() { e.until = t })
	return nil
}

// SetWriteDeadline implements net.Conn: no write waits.
func (*end) SetWriteDeadline(time.Time) error { return nil }

// SetDeadline implements net.Conn.
func (e *end) SetDeadline(t time.Time) error { return e.SetReadDeadline(t) }

// LocalAddr implements net.Conn.
func (*end) LocalAddr() net.Addr { return memory{} }

// RemoteAddr implements net.Conn.
func (*end) RemoteAddr() net.Addr { return memory{} }

// memory is the address of both ends.
type memory struct{}

func (memory) Network() string { return "memory" }
func (memory) String() string  { return "memory" }
