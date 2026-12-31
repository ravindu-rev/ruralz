// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package transport sends calls to grpc Upstreams. It is the one place on the
// request path where grpc-go is used as a client: no type of it appears in what
// the package exports, so the Upstream layer runs a call through the same
// attempts, balancing and Policies as a request to an http Upstream
// (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").
//
// # Calls as requests
//
// A [Pool] is the http.RoundTripper of one Endpoint. The path of a request is
// the procedure, its header the metadata, and its context carries a [Call].
// The body decides the shape:
//
//   - An [Uplink] is the client's side of a streamed call. RoundTrip opens the
//     stream, hands the uplink a [Sender] and returns with the response
//     headers. The body of the response is then the server's messages, each
//     behind the five bytes gRPC puts before one.
//   - Any other body is the one message of a unary call. RoundTrip returns once
//     the call is over, so the caller knows how it ended before it accepts the
//     response, whose body is the one message of the server.
//
// The status of a call travels in the fields that package field names: in the
// trailer, once the body ended, when there was a message or response headers
// went out first, and otherwise in the header of a response without a body,
// whose HTTP status is the one of the code. A status is always the server's own.
// Whatever keeps a server from giving one is an error of RoundTrip or of the
// body.
//
// A message goes out as it is. A server may compress its messages with gzip, the one
// coding a call offers it. The reply of a unary call is decompressed on its way into
// the body of the response. The messages of a streamed call stand in theirs as the
// server sent them, with the flag of gRPC that tells which are compressed, so whoever
// reads them decompresses them into memory of its own.
//
// The header section on the wire is not the one of the request: metadata holds less
// than HTTP lets a field, and grpc-go writes some fields itself. [AsSent] returns the
// request as its server gets it, for a Policy that signs it.
//
// # Memory
//
// The window of a stream lets its server send 64 KiB that nobody asked for. For a
// message that is longer grpc-go opens the window by the length of the message as soon
// as the call reads its first bytes, whether there is room for it or not. The
// connection holds the frame back that does so until the [Memory] of the call has the
// bytes, and the rest of the message stays with the server meanwhile: the message of a
// streamed call waits for them, and one that cannot have them ends the call. A message
// that arrives compressed is decompressed into memory that is reserved piece by piece.
// All of it goes back as the body of the response is read.
//
// # Goodbyes
//
// grpc-go resets a call when its owner lets go of it, and a server may drop what it has
// not read by then. So an owner that ends a call behind a message of the client gives the
// server a [Goodbye] with that message ([Sender.Last]): the connection holds the reset
// back until the server has ended the call, for a few seconds at most, and the call keeps
// its place on the connection until then.
//
// # Connections
//
// grpc-go would resolve names, balance, retry, back off and dial as it sees
// fit. Here the Upstream layer does all of that, so each grpc.ClientConn is
// given one open connection, uses it as long as it lasts and never gets
// another. The pool shares the connections among calls: a connection has as
// many places as the server allows streams, the pool opens another when none
// has a place left, and closes one that carried no call for a while. No pings
// are sent, neither to keep a connection alive nor to measure it, because a
// default grpc-go server ends connections that ping often.
//
// A call that the server took no notice of, because the connection was closing or
// the server refused the stream, is sent again on another connection, on three in all
// at most.
package transport
