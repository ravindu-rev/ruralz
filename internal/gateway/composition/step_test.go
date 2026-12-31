// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestStepRequest checks what each step sends
// (docs/architecture/03-data-plane.md "Composition engine"): the method is
// the step's, else the incoming one; the target is the path or the
// pathExpression result, whose first "?" starts the raw query, sent as
// is, the client's raw query being forwarded without one; a step whose
// method is the incoming one sends the client body and any other none;
// the step's maxBodyBytes caps its leg.
func TestStepRequest(t *testing.T) {
	post := stepTo("post", "a", "/audit")
	post.Method = http.MethodPost
	put := stepTo("put", "a", "/same")
	put.Method = http.MethodPut
	tests := []struct {
		name               string
		step               v1alpha1.CompositionStep
		method, path, rawQ string
		sendsBody          bool
	}{
		{"literal path forwards the client query", stepTo("s", "a", "/orders/1"), http.MethodPut, "/orders/1", "tag=a&tag=b", true},
		{"literal path with its own query", stepTo("s", "a", "/orders?expand=items&x=%41"), http.MethodPut, "/orders", "expand=items&x=%41", true},
		{"literal path with an empty query", stepTo("s", "a", "/orders?"), http.MethodPut, "/orders", "", true},
		{"pathExpression without a query", v1alpha1.CompositionStep{Name: "s", Upstream: "a", PathExpression: `"/orders/" + request.pathParams.id`}, http.MethodPut, "/orders/42", "tag=a&tag=b", true},
		{"pathExpression with a query", v1alpha1.CompositionStep{Name: "s", Upstream: "a", PathExpression: `"/stock?order=" + request.pathParams.id + "&q=a b"`}, http.MethodPut, "/stock", "order=42&q=a b", true},
		{"another method sends no body", post, http.MethodPost, "/audit", "tag=a&tag=b", false},
		{"the incoming method set explicitly sends the body", put, http.MethodPut, "/same", "tag=a&tag=b", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a")
			comp := f.compile(composition(v1alpha1.CompositionModeSequential, tt.step))
			x := exchange(http.MethodPut, "/v1/orders/42", "tag=a&tag=b", expr.Param{Name: "id", Value: "42", Raw: "42"})
			resp, err := comp.Forward(t.Context(), f.outbound(x, `{"order":42}`))
			if err != nil {
				t.Fatal(err)
			}
			read(t, resp)
			calls := f.leg("a").list()
			if len(calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(calls))
			}
			c := calls[0]
			if c.target.Method != tt.method || c.target.Path != tt.path || c.target.RawQuery != tt.rawQ || c.target.Step != "s" && c.target.Step != tt.step.Name {
				t.Errorf("target = %+v, want %s %s ? %q", c.target, tt.method, tt.path, tt.rawQ)
			}
			if c.sendsBody != tt.sendsBody || (tt.sendsBody && c.body != `{"order":42}`) {
				t.Errorf("sends body = %v (%q), want %v", c.sendsBody, c.body, tt.sendsBody)
			}
			if c.target.MaxBodyBytes != 64<<10 {
				t.Errorf("leg MaxBodyBytes = %d, want the step's share", c.target.MaxBodyBytes)
			}
		})
	}
}

// TestStepReadable checks that a step whose body the engine reads, for the merge
// or for a later step, asks its Upstream for a response the Node can read,
// whatever the client takes (docs/architecture/03-data-plane.md "Composition
// engine"), and that a step whose response goes to the client does not.
func TestStepReadable(t *testing.T) {
	merging := stepTo("s", "a", "/s")
	merging.Group = "s"
	reader := v1alpha1.CompositionStep{Name: "t", Upstream: "b", PathExpression: `"/t/" + string(steps.s.body.id)`}
	for _, tt := range []struct {
		name  string
		comp  *v1alpha1.Composition
		first bool
	}{
		{"a step of an aggregate", composition(v1alpha1.CompositionModeAggregate, stepTo("s", "a", "/s")), true},
		{"a step that merges", composition(v1alpha1.CompositionModeSequential, merging), true},
		{"a step that a later one reads", composition(v1alpha1.CompositionModeSequential, stepTo("s", "a", "/s"), reader), true},
		{"a step whose response is the answer", composition(v1alpha1.CompositionModeSequential, stepTo("s", "a", "/s")), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a", "b")
			f.leg("a").fn = answer(func() *snapshot.UpstreamResponse { return jsonResp(http.StatusOK, `{"id":1}`) })
			resp, err := f.forward(f.compile(tt.comp))
			if err != nil {
				t.Fatal(err)
			}
			read(t, resp)
			if c := f.leg("a").list()[0]; c.readable != tt.first {
				t.Errorf("the first step asks for a readable response: %v, want %v", c.readable, tt.first)
			}
			for _, c := range f.leg("b").list() {
				if c.readable {
					t.Error("the final step, which streams, asks for a readable response")
				}
			}
		})
	}
}

// TestStepConditions checks which steps get the client's preconditions and its
// Range (docs/architecture/03-data-plane.md "Composition engine"). Those of a GET
// or HEAD speak of an answer that the client has, so they go to the step that
// answers it by itself and to no other one. Those of another request guard what it
// changes, so they go to every step that is no GET or HEAD.
func TestStepConditions(t *testing.T) {
	const (
		sequential  = v1alpha1.CompositionModeSequential
		conditional = v1alpha1.CompositionModeConditional
		aggregate   = v1alpha1.CompositionModeAggregate
	)
	// step returns the step named name to the Upstream of that name.
	step := func(name string, edits ...func(*v1alpha1.CompositionStep)) v1alpha1.CompositionStep {
		s := stepTo(name, name, "/"+name)
		for _, edit := range edits {
			edit(&s)
		}
		return s
	}
	with := func(method string) func(*v1alpha1.CompositionStep) {
		return func(s *v1alpha1.CompositionStep) { s.Method = method }
	}
	merges := func(s *v1alpha1.CompositionStep) { s.Group = s.Name }
	skipped := func(s *v1alpha1.CompositionStep) { s.When = "false" }
	for _, tt := range []struct {
		name string
		// client is the method of the client's request.
		client string
		comp   *v1alpha1.Composition
		// want has the steps that run, and whether they get the fields.
		want map[string]bool
	}{
		{"GET, sequential: the last step, and none before it", http.MethodGet, composition(sequential, step("a"), step("b"), step("c")), map[string]bool{"a": false, "b": false, "c": true}},
		{"GET, sequential: an only step is the last one", http.MethodGet, composition(sequential, step("a")), map[string]bool{"a": true}},
		{"GET, sequential: no earlier step, also where no later one runs", http.MethodGet, composition(sequential, step("a"), step("b", skipped)), map[string]bool{"a": false}},
		{"GET, sequential: the last step after a skipped one", http.MethodGet, composition(sequential, step("a", skipped), step("b")), map[string]bool{"b": true}},
		{"GET, sequential: no last step that merges", http.MethodGet, composition(sequential, step("a"), step("b", merges)), map[string]bool{"a": false, "b": false}},
		{"GET, sequential: the last step behind one that merges", http.MethodGet, composition(sequential, step("a", merges), step("b")), map[string]bool{"a": false, "b": true}},
		{"GET, sequential: no last step of another method", http.MethodGet, composition(sequential, step("a"), step("b", with(http.MethodPost))), map[string]bool{"a": false, "b": false}},
		{"GET, conditional: the step that runs, the first one", http.MethodGet, composition(conditional, step("a"), step("b")), map[string]bool{"a": true}},
		{"GET, conditional: the step that runs, the last one", http.MethodGet, composition(conditional, step("a", skipped), step("b")), map[string]bool{"b": true}},
		{"GET, conditional: no step that merges", http.MethodGet, composition(conditional, step("a", merges), step("b")), map[string]bool{"a": false}},
		{"GET, conditional: no step of another method", http.MethodGet, composition(conditional, step("a", with(http.MethodPost)), step("b")), map[string]bool{"a": false}},
		{"GET, aggregate: no step", http.MethodGet, composition(aggregate, step("a"), step("b", with(http.MethodGet)), step("c", with(http.MethodPost))), map[string]bool{"a": false, "b": false, "c": false}},
		{"GET: a last step sent with HEAD", http.MethodGet, composition(sequential, step("a"), step("b", with(http.MethodHead))), map[string]bool{"a": false, "b": true}},
		{"HEAD: the last step, sent with GET or HEAD", http.MethodHead, composition(sequential, step("a", with(http.MethodGet)), step("b", with(http.MethodGet))), map[string]bool{"a": false, "b": true}},
		{"HEAD, conditional: the step that runs", http.MethodHead, composition(conditional, step("a")), map[string]bool{"a": true}},
		{"HEAD, aggregate: no step", http.MethodHead, composition(aggregate, step("a", with(http.MethodGet))), map[string]bool{"a": false}},
		{"PUT, sequential: every step that changes something", http.MethodPut, composition(sequential, step("a"), step("b", with(http.MethodPost)), step("c", with(http.MethodDelete))), map[string]bool{"a": true, "b": true, "c": true}},
		{"PUT, sequential: no GET before the change", http.MethodPut, composition(sequential, step("a", with(http.MethodGet)), step("b")), map[string]bool{"a": false, "b": true}},
		{"PUT, sequential: no GET or HEAD behind the change, whose answer goes to the client", http.MethodPut, composition(sequential, step("a"), step("b", with(http.MethodHead)), step("c", with(http.MethodGet))), map[string]bool{"a": true, "b": false, "c": false}},
		{"PUT, sequential: a step that merges", http.MethodPut, composition(sequential, step("a", merges), step("b", merges)), map[string]bool{"a": true, "b": true}},
		{"PUT, conditional: a step that changes something", http.MethodPut, composition(conditional, step("a")), map[string]bool{"a": true}},
		{"PUT, conditional: no GET", http.MethodPut, composition(conditional, step("a", with(http.MethodGet))), map[string]bool{"a": false}},
		{"PUT, aggregate: every step that changes something", http.MethodPut, composition(aggregate, step("a"), step("b", with(http.MethodPost)), step("c", with(http.MethodGet))), map[string]bool{"a": true, "b": true, "c": false}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a", "b", "c")
			resp, err := f.compile(tt.comp).Forward(t.Context(), f.outbound(exchange(tt.client, "/v1", ""), ""))
			if err != nil {
				t.Fatal(err)
			}
			read(t, resp)
			got := map[string]bool{}
			for name, leg := range f.legs {
				for _, c := range leg.list() {
					got[name] = !c.unconditional
				}
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("the steps that ran, and whether they get the fields: %v, want %v", got, tt.want)
			}
		})
	}
}

// TestComputedPathRefused checks that a pathExpression result that is not
// a hardened path fails the step with 502 RZ-RT-015 before any leg runs:
// no leading slash, a "." or ".." segment in any spelling, %00, a raw or
// encoded backslash, another control byte or an invalid escape, and a raw
// control byte in the query, which no request line can carry.
func TestComputedPathRefused(t *testing.T) {
	for _, src := range []string{
		`"orders/1"`,
		`"/orders/.."`,
		`"/orders/./1"`,
		`"/orders/%2E%2e/admin"`,
		`"/orders/.%2E"`,
		`"/orders/%00"`,
		`"/orders/%5C1"`,
		`"/orders\\1"`,
		`"/orders/\u0001"`,
		`"/orders/%zz"`,
		`"/orders?q=\r\n"`,
	} {
		t.Run(src, func(t *testing.T) {
			f := newFixture(t, "a")
			comp := f.compile(composition(v1alpha1.CompositionModeSequential, v1alpha1.CompositionStep{Name: "s", Upstream: "a", PathExpression: src}))
			resp, err := f.forward(comp)
			if resp != nil || codeOf(err) != CodeStepFailed || stepOf(err) != "s" {
				t.Errorf("Forward = %v, %v; want RZ-RT-015 for step s", resp, err)
			}
			if n := len(f.leg("a").list()); n != 0 {
				t.Errorf("leg ran %d times, want none", n)
			}
		})
	}
}

// TestComputedPathEscapes checks the functions a pathExpression splices
// decoded captures with: url.pathEscape keeps one path segment and
// url.queryEscape one query value, and request.rawPathParams gives the
// captures as the path holds them (docs/architecture/02-configuration-model.md
// "Limits" and "Variables").
func TestComputedPathEscapes(t *testing.T) {
	tests := []struct {
		src, path, query string
	}{
		{`"/orders/" + url.pathEscape(request.pathParams.id)`, "/orders/a%2Fb%3F%23%25", "tag=a"},
		{`"/orders/" + request.rawPathParams.id`, "/orders/a%2Fb%3F%23%25", "tag=a"},
		{`"/search?q=" + url.queryEscape(request.pathParams.id)`, "/search", "q=a%2Fb%3F%23%25"},
	}
	for _, tt := range tests {
		t.Run(tt.src, func(t *testing.T) {
			f := newFixture(t, "a")
			comp := f.compile(composition(v1alpha1.CompositionModeSequential, v1alpha1.CompositionStep{Name: "s", Upstream: "a", PathExpression: tt.src}))
			x := exchange(http.MethodGet, "/v1/orders/a%2Fb%3F%23%25", "tag=a", expr.Param{Name: "id", Value: "a/b?#%", Raw: "a%2Fb%3F%23%25"})
			resp, err := comp.Forward(t.Context(), f.outbound(x, ""))
			if err != nil {
				t.Fatal(err)
			}
			read(t, resp)
			c := f.leg("a").list()[0]
			if c.target.Path != tt.path || c.target.RawQuery != tt.query {
				t.Errorf("target %q ? %q, want %q ? %q", c.target.Path, c.target.RawQuery, tt.path, tt.query)
			}
		})
	}
}

// TestCELErrorFailsStep checks a runtime error in a step's pathExpression:
// it fails the step with 502 RZ-RT-015, optional deciding.
func TestCELErrorFailsStep(t *testing.T) {
	bad := v1alpha1.CompositionStep{Name: "bad", Upstream: "a", PathExpression: `"/x/" + request.pathParams.missing`}
	t.Run("required", func(t *testing.T) {
		f := newFixture(t, "a", "b")
		comp := f.compile(composition(v1alpha1.CompositionModeAggregate, bad, stepTo("b", "b", "/b")))
		if _, err := f.forward(comp); codeOf(err) != CodeStepFailed || stepOf(err) != "bad" {
			t.Errorf("Forward = %v, want RZ-RT-015 for step bad", err)
		}
	})
	t.Run("optional", func(t *testing.T) {
		f := newFixture(t, "a", "b")
		comp := f.compile(composition(v1alpha1.CompositionModeAggregate, optional(bad), stepTo("b", "b", "/b")))
		resp, err := f.forward(comp)
		if err != nil || !resp.Partial || resp.Header.Get("Ruralz-Partial") != "true" {
			t.Fatalf("Forward = %+v, %v; want a partial merged response", resp, err)
		}
		if got := read(t, resp); got != `{}` {
			t.Errorf("body = %s, want {}", got)
		}
	})
}

// TestStepWithoutRequestBody: an expression that reads a request body which the
// Node cannot give it fails the step with the code of the reason, in every mode and
// field that has expressions: 413 RZ-RT-003 for a body that is too large once
// decoded, 503 RZ-RT-004 for one that the buffer budget has no room for. An
// expression that fails on a body it has is at fault itself, RZ-RT-015. Either way
// optional decides, and no request is sent.
func TestStepWithoutRequestBody(t *testing.T) {
	path := v1alpha1.CompositionStep{Name: "s", Upstream: "a", PathExpression: `"/x/" + request.body.id`}
	when := stepTo("s", "a", "/x")
	when.When = `request.body.id == "1"`
	empty, _, err := celtest.Compiler(t).DecodeJSON([]byte(`{}`), 1<<10, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, place := range []struct {
		name string
		mode v1alpha1.CompositionMode
		step v1alpha1.CompositionStep
	}{
		{"the path of an aggregate's", v1alpha1.CompositionModeAggregate, path},
		{"the path of a sequence's", v1alpha1.CompositionModeSequential, path},
		{"the condition of a sequence's", v1alpha1.CompositionModeSequential, when},
		{"the condition of a conditional's", v1alpha1.CompositionModeConditional, when},
	} {
		for _, tt := range []struct {
			name string
			body expr.Value
			err  error
			code string
		}{
			{"too large", nil, filter.ErrTooLarge, body.CodeRequestTooLarge},
			{"no room", nil, fmt.Errorf("decode: %w", filter.ErrBudget), CodeBudget},
			{"none in this Phase", nil, filter.ErrNotAvailable, CodeStepFailed},
			{"no such member", empty, nil, CodeStepFailed},
		} {
			t.Run(place.name+", "+tt.name, func(t *testing.T) {
				run := func(step v1alpha1.CompositionStep) (*fixture, *snapshot.UpstreamResponse, error) {
					f := newFixture(t, "a", "b")
					x := exchange(http.MethodPost, "/v1", "")
					x.VarsV.Request.Body = tt.body
					x.Msg = &filtertest.Message{DecodedValue: tt.body, DecodedErr: tt.err}
					comp := f.compile(composition(place.mode, step, stepTo("b", "b", "/b")))
					resp, err := comp.Forward(t.Context(), f.outbound(x, ""))
					if n := len(f.leg("a").list()); n != 0 {
						t.Errorf("the step sent %d requests", n)
					}
					return f, resp, err
				}
				if _, _, err := run(place.step); codeOf(err) != tt.code || stepOf(err) != "s" {
					t.Errorf("Forward = %v, want %s for step s", err, tt.code)
				}
				f, resp, err := run(optional(place.step))
				if err != nil {
					t.Fatalf("Forward = %v of an optional step", err)
				}
				read(t, resp)
				if n := len(f.leg("b").list()); n != 1 {
					t.Errorf("the other step sent %d requests, want 1", n)
				}
			})
		}
	}
}

// TestLegFailureCodes checks that a step whose leg ends without a response
// fails with the leg's code at its registered status: an Upstream cause's
// RZ-UP code, and 504 RZ-RT-007 for a step started past the Route
// deadline; an error without a code is RZ-RT-015.
func TestLegFailureCodes(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		code string
	}{
		{"connect", &upstream.LegError{Upstream: "a", Endpoint: "10.0.0.1:80", Attempts: 2, Err: codedErr("RZ-UP-007")}, "RZ-UP-007"},
		{"breaker open", &upstream.LegError{Upstream: "a", Err: codedErr("RZ-UP-005")}, "RZ-UP-005"},
		{"Route deadline before the step", &upstream.LegError{Upstream: "a", Err: codedErr("RZ-RT-007")}, "RZ-RT-007"},
		{"no code", errors.New("broken"), CodeStepFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, "a")
			f.leg("a").fn = func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) { return nil, tt.err }
			comp := f.compile(composition(v1alpha1.CompositionModeSequential, stepTo("s", "a", "/s")))
			_, err := f.forward(comp)
			var ce *Error
			if !errors.As(err, &ce) || codeOf(err) != tt.code || ce.Step != "s" || ce.Upstream != "a" {
				t.Errorf("Forward = %v, want %s for step s naming Upstream a", err, tt.code)
			}
		})
	}
}
