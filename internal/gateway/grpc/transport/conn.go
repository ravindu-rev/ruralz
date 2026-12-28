// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc/credentials"
)

// errClosed is why a connection that closed serves nothing any more.
var errClosed = errors.New("transport: the connection closed")

// conn is a connection as grpc-go gets it. It reads the server's frames on the
// way, for the number of streams the server allows, and tells when grpc-go, or
// whoever else, closed it.
type conn struct {
	net.Conn
	frames frames
	// closed is closed with the connection, and lost called.
	closed chan struct{}
	lost   func()
	once   sync.Once
	// taken is set once grpc-go got the connection: it never gets another.
	taken atomic.Bool
}

// newConn wraps c. raised is called when the server allows more streams than
// before, on the goroutine that reads the connection, and lost once when the
// connection is closed, on the one that closes it.
func newConn(c net.Conn, raised, lost func()) *conn {
	out := &conn{Conn: c, closed: make(chan struct{}), lost: lost}
	out.frames.raised = raised
	out.frames.limit.Store(unstatedStreams)
	return out
}

// Read reads the connection and what the server says about its streams.
func (c *conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.frames.scan(b[:n])
	return n, err
}

// Close closes the connection.
func (c *conn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		close(c.closed)
		c.lost()
	})
	return err
}

// Limits of a connection's streams.
const (
	// assumedStreams is how many calls wait for one connection that is being
	// opened, whose server has not said how many it allows. RFC 9113 section
	// 6.5.2 asks a server to allow at least 100.
	assumedStreams = 100
	// unstatedStreams is how many calls share a connection whose server names
	// no limit, as net/http's HTTP/2 has it.
	unstatedStreams = 1000
)

// Parts of an HTTP/2 frame (RFC 9113 sections 4.1 and 6.5).
const (
	frameHeader          = 9
	settingSize          = 6
	typeSettings         = 4
	maxConcurrentStreams = 3
)

// frames follows the frames a server sends for the one setting that says how
// many streams the connection may have at once. It looks at nothing else: a
// frame that breaks the protocol ends the connection in grpc-go, which reads
// the same bytes.
type frames struct {
	// buf holds the first have bytes of a frame's header or of a setting.
	buf  [frameHeader]byte
	have int
	// left is what is left of the payload of the frame, a list of settings when
	// settings is set.
	left     int
	settings bool
	limit    atomic.Uint32
	raised   func()
}

// scan reads on in b.
func (f *frames) scan(b []byte) {
	for len(b) > 0 {
		switch {
		case f.left == 0:
			b = f.fill(b, frameHeader)
			if f.have == frameHeader {
				f.have = 0
				f.left = int(f.buf[0])<<16 | int(f.buf[1])<<8 | int(f.buf[2])
				f.settings = f.buf[3] == typeSettings
			}
		case f.settings:
			had := len(b)
			b = f.fill(b, min(settingSize, f.have+f.left))
			f.left -= had - len(b)
			if f.have == settingSize {
				f.setting()
			}
			if f.have == settingSize || f.left == 0 {
				f.have = 0
			}
		default:
			n := min(len(b), f.left)
			f.left -= n
			b = b[n:]
		}
	}
}

// fill moves bytes of b into buf until it holds size, and returns the rest.
func (f *frames) fill(b []byte, size int) []byte {
	n := copy(f.buf[f.have:size], b)
	f.have += n
	return b[n:]
}

// setting reads the setting in buf.
func (f *frames) setting() {
	if binary.BigEndian.Uint16(f.buf[:]) != maxConcurrentStreams {
		return
	}
	limit := binary.BigEndian.Uint32(f.buf[2:])
	if f.limit.Swap(limit) < limit && f.raised != nil {
		f.raised()
	}
}

// secured tells grpc-go that the pool's dialer ran the handshake of a
// connection already, if there is one, so that grpc-go runs none.
type secured struct{ tls bool }

var _ credentials.TransportCredentials = secured{}

// ClientHandshake returns the connection as it is.
func (s secured) ClientHandshake(_ context.Context, _ string, c net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return c, s.authInfo(), nil
}

// ServerHandshake fails: the pool only opens connections.
func (secured) ServerHandshake(net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("transport: the credentials of a client take no connection")
}

// Info names the protocol, from which grpc-go takes the scheme of the calls.
func (s secured) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: s.protocol()}
}

// Clone returns s.
func (s secured) Clone() credentials.TransportCredentials { return s }

// OverrideServerName fails: the dialer verifies the server.
func (secured) OverrideServerName(string) error {
	return errors.New("transport: the server name is the dialer's")
}

// protocol is the name grpc-go knows the connection's security by.
func (s secured) protocol() string {
	if s.tls {
		return "tls"
	}
	return "insecure"
}

// authInfo describes the connection to grpc-go.
func (s secured) authInfo() credentials.AuthInfo {
	level := credentials.NoSecurity
	if s.tls {
		level = credentials.PrivacyAndIntegrity
	}
	return authInfo{CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: level}, typ: s.protocol()}
}

// authInfo is the credentials.AuthInfo of a connection.
type authInfo struct {
	credentials.CommonAuthInfo
	typ string
}

var _ credentials.AuthorityValidator = authInfo{}

// AuthType returns the protocol.
func (a authInfo) AuthType() string { return a.typ }

// ValidateAuthority admits every authority: like the Host of a request to an
// http Upstream it names the Endpoint, and the dialer verified the server.
func (authInfo) ValidateAuthority(string) error { return nil }

// PrefaceError is a server that took the connection and then spoke no HTTP/2:
// nothing of a call was sent to it.
type PrefaceError struct{ err error }

func (e *PrefaceError) Error() string { return fmt.Sprintf("transport: HTTP/2 preface: %v", e.err) }
func (e *PrefaceError) Unwrap() error { return e.err }
