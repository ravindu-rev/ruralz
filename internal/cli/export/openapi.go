// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

// OpenAPIVersion is the openapi member of every exported document.
const OpenAPIVersion = "3.1.0"

// OpenAPI returns the OpenAPI 3.1.0 document of api, what Operations
// returned for v, as a value tree (package documentation, "OpenAPI").
// Write it with internal/config/profile's encoders and
// EncodeOptions.Verbatim, so its strings stay as they are. The schemas
// are copies, so the document shares no node with v.
func OpenAPI(v *hub.Validated, api API) *tree.Node {
	title, version := "", ""
	if v != nil && v.Bundle != nil {
		title, version = gatewayName(v.Bundle), v.Revision.Digest.Short()
	}
	paths := mapping()
	var item *tree.Node
	last := ""
	for _, op := range documentOrder(api.Operations) {
		if item == nil || op.Path != last {
			item = mapping()
			paths.Members = append(paths.Members, member(op.Path, item))
			last = op.Path
		}
		item.Members = append(item.Members, member(strings.ToLower(op.Method), operation(op)))
	}
	doc := mapping(
		member("openapi", str(OpenAPIVersion)),
		member("info", mapping(member("title", str(title)), member("version", str(version)))),
		member("paths", paths),
	)
	if len(api.Types) > 0 {
		schemas := mapping()
		for _, name := range slices.Sorted(maps.Keys(api.Types)) {
			schemas.Members = append(schemas.Members, member(name, api.Types[name].Clone()))
		}
		doc.Members = append(doc.Members, member("components", mapping(member("schemas", schemas))))
	}
	return doc
}

// operation returns the Operation Object of op: its operationId, its description
// when it has one, its parameters and, with a body schema, a JSON request body, or
// one of any media type. required stands where it is true, which is not its default.
func operation(op Operation) *tree.Node {
	n := mapping(member("operationId", str(op.OperationID)))
	if op.Description != "" {
		n.Members = append(n.Members, member("description", str(op.Description)))
	}
	if len(op.Params) > 0 {
		params := list()
		for _, p := range op.Params {
			one := mapping(member("name", str(p.Name)), member("in", str(string(p.In))))
			if p.Required {
				one.Members = append(one.Members, member("required", boolean(true)))
			}
			one.Members = append(one.Members, member("schema", p.Schema.Clone()))
			params.Items = append(params.Items, one)
		}
		n.Members = append(n.Members, member("parameters", params))
	}
	if op.Body != nil || op.AnyBody {
		body, content := mapping(), member("*/*", mapping())
		if op.Body != nil {
			content = member("application/json", mapping(member("schema", op.Body.Clone())))
		}
		if !op.BodyOptional {
			body.Members = append(body.Members, member("required", boolean(true)))
		}
		body.Members = append(body.Members, member("content", mapping(content)))
		n.Members = append(n.Members, member("requestBody", body))
	}
	return n
}

// mapping returns a map node of members.
func mapping(members ...tree.Member) *tree.Node {
	return &tree.Node{Kind: tree.KindMap, Members: members}
}

// list returns a list node of items.
func list(items ...*tree.Node) *tree.Node {
	return &tree.Node{Kind: tree.KindList, Items: items}
}

// member returns the member key of a map node.
func member(key string, v *tree.Node) tree.Member { return tree.Member{Key: key, Value: v} }

// str returns a string node.
func str(s string) *tree.Node { return &tree.Node{Kind: tree.KindString, Text: s} }

// boolean returns a bool node.
func boolean(b bool) *tree.Node { return &tree.Node{Kind: tree.KindBool, Bool: b} }
