// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// revision is the Revision of every Filter of the tests.
const revision = "rev-0123456789ab"

// orders is the config most tests build.
const orders = `{
	"serverName": "orders",
	"instructions": "Look an order up before you change it.",
	"allowOrigins": ["https://shop.example", "http://localhost:8080"],
	"tools": [
		{"name": "get_order", "route": "get-order", "description": "Read one order.", "inputSchema": {
			"type": "object", "required": ["orderId"],
			"properties": {"orderId": {}, "expand": {}, "limit": {"type": "integer", "maximum": 100}}}},
		{"name": "create_order", "route": "orders", "method": "POST", "description": "Place an order.", "inputSchema": {
			"type": "object", "properties": {"sku": {"type": "string"}, "qty": {"type": "integer"}}}},
		{"name": "ship_order", "route": "ship-order", "description": "Ship an order.", "inputSchema": {"type": "object"}}
	]
}`

// route returns the Route name with the match m, a JSON object.
func route(t testing.TB, name, m string) *hub.Resource {
	t.Helper()
	r := &v1alpha1.Route{}
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"`+name+`"},"spec":{"match":`+m+`}}`), r); err != nil {
		t.Fatalf("Route %s: %v", name, err)
	}
	return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindRoute, Name: name}, Object: r}
}

// bundle holds the Routes of the tools of orders.
func bundle(t testing.TB) *hub.Bundle {
	t.Helper()
	return hub.NewBundle([]*hub.Resource{
		route(t, "get-order", `{"hosts":["*.shop.example","API.shop.example","api2.shop.example"],"path":{"template":"/v1/Orders/{orderId}"},"methods":["GET"]}`),
		route(t, "orders", `{"hosts":["api.shop.example"],"path":{"exact":"/v1/orders"}}`),
		route(t, "ship-order", `{"hosts":["api.shop.example"],"path":{"template":"/v1/orders/{orderId}/ship/{carrier}/"},"methods":["PUT"]}`),
	})
}

// configOf decodes a config as the loader does, whose numbers keep their digits.
func configOf(t testing.TB, doc string) *v1alpha1.AIMCPConfig {
	t.Helper()
	cfg := &v1alpha1.AIMCPConfig{}
	d := json.NewDecoder(strings.NewReader(doc))
	d.UseNumber()
	if err := d.Decode(cfg); err != nil {
		t.Fatalf("config %.80s: %v", doc, err)
	}
	return cfg
}

// envOf returns the environment of a Policy with the config doc.
func envOf(t testing.TB, doc string) filter.BuildEnv {
	t.Helper()
	return filter.BuildEnv{
		Config: configOf(t, doc), Bundle: bundle(t), Revision: revision,
		Limits: filter.Limits{MaxRequestBodyBytes: 1 << 20, MaxResponseBodyBytes: 1 << 20, MaxRequestHeaderBytes: 64 << 10},
	}
}

// build builds the Filter of env.
func build(t testing.TB, env filter.BuildEnv) *Filter {
	t.Helper()
	f, err := Factory{}.Build(t.Context(), env)
	if err != nil {
		t.Fatalf("Build = %v", err)
	}
	return f.(*Filter)
}

// server builds the Filter of the config doc.
func server(t testing.TB, doc string) *Filter {
	t.Helper()
	return build(t, envOf(t, doc))
}

// request returns the Exchange of a POST with body and the header fields given
// as pairs, whose Content-Type is JSON unless they say otherwise.
func request(body string, fields ...string) *filtertest.Exchange {
	h := http.Header{"Content-Type": {"application/json"}}
	for i := 0; i+1 < len(fields); i += 2 {
		k := http.CanonicalHeaderKey(fields[i])
		if k == "Content-Type" {
			delete(h, k)
		}
		if fields[i+1] != "-" {
			h[k] = append(h[k], fields[i+1])
		}
	}
	return &filtertest.Exchange{
		ID: strings.Repeat("ab", 16), MethodV: http.MethodPost, Hdr: h,
		Msg: &filtertest.Message{Hdr: h, Raw: []byte(body)},
	}
}

// handle runs both Phases of f on x, as the executor does, and returns the
// response.
func handle(t testing.TB, f *Filter, x *filtertest.Exchange) *filter.Response {
	t.Helper()
	for _, p := range []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody} {
		switch r := f.Handle(t.Context(), p, x); r.Outcome {
		case filter.Continue:
		case filter.Respond:
			return r.Response
		default:
			t.Fatalf("Handle in %v = %+v, want a response", p, r)
		}
	}
	t.Fatal("the Filter let the request pass")
	return nil
}

// stateless returns a request of 2026-07-28 for method with the params members,
// JSON text that begins with a comma or is empty, with the header fields such a
// request has; more are further fields.
func stateless(method, members string, more ...string) *filtertest.Exchange {
	body := `{"jsonrpc":"2.0","id":7,"method":"` + method + `","params":{"_meta":{"` + metaVersion + `":"2026-07-28","` + metaCapabilities + `":{}}` + members + `}}`
	return request(body, append([]string{headerVersion, versionStateless, headerMethod, method}, more...)...)
}

// earlier returns a request of 2025-11-25 for method with the params, JSON text
// or empty.
func earlier(method, params string) *filtertest.Exchange {
	if params != "" {
		params = `,"params":` + params
	}
	return request(`{"jsonrpc":"2.0","id":"a","method":"`+method+`"`+params+`}`, headerVersion, versionLatest)
}

// reply lets the Routes of x's tools answer with status and body.
func reply(x *filtertest.Exchange, status int, body string) *filtertest.Exchange {
	x.InternalFn = func(context.Context, *filter.InternalRequest) (*filter.InternalResponse, error) {
		return &filter.InternalResponse{Status: status, Header: http.Header{}, Body: []byte(body)}, nil
	}
	return x
}

// taken returns what an array of the bytes b takes.
func taken(b []byte) int64 { return jsonval.AllocSize(int64(len(b)), false) }

// rpcError is the JSON-RPC error of an answer.
type rpcError struct {
	JSONRPC string
	ID      json.RawMessage
	Result  json.RawMessage
	Error   struct {
		Code    int
		Message string
		Data    struct {
			Code      string
			Supported []string
			Requested string
		}
	}
}

// errorOf returns the JSON-RPC error that r, a response with status, carries.
func errorOf(t testing.TB, r *filter.Response, status int) rpcError {
	t.Helper()
	var e rpcError
	if err := json.Unmarshal(r.Body, &e); err != nil {
		t.Fatalf("answer %s: %v", r.Body, err)
	}
	if r.Status != status || r.Code != CodeRefused || e.JSONRPC != "2.0" || e.Result != nil || e.Error.Data.Code != CodeRefused {
		t.Errorf("answer %d %s: %s, want a JSON-RPC error with status %d and %s", r.Status, r.Code, r.Body, status, CodeRefused)
	}
	return e
}

// toolResult is the result of a tool call.
type toolResult struct {
	Content []struct {
		Type, Text string
	}
	StructuredContent json.RawMessage
	IsError           *bool
	ResultType        string
}

// resultOf returns the result of the tool call that r answers.
func resultOf(t testing.TB, r *filter.Response) (text string, isError bool, res toolResult) {
	t.Helper()
	var a struct {
		Result *toolResult
		Error  json.RawMessage
	}
	if err := json.Unmarshal(r.Body, &a); err != nil {
		t.Fatalf("answer %s: %v", r.Body, err)
	}
	if r.Status != http.StatusOK || r.Code != "" || a.Error != nil || a.Result == nil || a.Result.IsError == nil || len(a.Result.Content) != 1 || a.Result.Content[0].Type != "text" {
		t.Fatalf("answer %d %q: %s, want the result of a tool call", r.Status, r.Code, r.Body)
	}
	return a.Result.Content[0].Text, *a.Result.IsError, *a.Result
}
