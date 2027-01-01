// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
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
	// response, or the Semantic Cache from a stored completion
	// (filter.Response.Cached): neither generated nor passed through from an
	// Upstream.
	Cached bool
	// Code and Detail are a generated error response's RZ code and problem
	// detail: without a Body, the handler writes the problem document.
	Code, Detail string
	// Words is that of a generated response (filter.Response).
	Words bool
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
// the model request of an ai Upstream's surface, or the operation of a GraphQL
// endpoint (docs/architecture/07-multi-protocol.md "One listener, dispatch after
// the match"). The handler calls Decode once per request, after
// onRequestHeaders, with the whole body read, since the snapshot compiler
// gates it on a Route with a Decoder (BodyNeeds.RequestGate), and before the
// first onRequestBody Policy, so no Policy decides on, reserves for or
// forwards a request the protocol refuses.
//
// It returns the value every later Filter of the request reads from
// filter.Exchange.Protocol, or the response that refuses the request, which
// runs the response Phases as any generated response. A value that comes with a
// refusal is what the Decoder knew by then, for the Policies of those Phases, for
// Problems and for the server span (Described). x is the client view in
// onRequestBody: its Message holds the request with its body, and a Decoder whose
// request feeds CEL variables sets them in x.Vars.
//
// The value describes the body the client sent. A Policy that replaces the
// body afterwards leaves it as it is, so the Route's Forwarder decodes the
// bytes it sends when they differ from the bytes Decode read.
type Decoder interface {
	Decode(ctx context.Context, x filter.Exchange) (v any, refused *filter.Response)
}

// Streamed is what the value of a Decoder implements whose request may ask
// for a stream: a model's answer in events, or a GraphQL subscription over
// SSE. When Streamed reports that it does, the handler counts the request
// among the Node's long-lived operations before the first onRequestBody
// Policy, so a full share refuses it, 503 RZ-RT-005, before one of them
// reserves for it, and its deadline becomes the Route's for streams
// (Route.StreamTimeout).
type Streamed interface {
	Streamed() bool
}

// Described is what the value of a Decoder implements that says something of its
// request on the server span, as the type and the name of a GraphQL operation
// (docs/architecture/10-observability.md "Span model"). The handler asks it at the end of
// a sampled request, whether the Decoder has refused that or not. For an operation of a
// session, which has no server span of its own, the Upstream layer asks it at the start of
// each attempt (Outbound.Operation).
type Described interface {
	// Describe sets the attributes on s. What they hold is no part of a text of the
	// request, whose memory a span would keep until it is exported. It is safe for
	// concurrent use, since the legs of an operation may run at the same time.
	Describe(s emit.Span)
}

// Cacheable is what a Decoder implements when the Response Cache is for some
// requests of its protocol only, and when a request that the cache has kept passes
// no check of the protocol by itself: a GraphQL endpoint, whose operations stand in
// the query string of a GET (docs/architecture/07-multi-protocol.md "GraphQL").
type Cacheable interface {
	// Cacheable reports whether the Response Cache may answer r, the request as the
	// client sent it, and keep what answers it (filter.Received.Uncached). It is
	// asked at the match, on a Route with a cache Policy. What it takes to read r is
	// reserved in m first and given back before it returns. A request that m has no
	// room for is none for the cache, and Decode is the one to refuse it.
	Cacheable(r *http.Request, m jsonval.Budget) bool
	// Recheck holds the request of x, which the Response Cache kept as the Forwarder
	// of the Route left it and which the Node is about to send again by itself
	// (filter.Replayer), to what the Route asks of a request now. It returns the
	// decoded request that this Forwarder reads from filter.Exchange.Protocol, nil
	// for one that needs none. Its error says why the request does not go.
	Recheck(ctx context.Context, x filter.Exchange) (v any, err error)
}

// Problems is what a Decoder implements whose clients look for an error where
// their API has it (docs/architecture/06-ai-llm-gateway.md "Error answers"). The
// handler asks it for the body of every error that the Node itself answers on the
// Route.
type Problems interface {
	// Problem returns the body that says p, and the header fields that go with
	// it, if any. Its media type is that of a problem document. x has no
	// Protocol as long as Decode has not run.
	Problem(x filter.Exchange, p problem.Problem) (extra http.Header, body []byte)
}

// Replayer is what a Decoder implements whose responses can be streams in the
// framing of their protocol, as those of a model API are. Such a stream is an
// event stream for the handler, whatever its media type.
type Replayer interface {
	// Streams reports whether a response to x with the header h is a stream.
	Streams(x filter.Exchange, h http.Header) bool
	// Replay returns the messages of body, a stream that answers x with the
	// header h. The handler asks for those of a response that the Node holds
	// whole, because a gate has read it, a Filter has set it or a cache had it:
	// the onChunk Policies of the client chain see them as they go out.
	Replay(x filter.Exchange, h http.Header, body []byte) stream.Source
}

// LegForwarder is a Forwarder that makes every leg to the one Upstream of its Route
// itself, as that of an AI Route does, which asks one candidate of a model after the
// other. No LegRunner knows such an Upstream, so a request that the Response Cache sends
// there again by itself (filter.Replayer) goes through the Forwarder too.
type LegForwarder interface {
	Forwarder
	// Upstream returns the name of the Upstream.
	Upstream() string
}

// Keeper is what the value of a Decoder implements that keeps what it has read
// of a body, for the Policies after the one that asked for it first. When
// another body, or another response, is about to take the place of the request's,
// or with response of the response's, LetGo tells it. The value drops what it has
// of that body, whose bytes go back to limits.maxBufferedBytes, and gives back to
// b, the account of the request, what is reserved for it
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
type Keeper interface {
	LetGo(b expr.Budget, response bool)
}

// Server serves the requests of a Route whose protocol frames its exchange
// with the client itself: a WebSocket session, or a gRPC, gRPC-Web or
// Connect call (docs/architecture/07-multi-protocol.md "One listener,
// dispatch after the match"). It takes the request at the match, before any
// Phase, runs the Phases its protocol has through c, and answers through
// c.Answer or, after c.Commit, through c.Writer. A session, or an exchange
// whose messages stream, is a long-lived operation and says so with
// c.LongLived.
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

// Fault is a panic that a Server recovered on a goroutine of its own. The
// Server ends the exchange and panics with it on the request's goroutine,
// before Serve returns, so it is recorded as any fault of the request, with
// the stack it came from.
type Fault = goroutine.Fault

// Replayable is what a Server implements whose protocol has requests that the
// Response Cache may keep an answer to although they hold their message somewhere
// else than in a body: a Connect GET has it in its query. The Node asks the Server
// for it when it sends such a request again by itself (filter.Replayer).
type Replayable interface {
	// GateSaved hands the message of r, a request for path as the Response Cache
	// kept it, to gate, which has read it whole when it returns, and returns gate's
	// error. A request that is none of the protocol, or that the Server would
	// refuse, is an error.
	GateSaved(ctx context.Context, path string, r *http.Request, gate func(context.Context, *Message) error) error
}

// Form converts a message of a call between the bytes the call carries and the
// JSON form that Policies and CEL read in its place
// (docs/architecture/07-multi-protocol.md "JSON calls and edited messages"). The
// error of a message or a text over limit wraps filter.ErrTooLarge. An error has
// the RZ code, if there is one, that answers the request when it needs the
// conversion itself; to a Policy it only means that it cannot decide. All memory of a
// conversion comes from the budget of the Buffer that it writes to, whose error comes
// back as it is. After an error that has a part of the result. A Form is safe for
// concurrent use.
type Form interface {
	// WriteText writes the JSON form of message, of at most limit bytes, to to.
	WriteText(to *jsonval.Buffer, message []byte, limit int64) error
	// WriteMessage writes the message of at most limit bytes that text is the
	// JSON form of to to. was is the message that text was edited from, whose
	// fields without a JSON form it keeps, and nil for a text of its own.
	WriteMessage(to *jsonval.Buffer, was, text []byte, limit int64) error
}

// Explained is an error of a Form, a Transcoder or a Transcoding whose Detail the
// client may read: it says which field is at fault, and never what is in it.
type Explained interface {
	error
	Detail() string
}

// Forms say what the two messages of a unary call are to Policies and CEL, and to
// its client (Call.Unary).
type Forms struct {
	// Request and Reply convert the messages; nil for a method whose descriptors
	// nobody has.
	Request, Reply Form
	// Text tells that the client speaks JSON: it sends the JSON form of its
	// message, and the Body of the Reply that the Call returns is that of its
	// answer.
	Text bool
}

// Message is the request message of a unary call (Call.GateMessage).
type Message struct {
	Forms
	// Body is the message as the client sent it, without framing and
	// compression, and Length its length, -1 when it is not known.
	Body   io.Reader
	Length int64
	// Transcoded makes the requests of the call's legs out of the message, for a
	// call to http Upstreams (Outbound.Transcoded); nil for one that is forwarded.
	Transcoded Transcoding
}

// LongLived is what a Server says about the session or stream it serves
// (Call.LongLived).
type LongLived struct {
	// Stays has a Drain leave it alone until the Drain deadline, because it
	// ends by itself, as a gRPC stream does. Any other is asked to go away
	// within the Drain's jitter window. A closing snapshot asks both.
	Stays bool
	// GoAway, when not nil, is called with the code that GoingAway would
	// signal, in its place, on a goroutine of the Node's that it must not keep.
	// It is not called again, nor once Serve returned.
	GoAway func(code string)
	// Words tells that the Server ends a committed stream in its protocol's words
	// also once the ending protocol ended the request (Call.Ended), as it does with
	// the trailers of a gRPC stream. It then has the time for that which an
	// uncommitted request has for its answer. Any other stream is cut off.
	Words bool
	// WriteTimeout is how long one write to the client may take; 0 selects
	// the Node's own bound.
	WriteTimeout time.Duration
}

// StreamConfig is what a Server opens a stream of messages with
// (Call.Stream).
type StreamConfig struct {
	// Leg is the leg the stream's messages to the client come from,
	// UpstreamResponse.Leg: its onChunk Policies run with those of the Route
	// and the Gateway. nil when none of them waits.
	Leg *LegStream
	// Codec is what the messages mean to a Filter; nil gives it their bytes.
	Codec stream.Codec
	// Always opens the stream without a subscriber too, for a protocol whose
	// messages the Node holds whole either way, as those of gRPC: they are
	// reserved, capped and counted all the same.
	Always bool
	// Bare opens a stream whose messages no onChunk Policy sees, for those that
	// a session's protocol answers itself: they are reserved and capped, and
	// nothing else.
	Bare bool
	// Early opens the stream after the request Phases, before a leg runs, for a
	// call whose request is a stream of messages too. Leg is nil: each attempt
	// of the leg that Outbound feeds joins the stream by itself
	// (LegRun.Join), while no message is on its way through it.
	Early bool
	// Scratch opens the stream without a subscriber too, for a protocol whose
	// messages then pass without being held whole, but take memory while they do, as
	// a compressed one: the stream reserves that alone (stream.Config.Scratch), and
	// Stream.Subscribed tells it from one that the messages have to go through.
	Scratch bool
}

// Goodbye is the time that the Node gives an Upstream past the end of the request, to
// read what the client sent last and to end the call by itself
// (docs/architecture/07-multi-protocol.md "The leg to a grpc Upstream").
type Goodbye interface {
	// Done returns a channel that is closed once the goodbye is over.
	Done() <-chan struct{}
	// Cut ends the goodbye now. It waits for nothing, and any goroutine may call it.
	Cut()
}

// Call is one request a Server serves; the request handler implements it
// over the request's pooled state, so it is not used once Serve returned.
// Its methods run on the request's goroutine, but Writer and the body of
// Request, which one goroutine each may use at a time, and Stream, Operation,
// Ended and EndCode, which any of the Server's goroutines may call once
// LongLived returned, Operation one at a time.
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
	//
	// GateBody reserves b from then on. While the Server reads it, and all
	// that it holds beside it, such as the compressed message, it reserves
	// the memory itself before it takes it, with Exchange().Reserve, and
	// gives that back once GateBody has returned.
	GateBody(ctx context.Context, b []byte) *filter.Response
	// Unary says that the request is a unary call, before its first Phase, since
	// the Response Cache may have the answer of one in that. The reply of the call
	// is gated on every Route. Where f has a Form for it, Policies and CEL read and
	// rewrite its JSON form, and an edited one is a message again before the next
	// one sees it. Its Body in the Reply is the message, or its text for a client
	// that speaks JSON, unless its status says that there is none.
	Unary(f Forms)
	// GateMessage reads m, the request message of a unary call, whole and makes
	// it the request body. Outbound's Body holds its bytes and hands them over
	// as one message. Policies and CEL read and rewrite it as they do the reply.
	//
	// It returns the response that refuses the request, as GateBody does, also
	// for a message that is not one of its method on a Route that reads it, for
	// a read of Body that failed with an RZ code, and for one that the end of
	// the request's time cut short. ok is false, and the request aborted, when
	// the message cannot be read for any other reason.
	GateMessage(ctx context.Context, m *Message) (refused *filter.Response, ok bool)
	// Within ends the time of the request d after its start, when that is
	// earlier than the Route's deadline: what the client itself gives its call. A
	// Server that calls LongLived does so first.
	Within(d time.Duration)
	// StopReading ends the read of Request's body that is in progress, if there
	// is one, and fails every later one. The response is not touched by it.
	StopReading()
	// Phase runs one request Phase, onRequestHeaders, onRequestBody or
	// onRoute, and returns the response a Filter ended the request with,
	// for Refuse, or nil to go on.
	Phase(ctx context.Context, ph phase.Phase) *filter.Response
	// Problem returns the Node-generated response of code at its
	// registered status, for Refuse. It is the handler's memory, valid
	// until the next Problem.
	Problem(code string) *filter.Response
	// Outbound returns the input of the request's legs, filled as for a
	// Route's Forwarder but for Trailer and Hints, which belong to HTTP
	// exchanges. Only a unary call (Unary, GateMessage) has a Mirror, since no
	// stream and no session is mirrored.
	Outbound() *Outbound
	// Respond makes u, what a leg returned, the client response, runs the
	// response Phases on it and returns what they left. On a Route that
	// gates its response u.Body is read whole first, and a failed gate
	// answers in u's place. ok is false when the client went away and
	// nothing is left to answer: the request is then aborted. The response
	// Phases run once per request, so a Server calls one of Respond, Refuse
	// and Fail, once. The handler ends u.Leg once Serve returned; the legs of
	// responses that go elsewhere, as a session's, the Server ends itself.
	//
	// The header section that opens a session is the Node's own (u.Live), so a
	// Server that has to know what the Policies make of it may respond with it
	// before the leg of the session. It then calls Respond, Refuse or Fail for how
	// that came out: the client response gets the header fields that the Phases
	// have left on the first one, and they do not run again, but for a response
	// that an Upstream itself has sent.
	Respond(ctx context.Context, u *UpstreamResponse) (r Reply, ok bool)
	// Refuse makes gen the client response, runs the response Phases on it
	// and returns what they left.
	Refuse(ctx context.Context, gen *filter.Response) Reply
	// Fail makes the Node-generated response of err's RZ code, the error of
	// a leg, LongLived, Stream or Operation, the client response, runs the
	// response Phases on it and returns what they left; ok is as for
	// Respond.
	Fail(ctx context.Context, err error) (r Reply, ok bool)
	// Answer writes the client response onResponse left as an ordinary HTTP
	// response, a problem document for a generated error and an event stream
	// with its onChunk Policies, and ends the exchange. It does nothing once
	// a response was committed.
	Answer(ctx context.Context)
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
	// LongLived makes the request a long-lived operation, before its Server
	// answers and as soon as its protocol says that it is one
	// (docs/architecture/03-data-plane.md "Bounded resources"): its in-flight
	// unit moves into the share those have, its deadline becomes the Route's
	// for streams (Route.StreamTimeout), each of its writes to the client,
	// on a connection the Server takes over too, gets a deadline of its own,
	// and the Node asks it to go away in time (GoingAway). Its metrics are
	// those of a session under the label of CountAs. While the share is full
	// it returns an error with RZ-RT-005, for Fail. A second call changes
	// nothing.
	LongLived(o LongLived) error
	// GoingAway returns the channel of the one signal that asks the session
	// or stream to end, the code of why: RZ-RT-014 when its snapshot became
	// closing, RZ-RT-016 when its Node drains. The Server then says goodbye
	// in the words of its protocol and returns; what is open past the grace
	// period or the Drain deadline ends hard (Ended). The channel is nil,
	// which never signals, before LongLived.
	GoingAway() <-chan string
	// Stream opens a stream whose messages pass the request's onChunk
	// Policies (package stream). It is nil without a subscriber, when o does
	// not want one all the same: the Server then copies bytes. The error of
	// one that finds no room in the buffer budget has RZ-RT-004, for Fail
	// before commit. The Server closes the stream before it ends its Leg and
	// before Serve returns, whatever happens in between. The Filters of a
	// stream share the request's exchange with those of a Phase, so the
	// response Phases run before its first message does. With Early they run
	// between two messages: the Server passes none from the return of the leg
	// until Respond, Refuse or Fail returned.
	Stream(o StreamConfig) (*stream.Stream, error)
	// Apart begins an exchange of the Node's own beside the request, on the
	// request's snapshot and Route, whose legs open what more than this request
	// uses, such as a connection that many sessions share. It has nothing of the
	// client: no identity, header field, address or forwarding field, a path of
	// "/", and a trace of its own that is not sampled. Its Upstream I/O is out of
	// the request's gateway-added time all the same. The error of one that finds
	// no room in the buffer budget has RZ-RT-004.
	Apart(ctx context.Context) (*Apart, error)
	// Operation begins an operation that the session carries, such as a GraphQL
	// operation, which is admitted like a request of its own (SessionOperation): a
	// POST with header, which the operation may change, and with body, which it
	// copies. ctx is that of the session, and opCtx, which ends with it, that of the
	// operation. It takes an in-flight unit and the room of a stream. Its error has
	// the RZ code that refuses the operation: RZ-RT-005 for a full ceiling,
	// RZ-RT-004 without room, or that of a body the Route refuses.
	Operation(ctx context.Context, header http.Header, body []byte) (opCtx context.Context, op SessionOperation, err error)
	// Messages records the messages that came from the client and those that
	// went to it, for the access record and /tap.
	Messages(in, out int64)
	// CountAs has the request counted, logged and tapped under protocol, a
	// protocol label index of package emit, in place of its connection's.
	CountAs(protocol int)
	// EndCode returns the RZ code a committed exchange ends with after err,
	// what a read, a write or a stream failed with: the code of the ending
	// protocol when that ended the request, err's own, or RZ-UP-009 for one
	// without, a failure of the Upstream. It is "" when the client went away,
	// which is no failure.
	EndCode(err error) string
	// Outlast has g, which a leg of the request left behind, count for the Node as the
	// request does: the in-flight unit of the request, with its place in the share of
	// long-lived operations, and a pin of its snapshot stay until g is over. The end of
	// the snapshot's grace period and the Drain deadline cut g. A Server calls it once at
	// most, as the last thing before Serve returns.
	Outlast(g Goodbye)
	// Abort ends the exchange without an answer: the handler resets the
	// HTTP/2 stream or closes the HTTP/1.1 connection.
	Abort()
}

// SessionOperation is one operation of a session (Call.Operation): to the Policies
// of the Route and to CEL a request of its own from the client of the session
// (docs/architecture/07-multi-protocol.md "Subscriptions"). Of onResponse, which ran
// for the session, it has the Policies that read a body, since the session has none,
// and its onLog is what Policies that charge the State Store need to settle. Of its
// legs and its Policies the access record of the session tells. One goroutine at a
// time uses it, but for Cancel, and its Server ends it before Serve returns.
type SessionOperation interface {
	// Exchange returns the Filter view of the operation, with the identity of the
	// session's client.
	Exchange() filter.Exchange
	// SetProtocol makes v the decoded request Filters read from
	// filter.Exchange.Protocol.
	SetProtocol(v any)
	// Admit runs the ratelimit and quota Policies of onRequestHeaders and returns
	// the response that refuses the operation, nil to go on. The others of that
	// Phase ran for the session. From then on the body of Exchange can be read and
	// set.
	Admit(ctx context.Context) *filter.Response
	// Phase runs onRequestBody or onRoute and returns the response a Filter ended
	// the operation with, nil to go on.
	Phase(ctx context.Context, ph phase.Phase) *filter.Response
	// LongLived makes it an operation that lasts, as a subscription does: its
	// in-flight unit moves into the share those have, else the error has RZ-RT-005,
	// and its time ends with the session's and no longer with the timeout that the
	// Route has for a request.
	LongLived() error
	// Outbound returns the input of the operation's legs, whose responses the Node
	// reads itself (Outbound.Readable), and whose spans say what the value of
	// SetProtocol says (Outbound.Operation), so that comes before it. Unless LongLived
	// did too, the mirrors of the Route get the first attempt (Outbound.Mirror).
	Outbound() *Outbound
	// Stream returns the stream whose messages to the client pass the onChunk
	// Policies of the client chain. End closes it.
	Stream() *stream.Stream
	// Answered records u, the response to the operation, with the Upstream of its last
	// leg if there was one, or the error of that leg.
	Answered(u *UpstreamResponse, err error)
	// Result has text, the whole result of a query or a mutation and so the body of the
	// response that Answered recorded last, pass the onResponse Policies that read a
	// response body whole, as that of a request does before an onChunk Policy sees any of
	// it, and returns the response that they leave. The others of the Phase ran for the
	// session. Its error has the RZ code of a result that they cannot get to read.
	// Nobody changes text until End.
	Result(ctx context.Context, text []byte) (Reply, error)
	// Cancel ends opCtx because the client has let go of the operation. Any
	// goroutine may call it, until Serve returns.
	Cancel()
	// End ends the operation, once, when nothing else of it runs any more, its legs
	// included: a quota settles, and what the operation holds goes back. status is
	// that of the answer the client got, 200 for all of it, and 0 for a client that
	// got none; code is the RZ code of a failure.
	End(ctx context.Context, status int, code string)
}
