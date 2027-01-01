// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package portlimit bounds what the clients of a port for operators or Nodes
// hold by being many or slow (docs/architecture/03-data-plane.md "Admin
// endpoints", docs/architecture/04-control-plane-and-gitops.md "Port
// limits"). A Listener holds ceilings on the connections, and closes one
// whose client takes nothing of what is sent to it. Limit and Unread bound
// the requests: how long a body may take to arrive, and over HTTP/2, where
// the client's flow control can hold up one answer while its connection goes
// on, how long an answer waits for a client that takes none of it.
//
// What net/http bounds itself stays with the server: ReadHeaderTimeout ends a
// slow handshake and a slow header, IdleTimeout an idle connection, and the
// settings of HTTP2 a client that is silent, never finishes a frame or sends
// more than anybody reads.
package portlimit

import (
	"net/http"
	"time"
)

// Limits (targets).
const (
	// BodyTime is how long the body of a request may take to arrive, from the
	// end of the request's header, unless its operation allows more.
	BodyTime = 10 * time.Second
	// MaxUnread is how much of a body that nothing reads is read past, as
	// much as net/http reads past before it gives a connection up.
	MaxUnread = 256 << 10
	// StallTime is how long a piece of an answer waits for a client that
	// takes none of it.
	StallTime = 30 * time.Second
	// PingAfter is how long an HTTP/2 connection is silent before a ping, and
	// PingTimeout how long the ping waits for its answer. A frame counts once
	// it is whole, so a client that never finishes one ends in this time too.
	PingAfter   = 15 * time.Second
	PingTimeout = 10 * time.Second
	// MaxStreams is how many requests an HTTP/2 connection has at a time.
	MaxStreams = 250
	// MaxFrame is the longest HTTP/2 frame, the least that the protocol
	// allows: net/http sets memory aside for a whole frame as soon as its
	// header is there.
	MaxFrame = 16 << 10
	// MaxAhead is how much an HTTP/2 client may send on a connection before
	// anybody reads it, and MaxAheadStream how much of that for one request.
	MaxAhead       = 256 << 10
	MaxAheadStream = 64 << 10
	// LogInterval is the time between two records of refused connections.
	LogInterval = time.Minute
)

// pieceBytes is how much of an answer one StallTime is for: a client that
// takes this much in the time makes progress.
const pieceBytes = 32 << 10

// HTTP2 returns the HTTP/2 settings of a port. They bound what one connection
// holds, and end it once its client is silent or never finishes a frame.
func HTTP2() *http.HTTP2Config {
	return &http.HTTP2Config{
		MaxConcurrentStreams: MaxStreams, MaxReadFrameSize: MaxFrame,
		MaxReceiveBufferPerConnection: MaxAhead, MaxReceiveBufferPerStream: MaxAheadStream,
		SendPingTimeout: PingAfter, PingTimeout: PingTimeout,
	}
}

// past is a deadline that is over: it ends what waits for the client at once.
func past() time.Time { return time.Unix(1, 0) }
