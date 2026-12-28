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
// Messages are bodies without compression, whatever the server does with its
// own: a message goes out as it is, and a server may compress its messages with
// gzip, the one coding a call offers it.
//
// The header section on the wire is not the one of the request: metadata holds less
// than HTTP lets a field, and grpc-go writes some fields itself. [AsSent] returns the
// request as its server gets it, for a Policy that signs it.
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
// A call that the server took no notice of, because the connection was closing,
// is sent again on another connection, as net/http does with an HTTP/2 request.
package transport
