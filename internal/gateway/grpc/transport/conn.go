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
// way, for the number of streams the server allows, and grpc-go's, for the messages
// that it lets the server send, and tells when grpc-go, or whoever else, closed it.
type conn struct {
	net.Conn
	frames frames
	// closed is closed with the connection, and lost called.
	closed chan struct{}
	lost   func()
	once   sync.Once
	// taken is set once grpc-go got the connection: it never gets another.
	taken atomic.Bool

	// mu guards calls, the calls of the open streams by the number of the stream, and
	// next, the number of the next one.
	mu    sync.Mutex
	calls map[uint32]*call
	next  uint32
	// waits are the goroutines that wait for the memory of a message.
	waits sync.WaitGroup

	// begun is the number of the last stream of which a byte went to the connection.
	// The streams go there in the order of their numbers.
	begun atomic.Uint32

	// writing is held by whoever writes to the connection, and guards out.
	writing sync.Mutex
	out     outgoingFrames
}

// newConn wraps c. raised is called when the server allows more streams than
// before, on the goroutine that reads the connection, and lost once when the
// connection is closed, on the one that closes it.
func newConn(c net.Conn, raised, lost func()) *conn {
	out := &conn{Conn: c, closed: make(chan struct{}), lost: lost, calls: map[uint32]*call{}, next: 1}
	out.frames.raised = raised
	out.frames.limit.Store(unstatedStreams)
	out.out.left = len(preface)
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

// join notes that c has the stream that grpc-go opened just now, for a caller that
// keeps every other call from opening one meanwhile. grpc-go does not say which stream a
// call has, but it numbers them one after the other: 1, 3, 5 and so on (RFC 9113
// section 5.1.1).
func (c *conn) join(of *call) {
	c.mu.Lock()
	defer c.mu.Unlock()
	of.number = c.next
	c.next += 2
	c.calls[of.number] = of
}

// forget notes that the call with a stream is over.
func (c *conn) forget(stream uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.calls, stream)
}

// let reports whether a frame of grpc-go may go out that opens the window of a stream
// by size bytes. By more than the whole window it does so for a message of that length,
// as soon as the call reads the prefix. The server then sends all of it, whether anybody
// has room for it or not, so the frame goes out once the message has its memory.
func (c *conn) let(stream, size uint32) bool {
	if size <= streamWindow {
		return true
	}
	c.mu.Lock()
	of := c.calls[stream]
	c.mu.Unlock()
	return of == nil || of.admit(int64(size), func() { c.open(stream, size) })
}

// open opens the window of a stream by size bytes. A connection that is gone is for
// grpc-go to find, which reads from it.
func (c *conn) open(stream, size uint32) {
	c.writing.Lock()
	defer c.writing.Unlock()
	c.out.late = appendWindowUpdate(c.out.late, stream, size)
	_ = c.writeLate()
}

// writeLate writes the frames that open is about, unless grpc-go is in the middle of a
// frame of its own, whose rest it writes next.
func (c *conn) writeLate() error {
	if len(c.out.late) == 0 || c.out.left > 0 || c.out.have > 0 {
		return nil
	}
	_, err := c.Conn.Write(c.out.late)
	c.out.late = nil
	return err
}

// Write writes frames of grpc-go to the connection, but for those that let holds back.
func (c *conn) Write(b []byte) (int, error) {
	c.writing.Lock()
	defer c.writing.Unlock()
	o := &c.out
	// What is before done went out or is held back. early is how much of the current
	// frame came with the last write, which waits in o.head for the rest of it.
	done, early := 0, o.have
	for at := 0; at < len(b); {
		if o.left > 0 {
			n := min(o.left, len(b)-at)
			o.left -= n
			at += n
			continue
		}
		at += o.fill(b[at:])
		if !o.whole() {
			break
		}
		from := at - o.have
		if o.head[3] == typeHeaders {
			c.begun.Store(o.stream())
		}
		if stream, size, ok := o.window(); ok && !c.let(stream, size) {
			if from > done {
				if _, err := c.Conn.Write(b[done:from]); err != nil {
					return done, err
				}
			}
			done, early = at, 0
		}
		if early > 0 {
			if _, err := c.Conn.Write(o.head[:early]); err != nil {
				return 0, err
			}
			early = 0
		}
		o.have = 0
	}
	// A frame whose kind is not known yet waits for the rest of it.
	if end := len(b) - (o.have - early); end > done {
		if n, err := c.Conn.Write(b[done:end]); err != nil {
			return done + n, err
		}
	}
	return len(b), c.writeLate()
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

// Parts of an HTTP/2 frame (RFC 9113 sections 4.1, 6.2, 6.5 and 6.9).
const (
	frameHeader          = 9
	settingSize          = 6
	typeHeaders          = 1
	typeSettings         = 4
	maxConcurrentStreams = 3
	windowSize           = 4
	typeWindowUpdate     = 8
)

// preface is what a client sends before its first frame (RFC 9113 section 3.4).
const preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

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

// outgoingFrames follows the frames that grpc-go sends.
type outgoingFrames struct {
	// head holds the first have bytes of the current frame: its header and, in one that
	// opens a window, the size of that.
	head [frameHeader + windowSize]byte
	have int
	// left is what is left of its payload, or of the preface.
	left int
	// late holds frames that were held back and may go out now.
	late []byte
}

// length returns the length of the payload of the current frame, whose header is in
// head.
func (o *outgoingFrames) length() int {
	return int(o.head[0])<<16 | int(o.head[1])<<8 | int(o.head[2])
}

// stream returns the stream of the current frame, 0 for the whole connection.
func (o *outgoingFrames) stream() uint32 { return binary.BigEndian.Uint32(o.head[5:]) }

// opens reports whether the current frame opens a window.
func (o *outgoingFrames) opens() bool {
	return o.head[3] == typeWindowUpdate && o.length() == windowSize
}

// fill moves the first bytes of b into head, as many as it takes of the current frame,
// and returns how many.
func (o *outgoingFrames) fill(b []byte) int {
	n := copy(o.head[o.have:max(o.have, frameHeader)], b)
	if o.have += n; o.have >= frameHeader && o.opens() {
		more := copy(o.head[o.have:], b[n:])
		o.have += more
		n += more
	}
	return n
}

// whole reports whether head has what it takes of the current frame.
func (o *outgoingFrames) whole() bool {
	if o.have < frameHeader || o.opens() && o.have < len(o.head) {
		return false
	}
	o.left = o.length() + frameHeader - o.have
	return true
}

// window returns the stream whose window the current frame opens, and by how much. ok
// is false for any other frame, and for one about the whole connection.
func (o *outgoingFrames) window() (stream, size uint32, ok bool) {
	if !o.opens() {
		return 0, 0, false
	}
	stream = o.stream()
	return stream, binary.BigEndian.Uint32(o.head[frameHeader:]), stream != 0
}

// appendWindowUpdate appends a frame that opens the window of stream by size bytes.
func appendWindowUpdate(b []byte, stream, size uint32) []byte {
	b = append(b, 0, 0, windowSize, typeWindowUpdate, 0)
	b = binary.BigEndian.AppendUint32(b, stream)
	return binary.BigEndian.AppendUint32(b, size)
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
