// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ToolSchema is the input schema that inputSchemaFrom of an ai.mcp tool stands
// for, which takes its place in the canonical form
// (docs/architecture/06-ai-llm-gateway.md "MCP Server").
type ToolSchema struct {
	// Policy is the ai.mcp Policy, and Tool the name of the tool in it.
	Policy, Tool string
	// Schema is the schema document. The caller owns it.
	Schema *tree.Node
}

// schemaStop is the tool at which the input schemas that inputSchemaFrom stands
// for pass the bytes that the canonical form they join may hold.
type schemaStop struct {
	// resource is the index of its Policy, and tool its own in the Policy.
	resource, tool int
	// bytes are about those of the schemas up to it.
	bytes int64
}

// reached reports whether the tool of the Policy at resource is s or comes after
// it, and whether it is s; neither for a nil s.
func (s *schemaStop) reached(resource, tool int) (past, here bool) {
	if s == nil || resource < s.resource || resource == s.resource && tool < s.tool {
		return false, false
	}
	return true, resource == s.resource && tool == s.tool
}

// limitSchemas returns the first tool, in canonical order, at which the input
// schemas that inputSchemaFrom stands for pass Options.MaxContentBytes, nil for
// none. Many tools may name one Route, and many Routes one body schema or one
// descriptor set that the Bundle holds once, so stage H builds none from that tool
// on.
func (v *Validator) limitSchemas(ctx context.Context, ix *bundleIndex, w *work) *schemaStop {
	// A schema depends on the Route, and on the HTTP method where that says which
	// call a request is.
	type source struct{ route, method string }
	total, sizes := int64(0), map[source]int64{}
	for i, r := range ix.resources {
		w.charge(1)
		if r == nil {
			continue
		}
		cfg, ok := r.Config.(*v1alpha1.AIMCPConfig)
		if !ok || cfg == nil {
			continue
		}
		for j := range cfg.Tools {
			w.charge(1)
			t := &cfg.Tools[j]
			if t.InputSchemaFrom != v1alpha1.MCPSchemaSourceOpenAPI {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			from := source{t.Route, t.Method}
			n, counted := sizes[from]
			if !counted {
				n = v.schemaBytes(ctx, ix, t, w)
				sizes[from] = n
			}
			if total += n; total > v.maxContent {
				return &schemaStop{resource: i, tool: j, bytes: total}
			}
		}
	}
	return nil
}

// schemaBytes returns about how many bytes the input schema of the tool t has: the
// body schema of its Route, and "name":{"type":"string"} and "name" for each
// capture; for a Route that transcodes that of the request message, or the most
// one may have where it has more; and for a fixed GraphQL operation also what its
// variables read.
func (v *Validator) schemaBytes(ctx context.Context, ix *bundleIndex, t *v1alpha1.MCPTool, w *work) int64 {
	r, _ := ix.lookup(v1alpha1.KindRoute, t.Route)
	rt, ok := hub.Object[v1alpha1.Route](r)
	if !ok || rt == nil {
		return 0
	}
	if ix.transcodes(&rt.Spec, w) {
		method := toolMethod(t, &rt.Spec)
		b, err := v.toolRule(ctx, ix, t.Route, rt, method, w)
		if err != nil {
			return 0
		}
		path, _ := toolPath(rt.Spec.Match.Path)
		_, n, _ := argschema.Of(b, method, path)
		w.charge(n / 64)
		return int64(n)
	}
	n, extra := len(`{"additionalProperties":false,"type":"object"}`), captured(rt.Spec.Match.Path, w)
	_, body := ix.bodyPolicy(rt.Spec.Policies, w)
	if fixedOperation(&rt.Spec) != nil {
		q := v.request(ix, t.Route, rt, w)
		if q == nil {
			return 0
		}
		extra = requested(rt.Spec.Match.Path, q, w)
		switch {
		case mcpschema.InQuery(toolMethod(t, &rt.Spec)):
			body = nil
		case body == nil && q.Body != nil:
			n += schemaSize(q.Body.Schema)
		}
	}
	if body != nil {
		n = len(body.Schema)
	}
	for _, a := range extra {
		n += 2*len(a.name) + max(schemaSize(a.schema), len(`{"type":"string"}`)) + len(`"":,"",`)
	}
	w.charge(n / 64)
	return int64(n)
}

// maxCount is the largest minProperties or maxProperties that the captures of a
// path are added to: the largest integer the canonical form holds exactly.
const maxCount = 1<<53 - 1

// inputSchema returns the arguments of a tool as a schema: body, the body schema
// of its Route or nil for a Route without one, with extra as further properties: those
// that each call needs are required, first of all, and count in its minProperties, and
// all of them do in its maxProperties. No property of body is named like one of extra.
// Every other keyword of body stays as it is. refused names the count that has no room
// for them, "" for none.
func inputSchema(body *tree.Node, extra []argument) (schema *tree.Node, refused string) {
	text := func(s string) *tree.Node { return &tree.Node{Kind: tree.KindString, Text: s} }
	if body == nil {
		schema = &tree.Node{Kind: tree.KindMap}
		schema.Set("type", tree.Pos{}, text("object"))
	} else {
		schema = body.Clone()
	}
	if len(extra) == 0 {
		return schema, ""
	}
	properties, ok := schema.Get("properties")
	if !ok {
		properties = &tree.Node{Kind: tree.KindMap}
		schema.Set("properties", tree.Pos{}, properties)
	}
	required := &tree.Node{Kind: tree.KindList}
	for _, a := range extra {
		property := a.schema.Clone()
		if property == nil {
			property = &tree.Node{Kind: tree.KindMap}
			property.Set("type", tree.Pos{}, text("string"))
		}
		properties.Members = append(properties.Members, tree.Member{Key: a.name, Value: property})
		if a.needed {
			required.Items = append(required.Items, text(a.name))
		}
	}
	needed := len(required.Items)
	if own, ok := schema.Get("required"); ok {
		required.Items = append(required.Items, own.Items...)
	}
	if len(required.Items) > 0 {
		schema.Set("required", tree.Pos{}, required)
	}
	for _, count := range []struct {
		name string
		more int
	}{{"minProperties", needed}, {"maxProperties", len(extra)}} {
		n, ok := schema.Get(count.name)
		if !ok {
			continue
		}
		f, err := strconv.ParseFloat(n.Text, 64)
		if err != nil || f+float64(count.more) > maxCount {
			return nil, count.name
		}
		schema.Set(count.name, n.Pos, &tree.Node{Kind: tree.KindInt, Text: strconv.FormatInt(int64(f)+int64(count.more), 10)})
	}
	return schema, ""
}
