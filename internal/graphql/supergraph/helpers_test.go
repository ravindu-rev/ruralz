// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// compose returns a supergraph of federation version 2 with the subgraphs
// called graphs, whose enum values are their names in capitals. body holds
// the types, and links what the schema definition links besides.
func compose(links, body string, graphs ...string) string {
	var b strings.Builder
	b.WriteString("schema @link(url: \"https://specs.apollo.dev/link/v1.0\") @link(url: \"https://specs.apollo.dev/join/v0.5\", for: EXECUTION) " + links + " {\n  query: Query\n")
	for _, op := range [...]string{"Mutation", "Subscription"} {
		if strings.Contains(body, "type "+op) {
			b.WriteString("  " + strings.ToLower(op) + ": " + op + "\n")
		}
	}
	b.WriteString("}\nenum join__Graph {\n")
	for _, g := range graphs {
		b.WriteString("  " + strings.ToUpper(g) + " @join__graph(name: \"" + g + "\", url: \"http://" + g + ".example/graphql\")\n")
	}
	b.WriteString("}\n" + body)
	return b.String()
}

// mustRead reads a supergraph that has no fault.
func mustRead(t *testing.T, sdl string) *Supergraph {
	t.Helper()
	s, fs := Read(sdl)
	for _, f := range fs {
		t.Errorf("Read: %s: %s", f.Code, f.Text())
	}
	if s == nil {
		t.FailNow()
	}
	return s
}

// mustOperation returns the operation of a document.
func mustOperation(t *testing.T, document string) *graphql.Operation {
	t.Helper()
	r := &graphql.Request{Query: document}
	o, err := r.Operation()
	if err != nil {
		t.Fatalf("Operation(%s): %v", document, err)
	}
	return o
}

// object returns the values of the variables of p as the JSON object that goes
// with its text, in the order of that.
func object(t *testing.T, p *Prepared) string {
	t.Helper()
	d, err := syntax.ParseExecutable(p.Text, 0)
	if err != nil {
		t.Fatalf("the text %s does not parse: %v", p.Text, err)
	}
	var members []string
	for _, v := range d.Operations[0].Variables {
		if text, ok := p.Variables[v.Name]; ok {
			members = append(members, `"`+v.Name+`":`+string(text))
		}
	}
	if len(members) != len(p.Variables) {
		t.Errorf("the text %s does not declare all of the variables %q", p.Text, p.Variables)
	}
	return "{" + strings.Join(members, ",") + "}"
}

// answer returns what the fields of p that read the schema have for values, as
// one JSON object.
func answer(p *Prepared) string {
	members := make([]string, len(p.Introspected))
	for i, f := range p.Introspected {
		members[i] = `"` + f.Key + `":` + string(f.Value)
	}
	return "{" + strings.Join(members, ",") + "}"
}

// place returns the message of a *graphql.Error with the text of the
// document that it is about.
func place(t *testing.T, document string, err error) (message, at string) {
	t.Helper()
	var e *graphql.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v is no *graphql.Error", err)
	}
	if e.Code != graphql.CodeRefused {
		t.Errorf("code %s, want %s", e.Code, graphql.CodeRefused)
	}
	for i := range len(document) {
		if syntax.PositionOf(document, i) == e.Position {
			return e.Message, document[i:]
		}
	}
	return e.Message, ""
}

// rules is a supergraph with something for each rule of an operation.
func rules(t *testing.T) *Supergraph {
	t.Helper()
	return mustRead(t, compose(`@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`, `
type Query @join__type(graph: A) {
  product(id: ID!, region: Region = EU): Product
  products(first: Int = 3, filter: Filter, ids: [ID!]): [Product!]!
  node(id: ID!): Node
  nodes(limit: Int): [Node]
  pet: Pet
  find(by: By!): Product
  echo(int: Int, float: Float, string: String, boolean: Boolean, id: ID, json: JSON, list: [[Int]], need: Int! = 4, hidden: Int @inaccessible): String
  strict(ints: [Int!]!): String
  secret: String @inaccessible
}
type Mutation @join__type(graph: A) { rename(id: ID!, name: String!): Product }
type Subscription @join__type(graph: A) { renamed: Product priced: Product }
interface Node @join__type(graph: A) { id: ID! }
type Product implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") {
  id: ID!
  name(upper: Boolean = false): String
  title: String!
  price(currency: Currency = USD): Float
  weight: Int
  related: [Product!]
  tags: [String]
}
type Order implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") {
  id: ID!
  name: String
  title: String
  weight: String
  product: Product
  lines: [Product!]
}
type Ghost implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") @inaccessible { id: ID! boo: String }
type Cat @join__type(graph: A) { name: String! meows: Boolean owner: Order }
type Dog @join__type(graph: A) { name: String! barks: Boolean owner: Product }
union Pet @join__type(graph: A) @join__unionMember(graph: A, member: "Cat") @join__unionMember(graph: A, member: "Dog") = Cat | Dog
enum Region @join__type(graph: A) { EU @join__enumValue(graph: A) US @join__enumValue(graph: A) MOON @join__enumValue(graph: A) @inaccessible }
enum Currency @join__type(graph: A) { USD @join__enumValue(graph: A) EUR @join__enumValue(graph: A) }
input Filter @join__type(graph: A) { name: String min: Float! = 0 regions: [Region!] not: Filter must: Boolean! }
input By @oneOf @join__type(graph: A) { id: ID name: String }
scalar JSON @join__type(graph: A)
directive @upper(by: Int! = 1, hidden: Int @inaccessible, to: [Int]) on FIELD | QUERY
directive @twice(n: Int) repeatable on FIELD
directive @live on QUERY
`, "a"))
}

// limits are limits that no operation of a test comes near.
func limits() graphql.Limits {
	l := graphql.DefaultLimits()
	l.MaxDepth, l.MaxAliases, l.MaxComplexity = 1000, 10_000, 1_000_000
	return l
}

// budget is the memory of a request that no operation of a test comes near.
func budget() *graphql.Budget { return graphql.NewBudget(1<<30, nil) }
