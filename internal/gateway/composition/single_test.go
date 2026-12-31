// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// inner reads what stands between the first < and the first > of a body. One
// that ends in ! is partial, one that ends in + has a value of its own, one in
// which nothing stands so is refused, and one that ends in ? panics.
func inner(b []byte, m jsonval.Budget) (Answer, error) {
	_, rest, ok := bytes.Cut(b, []byte("<"))
	value, end, closed := bytes.Cut(rest, []byte(">"))
	switch {
	case !ok || !closed:
		return Answer{}, errors.New("nothing to read")
	case bytes.HasSuffix(end, []byte("?")):
		panic("read")
	case bytes.HasSuffix(end, []byte("+")):
		held := jsonval.AllocSize(2*int64(len(value)), false)
		if err := m.Reserve(held); err != nil {
			return Answer{}, err
		}
		return Answer{Value: bytes.Repeat(value, 2), Held: held}, nil
	default:
		return Answer{Value: value, Partial: bytes.HasSuffix(end, []byte("!"))}, nil
	}
}

// single returns a Composition of one leg to a, whose answer inner reads.
func (f *fixture) single() *Composition {
	return f.e.Single(Single{Route: "r", Leg: f.leg("a"), Method: http.MethodPost, Path: "/graphql", Read: inner, Limits: f.limits})
}

// TestSingle checks what a Composition of one leg asks for and what it answers:
// the method and path of whoever made it, without the client's query, and what
// Read finds in the body, held until the response is closed, under the header
// fields of a merged response.
func TestSingle(t *testing.T) {
	for _, tt := range []struct {
		name, body, want string
		partial          bool
	}{
		{"a part of the body", `{"data":<{"id": 1}>}`, `{"id": 1}`, false},
		{"a value of its own", `<[1]>+`, `[1][1]`, false},
		{"a partial value", `<null>!`, `null`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a")
			f.leg("a").fn = answer(func() *snapshot.UpstreamResponse {
				r := jsonResp(http.StatusOK, tt.body)
				r.Header["Cache-Control"] = []string{"public, max-age=60"}
				r.Header["Cdn-Cache-Control"] = []string{"no-store"}
				r.Header["X-Accel-Expires"] = []string{"20"}
				r.Header["Vary"] = []string{"Accept"}
				r.Header["Etag"] = []string{`"v1"`}
				return r
			})
			resp, err := f.single().Forward(t.Context(), f.outbound(exchange(http.MethodGet, "/v1/products/1", "tag=a"), ""))
			if err != nil {
				t.Fatal(err)
			}
			want := http.Header{
				"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(tt.want))},
				"Cache-Control": {"public, max-age=60"}, "Cdn-Cache-Control": {"no-store"}, "X-Accel-Expires": {"20"}, "Vary": {"Accept"},
			}
			if tt.partial {
				want["Ruralz-Partial"] = []string{"true"}
			}
			if resp.Status != http.StatusOK || resp.Partial != tt.partial || resp.Upstream != "a" || !reflect.DeepEqual(resp.Header, want) {
				t.Errorf("answered %d %v (partial %v, Upstream %q), want 200 %v", resp.Status, resp.Header, resp.Partial, resp.Upstream, want)
			}
			if f.budget.Used() < int64(len(tt.want)) {
				t.Errorf("%d bytes are reserved for the %d of the open body", f.budget.Used(), len(tt.want))
			}
			if got := read(t, resp); got != tt.want {
				t.Errorf("body = %s, want %s", got, tt.want)
			}
			if n := f.budget.Used(); n != 0 {
				t.Errorf("%d bytes stay reserved for a closed body", n)
			}
			calls := f.leg("a").list()
			if len(calls) != 1 {
				t.Fatalf("the leg ran %d times, want once", len(calls))
			}
			target := upstream.Target{Method: http.MethodPost, Path: "/graphql", MaxBodyBytes: f.limits.MaxResponseBodyBytes}
			if c := calls[0]; c.target != target || c.sendsBody || !c.readable || !c.unconditional {
				t.Errorf("the leg got %+v (client body %v, readable %v, unconditional %v), want %+v without the body and the preconditions, readable", c.target, c.sendsBody, c.readable, c.unconditional, target)
			}
		})
	}
}

// TestSingleNoStore checks the answer that no cache may give to another request: it has
// no-store and none of the fields on caching of the response, neither those for some
// caches alone nor Vary, and is else that of any Composition of one leg.
func TestSingleNoStore(t *testing.T) {
	f := newFixture(t, "a")
	f.leg("a").fn = answer(func() *snapshot.UpstreamResponse {
		r := jsonResp(http.StatusOK, `<1>!`)
		for name, value := range map[string]string{
			"Cache-Control": "public, max-age=60", "Cdn-Cache-Control": "max-age=60", "Surrogate-Control": "max-age=60",
			"Edge-Control": "max-age=60", "X-Accel-Expires": "60", "Expires": "Thu, 01 Jan 2099 00:00:00 GMT", "Vary": "Accept",
		} {
			r.Header[name] = []string{value}
		}
		return r
	})
	c := f.e.Single(Single{Route: "r", Leg: f.leg("a"), Method: http.MethodPost, Path: "/graphql", Read: inner, NoStore: true, Limits: f.limits})
	resp, err := c.Forward(t.Context(), f.outbound(exchange(http.MethodGet, "/v1/products/1", ""), ""))
	if err != nil {
		t.Fatal(err)
	}
	want := http.Header{"Content-Type": {"application/json"}, "Content-Length": {"1"}, "Cache-Control": {"no-store"}, "Ruralz-Partial": {"true"}}
	if got := read(t, resp); got != "1" || resp.Status != http.StatusOK || resp.Upstream != "a" || !reflect.DeepEqual(resp.Header, want) {
		t.Errorf("answered %d %v %s (Upstream %q), want 200 %v 1", resp.Status, resp.Header, got, resp.Upstream, want)
	}
}

// TestSingleFails checks that the one leg fails as a step that merges does,
// optional never, and leaves nothing reserved or open.
func TestSingleFails(t *testing.T) {
	limit := strings.Repeat(" ", 64<<10)
	big := strings.Repeat("1", 40<<10)
	unread := func(r *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
		delete(r.Header, "Content-Length")
		return r
	}
	for _, tt := range []struct {
		name   string
		resp   *snapshot.UpstreamResponse
		err    error
		budget int64
		code   string
		// generated is the status of a response in place of an error.
		generated int
	}{
		{name: "another status", resp: jsonResp(http.StatusBadRequest, `<1>`), code: CodeStepStatus},
		{name: "a redirect", resp: jsonResp(http.StatusFound, `<1>`), code: CodeStepStatus},
		{name: "no body", resp: jsonResp(http.StatusOK, ``), code: CodeStepFailed},
		{name: "a status without a body", resp: &snapshot.UpstreamResponse{Status: http.StatusNoContent, Header: http.Header{}, Body: newBody("")}, code: CodeStepFailed},
		{name: "no JSON type", resp: respWith(http.StatusOK, http.Header{"Content-Type": {"text/html"}}, `<1>`), code: CodeStepFailed},
		{name: "no type", resp: respWith(http.StatusOK, http.Header{}, `<1>`), code: CodeStepFailed},
		{name: "a body that is refused", resp: jsonResp(http.StatusOK, `1`), code: CodeStepFailed},
		{name: "a body that breaks its reader", resp: jsonResp(http.StatusOK, `<1>?`), code: CodeStepFailed},
		{name: "a declared body over the limit", resp: jsonResp(http.StatusOK, `<1>`+limit), code: CodeStepFailed},
		{name: "a body over the limit", resp: unread(jsonResp(http.StatusOK, `<1>`+limit)), code: CodeStepFailed},
		{name: "no memory for the body", resp: jsonResp(http.StatusOK, `<1>`), budget: 1, code: CodeBudget},
		{name: "no memory for a value of its own", resp: jsonResp(http.StatusOK, `<`+big+`>+`), budget: 100 << 10, code: CodeBudget},
		{name: "a leg that fails", err: &upstream.LegError{Upstream: "a", Endpoint: "e", Attempts: 2, Err: codedErr("RZ-UP-007")}, code: "RZ-UP-007"},
		{name: "a leg that fails without a code", err: errors.New("no variable"), code: CodeStepFailed},
		{name: "the refusal of a Policy", resp: &snapshot.UpstreamResponse{Generated: &filter.Response{Status: http.StatusUnauthorized, Code: "RZ-AUTH-020"}}, generated: http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a")
			if tt.budget != 0 {
				f.budget = body.NewBudget(tt.budget, nil)
				f.e = New(Deps{Clock: f.clk, Budget: f.budget})
			}
			f.leg("a").fn = func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) { return tt.resp, tt.err }
			resp, err := f.single().Forward(t.Context(), f.outbound(exchange(http.MethodGet, "/v1", ""), ""))
			switch {
			case tt.generated != 0:
				if err != nil || resp.Generated == nil || resp.Status != tt.generated {
					t.Errorf("Forward = %+v, %v, want the response of the Policy", resp, err)
				}
			case resp != nil || codeOf(err) != tt.code:
				t.Errorf("Forward = %+v, %v, want %s", resp, err, tt.code)
			}
			if n := f.budget.Used(); n != 0 {
				t.Errorf("%d bytes stay reserved", n)
			}
			if tt.resp != nil && tt.resp.Body != nil && !tt.resp.Body.(*trackedBody).closed.Load() {
				t.Error("the body of the leg stays open")
			}
		})
	}
}
