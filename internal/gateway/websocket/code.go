// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

// Code is a close code (RFC 6455 section 7.4).
type Code uint16

// Close codes the Node itself ends a hop with, and the two that stand for
// what a close frame does not say.
const (
	// CodeNormal ends a session that did what it was for.
	CodeNormal Code = 1000
	// CodeGoingAway is that of a peer that leaves: the Node on a Drain or a
	// retired snapshot, or on the hop whose other side is gone.
	CodeGoingAway Code = 1001
	// CodeProtocol answers a peer that breaks the protocol.
	CodeProtocol Code = 1002
	// CodeNoStatus stands for a close frame without a code. No frame carries
	// it.
	CodeNoStatus Code = 1005
	// CodeLost stands for a connection that ended without a close frame. No
	// frame carries it.
	CodeLost Code = 1006
	// CodeInvalidData answers a text message that is not UTF-8, or a
	// compressed one that does not decompress.
	CodeInvalidData Code = 1007
	// CodeTooLarge answers a message over limits.maxChunkBytes.
	CodeTooLarge Code = 1009
	// CodeInternal ends a session the Node, a Policy or the Upstream failed.
	CodeInternal Code = 1011
	// CodeTryAgain ends the session of a peer that takes nothing in time.
	CodeTryAgain Code = 1013
)

// sendable reports whether a close frame may carry c: a code RFC 6455 section
// 7.4 and the registry it opens define for the wire, or one for libraries and
// applications.
func (c Code) sendable() bool {
	return c >= 1000 && c <= 1003 || c >= 1007 && c <= 1014 || c >= 3000 && c <= 4999
}

// Close is what a close frame says. The zero Close is none: a hop that ends
// with it gets no close frame, since its peer is gone.
type Close struct {
	// Code is the close code, CodeNoStatus for a frame without one.
	Code Code
	// Reason is UTF-8 text for whoever looks into it.
	Reason string
}

const (
	// maxControl is the most payload a control frame has.
	maxControl = 125
	// maxReason is the most a close frame has room for behind its code.
	maxReason = maxControl - 2
)

// payload returns the payload of the close frame that says c, and that of
// CodeInternal in the place of a code no frame may carry, such as one an
// Upstream puts in an envelope (docs/architecture/07-multi-protocol.md
// "Multiplexing").
func (c Close) payload() []byte {
	switch {
	case c.Code == CodeNoStatus:
		return []byte{}
	case !c.Code.sendable():
		c = Close{Code: CodeInternal}
	}
	reason := c.reason()
	b := make([]byte, 2, 2+len(reason))
	binary.BigEndian.PutUint16(b, uint16(c.Code))
	return append(b, reason...)
}

// reason returns the reason as a close frame has it: UTF-8, and one too long for
// the frame cut between two characters.
func (c Close) reason() string {
	return cut(strings.ToValidUTF8(c.Reason, string(utf8.RuneError)), maxReason)
}

// readClose reads p, the payload of a close frame. bad is the code that
// answers one its sender may not send, and 0 for any other.
func readClose(p []byte) (c Close, bad Code) {
	if len(p) == 0 {
		return Close{Code: CodeNoStatus}, 0
	}
	if len(p) == 1 {
		return Close{}, CodeProtocol
	}
	c.Code = Code(binary.BigEndian.Uint16(p))
	switch {
	case !c.Code.sendable():
		return Close{}, CodeProtocol
	case !utf8.Valid(p[2:]):
		return Close{}, CodeInvalidData
	}
	c.Reason = string(p[2:])
	return c, 0
}
