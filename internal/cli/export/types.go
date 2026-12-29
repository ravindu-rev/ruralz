// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/grpc/argschema"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// typeRef is what stands before the name of a type where a schema refers to it.
const typeRef = "#/components/schemas/"

// typeSet has the message types and the enums of one descriptor set.
type typeSet struct {
	types *argschema.Types
	// used are the schemas of the operations, which refer to the types.
	used []*tree.Node
}

// typesOf returns the types of the descriptor set of.
func (c *collector) typesOf(of *transcode.Shared) *typeSet {
	s := c.types[of]
	if s == nil {
		s = &typeSet{types: argschema.NewTypes(typeRef)}
		c.types[of], c.sets = s, append(c.sets, s)
	}
	return s
}

// request returns what the requests of the rule b hold that have an HTTP method and a path
// of these segments.
func (s *typeSet) request(b *httprule.Binding, method string, path []httprule.Segment) (*request, error) {
	p, err := s.types.Parts(b, method, path)
	if err != nil {
		return nil, err
	}
	schema := func(doc map[string]any) *tree.Node {
		n := tree.FromJSON(doc)
		s.used = append(s.used, n)
		return n
	}
	r := &request{anyBody: p.Content, optional: !p.Needed, description: p.Choices, bytes: p.Bytes}
	for _, doc := range p.Path {
		r.path = append(r.path, schema(doc))
	}
	for _, q := range p.Query {
		r.others = append(r.others, Parameter{Name: q.Name, In: InQuery, Required: q.Needed, Schema: schema(q.Schema)})
	}
	if p.Body != nil {
		r.body = schema(p.Body)
	}
	return r, nil
}

// reached returns the types that the operations refer to, by name, with those that they
// refer to in turn, and the text of each reference.
func (s *typeSet) reached() (types map[string]*tree.Node, refs []*tree.Node) {
	types = map[string]*tree.Node{}
	for open := slices.Clone(s.used); len(open) > 0; {
		n := open[len(open)-1]
		open = append(open[:len(open)-1], n.Items...)
		for _, m := range n.Members {
			// A field named $ref has a schema there, which is no text.
			if m.Key != "$ref" || m.Value.Kind != tree.KindString {
				open = append(open, m.Value)
				continue
			}
			refs = append(refs, m.Value)
			name := strings.TrimPrefix(m.Value.Text, typeRef)
			if types[name] == nil {
				types[name] = tree.FromJSON(s.types.Schemas()[name])
				open = append(open, types[name])
			}
		}
	}
	return types, refs
}

// nameTypes gives each type that the operations refer to a place in the document, under
// its name in the descriptors. Two descriptor sets may have another type under one name, as
// two versions of an API do: all types of the later one then have "-2" behind their names,
// or "-3" and so on, which no name in a descriptor holds.
func (c *collector) nameTypes() {
	suffixes, refs := make([]string, len(c.sets)), make([][]*tree.Node, len(c.sets))
	for i, s := range c.sets {
		var types map[string]*tree.Node
		types, refs[i] = s.reached()
		for n := 2; c.clashes(types, suffixes[i]); n++ {
			suffixes[i] = "-" + strconv.Itoa(n)
		}
		for name, schema := range types {
			c.api.Types[name+suffixes[i]] = schema
		}
	}
	// Types that are equal still refer to the same names here, so they are compared first.
	for i, suffix := range suffixes {
		for _, ref := range refs[i] {
			ref.Text += suffix
		}
	}
}

// clashes reports whether the document has another type under one of these names.
func (c *collector) clashes(types map[string]*tree.Node, suffix string) bool {
	for name, schema := range types {
		if other := c.api.Types[name+suffix]; other != nil && !reflect.DeepEqual(other, schema) {
			return true
		}
	}
	return false
}
