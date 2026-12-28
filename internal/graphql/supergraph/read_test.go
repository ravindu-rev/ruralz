// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astvalidation"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// dump writes what Read found out about the subgraphs of s.
func dump(s *Supergraph) string {
	var b strings.Builder
	for i := range s.Subgraphs {
		g := &s.Subgraphs[i]
		fmt.Fprintf(&b, "# subgraph %s at %s, line %d\n", g.Name, g.Path, g.Position.Line)
		b.WriteString(dumpNodes(g))
		b.WriteString(g.SDL)
		b.WriteString("\n")
	}
	return b.String()
}

// dumpNodes writes what the planner is told of g beside its schema.
func dumpNodes(g *Subgraph) string {
	var b strings.Builder
	list := func(kind string, ns []Node) {
		for _, n := range ns {
			fmt.Fprintf(&b, "%s %s", kind, n.Type)
			if len(n.Fields) > 0 {
				fmt.Fprintf(&b, ": %s", strings.Join(n.Fields, " "))
			}
			if len(n.External) > 0 {
				fmt.Fprintf(&b, " | external %s", strings.Join(n.External, " "))
			}
			b.WriteString("\n")
		}
	}
	list("root", g.Roots)
	list("child", g.Children)
	sets := func(kind string, ss []FieldSet) {
		for _, s := range ss {
			fmt.Fprintf(&b, "%s %s", kind, s.Type)
			if s.Field != "" {
				b.WriteString("." + s.Field)
			}
			fmt.Fprintf(&b, " { %s }", s.Set)
			if s.SourceOnly {
				b.WriteString(" source only")
			}
			if s.Conditional {
				b.WriteString(" conditional")
			}
			b.WriteString("\n")
		}
	}
	sets("key", g.Keys)
	sets("requires", g.Requires)
	sets("provides", g.Provides)
	for _, a := range g.EntityInterfaces {
		fmt.Fprintf(&b, "entity interface %s: %s\n", a.Interface, strings.Join(a.Objects, " "))
	}
	for _, a := range g.InterfaceObjects {
		fmt.Fprintf(&b, "interface object %s: %s\n", a.Interface, strings.Join(a.Objects, " "))
	}
	if len(g.Entities) > 0 {
		fmt.Fprintf(&b, "entities %s\n", strings.Join(g.Entities, " "))
	}
	return b.String()
}

// TestRead reads whole supergraphs of both versions, composed from two and
// from three subgraphs, and compares what it finds with a golden file: what
// each subgraph has and resolves, the schema for plans and the one for
// clients.
func TestRead(t *testing.T) {
	files, err := filepath.Glob("testdata/*.graphql")
	if err != nil || len(files) < 4 {
		t.Fatalf("%d supergraphs, %v, want 4 or more", len(files), err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".graphql")
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile(file) //nolint:gosec // The path is one of this directory's testdata.
			if err != nil {
				t.Fatal(err)
			}
			s := mustRead(t, string(src))
			got := dump(s) + "# definition\n" + s.Definition + "\n# clients\n" + s.API() + "\n"
			golden := filepath.Join("testdata", name+".txt")
			if *update {
				if err := os.WriteFile(golden, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden) //nolint:gosec // The path is one of this directory's testdata.
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("Read(%s) =\n%s\nwant\n%s", file, got, want)
			}
			for _, g := range s.Subgraphs {
				validSchema(t, "the schema of "+g.Name, g.SDL, true)
			}
			validSchema(t, "the definition", s.Definition, true)
			validSchema(t, "the schema of clients", s.API(), false)
		})
	}
}

// validSchema checks with another reader of schemas that sdl is one. With
// planned set it is one for the planner, in which a union is an interface
// without fields.
func validSchema(t *testing.T, what, sdl string, planned bool) {
	t.Helper()
	d, report := astparser.ParseGraphqlDocumentString(sdl)
	if report.HasErrors() {
		t.Fatalf("%s does not parse: %s", what, report.Error())
	}
	if err := asttransform.MergeDefinitionWithBaseSchema(&d); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	rules := []astvalidation.Rule{
		astvalidation.UniqueOperationTypes(), astvalidation.UniqueTypeNames(), astvalidation.UniqueFieldDefinitionNames(),
		astvalidation.UniqueEnumValueNames(), astvalidation.UniqueUnionMemberTypes(), astvalidation.KnownTypeNames(),
		astvalidation.ImplementTransitiveInterfaces(), astvalidation.ImplementingTypesAreSupersets(), astvalidation.DirectivesAreUniquePerLocation(),
	}
	if !planned {
		rules = append(rules, astvalidation.PopulatedTypeBodies())
	}
	report = operationreport.Report{}
	if astvalidation.NewDefinitionValidator(rules...).Validate(&d, &report); report.HasErrors() {
		t.Errorf("%s is not valid: %s\n%s", what, report.Error(), sdl)
	}
}
