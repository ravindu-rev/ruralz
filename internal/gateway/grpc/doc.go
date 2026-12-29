// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package grpc serves the calls of match.grpc Routes: gRPC, gRPC-Web and Connect
// toward the client, and gRPC over HTTP/2 toward a grpc Upstream
// (docs/architecture/07-multi-protocol.md "gRPC"). It also transcodes between such
// calls and the requests of an HTTP API, in both directions
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and reflection").
//
// # A call
//
// A [Server] is the snapshot.Server of one Route, and a [Library] what the Servers
// of a Node share. Serve reads what the call says of itself, its terms, before a
// Policy can change the header section, and picks one of two ways:
//
//   - A unary call has one message each way, and both are bodies: the message is
//     gated, every Phase of a request runs, and attempts follow the replay rule.
//     That is a Connect call in its unary form, and an enveloped call to a method
//     that the descriptors of every Upstream of the Route prove unary.
//   - The messages of any other call stream. Each is a chunk of a stream
//     (internal/gateway/stream), in either direction. The request Phases are over
//     before the first of them is read, onRequestBody among them, which runs a
//     transform.request that reads no body. Over HTTP/1.x, where a request ends
//     before its response begins, such a call has one message.
//
// Whatever the Node refuses about a call by itself waits until onRequestHeaders is
// over, so the auth Policies decide before a byte of a message is read or
// decompressed and before a client learns anything about a method.
//
// # Messages
//
// The Server reads the messages of the client itself, by the limits and the buffer
// budget of the Node: an envelope says how long a message is before a byte of it is
// read, and a compressed one counts for what it decompresses to while it does.
// connect-go writes the header section and the end of an answer. It never sees the
// request of the client, only one of the Server's own that says the same of the
// protocol, the codec and the compression (Library.write). The Server writes the
// messages between the two (outlet), from the memory that they stand in and compressed
// with memory of the budget, where connect-go would copy each into buffers that it
// keeps. Neither library knows the text form of gRPC-Web, base64 around what the
// binary form has: the Server takes that off what it reads and puts it around what
// goes out.
//
// Between the client and the Upstream a message is the one that the client sent,
// byte for byte. JSON is converted at the edge, by the descriptors, and in a unary
// call where a Policy or a CEL field reads or changes a message
// (snapshot.Call.GateMessage).
//
// # Streams
//
// The goroutine of the request runs the Phases, the leg and the messages of the
// Upstream, and the pump, a goroutine of its own, those of the client. The Policies
// of a request never run at once, so the pump and the attempts of the leg take
// turns: an uplink lets a message through its Policies only while an attempt waits
// for one, and keeps one back that is through until an attempt can send it. A
// stream has a time of its own within that of the request, whose end has a cause.
// The cause says how the client is told.
//
// # Answers
//
// Everything that ends a call is a status of gRPC in the end (package protocol):
// that of the Upstream as it came, and for an answer of the Node or of a Policy the
// one of its HTTP status, with the RZ code in the message. A Policy that answers a
// call with success gives the JSON form of the reply.
//
// # Transcoding
//
// The rules and the conversions are those of internal/grpc/transcode; what is here
// ties them to the Node. The seam is snapshot.Transcoding: what a leg sends in place
// of the client's request, and the response of the request that the leg's stands for.
// Both sides of it are whole messages, whose memory is charged to the buffer budget
// before it is built (body.Build).
//
//   - The requests of a Route with HTTP criteria to grpc Upstreams become calls. A
//     snapshot.Transcoder finds the rule and makes the message once, before onRoute,
//     and every leg sends that message. A call that failed is a response with its
//     google.rpc.Status, which the client gets for what the Upstream said; what the
//     Node refuses stays a problem document.
//   - The unary calls of a match.grpc Route to http Upstreams become requests. The
//     Server serves them as any other, up to the leg, which makes the request by the
//     rules of the Upstream it goes to. The attempts, their Policies and the breaker
//     see the response of the API; the response Phases of the Route see the one to a
//     call that it becomes.
package grpc
