// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package mcpschema reads what the Model Context Protocol says of a tool's
// input schema beside JSON Schema itself
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"): its root of type
// object, and the x-mcp-header annotations, whose parameters a client
// repeats in Mcp-Param-* header fields. A client drops a tool that breaks
// one of these rules from its list, so validation refuses the tool first.
// It also says where a request has the arguments that the schema asks for.
package mcpschema

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// Annotation is the member of a parameter's schema that asks clients to
// repeat its value in the header field Mcp-Param-<annotation>
// (https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http).
const Annotation = "x-mcp-header"

// IsObject reports whether the root of schema, a decoded JSON Schema
// document, has "type": "object", as MCP requires of the schemas of a tool.
func IsObject(schema any) bool {
	m, ok := schema.(map[string]any)
	return ok && m["type"] == "object"
}

// InQuery reports whether the arguments of a tool are parameters of the query, which they
// are for an HTTP method whose requests have no body. They are the members of a JSON body
// otherwise.
func InQuery(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodDelete:
		return true
	default:
		return false
	}
}

// Param is a parameter whose value a client repeats in a header field.
type Param struct {
	// Header is the annotation: the field is Mcp-Param-<Header>.
	Header string
	// Type is the parameter's type: string, integer or boolean.
	Type string
	// Path are the property names that lead to the parameter from the root.
	Path []string
}

// Fault is an annotation that MCP forbids.
type Fault struct {
	// Pointer is the JSON Pointer of the annotation in its schema.
	Pointer string
	// Reason is what is wrong with it, a sentence about "it".
	Reason string
}

// Params returns the parameters that the annotations of schema, a decoded
// JSON Schema document, name, and every annotation MCP forbids, both in the
// order of a walk that takes members by name. An annotation is the
// Annotation member of a subschema; the same name inside a value, such as a
// default or an example, or as the name of a property, is none. It is valid
// only when it is a non-empty RFC 9110 token, on a property of type
// integer, string or boolean, reached from the root through "properties"
// alone, and unlike every other annotation of the schema, letter case
// aside.
func Params(schema any) ([]Param, []Fault) {
	s := scan{seen: map[string]string{}}
	s.schema(schema, "", nil, true)
	return s.params, s.faults
}

// scan is one walk of a schema.
type scan struct {
	params []Param
	faults []Fault
	// seen maps each annotation in lower case to the pointer of its first
	// use.
	seen map[string]string
}

// schema visits the subschema v at pointer. path are the property names
// that lead to it from the root while reachable says that nothing but
// "properties" does.
func (s *scan) schema(v any, pointer string, path []string, reachable bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if a, annotated := m[Annotation]; annotated {
		s.annotation(a, m["type"], pointer+"/"+Annotation, path, reachable)
	}
	for _, keyword := range slices.Sorted(maps.Keys(m)) {
		at := pointer + "/" + escape(keyword)
		switch keyword {
		case "properties":
			for _, name := range names(m[keyword]) {
				s.schema(member(m[keyword], name), at+"/"+escape(name), append(slices.Clip(path), name), reachable)
			}
		case "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies":
			for _, name := range names(m[keyword]) {
				s.schema(member(m[keyword], name), at+"/"+escape(name), nil, false)
			}
		case "items", "prefixItems", "additionalItems", "unevaluatedItems", "contains",
			"additionalProperties", "unevaluatedProperties", "propertyNames",
			"allOf", "anyOf", "oneOf", "not", "if", "then", "else", "contentSchema":
			list, ok := m[keyword].([]any)
			if !ok {
				s.schema(m[keyword], at, nil, false)
				continue
			}
			for i, e := range list {
				s.schema(e, at+"/"+strconv.Itoa(i), nil, false)
			}
		default:
		}
	}
}

// annotation checks the annotation a at pointer, on a subschema whose type
// keyword is typ.
func (s *scan) annotation(a, typ any, pointer string, path []string, reachable bool) {
	fault := func(reason string) { s.faults = append(s.faults, Fault{Pointer: pointer, Reason: reason}) }
	header, ok := a.(string)
	if !ok || header == "" {
		fault("it is not a non-empty string")
		return
	}
	if !httpfield.IsToken(header) {
		fault("it holds a byte that no header field name has")
		return
	}
	lower := strings.ToLower(header)
	first, repeated := s.seen[lower]
	if !repeated {
		s.seen[lower] = pointer
	}
	t, _ := typ.(string)
	switch {
	case len(path) == 0 && reachable:
		fault("it is on the root of the schema, which is no parameter")
	case !reachable:
		fault("it is on a schema that properties alone do not reach from the root")
	case t != "string" && t != "integer" && t != "boolean":
		fault("its parameter is not of type string, integer or boolean")
	case repeated:
		fault("it repeats the annotation at " + first + ", letter case aside")
	default:
		s.params = append(s.params, Param{Header: header, Type: t, Path: path})
	}
}

// names returns the member names of v in order; none unless v is an
// object.
func names(v any) []string {
	m, _ := v.(map[string]any)
	return slices.Sorted(maps.Keys(m))
}

// member returns the member name of the object v.
func member(v any, name string) any {
	m, _ := v.(map[string]any)
	return m[name]
}

// escape returns name as a token of a JSON Pointer (RFC 6901).
func escape(name string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
}
