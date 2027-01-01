// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// lendRequest returns a request on rt whose body is the value of a message.
func (f *fixture) lendRequest(t *testing.T, value []byte, h http.Header, rt *snapshot.Route) *Request {
	t.Helper()
	x := f.routed(serverRequest(http.MethodPost, "/orders.created", "", h), rt)
	if err := x.LendBody(value); err != nil {
		t.Fatalf("LendBody() = %v", err)
	}
	return x
}

// TestLendBody checks the value of a message as the body of its request: two Policies
// read it where it is, CEL reads it decoded, and what one writes in its place is
// reserved and goes to the Forwarder, while the value of the message stays as it is.
func TestLendBody(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	value := []byte(`{"order":4711}`)
	x := f.lendRequest(t, value, jsonHeader(), testRoute("r", snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}))
	for i, name := range []string{"first", "second"} {
		x.Enter(testPolicy(name, i, phase.ClassValidation, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
		b, err := x.Exchange().Message().Body(ctx)
		if err != nil || &b[0] != &value[0] || len(b) != len(value) || cap(b) != len(value) {
			t.Fatalf("the %s Policy reads %q, %v, want the value of the message itself", name, b, err)
		}
	}
	if v := x.Exchange().Vars().Request.Body; v == nil {
		t.Error("request.body is not the decoded value")
	}
	if n := f.dec.n.Load(); n != 1 {
		t.Errorf("the value was decoded %d times, want once", n)
	}
	before := f.bud.Used()
	m := x.Exchange().Message()
	if err := m.SetBody(ctx, []byte(`{"order":4712,"checked":true}`)); err != nil {
		t.Fatal(err)
	}
	if got := f.bud.Used(); got < 32<<10 || before > got {
		t.Errorf("the budget has %d bytes with the body of a Policy, %d before", got, before)
	}
	out := x.Outbound().Body
	if got := string(out.Buffered()); got != `{"order":4712,"checked":true}` || x.hdr.Get("Content-Length") != "29" {
		t.Errorf("the Forwarder sends %q with Content-Length %q", got, x.hdr.Get("Content-Length"))
	}
	if x.BodyRead() != int64(len(value)) {
		t.Errorf("BodyRead() = %d, want the %d bytes of the value", x.BodyRead(), len(value))
	}
	f.pool.Put(x)
	if got := f.bud.Used(); got != 0 || string(value) != `{"order":4711}` {
		t.Errorf("the budget has %d bytes after the request, and the value is %q", got, value)
	}
}

// TestLendBodyOnAnyRoute checks a Route that gates no body: its Policies read none, as
// of one that streams, and a leg can still send the value as often as it has to.
func TestLendBodyOnAnyRoute(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	value := []byte("4711")
	x := f.lendRequest(t, value, nil, testRoute("r", snapshot.BodyNeeds{}))
	defer f.pool.Put(x)
	x.Enter(testPolicy("p", 0, phase.ClassValidation, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	if b, err := x.Exchange().Message().Body(ctx); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("Body() = %q, %v, want ErrNotAvailable", b, err)
	}
	if err := x.Exchange().Message().SetBody(ctx, []byte("x")); !errors.Is(err, filter.ErrNotAvailable) {
		t.Errorf("SetBody() = %v, want ErrNotAvailable", err)
	}
	out := x.Outbound().Body
	for range 2 {
		rc, err := out.Open()
		if err != nil || readAll(t, rc) != "4711" {
			t.Fatalf("Open() = %v, want the value each time", err)
		}
	}
	if !out.Replayable() || out.ContentLength() != 4 || f.bud.Used() != 0 {
		t.Errorf("replayable %v, %d bytes, %d of the budget", out.Replayable(), out.ContentLength(), f.bud.Used())
	}
}

// TestLendBodyRefused checks the values that are no body of a request: one over the
// limit, and one that claims to be JSON and is not, on a Route that reads it.
func TestLendBodyRefused(t *testing.T) {
	needs := snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}
	for _, tc := range []struct {
		name  string
		value []byte
		code  string
	}{
		{"at the limit", make([]byte, testLimits().MaxRequestBodyBytes), ""},
		{"over the limit", make([]byte, testLimits().MaxRequestBodyBytes+1), "RZ-RT-003"},
		{"no JSON", []byte("{"), CodeRequestJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			h := jsonHeader()
			if tc.code == "" {
				h = nil
			}
			x := f.routed(serverRequest(http.MethodPost, "/orders", "", h), testRoute("r", needs))
			defer f.pool.Put(x)
			err := x.LendBody(tc.value)
			got, coded := errcode.CodeOf(err)
			if !coded {
				got = body.Code(err, body.SideRequest)
			}
			if got != tc.code || (err == nil) != (tc.code == "") {
				t.Errorf("LendBody() = %v with code %q, want %q", err, got, tc.code)
			}
			x.Enter(testPolicy("p", 0, phase.ClassValidation, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
			if _, err := x.Exchange().Message().Body(context.Background()); errors.Is(err, filter.ErrNotAvailable) != (tc.code != "") {
				t.Errorf("Body() after it = %v", err)
			}
		})
	}
}

// TestLegWritesOverLentBody checks a Policy of the Upstream: what it writes goes out in
// its attempt alone, and the next attempt and the message have the value as it came.
func TestLegWritesOverLentBody(t *testing.T) {
	f := newFixture(t)
	value := []byte("value of the message")
	x := f.lendRequest(t, value, nil, testRoute("r", snapshot.BodyNeeds{RequestGate: true}))
	l := x.Leg("events", "")
	for attempt := 1; attempt <= 2; attempt++ {
		out := outRequest(t, x, "")
		out.Body = clientValue{ReadCloser: out.Body, BodyHolder: &x.reqBody}
		l.SetLeg(&filter.Leg{Upstream: "events", Attempt: attempt, Request: out})
		l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
		m := l.Exchange().Message()
		b, err := m.Body(context.Background())
		if err != nil || string(b) != string(value) {
			t.Fatalf("attempt %d reads %q, %v", attempt, b, err)
		}
		// A part of the value is as good a body as any.
		if err := m.SetBody(context.Background(), b[:5]); err != nil {
			t.Fatal(err)
		}
		if got := readAll(t, out.Body); got != "value" {
			t.Errorf("attempt %d sends %q", attempt, got)
		}
		held, release, err := out.Body.(snapshot.BodyHolder).Hold()
		if err != nil || string(held) != "value" {
			t.Fatalf("Hold() = %q, %v", held, err)
		}
		release()
	}
	l.Release()
	f.pool.Put(x)
	if got := f.bud.Used(); got != 0 || string(value) != "value of the message" {
		t.Errorf("the budget has %d bytes after the request, and the value is %q", got, value)
	}
}

// TestKnownIdentity checks a sender who signed in before the request: the Router and
// every Policy read who it is, no Policy can bind another one, and the next request
// that uses the same state knows nobody.
func TestKnownIdentity(t *testing.T) {
	f := newFixture(t)
	c := &expr.Consumer{Name: "acme", Tier: "gold"}
	device := &filter.Identity{Method: filter.MethodMTLS, Policy: "devices", Consumer: c, CertSubject: "CN=sensor-7"}
	x := f.pool.Get()
	s := start("/state/sensor-7")
	s.Scheme, s.Identity = "mqtts", device
	x.Begin(serverRequest(http.MethodPost, "/state/sensor-7", "", nil), s)
	v := x.MatchRequest().Vars
	if v.Consumer != c || v.Auth == nil || v.Auth.Method != filter.MethodMTLS || v.Source.ClientCertSubject != "CN=sensor-7" || v.Request.Scheme != "mqtts" {
		t.Errorf("the Router reads consumer %v, auth %+v, subject %q and scheme %q", v.Consumer, v.Auth, v.Source.ClientCertSubject, v.Request.Scheme)
	}
	if x.Exchange().Identity() != device {
		t.Errorf("Identity() = %+v, want that of the device", x.Exchange().Identity())
	}
	if err := x.Exchange().SetIdentity(&filter.Identity{Method: filter.MethodJWT}); !errors.Is(err, filter.ErrSecondBinding) {
		t.Errorf("SetIdentity() = %v, want ErrSecondBinding", err)
	}
	f.pool.Put(x)
	next := f.pool.Get()
	next.Begin(serverRequest(http.MethodGet, "/", "", nil), start("/"))
	defer f.pool.Put(next)
	if v := next.Exchange().Vars(); v.Consumer != nil || v.Auth != nil || v.Source.ClientCertSubject != "" || next.Exchange().Identity() != nil {
		t.Errorf("the next request has consumer %v, auth %v and subject %q", v.Consumer, v.Auth, v.Source.ClientCertSubject)
	}
}
