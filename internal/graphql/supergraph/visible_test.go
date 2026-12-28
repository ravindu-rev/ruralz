// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestHiddenArgumentOfDirective checks that clients neither see nor give an
// argument of a directive that is @inaccessible, and that the subgraphs, which
// see the whole graph, keep it.
func TestHiddenArgumentOfDirective(t *testing.T) {
	s := mustRead(t, compose(`@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`, `
type Query @join__type(graph: A) { a: Int }
scalar Shy @join__type(graph: A) @inaccessible
directive @first(shyA: Int @inaccessible, by: Int) on FIELD
directive @second(shyB: Shy @inaccessible, by: Int) on FIELD
directive @third(shyC: Shy, by: Int) on FIELD
`, "a"))

	const document = `{ __schema { directives { name args { name } } } }`
	p, err := s.Prepare(mustOperation(t, document), nil, limits(), budget())
	if err != nil {
		t.Fatal(err)
	}
	// A directive with an argument that clients see, of a type that they do
	// not, is none of theirs; one whose argument is hidden goes without it.
	for text, want := range map[string]bool{
		`{"name":"first","args":[{"name":"by"}]}`:  true,
		`{"name":"second","args":[{"name":"by"}]}`: true,
		"third": false, "shy": false, "Shy": false,
	} {
		if got := strings.Contains(answer(p), text); got != want {
			t.Errorf("the answer to %s holds %q: %t, want %t\n%s", document, text, got, want, answer(p))
		}
	}
	if api := s.API(); strings.Contains(api, "shy") || strings.Contains(api, "Shy") {
		t.Errorf("API holds what is @inaccessible:\n%s", api)
	}

	for document, want := range map[string]string{
		`{ a @first(by: 1) b: a @second(by: 1) }`: "",
		`{ a @first(shyA: 1) }`:                   messageArgument,
		`{ a @second(shyB: 1) }`:                  messageArgument,
		`{ a @third(by: 1) }`:                     messageDirective,
	} {
		_, err := s.Prepare(mustOperation(t, document), nil, limits(), budget())
		if want == "" {
			if err != nil {
				t.Errorf("Prepare(%s) = %v, want none", document, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("Prepare(%s) = nil, want %q", document, want)
			continue
		}
		if message, _ := place(t, document, err); message != want {
			t.Errorf("Prepare(%s) = %q, want %q", document, message, want)
		}
		if text := strings.ToLower(err.Error()); strings.Contains(text, "shy") {
			t.Errorf("the refusal %q names what is @inaccessible", text)
		}
	}

	for name, sdl := range map[string]string{"Definition": s.Definition, "the schema of the subgraph": s.Subgraphs[0].SDL} {
		schema, err := syntax.ParseSchema(sdl)
		if err != nil {
			t.Fatalf("%s does not parse: %v", name, err)
		}
		got := map[string]string{}
		for i := range schema.Definitions {
			if d := &schema.Definitions[i]; d.Kind == syntax.DirectiveDefinition {
				var as []string
				for j := range d.Arguments {
					as = append(as, d.Arguments[j].Name)
				}
				got[d.Name] = strings.Join(as, " ")
			}
		}
		for directive, want := range map[string]string{"first": "shyA by", "second": "shyB by", "third": "shyC by"} {
			if got[directive] != want {
				t.Errorf("@%s has the arguments %q in %s, want %q", directive, got[directive], name, want)
			}
		}
	}
}
