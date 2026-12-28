// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || freebsd || linux

package h3

import (
	"errors"
	"os"
	"syscall"
)

// SyscallConn returns the raw connection through which quic-go reads the
// socket, in batches, on the platforms of this file.
func (s *udpSocket) SyscallConn() (syscall.RawConn, error) {
	rc, err := s.UDPConn.SyscallConn()
	if err != nil {
		return nil, err
	}
	return &rawSocket{RawConn: rc, s: s}, nil
}

// rawSocket looks at what the socket holds before each batch quic-go reads.
// A connected socket reports the ICMP errors its datagrams met, once, on the
// next call. One of them is no failure: that a datagram was larger than the
// path takes is what quic-go's path MTU discovery provokes, yet quic-go
// expects it on writes alone and takes it for a dead socket on a read.
type rawSocket struct {
	syscall.RawConn
	s *udpSocket
}

// Read implements syscall.RawConn.
func (c *rawSocket) Read(f func(fd uintptr) (done bool)) error {
	var failure error
	err := c.RawConn.Read(func(fd uintptr) bool {
		err := look(func() error {
			_, _, err := syscall.Recvfrom(int(fd), nil, syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
			return err
		})
		switch {
		case err == nil:
			c.s.mark()
			return f(fd)
		case errors.Is(err, syscall.EAGAIN):
			return false
		default:
			failure = os.NewSyscallError("recvfrom", err)
			return true
		}
	})
	if failure != nil {
		return failure
	}
	return err
}

// look calls peek, which looks for a datagram without taking it, until it
// returns something other than an interruption or a path MTU report.
func look(peek func() error) error {
	for {
		if err := peek(); !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EMSGSIZE) {
			return err
		}
	}
}
