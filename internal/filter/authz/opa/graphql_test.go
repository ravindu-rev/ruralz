// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/filter"
)

// outline returns how many values and fields a query has, at each level of its parts.
func outline(parts []*gqlPart) string {
	var set func(s *gqlSet) string
	set = func(s *gqlSet) string {
		if s == nil {
			return ""
		}
		out := "{"
		for _, f := range s.items {
			out += fmt.Sprintf("%d,%d,%d%s ", f.nodes, f.variables, f.defaults, set(f.set))
		}
		return out + "}"
	}
	var all []string
	for _, p := range parts {
		all = append(all, fmt.Sprintf("%t %s %s %d,%d,%d%s", p.kind == "fragment", p.name, p.on, p.nodes, p.variables, p.defaults, set(p.set)))
	}
	slices.Sort(all)
	return strings.Join(all, "\n")
}

// shapes returns what counts of each type of a schema.
func shapes(s *gqlSchema) string {
	var all []string
	for name, t := range s.types {
		all = append(all, fmt.Sprintf("%s %s %d %d %d %d", t.kind, name, t.size, t.bytes, t.args, len(t.links)))
	}
	slices.Sort(all)
	return fmt.Sprintf("%d %d %d %d\n%s", s.uses, s.most, s.args, s.nested, strings.Join(all, "\n"))
}

// TestGraphQLTrees checks that a syntax tree that OPA makes counts like the text that it
// is made of: a Node finds the same types, fields and values in both.
func TestGraphQLTrees(t *testing.T) {
	s := newSampler("graphql")
	trees := 0
	for range 3000 {
		text, parse, kind := s.query(3), "graphql.parse_query", "query"
		if s.IntN(3) == 0 {
			text, parse, kind = of(s, s.schema(), graphQLSchema), "graphql.parse_schema", "schema"
		}
		got := call(functions()["ruralz:"+strings.ReplaceAll(parse, ".", ":")].Func, newBudget(nil), strs(text))
		if got.err != nil {
			continue // No GraphQL.
		}
		trees++
		b := newBudget(nil)
		read := func(v ast.Value) string {
			if kind == "query" {
				return outline(newGQLReader(b, v, kind, false).query())
			}
			return shapes(newGQLReader(b, v, kind, false).schema())
		}
		// An empty list or object is a value in a text only.
		tree, want := read(ast.MustParseTerm(got.results[0]).Value), read(ast.String(strings.NewReplacer("{}", "", "[]", "").Replace(text)))
		if tree != want || b.err() != nil {
			t.Fatalf("%s\nhas a tree that is read as\n%s\nwant\n%s\n%v", text, tree, want, b.err())
		}
	}
	if trees < 1000 {
		t.Errorf("%d texts were GraphQL, want more", trees)
	}
}

// TestGraphQLRefusesOtherObjects checks that an object that is no syntax tree cannot decide.
func TestGraphQLRefusesOtherObjects(t *testing.T) {
	const field = `{"Alias":"a","Name":"a"}`
	operation := func(rest string) string {
		return `{"Operations":[{"Name":"","Operation":"query"` + rest + `}]}`
	}
	for name, tt := range map[string]struct {
		query string
		ok    bool
	}{
		"a field":                       {operation(`,"SelectionSet":[` + field + `]`), true},
		"a default":                     {operation(`,"SelectionSet":[` + field + `],"VariableDefinitions":[{"Variable":"v","Type":{"NamedType":"Int"},"DefaultValue":{"Kind":1,"Raw":"1"}}]`), true},
		"another member":                {operation(`,"SelectionSet":[` + field + `],"Other":1`), false},
		"a member of a field":           {operation(`,"SelectionSet":[{"Alias":"a","Name":"a","Other":1}]`), false},
		"an object in place of a list":  {operation(`,"SelectionSet":` + field), false},
		"a text in place of an object":  {operation(`,"SelectionSet":["a"]`), false},
		"a number in place of a text":   {operation(`,"SelectionSet":[{"Alias":"a","Name":1}]`), false},
		"a text in place of a number":   {operation(`,"SelectionSet":[{"Alias":"a","Name":"a","Arguments":[{"Name":"a","Value":{"Kind":"1","Raw":"1"}}]}]`), false},
		"a text in place of a flag":     {operation(`,"SelectionSet":[` + field + `],"VariableDefinitions":[{"Variable":"v","Type":{"NamedType":"Int"},"Used":"yes"}]`), false},
		"a member that is not there":    {operation(`,"SelectionSet":[` + field + `],"Directives":null`), true},
		"operations that are no list":   {`{"Operations":1}`, false},
		"a query that has no operation": {`{}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			res := decide(t, `allow if is_boolean(graphql.is_valid(input.request.body, "type Query {a(b: Int): Int}"))`, tt.query)
			if tt.ok && res.Outcome != filter.Continue || !tt.ok && !refused(res, errSteps) {
				t.Errorf("%+v, want it to be taken: %t", res, tt.ok)
			}
		})
	}
}

// TestGraphQLCountsRules sends queries for which the rules of GraphQL do more than their
// length tells. One with few of the same fields decides, one with many does not.
func TestGraphQLCountsRules(t *testing.T) {
	const schema = "type Query {a: Query b(x: Int): Int}"
	for name, query := range map[string]func(n int) string{
		"one field many times": func(n int) string { return "{" + strings.Repeat("b ", n) + "}" },
		"one field with different arguments": func(n int) string {
			return "{" + strings.Trim(numbered(n, func(i int) string { return fmt.Sprintf("b(x: %d)", i) }), "[]") + "}"
		},
		"fragments that lead to each other": func(n int) string {
			out := "{...F0}"
			for i := range n {
				out += fmt.Sprintf(" fragment F%d on Query {a {...F%d} b}", i, i+1)
			}
			return out + fmt.Sprintf(" fragment F%d on Query {b}", n)
		},
		"fragments in each other one": func(n int) string {
			names := ""
			for i := range n {
				names += fmt.Sprintf("...F%d ", i)
			}
			out := "{" + names + "}"
			for i := range n {
				out += fmt.Sprintf(" fragment F%d on Query {a {b}}", i)
			}
			return out
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := func(n int) *budget {
				b := newBudget(nil)
				graphqls()["graphql.is_valid"](b, strs(query(n), schema))
				return b
			}
			if err := b(5).err(); err != nil {
				t.Errorf("5: %v, want none", err)
			}
			if err := b(1000).err(); !errors.Is(err, errSteps) {
				t.Errorf("1000: %v, want errSteps", err)
			}
			few, more := maxSteps-b(20).left, maxSteps-b(40).left
			if start := maxSteps - b(1).left; more-start < 3*(few-start) {
				t.Errorf("40 take %d steps and 20 take %d, want more than twice as many", more-start, few-start)
			}
		})
	}
}
