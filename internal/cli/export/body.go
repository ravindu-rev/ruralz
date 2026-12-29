// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// schemaPath is the path of a validation.json-schema Policy's schema.
func schemaPath() diag.Path {
	return diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("schema")}
}

// bodySchema returns the first validation.json-schema Policy of route's effective client
// chain and its config.schema node; nil without one.
func bodySchema(v *hub.Validated, route string) (policy string, schema *tree.Node) {
	policy, ok := firstPolicy(v, route, v1alpha1.PolicyTypeValidationJSONSchema)
	if !ok {
		return "", nil
	}
	r, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: policy})
	if !ok {
		return "", nil
	}
	schema, _ = r.Tree.At(schemaPath())
	return policy, schema
}

// body returns the body schema that a Policy gives route, as an operation has it, or nil.
//
// A schema that refers to parts of itself says so by their place in it, as in #/$defs/Line.
// Inside another document that would be a place in that one
// (https://spec.openapis.org/oas/v3.1.0.html#relative-references-in-uris). So this schema is
// one of the Types, under the name of its Policy, and the references lead there. One that
// names itself or a part of it is a document of its own wherever it stands once it has an
// $id, and its references stay as they are.
func (c *collector) body(route string) *tree.Node {
	policy, schema := bodySchema(c.v, route)
	if schema == nil {
		return nil
	}
	if n, ok := c.bodies[policy]; ok {
		return n
	}
	refs := 0
	named := references(schema, func(*tree.Node) { refs++ })
	if refs == 0 && !named {
		c.bodies[policy] = schema
		return schema
	}
	own, at := schema.Clone(), typeRef+policy
	if !named {
		references(own, func(ref *tree.Node) { ref.Text = at + strings.TrimPrefix(ref.Text, "#") })
	} else if _, ok := own.Get("$id"); !ok {
		own.Set("$id", tree.Pos{}, str(policy))
		slices.SortFunc(own.Members, func(a, b tree.Member) int { return strings.Compare(a.Key, b.Key) })
	}
	c.api.Types[policy] = own
	c.bodies[policy] = mapping(member("$ref", str(at)))
	return c.bodies[policy]
}

// references calls visit for each reference in the schema n, and reports whether n names
// itself or a part of it.
func references(n *tree.Node, visit func(ref *tree.Node)) (named bool) {
	for _, item := range n.Items {
		named = references(item, visit) || named
	}
	for _, m := range n.Members {
		switch m.Key {
		case "$ref", "$dynamicRef", "$recursiveRef":
			visit(m.Value)
		case "$id", "$anchor", "$dynamicAnchor":
			named = true
		case "const", "default", "enum", "examples":
			// These are values, no schemas.
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
			// The members have names of their own.
			for _, s := range m.Value.Members {
				named = references(s.Value, visit) || named
			}
		default:
			named = references(m.Value, visit) || named
		}
	}
	return named
}
