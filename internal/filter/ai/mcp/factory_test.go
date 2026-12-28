// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBuildRefuses: a config the offline check refuses, and a tool whose Route
// cannot serve it, are RZ-CFG-005 that names the tool.
func TestBuildRefuses(t *testing.T) {
	tool := func(members string) string {
		return `{"serverName":"s","tools":[{"name":"t","description":"d",` + members + `}]}`
	}
	const schema = `,"inputSchema":{"type":"object"}`
	routes := func(rs ...*hub.Resource) func(*filter.BuildEnv) {
		return func(env *filter.BuildEnv) { env.Bundle = hub.NewBundle(rs) }
	}
	for _, tc := range []struct {
		name, doc string
		env       func(*filter.BuildEnv)
		want      string
	}{
		{"another config", orders, func(env *filter.BuildEnv) { env.Config = &v1alpha1.CORSConfig{} }, "config is *v1alpha1.CORSConfig"},
		{"no config", orders, func(env *filter.BuildEnv) { env.Config = (*v1alpha1.AIMCPConfig)(nil) }, "want *v1alpha1.AIMCPConfig"},
		{"an origin with a path", `{"serverName":"s","allowOrigins":["https://shop.example/"],"tools":[]}`, nil, "config.allowOrigins[item=https://shop.example/]"},
		{"a schema that does not compile", tool(`"route":"orders","method":"POST","inputSchema":{"type":"object","properties":{"a":{"type":"text"}}}`), nil, "config.tools[name=t].inputSchema.properties.a.type"},
		{"an output schema that is no object", tool(`"route":"orders","method":"POST","outputSchema":{"type":"array"}` + schema), nil, "config.tools[name=t].outputSchema.type"},
		{"an annotation MCP forbids", tool(`"route":"orders","method":"POST","inputSchema":{"type":"object","properties":{"a":{"type":"number","x-mcp-header":"A"}}}`), nil, "x-mcp-header is an annotation MCP forbids"},
		{"a schema that the Revision does not hold", tool(`"route":"orders","method":"POST","inputSchemaFrom":"openapi"`), nil, "config.tools[name=t] has no inputSchema"},
		{"a Route that is not there", tool(`"route":"x","method":"POST"` + schema), nil, `config.tools[name=t]: there is no Route "x"`},
		{"no method for a Route that takes any", tool(`"route":"orders"` + schema), nil, `it has no method, and Route "orders" lists 0`},
		{"a Route without a host", tool(`"route":"r","method":"GET"` + schema), routes(route(t, "r", `{"path":{"exact":"/"}}`)), `Route "r" has no host that a request can name`},
		{"a Route with a wildcard host alone", tool(`"route":"r","method":"GET"` + schema), routes(route(t, "r", `{"hosts":["*.shop.example"],"path":{"exact":"/"}}`)), "has no host that a request can name"},
		{"a Route without a path", tool(`"route":"r","method":"GET"` + schema), routes(route(t, "r", `{"hosts":["a"]}`)), "match.path is neither exact nor a template"},
		{"a Route with a prefix", tool(`"route":"r","method":"GET"` + schema), routes(route(t, "r", `{"hosts":["a"],"path":{"prefix":"/"}}`)), "match.path is neither exact nor a template"},
		{"a path no request has", tool(`"route":"r","method":"GET"` + schema), routes(route(t, "r", `{"hosts":["a"],"path":{"exact":"/a\\b"}}`)), `Route "r": `},
		{"a template that is none", tool(`"route":"r","method":"GET"` + schema), routes(route(t, "r", `{"hosts":["a"],"path":{"template":"/a{b}"}}`)), `Route "r": `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := envOf(t, tc.doc)
			if tc.env != nil {
				tc.env(&env)
			}
			f, err := Factory{}.Build(t.Context(), env)
			if code, _ := errcode.CodeOf(err); f != nil || code != "RZ-CFG-005" || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Build = %v, %v, want RZ-CFG-005 with %q", f, err, tc.want)
			}
		})
	}
	// What is not wrong with the config is no finding about it.
	env := envOf(t, orders)
	env.Bundle = nil
	if _, err := (Factory{}).Build(t.Context(), env); err == nil {
		t.Error("Build without a Bundle succeeded")
	} else if code, ok := errcode.CodeOf(err); ok {
		t.Errorf("Build without a Bundle = %v with %s", err, code)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (Factory{}).Build(ended, envOf(t, orders)); !errors.Is(err, context.Canceled) {
		t.Errorf("Build of a canceled compile = %v, want context.Canceled", err)
	}
	canceled := errors.New("snapshot compile canceled")
	env = envOf(t, orders)
	env.Shared = &sharedTable{err: canceled}
	_, err := Factory{}.Build(t.Context(), env)
	if _, coded := errcode.CodeOf(err); !errors.Is(err, canceled) || coded {
		t.Errorf("Build whose shared table fails = %v, want that error without a code", err)
	}
}

// sharedTable is a filter.Shared that counts what it built.
type sharedTable struct {
	mu     sync.Mutex
	m      map[any]any
	builds int
	err    error
}

func (s *sharedTable) Get(key any, build func() (any, error)) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	if v, ok := s.m[key]; ok {
		return v, nil
	}
	s.builds++
	v, err := build()
	if err == nil {
		if s.m == nil {
			s.m = map[any]any{}
		}
		s.m[key] = v
	}
	return v, err
}

// TestSchemasKept: a snapshot compiles each document once, and a Revision takes
// the schemas that did not change from the one before, while everything else of
// the server is new: its version in serverInfo, and the Routes its tools call.
func TestSchemasKept(t *testing.T) {
	env := envOf(t, orders)
	table := &sharedTable{}
	env.Shared = table
	first := build(t, env)
	if table.builds != 3 || len(first.schemas) != 3 {
		t.Errorf("%d schemas built, %d held, want one per document", table.builds, len(first.schemas))
	}
	twice := envOf(t, strings.Replace(orders, `{"type": "object"}}`, `{"properties": {"qty": {"type": "integer"}, "sku": {"type": "string"}}, "type": "object"}}`, 1))
	table = &sharedTable{}
	twice.Shared = table
	if f := build(t, twice); table.builds != 2 || f.tools["ship_order"].input != f.tools["create_order"].input {
		t.Errorf("two tools with one document built %d schemas, want them to share one", table.builds)
	}

	next := envOf(t, strings.Replace(orders, `"maximum": 100`, `"maximum": 50`, 1))
	next.Previous, next.Revision = first, "rev-ba9876543210"
	next.Bundle = hub.NewBundle([]*hub.Resource{
		route(t, "get-order", `{"hosts":["api.shop.example"],"path":{"template":"/v2/orders/{orderId}"},"methods":["GET"]}`),
		route(t, "orders", `{"hosts":["api.shop.example"],"path":{"exact":"/v1/orders"}}`),
		route(t, "ship-order", `{"hosts":["api.shop.example"],"path":{"exact":"/v1/ship"},"methods":["PUT"]}`),
	})
	second := build(t, next)
	for name, kept := range map[string]bool{"get_order": false, "create_order": true, "ship_order": true} {
		if got := second.tools[name].input == first.tools[name].input; got != kept {
			t.Errorf("the schema of %s: kept %v, want %v", name, got, kept)
		}
	}
	x := call("get_order", `{"orderId":"1"}`)
	if _, isError, _ := resultOf(t, handle(t, second, x)); isError || x.Internals[0].Path != "/v2/orders/1" {
		t.Errorf("internal request %+v, want the path of the new Revision", x.Internals)
	}
	if r := handle(t, second, stateless("server/discover", "")); !strings.Contains(string(r.Body), `"version":"rev-ba9876543210"`) {
		t.Errorf("answer %s, want the new Revision in serverInfo", r.Body)
	}
	other := envOf(t, orders)
	other.Previous = otherFilter{}
	build(t, other)
}

// otherFilter is a Filter of another type.
type otherFilter struct{ filter.Filter }

// TestListStable: the schemas in tools/list have one form, whatever the order
// and the spacing they were written in, so a client sees a change only where
// there is one, and tools stay in the order of the config.
func TestListStable(t *testing.T) {
	written := `{"serverName":"orders","tools":[
		{"name":"b","route":"orders","method":"POST","description":"d","inputSchema":{"type":"object","properties":{"z":{"type":"string","description":"<b>"},"a":{"maximum":1.50}}}},
		{"name":"a","route":"orders","method":"POST","description":"d","inputSchema":{"type":"object"}}]}`
	again := `{"serverName":"orders","tools":[
		{"inputSchema":{"properties":{"a":{"maximum":1.50},"z":{"description":"\u003cb\u003e","type":"string"}},"type":"object"},"method":"POST","route":"orders","name":"b","description":"d"},
		{"name":"a","route":"orders","method":"POST","description":"d","inputSchema":{"type":"object"}}]}`
	const want = `"tools":[{"name":"b","description":"d","inputSchema":{"properties":{"a":{"maximum":1.50},"z":{"description":"<b>","type":"string"}},"type":"object"},"annotations":{"readOnlyHint":false}},` +
		`{"name":"a","description":"d","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false}}]`
	if got := server(t, written); string(got.list) != want {
		t.Errorf("tools/list = %s\nwant %s", got.list, want)
	}
	if got := server(t, again); string(got.list) != want {
		t.Errorf("tools/list of the same tools = %s\nwant %s", got.list, want)
	}
}

// TestAnnotations: each tool tells the client what HTTP promises of its method, in
// tools/list of every version. A hint without a promise is not there, so that its
// default in MCP counts: a tool that may write may also destroy.
func TestAnnotations(t *testing.T) {
	want := map[string]map[string]bool{
		http.MethodGet:     {"readOnlyHint": true},
		http.MethodHead:    {"readOnlyHint": true},
		http.MethodPut:     {"readOnlyHint": false, "idempotentHint": true},
		http.MethodDelete:  {"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true},
		http.MethodPost:    {"readOnlyHint": false},
		http.MethodPatch:   {"readOnlyHint": false},
		http.MethodOptions: {"readOnlyHint": false},
		"PURGE":            {"readOnlyHint": false},
		"get":              {"readOnlyHint": false},
	}
	cfg := configOf(t, orders)
	// The tool of the one method of a Route has that method.
	cfg.Tools = cfg.Tools[:1]
	for method := range want {
		cfg.Tools = append(cfg.Tools, v1alpha1.MCPTool{Name: method, Route: "orders", Method: method, Description: "d", InputSchema: map[string]any{"type": "object"}})
	}
	want["get_order"] = map[string]bool{"readOnlyHint": true}
	env := envOf(t, orders)
	env.Config = cfg
	f := build(t, env)
	for name, x := range map[string]*filtertest.Exchange{
		versionStateless: stateless("tools/list", ""), "a version of 2025": earlier("tools/list", ""),
	} {
		var a struct {
			Result struct {
				Tools []struct {
					Name        string
					Annotations map[string]bool
				}
			}
		}
		if err := json.Unmarshal(handle(t, f, x).Body, &a); err != nil || len(a.Result.Tools) != len(want) {
			t.Fatalf("%s: %d tools, %v, want %d", name, len(a.Result.Tools), err, len(want))
		}
		for _, tool := range a.Result.Tools {
			if !maps.Equal(tool.Annotations, want[tool.Name]) {
				t.Errorf("%s: the annotations of %s are %v, want %v", name, tool.Name, tool.Annotations, want[tool.Name])
			}
		}
	}
}

// TestTargets: the Filter names the Route of each tool once, so that the Node
// keeps for them the credentials they need, and no other can be called.
func TestTargets(t *testing.T) {
	f := server(t, `{"serverName":"s","tools":[
		{"name":"a","route":"ship-order","description":"d","inputSchema":{"type":"object"}},
		{"name":"b","route":"orders","method":"POST","description":"d","inputSchema":{"type":"object"}},
		{"name":"c","route":"orders","method":"GET","description":"d","inputSchema":{"type":"object"}}]}`)
	got := f.Targets()
	if want := []string{"orders", "ship-order"}; !slices.Equal(got, want) {
		t.Errorf("Targets = %q, want %q", got, want)
	}
	got[0] = "x"
	if again := f.Targets(); again[0] != "orders" {
		t.Error("the caller of Targets can change the Filter's list")
	}
	for name, tool := range f.tools {
		if !slices.Contains(f.Targets(), tool.route) {
			t.Errorf("tool %s calls Route %s, which Targets does not name", name, tool.route)
		}
	}
	if len(f.tools) != 3 {
		t.Errorf("tools = %v", slices.Sorted(maps.Keys(f.tools)))
	}
}

// TestHugeList: a server with many tools lists them in one page, whose bytes the
// request pays for.
func TestHugeList(t *testing.T) {
	cfg := configOf(t, orders)
	for i := range 1000 {
		cfg.Tools = append(cfg.Tools, v1alpha1.MCPTool{
			Name: "t" + strings.Repeat("x", i), Route: "orders", Method: http.MethodPost, Description: "d", InputSchema: map[string]any{"type": "object"},
		})
	}
	env := envOf(t, orders)
	env.Config = cfg
	x := earlier("tools/list", "")
	r := handle(t, build(t, env), x)
	var a struct {
		Result struct {
			Tools      []json.RawMessage
			NextCursor *string
		}
	}
	if err := json.Unmarshal(r.Body, &a); err != nil || len(a.Result.Tools) != 1003 || a.Result.NextCursor != nil {
		t.Errorf("tools/list has %d tools, cursor %v, %v, want all 1003 in one page", len(a.Result.Tools), a.Result.NextCursor, err)
	}
	if x.Budget.Reserved != taken(r.Body) {
		t.Errorf("reserved %d for %d bytes", x.Budget.Reserved, len(r.Body))
	}
}

// TestLongNames: a tool whose name is longer than any other string the server
// decodes is still found, in any spelling of its name.
func TestLongNames(t *testing.T) {
	cfg := configOf(t, orders)
	name := strings.Repeat("é", 20<<10)
	cfg.Tools[1].Name = name
	env := envOf(t, orders)
	env.Config = cfg
	f := build(t, env)
	for spelling, text := range map[string]string{"plain": name, "in escapes": strings.Repeat(`\u00e9`, 20<<10)} {
		x := call(text, `{}`)
		if _, isError, _ := resultOf(t, handle(t, f, x)); isError || len(x.Internals) != 1 {
			t.Errorf("%s: %d internal requests, want the call", spelling, len(x.Internals))
		}
	}
}
