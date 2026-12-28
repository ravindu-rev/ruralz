// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// schema decodes a schema document as a Bundle holds it.
func schema(t *testing.T, doc string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatalf("schema %s: %v", doc, err)
	}
	return m
}

// check returns what Check reports on cfg, as "<path>: <message>".
func check(t *testing.T, cfg any) []string {
	t.Helper()
	r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "orders-mcp"}, Config: cfg}
	var out []string
	Check(r, func(p diag.Path) diag.Location { return diag.Location{File: p.String()} }, func(d diag.Diagnostic) {
		if d.Code != CodeConfig || d.Severity != diag.SeverityError || d.File != d.Path.String() || d.Resource == nil || d.Resource.Name != "orders-mcp" {
			t.Errorf("Check reported %+v, want an %s error at its own path", d, CodeConfig)
		}
		out = append(out, strings.TrimPrefix(d.Path.String(), "spec.config.")+": "+d.Message)
	})
	return out
}

// TestCheckSchemas: the inputSchema and the outputSchema of a tool compile
// as a Node compiles them and have a root of type object, every fault at
// the keyword that breaks the rule; the annotations of an inputSchema are
// ones MCP allows, and those of an outputSchema, which no client repeats,
// are left alone. A tool with inputSchemaFrom has no schema here to check.
func TestCheckSchemas(t *testing.T) {
	const good = `{"type":"object","properties":{"id":{"type":"string"}}}`
	inline := func(input, output string) v1alpha1.MCPTool {
		tool := v1alpha1.MCPTool{Name: "get-order", Route: "get-order", Description: "Read an order.", InputSchema: schema(t, input)}
		if output != "" {
			tool.OutputSchema = schema(t, output)
		}
		return tool
	}
	tests := []struct {
		name string
		tool v1alpha1.MCPTool
		want []string
	}{
		{"input alone", inline(good, ""), nil},
		{"input and output", inline(good, good), nil},
		{"input from the operation", v1alpha1.MCPTool{Name: "get-order", Route: "get-order", InputSchemaFrom: v1alpha1.MCPSchemaSourceOpenAPI}, nil},
		{"annotated parameters", inline(`{"type":"object","properties":{"id":{"type":"string","x-mcp-header":"Order-Id"}}}`, ""), nil},
		{"annotation in the output", inline(good, `{"type":"object","x-mcp-header":""}`), nil},
		{"input with an unknown type", inline(`{"type":"object","properties":{"id":{"type":"text"}}}`, ""), []string{
			"tools[name=get-order].inputSchema.properties.id.type: invalid JSON Schema: ",
		}},
		{"output with an unknown type", inline(good, `{"type":"object","properties":{"id":{"type":"text"}}}`), []string{
			"tools[name=get-order].outputSchema.properties.id.type: invalid JSON Schema: ",
		}},
		{"output with an unknown type beside inputSchemaFrom", v1alpha1.MCPTool{
			Name: "get-order", Route: "get-order", InputSchemaFrom: v1alpha1.MCPSchemaSourceOpenAPI, OutputSchema: schema(t, `{"type":"text"}`),
		}, []string{"tools[name=get-order].outputSchema.type: "}},
		{"input that references another document", inline(`{"type":"object","properties":{"id":{"$ref":"https://schemas.example/id.json"}}}`, ""), []string{
			`tools[name=get-order].inputSchema.properties.id.$ref: reference "https://schemas.example/id.json" resolves outside the schema document`,
		}},
		{"input whose root is a list", inline(`{"type":"array"}`, ""), []string{
			"tools[name=get-order].inputSchema.type: the root of a tool's schema is not type: object, which MCP requires",
		}},
		{"input without a type", inline(`{"properties":{}}`, ""), []string{
			"tools[name=get-order].inputSchema.type: the root of a tool's schema is not type: object, which MCP requires",
		}},
		{"empty input", inline(`{}`, ""), []string{
			"tools[name=get-order].inputSchema.type: the root of a tool's schema is not type: object, which MCP requires",
		}},
		{"output of two types", inline(good, `{"type":["object","null"]}`), []string{
			"tools[name=get-order].outputSchema.type: the root of a tool's schema is not type: object, which MCP requires",
		}},
		{"annotation on a number", inline(`{"type":"object","properties":{"n":{"type":"number","x-mcp-header":"N"}}}`, ""), []string{
			`tools[name=get-order].inputSchema.properties.n.x-mcp-header: x-mcp-header is an annotation MCP forbids: its parameter is not of type string, integer or boolean`,
		}},
		{"annotation of a list's items", inline(`{"type":"object","properties":{"l":{"type":"array","items":{"type":"string","x-mcp-header":"L"}}}}`, ""), []string{
			`tools[name=get-order].inputSchema.properties.l.items.x-mcp-header: x-mcp-header is an annotation MCP forbids: it is on a schema that properties alone do not reach from the root`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &v1alpha1.AIMCPConfig{ServerName: "orders", Tools: []v1alpha1.MCPTool{tt.tool}}
			got := check(t, cfg)
			if !slices.EqualFunc(got, tt.want, strings.HasPrefix) {
				t.Errorf("Check =\n %s\nwant\n %s", strings.Join(got, "\n "), strings.Join(tt.want, "\n "))
			}
			err := Problem(cfg, nil)
			if len(tt.want) == 0 {
				if err != nil {
					t.Errorf("Problem = %v, want nil as Check accepts the config", err)
				}
				return
			}
			if code, _ := errcode.CodeOf(err); code != CodeConfig || !strings.Contains(err.Error(), "config."+tt.want[0]) {
				t.Errorf("Problem = %v, want an %s error with the first finding", err, CodeConfig)
			}
		})
	}
}

// TestCheckOrigins: an allowOrigins entry is "*" or an origin as a browser
// writes it, and any other, which no request could have, is refused at the
// entry.
func TestCheckOrigins(t *testing.T) {
	cfg := &v1alpha1.AIMCPConfig{
		AllowOrigins: []string{"*", "null", "https://shop.example", "http://localhost:8080", "https://shop.example/", "https://Shop.example", "https://shop.example:443", "https://*.shop.example", ""},
	}
	const why = `: neither "*" nor a serialized origin such as https://shop.example, so no request has it`
	want := []string{
		"allowOrigins[item=https://shop.example/]" + why, "allowOrigins[item=https://Shop.example]" + why,
		"allowOrigins[item=https://shop.example:443]" + why, "allowOrigins[item=https://*.shop.example]" + why, `allowOrigins[item=""]` + why,
	}
	if got := check(t, cfg); !slices.Equal(got, want) {
		t.Errorf("Check =\n %s\nwant\n %s", strings.Join(got, "\n "), strings.Join(want, "\n "))
	}
	if err := Problem(cfg, nil); err == nil || !strings.Contains(err.Error(), "config."+want[0]) {
		t.Errorf("Problem = %v, want the first finding", err)
	}
}

// TestCheckOrder: findings come in config order, the origins first and
// then tool by tool, each at its tool.
func TestCheckOrder(t *testing.T) {
	bad := map[string]any{"type": "array"}
	got := check(t, &v1alpha1.AIMCPConfig{
		AllowOrigins: []string{"x"},
		Tools:        []v1alpha1.MCPTool{{Name: "b", InputSchema: bad, OutputSchema: bad}, {Name: "a", InputSchema: bad}},
	})
	want := []string{"allowOrigins[item=x]", "tools[name=b].inputSchema.type", "tools[name=b].outputSchema.type", "tools[name=a].inputSchema.type"}
	if !slices.EqualFunc(got, want, func(g, w string) bool { return strings.HasPrefix(g, w+": ") }) {
		t.Errorf("Check =\n %s\nwant findings at\n %s", strings.Join(got, "\n "), strings.Join(want, "\n "))
	}
}

// TestCheckNoJSON: a schema that holds a value JSON cannot write is
// refused whole, never passed.
func TestCheckNoJSON(t *testing.T) {
	got := check(t, &v1alpha1.AIMCPConfig{Tools: []v1alpha1.MCPTool{{Name: "t", InputSchema: map[string]any{"type": "object", "maximum": math.Inf(1)}}}})
	if want := []string{"tools[name=t].inputSchema: the schema is not JSON"}; !slices.Equal(got, want) {
		t.Errorf("Check = %q, want %q", got, want)
	}
}

// TestCheckIgnoresOthers: a resource without a decoded ai.mcp config
// yields nothing, and neither does a call with nothing to report to.
func TestCheckIgnoresOthers(t *testing.T) {
	for name, cfg := range map[string]any{
		"none": nil, "nil config": (*v1alpha1.AIMCPConfig)(nil), "another type": &v1alpha1.CORSConfig{AllowOrigins: []string{"x"}},
	} {
		if got := check(t, cfg); got != nil {
			t.Errorf("%s: Check = %v, want nothing", name, got)
		}
	}
	Check(nil, nil, func(d diag.Diagnostic) { t.Errorf("Check(nil) reported %v", d) })
	Check(&hub.Resource{Config: &v1alpha1.AIMCPConfig{AllowOrigins: []string{"x"}}}, nil, nil)
}
