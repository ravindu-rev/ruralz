// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonschema

import (
	"slices"

	sjs "github.com/santhosh-tekuri/jsonschema/v6"
)

// Obstacle returns the JSON Pointer of a keyword that keeps the document, whose
// root describes objects, from describing objects with the members names beside
// the members it is about, once names are required properties of its root and its
// root's minProperties and maxProperties count them
// (docs/architecture/06-ai-llm-gateway.md "MCP Server", inputSchemaFrom). It is
// the first such keyword in pointer order; found is false when there is none, and
// an object then passes with the members names exactly when it passes without
// them.
//
// These are the keywords that would judge a member of names too, at the root and
// in every schema that applies to the same object through $ref, allOf, anyOf,
// oneOf, not, if, then, else and dependentSchemas:
//
//   - one that names it: properties, required, dependentRequired,
//     dependentSchemas and dependencies, and a patternProperties name that
//     matches it;
//   - one that is about the whole object or each of its members: const, enum and
//     propertyNames, and, but for the root, where names become properties,
//     additionalProperties, unevaluatedProperties, minProperties and
//     maxProperties;
//   - a $dynamicRef whose target only the validation of a value finds.
//
// A reference from a value inside the object to the root is one too: that value
// would need the members names as well.
func (s *Schema) Obstacle(names []string) (keywordLocation string, found bool) {
	o := obstacles{root: s.root, names: make(map[string]bool, len(names)), object: map[*sjs.Schema]bool{}, read: map[*sjs.Schema]bool{}}
	for _, n := range names {
		o.names[n] = true
	}
	o.judge(s.root)
	o.follow(s.root)
	return o.at, o.found
}

// obstacles is one walk of a compiled document (Schema.Obstacle).
type obstacles struct {
	root  *sjs.Schema
	names map[string]bool
	// object holds the schemas seen that apply to the object itself, read those
	// whose references were followed.
	object, read map[*sjs.Schema]bool
	// at is the obstacle that comes first in pointer order.
	at    string
	found bool
}

// add records the keyword of c that toks lead to.
func (o *obstacles) add(c *sjs.Schema, toks ...string) {
	at, _ := pointerOf(c.Location)
	for _, t := range toks {
		at = appendToken(at, t)
	}
	if !o.found || comparePointers(at, o.at) < 0 {
		o.at, o.found = at, true
	}
}

// judge records what c, a schema that applies to the object itself, would say
// of the members names, then what the schemas do that it applies to the object.
func (o *obstacles) judge(c *sjs.Schema) {
	if o.object[c] {
		return
	}
	o.object[c] = true
	o.named(c)
	for _, k := range []struct {
		keyword string
		set     bool
	}{
		{"const", c.Const != nil},
		{"enum", c.Enum != nil},
		{"propertyNames", !takesAll(c.PropertyNames)},
		{"minProperties", c != o.root && c.MinProperties != nil},
		{"maxProperties", c != o.root && c.MaxProperties != nil},
		{"additionalProperties", c != o.root && !additional(c)},
		{"unevaluatedProperties", c != o.root && !takesAll(c.UnevaluatedProperties)},
	} {
		if k.set {
			o.add(c, k.keyword)
		}
	}
	for _, e := range edges(c) {
		switch e.kw {
		case "$ref", "$recursiveRef", "not", "allOf", "anyOf", "oneOf", "if", "then", "else", "dependentSchemas", "dependencies":
			o.judge(e.child)
		case "$dynamicRef":
			if dynamic(c) {
				o.add(c, e.kw)
				continue
			}
			o.judge(e.child)
		default:
			// Another keyword applies its schema to a member or an item.
		}
	}
}

// named records the keywords of c that name a member of names.
func (o *obstacles) named(c *sjs.Schema) {
	among := func(n string) bool { return o.names[n] }
	if slices.ContainsFunc(c.Required, among) {
		o.add(c, "required")
	}
	for n := range c.Properties {
		if among(n) {
			o.add(c, "properties", n)
		}
	}
	for re := range c.PatternProperties {
		for n := range o.names {
			if re.MatchString(n) {
				o.add(c, "patternProperties", re.String())
				break
			}
		}
	}
	for n, list := range c.DependentRequired {
		if among(n) || slices.ContainsFunc(list, among) {
			o.add(c, "dependentRequired", n)
		}
	}
	for n := range c.DependentSchemas {
		if among(n) {
			o.add(c, "dependentSchemas", n)
		}
	}
	for n, v := range c.Dependencies {
		if list, _ := v.([]string); among(n) || slices.ContainsFunc(list, among) {
			o.add(c, "dependencies", n)
		}
	}
}

// follow records every reference to the root in c and what it reaches.
func (o *obstacles) follow(c *sjs.Schema) {
	if o.read[c] {
		return
	}
	o.read[c] = true
	if dynamic(c) && c.DynamicRef.Anchor == o.root.DynamicAnchor {
		o.add(c, "$dynamicRef")
	}
	for _, e := range edges(c) {
		if e.child != o.root {
			o.follow(e.child)
			continue
		}
		if e.sub == "" {
			o.add(c, e.kw)
		} else {
			o.add(c, e.kw, e.sub)
		}
	}
}

// dynamic reports whether c has a $dynamicRef whose target depends on the
// schemas that led to it; any other is a $ref.
func dynamic(c *sjs.Schema) bool {
	d := c.DynamicRef
	return d != nil && d.Ref != nil && d.Anchor != "" && d.Ref.DynamicAnchor == d.Anchor
}

// takesAll reports whether c, nil for a keyword that is absent, is the schema
// true.
func takesAll(c *sjs.Schema) bool { return c == nil || c.Bool != nil && *c.Bool }

// additional reports whether the additionalProperties of c take every member.
func additional(c *sjs.Schema) bool {
	switch a := c.AdditionalProperties.(type) {
	case bool:
		return a
	case *sjs.Schema:
		return takesAll(a)
	default:
		return true
	}
}
