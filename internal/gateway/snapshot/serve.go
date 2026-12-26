// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"context"
	"io"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// Reply is the client response as onResponse left it, which the handler
// writes, or a Server in the framing of its protocol.
type Reply struct {
	// Status is the response status and Header its live header map.
	Status int
	Header http.Header
	// Generated is set for a Filter- or Node-generated response.
	Generated bool
	// Cached is set for a response the Response Cache served from a stored
	// response (filter.Response.Cached): neither generated nor passed
	// through from an Upstream.
	Cached bool
	// Code and Detail are a generated error response's RZ code and problem
	// detail: without a Body, the handler writes the problem document.
	Code, Detail string
	// Buffered is set when Body is the whole body: gated, set by a Filter,
	// or a generated response's literal body. Body is the exchange's
	// memory, valid until the request ends.
	Buffered bool
	Body     []byte
	// Stream is the Upstream body, streamed when the body is not Buffered.
	// Closing it releases the Upstream's bulkhead slot; the handler closes
	// it either way.
	Stream io.ReadCloser
}

// Decoder reads the request of a protocol whose Policies see it decoded:
// the model request of an ai Upstream's surface, the operation of a GraphQL
// endpoint, the message of a transcoded call
// (docs/architecture/07-multi-protocol.md "One listener, dispatch after the
// match"). The handler calls Decode once per request, after
// onRequestHeaders, with the whole body read, since the snapshot compiler
// gates it on a Route with a Decoder (BodyNeeds.RequestGate), and before the
// first onRequestBody Policy, so no Policy decides on, reserves for or
// forwards a request the protocol refuses.
//
// Exactly one result is non-nil: the value every later Filter of the
// request reads from filter.Exchange.Protocol, or the response that refuses
// the request, which runs the response Phases as any generated response. x
// is the client view in onRequestBody: its Message holds the request with
// its body, and a Decoder whose request feeds CEL variables sets them in
// x.Vars.
//
// The value describes the body the client sent. A Policy that replaces the
// body afterwards leaves it as it is, so the Route's Forwarder decodes the
// bytes it sends when they differ from the bytes Decode read.
type Decoder interface {
	Decode(ctx context.Context, x filter.Exchange) (v any, refused *filter.Response)
}

// Server serves the requests of a Route whose protocol frames its exchange
// with the client itself: a WebSocket session, or a gRPC, gRPC-Web or
// Connect call (docs/architecture/07-multi-protocol.md "One listener,
// dispatch after the match"). It takes the request at the match, before any
// Phase, runs the Phases its protocol has through c, and answers through
// c.Answer or, after c.Commit, through c.Writer.
//
// Serve runs on the request's goroutine and returns once the exchange with
// the client is over and nothing uses c, its writer or its request body any
// more, the goroutines it started included. The handler then runs onLog and
// records the request. A Server that returns without an answer and without
// c.Abort is an internal fault, 500 RZ-RT-025, unless the client went away
// and nothing is left to answer. ctx ends at the Route deadline, when the
// client goes away and when the ending protocol ends the request; a Server
// that took the connection over watches it, as the ending protocol then
// moves no deadline.
type Server interface {
	Serve(ctx context.Context, c Call)
}

// Call is one request a Server serves; the request handler implements it
// over the request's pooled state, so it is not used once Serve returned.
// Its methods run on the request's goroutine, but Writer and the body of
// Request, which one goroutine each may use at a time.
type Call interface {
	// Request returns the client request with ctx as its context, for the
	// library that serves the protocol: a copy of the header fields as the
	// Phases that ran left them, with the Connection field the client sent,
	// which admission took out, and a body whose reads are client I/O and
	// count in the request's bytes. The body is not cut at
	// limits.maxRequestBodyBytes, which bounds one body and not a stream of
	// messages; the Server bounds what it holds.
	Request(ctx context.Context) *http.Request
	// Writer returns the client response writer. Its writes are client I/O
	// and count in the response's bytes, it flushes, and Hijack takes the
	// connection over from net/http and from the ending protocol, which
	// then only cancels ctx; the handler closes the connection once Serve
	// returned, and refuses to hand over that of a request already ended.
	// The first final header section written, and a Hijack, without Commit
	// commits a Node response with that status, 101 for the Hijack.
	Writer() http.ResponseWriter
	// Exchange returns the client Filter view.
	Exchange() filter.Exchange
	// SetProtocol makes v the decoded request Filters read from
	// filter.Exchange.Protocol.
	SetProtocol(v any)
	// GateBody makes b, the one message of a request whose framing the
	// Server read, the request body: Body Phases read and rewrite it, and
	// Outbound's Body holds what they left. It returns the response that
	// refuses the request when b is over limits.maxRequestBodyBytes, 413
	// RZ-RT-003, or cannot be reserved, 503 RZ-RT-004, else nil. The caller
	// must not change b afterwards.
	GateBody(ctx context.Context, b []byte) *filter.Response
	// Phase runs one request Phase, onRequestHeaders, onRequestBody or
	// onRoute, and returns the response a Filter ended the request with,
	// for Refuse, or nil to go on.
	Phase(ctx context.Context, ph phase.Phase) *filter.Response
	// Problem returns the Node-generated response of code at its
	// registered status, for Refuse. It is the handler's memory, valid
	// until the next Problem.
	Problem(code string) *filter.Response
	// Outbound returns the input of the request's legs, filled as for a
	// Route's Forwarder but for Trailer, Hints and Mirror, which belong to
	// HTTP exchanges.
	Outbound() *Outbound
	// Respond makes u, what a leg returned, the client response, runs the
	// response Phases on it and returns what they left. On a Route that
	// gates its response u.Body is read whole first, and a failed gate
	// answers in u's place. ok is false when the client went away and
	// nothing is left to answer: the request is then aborted. The response
	// Phases run once per request, so a Server calls one of Respond, Refuse
	// and Fail, once.
	Respond(ctx context.Context, u *UpstreamResponse) (r Reply, ok bool)
	// Refuse makes gen the client response, runs the response Phases on it
	// and returns what they left.
	Refuse(ctx context.Context, gen *filter.Response) Reply
	// Fail makes the Node-generated response of err's RZ code, a leg's
	// error, the client response, runs the response Phases on it and
	// returns what they left; ok is as for Respond.
	Fail(ctx context.Context, err error) (r Reply, ok bool)
	// Answer writes the client response onResponse left as an ordinary HTTP
	// response, a problem document for a generated error, and ends the
	// exchange. It does nothing once a response was committed.
	Answer()
	// Commit commits r as the client response for a Server that writes it
	// in its protocol's framing: it puts r's header fields, with those the
	// Node adds to every response, in Writer's header map, and records r's
	// status, code and origin for the request metrics, whatever status the
	// framing then puts on the wire: a gRPC error is an HTTP 200. It returns
	// the code of the ending protocol when that ended the request first, 503
	// RZ-RT-014 or RZ-RT-016: the map then holds the Node's fields alone
	// and the Server answers that code in r's place. end is "" on every
	// other commit, and a second Commit changes nothing.
	Commit(r Reply) (end string)
	// Ended returns the code of the ending protocol once that ended the
	// request, RZ-RT-014 for a retired snapshot and RZ-RT-016 for Drain, and
	// "" before: what a Server whose ctx ended says to the client.
	Ended() string
	// End records how a committed exchange ended when its framing says more
	// than the committed status: status is what the access record and /tap
	// report, such as a gRPC status or a WebSocket close code, and code the
	// RZ code that ended it, "" to keep the one Commit recorded.
	End(status int, code string)
	// Count adds body bytes read from and written to a connection the
	// Server took over, which Writer and the request body no longer see.
	Count(request, response int64)
	// Abort ends the exchange without an answer: the handler resets the
	// HTTP/2 stream or closes the HTTP/1.1 connection.
	Abort()
}
