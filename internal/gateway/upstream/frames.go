// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"cmp"
	"crypto/tls"
	"net"
)

// maxFrame is the longest frame that the Node sends to an HTTP/2 server. Most
// servers take longer ones, and net/http reads the body of each request into a
// buffer as long as a frame may be, up to 512 KiB, which it holds until the body
// has ended, however slowly that comes. A request in flight has 32 KiB for what
// it copies in each direction (docs/architecture/03-data-plane.md "Bounded
// resources").
const maxFrame = 32 << 10

const (
	// frameHeader is the length of the header of an HTTP/2 frame, and
	// frameSettings the type of a SETTINGS frame (RFC 9113 sections 4.1 and
	// 6.5).
	frameHeader   = 9
	frameSettings = 4
	// settingName and settingBytes are how much of an entry of a SETTINGS
	// frame its name takes, and all of it, the value being the rest.
	// settingMaxFrame is the name of SETTINGS_MAX_FRAME_SIZE (RFC 9113
	// sections 6.5.1 and 6.5.2).
	settingName, settingBytes = 2, 6
	settingMaxFrame           = 5
)

// shortFrames is a connection on which every HTTP/2 server takes frames of at
// most maxFrame: it lowers what a server says of the frames it takes, which
// net/http has no setting for, and leaves everything else as it is. One
// goroutine reads from it at a time.
type shortFrames struct {
	net.Conn
	// head has the first n bytes of the header of the frame that is coming, and
	// left is how much of its payload is still to come.
	head    [frameHeader]byte
	n, left int
	// at is how much of an entry of a SETTINGS frame is there, name its name,
	// and than how its value so far compares with maxFrame.
	at   int
	name uint16
	than int
}

// secureFrames is shortFrames over TLS. net/http asks a connection that it did
// not make itself what the handshake agreed on.
type secureFrames struct {
	shortFrames
	tls *tls.Conn
}

// newSecureFrames returns the connection c, on which the server agreed on
// HTTP/2.
func newSecureFrames(c *tls.Conn) *secureFrames {
	return &secureFrames{shortFrames: shortFrames{Conn: c}, tls: c}
}

// ConnectionState returns what the handshake agreed on.
func (c *secureFrames) ConnectionState() tls.ConnectionState { return c.tls.ConnectionState() }

// Read reads what the server sends.
func (c *shortFrames) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.pass(p[:n])
	return n, err
}

// pass goes over the next bytes that the server sent.
func (c *shortFrames) pass(p []byte) {
	for len(p) > 0 {
		if c.n < frameHeader {
			k := copy(c.head[c.n:], p)
			p = p[k:]
			if c.n += k; c.n < frameHeader {
				return
			}
			c.left, c.at = int(c.head[0])<<16|int(c.head[1])<<8|int(c.head[2]), 0
		}
		k := min(c.left, len(p))
		if c.head[3] == frameSettings {
			for i := range k {
				p[i] = c.setting(p[i])
			}
		}
		p = p[k:]
		if c.left -= k; c.left == 0 {
			c.n = 0
		}
	}
}

// setting returns what goes on in place of the next byte of a SETTINGS frame.
// The highest byte of a value comes first, so the lower one of two is known as
// soon as they differ, and up to there they are the same.
func (c *shortFrames) setting(b byte) byte {
	at := c.at
	c.at = (at + 1) % settingBytes
	switch {
	case at < settingName:
		c.name, c.than = c.name<<8|uint16(b), 0
		return b
	case c.name != settingMaxFrame:
		return b
	}
	most := [...]byte{0, maxFrame >> 16, maxFrame >> 8 & 0xff, maxFrame & 0xff}[at-settingName]
	if c.than == 0 {
		c.than = cmp.Compare(b, most)
		if at == settingName && b > 0 {
			// A length of a frame has three bytes. What has more is an error of
			// the server, which net/http finds.
			c.than = -1
		}
	}
	if c.than > 0 {
		return most
	}
	return b
}
