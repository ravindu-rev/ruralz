// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
)

// graphUpstream returns the graphql Upstream products.
func graphUpstream() string {
	return "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: products}\nspec: {protocol: graphql, endpoints: [{address: \"products.shop.svc:4000\"}]}\n"
}

// members joins the lines of a YAML object at an indent of n spaces.
func members(n int, lines ...string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(strings.Repeat(" ", n) + l + "\n")
	}
	return b.String()
}

// fixedRoute returns a Route to the Upstream products with a fixed operation
// of these lines, and spec lines after it.
func fixedRoute(operation []string, spec ...string) string {
	return routeDoc("fixed", "products", "  graphql:\n    operation:\n"+members(6, operation...)+members(2, spec...))
}

// limitsPolicy returns a validation.graphql Policy with this config.
func limitsPolicy(name, config string, spec ...string) string {
	return policyDoc(name, "validation.graphql", members(2, append(spec, "config: "+config)...))
}

// deep returns a query of n nested levels.
func deep(n int) string { return strings.Repeat("{ a ", n) + strings.Repeat("}", n) }

// TestFixedOperations covers the rules of a graphql.operation that goes to a
// graphql Upstream, each RZ-CFG-005: one query or mutation that uses no
// variable it does not declare; entries for the variables it declares alone,
// and for all it needs; a target that names something it selects; and the limits
// of the Route's validation.graphql Policies, or the defaults. The finding sits at
// its character of a plain or quoted scalar, and else at the field with the place
// in the message.
func TestFixedOperations(t *testing.T) {
	const attach, gatewayAttach = "policies: [{name: limits}]", "  policies: [{name: limits}]\n"
	tests := []struct {
		name string
		// gateway is what ruralz.yaml has after the listeners.
		gateway string
		files   []string
		want    []string
	}{
		{"a query", "", []string{fixedRoute([]string{`document: "query P($id: ID!, $n: Int, $m: Int! = 3) { product(id: $id) { reviews(first: $n, last: $m) { body } } }"`, `variables: {id: "request.path", n: "3"}`})}, nil},
		{"a mutation", "", []string{fixedRoute([]string{`document: "mutation { a }"`})}, nil},
		{"no GraphQL, in a quoted scalar", "", []string{fixedRoute([]string{`document: "{ a(b: \"c\") ]"`})}, []string{
			`r.yaml:12:32 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: expected a selection, found ]`,
		}},
		{"no GraphQL, in a plain scalar", "", []string{fixedRoute([]string{`document: query { a ] }`})}, []string{
			`r.yaml:12:27 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: expected a selection, found ]`,
		}},
		{"no GraphQL, in a block scalar", "", []string{fixedRoute([]string{`document: |`, `  query {`, `    a ]`, `  }`})}, []string{
			`r.yaml:12:17 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: expected a selection, found ] at 2:5`,
		}},
		{"fragments alone", "", []string{fixedRoute([]string{`document: "fragment F on T { a }"`})}, []string{
			`r.yaml:12:17 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the document has no operation`,
		}},
		{"two operations", "", []string{fixedRoute([]string{`document: "query A { a } query B { b }"`})}, []string{
			`r.yaml:12:32 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the document has more than one operation`,
		}},
		{"a subscription", "", []string{fixedRoute([]string{`document: "subscription { a }"`})}, []string{
			`r.yaml:12:18 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation is a subscription: a fixed operation is a query or a mutation`,
		}},
		{"a variable that is not declared", "", []string{fixedRoute([]string{`document: "query Q($a: Int) { a(b: $a, c: $b) }"`, `variables: {a: "1"}`})}, []string{
			`r.yaml:12:49 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation uses a variable that it does not declare`,
		}},
		{"entries that no variable has, and variables that have no entry", "", []string{fixedRoute([]string{`document: "query Q($id: ID!, $n: Int!, $m: Int) { a(id: $id, n: $n, m: $m) }"`, `variables:`, `  id: "1"`, `  other: "2"`, `  more: "3"`})}, []string{
			`r.yaml:14:9 error RZ-CFG-005 Route/fixed spec.graphql.operation.variables: the operation needs the variable "n", which has no entry (its type is non-null, and it has no default)`,
			`r.yaml:15:16 error RZ-CFG-005 Route/fixed spec.graphql.operation.variables.other: the operation declares no variable "other" (it declares "id", "n", "m")`,
			`r.yaml:16:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.variables.more: the operation declares no variable "more" (it declares "id", "n", "m")`,
		}},
		{"variables where none is declared, and too deep", "", []string{fixedRoute([]string{`document: "` + deep(13) + `"`, `variables: {id: "1"}`})}, []string{
			`r.yaml:12:68 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation nests its fields 13 levels deep, over the limit of 12 (config.maxDepth of a validation.graphql Policy sets the limit)`,
			`r.yaml:13:23 error RZ-CFG-005 Route/fixed spec.graphql.operation.variables.id: the operation declares no variable "id" (it declares none)`,
		}},
		{"no variables where one is needed", "", []string{fixedRoute([]string{`document: "query Q($id: ID!) { a(id: $id) }"`})}, []string{
			`r.yaml:12:7 error RZ-CFG-005 Route/fixed spec.graphql.operation.variables: the operation needs the variable "id", which has no entry (its type is non-null, and it has no default)`,
		}},
		{"a target by an alias and through a list", "", []string{fixedRoute([]string{`document: "{ item: product { reviews { ...R } } } fragment R on Review { body }"`, `target: item.reviews.*.body`})}, nil},
		{"a target by an index, and below a scalar", "", []string{fixedRoute([]string{`document: "{ products { data } }"`, `target: products.0.data.color`})}, nil},
		{"a target by the name behind an alias", "", []string{fixedRoute([]string{`document: "{ item: product { name } }"`, `target: product.name`})}, []string{
			`r.yaml:13:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.target: target "product.name" names nothing that the document selects (in the place of "product" it selects "item")`,
		}},
		{"a target that a list has none of", "", []string{fixedRoute([]string{`document: "{ product { reviews { body author { id } } } }"`, `target: "product.reviews.*.title"`})}, []string{
			`r.yaml:13:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.target: target "product.reviews.*.title" names nothing that the document selects (in the place of "title" it selects "body", "author")`,
		}},
		{"a target that takes the data for a list", "", []string{fixedRoute([]string{`document: "{ product { name } }"`, `target: "*.name"`})}, []string{
			`r.yaml:13:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.target: target "*.name" names nothing that the document selects (in the place of "*" it selects "product")`,
		}},
		{"a target beside more fields than a hint lists", "", []string{fixedRoute([]string{`document: "{ a b c d e f g h i j k l }"`, `target: m`})}, []string{
			`r.yaml:13:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.target: target "m" names nothing that the document selects (in the place of "m" it selects "a", "b", "c", "d", "e", "f", "g", "h", "i", "j" and 2 more)`,
		}},
		{"a target that is no dot path, which stage H reports", "", []string{fixedRoute([]string{`document: "{ product { name } }"`, `target: products..name`})}, []string{
			`r.yaml:13:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.target: target "products..name" is not a valid dot path (empty segment) ("." separates segments; "\." writes a literal dot, "\*" a literal star and "\\" a backslash)`,
		}},
		{"a target in a document that is no GraphQL", "", []string{fixedRoute([]string{`document: "{ product { name }"`, `target: other`})}, []string{
			`r.yaml:12:36 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: expected a selection, found the end of the document`,
		}},
		{"a target and a variable, both wrong", "", []string{fixedRoute([]string{`document: "query Q($id: ID!) { product(id: $id) { name } }"`, `target: item`})}, []string{
			`r.yaml:12:7 error RZ-CFG-005 Route/fixed spec.graphql.operation.variables: the operation needs the variable "id", which has no entry (its type is non-null, and it has no default)`,
			`r.yaml:13:15 error RZ-CFG-005 Route/fixed spec.graphql.operation.target: target "item" names nothing that the document selects (in the place of "item" it selects "product")`,
		}},
		{"as deep as the default", "", []string{fixedRoute([]string{`document: "` + deep(12) + `"`})}, nil},
		{"the limits of a Route Policy", "", []string{fixedRoute([]string{`document: "{ a b c }"`}, attach), limitsPolicy("limits", "{maxDepth: 1, maxFields: 2}")}, []string{
			`r.yaml:12:18 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation has 3 fields, over the limit of 2 (config.maxFields of a validation.graphql Policy sets the limit) (limit set in r.yaml:21:36)`,
		}},
		{"as many fields as a Route Policy allows", "", []string{fixedRoute([]string{`document: "{ a b }"`}, attach), limitsPolicy("limits", "{maxDepth: 1, maxFields: 2}")}, nil},
		{"the default of a field that the Policy leaves out", "", []string{fixedRoute([]string{`document: "` + deep(13) + `"`}, attach), limitsPolicy("limits", "{maxFields: 20}")}, []string{
			`r.yaml:12:68 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation nests its fields 13 levels deep, over the limit of 12 (config.maxDepth of a validation.graphql Policy sets the limit)`,
		}},
		{"introspection that no Policy lets in", "", []string{fixedRoute([]string{`document: "{ __schema { types { interfaces { interfaces { interfaces { name } } } } } }"`}, attach), limitsPolicy("limits", "{maxDepth: 100}")}, []string{
			`r.yaml:12:65 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation nests fields, inputFields, interfaces and possibleTypes below __schema or __type 3 deep, over the limit of 2`,
		}},
		{"the limits of a Gateway Policy", gatewayAttach, []string{fixedRoute([]string{`document: "{ b: a }"`}), limitsPolicy("limits", "{maxAliases: 0}")}, []string{
			`r.yaml:12:18 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation has 1 alias, over the limit of 0 (config.maxAliases of a validation.graphql Policy sets the limit) (limit set in r.yaml:20:24)`,
		}},
		{"a Route Policy in the place of a Gateway Policy", gatewayAttach, []string{fixedRoute([]string{`document: "{ b: a }"`}, "policies: [{name: own}]"), limitsPolicy("limits", "{maxAliases: 0}", "overridable: true"), limitsPolicy("own", "{maxAliases: 1}")}, nil},
		{"a Gateway Policy that the Route excludes", gatewayAttach, []string{fixedRoute([]string{`document: "{ b: a }"`}, "excludePolicies: [{name: limits}]"), limitsPolicy("limits", "{maxAliases: 0}", "overridable: true")}, nil},
		{"two Policies in two slots, the second refuses", "", []string{fixedRoute([]string{`document: "{ __schema { a } }"`}, "policies: [{name: limits}, {name: more}]"), limitsPolicy("limits", "{maxDepth: 2}"), limitsPolicy("more", "{introspection: false}", "slot: more")}, []string{
			`r.yaml:12:20 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation selects __schema or __type, and introspection is off (config.introspection of a validation.graphql Policy sets the limit) (limit set in r.yaml:30:27)`,
		}},
	}
	p := newPipeline(t, Options{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, p, bundle(map[string]string{
				"ruralz.yaml": gatewayDoc + tc.gateway, "u.yaml": graphUpstream(), "r.yaml": docs(tc.files...),
			}), Request{})
			wantTexts(t, tc.name, res.Diagnostics, tc.want...)
		})
	}
}

// graphQLOf runs stages A to I on files, which have no error of stages A to G,
// and stage K for GraphQL on what they give, with values for the pinned content
// by its file path or image. It returns the findings of stage K alone, whatever
// stages H and I find.
func graphQLOf(t *testing.T, p *Pipeline, files map[string]string, values map[string]any) (diag.List, error) {
	t.Helper()
	lres, err := p.loader.Load(t.Context(), loader.Request{Source: loader.Source{FS: bundle(files), Path: "."}})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var rs []*hub.Resource
	for _, r := range lres.Resources {
		h, ds := p.defaults.Resource(r, lres.Files)
		if h == nil || ds.HasErrors() {
			t.Fatalf("stage G on %s: %s", r.ID, strings.Join(texts(ds), "\n"))
		}
		rs = append(rs, h)
	}
	b := hub.NewBundle(rs)
	chains, _, err := p.resolver.Run(t.Context(), b, lres.Files, 2)
	if err != nil {
		t.Fatalf("stage I: %v", err)
	}
	pinned := map[hub.PinnedKey]any{}
	for _, pin := range b.Pins() {
		if v, ok := values[pin.Content.File+pin.Content.Image]; ok {
			pinned[hub.PinnedKey{Field: pin.Field, Name: hub.PinnedName(pin.Content)}] = v
		}
	}
	ds, err := p.graphQLRules(t.Context(), b.WithPinned(pinned), chains, lres.Files, lres.Text)
	ds.Sort()
	return ds, err
}

// openGraph returns a supergraph of the fixtures of internal/graphql.
func openGraph(t testing.TB, name string) *planner.Graph {
	t.Helper()
	sdl, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", name+".graphql")) //nolint:gosec // G304: a file under testdata.
	if err != nil {
		t.Fatal(err)
	}
	return graphOf(t, string(sdl))
}

// graphOf returns the supergraph sdl, which has no fault.
func graphOf(t testing.TB, sdl string) *planner.Graph {
	t.Helper()
	g, fs := planner.Open([]byte(sdl))
	if fs != nil {
		t.Fatalf("Open: %v", fs)
	}
	return g
}

// nthDigest returns a digest for the content that a test calls n.
func nthDigest(n int) string { return fmt.Sprintf(`"sha256:%064d"`, n) }

// federatedRoute returns a Route with a supergraph, the file name with the
// digest of n, and lines after its subgraphs in graphql, then in spec.
func federatedRoute(route, file string, n int, graphql []string, spec ...string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: " + route + "}\nspec:\n  match: {path: {exact: /" + route + "}}\n" +
		"  graphql:\n    supergraph: {file: " + file + ", digest: " + nthDigest(n) + "}\n    subgraphs: [{name: products, upstream: products}]\n" +
		members(4, graphql...) + members(2, spec...)
}

// TestFixedOperationsOfASupergraph covers a graphql.operation that goes to a
// supergraph: once its content is at hand the document is planned, so it has to
// be valid against the schema and within maxComplexity, while maxFields has no
// say. Before, only the limits that hold in both modes are applied.
func TestFixedOperationsOfASupergraph(t *testing.T) {
	const both = `"{ topProducts(first: 2) { name reviews(first: 3) { body } } }"`
	graph := map[string]any{"shop.graphql": openGraph(t, "v2-two")}
	tests := []struct {
		name      string
		operation []string
		config    string
		values    map[string]any
		want      []string
	}{
		{"a query of two subgraphs", []string{`document: ` + both}, "{maxFields: 1}", graph, nil},
		{"a variable that a value stands for", []string{`document: "query P($upc: String!) { product(upc: $upc) { name } }"`, `variables: {upc: request.path}`}, "{}", graph, nil},
		{"a field that no type has", []string{`document: "{ topProducts { name stock } }"`}, "{}", graph, []string{
			`r.yaml:10:39 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation selects a field that its type does not have`,
		}},
		{"a mutation where there is none", []string{`document: "mutation { a }"`}, "{}", graph, []string{
			`r.yaml:10:18 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the schema has no operation of this type`,
		}},
		{"as many points as allowed", []string{`document: ` + both}, "{maxComplexity: 11}", graph, nil},
		{"more points than allowed", []string{`document: ` + both}, "{maxComplexity: 10}", graph, []string{
			`r.yaml:10:18 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation costs 11 points, over the limit of 10 (config.maxComplexity of a validation.graphql Policy sets the limit) (limit set in r.yaml:19:27)`,
		}},
		{"more points by the default size of a list", []string{`document: "{ latestReviews { body } }"`}, "{maxComplexity: 5, defaultListSize: 5}", graph, []string{
			`r.yaml:10:18 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation costs 6 points, over the limit of 5 (config.maxComplexity of a validation.graphql Policy sets the limit) (limit set in r.yaml:19:27)`,
		}},
		{"a target in the fields of two subgraphs", []string{`document: ` + both, `target: "topProducts.*.reviews.0.body"`}, "{}", graph, nil},
		{"a target that the document does not select", []string{`document: ` + both, `target: topProducts.0.price`}, "{}", graph, []string{
			`r.yaml:11:15 error RZ-CFG-005 Route/shop spec.graphql.operation.target: target "topProducts.0.price" names nothing that the document selects (in the place of "price" it selects "name", "reviews")`,
		}},
		{"a target that it does not select, and content that is not at hand", []string{`document: ` + both, `target: products`}, "{}", nil, []string{
			`r.yaml:11:15 error RZ-CFG-005 Route/shop spec.graphql.operation.target: target "products" names nothing that the document selects (in the place of "products" it selects "topProducts")`,
		}},
		{"a target that does not fit the types, and a field that no type has", []string{`document: "{ topProducts { name stock } }"`, `target: topProducts.name`}, "{}", graph, []string{
			`r.yaml:10:39 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation selects a field that its type does not have`,
			`r.yaml:11:15 error RZ-CFG-005 Route/shop spec.graphql.operation.target: target "topProducts.name" names a field of a list ("topProducts" has the type "[Product]": write a number or "*" before "name" for its elements)`,
		}},
		{"a target that does not fit the types, and too deep", []string{`document: ` + both, `target: topProducts.0.name.0`}, "{maxDepth: 2}", graph, []string{
			`r.yaml:10:69 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation nests its fields 3 levels deep, over the limit of 2 (config.maxDepth of a validation.graphql Policy sets the limit) (limit set in r.yaml:20:22)`,
			`r.yaml:11:15 error RZ-CFG-005 Route/shop spec.graphql.operation.target: target "topProducts.0.name.0" names a part of a plain value ("topProducts.0.name" has the type "String")`,
		}},
		{"a target in a field that no type has", []string{`document: "{ topProducts { stock { count } } }"`, `target: topProducts.0.stock.0.count.of`}, "{}", graph, []string{
			`r.yaml:10:34 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation selects a field that its type does not have`,
		}},
		{"a target that does not fit the types, and content that is not at hand", []string{`document: ` + both, `target: topProducts.name`}, "{}", nil, nil},
		{"content that is not at hand", []string{`document: "{ topProducts { stock } }"`}, "{maxComplexity: 1, maxFields: 1}", nil, nil},
		{"content that is not at hand, too deep", []string{`document: "{ topProducts { stock } }"`}, "{maxDepth: 1}", nil, []string{
			`r.yaml:10:34 error RZ-CFG-005 Route/shop spec.graphql.operation.document: the operation nests its fields 2 levels deep, over the limit of 1 (config.maxDepth of a validation.graphql Policy sets the limit) (limit set in r.yaml:19:22)`,
		}},
	}
	p := newPipeline(t, Options{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := graphQLOf(t, p, map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": graphUpstream(),
				"r.yaml": docs(federatedRoute("shop", "shop.graphql", 1, append([]string{"operation:"}, "  "+strings.Join(tc.operation, "\n      ")), "policies: [{name: limits}]"), limitsPolicy("limits", tc.config)),
			}, tc.values)
			if err != nil {
				t.Fatalf("graphQLRules: %v", err)
			}
			wantTexts(t, tc.name, ds, tc.want...)
		})
	}
}

// targetGraph is a supergraph whose fields have types of every kind.
const targetGraph = `schema @link(url: "https://specs.apollo.dev/link/v1.0") @link(url: "https://specs.apollo.dev/join/v0.5", for: EXECUTION) { query: Query mutation: Mutation }
enum join__Graph { PRODUCTS @join__graph(name: "products", url: "http://products.shop.svc:4000/graphql") }
type Query @join__type(graph: PRODUCTS) { me: User users: [User!]! seats: [[Seat!]!]! search: [Found!] node: Node settings: JSON }
type Mutation @join__type(graph: PRODUCTS) { rename(name: String): User }
interface Node @join__type(graph: PRODUCTS) { tags: [String] }
type User implements Node @join__type(graph: PRODUCTS) @join__implements(graph: PRODUCTS, interface: "Node") { tags: [String] name: String! role: Role friends: [User] }
type Film implements Node @join__type(graph: PRODUCTS) @join__implements(graph: PRODUCTS, interface: "Node") { tags: [String] cast: [User] }
union Found @join__type(graph: PRODUCTS) @join__unionMember(graph: PRODUCTS, member: "User") @join__unionMember(graph: PRODUCTS, member: "Film") = User | Film
type Seat @join__type(graph: PRODUCTS) { row: Int }
enum Role @join__type(graph: PRODUCTS) { ADMIN @join__enumValue(graph: PRODUCTS) }
scalar JSON @join__type(graph: PRODUCTS)
`

// TestTargetsOnASupergraph covers a target against the types of the supergraph that the
// operation goes to, RZ-CFG-005 at target: a name in a list, which has elements alone, an
// element of an object, and anything in a plain value, which is a scalar of GraphQL
// itself or an enum. The finding has the text of the target above the fault with its
// type. Aliases, fragments, interfaces, unions and lists of lists have the types of
// their fields, and a scalar of the supergraph may hold anything.
func TestTargetsOnASupergraph(t *testing.T) {
	graph := map[string]any{"shop.graphql": graphOf(t, targetGraph)}
	for _, tc := range []struct{ name, document, target, want string }{
		{"a list", "{ users { name } }", "users", ""},
		{"an element of a list", "{ users { name } }", "users.0.name", ""},
		{"a field of a list", "{ users { name } }", "users.name", `"users.name" names a field of a list ("users" has the type "[User!]!": write a number or "*" before "name" for its elements)`},
		{"a field of a list in an object", "{ me { friends { name } } }", "me.friends.name", `"me.friends.name" names a field of a list ("me.friends" has the type "[User]": write a number or "*" before "name" for its elements)`},
		{"a field of each list in a list", "{ seats { row } }", "seats.*.*.row", ""},
		{"a field of a list in a list", "{ seats { row } }", "seats.*.row", `"seats.*.row" names a field of a list ("seats.*" has the type "[Seat!]!": write a number or "*" before "row" for its elements)`},
		{"an element of an object in lists", "{ seats { row } }", "seats.0.1.2.row", `"seats.0.1.2.row" names an element of an object ("seats.0.1" has the type "Seat!": in the place of "2" the document selects "row")`},
		{"an element of an object", "{ me { name role } }", "me.0.name", `"me.0.name" names an element of an object ("me" has the type "User": in the place of "0" the document selects "name", "role")`},
		{"every element of an object", "{ me { name role } }", "me.*", `"me.*" names an element of an object ("me" has the type "User": in the place of "*" the document selects "name", "role")`},
		{"a field of a text", "{ me { name } }", "me.name.first", `"me.name.first" names a part of a plain value ("me.name" has the type "String!")`},
		{"an element of a number", "{ seats { row } }", "seats.0.0.row.0", `"seats.0.0.row.0" names a part of a plain value ("seats.0.0.row" has the type "Int")`},
		{"a field of an enum", "{ me { role } }", "me.role.ADMIN", `"me.role.ADMIN" names a part of a plain value ("me.role" has the type "Role")`},
		{"anything in a scalar of the supergraph", "{ settings }", "settings.colors.0.*.name", ""},
		{"a field of a list behind an alias", "{ people: users { label: name } }", "people.label", `"people.label" names a field of a list ("people" has the type "[User!]!": write a number or "*" before "label" for its elements)`},
		{"a field of a list in a fragment", "{ me { ...Known } } fragment Known on User { friends { name } }", "me.friends.name", `"me.friends.name" names a field of a list ("me.friends" has the type "[User]": write a number or "*" before "name" for its elements)`},
		{"the elements of a union", "{ search { ... on User { name } ... on Film { cast { name } } } }", "search.*.cast.*.name", ""},
		{"a field of a union", "{ search { ... on User { name } ... on Film { cast { name } } } }", "search.0.cast.name", `"search.0.cast.name" names a field of a list ("search.0.cast" has the type "[User]": write a number or "*" before "name" for its elements)`},
		{"an element of a union", "{ search { __typename ... on User { name } } }", "search.0.0", `"search.0.0" names an element of an object ("search.0" has the type "Found!": in the place of "0" the document selects "__typename", "name")`},
		{"the elements of an interface", "{ node { tags ... on Film { cast { name } } } }", "node.cast.0.name", ""},
		{"a field of an interface", "{ node { tags ... on Film { cast { name } } } }", "node.tags.first", `"node.tags.first" names a field of a list ("node.tags" has the type "[String]": write a number or "*" before "first" for its elements)`},
		{"a field of the result of a mutation", "mutation { rename { name } }", "rename.name.0", `"rename.name.0" names a part of a plain value ("rename.name" has the type "String!")`},
		{"a field of the schema", "{ __schema { types { name } } }", "__schema.types.name", `"__schema.types.name" names a field of a list ("__schema.types" has the type "[__Type!]!": write a number or "*" before "name" for its elements)`},
		{"an element of the data", "{ me { name } }", "0.me", `"0.me" names nothing that the document selects (in the place of "0" it selects "me")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := graphQLOf(t, newPipeline(t, Options{}), map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": graphUpstream(),
				"r.yaml": federatedRoute("shop", "shop.graphql", 1, []string{"operation:", `  document: "` + tc.document + `"`, `  target: "` + tc.target + `"`}),
			}, graph)
			if err != nil {
				t.Fatalf("graphQLRules: %v", err)
			}
			var want []string
			if tc.want != "" {
				want = append(want, `r.yaml:11:15 error RZ-CFG-005 Route/shop spec.graphql.operation.target: target `+tc.want)
			}
			wantTexts(t, tc.name, ds, want...)
		})
	}
}

// TestTargetOnAPinnedSupergraph covers when a target is held to the types: at once for a
// supergraph in a file, and at the online stage for one in an image, which leaves the
// Revision as it is.
func TestTargetOnAPinnedSupergraph(t *testing.T) {
	ref := imageOf("graph")
	const want = `r.yaml:12:15 error RZ-CFG-005 Route/shop spec.graphql.operation.target: target "users.name" names a field of a list ("users" has the type "[User!]!": write a number or "*" before "name" for its elements)`
	hooks := hub.PinnedHooks{hub.PinnedSupergraph: func(_ context.Context, data []byte) (any, []hub.PinnedFinding, error) {
		g, fs := planner.Open(data)
		if fs != nil {
			return nil, nil, fmt.Errorf("Open: %v", fs)
		}
		return g, nil, nil
	}}
	for _, tc := range []struct {
		name, pin     string
		online, valid bool
		want          []string
	}{
		{"a file", filePin("shop.graphql", targetGraph), false, false, []string{want}},
		{"an image offline", imagePin(ref), false, true, nil},
		{"an image online", imagePin(ref), true, true, []string{want}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, Options{Pinned: hooks, PinnedImages: &fakeImages{data: map[string]string{ref: targetGraph}}})
			res := run(t, p, bundle(map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": graphUpstream(), "shop.graphql": targetGraph,
				"r.yaml": "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: shop}\nspec:\n  match: {path: {exact: /shop}}\n  graphql:\n    supergraph: " + tc.pin +
					"\n    subgraphs:\n      - {name: products, upstream: products}\n" + members(4, "operation:", `  document: "{ users { name } }"`, "  target: users.name"),
			}), Request{Online: tc.online})
			wantTexts(t, tc.name, res.Diagnostics, tc.want...)
			if valid := res.Validated != nil; valid != tc.valid {
				t.Errorf("the run gives a Revision: %t, want %t", valid, tc.valid)
			}
		})
	}
}

// TestLimitsThatAFailureHides covers the operations of Routes for which a
// resource that an earlier stage reports hides which limits hold: only the
// limits that are sure are applied, so no finding restates a failure, and a
// document that is no GraphQL has its finding all the same.
func TestLimitsThatAFailureHides(t *testing.T) {
	const (
		gatewayPolicy = gatewayDoc + "  policies: [{name: limits}]\n"
		document      = `document: "{ b: a }"`
		notGraphQL    = `document: "{ a"`
	)
	noAlias := limitsPolicy("limits", "{maxAliases: 0}", "overridable: true")
	tests := []struct {
		name     string
		gateway  string
		upstream string
		files    []string
		want     []string
	}{
		{"none", gatewayPolicy, graphUpstream(), []string{fixedRoute([]string{document}), noAlias}, []string{
			`r.yaml:12:18 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation has 1 alias, over the limit of 0 (config.maxAliases of a validation.graphql Policy sets the limit) (limit set in r.yaml:21:24)`,
		}},
		{"a Policy of the Route, which may take the place of the Gateway's", gatewayPolicy, graphUpstream(), []string{fixedRoute([]string{document}, "policies: [{name: gone}]"), noAlias}, nil},
		{"a Policy of the Route, and the document is no GraphQL", gatewayPolicy, graphUpstream(), []string{fixedRoute([]string{notGraphQL}, "policies: [{name: gone}]"), noAlias}, []string{
			`r.yaml:12:21 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: expected a selection, found the end of the document`,
		}},
		{"a Policy that the Route excludes, which may be the Gateway's", gatewayPolicy, graphUpstream(), []string{fixedRoute([]string{document}, "excludePolicies: [{name: limit}]"), noAlias}, nil},
		{"a Policy of the Route beside one with limits", gatewayPolicy, graphUpstream(), []string{fixedRoute([]string{document}, "policies: [{name: own}, {name: gone}]"), limitsPolicy("own", "{maxAliases: 0}"), noAlias}, []string{
			`r.yaml:12:18 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation has 1 alias, over the limit of 0 (config.maxAliases of a validation.graphql Policy sets the limit) (limit set in r.yaml:21:24)`,
		}},
		{"a Policy of the Gateway, which may set the limits", gatewayDoc + "  policies: [{name: gone}]\n", graphUpstream(), []string{fixedRoute([]string{`document: "` + deep(13) + `"`})}, nil},
		{"the Gateway, whose Policies may set the limits", upstreamDoc("other"), graphUpstream(), []string{fixedRoute([]string{`document: "` + deep(13) + `"`})}, nil},
		{"the protocol of the Upstream, without which no Gateway Policy joins the Route", gatewayPolicy, upstreamDoc("products"), []string{fixedRoute([]string{`document: "` + deep(13) + `"`}), noAlias}, nil},
		{"the Upstream, without which no Gateway Policy joins the Route", gatewayPolicy, upstreamDoc("other"), []string{fixedRoute([]string{`document: "` + deep(13) + `"`}), noAlias}, nil},
		{"the Upstream, and a Policy of the Route has the limits", gatewayPolicy, upstreamDoc("other"), []string{fixedRoute([]string{document}, "policies: [{name: own}]"), limitsPolicy("own", "{maxAliases: 0}"), noAlias}, []string{
			`r.yaml:12:18 error RZ-CFG-005 Route/fixed spec.graphql.operation.document: the operation has 1 alias, over the limit of 0 (config.maxAliases of a validation.graphql Policy sets the limit) (limit set in r.yaml:21:24)`,
		}},
	}
	p := newPipeline(t, Options{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := graphQLOf(t, p, map[string]string{"ruralz.yaml": tc.gateway, "u.yaml": tc.upstream, "r.yaml": docs(tc.files...)}, nil)
			if err != nil {
				t.Fatalf("graphQLRules: %v", err)
			}
			wantTexts(t, tc.name, ds, tc.want...)
		})
	}
}

// TestMemoryOfDocuments covers a document that would take more memory than a
// request may: the finding names limits.maxRequestBodyBytes of the Gateway
// where the Bundle sets it, and there is none when the Gateway is not in the
// Bundle, since it may set more.
func TestMemoryOfDocuments(t *testing.T) {
	doubled := func(n int) string {
		var b strings.Builder
		b.WriteString("{ topProducts { ...F0 } }")
		for i := range n {
			fmt.Fprintf(&b, " fragment F%d on Product { ...F%d ...F%d }", i, i+1, i+1)
		}
		fmt.Fprintf(&b, " fragment F%d on Product { name }", n)
		return b.String()
	}
	const (
		wide    = "{maxDepth: 100, maxFields: 2147483647, maxComplexity: 2147483647}"
		finding = ` error RZ-CFG-005 Route/shop spec.graphql.operation.document: the request takes more memory than one may once each fragment and variable stands wherever it is named (it may take 4 times limits.maxRequestBodyBytes of the Gateway)`
	)
	tests := []struct {
		name, gateway, document string
		want                    []string
	}{
		{"within the bound of the Gateway", gatewayDoc + "  limits: {maxRequestBodyBytes: 1Ki}\n", doubled(3), nil},
		{"past the bound of the Gateway", gatewayDoc + "  limits: {maxRequestBodyBytes: 1Ki}\n", doubled(6), []string{
			`r.yaml:10:17` + finding + ` (limit set in ruralz.yaml:10:33)`,
		}},
		{"past the default", gatewayDoc, doubled(20), []string{`r.yaml:10:17` + finding}},
		{"past the default, in a Bundle without the Gateway", upstreamDoc("other"), doubled(20), nil},
	}
	p := newPipeline(t, Options{})
	graph := map[string]any{"shop.graphql": openGraph(t, "v2-two")}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := graphQLOf(t, p, map[string]string{
				"ruralz.yaml": tc.gateway, "u.yaml": graphUpstream(),
				"r.yaml": docs(federatedRoute("shop", "shop.graphql", 1, []string{"operation:", `  document: "` + tc.document + `"`}, "policies: [{name: limits}]"), limitsPolicy("limits", wide)),
			}, graph)
			if err != nil {
				t.Fatalf("graphQLRules: %v", err)
			}
			wantTexts(t, tc.name, ds, tc.want...)
		})
	}
}

// trustedOf returns the map of these documents.
func trustedOf(t testing.TB, documents ...string) *graphql.Trusted {
	t.Helper()
	m := map[string]string{}
	for _, d := range documents {
		m[graphql.Hash(d)] = d
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	trusted, fs := graphql.ParseTrusted(data)
	if fs != nil {
		t.Fatalf("ParseTrusted: %v", fs)
	}
	return trusted
}

// trustedPolicy returns the validation.graphql Policy trusted that pins
// documents.json, with these further members of its config.
func trustedPolicy(config string, spec ...string) string {
	return limitsPolicy("trusted", "{trustedDocuments: {file: documents.json, digest: "+nthDigest(9)+"}"+config+"}", spec...)
}

// TestTrustedDocuments covers the documents that a validation.graphql Policy
// trusts, RZ-CFG-005 at its trustedDocuments: one is wrong when a limit refuses
// it on one of the Routes that bring it to an Upstream, and when none of them
// runs it. The finding has the place of the document in the map, the field
// that sets the limit, and, where another Route runs the document, the
// PolicyRefs of those that do not.
func TestTrustedDocuments(t *testing.T) {
	const (
		at       = ` error RZ-CFG-005 Policy/trusted spec.config.trustedDocuments: a trusted document does not run: `
		attach   = "policies: [{name: trusted}]"
		reviewed = "{ latestReviews { body } }"
	)
	shop, other := openGraph(t, "v2-two"), openGraph(t, "v1-three")
	plain := func(name string, spec ...string) string { return routeDoc(name, "products", members(2, spec...)) }
	graph := func(name, file string, n int, spec ...string) string {
		return federatedRoute(name, file, n, nil, spec...)
	}
	tests := []struct {
		name      string
		gateway   string
		files     []string
		documents []string
		want      []string
	}{
		{"one that a Route in pass-through mode runs", "", []string{plain("a", attach), trustedPolicy("")}, []string{"{ a }"}, nil},
		{"one that is no GraphQL", "", []string{plain("a", attach), trustedPolicy("")}, []string{"{ a"}, []string{
			`r.yaml:18:30` + at + `expected a selection, found the end of the document (at 1:4 of its text) at 1:2`,
		}},
		{"too many fields for pass-through mode", "", []string{plain("a", attach), trustedPolicy(", maxFields: 1")}, []string{"{ a b }"}, []string{
			`r.yaml:18:30` + at + `the operation has 2 fields, over the limit of 1 (at 1:1 of its text) at 1:2 (config.maxFields of a validation.graphql Policy sets the limit) (limit set in r.yaml:18:148)`,
		}},
		{"too many fields for a Route in pass-through mode, and not for a supergraph", "", []string{plain("a", attach), graph("b", "shop.graphql", 1, attach), trustedPolicy(", maxFields: 1")}, []string{reviewed}, []string{
			`r.yaml:28:30` + at + `the operation has 2 fields, over the limit of 1 (at 1:1 of its text) at 1:2 (config.maxFields of a validation.graphql Policy sets the limit) (limit set in r.yaml:28:148) (attached at r.yaml:10:14)`,
		}},
		{"one for each of two supergraphs", "", []string{graph("a", "shop.graphql", 1, attach), graph("b", "other.graphql", 2, attach), trustedPolicy("")}, []string{reviewed, "{ overdue { id } }"}, nil},
		{"one for neither of two supergraphs", "", []string{graph("a", "shop.graphql", 1, attach), graph("b", "other.graphql", 2, attach), trustedPolicy("")}, []string{"{ nothing }"}, []string{
			`r.yaml:27:30` + at + `the operation selects a field that its type does not have (at 1:3 of its text) at 1:2`,
		}},
		{"one that a supergraph whose content is not at hand may run", "", []string{graph("a", "shop.graphql", 1, attach), graph("b", "gone.graphql", 3, attach), trustedPolicy("")}, []string{"{ nothing }"}, nil},
		{"one that is too deep for a supergraph whose content is not at hand", "", []string{graph("b", "gone.graphql", 3, attach), trustedPolicy(", maxDepth: 1")}, []string{reviewed}, []string{
			`r.yaml:17:30` + at + `the operation nests its fields 2 levels deep, over the limit of 1 (at 1:19 of its text) at 1:2 (config.maxDepth of a validation.graphql Policy sets the limit) (limit set in r.yaml:17:147)`,
		}},
		{"of a Policy on no Route, too many fields", "", []string{trustedPolicy(", maxFields: 1")}, []string{"{ a b }"}, nil},
		{"of a Policy on no Route, too deep", "", []string{trustedPolicy(", maxDepth: 1")}, []string{"{ a { b } }"}, []string{
			`r.yaml:7:30` + at + `the operation nests its fields 2 levels deep, over the limit of 1 (at 1:7 of its text) at 1:2 (config.maxDepth of a validation.graphql Policy sets the limit) (limit set in r.yaml:7:147)`,
		}},
		{"of a Policy on a Route with a fixed operation, whose requests bring none", "", []string{fixedRoute([]string{`document: "{ a }"`}, attach), trustedPolicy(", maxFields: 1")}, []string{"{ a b }"}, nil},
		{"of a Policy on a Route without GraphQL", "", []string{routeDoc("a", "http", "  "+attach+"\n"), trustedPolicy(", maxFields: 1")}, []string{"{ a b }"}, nil},
		{"of a Policy on a Route whose Upstream is not in the Bundle", "", []string{routeDoc("a", "gone", "  "+attach+"\n"), graph("b", "shop.graphql", 1, attach), trustedPolicy(", maxFields: 1")}, []string{"{ a b }"}, nil},
		{"of a Gateway Policy, for one of two Routes", "  policies: [{name: trusted}]\n", []string{plain("a"), plain("c"), graph("b", "shop.graphql", 1), trustedPolicy(", maxFields: 1")}, []string{reviewed}, []string{
			`r.yaml:36:30` + at + `the operation has 2 fields, over the limit of 1 (at 1:1 of its text) at 1:2 (config.maxFields of a validation.graphql Policy sets the limit) (limit set in r.yaml:36:148) (attached at ruralz.yaml:10:14)`,
		}},
		{"of a Gateway Policy, for a Route whose Upstream is not in the Bundle", "  policies: [{name: trusted}]\n", []string{routeDoc("a", "gone", ""), graph("b", "shop.graphql", 1), trustedPolicy("")}, []string{"{ a b }"}, nil},
		{"of a Gateway Policy that a missing one may stand in for", "  policies: [{name: trusted}]\n", []string{plain("a", "policies: [{name: gone}]"), trustedPolicy(", maxFields: 1", "overridable: true")}, []string{"{ a b }"}, nil},
		{"one that the limits of another Policy refuse", "", []string{plain("a", "policies: [{name: trusted}, {name: more}]"), trustedPolicy(""), limitsPolicy("more", "{maxFields: 1}", "slot: more")}, []string{"{ a b }"}, []string{
			`r.yaml:18:30` + at + `the operation has 2 fields, over the limit of 1 (at 1:1 of its text) at 1:2 (config.maxFields of a validation.graphql Policy sets the limit) (limit set in r.yaml:27:23)`,
		}},
		{"one whose first operation another Policy refuses and whose second the Policy itself", "", []string{plain("a", "policies: [{name: trusted}, {name: more}]"), trustedPolicy(", maxAliases: 1"), limitsPolicy("more", "{maxAliases: 0}", "slot: more")}, []string{"query A { x: a } query B { x: a y: a }"}, []string{
			`r.yaml:18:30` + at + `the operation has 2 aliases, over the limit of 1 (at 1:18 of its text) at 1:2 (config.maxAliases of a validation.graphql Policy sets the limit) (limit set in r.yaml:18:149)`,
		}},
	}
	p := newPipeline(t, Options{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := graphQLOf(t, p, map[string]string{
				"ruralz.yaml": gatewayDoc + tc.gateway, "u.yaml": docs(graphUpstream(), upstreamDoc("http")), "r.yaml": docs(tc.files...),
			}, map[string]any{"shop.graphql": shop, "other.graphql": other, "documents.json": trustedOf(t, tc.documents...)})
			if err != nil {
				t.Fatalf("graphQLRules: %v", err)
			}
			wantTexts(t, tc.name, ds, tc.want...)
		})
	}
}

// TestManyDocuments covers a Bundle with several maps of trusted documents, an
// empty one among them, beside fixed operations: every document is checked with
// its own Policy, one Policy has graphql.MaxFindings findings at most, the
// first in the order of the map, and the worker count changes nothing.
func TestManyDocuments(t *testing.T) {
	bad := make([]string, graphql.MaxFindings+10)
	for i := range bad {
		bad[i] = fmt.Sprintf("{ a%d", i)
	}
	policy := func(name, file string, n int) string {
		return limitsPolicy(name, "{trustedDocuments: {file: "+file+", digest: "+nthDigest(n)+"}}")
	}
	files := map[string]string{
		"ruralz.yaml": gatewayDoc, "u.yaml": graphUpstream(),
		"r.yaml": docs(
			fixedRoute([]string{`document: "{ b"`}),
			policy("p1", "none.json", 1), policy("p2", "bad.json", 2), policy("p3", "none.json", 1), policy("p4", "one.json", 3), policy("p5", "good.json", 4),
		),
	}
	values := map[string]any{"none.json": trustedOf(t), "bad.json": trustedOf(t, bad...), "one.json": trustedOf(t, "{ c", "{ d }"), "good.json": trustedOf(t, "{ e }")}
	var first []string
	for _, workers := range []int{1, 2, 7} {
		ds, err := graphQLOf(t, newPipeline(t, Options{Workers: workers}), files, values)
		if err != nil {
			t.Fatalf("graphQLRules with %d workers: %v", workers, err)
		}
		of := map[string]int{}
		for _, d := range ds {
			of[d.Resource.Kind+"/"+d.Resource.Name]++
		}
		if len(of) != 3 || of["Route/fixed"] != 1 || of["Policy/p2"] != graphql.MaxFindings || of["Policy/p4"] != 1 {
			t.Errorf("%d workers: findings by resource %v, want 1 of the Route, %d of p2 and 1 of p4", workers, of, graphql.MaxFindings)
		}
		if first == nil {
			first = texts(ds)
		} else if got := texts(ds); !slices.Equal(got, first) {
			t.Errorf("%d workers: findings\n%s\nwant those of one worker\n%s", workers, strings.Join(got, "\n"), strings.Join(first, "\n"))
		}
	}
	// The places of the kept ones are the first in the map, which is one line.
	last := 0
	for _, text := range first {
		if strings.Contains(text, "Policy/p2") {
			last = max(last, columnOf(t, text))
		}
	}
	data, err := json.Marshal(map[string]string{graphql.Hash("{ a0"): "{ a0"})
	if err != nil {
		t.Fatal(err)
	}
	if most := graphql.MaxFindings * (len(data) + 1); last > most {
		t.Errorf("a kept finding is at column %d of the map, want at most %d, that of the document %d", last, most, graphql.MaxFindings)
	}
}

// columnOf returns the column that ends a finding of a one-line map.
func columnOf(t *testing.T, text string) int {
	t.Helper()
	var line, column int
	i := strings.LastIndex(text, " at ")
	if _, err := fmt.Sscanf(text[i:], " at %d:%d", &line, &column); err != nil || line != 1 {
		t.Fatalf("%q does not end with a place in one line: %v", text, err)
	}
	return column
}

// TestValuesOfOtherHooks covers pinned content whose hook gives another value
// than stage K reads: it is as if the content were not at hand, so the
// document of a fixed operation is still held to the grammar.
func TestValuesOfOtherHooks(t *testing.T) {
	files := map[string]string{
		"ruralz.yaml": gatewayDoc, "u.yaml": graphUpstream(),
		"r.yaml": docs(
			federatedRoute("shop", "shop.graphql", 1, []string{"operation:", `  document: "{ nothingOfTheShop }"`}),
			federatedRoute("broken", "shop.graphql", 1, []string{"operation:", `  document: "{ a"`}),
			federatedRoute("documents", "shop.graphql", 1, nil, "policies: [{name: trusted}]"), trustedPolicy("")),
	}
	ds, err := graphQLOf(t, newPipeline(t, Options{}), files, map[string]any{"shop.graphql": "a supergraph", "documents.json": openGraph(t, "v2-two")})
	if err != nil || len(ds) != 1 || ds[0].Resource.Name != "broken" {
		t.Errorf("graphQLRules = %v, %v, want one finding, of the Route broken", texts(ds), err)
	}
}

// TestGraphQLRulesEnd covers a run of stage K for GraphQL documents whose
// context is done, and one that has none to check.
func TestGraphQLRulesEnd(t *testing.T) {
	p := newPipeline(t, Options{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b := hub.NewBundle(nil)
	if ds, err := p.graphQLRules(ctx, b, nil, nil, nil); !errors.Is(err, context.Canceled) || ds != nil {
		t.Errorf("graphQLRules with a done context = %v, %v, want its error", ds, err)
	}
	if ds, err := p.graphQLRules(t.Context(), b, nil, nil, nil); err != nil || ds != nil {
		t.Errorf("graphQLRules of an empty Bundle = %v, %v, want nothing", ds, err)
	}
}
