// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// gateRoute gates the request body, which its CEL fields read.
func gateRoute() *snapshot.Route {
	return testRoute("orders", snapshot.BodyNeeds{RequestGate: true, DecodedJSON: true})
}

// gatedRequest returns a routed Request whose body PrepareBody read.
func (f *fixture) gatedRequest(tb testing.TB, payload string, h http.Header) *Request {
	tb.Helper()
	x := f.routed(serverRequest(http.MethodPost, "/v1/orders", payload, h), gateRoute())
	if err := x.PrepareBody(context.Background()); err != nil {
		tb.Fatalf("PrepareBody() = %v", err)
	}
	return x
}

// TestRequestBodyAvailability checks filter.Message.Body on the client
// request: the gated body in onRequestBody and onRoute, nil for an empty
// one; filter.ErrNotAvailable in onRequestHeaders and for a streamed body.
func TestRequestBodyAvailability(t *testing.T) {
	p := testPolicy("p", 0, phase.ClassValidation, phase.ScopeRoute, 0)
	for _, tc := range []struct {
		name    string
		gate    bool
		payload string
		ph      phase.Phase
		want    string
		err     error
	}{
		{"gated onRequestBody", true, `{"a":1}`, phase.OnRequestBody, `{"a":1}`, nil},
		{"gated onRoute", true, `{"a":1}`, phase.OnRoute, `{"a":1}`, nil},
		{"gated onRequestHeaders", true, `{"a":1}`, phase.OnRequestHeaders, "", filter.ErrNotAvailable},
		{"gated empty", true, "", phase.OnRequestBody, "", nil},
		{"streamed", false, `{"a":1}`, phase.OnRequestBody, "", filter.ErrNotAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			rt := testRoute("r", snapshot.BodyNeeds{RequestGate: tc.gate})
			x := f.routed(serverRequest(http.MethodPost, "/", tc.payload, jsonHeader()), rt)
			defer f.pool.Put(x)
			if err := x.PrepareBody(context.Background()); err != nil {
				t.Fatal(err)
			}
			x.Enter(p, tc.ph, nil)
			b, err := x.Exchange().Message().Body(context.Background())
			if !errors.Is(err, tc.err) || string(b) != tc.want {
				t.Errorf("Body() = %q, %v, want %q, %v", b, err, tc.want, tc.err)
			}
			if tc.payload == "" && tc.err == nil && b != nil {
				t.Errorf("Body() = %q for an empty body, want nil", b)
			}
		})
	}
}

// TestPrepareBodyLimits checks the request gate: a declared length over
// limits.maxRequestBodyBytes is filter.ErrTooLarge before any byte is read
// (413 RZ-RT-003 at once), a longer undeclared body is ErrTooLarge too,
// and a gate the budget cannot cover is filter.ErrBudget (503 RZ-RT-004).
func TestPrepareBodyLimits(t *testing.T) {
	long := strings.Repeat("x", int(testLimits().MaxRequestBodyBytes)+1)
	t.Run("declared", func(t *testing.T) {
		f := newFixture(t)
		r := serverRequest(http.MethodPost, "/", long, nil)
		cb := &closeBody{Reader: strings.NewReader(long)}
		r.Body = cb
		x := f.routed(r, gateRoute())
		defer f.pool.Put(x)
		if err := x.PrepareBody(context.Background()); !errors.Is(err, filter.ErrTooLarge) || body.Code(err, body.SideRequest) != "RZ-RT-003" {
			t.Errorf("PrepareBody() = %v, want ErrTooLarge", err)
		}
		if n := cb.Reader.(*strings.Reader).Len(); n != len(long) {
			t.Errorf("%d bytes read from a body declared over the limit", len(long)-n)
		}
	})
	t.Run("undeclared", func(t *testing.T) {
		f := newFixture(t)
		r := serverRequest(http.MethodPost, "/", long, nil)
		r.ContentLength = -1
		x := f.routed(r, gateRoute())
		defer f.pool.Put(x)
		if err := x.PrepareBody(context.Background()); !errors.Is(err, filter.ErrTooLarge) {
			t.Errorf("PrepareBody() = %v, want ErrTooLarge", err)
		}
	})
	t.Run("budget", func(t *testing.T) {
		f := newFixtureBudget(t, 0)
		x := f.routed(serverRequest(http.MethodPost, "/", "{}", nil), gateRoute())
		defer f.pool.Put(x)
		if err := x.PrepareBody(context.Background()); !errors.Is(err, filter.ErrBudget) {
			t.Errorf("PrepareBody() = %v, want ErrBudget", err)
		}
	})
}

// TestGateBody checks a body the caller read itself: it is the gated
// request body of onRequestBody Policies, CEL and the Forwarder, which may
// rewrite it; one over limits.maxRequestBodyBytes is filter.ErrTooLarge and
// one the budget cannot cover filter.ErrBudget, both with an empty body
// left; and its reservation goes with the request.
func TestGateBody(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	x := f.routed(serverRequest(http.MethodPost, "/", "framed", jsonHeader()), testRoute("r", snapshot.BodyNeeds{StrictJSON: true}))
	if err := x.GateBody(ctx, []byte(`{"a":1}`)); err != nil {
		t.Fatalf("GateBody() = %v", err)
	}
	x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	m := x.Exchange().Message()
	if b, err := m.Body(ctx); err != nil || string(b) != `{"a":1}` {
		t.Errorf("Body() = %q, %v, want the message", b, err)
	}
	if v := x.Exchange().Vars().Request.Body; v == nil {
		t.Error("request.body is not the decoded message")
	}
	if err := m.SetBody(ctx, []byte(`{"b":2}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	if got := string(x.Outbound().Body.Buffered()); got != `{"b":2}` || !x.Outbound().Body.Replayable() {
		t.Errorf("the Forwarder's body = %q, want the rewritten one, replayable", got)
	}
	f.pool.Put(x)
	if used := f.bud.Used(); used != 0 {
		t.Errorf("budget used %d after Put, want 0", used)
	}

	for _, tc := range []struct {
		name  string
		total int64
		size  int64
		err   error
		code  string
	}{
		{"over the limit", 1 << 20, testLimits().MaxRequestBodyBytes + 1, filter.ErrTooLarge, "RZ-RT-003"},
		{"over the budget", 0, 1, filter.ErrBudget, "RZ-RT-004"},
	} {
		f := newFixtureBudget(t, tc.total)
		x := f.routed(serverRequest(http.MethodPost, "/", "", nil), testRoute("r", snapshot.BodyNeeds{}))
		if err := x.GateBody(ctx, make([]byte, tc.size)); !errors.Is(err, tc.err) || body.Code(err, body.SideRequest) != tc.code {
			t.Errorf("%s: GateBody() = %v, want %v, %s", tc.name, err, tc.err, tc.code)
		}
		x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
		if _, err := x.Exchange().Message().Body(ctx); !errors.Is(err, filter.ErrNotAvailable) || x.RequestBody().ContentLength() != 0 {
			t.Errorf("%s: Body() = %v with %d bytes left, want ErrNotAvailable and none", tc.name, err, x.RequestBody().ContentLength())
		}
		f.pool.Put(x)
	}
}

// TestRequestSetBody checks filter.Message.SetBody on the client request:
// the new body replaces the gated one for later Policies and the
// Forwarder, is reserved from the buffer budget (filter.ErrBudget leaves
// the body unchanged), sets Content-Length, removes Content-Encoding and
// the body digests, and invalidates the decoded body and request.body.
func TestRequestSetBody(t *testing.T) {
	f := newFixture(t)
	h := jsonHeader()
	h.Set("Content-Encoding", "identity")
	for _, k := range []string{"Content-Digest", "Repr-Digest", "Digest", "Content-Md5"} {
		h.Set(k, "x")
	}
	x := f.gatedRequest(t, `{"a":1}`, h)
	defer f.pool.Put(x)
	ctx := context.Background()
	x.Enter(testPolicy("tr", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	m := x.Exchange().Message()
	before, err := m.Decoded(ctx)
	if err != nil || nativeOf(t, before) == nil {
		t.Fatalf("Decoded() = %v, %v", before, err)
	}
	if err := m.SetBody(ctx, []byte(`{"b":22}`)); err != nil {
		t.Fatalf("SetBody() = %v", err)
	}
	if b, _ := m.Body(ctx); string(b) != `{"b":22}` {
		t.Errorf("Body() after SetBody = %q", b)
	}
	if got := m.Header().Get("Content-Length"); got != "8" {
		t.Errorf("Content-Length = %q, want 8", got)
	}
	for _, k := range []string{"Content-Encoding", "Content-Digest", "Repr-Digest", "Digest", "Content-Md5"} {
		if _, ok := m.Header()[k]; ok {
			t.Errorf("%s kept after SetBody", k)
		}
	}
	after, err := m.Decoded(ctx)
	if want := map[string]any{"b": "22"}; err != nil || !reflect.DeepEqual(numbersAsText(nativeOf(t, after)), want) {
		t.Errorf("Decoded() after SetBody = %v, %v, want %v", nativeOf(t, after), err, want)
	}
	if v := x.Exchange().Vars().Request.Body; v != after {
		t.Error("request.body is not the new decoded body")
	}
	if got := readAll(t, mustOpen(t, x.Outbound().Body)); got != `{"b":22}` || x.Outbound().Body.ContentLength() != 8 {
		t.Errorf("the Forwarder reads %q", got)
	}

	huge := make([]byte, 2<<20)
	if err := m.SetBody(ctx, huge); !errors.Is(err, filter.ErrBudget) {
		t.Errorf("SetBody(2 MiB) = %v, want ErrBudget", err)
	}
	if b, _ := m.Body(ctx); string(b) != `{"b":22}` {
		t.Errorf("a refused SetBody changed the body to %d bytes", len(b))
	}
	x.Enter(testPolicy("h", 1, phase.ClassTransform, phase.ScopeRoute, 1), phase.OnRequestHeaders, nil)
	if err := x.Exchange().Message().SetBody(ctx, []byte("x")); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("SetBody() in onRequestHeaders = %v, want ErrNotAvailable", err)
	}
}

// TestDecodedRequestBody checks the decoded request body and request.body:
// a JSON body (application/json or +json) decodes once per body version,
// shared by Decoded and CEL; a body that is empty or of another media type is
// not JSON (Decoded returns nil, CEL reads null), and one that claims to be
// JSON and is not strict JSON, has a content coding, or whose Content-Type names
// JSON among several lines or in a list, is filter.ErrInvalidJSON, where CEL
// reads null too; past 4 times the raw limit it is filter.ErrTooLarge and a
// refused charge filter.ErrBudget, and CEL then reads no body (a runtime error).
func TestDecodedRequestBody(t *testing.T) {
	dense := "[" + strings.Repeat("0,", 400) + "0]"
	for _, tc := range []struct {
		name    string
		payload string
		h       http.Header
		json    bool
		null    bool
		err     error
		// calls is how many times the decoder runs: once per body version
		// it has to read, never for a body that cannot be JSON.
		calls int64
	}{
		{"object", `{"a":[1,2]}`, jsonHeader(), true, false, nil, 1},
		{"plus json", `{"a":1}`, http.Header{"Content-Type": {"application/vnd.acme+json; charset=utf-8"}}, true, false, nil, 1},
		{"other media type", `{"a":1}`, http.Header{"Content-Type": {"text/plain"}}, false, true, nil, 0},
		{"two JSON content types", `{"a":1}`, http.Header{"Content-Type": {"application/json", "application/json"}}, false, true, filter.ErrInvalidJSON, 0},
		{"a JSON content type after another", `{"a":1}`, http.Header{"Content-Type": {"text/plain", "application/json"}}, false, true, filter.ErrInvalidJSON, 0},
		{"two other content types", `{"a":1}`, http.Header{"Content-Type": {"text/plain", "text/plain"}}, false, true, nil, 0},
		{"a list with a JSON content type", `{"a":1}`, http.Header{"Content-Type": {"text/plain, application/json"}}, false, true, filter.ErrInvalidJSON, 0},
		{"a list of other content types", `{"a":1}`, http.Header{"Content-Type": {"text/plain, text/html"}}, false, true, nil, 0},
		{"a quoted comma in a parameter", `{"a":1}`, http.Header{"Content-Type": {`application/json; a="x, y"`}}, true, false, nil, 1},
		{"a content coding", `{"a":1}`, http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"deflate"}}, false, true, filter.ErrInvalidJSON, 0},
		{"a content coding of another media type", `{"a":1}`, http.Header{"Content-Type": {"text/plain"}, "Content-Encoding": {"deflate"}}, false, true, nil, 0},
		{"the coding identity", `{"a":1}`, http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"Identity"}}, true, false, nil, 1},
		{"empty with a content coding", "", http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, false, true, nil, 0},
		{"invalid", `{"a":`, jsonHeader(), false, true, filter.ErrInvalidJSON, 1},
		{"a member twice", `{"a":1,"a":2}`, jsonHeader(), false, true, filter.ErrInvalidJSON, 1},
		{"empty", "", jsonHeader(), false, true, nil, 0},
		{"empty with two content types", "", http.Header{"Content-Type": {"application/json", "application/json"}}, false, true, nil, 0},
		{"dense", dense, jsonHeader(), false, false, filter.ErrTooLarge, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			x := f.gatedRequest(t, tc.payload, tc.h)
			defer f.pool.Put(x)
			x.Enter(testPolicy("p", 0, phase.ClassAuthz, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
			ctx := context.Background()
			v, err := x.Exchange().Message().Decoded(ctx)
			if !errors.Is(err, tc.err) || (v != nil) != tc.json {
				t.Fatalf("Decoded() = %v, %v, want JSON %v, error %v", v, err, tc.json, tc.err)
			}
			cel := x.Exchange().Vars().Request.Body
			switch {
			case tc.json && cel != v:
				t.Error("request.body is not the decoded body")
			case tc.null && (cel == nil || !cel.IsNull()):
				t.Errorf("request.body = %v, want null", cel)
			case tc.err != nil && !tc.null && cel != nil:
				t.Errorf("request.body = %v after %v, want none", cel, tc.err)
			}
			_, _ = x.Exchange().Message().Decoded(ctx)
			if n := f.dec.n.Load(); n != tc.calls {
				t.Errorf("decoded %d times, want %d", n, tc.calls)
			}
		})
	}
}

// TestBodyWrittenOverACodedOne checks a body that a Policy writes in place of one
// in a content coding, on the client request and on the response: the coded body
// is no JSON that the Node reads, while the written one, which has no coding, is.
func TestBodyWrittenOverACodedOne(t *testing.T) {
	ctx := t.Context()
	coded := jsonHeader()
	coded.Set("Content-Encoding", "gzip")
	f := newFixture(t)
	req := f.gatedRequest(t, "not JSON as it is", coded)
	defer f.pool.Put(req)
	req.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	resp := f.routed(serverRequest(http.MethodGet, "/", "", nil), testRoute("r", snapshot.BodyNeeds{ResponseGate: true}))
	defer f.pool.Put(resp)
	u, _ := upstreamReply(http.StatusOK, "not JSON as it is")
	u.Header.Set("Content-Encoding", "gzip")
	resp.SetResponse(u)
	responder(resp)
	for name, m := range map[string]filter.Message{"request": req.Exchange().Message(), "response": resp.Exchange().Message()} {
		if v, err := m.Decoded(ctx); v != nil || !errors.Is(err, filter.ErrInvalidJSON) {
			t.Errorf("%s: Decoded() of the coded body = %v, %v, want ErrInvalidJSON", name, v, err)
		}
		if err := m.SetBody(ctx, []byte(`{"a":2}`)); err != nil {
			t.Fatalf("%s: SetBody() = %v", name, err)
		}
		v, err := m.Decoded(ctx)
		if err != nil || !reflect.DeepEqual(numbersAsText(nativeOf(t, v)), map[string]any{"a": "2"}) {
			t.Errorf("%s: Decoded() of the written body = %v, %v", name, v, err)
		}
	}
}

// TestInvalidJSONOfAnEarlierPolicy checks a body that a Policy wrote in place
// of the client's strict JSON: the next Policy, on the client leg and on an
// Upstream leg, learns that it claims to be JSON and is not strict JSON
// (filter.ErrInvalidJSON), where one that names another media type is no
// JSON body at all. Its bytes stay readable, and CEL reads null for both.
func TestInvalidJSONOfAnEarlierPolicy(t *testing.T) {
	ctx := t.Context()
	for name, wrote := range map[string]string{
		"a member twice": `{"role":"user","role":"admin"}`,
		"invalid UTF-8":  "{\"role\":\"\xff\"}",
		"65 levels":      strings.Repeat("[", 65) + strings.Repeat("]", 65),
	} {
		for _, leg := range []bool{false, true} {
			for contentType, want := range map[string]error{"application/json": filter.ErrInvalidJSON, "text/plain": nil} {
				t.Run(fmt.Sprintf("%s/leg=%t/%s", name, leg, contentType), func(t *testing.T) {
					f := newFixture(t)
					x := f.gatedRequest(t, `{"role":"user"}`, jsonHeader()) //nolint:contextcheck // the fixture's requests run on the test's context.
					defer f.pool.Put(x)
					exchange := x.Exchange
					enter := func(position int) {
						x.Enter(testPolicy("p", position, phase.ClassAuthz, phase.ScopeRoute, position), phase.OnRequestBody, nil)
					}
					if leg {
						l := x.Leg("orders", "")
						defer l.Release()
						l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Request: outRequest(t, x, "")})
						exchange = l.Exchange
						enter = func(position int) {
							l.Enter(testPolicy("p", position, phase.ClassTransform, phase.ScopeUpstream, position), phase.OnUpstreamRequest, nil)
						}
					}
					enter(0)
					m := exchange().Message()
					if v, err := m.Decoded(ctx); v == nil || err != nil {
						t.Fatalf("Decoded() of the client's body = %v, %v", v, err)
					}
					if err := m.SetBody(ctx, []byte(wrote)); err != nil {
						t.Fatal(err)
					}
					m.Header()["Content-Type"] = []string{contentType}

					enter(1)
					m = exchange().Message()
					if v, err := m.Decoded(ctx); v != nil || !errors.Is(err, want) {
						t.Errorf("Decoded() = %v, %v, want %v", v, err, want)
					}
					if b, err := m.Body(ctx); string(b) != wrote || err != nil {
						t.Errorf("Body() = %q, %v, want what the first Policy wrote", b, err)
					}
					if v := exchange().Vars().Request.Body; v == nil || !v.IsNull() {
						t.Errorf("request.body = %v, want null", v)
					}
				})
			}
		}
	}
}

// TestDecodedChargesBudget checks that a decoded body is charged to
// limits.maxBufferedBytes at its built size and that a refused charge is
// filter.ErrBudget (503 RZ-RT-004).
func TestDecodedChargesBudget(t *testing.T) {
	// Two increments, no stream share: the gate takes one.
	f := newFixtureBudget(t, 2*body.Increment)
	x := f.gatedRequest(t, `{"a":1}`, jsonHeader())
	defer f.pool.Put(x)
	x.Enter(testPolicy("p", 0, phase.ClassAuthz, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	var other body.Account
	other.Bind(f.bud, body.Gate, 0)
	if err := other.Reserve(1); err != nil {
		t.Fatal(err)
	}
	if _, err := x.Exchange().Message().Decoded(context.Background()); !errors.Is(err, filter.ErrBudget) {
		t.Errorf("Decoded() with a spent budget = %v, want ErrBudget", err)
	}
	other.ReleaseAll()

	g := newFixtureBudget(t, 2*body.Increment)
	y := g.gatedRequest(t, `{"a":1}`, jsonHeader())
	defer g.pool.Put(y)
	y.Enter(testPolicy("p", 0, phase.ClassAuthz, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	usedBefore := g.bud.Used()
	if _, err := y.Exchange().Message().Decoded(context.Background()); err != nil {
		t.Fatal(err)
	}
	if g.bud.Used() <= usedBefore {
		t.Error("the decoded body was not charged to the budget")
	}
}

// TestRequestViewSharedByLegs checks that concurrent legs read the client's
// decoded body as request.body, decoded once (run under -race), and that
// the request body is not decoded for CEL once the response is set.
func TestRequestViewSharedByLegs(t *testing.T) {
	f := newFixture(t)
	x := f.gatedRequest(t, `{"sku":"a-1"}`, jsonHeader())
	defer f.pool.Put(x)
	p := testPolicy("tr", 0, phase.ClassTransform, phase.ScopeUpstream, 0)
	var wg sync.WaitGroup
	for range 8 {
		l := x.Leg("inventory", "s")
		wg.Go(func() {
			defer l.Release()
			l.SetLeg(&filter.Leg{Upstream: "inventory", Attempt: 1, Request: &http.Request{Header: http.Header{}}})
			l.Enter(p, phase.OnUpstreamRequest, nil)
			v := l.Exchange().Vars().Request.Body
			if got := nativeOf(t, v); !reflect.DeepEqual(got, map[string]any{"sku": "a-1"}) {
				t.Errorf("leg request.body = %v", got)
			}
		})
	}
	wg.Wait()
	if n := f.dec.n.Load(); n != 1 {
		t.Errorf("decoded %d times for 8 legs, want once", n)
	}

	y := f.gatedRequest(t, `{"a":1}`, jsonHeader())
	defer f.pool.Put(y)
	y.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}})
	y.Enter(p, phase.OnResponse, nil)
	if y.Exchange().Vars().Request.Body != nil || f.dec.n.Load() != 1 {
		t.Error("the request body was decoded for CEL after the response was set")
	}
}

// numbersAsText turns decoded JSON numbers into their text, for
// comparisons.
func numbersAsText(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = numbersAsText(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = numbersAsText(e)
		}
		return out
	case interface{ String() string }:
		return t.String()
	default:
		return v
	}
}

// mustOpen opens rb for one attempt; the reader closes with the test.
func mustOpen(tb testing.TB, rb snapshot.RequestBody) io.Reader {
	tb.Helper()
	rd, err := rb.Open()
	if err != nil {
		tb.Fatalf("Open() = %v", err)
	}
	tb.Cleanup(func() { _ = rd.Close() })
	return rd
}
