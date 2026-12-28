// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"net"
	"sync"
)

// socket is the UDP socket of one connection as quic-go drives it. The socket
// is connected to one address of the Endpoint, so the kernel hands it nothing
// from elsewhere and reports a port nobody listens on, and it refuses a write
// that names an address, as every write of quic-go does.
type socket interface {
	net.PacketConn
	// answered is closed once the server's first datagram was read.
	answered() <-chan struct{}
}

// newSocket returns the socket quic-go drives over c.
func newSocket(c net.Conn) socket {
	if u, ok := c.(*net.UDPConn); ok {
		return &udpSocket{UDPConn: u, answer: newAnswer()}
	}
	return &connSocket{Conn: c, answer: newAnswer()}
}

// answer records that the server answered.
type answer struct {
	once sync.Once
	ch   chan struct{}
}

func newAnswer() *answer { return &answer{ch: make(chan struct{})} }

func (a *answer) answered() <-chan struct{} { return a.ch }

// mark records the answer; it does nothing after the first time.
func (a *answer) mark() { a.once.Do(func() { close(a.ch) }) }

// udpSocket is a kernel socket. It keeps the methods by which quic-go
// recognizes one: with them quic-go reads and writes in batches, sets the
// Don't Fragment bit and reads the ECN bits where the platform allows it.
type udpSocket struct {
	*net.UDPConn
	*answer
}

// ReadFrom implements net.PacketConn, for the platforms on which quic-go
// reads one datagram at a time.
func (s *udpSocket) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := s.UDPConn.ReadFrom(b)
	if err == nil {
		s.mark()
	}
	return n, addr, err
}

// WriteTo implements net.PacketConn: it writes to the connected address.
func (s *udpSocket) WriteTo(b []byte, _ net.Addr) (int, error) { return s.Write(b) }

// WriteMsgUDP writes to the connected address, with the control data that
// carries quic-go's segment size and ECN bits.
func (s *udpSocket) WriteMsgUDP(b, oob []byte, _ *net.UDPAddr) (n, oobn int, err error) {
	return s.UDPConn.WriteMsgUDP(b, oob, nil)
}

// connSocket is any other packet-oriented net.Conn.
type connSocket struct {
	net.Conn
	*answer
}

// ReadFrom implements net.PacketConn.
func (s *connSocket) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := s.Read(b)
	if err == nil {
		s.mark()
	}
	return n, s.RemoteAddr(), err
}

// WriteTo implements net.PacketConn: it writes to the connected address.
func (s *connSocket) WriteTo(b []byte, _ net.Addr) (int, error) { return s.Write(b) }
