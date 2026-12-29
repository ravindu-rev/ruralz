// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package h3 serves HTTP/3 for the Gateway's listeners. It is the internal
// interface that quic-go stands behind on the client side
// (docs/adr/0009-http-stack-net-http-quic-go.md): no quic-go type appears in
// what it exports, so an API break of a quic-go minor stays in this package.
//
// # Endpoint
//
// An [Endpoint] takes QUIC connections from one UDP socket, which stays the
// caller's. It sets every bound of docs/architecture/03-data-plane.md
// "Bounded resources" that quic-go enforces: [MaxStreams] requests and
// [MaxUniStreams] unidirectional streams at once, [MaxConnWindow] of unread
// request data per connection and [MaxStreamWindow] per stream, the
// handshake's time and the idle time. It counts what this data takes in
// memory from the events that quic-go records for a tracer (unread). 0-RTT is
// off, so no request is ever replayed, and so are HTTP datagrams.
// [Config.Admit] sees each connection before its handshake starts and may
// refuse it.
//
// # Server
//
// A [Server] is one server shard of a listener. [Server.Serve] runs one
// connection to its end. It closes a connection that has carried no request
// for Options.IdleTimeout, and one whose unread request data takes more than
// [MaxUnreadMemory], which it logs. [Server.Shutdown] sends GOAWAY on every
// connection, after which a connection closes once it runs no request, and
// [Server.Close] closes them all at once.
//
// The memory of a connection is free as it ends, even while something still
// has one of its requests: net/http completes a dial to an Upstream, for later
// requests, after the request that began it ended.
//
// # Requests
//
// The handler of an HTTP/3 request sees what it sees of an HTTP/2 one from
// net/http, so the request path has no HTTP/3 case of its own
// (docs/architecture/07-multi-protocol.md "HTTP intermediary behavior").
// quic-go parses the request and encodes the response's header section; this
// package holds what differs from net/http:
//
//   - A request without Content-Length has unknown length until its stream
//     ends, so the Server looks for the end of the stream before it calls the
//     handler (exchange.settle).
//   - 100 Continue goes out when the handler first reads the body of a
//     request that expects it.
//   - The last of a declared length reaches the handler once the stream ended
//     behind it, so a request with more content than it declares, which is
//     malformed, never looks whole to an Upstream.
//   - The handler has its own response header map, so an informational
//     response sends only the fields it held, and a trailer announced in
//     Trailer or set under http.TrailerPrefix follows the body.
//   - A Flush and the end of a response wait until the client gave credit for
//     all that was written, for at most the write deadline, however little it
//     is (writer.awaitClient).
//   - A response that could not be written whole, its trailers included,
//     resets the stream: a client never takes a cut response as complete.
//   - At most [MaxStreams] handlers run per connection. A client may open a
//     new stream once both halves of an old one ended, which a handler can
//     outlive, so the limit on open streams alone does not bound them.
//   - What came of a request and nobody read is dropped once its handler
//     returned, before the client has the whole response.
//
// http.ErrAbortHandler and any other panic of the handler reset both
// directions of the stream with H3_INTERNAL_ERROR, or H3_MESSAGE_ERROR for a
// request whose content did not match its Content-Length.
package h3
