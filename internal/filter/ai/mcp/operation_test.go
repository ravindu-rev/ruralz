// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// operationOf returns the filter.BuildEnv.Operation of a Bundle whose Route r has the
// fixed GraphQL operation document, whose variables have the expressions variables, and
// whose other Routes have none.
func operationOf(t testing.TB, document string, variables map[string]string) func(route string) (*restparam.Request, error) {
	c := celtest.Compiler(t)
	return func(route string) (*restparam.Request, error) {
		if route != "r" {
			return nil, nil
		}
		return restparam.Of(&v1alpha1.GraphQLOperation{Document: document, Variables: variables}, nil, func(source string) (expr.Refs, error) {
			return c.References(celtest.At(expr.PlaceOperationVariables), source)
		})
	}
}

// operationEnv returns the environment of the tool t, which calls the Route r with an HTTP
// method and takes any arguments.
func operationEnv(t testing.TB, method, document string, variables map[string]string) filter.BuildEnv {
	t.Helper()
	env := envOf(t, `{"serverName":"s","tools":[{"name":"t","route":"r","method":"`+method+`","description":"d","inputSchema":{"type":"object"}}]}`)
	env.Bundle = hub.NewBundle([]*hub.Resource{route(t, "r", `{"hosts":["a.example"],"path":{"template":"/v1/shops/{shop}/orders"}}`)})
	env.Operation = operationOf(t, document, variables)
	return env
}

// TestOperationCalls: the request of a call has each argument where the variables of the
// fixed GraphQL operation read it. Beside a body the query has those alone that an
// expression reads there by name, and the body has every other argument that the path does
// not take.
func TestOperationCalls(t *testing.T) {
	const (
		document = "mutation ($shop: ID!, $sku: ID!, $dry: Boolean, $tags: [String!]) { order(shop: $shop, sku: $sku, dry: $dry, tags: $tags) { id } }"
		object   = "The argument dry is a query parameter of the request, which takes a string, a number, a boolean or a list of them."
	)
	variables := map[string]string{
		"shop": "request.pathParams.shop", "sku": "request.body.sku", "dry": "has(request.query.dry) ? bool(request.query.dry) : false", "tags": `[request.query["a b"], request.query.shop]`,
	}
	for _, tc := range []struct{ name, method, args, query, body, refusal string }{
		{"a parameter beside the body", "POST", `{"shop":"s","sku":"pen","dry":true,"note":{"dry":1}}`, "dry=true", `{"sku":"pen","note":{"dry":1}}`, ""},
		{"parameters alone", "POST", `{"shop":"s","dry":true,"a b":["x&y",2]}`, "a%20b=x%26y&a%20b=2&dry=true", `{}`, ""},
		{"no parameter", "PUT", `{"shop":"s","sku":"pen"}`, "", `{"sku":"pen"}`, ""},
		{"null, which is no parameter", "POST", `{"shop":"s","dry":null,"sku":null}`, "", `{"sku":null}`, ""},
		{"a name in escapes", "POST", `{"shop":"s","\u0064ry":false}`, "dry=false", `{}`, ""},
		{"an object as a parameter", "POST", `{"shop":"s","dry":{"a":1}}`, "", "", object},
		{"no body, where every argument is a parameter", "GET", `{"shop":"s","dry":true,"sku":"pen"}`, "dry=true&sku=pen", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := operationEnv(t, tc.method, document, variables)
			env.Config.(*v1alpha1.AIMCPConfig).Tools[0].InputSchema = map[string]any{"type": "object", "properties": map[string]any{"dry": map[string]any{}}}
			x := call("t", tc.args)
			text, isError, _ := resultOf(t, handle(t, build(t, env), x))
			if tc.refusal != "" {
				if !isError || text != tc.refusal || len(x.Internals) > 0 {
					t.Errorf("result %q, isError %v, after %d requests, want %q and none", text, isError, len(x.Internals), tc.refusal)
				}
				return
			}
			if isError || len(x.Internals) != 1 {
				t.Fatalf("result %q, isError %v, after %d requests, want the answer to one", text, isError, len(x.Internals))
			}
			q := x.Internals[0]
			if q.Method != tc.method || q.Path != "/v1/shops/s/orders" || q.RawQuery != tc.query || string(q.Body) != tc.body || (q.ContentType == "") != (tc.body == "") {
				t.Errorf("%s %s?%s with %q %s\nwant %s /v1/shops/s/orders?%s with %s", q.Method, q.Path, q.RawQuery, q.ContentType, q.Body, tc.method, tc.query, tc.body)
			}
		})
	}
}

// TestAnnotationsOfOperations: the hints of a tool whose Route has a fixed GraphQL
// operation are what the type of the operation says, whatever the HTTP method is: a query
// has no side effect, and a mutation promises nothing.
func TestAnnotationsOfOperations(t *testing.T) {
	const reads, writes = `{"readOnlyHint":true}`, `{"readOnlyHint":false}`
	for document, want := range map[string]string{"query { a }": reads, "{ a }": reads, "mutation { a }": writes} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete} {
			t.Run(method+" "+document, func(t *testing.T) {
				var a struct {
					Result struct {
						Tools []struct{ Annotations json.RawMessage }
					}
				}
				r := handle(t, build(t, operationEnv(t, method, document, nil)), earlier("tools/list", ""))
				if err := json.Unmarshal(r.Body, &a); err != nil || len(a.Result.Tools) != 1 || string(a.Result.Tools[0].Annotations) != want {
					t.Errorf("the tools are %s, %v, want the annotations %s", r.Body, err, want)
				}
			})
		}
	}
}

// TestOperationThatDoesNotCompile: a tool is not built on an operation that nobody can
// read, which refuses its Route as well.
func TestOperationThatDoesNotCompile(t *testing.T) {
	for name, env := range map[string]filter.BuildEnv{
		"a document": operationEnv(t, "GET", "query {", nil), "an expression": operationEnv(t, "GET", "query ($a: ID) { a }", map[string]string{"a": "request."}),
	} {
		_, err := Factory{}.Build(t.Context(), env)
		if code, ok := errcode.CodeOf(err); !ok || code != CodeConfig {
			t.Errorf("%s: Build = %v, want %s", name, err, CodeConfig)
		}
		if e := errors.Unwrap(err); e == nil {
			t.Errorf("%s: the error wraps nothing", name)
		}
	}
}
