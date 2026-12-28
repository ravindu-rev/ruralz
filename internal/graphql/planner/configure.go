// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/asttransform"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// engine is a supergraph as the engine takes it. It never changes, and any
// number of operations are planned with it at a time.
type engine struct {
	of *supergraph.Supergraph
	// sources are the subgraphs by their places, nil for one without a type,
	// which nothing can be asked of, and facts what the proof of a plan
	// takes from each, and from the whole graph.
	sources []plan.DataSource
	facts   []*facts
	whole   *facts
	// fields are the fields with arguments by their names, and required those
	// of these names that the engine may add to an operation.
	fields     map[string][]plan.FieldConfiguration
	required   []string
	definition *ast.Document
	// possible has the object types that clients see of each type, once more
	// with the name of the type itself for an interface that has keys.
	possible map[string][]map[string]struct{}
}

// configure makes the configuration of the engine for s, or says what of it
// the engine does not take.
func configure(s *supergraph.Supergraph) (e *engine, findings []graphql.Finding) {
	e = &engine{of: s, sources: make([]plan.DataSource, len(s.Subgraphs))}
	report := func(name string, at syntax.Position, err error) {
		findings = append(findings, graphql.Finding{
			Code: supergraph.Code, Subgraph: name, Position: at,
			Message: "no operation can be planned with it: " + line(err.Error()),
		})
	}
	definition, err := schemaOf(s.Definition)
	if err != nil {
		report("", syntax.Position{Line: 1, Column: 1}, err)
		return nil, findings
	}
	e.definition = definition
	e.arguments()
	if e.whole, err = wholeFacts(s.Definition); err != nil {
		report("", syntax.Position{Line: 1, Column: 1}, err)
		return nil, findings
	}
	for i := range s.Subgraphs {
		g := &s.Subgraphs[i]
		of, err := subgraphFacts(g)
		if err != nil {
			report(g.Name, g.Position, err)
			continue
		}
		e.facts = append(e.facts, of)
		if g.SDL == "" {
			continue
		}
		if err := e.source(i); err != nil {
			report(g.Name, g.Position, err)
		}
	}
	if len(findings) > 0 {
		return nil, findings
	}
	e.possible = e.whole.possible()
	for i := range s.Subgraphs {
		for _, a := range s.Subgraphs[i].EntityInterfaces {
			if of := e.possible[a.Interface]; len(of) == 1 {
				with := maps.Clone(of[0])
				with[a.Interface] = struct{}{}
				e.possible[a.Interface] = append(of, with)
			}
		}
	}
	return e, nil
}

// share returns the set of object types that all plans have for the type
// called name where it is types, and true then. The engine makes one for each
// field.
func (e *engine) share(name string, types map[string]struct{}) (map[string]struct{}, bool) {
	for _, one := range e.possible[name] {
		if maps.Equal(one, types) {
			return one, true
		}
	}
	return types, false
}

// line returns s as one line of a bounded length, for a message that names
// what the engine says.
func line(s string) string {
	const most = 400
	var b strings.Builder
	for word := range strings.FieldsSeq(s) {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		// One byte more than there may be shows that there are more.
		if b.WriteString(word[:min(len(word), max(0, most+1-b.Len()))]); b.Len() > most {
			return strings.ToValidUTF8(b.String()[:most], "") + "..."
		}
	}
	return b.String()
}

// schemaOf parses the SDL of the whole graph.
func schemaOf(sdl string) (*ast.Document, error) {
	def, report := astparser.ParseGraphqlDocumentString(sdl)
	if report.HasErrors() {
		return nil, &report
	}
	return &def, asttransform.MergeDefinitionWithBaseSchemaWithInternal(&def, false)
}

// arguments sets fields and required. The engine passes on the arguments of
// those fields alone that it is told of, and looks through all it is told of
// for each field of an operation.
func (e *engine) arguments() {
	e.fields = map[string][]plan.FieldConfiguration{}
	for _, f := range e.of.Fields {
		c := plan.FieldConfiguration{TypeName: f.Type, FieldName: f.Field}
		for _, a := range f.Arguments {
			c.Arguments = append(c.Arguments, plan.ArgumentConfiguration{Name: a, SourceType: plan.FieldArgumentSource})
		}
		e.fields[f.Field] = append(e.fields[f.Field], c)
	}
	seen := map[string]bool{}
	for i := range e.of.Subgraphs {
		for _, set := range e.of.Subgraphs[i].Requires {
			for name := range strings.FieldsFuncSeq(set.Set, func(r rune) bool { return !syntax.IsName("_" + string(r)) }) {
				if len(e.fields[name]) > 0 && !seen[name] {
					seen[name] = true
					e.required = append(e.required, name)
				}
			}
		}
	}
}

// source makes the data source of the subgraph i, which plans requests and has
// no way to send one.
func (e *engine) source(i int) error {
	g := &e.of.Subgraphs[i]
	// The engine reads the types that _entities can return from a second
	// SDL, and nothing else of it.
	service := g.SDL
	if len(g.Entities) > 0 {
		var stubs strings.Builder
		for _, name := range g.Entities {
			fmt.Fprintf(&stubs, "type %s @key(fields: \"__typename\") { __typename: String }\n", name)
		}
		service = stubs.String()
	}
	schema, err := graphql_datasource.NewSchemaConfiguration(g.SDL, &graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: service})
	if err != nil {
		return err
	}
	custom, err := graphql_datasource.NewConfiguration(graphql_datasource.ConfigurationInput{
		Fetch:               &graphql_datasource.FetchConfiguration{URL: urlOf(i), Method: http.MethodPost},
		Subscription:        &graphql_datasource.SubscriptionConfiguration{URL: urlOf(i)},
		SchemaConfiguration: schema,
	})
	if err != nil {
		return err
	}
	factory := &graphql_datasource.Factory[graphql_datasource.Configuration]{}
	ds, err := plan.NewDataSourceConfigurationWithName(strconv.Itoa(i), g.Name, factory, metadataOf(g), custom)
	if err != nil {
		return err
	}
	e.sources[i] = ds
	return nil
}

// metadataOf returns what the engine is told of the subgraph g.
func metadataOf(g *supergraph.Subgraph) *plan.DataSourceMetadata {
	m := &plan.DataSourceMetadata{RootNodes: nodes(g.Roots), ChildNodes: nodes(g.Children)}
	m.Keys, m.Requires, m.Provides = sets(g.Keys), sets(g.Requires), sets(g.Provides)
	m.EntityInterfaces, m.InterfaceObjects = abstracts(g.EntityInterfaces), abstracts(g.InterfaceObjects)
	return m
}

func nodes(ns []supergraph.Node) plan.TypeFields {
	out := make(plan.TypeFields, len(ns))
	for i, n := range ns {
		out[i] = plan.TypeField{TypeName: n.Type, FieldNames: n.Fields, ExternalFieldNames: n.External}
	}
	return out
}

func sets(ss []supergraph.FieldSet) plan.FederationFieldConfigurations {
	out := make(plan.FederationFieldConfigurations, len(ss))
	for i, s := range ss {
		out[i] = plan.FederationFieldConfiguration{
			TypeName: s.Type, FieldName: s.Field, SelectionSet: s.Set, DisableEntityResolver: s.SourceOnly,
		}
		if s.Conditional {
			// The engine only looks at whether there is a condition.
			out[i].Conditions = []plan.KeyCondition{{Coordinates: []plan.FieldCoordinate{{TypeName: s.Type}}}}
		}
	}
	return out
}

func abstracts(as []supergraph.Abstract) []plan.EntityInterfaceConfiguration {
	var out []plan.EntityInterfaceConfiguration
	for _, a := range as {
		out = append(out, plan.EntityInterfaceConfiguration{InterfaceTypeName: a.Interface, ConcreteTypeNames: a.Objects})
	}
	return out
}
