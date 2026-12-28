// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package transcode turns the HTTP messages of a JSON API into those of unary
// gRPC calls, and back, by the google.api.http rules of a descriptor set
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection"). A [Transcoder] serves both sides of a gateway:
//
//   - A Route with HTTP criteria to a grpc Upstream:
//     [Transcoder.ReadRequest] makes the message of the call,
//     [Transcoder.WriteResponse] the response from the message of the reply,
//     and [Transcoder.WriteStatus] the response from a status.
//   - A Route with match.grpc to an http Upstream: [Transcoder.WriteRequest]
//     makes the request from the message of the call, and
//     [Transcoder.ReadResponse] the message or the status of the reply from the
//     response.
//
// Which of them a Route makes use of follows from what its criteria let through
// (package reach): a [Forward] finds the method that a request calls, and a [Reverse]
// knows the calls that can be sent. Neither is there for a Route that the descriptors
// serve nothing of, so validation learns from the same functions what the Node goes
// by. A [Shared] has the Routes of one descriptor set share its Transcoder.
//
// Every function takes the limit of what it returns in bytes, with the meaning
// that it has in package message: it includes what the conversion holds beside
// the result, but for the first 64 KiB. Whatever a message or its HTTP form
// holds, a function allocates at most 16 KiB and 64 bytes for each byte of
// both, and its time grows with their size in the same way. It takes that memory from
// the budget of its caller before it allocates, and says how much of it what it
// returns holds ([Request.Held], [Request.Beside], [Response.Held]). Only a [Status]
// that comes from a response is not reserved, which has at most what the trailer
// fields of a call carry.
package transcode
