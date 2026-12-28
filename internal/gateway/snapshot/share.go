// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"context"
	"io"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// Sharer has the connections to an Upstream that many requests share, one for
// each of its Endpoints: those that carry the sessions of a Route
// (docs/architecture/07-multi-protocol.md "Multiplexing"). A leg to such an
// Upstream asks for a place on one where another leg opens a connection of its
// own, once for each attempt, with the Endpoint that balancing picked for it.
type Sharer interface {
	// Admit says whether the request may have a place on the connection to the
	// Endpoint e of the Upstream of that name, before the leg asks Join for one. It
	// runs on the goroutine of the leg, which ends with err and without an attempt
	// when there is no place for this request, whatever the connection.
	Admit(ctx context.Context, upstream string, e SharedEndpoint) error
	// Join returns a place on the connection to the Endpoint e of the Upstream
	// of that name, which is the Body of the 101 the leg returns; closing it
	// gives the place back. While there is no connection, one caller gets the
	// dial to open it with in the place's stead, and everybody else waits until
	// that is over, or until ctx ends. err is what the dial somebody waited for
	// failed with, or the cause of ctx.
	Join(ctx context.Context, upstream string, e SharedEndpoint) (place io.ReadCloser, dial SharedDial, err error)
}

// SharedEndpoint is an Endpoint as a Sharer knows it: the same one for as long
// as it stays in its Upstream's set, so two of them compare equal when they are
// one. It counts the sessions on it, for the balancer.
type SharedEndpoint interface {
	// Identity names the Endpoint, as UpstreamResponse.Endpoint does.
	Identity() string
	// Enter counts a session, and Leave ends that.
	Enter()
	Leave()
}

// SharedDial is the opening of a shared connection. The leg that got it sends
// the handshake, as the attempt that it is, and ends it with one call of Open or
// Fail, whatever happens.
type SharedDial interface {
	// Outbound returns the input the handshake is sent with in the place of the
	// request's own: nothing on a shared connection is of the one client that
	// came first, whose identity reaches the Upstream with its session. Its
	// error has the RZ code that the leg ends with.
	Outbound(ctx context.Context) (*Outbound, error)
	// Open makes c the shared connection, which others get their places on, and
	// returns the caller's.
	Open(ctx context.Context, c Switched) (place io.ReadCloser, err error)
	// Fail ends a dial without a connection: with why, which everybody who
	// waits for it gets, or with nil when the caller gave up for a reason of its
	// own, and one of the others dials in its place.
	Fail(why error)
}

// Apart is an exchange of the Node's own beside the one of a request
// (Call.Apart).
type Apart struct {
	// Out is the input of its legs.
	Out *Outbound
	// Held is a stream without messages, for what the caller holds on behalf of
	// more than the one request: its bytes count in the buffer budget until the
	// caller closes it, however long the request takes.
	Held *stream.Stream
	// Done ends the exchange, once, when its last leg is over.
	Done func()
}
