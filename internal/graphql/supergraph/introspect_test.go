// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// described is a supergraph with everything that introspection shows, and
// with what it must not.
func described(t *testing.T) *Supergraph {
	t.Helper()
	return mustRead(t, `"The schema \"of\" tests"
`+compose(`@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`, `
"""
Where a query
  begins
"""
type Query @join__type(graph: A) {
  "One item"
  item("Its key" id: ID! = "a\"b", old: Int @deprecated(reason: "use id"), hidden: Int @inaccessible): Item
  items(filter: Filter = {names: ["a", "b"], kind: BIG, not: null}): [[Item!]]!
  old: Int @deprecated
  older: Int @deprecated(reason: "gone \u00e9")
  any: Any
  when: When
  hidden: Int @inaccessible
}
type Mutation @join__type(graph: A) { put(by: By!): Item }
interface Node @join__type(graph: A) { id: ID! }
interface Named implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID! name: String }
type Item implements Node & Named @join__type(graph: A) @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Named") { id: ID! name: String kind: Kind }
type Other implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID! weight(unit: String): Float! }
type Ghost implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") @inaccessible { id: ID! }
union Any @join__type(graph: A) @join__unionMember(graph: A, member: "Item") @join__unionMember(graph: A, member: "Other") @join__unionMember(graph: A, member: "Ghost") = Item | Other | Ghost
enum Kind @join__type(graph: A) {
  "Not big"
  SMALL @join__enumValue(graph: A)
  BIG @join__enumValue(graph: A) @deprecated(reason: "too big")
  SECRET @join__enumValue(graph: A) @inaccessible
}
input Filter @join__type(graph: A) { names: [String!] kind: Kind = SMALL not: Filter old: Int @deprecated hidden: Int @inaccessible }
input By @join__type(graph: A) @oneOf { id: ID name: String }
"A moment"
scalar When @join__type(graph: A) @specifiedBy(url: "https://when.example/spec")
"Says more"
directive @more(by: Int! = 1, hidden: Int @inaccessible, "Why" why: [String!] = ["a"]) repeatable on FIELD | QUERY
directive @quiet on QUERY
`, "a"))
}

// standard is an introspection that asks for everything there is, wrappers
// of types to nine levels.
const standard = `
query Everything {
  __schema {
    description
    queryType { name kind }
    mutationType { name kind }
    subscriptionType { name kind }
    types { ...Whole }
    directives { name description isRepeatable locations args(includeDeprecated: true) { ...Input } }
  }
}
fragment Whole on __Type {
  kind name description specifiedByURL isOneOf
  fields(includeDeprecated: true) {
    name description
    args(includeDeprecated: true) { ...Input }
    type { ...Reference }
    isDeprecated deprecationReason
  }
  inputFields(includeDeprecated: true) { ...Input }
  interfaces { ...Reference }
  enumValues(includeDeprecated: true) { name description isDeprecated deprecationReason }
  possibleTypes { ...Reference }
}
fragment Input on __InputValue { name description type { ...Reference } defaultValue isDeprecated deprecationReason }
fragment Reference on __Type { kind name ofType { kind name ofType { kind name ofType { kind name ofType { kind name ofType { kind name } } } } } }
`

// The answer of standard.
type (
	answerType struct {
		Kind, Name, Description, SpecifiedByURL *string
		IsOneOf                                 *bool
		Fields                                  []answerField
		InputFields                             []answerInput
		Interfaces, PossibleTypes               []answerType
		EnumValues                              []answerField
		OfType                                  *answerType
	}
	answerField struct {
		Name              string
		Description       *string
		Args              []answerInput
		Type              answerType
		IsDeprecated      bool
		DeprecationReason *string
	}
	answerInput struct {
		Name              string
		Description       *string
		Type              answerType
		DefaultValue      *string
		IsDeprecated      bool
		DeprecationReason *string
	}
	answerSchema struct {
		Description                               *string
		QueryType, MutationType, SubscriptionType *answerType
		Types                                     []answerType
		Directives                                []struct {
			Name         string
			Description  *string
			IsRepeatable bool
			Locations    []string
			Args         []answerInput
		}
	}
)

// or returns the text of s, or the empty string for null.
func or(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// reference returns the type that a says.
func (a *answerType) reference(t *testing.T) *syntax.Type {
	t.Helper()
	switch or(a.Kind) {
	case "NON_NULL":
		of := *a.OfType.reference(t)
		of.NonNull = true
		return &of
	case "LIST":
		return &syntax.Type{Elem: a.OfType.reference(t)}
	default:
		if a.OfType != nil || a.Name == nil {
			t.Fatalf("the type %v is neither named nor of another", a)
		}
		return &syntax.Type{Name: *a.Name}
	}
}

// deprecated returns the directive that a reason says.
func deprecated(t *testing.T, is bool, reason *string) []syntax.Directive {
	t.Helper()
	if is != (reason != nil) {
		t.Fatalf("isDeprecated = %t with the reason %q", is, or(reason))
	}
	if !is {
		return nil
	}
	return []syntax.Directive{{Name: "deprecated", Arguments: []syntax.Argument{{Name: "reason", Value: syntax.Value{Kind: syntax.StringValue, Text: *reason}}}}}
}

// inputs returns the definitions that as say.
func inputs(t *testing.T, as []answerInput) []syntax.FieldDefinition {
	t.Helper()
	var fs []syntax.FieldDefinition
	for i := range as {
		a := &as[i]
		f := syntax.FieldDefinition{Name: a.Name, Description: or(a.Description), Type: a.Type.reference(t), Directives: deprecated(t, a.IsDeprecated, a.DeprecationReason)}
		if a.DefaultValue != nil {
			d, err := syntax.ParseExecutable("{a(b: "+*a.DefaultValue+")}", 1000)
			if err != nil {
				t.Fatalf("the default value %s does not parse: %v", *a.DefaultValue, err)
			}
			f.Default = &d.Operations[0].Selections[0].Arguments[0].Value
		}
		fs = append(fs, f)
	}
	return fs
}

// definitions returns the schema that an answer of standard says.
func (a *answerSchema) definitions(t *testing.T) []syntax.Definition {
	t.Helper()
	root := syntax.Definition{Kind: syntax.SchemaDefinition, Description: or(a.Description)}
	for _, r := range []struct {
		op syntax.OperationType
		t  *answerType
	}{{syntax.Query, a.QueryType}, {syntax.Mutation, a.MutationType}, {syntax.Subscription, a.SubscriptionType}} {
		if r.t != nil {
			root.Roots = append(root.Roots, syntax.RootType{Operation: r.op, Type: *r.t.Name})
		}
	}
	ds := []syntax.Definition{root}
	kinds := map[string]syntax.DefinitionKind{
		"SCALAR": syntax.ScalarDefinition, "OBJECT": syntax.ObjectDefinition, "INTERFACE": syntax.InterfaceDefinition,
		"UNION": syntax.UnionDefinition, "ENUM": syntax.EnumDefinition, "INPUT_OBJECT": syntax.InputDefinition,
	}
	for i := range a.Types {
		of := &a.Types[i]
		d := syntax.Definition{Kind: kinds[or(of.Kind)], Name: or(of.Name), Description: or(of.Description), Fields: inputs(t, of.InputFields)}
		if of.SpecifiedByURL != nil {
			d.Directives = append(d.Directives, syntax.Directive{Name: "specifiedBy", Arguments: []syntax.Argument{{Name: "url", Value: syntax.Value{Kind: syntax.StringValue, Text: *of.SpecifiedByURL}}}})
		}
		if of.IsOneOf != nil && *of.IsOneOf {
			d.Directives = append(d.Directives, syntax.Directive{Name: "oneOf"})
		}
		for j := range of.Fields {
			f := &of.Fields[j]
			d.Fields = append(d.Fields, syntax.FieldDefinition{
				Name: f.Name, Description: or(f.Description), Arguments: inputs(t, f.Args), Type: f.Type.reference(t), Directives: deprecated(t, f.IsDeprecated, f.DeprecationReason),
			})
		}
		for j := range of.Interfaces {
			d.Interfaces = append(d.Interfaces, syntax.NamedType{Name: or(of.Interfaces[j].Name)})
		}
		if d.Kind == syntax.UnionDefinition {
			for j := range of.PossibleTypes {
				d.Members = append(d.Members, syntax.NamedType{Name: or(of.PossibleTypes[j].Name)})
			}
		}
		for j := range of.EnumValues {
			v := &of.EnumValues[j]
			d.Values = append(d.Values, syntax.EnumValueDefinition{Name: v.Name, Description: or(v.Description), Directives: deprecated(t, v.IsDeprecated, v.DeprecationReason)})
		}
		ds = append(ds, d)
	}
	for i := range a.Directives {
		d := &a.Directives[i]
		ds = append(ds, syntax.Definition{
			Kind: syntax.DirectiveDefinition, Name: d.Name, Description: or(d.Description), Arguments: inputs(t, d.Args), Repeatable: d.IsRepeatable, Locations: d.Locations,
		})
	}
	return ds
}

// TestIntrospection builds the schema again from what an introspection says
// of it, and compares it with the schema that clients see.
func TestIntrospection(t *testing.T) {
	s := described(t)
	p, err := s.Prepare(mustOperation(t, standard), nil, limits(), budget())
	if err != nil {
		t.Fatal(err)
	}
	if want := canonical(t, `{ __schema: __typename }`); p.Text != want || len(p.Introspected) != 1 {
		t.Fatalf("Text = %s with %d fields that read the schema, want %s with one", p.Text, len(p.Introspected), want)
	}
	text := answer(p)
	var data struct {
		Schema answerSchema `json:"__schema"`
	}
	d := json.NewDecoder(strings.NewReader(text))
	d.DisallowUnknownFields()
	if err := d.Decode(&data); err != nil {
		t.Fatalf("the answer %s: %v", text, err)
	}
	a := &data.Schema

	// The answer lists the scalars of GraphQL that the schema uses and all
	// types and directives of introspection.
	every, err := syntax.ParseSchema(everySchema)
	if err != nil {
		t.Fatal(err)
	}
	api, err := syntax.ParseSchema(s.API())
	if err != nil {
		t.Fatalf("API does not parse: %v\n%s", err, s.API())
	}
	want := slices.Clone(api.Definitions[:1])
	var directives []syntax.Definition
	for _, d := range api.Definitions[1:] {
		if d.Kind == syntax.DirectiveDefinition {
			directives = append(directives, d)
			continue
		}
		want = append(want, d)
	}
	var common []syntax.Definition
	for _, d := range every.Definitions {
		if d.Kind == syntax.DirectiveDefinition {
			common = append(common, d)
			continue
		}
		want = append(want, d)
	}
	want = append(append(want, common...), directives...)
	for i := range want {
		// A deprecation without a reason has the usual one, and the order
		// of directives says nothing.
		for j := range want[i].Fields {
			reason(want[i].Fields[j].Directives)
			for k := range want[i].Fields[j].Arguments {
				reason(want[i].Fields[j].Arguments[k].Directives)
			}
		}
	}
	if got, want := string(syntax.AppendSchema(nil, a.definitions(t))), string(syntax.AppendSchema(nil, want)); got != want {
		t.Errorf("introspection says\n%s\nwant\n%s", got, want)
	}

	for i := range a.Types {
		of := &a.Types[i]
		var possible []string
		for j := range of.PossibleTypes {
			possible = append(possible, or(of.PossibleTypes[j].Name))
		}
		wantPossible := map[string]string{"Node": "Item Other", "Named": "Item", "Any": "Item Other"}[or(of.Name)]
		if got := strings.Join(possible, " "); got != wantPossible {
			t.Errorf("possibleTypes of %s = %q, want %q", or(of.Name), got, wantPossible)
		}
		if (of.IsOneOf != nil) != (or(of.Kind) == "INPUT_OBJECT") {
			t.Errorf("isOneOf of the %s %s = %v", or(of.Kind), or(of.Name), of.IsOneOf)
		}
	}
	if strings.Contains(text, "hidden") || strings.Contains(text, "Ghost") || strings.Contains(text, "SECRET") || strings.Contains(text, "inaccessible") {
		t.Errorf("the answer names what is @inaccessible: %s", text)
	}
}

// reason writes the reason of a deprecation without one.
func reason(ds []syntax.Directive) {
	for i := range ds {
		if ds[i].Name == "deprecated" && len(ds[i].Arguments) == 0 {
			ds[i].Arguments = []syntax.Argument{{Name: "reason", Value: syntax.Value{Kind: syntax.StringValue, Text: "No longer supported"}}}
		}
	}
}

// TestIntrospectionOfPart holds the answers of single fields.
func TestIntrospectionOfPart(t *testing.T) {
	s := described(t)
	for _, tc := range []struct {
		name, document, variables, want string
	}{
		{"a type by its name", `{ __type(name: "Item") { name kind } }`, `{}`, `{"__type":{"name":"Item","kind":"OBJECT"}}`},
		{"a type by a variable", `query ($n: String!) { __type(name: $n) { kind } }`, `{"n": "K\u0069nd"}`, `{"__type":{"kind":"ENUM"}}`},
		{"a type by the default of a variable", `query ($n: String = "Any") { __type(name: $n) { kind } }`, `{}`, `{"__type":{"kind":"UNION"}}`},
		{"no such type", `{ __type(name: "Nothing") { name } }`, `{}`, `{"__type":null}`},
		{"a hidden type", `{ __type(name: "Ghost") { name } }`, `{}`, `{"__type":null}`},
		{"a type of introspection", `{ __type(name: "__Type") { kind } }`, `{}`, `{"__type":{"kind":"OBJECT"}}`},
		{"a scalar of GraphQL", `{ __type(name: "Float") { kind name fields { name } } }`, `{}`, `{"__type":{"kind":"SCALAR","name":"Float","fields":null}}`},
		{"two types under two names", `{ a: __type(name: "Item") { name } b: __type(name: "Kind") { name } }`, `{}`, `{"a":{"name":"Item"},"b":{"name":"Kind"}}`},
		{"fields under other names", `{ __type(name: "By") { a: name b: name inputFields { c: name } } }`, `{}`, `{"__type":{"a":"By","b":"By","inputFields":[{"c":"id"},{"c":"name"}]}}`},
		{
			"typenames", `{ __typename __schema { __typename queryType { __typename fields { __typename args { __typename } } } directives { __typename } } a: __type(name: "Kind") { __typename enumValues { __typename } } }`, `{}`,
			`{"__schema":{"__typename":"__Schema","queryType":{"__typename":"__Type","fields":[{"__typename":"__Field","args":[{"__typename":"__InputValue"}]},{"__typename":"__Field","args":[{"__typename":"__InputValue"}]},{"__typename":"__Field","args":[]},{"__typename":"__Field","args":[]}]},` +
				`"directives":[{"__typename":"__Directive"},{"__typename":"__Directive"},{"__typename":"__Directive"},{"__typename":"__Directive"},{"__typename":"__Directive"},{"__typename":"__Directive"}]},"a":{"__typename":"__Type","enumValues":[{"__typename":"__EnumValue"}]}}`,
		},
		{"one field in two places", `{ __type(name: "Item") { name } ...F } fragment F on Query { __type(name: "Item") { kind ... on __Type { name } } }`, `{}`, `{"__type":{"name":"Item","kind":"OBJECT"}}`},
		{"what is skipped", `query ($a: Boolean!) { __type(name: "Item") { name @skip(if: $a) kind @include(if: $a) ... @skip(if: $a) { description } } }`, `{"a": true}`, `{"__type":{"kind":"OBJECT"}}`},
		{"nothing left", `query ($a: Boolean!) { __type(name: "Item") { name @skip(if: $a) } }`, `{"a": true}`, `{"__type":{}}`},
		{"no operation of a type", `{ __schema { subscriptionType { name } } }`, `{}`, `{"__schema":{"subscriptionType":null}}`},

		{"without the deprecated", `{ __type(name: "Kind") { enumValues { name } } }`, `{}`, `{"__type":{"enumValues":[{"name":"SMALL"}]}}`},
		{
			"with the deprecated", `{ __type(name: "Kind") { enumValues(includeDeprecated: true) { name isDeprecated deprecationReason } } }`, `{}`,
			`{"__type":{"enumValues":[{"name":"SMALL","isDeprecated":false,"deprecationReason":null},{"name":"BIG","isDeprecated":true,"deprecationReason":"too big"}]}}`,
		},
		{
			"the deprecated by a variable", `query ($d: Boolean = false) { __type(name: "Filter") { inputFields(includeDeprecated: $d) { name } } }`, `{"d": true}`,
			`{"__type":{"inputFields":[{"name":"names"},{"name":"kind"},{"name":"not"},{"name":"old"}]}}`,
		},
		{
			"the deprecated by a variable without a value", `query ($d: Boolean) { __type(name: "Filter") { inputFields(includeDeprecated: $d) { name defaultValue } } }`, `{}`,
			`{"__type":{"inputFields":[{"name":"names","defaultValue":null},{"name":"kind","defaultValue":"SMALL"},{"name":"not","defaultValue":null}]}}`,
		},
		{
			"wrapped types", `{ __type(name: "Query") { fields { name type { kind name ofType { kind name ofType { kind ofType { kind name ofType { name } } } } } } } }`, `{}`,
			`{"__type":{"fields":[{"name":"item","type":{"kind":"OBJECT","name":"Item","ofType":null}},{"name":"items","type":{"kind":"NON_NULL","name":null,"ofType":{"kind":"LIST","name":null,"ofType":{"kind":"LIST","ofType":{"kind":"NON_NULL","name":null,"ofType":{"name":"Item"}}}}}},` +
				`{"name":"any","type":{"kind":"UNION","name":"Any","ofType":null}},{"name":"when","type":{"kind":"SCALAR","name":"When","ofType":null}}]}}`,
		},
		{"what a list has none of", `{ __type(name: "Query") { fields { type { ofType { description fields { name } interfaces { name } possibleTypes { name } enumValues { name } inputFields { name } specifiedByURL isOneOf } } } } }`, `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := s.Prepare(mustOperation(t, tc.document), []byte(tc.variables), limits(), budget())
			if err != nil {
				t.Fatalf("Prepare(%s) = %v, want none", tc.document, err)
			}
			got := answer(p)
			if tc.want != "" && got != tc.want {
				t.Errorf("Prepare(%s) has the answer %s, want %s", tc.document, got, tc.want)
			}
			if tc.want == "" && strings.Count(got, `{"description":null,"fields":null,"interfaces":null,"possibleTypes":null,"enumValues":null,"inputFields":null,"specifiedByURL":null,"isOneOf":null}`) != 1 {
				t.Errorf("Prepare(%s) has the answer %s, want nulls for what a wrapper has none of", tc.document, got)
			}
			if !json.Valid([]byte(got)) {
				t.Errorf("Prepare(%s) has the answer %s, which is no JSON", tc.document, got)
			}
		})
	}
}
