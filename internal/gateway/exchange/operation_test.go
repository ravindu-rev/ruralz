// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// operationOf returns a started exchange for an operation of session, a POST of
// payload.
func (f *fixture) operationOf(session *Request, payload string, at time.Time) *Request {
	r := session.hreq.WithContext(session.hreq.Context())
	posted := serverRequest(http.MethodPost, "/", payload, jsonHeader())
	r.Method, r.Header, r.Body, r.ContentLength = posted.Method, posted.Header, posted.Body, posted.ContentLength
	x := f.pool.Get()
	x.BeginOperation(session, r, at)
	return x
}

// TestBeginOperation checks what an operation has of the session that carries it:
// the client with its identity, the Route, and the path and the query the
// session's Policies left. Its method, header section, body, time and what
// Policies keep and charge are its own.
func TestBeginOperation(t *testing.T) {
	f := newFixture(t)
	rt := testRoute("graph", snapshot.BodyNeeds{RequestGate: true})
	h := http.Header{"Authorization": {"Bearer a"}, "Upgrade": {"websocket"}}
	session := f.begin(serverRequest(http.MethodGet, "/graph/v1?tenant=a&x=1", "", h))
	defer f.pool.Put(session)
	session.SetRoute(rt, []expr.Param{{Name: "version", Value: "v1"}})
	who := &filter.Identity{Method: filter.MethodMTLS, Consumer: &expr.Consumer{Name: "acme"}, CertSubject: "CN=acme"}
	if err := session.Exchange().SetIdentity(who); err != nil {
		t.Fatal(err)
	}
	p := testPolicy("q", 0, phase.ClassAdmission, phase.ScopeRoute, 0)
	session.Enter(p, phase.OnRequestHeaders, nil)
	m := session.Exchange().Message()
	m.SetPath("/forwarded")
	m.EditQuery(httpfield.SetParam("tenant", "b"))
	session.hdr.Del("Authorization")
	*session.Exchange().PolicyState() = "of the session"
	if _, first := session.Exchange().Charge(filter.Counter{Quota: "q"}); !first {
		t.Fatal("the session does not charge first")
	}

	at := testStart().Add(time.Minute)
	op := f.operationOf(session, `{"query":"{a}"}`, at)
	defer f.pool.Put(op)
	if err := op.PrepareBody(t.Context()); err != nil {
		t.Fatal(err)
	}
	op.Enter(p, phase.OnRequestBody, nil)
	x := op.Exchange()
	if x.Method() != http.MethodPost || x.Host() != "api.example.com" || x.Scheme() != "https" || x.Listener() != "public" || !x.Now().Equal(at) {
		t.Errorf("the operation is %s %s://%s on %s at %s, want a POST of its own time to the session's host", x.Method(), x.Scheme(), x.Host(), x.Listener(), x.Now())
	}
	if x.Path() != "/graph/v1" || x.Message().Path() != "/forwarded" || x.Message().RawQuery() != "tenant=b&x=1" || op.Outbound().Written.String() != session.Outbound().Written.String() {
		t.Errorf("path %q, forwarded %q with %q, written %q; want those of the session", x.Path(), x.Message().Path(), x.Message().RawQuery(), op.Outbound().Written.String())
	}
	if x.Identity() != who || x.Source() != session.src || x.TLS() != session.tls || x.RequestID() != session.requestID() {
		t.Error("the operation is not from the session's client")
	}
	if got := x.Received(); !got.Authorized || got.ContentLength != 15 || got.Internal {
		t.Errorf("Received = %+v, want an authorized request with a body of 15 bytes", got)
	}
	if h := x.Header(); len(h) != 1 || h.Get("Content-Type") == "" {
		t.Errorf("header = %v, want its own", h)
	}
	if b, err := x.Message().Body(t.Context()); err != nil || string(b) != `{"query":"{a}"}` {
		t.Errorf("Body = %q, %v, want the operation's", b, err)
	}
	v := x.Vars()
	if v.Consumer == nil || v.Consumer.Name != "acme" || v.Source.ClientCertSubject != "CN=acme" || v.Request.Method != http.MethodPost || v.Request.Path != "/forwarded" ||
		v.Request.Query()["tenant"] != "b" || !slices.Equal(v.Request.PathParams, []expr.Param{{Name: "version", Value: "v1"}}) || v.Route != rt.View || !v.Now.Equal(at) {
		t.Errorf("CEL sees %+v from %+v, want the operation from the session's client", v.Request, v.Consumer)
	}
	if *x.PolicyState() != nil {
		t.Errorf("PolicyState = %v, want nothing of the session", *x.PolicyState())
	}
	if _, first := x.Charge(filter.Counter{Quota: "q"}); !first {
		t.Error("the operation does not charge a quota that the session charged")
	}
	if _, err := x.Internal(t.Context(), &filter.InternalRequest{}); err == nil {
		t.Error("an operation makes an internal request")
	}
}

// TestEndOperation checks that the record of a session tells what the Policies of
// its operations did, the first in request order as its short-circuit, and that a
// rejected operation does not reject the session.
func TestEndOperation(t *testing.T) {
	f := newFixture(t)
	session := f.routed(serverRequest(http.MethodGet, "/graph", "", nil), testRoute("graph", snapshot.BodyNeeds{}))
	defer f.pool.Put(session)
	early, late := testPolicy("early", 0, phase.ClassAdmission, phase.ScopeRoute, 0), testPolicy("late", 1, phase.ClassCustom, phase.ScopeRoute, 1)
	for _, p := range []*snapshot.Policy{late, early} {
		op := f.operationOf(session, "", testStart())
		op.RecordShortCircuit(p, phase.OnRequestBody, http.StatusTooManyRequests)
		op.RecordFailure(p, phase.OnChunk, v1alpha1.FailureModeOpen)
		if !op.Rejected() {
			t.Error("a denied operation is not rejected")
		}
		session.EndOperation(op)
		f.pool.Put(op)
	}
	if name, ph, status, ok := session.ShortCircuit(); !ok || name != "early" || ph != phase.OnRequestBody || status != http.StatusTooManyRequests {
		t.Errorf("ShortCircuit = %s in %s with %d, %t, want early's 429", name, ph, status, ok)
	}
	var names []string
	for _, e := range session.FailureModes() {
		names = append(names, e.Policy)
	}
	if want := []string{"late", "early"}; !slices.Equal(names, want) {
		t.Errorf("FailureModes = %v, want %v", names, want)
	}
	if session.Rejected() {
		t.Error("the session is rejected with one of its operations")
	}
}

// TestLiveResponseIsNotTheCaches checks that the header section before the events of
// a subscription is no leg response: the Response Cache has nothing to keep or to
// drop because of it, unlike of a response as a whole.
func TestLiveResponseIsNotTheCaches(t *testing.T) {
	for _, tt := range []struct {
		name   string
		live   bool
		status int
	}{{"a whole response", false, http.StatusOK}, {"the beginning of events", true, 0}} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			x := f.routed(serverRequest(http.MethodPost, "/graph", "", nil), testRoute("graph", snapshot.BodyNeeds{ResponseTee: true}))
			defer f.pool.Put(x)
			x.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{"X-A": {"1"}}, Live: tt.live})
			x.Enter(nil, phase.OnResponse, nil)
			if status, h := x.Exchange().LegResponse(); status != tt.status || (h != nil) == tt.live || x.Exchange().Final().LegStatus != tt.status {
				t.Errorf("LegResponse = %d %v, want status %d", status, h, tt.status)
			}
			if m := x.Exchange().Message(); m.Status() != http.StatusOK || m.Header().Get("X-A") != "1" {
				t.Errorf("the response is %d %v, want the 200 for the Policies", m.Status(), m.Header())
			}
		})
	}
}

// TestGateResult checks the one result of an operation as the body of its response:
// onResponse Policies read it where it is, decoded once somebody asks, and what they make
// of it is the reply. It takes the budget and the cap of a response body, and goes with
// the operation.
func TestGateResult(t *testing.T) {
	const text = `{"data":{"total":3}}`
	result := func(t *testing.T, f *fixture, b []byte) (*Request, error) {
		t.Helper()
		x := f.routed(serverRequest(http.MethodPost, "/graph", "", nil), testRoute("graph", snapshot.BodyNeeds{ResponseGate: true}))
		t.Cleanup(func() {
			f.pool.Put(x)
			if n := f.bud.Used(); n != 0 {
				t.Errorf("%d bytes stay reserved behind the operation", n)
			}
		})
		x.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: jsonHeader(), Upstream: "reviews", Live: true})
		return x, x.GateResult(t.Context(), b)
	}
	read := func(t *testing.T, f *fixture) (*Request, []byte) {
		t.Helper()
		// It may stand in an array that is far longer, which is not its own.
		b := append(make([]byte, 0, 3*body.Increment), text...)
		x, err := result(t, f, b)
		if err != nil {
			t.Fatal(err)
		}
		if n := f.bud.Used(); n != body.Increment {
			t.Errorf("%d bytes are reserved for a result of %d, want one increment", n, len(b))
		}
		responder(x)
		return x, b
	}
	t.Run("read", func(t *testing.T) {
		x, b := read(t, newFixture(t))
		m := x.Exchange().Message()
		got, err := m.Body(t.Context())
		if err != nil || len(got) != len(b) || &got[0] != &b[0] {
			t.Errorf("Body = %q, %v, want the result itself", got, err)
		}
		if v, err := m.Decoded(t.Context()); err != nil || x.Exchange().Vars().Response.Body != v {
			t.Errorf("Decoded = %v, %v, want what CEL reads", v, err)
		}
		if r := x.Reply(); !r.Buffered || r.Generated || r.Status != http.StatusOK || &r.Body[0] != &b[0] {
			t.Errorf("Reply = %+v, want the result itself", r)
		}
	})
	t.Run("rewritten", func(t *testing.T) {
		x, _ := read(t, newFixture(t))
		if err := x.Exchange().Message().SetBody(t.Context(), []byte(`{"data":{}}`)); err != nil {
			t.Fatal(err)
		}
		if r := x.Reply(); string(r.Body) != `{"data":{}}` || !r.Buffered || r.Generated {
			t.Errorf("Reply = %+v with %s", r, r.Body)
		}
	})
	t.Run("replaced", func(t *testing.T) {
		x, _ := read(t, newFixture(t))
		x.Exchange().ReplaceResponse(&filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012"})
		if r := x.Reply(); !r.Generated || r.Status != http.StatusBadGateway || r.Code != "RZ-RT-012" || len(r.Body) != 0 {
			t.Errorf("Reply = %+v", r)
		}
	})
	t.Run("another result", func(t *testing.T) {
		// Nothing of the first one shows through.
		f := newFixture(t)
		x, _ := read(t, f)
		if _, err := x.Exchange().Message().Decoded(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := x.GateResult(t.Context(), []byte(`{"data":null}`)); err != nil {
			t.Fatal(err)
		}
		v, err := x.Exchange().Message().Decoded(t.Context())
		if err != nil || !reflect.DeepEqual(nativeOf(t, v), map[string]any{"data": nil}) {
			t.Errorf("Decoded = %v, %v, want the second result", nativeOf(t, v), err)
		}
	})
	for _, tt := range []struct {
		name string
		room int64
		size int64
		err  error
		code string
	}{
		{"over the cap", 1 << 20, testLimits().MaxResponseBodyBytes + 1, filter.ErrTooLarge, "RZ-UP-010"},
		{"without room", 16, 17, filter.ErrBudget, "RZ-RT-004"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x, err := result(t, newFixtureBudget(t, tt.room), make([]byte, tt.size))
			if !errors.Is(err, tt.err) || body.Code(err, body.SideResponse) != tt.code {
				t.Errorf("GateResult = %v, want %s", err, tt.code)
			}
			responder(x)
			if r := x.Reply(); len(r.Body) != 0 {
				t.Errorf("Reply has a body of %d bytes", len(r.Body))
			}
		})
	}
}
