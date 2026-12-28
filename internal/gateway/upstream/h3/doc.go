// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package h3 sends requests to Upstreams over HTTP/3. It is the internal
// interface that quic-go stands behind on the Upstream side
// (docs/adr/0009-http-stack-net-http-quic-go.md): no quic-go type appears in
// what it exports, so an API break of a quic-go minor stays in this package.
//
// # Connections
//
// [Dial] opens a [Conn] over one connected UDP socket. A QUIC handshake is
// dial and TLS handshake in one (docs/architecture/07-multi-protocol.md
// "Upstream HTTP versions"): a server that stays silent fails the dial, and
// one that answered and does not finish the handshake in time fails it with a
// [HandshakeError]. No request goes out in 0-RTT data. An open connection
// pings a server that fell silent and closes when the ping goes unanswered,
// failing its requests with [ErrSilent].
//
// # Pools
//
// A [Pool] is the http.RoundTripper of one Endpoint and does for HTTP/3 what
// net/http's Transport does for HTTP/2: requests share a connection, one that
// has no stream left for a request makes the pool open another, and an unused
// one closes after a while. quic-go's own Transport is no replacement. It
// keeps one connection per host, on which a request waits for a stream as long
// as its context lasts, and it dials through a socket of its own choosing.
//
// # Requests
//
// quic-go's client has gaps the request path must not see, and an exchange
// fills them:
//
//   - The end of a request's context resets its stream only while the request
//     runs, so an attempt's deadline that ends with the response never cuts
//     one that is complete.
//   - A failure of the request's body fails the request, with that failure as
//     its error, instead of leaving it to wait for a response.
//   - A response that ends before its request ends the request's body, as
//     net/http does it over HTTP/2.
//   - Every method reaches the server as it is. quic-go reads GET_0RTT and
//     HEAD_0RTT as a wish to use 0-RTT data and sends GET and HEAD instead,
//     which would let a client pass a Policy under another method.
package h3
