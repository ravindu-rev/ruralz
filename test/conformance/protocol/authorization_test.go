// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// enginesDoc is the document of what a policy engine gets of a request, and of the bounds
// on what it may take, those of the built-ins of Rego among them.
const enginesDoc = "docs/architecture/08-security-and-identity.md#opa-and-cedar-schemas"

// regoBundle renders a Bundle with a Route for each of modules, behind the path of its
// name, whose authz.opa Policy decides by the rule allow of that Rego module.
func regoBundle(o *origin, modules map[string]string) []byte {
	var b strings.Builder
	b.Write(smallBundle(nil, smallUpstream{name: "plain", address: o.addr(upH1)}))
	for name, module := range modules {
		b.WriteString(document("Policy", name, `
  type: authz.opa
  config:
    query: data.shop.allow
    module: |
      package shop
      `+strings.ReplaceAll(module, "\n", "\n      ")))
		b.WriteString(document("Route", name, `
  match:
    path: {exact: /`+name+`}
  policies: [{name: `+name+`}]
  upstreams: [{name: plain}]`))
	}
	return []byte(b.String())
}

// TestRego checks what a client gets of a Route whose Policy decides by Rego.
func TestRego(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", enginesDoc)
	top := newTopology(t)
	o := startOrigin(t, top)
	g := startNode(t, top, o, regoBundle(o, map[string]string{
		"amount":  "allow if input.request.body.amount < 100",
		"lowest":  "allow if sort(input.request.body)[0] == 1",
		"product": "allow if product(input.request.body) > 1",
	}))
	var many strings.Builder // An array of numbers in no order.
	for i := range 100_000 {
		fmt.Fprintf(&many, ",%d", 1+i*7919%100_003)
	}
	for _, c := range []struct {
		name, route, body string
		// code is that of the 403 that the client gets, empty for the answer of the origin.
		code string
	}{
		{"an amount that the rule allows", "amount", `{"amount":50,"note":7}`, ""},
		{"an amount that it does not allow", "amount", `{"amount":500,"note":7}`, "RZ-AUTH-011"},
		{"a number of too many digits that the rule reads", "amount", `{"amount":1e999999,"note":7}`, "RZ-AUTH-015"},
		{"a number of too many digits that it does not read", "amount", `{"amount":50,"note":1e999999}`, ""},
		{"an array that a built-in sorts", "lowest", `[3,1,2]`, ""},
		{"an array too long for a built-in to sort", "lowest", "[" + many.String()[1:] + "]", "RZ-AUTH-015"},
		{"numbers that a built-in multiplies", "product", `[1e2000,1e2000]`, ""},
		{"a product of too many digits", "product", `[1e2000,1e2000,1e2000]`, "RZ-AUTH-015"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := o.newCase()
			r := g.do(t, h1, request{
				Method: http.MethodPost, Target: "/" + c.route, Body: []byte(c.body),
				Header: withCase(id, [2]string{"Content-Type", "application/json"}),
			})
			if c.code != "" {
				wantProblem(t, r, http.StatusForbidden, c.code)
				return
			}
			wantOK(t, r)
			if got := string(o.only(t, id).Body); got != c.body {
				t.Errorf("the origin got %s, want %s", got, c.body)
			}
		})
	}
}
