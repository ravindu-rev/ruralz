// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// node parses a JSON document, nil for "".
func node(t *testing.T, doc string) *tree.Node {
	t.Helper()
	if doc == "" {
		return nil
	}
	docs, ds, err := profile.Parse(t.Context(), []byte(doc), 0, "doc.json", profile.FormatJSON, profile.Options{})
	if err != nil || len(ds) > 0 || len(docs) != 1 {
		t.Fatalf("parse %s: %v %s", doc, err, diagText(t, ds))
	}
	return docs[0].Root
}

// jsonOf returns n as JSON with sorted members.
func jsonOf(t *testing.T, n *tree.Node) string {
	t.Helper()
	b, err := json.Marshal(n.JSONValue())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// captures returns the arguments for the captures of a path with names.
func captures(names ...string) []argument {
	var out []argument
	for _, name := range names {
		out = append(out, argument{name: name, needed: true})
	}
	return out
}

// TestInputSchema covers how further arguments join a body schema: the captures of a path
// as required properties of type string in the order of the path, counted by the body's
// own counts, beside every other keyword as it was; and those of a query with their type,
// required only where a call needs them.
func TestInputSchema(t *testing.T) {
	integer := node(t, `{"type":"integer"}`)
	for _, tc := range []struct {
		name, body string
		extra      []argument
		want       string
		refused    string
	}{
		{"neither a body nor a capture", ``, nil, `{"type":"object"}`, ""},
		{
			"captures alone", ``,
			captures("shop", "id"),
			`{"properties":{"id":{"type":"string"},"shop":{"type":"string"}},"required":["shop","id"],"type":"object"}`, "",
		},
		{
			"a body alone", `{"type":"object","properties":{"sku":{}},"required":["sku"],"minProperties":1}`, nil,
			`{"minProperties":1,"properties":{"sku":{}},"required":["sku"],"type":"object"}`, "",
		},
		{
			"captures beside the properties and before what the body requires", `{"type":"object","properties":{"sku":{"type":"string"},"note":{}},"required":["sku"]}`,
			captures("shop", "id"),
			`{"properties":{"id":{"type":"string"},"note":{},"shop":{"type":"string"},"sku":{"type":"string"}},"required":["shop","id","sku"],"type":"object"}`, "",
		},
		{
			"every other keyword stays", `{"$defs":{"a":{"required":["b"]}},"additionalProperties":false,"description":"An order.","type":"object","unevaluatedProperties":false}`,
			captures("id"),
			`{"$defs":{"a":{"required":["b"]}},"additionalProperties":false,"description":"An order.","properties":{"id":{"type":"string"}},"required":["id"],"type":"object","unevaluatedProperties":false}`, "",
		},
		{
			"counts take the captures in", `{"type":"object","minProperties":0,"maxProperties":2.0}`,
			captures("shop", "id"),
			`{"maxProperties":4,"minProperties":2,"properties":{"id":{"type":"string"},"shop":{"type":"string"}},"required":["shop","id"],"type":"object"}`, "",
		},
		{
			"the largest count", `{"type":"object","maxProperties":9007199254740990}`,
			captures("id"),
			`{"maxProperties":9007199254740991,"properties":{"id":{"type":"string"}},"required":["id"],"type":"object"}`, "",
		},
		{
			"arguments of the query, one of which a call may leave out", `{"type":"object","additionalProperties":false,"properties":{"sku":{"type":"string"}},"required":["sku"],"minProperties":1,"maxProperties":1}`,
			append(captures("id"), argument{name: "first", schema: integer, query: true}, argument{name: "page", schema: integer, needed: true, query: true}),
			`{"additionalProperties":false,"maxProperties":4,"minProperties":3,"properties":{"first":{"type":"integer"},"id":{"type":"string"},"page":{"type":"integer"},"sku":{"type":"string"}},"required":["id","page","sku"],"type":"object"}`, "",
		},
		{
			"arguments that every call may leave out", ``,
			[]argument{{name: "first", schema: integer, query: true}},
			`{"properties":{"first":{"type":"integer"}},"type":"object"}`, "",
		},
		{"a maxProperties without room for a capture", `{"type":"object","maxProperties":9007199254740991}`, captures("id"), ``, "maxProperties"},
		{"a minProperties past every integer", `{"type":"object","minProperties":1e300}`, captures("id"), ``, "minProperties"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := node(t, tc.body)
			got, refused := inputSchema(body, tc.extra)
			if refused != tc.refused {
				t.Fatalf("refused %q, want %q", refused, tc.refused)
			}
			if tc.refused == "" && jsonOf(t, got) != tc.want {
				t.Errorf("schema\n%s\nwant\n%s", jsonOf(t, got), tc.want)
			}
			if tc.body != "" && jsonOf(t, body) != jsonOf(t, node(t, tc.body)) {
				t.Errorf("the body schema became %s", jsonOf(t, body))
			}
		})
	}
	if got := jsonOf(t, integer); got != `{"type":"integer"}` {
		t.Errorf("the schema of an argument became %s", got)
	}
}

// toolRoute returns a PUT Route at path, which shows the captures of its tool,
// with the Policies policies.
func toolRoute(name, path string, policies ...string) string {
	var refs strings.Builder
	for _, p := range policies {
		refs.WriteString("{name: " + p + "},")
	}
	return `---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: ` + name + `}
spec:
  match: {hosts: [api.shop.example], path: {` + path + `}, methods: [PUT]}
  policies: [` + refs.String() + `]
  upstreams: [{name: orders}]
`
}

// bodyPolicyDoc returns a validation.json-schema Policy with schema, a YAML flow
// mapping, on line 5 of its document.
func bodyPolicyDoc(name, schema string) string {
	return "---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: " + name + "}\nspec: {type: validation.json-schema, config: {schema: " + schema + "}}\n"
}

// toolsDoc returns an ai.mcp Policy whose tools are named after the Routes they
// call and take their schema from them.
func toolsDoc(name string, routes ...string) string {
	var b strings.Builder
	b.WriteString("---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: " + name + "}\nspec:\n  type: ai.mcp\n  config:\n    serverName: shop\n    tools:\n")
	for _, r := range routes {
		b.WriteString("      - {name: " + r + ", route: " + r + ", description: A tool., inputSchemaFrom: openapi}\n")
	}
	return b.String()
}

// toolBundle loads the base Bundle with docs in tools.yaml.
func toolBundle(t *testing.T, docs ...string) (*hub.Bundle, *tree.FileTable) {
	t.Helper()
	files := readDirs(t, baseDir)
	files["tools.yaml"] = strings.TrimPrefix(strings.Join(docs, ""), "---\n")
	return loadFiles(t, files)
}

// TestToolSchemas: a run gives the schema of each tool with inputSchemaFrom,
// the Policies in canonical order and their tools in document order, and none of
// a tool that writes its own schema or has a finding.
func TestToolSchemas(t *testing.T) {
	own := strings.Replace(toolsDoc("own", "read"), "inputSchemaFrom: openapi", "inputSchema: {type: object}", 1)
	b, files := toolBundle(t,
		toolsDoc("b-tools", "write", "read", "refused"), toolsDoc("a-tools", "read"), own,
		bodyPolicyDoc("order", "{type: object, properties: {note: {type: string}}, required: [note]}"),
		bodyPolicyDoc("clash", "{type: object, properties: {id: {}}}"),
		toolRoute("write", `template: "/shops/{shop}/orders/{id}"`, "quota-daily", "order"),
		toolRoute("read", "exact: /orders"),
		toolRoute("refused", `template: "/refused/{id}"`, "clash"),
	)
	const (
		write = `{"properties":{"id":{"type":"string"},"note":{"type":"string"},"shop":{"type":"string"}},"required":["shop","id","note"],"type":"object"}`
		read  = `{"type":"object"}`
	)
	want := []string{"a-tools read " + read, "b-tools write " + write, "b-tools read " + read}
	for _, workers := range []int{1, 4} {
		res, ds := stageH(t, newValidator(t, nil), b, files, workers)
		if len(ds) != 1 || ds[0].Path.String() != "spec.config.tools[name=refused].inputSchemaFrom" {
			t.Errorf("workers %d: findings\n%swant the one of tool refused", workers, diagText(t, ds))
		}
		var got []string
		for _, s := range res.ToolSchemas {
			got = append(got, s.Policy+" "+s.Tool+" "+jsonOf(t, s.Schema))
		}
		if !slices.Equal(got, want) {
			t.Errorf("workers %d: schemas\n%s\nwant\n%s", workers, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// compiler is a hub.ConfigSchemas whose documents do not compile for the reason
// refuse gives, and have the obstacle it holds.
type compiler struct {
	refuse   func(doc map[string]any) string
	obstacle string
}

func (c compiler) Compile(doc map[string]any) (hub.ConfigSchema, []hub.SchemaIssue) {
	if c.refuse != nil {
		if why := c.refuse(doc); why != "" {
			return nil, []hub.SchemaIssue{{Message: why}}
		}
	}
	return compiled{c.obstacle}, nil
}

// compiled is a document of a compiler.
type compiled struct{ obstacle string }

func (compiled) Validate(any) (string, bool) { return "", true }

func (c compiled) Obstacle(names []string) (string, bool) {
	if len(names) == 0 {
		return "", false
	}
	return c.obstacle, c.obstacle != ""
}

// TestToolSchemaCompiled covers what stage H asks the compiler of schemas about
// a body schema before the captures of a path join it.
func TestToolSchemaCompiled(t *testing.T) {
	const (
		start = "the body schema of Route \"write\" (Policy \"order\") "
		hint  = " (write the tool's inputSchema, or change the body schema) (declared in tools.yaml:"
	)
	capture := func(doc map[string]any) string {
		if p, _ := doc["properties"].(map[string]any); p["id"] != nil {
			return "it has too many properties"
		}
		return ""
	}
	for _, tc := range []struct {
		name string
		c    compiler
		body string
		path string
		want string
	}{
		{
			"a keyword that would judge the capture",
			compiler{obstacle: "/allOf/0/maxProperties"},
			"{type: object, allOf: [{maxProperties: 2}]}", `template: "/orders/{id}"`,
			start + "cannot take the captures of match.path as further properties, because of its keyword /allOf/0/maxProperties" + hint + "14:94)",
		},
		{"no capture to judge", compiler{obstacle: "/allOf/0/maxProperties"}, "{type: object, allOf: [{maxProperties: 2}]}", "exact: /orders", ""},
		{
			"a schema that compiles without the capture only",
			compiler{refuse: capture},
			"{type: object}", `template: "/orders/{id}"`,
			start + "does not compile with the captures of match.path: it has too many properties" + hint + "14:55)",
		},
		{"a schema that no Node compiles, a finding of its own Policy", compiler{refuse: func(map[string]any) string { return "no" }}, "{type: object}", `template: "/orders/{id}"`, "-"},
		{
			"a count without room for the capture",
			compiler{},
			"{type: object, maxProperties: 9007199254740991}", `template: "/orders/{id}"`,
			start + "has a maxProperties too large to count the captures of match.path" + hint + "14:85)",
		},
		{"a schema that takes the capture", compiler{}, "{type: object, maxProperties: 3}", `template: "/orders/{id}"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, files := toolBundle(t, toolsDoc("tools", "write"), bodyPolicyDoc("order", tc.body), toolRoute("write", tc.path, "order"))
			v := newValidator(t, func(o *Options) { o.ConfigSchemas = tc.c })
			res, ds := stageH(t, v, b, files, 1)
			want := ""
			if tc.want != "" && tc.want != "-" {
				want = "tools.yaml:9:76 error RZ-CFG-005 Policy/tools spec.config.tools[name=write].inputSchemaFrom: " + tc.want + "\n"
			}
			if got := diagText(t, ds); got != want {
				t.Errorf("findings\n%swant\n%s", got, want)
			}
			if built := len(res.ToolSchemas) == 1; built != (tc.want == "") {
				t.Errorf("a schema was built: %t", built)
			}
		})
	}
}

// TestToolSchemaLimit: a few bytes per tool stand for a whole body schema, so
// the schemas of all tools together are held to the size of the canonical form
// before one is built: the tool that passes it gets the one finding, and no
// schema is built for it or for a later one, in this Policy and the next.
func TestToolSchemaLimit(t *testing.T) {
	const body = `{"type":"object","description":"0123456789"}`
	docs := []string{
		toolsDoc("a-tools", "exact", "template"), toolsDoc("b-tools", "exact", "template", "exact-again"), toolsDoc("c-tools", "exact"),
		bodyPolicyDoc("order", body),
		toolRoute("exact", "exact: /a", "order"), toolRoute("exact-again", "exact: /b", "order"),
		toolRoute("template", `template: "/orders/{orderId}"`, "order"),
	}
	b, files := toolBundle(t, docs...)
	one := len(body)
	withCapture := one + len(`"orderId":{"type":"string"},"orderId",`)
	finding := func(line, bytes, limit int) string {
		return fmt.Sprintf("tools.yaml:%d: the input schemas that inputSchemaFrom stands for, up to this tool, have %d bytes, which passes the limit of %d bytes of the canonical form", line, bytes, limit)
	}
	for _, tc := range []struct {
		name  string
		limit int
		built int
		want  string
	}{
		{"every schema fits", 4*one + 2*withCapture, 6, ""},
		{"the last tool passes it", 4*one + 2*withCapture - 1, 5, finding(32, 4*one+2*withCapture, 4*one+2*withCapture-1)},
		{"a tool of the second Policy passes it", 2*one + withCapture, 3, finding(21, 2*one+2*withCapture, 2*one+withCapture)},
		{"the first tool passes it", one - 1, 0, finding(9, one, one-1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newValidator(t, func(o *Options) { o.MaxContentBytes = int64(tc.limit) })
			for _, workers := range []int{1, 4} {
				res, ds := stageH(t, v, b, files, workers)
				if len(res.ToolSchemas) != tc.built {
					t.Errorf("workers %d: %d schemas, want %d", workers, len(res.ToolSchemas), tc.built)
				}
				got := ""
				if len(ds) > 0 {
					got = fmt.Sprintf("%s:%d: %s", ds[0].File, ds[0].Line, ds[0].Message)
				}
				if got != tc.want || len(ds) > 1 || len(ds) == 1 && ds[0].Code != CodeLimit {
					t.Errorf("workers %d: findings\n%swant\n%s", workers, diagText(t, ds), tc.want)
				}
			}
		})
	}
}
