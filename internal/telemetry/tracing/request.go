// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// ErrorAborted is the error.type of an answer that Ruralz Control broke off.
const ErrorAborted = "aborted"

// Request is a request of its REST API that Ruralz Control serves.
type Request struct {
	// Header holds the trace context the request came with; nothing else of
	// it is read.
	Header http.Header
	// Forwarded says that another replica sent the request on, whose
	// decision on the trace holds.
	Forwarded bool
	// Method is the request's method, Route the path pattern of the operation
	// that serves it, empty for none, and Operation the operation's name in
	// the operation registry.
	Method, Route, Operation string
	// Scheme and Host are those the client used, Protocol is the version of
	// HTTP, Client the client's address and port, and UserAgent what its
	// User-Agent says.
	Scheme, Host, Protocol, Client, UserAgent string
}

// RequestEnd is how a request was answered.
type RequestEnd struct {
	// Status is the HTTP status of the answer, zero for none.
	Status int
	// Code is the RZ code of a refusal or a failure, empty without one.
	Code string
	// Aborted says that Ruralz Control broke the answer off, as one that
	// failed after its status went out.
	Aborted bool
}

// ServedRequest is the trace of a request while it is served.
type ServedRequest struct {
	// ID is the trace ID, sampled or not: the request's ID.
	ID string
	// Inject writes the trace context of a request that is sent on to its
	// header, over the client's.
	Inject func(h http.Header)
	// End ends the request's span, to be called once.
	End func(RequestEnd)
}

// StartRequest starts the SERVER span of a REST API request, when its trace
// is sampled and while spans are enabled
// (docs/architecture/10-observability.md "Span model"). It returns the
// context the request is served in, whose log records name the trace,
// sampled or not.
func (t *Tracer) StartRequest(ctx context.Context, r Request) (context.Context, ServedRequest) {
	d := &emit.Decision{}
	t.accept(r.Header, r.Forwarded, d)
	served := ServedRequest{
		ID:     FormatTraceID(d.TraceID),
		Inject: func(h http.Header) { t.Inject(ctx, d, h) },
		End:    func(RequestEnd) {},
	}
	method, original := normalizeMethod(r.Method)
	name := method
	if r.Route != "" {
		name += " " + r.Route
	}
	sctx, s := t.startAccepted(ctx, d, name, kindRequest)
	if s != nil {
		s.method = method
		s.requestStart(&r, original)
		served.End = s.endRequest
	}
	return sctx, served
}

// accept makes the one sampling decision on what a caller asks of Ruralz
// Control (docs/architecture/10-observability.md "Propagation"). A valid
// traceparent parents the span, and its flag decides within the parent cap.
// Requests are few, so a trace that starts here is sampled within the root
// cap. The decision of a replica that sent a request on took its place in a
// cap there, so it holds as it is.
func (t *Tracer) accept(h http.Header, forwarded bool, d *emit.Decision) {
	if forwarded {
		if flags, ok := extract(h, d); ok {
			t.src.spanID(&d.ServerSpanID)
			d.Sampled = flags&FlagSampled != 0
			return
		}
	}
	t.Decide(h, 1, d)
}

// startAccepted starts the SERVER span that d decided on, with its IDs. The
// span is nil when none is made: the context then holds the IDs alone, for
// the log records.
func (t *Tracer) startAccepted(ctx context.Context, d *emit.Decision, name string, k spanKind) (context.Context, *span) {
	if !d.Sampled || !t.enabled.Load() {
		return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: d.TraceID, SpanID: d.ServerSpanID, TraceFlags: trace.TraceFlags(0).WithSampled(d.Sampled),
		})), nil
	}
	return t.start(trace.ContextWithSpan(ctx, &serverParent{d: d}), name, k, t.serverOpts)
}

// requestStart buffers what is known when a request starts. The path, the
// query, the user and every credential stay out: http.route holds the
// pattern, and a Host may name a user before its last "@".
func (s *span) requestStart(r *Request, original string) {
	for _, kv := range []attribute.KeyValue{
		semconv.HTTPRequestMethodKey.String(s.method),
		semconv.HTTPRequestMethodOriginalKey.String(original),
		semconv.HTTPRouteKey.String(r.Route),
		attribute.String(catalog.AttrOperation, r.Operation),
		semconv.URLSchemeKey.String(r.Scheme),
		semconv.NetworkProtocolVersionKey.String(protocolVersion(r.Protocol)),
		semconv.UserAgentOriginalKey.String(r.UserAgent),
	} {
		if kv.Value.AsString() != "" {
			s.put(kv)
		}
	}
	s.putAddress(semconv.ServerAddressKey, semconv.ServerPortKey, r.Host[strings.LastIndexByte(r.Host, '@')+1:])
	s.putAddress(semconv.ClientAddressKey, semconv.ClientPortKey, r.Client)
}

// putAddress buffers the address and the port of "host:port", what of it is
// there.
func (s *span) putAddress(address, port attribute.Key, hostport string) {
	host, n := splitEndpoint(hostport)
	if host = strings.Trim(host, "[]"); host == "" {
		return
	}
	s.put(address.String(host))
	if n > 0 {
		s.put(port.Int(n))
	}
}

// endRequest sets the end attributes and status of a request's span and ends
// it. Only an answer Ruralz Control could not give is an error.
func (s *span) endRequest(e RequestEnd) {
	if e.Status > 0 {
		s.put(semconv.HTTPResponseStatusCodeKey.Int(e.Status))
	}
	if e.Code != "" {
		s.put(attribute.String(catalog.AttrCode, e.Code))
	}
	failure := ""
	switch {
	case e.Aborted:
		failure = ErrorAborted
	case e.Status >= http.StatusInternalServerError:
		failure = strconv.Itoa(e.Status)
	}
	if failure != "" {
		s.put(semconv.ErrorTypeKey.String(failure))
	}
	s.flush()
	if failure != "" {
		s.sdk.SetStatus(codes.Error, "")
	}
	s.sdk.End()
}
