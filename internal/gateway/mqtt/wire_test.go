// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"
)

// errReset is what an end gets when the other one dropped the connection with something of it
// unread, as the system does.
var errReset = errors.New("connection reset by peer")

// end is one end of a connection in memory that behaves as one over TCP: each end holds what came
// until it is read, the sending side closes alone, and closing an end with something unread loses
// what the other end has not read yet.
type end struct {
	// mu and moved are those of both ends. moved tells of every change.
	mu    *sync.Mutex
	moved *sync.Cond
	other *end
	addr  net.Addr

	// in is what came and was not read, room bytes at most.
	in   []byte
	room int
	// eof says that nothing more comes, and reset that the connection was dropped.
	eof, reset bool
	// shut says that this end sends nothing more.
	shut bool
	// closes counts the calls of Close.
	closes int
	// readBy and writeBy are the deadlines.
	readBy, writeBy time.Time
	// reads is how many bytes were read.
	reads int
}

// wire returns the two ends of a connection, which hold as many bytes that they have not read as
// toServer and toDevice say.
func wire(toServer, toDevice int) (server, device *end) {
	mu := new(sync.Mutex)
	moved := sync.NewCond(mu)
	server = &end{mu: mu, moved: moved, room: toServer, addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 1883}}
	device = &end{mu: mu, moved: moved, room: toDevice, addr: &net.TCPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 50123}}
	server.other, device.other = device, server
	return server, device
}

// over reports whether a deadline has passed.
func over(by time.Time) bool { return !by.IsZero() && !time.Now().Before(by) }

// Read implements net.Conn.
func (e *end) Read(b []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for {
		switch {
		case e.closes > 0:
			return 0, net.ErrClosed
		case over(e.readBy):
			return 0, os.ErrDeadlineExceeded
		case e.reset:
			return 0, errReset
		case len(e.in) > 0 || len(b) == 0:
			n := copy(b, e.in)
			e.in = e.in[n:]
			e.reads += n
			e.moved.Broadcast()
			return n, nil
		case e.eof:
			return 0, io.EOF
		}
		e.moved.Wait()
	}
}

// Write implements net.Conn.
func (e *end) Write(b []byte) (n int, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for len(b) > 0 {
		switch {
		case e.closes > 0, e.shut:
			return n, net.ErrClosed
		case over(e.writeBy):
			return n, os.ErrDeadlineExceeded
		case e.reset:
			return n, errReset
		case e.other.closes > 0:
			e.drop()
			return n, errReset
		}
		if free := e.other.room - len(e.other.in); free > 0 {
			k := min(free, len(b))
			e.other.in = append(e.other.in, b[:k]...)
			b, n = b[k:], n+k
			e.moved.Broadcast()
			continue
		}
		e.moved.Wait()
	}
	return n, nil
}

// drop has this end lose the connection.
func (e *end) drop() {
	e.reset, e.in = true, nil
	e.moved.Broadcast()
}

// lose has both ends lose the connection, as when the network resets it.
func (e *end) lose() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.drop()
	e.other.drop()
}

// full has this end take no more bytes, and roomier has it take n from now on.
func (e *end) full() { e.roomier(0) }

func (e *end) roomier(n int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.room = len(e.in) + n
	e.moved.Broadcast()
}

// CloseWrite has the other end read the end of the connection.
func (e *end) CloseWrite() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closes > 0 {
		return net.ErrClosed
	}
	e.shut, e.other.eof = true, true
	e.moved.Broadcast()
	return nil
}

// Close implements net.Conn.
func (e *end) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closes++
	if e.closes > 1 {
		return net.ErrClosed
	}
	e.other.eof = true
	if len(e.in) > 0 {
		e.other.drop()
	}
	e.moved.Broadcast()
	return nil
}

func (e *end) LocalAddr() net.Addr  { return e.addr }
func (e *end) RemoteAddr() net.Addr { return e.other.addr }

// SetDeadline implements net.Conn.
func (e *end) SetDeadline(t time.Time) error {
	return errors.Join(e.SetReadDeadline(t), e.SetWriteDeadline(t))
}

// SetReadDeadline implements net.Conn.
func (e *end) SetReadDeadline(t time.Time) error { return e.deadline(&e.readBy, t) }

// SetWriteDeadline implements net.Conn.
func (e *end) SetWriteDeadline(t time.Time) error { return e.deadline(&e.writeBy, t) }

// deadline sets one of the deadlines.
func (e *end) deadline(by *time.Time, t time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	*by = t
	if d := time.Until(t); !t.IsZero() && d > 0 {
		time.AfterFunc(d, func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.moved.Broadcast()
		})
	}
	e.moved.Broadcast()
	return nil
}

// take returns what came and was not read, without waiting for any, and how the connection ended if
// it did: io.EOF behind all that was sent.
func (e *end) take() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := string(e.in)
	e.in = nil
	e.moved.Broadcast()
	switch {
	case e.reset:
		return s, errReset
	case e.eof:
		return s, io.EOF
	default:
		return s, nil
	}
}

// waiting returns how many bytes came that were not read, and how many were.
func (e *end) waiting() (unread, read int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.in), e.reads
}

// TestWire: the connection of these tests loses and keeps what one over TCP does.
func TestWire(t *testing.T) {
	t.Run("closed with something unread", func(t *testing.T) {
		server, device := wire(64, 64)
		_, _ = device.Write([]byte("unread"))
		_, _ = server.Write([]byte("lost"))
		_ = server.Close()
		if s, err := device.take(); s != "" || !errors.Is(err, errReset) {
			t.Errorf("got %q, %v", s, err)
		}
	})
	t.Run("closed with all read", func(t *testing.T) {
		server, device := wire(64, 64)
		_, _ = server.Write([]byte("kept"))
		_ = server.Close()
		if s, err := device.take(); s != "kept" || !errors.Is(err, io.EOF) {
			t.Errorf("got %q, %v", s, err)
		}
		if _, err := device.Write([]byte("late")); !errors.Is(err, errReset) {
			t.Errorf("a write to a closed end: %v", err)
		}
	})
}
