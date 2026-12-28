// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests for what a gate makes of a body that is more than its bytes: a request
// body that has to be strict JSON, and an event stream read whole.

// TestStrictJSON checks the request body of a Route that reads its JSON: one
// that claims to be JSON and is not strict JSON, or whose Content-Type is not
// one media type and names JSON in any part, is refused with RZ-RT-028 before
// a Policy reads it, whether the handler read it (PrepareBody) or a protocol's
// server did (GateBody). Every other body is left to the Policies, which share
// the one decode the check made.
func TestStrictJSON(t *testing.T) {
	const twice = `{"a":1,"a":2}`
	of := func(ct ...string) http.Header { return http.Header{"Content-Type": ct} }
	for _, tc := range []struct {
		name, payload string
		h             http.Header
		// unread is set for a Route on which nothing reads the body's JSON.
		unread  bool
		refused bool
	}{
		{name: "strict", payload: `{"a":[1,{"a":2}]}`, h: jsonHeader()},
		{name: "64 levels", payload: strings.Repeat("[", 64) + strings.Repeat("]", 64), h: jsonHeader()},
		{name: "65 levels", payload: strings.Repeat("[", 65) + strings.Repeat("]", 65), h: jsonHeader(), refused: true},
		{name: "a member twice", payload: twice, h: jsonHeader(), refused: true},
		{name: "a member twice, once escaped", payload: `{"a":1,"\u0061":2}`, h: jsonHeader(), refused: true},
		{name: "a nested member twice", payload: `[{"b":` + twice + `}]`, h: jsonHeader(), refused: true},
		{name: "invalid UTF-8", payload: "{\"a\":\"\xff\"}", h: jsonHeader(), refused: true},
		{name: "cut short", payload: `{"a":`, h: jsonHeader(), refused: true},
		{name: "two values", payload: `{} {}`, h: jsonHeader(), refused: true},
		{name: "a +json type", payload: twice, h: of("application/vnd.acme+json; charset=utf-8"), refused: true},
		{name: "another media type", payload: twice, h: of("text/plain")},
		{name: "two JSON Content-Type lines", payload: `{"a":1}`, h: of("application/json", "application/json"), refused: true},
		{name: "a JSON Content-Type line after another", payload: `{"a":1}`, h: of("text/plain", "application/json"), refused: true},
		{name: "a JSON Content-Type line before another", payload: `{"a":1}`, h: of("application/merge-patch+json", "text/plain"), refused: true},
		{name: "two other Content-Type lines", payload: twice, h: of("text/plain", "text/plain")},
		{name: "empty under two JSON Content-Type lines", h: of("application/json", "application/json")},
		{name: "a list with JSON first", payload: `{"a":1}`, h: of("application/json, text/plain"), refused: true},
		{name: "a list with JSON last", payload: `{"a":1}`, h: of("text/plain, application/json"), refused: true},
		{name: "a list with JSON twice", payload: `{"a":1}`, h: of("application/json, application/json"), refused: true},
		{name: "a list with a +json type", payload: `{"a":1}`, h: of("text/plain, application/problem+json"), refused: true},
		{name: "a list with JSON after a parameter", payload: `{"a":1}`, h: of("text/plain; x=1, application/json"), refused: true},
		{name: "a list with an empty member", payload: `{"a":1}`, h: of("application/json,"), refused: true},
		{name: "a list with an open quote before JSON", payload: `{"a":1}`, h: of(`text/plain; a="x, application/json`), refused: true},
		{name: "a quoted comma in a parameter", payload: `{"a":1}`, h: of(`application/json; a="x, y"`)},
		{name: "a list of other media types", payload: twice, h: of("text/plain, text/html")},
		{name: "empty under a list", h: of("application/json, application/json")},
		{name: "in a content coding", payload: `{"a":1}`, h: http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"deflate"}}, refused: true},
		{name: "in no content coding, said so", payload: `{"a":1}`, h: http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"identity"}}},
		{name: "another media type in a content coding", payload: twice, h: http.Header{"Content-Type": {"text/plain"}, "Content-Encoding": {"gzip"}}},
		{name: "empty in a content coding", h: http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}},
		{name: "no media type", payload: twice, h: http.Header{}},
		{name: "empty", h: jsonHeader()},
		{name: "over the decoded limit", payload: "[" + strings.Repeat("0,", 400) + "0]", h: jsonHeader()},
		{name: "a Route that reads none", payload: twice, h: jsonHeader(), unread: true},
	} {
		for name, gate := range map[string]func(x *Request) error{
			"PrepareBody": func(x *Request) error { return x.PrepareBody(t.Context()) },
			"GateBody":    func(x *Request) error { return x.GateBody(t.Context(), []byte(tc.payload)) },
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				f := newFixture(t)
				framed := tc.payload
				if name == "GateBody" {
					framed = ""
				}
				x := f.routed(serverRequest(http.MethodPost, "/", framed, tc.h), testRoute("r", snapshot.BodyNeeds{RequestGate: true, StrictJSON: !tc.unread}))
				err := gate(x)
				if refused := code(err) == "RZ-RT-028"; refused != tc.refused || (err != nil) != tc.refused {
					t.Fatalf("%v, want refused %t", err, tc.refused)
				}
				x.Enter(testPolicy("p", 0, phase.ClassValidation, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
				b, err := x.Exchange().Message().Body(t.Context())
				if tc.refused {
					if !errors.Is(err, filter.ErrNotAvailable) {
						t.Errorf("a Policy reads the refused body: %q, %v", b, err)
					}
				} else if string(b) != tc.payload || err != nil {
					t.Errorf("Body() = %q, %v, want the body as it arrived", b, err)
				}
				_, _ = x.Exchange().Message().Decoded(t.Context())
				if n := f.dec.n.Load(); n > 1 {
					t.Errorf("decoded %d times", n)
				}
				f.pool.Put(x)
				if n := f.bud.Used(); n != 0 {
					t.Errorf("the request left %d bytes reserved", n)
				}
			})
		}
	}
}

// failingBody is an Upstream body that has b and then fails with err.
type failingBody struct {
	b   io.Reader
	err error
}

func (r *failingBody) Read(p []byte) (int, error) {
	n, err := r.b.Read(p)
	if errors.Is(err, io.EOF) {
		err = r.err
	}
	return n, err
}

func (r *failingBody) Close() error { return nil }

// lineType is the media type of the streams of lineAPI.
const lineType = "application/x-ndjson"

// lineAPI is the Decoder of an API whose streams are lines.
type lineAPI struct{ snapshot.Decoder }

func (lineAPI) Streams(_ filter.Exchange, h http.Header) bool {
	return h.Get("Content-Type") == lineType
}

func (lineAPI) Replay(filter.Exchange, http.Header, []byte) stream.Source { return nil }

// eventRoute is a Route that gates its response and counts the event streams
// it reads whole.
func eventRoute() (*snapshot.Route, *counterFake) {
	n := &counterFake{}
	rt := testRoute("events", snapshot.BodyNeeds{ResponseGate: true, ResponseTee: true})
	rt.Metrics, rt.Decoder = &emit.RouteMetrics{SSEBuffered: n}, lineAPI{}
	return rt, n
}

// TestGatedEventStream checks an event stream that a gate reads whole, on the
// client response and on the response of a plain leg: it counts once in
// ruralz_sse_buffered_total, and one that did not end before the Route
// deadline is filter.ErrStreamTimeout (504 RZ-RT-034), where any other body
// keeps its own error. A stream in the framing of the Route's API is one too.
func TestGatedEventStream(t *testing.T) {
	const events, plain = sse.MediaType + "; charset=utf-8", "text/plain"
	timedOut, cancel := context.WithCancelCause(t.Context())
	cancel(context.DeadlineExceeded)
	left, leave := context.WithCancel(t.Context())
	leave()
	sides := map[string]func(ctx context.Context, x *Request, h http.Header, in io.ReadCloser) ([]byte, error){
		"client": func(ctx context.Context, x *Request, h http.Header, in io.ReadCloser) ([]byte, error) {
			x.SetResponse(&snapshot.UpstreamResponse{Status: 200, Header: h, Body: in})
			// Every Policy that asks gets the one answer.
			_ = x.GateResponse(ctx)
			return x.Reply().Body, x.GateResponse(ctx)
		},
		"leg": func(ctx context.Context, x *Request, h http.Header, in io.ReadCloser) ([]byte, error) {
			l := x.Leg("orders", "")
			defer l.Release()
			l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Response: &http.Response{StatusCode: http.StatusOK, Header: h, Body: in, ContentLength: -1}})
			l.Enter(legPolicy(), phase.OnUpstreamResponseBody, nil)
			b, err := l.Exchange().Message().Body(ctx)
			// The gate of the client response reads the same stream again.
			x.SetResponse(&snapshot.UpstreamResponse{Status: 200, Header: h, Body: io.NopCloser(strings.NewReader(""))})
			_ = x.GateResponse(ctx)
			return b, err
		},
	}
	for _, tc := range []struct {
		name, method, contentType string
		body                      string
		// err ends the body; nil is its end.
		err     error
		ctx     context.Context
		counted uint64
		want    error
	}{
		{name: "whole", contentType: events, body: "data: 1\n\n", counted: 1},
		{name: "no event stream", contentType: plain, body: "data: 1\n\n"},
		{name: "the answer to a HEAD", method: http.MethodHead, contentType: events},
		{name: "over the limit", contentType: events, body: strings.Repeat("x", int(testLimits().MaxResponseBodyBytes)+1), counted: 1, want: filter.ErrTooLarge},
		{name: "past the deadline", contentType: events, err: context.DeadlineExceeded, counted: 1, want: filter.ErrStreamTimeout},
		{name: "cut by the deadline", contentType: events, err: context.Canceled, ctx: timedOut, counted: 1, want: filter.ErrStreamTimeout},
		{name: "cut by a client that left", contentType: events, err: context.Canceled, ctx: left, counted: 1, want: context.Canceled},
		{name: "broken", contentType: events, err: io.ErrUnexpectedEOF, counted: 1, want: io.ErrUnexpectedEOF},
		{name: "another body past the deadline", contentType: plain, err: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "a stream of the API", contentType: lineType, body: "1\n", counted: 1},
		{name: "a stream of the API past the deadline", contentType: lineType, err: context.DeadlineExceeded, counted: 1, want: filter.ErrStreamTimeout},
	} {
		for side, read := range sides {
			t.Run(tc.name+"/"+side, func(t *testing.T) {
				f := newFixture(t)
				rt, counted := eventRoute()
				method := http.MethodGet
				if tc.method != "" {
					method = tc.method
				}
				x := f.routed(serverRequest(method, "/", "", nil), rt)
				defer f.pool.Put(x)
				ctx := tc.ctx
				if ctx == nil {
					ctx = t.Context()
				}
				end := tc.err
				if end == nil {
					end = io.EOF
				}
				got, err := read(ctx, x, http.Header{"Content-Type": {tc.contentType}}, &failingBody{b: strings.NewReader(tc.body), err: end})
				if !errors.Is(err, tc.want) || (tc.want == nil && string(got) != tc.body) {
					t.Errorf("read %q, %v; want %q, %v", got, err, tc.body, tc.want)
				}
				if !errors.Is(tc.want, filter.ErrStreamTimeout) && errors.Is(err, filter.ErrStreamTimeout) {
					t.Errorf("%v is no stream that timed out", err)
				}
				if counted.n != tc.counted {
					t.Errorf("counted %d buffered streams, want %d", counted.n, tc.counted)
				}
			})
		}
	}
}

// TestGatedStepIsNoClientStream checks that the event stream of a composition
// step, which becomes a value and never the client's response, is no buffered
// stream of its Route: it counts nothing and keeps the error of its deadline.
func TestGatedStepIsNoClientStream(t *testing.T) {
	f := newFixture(t)
	rt, counted := eventRoute()
	x := f.routed(serverRequest(http.MethodGet, "/", "", nil), rt)
	defer f.pool.Put(x)
	l := x.Leg("orders", "step")
	defer l.Release()
	l.SetLeg(&filter.Leg{Upstream: "orders", Step: "step", Attempt: 1, Response: &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {sse.MediaType}},
		Body: &failingBody{b: strings.NewReader(""), err: context.DeadlineExceeded}, ContentLength: -1,
	}})
	l.Enter(legPolicy(), phase.OnUpstreamResponseBody, nil)
	if _, err := l.Exchange().Message().Body(t.Context()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, filter.ErrStreamTimeout) {
		t.Errorf("Body() = %v, want the step's own deadline", err)
	}
	if counted.n != 0 {
		t.Errorf("a step counted as %d buffered streams", counted.n)
	}
}

// TestGatedStreamAFilterEnded checks a gated stream that an onChunk Policy
// ended on purpose: what came is the client's whole response, and the Response
// Cache gets no copy of it, as the Upstream had more.
func TestGatedStreamAFilterEnded(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name string
		end  error
		tee  bool
	}{{"ended", stream.ErrEnd, false}, {"whole", io.EOF, true}} {
		rt, _ := eventRoute()
		x := f.routed(serverRequest(http.MethodGet, "/", "", nil), rt)
		x.SetResponse(&snapshot.UpstreamResponse{
			Status: 200, Header: http.Header{"Content-Type": {sse.MediaType}},
			Body: &failingBody{b: strings.NewReader("data: 1\n\n"), err: tc.end},
		})
		if err := x.GateResponse(t.Context()); err != nil {
			t.Fatalf("%s: GateResponse() = %v", tc.name, err)
		}
		size, budget := cachePolicy(x)
		if rep := x.Reply(); string(rep.Body) != "data: 1\n\n" || !rep.Buffered {
			t.Errorf("%s: Reply() = %+v", tc.name, rep)
		}
		if tee := x.Exchange().TeeResponse(1 << 10); (tee != nil) != tc.tee || size.n != 0 || budget.n != 0 {
			t.Errorf("%s: teed %t (skips: size %d, budget %d), want %t", tc.name, tee != nil, size.n, budget.n, tc.tee)
		}
		x.SetFinal(filter.Final{Status: 200}, time.Second)
		f.pool.Put(x)
	}
}
