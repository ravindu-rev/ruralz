// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// TestQueryWrittenByPolicies checks what the message of a request keeps of its
// query string: the query as Policies left it, and apart from it the
// parameters that they wrote (snapshot.Outbound.Written), whatever the client
// sent under the same name and with the same value.
func TestQueryWrittenByPolicies(t *testing.T) {
	const client = "tenant=acme&x=%7e1&tenant=b"
	for _, tt := range []struct {
		name          string
		write         func(m filter.Message)
		want, written string
	}{
		{"nothing", func(filter.Message) {}, client, ""},
		{"a parameter that the client sent, set to its value", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("x", "~1"))
		}, "tenant=acme&x=~1&tenant=b", "x=~1"},
		{"a parameter that the client sent twice, set to its first value", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("tenant", "acme"))
		}, "tenant=acme&x=%7e1", "tenant=acme"},
		{"a parameter set to another value", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("tenant", "c d"))
		}, "tenant=c%20d&x=%7e1", "tenant=c%20d"},
		{"a parameter that the client did not send", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("key", "1"))
		}, client + "&key=1", "key=1"},
		{"a value beside those of the client", func(m filter.Message) {
			m.EditQuery(httpfield.AddParam("tenant", "acme"))
		}, client + "&tenant=acme", "tenant=acme"},
		{"a parameter removed", func(m filter.Message) {
			m.EditQuery(httpfield.RemoveParam("tenant"))
		}, "x=%7e1", ""},
		{"a parameter that nobody has removed", func(m filter.Message) {
			m.EditQuery(httpfield.RemoveParam("y"))
		}, client, ""},
		{"a parameter that an earlier Policy wrote removed", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("tenant", "c"), httpfield.SetParam("key", "1"))
			m.EditQuery(httpfield.RemoveParam("tenant"))
		}, "x=%7e1&key=1", "key=1"},
		{"a parameter that two Policies set", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("key", "1"))
			m.EditQuery(httpfield.SetParam("key", "2"), httpfield.SetParam("x", "3"))
		}, "tenant=acme&x=3&tenant=b&key=2", "key=2&x=3"},
		{"the whole query replaced", func(m filter.Message) {
			m.EditQuery(httpfield.SetParam("key", "1"))
			m.SetRawQuery("tenant=b&&y")
		}, "tenant=b&&y", "tenant=b&&y"},
		{"the whole query replaced by itself and edited", func(m filter.Message) {
			m.SetRawQuery(m.RawQuery())
			m.EditQuery(httpfield.RemoveParam("x"), httpfield.AddParam("key", "1"))
		}, "tenant=acme&tenant=b&key=1", "tenant=acme&tenant=b&key=1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			x := f.routed(serverRequest(http.MethodGet, "/v1?"+client, "", nil), testRoute("r", snapshot.BodyNeeds{}))
			defer f.pool.Put(x)
			x.Enter(testPolicy("tr", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
			m := x.Exchange().Message()
			tt.write(m)
			if got := m.RawQuery(); got != tt.want {
				t.Errorf("RawQuery() = %q, want %q", got, tt.want)
			}
			if got := x.Exchange().Vars().Request.RawQuery(); got != tt.want {
				t.Errorf("CEL reads the query %q, want %q", got, tt.want)
			}
			if got := x.Outbound().Written.String(); got != tt.written {
				t.Errorf("Outbound().Written = %q, want %q", got, tt.written)
			}
			if got := x.Exchange().Received().RawQuery; got != client {
				t.Errorf("Received().RawQuery = %q, want what the client sent", got)
			}
		})
	}
}

// TestQueryWrittenEndsWithRequest checks that nothing a Policy wrote outlives
// its request in the pooled exchange, and that an edit which changes nothing
// keeps the parsed query CEL holds.
func TestQueryWrittenEndsWithRequest(t *testing.T) {
	f := newFixture(t)
	x := f.begin(serverRequest(http.MethodGet, "/v1?a=1", "", nil))
	x.Enter(testPolicy("tr", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
	parsed := x.req.Query()
	x.Exchange().Message().EditQuery(httpfield.SetParam("a", "1"), httpfield.RemoveParam("b"))
	if again := x.req.Query(); reflect.ValueOf(again).Pointer() != reflect.ValueOf(parsed).Pointer() {
		t.Error("an edit that changes nothing drops the parsed query")
	}
	if got := x.Outbound().Written.String(); got != "a=1" {
		t.Errorf("Written = %q, want a=1", got)
	}
	f.pool.Put(x)
	if got := x.written.String(); got != "" {
		t.Errorf("a pooled exchange holds %q", got)
	}
}

// TestLegQueryEdits checks EditQuery of an attempt: the outgoing request and
// the leg's request.query change, and neither the client request nor what its
// Policies wrote does.
func TestLegQueryEdits(t *testing.T) {
	f := newFixture(t)
	x := f.begin(serverRequest(http.MethodGet, "/v1?a=1", "", nil))
	defer f.pool.Put(x)
	l := x.Leg("orders", "")
	defer l.Release()
	out := &http.Request{Header: http.Header{}, URL: &url.URL{Scheme: "http", Host: "10.0.0.1", Path: "/v1", RawQuery: "a=1&b=2"}}
	l.SetLeg(&filter.Leg{Upstream: "orders", Attempt: 1, Request: out})
	l.Enter(legPolicy(), phase.OnUpstreamRequest, nil)
	m := l.Exchange().Message()
	m.EditQuery(httpfield.SetParam("a", "9"), httpfield.RemoveParam("b"), httpfield.AddParam("c", "3"))
	if want := "a=9&c=3"; out.URL.RawQuery != want || m.RawQuery() != want || l.Exchange().Vars().Request.Query()["c"] != "3" {
		t.Errorf("the outgoing query is %q, the message's %q, want %q", out.URL.RawQuery, m.RawQuery(), want)
	}
	if x.req.RawQuery() != "a=1" || x.Outbound().Written.String() != "" {
		t.Errorf("a leg's edit reached the client request: query %q, written %q", x.req.RawQuery(), x.Outbound().Written.String())
	}
	l.Enter(legPolicy(), phase.OnUpstreamResponseHeaders, nil)
	l.Exchange().Message().EditQuery(httpfield.SetParam("a", "8"))
	x.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}})
	x.Enter(testPolicy("p", 0, phase.ClassTransform, phase.ScopeRoute, 0), phase.OnResponse, nil)
	x.Exchange().Message().EditQuery(httpfield.SetParam("a", "8"))
	if out.URL.RawQuery != "a=9&c=3" || x.req.RawQuery() != "a=1" {
		t.Errorf("an edit of a response changed a query: %q, %q", out.URL.RawQuery, x.req.RawQuery())
	}
}
