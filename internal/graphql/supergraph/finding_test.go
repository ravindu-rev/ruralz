// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// second is a supergraph of version 2 with the subgraphs a and b and body
// after its query type, which has the field t of the subgraph a.
func second(body string) string {
	return compose("", "type Query @join__type(graph: A) @join__type(graph: B) { t: Int @join__field(graph: A) }\n"+body, "a", "b")
}

// linked is a supergraph with one field whose schema definition links what
// links says besides.
func linked(links string) string {
	return compose(links, "type Query @join__type(graph: A) { t: Int }", "a")
}

// first is a supergraph of version 1 with the subgraphs a and b and body.
func first(body string) string {
	return `schema @core(feature: "https://specs.apollo.dev/core/v0.1") @core(feature: "https://specs.apollo.dev/join/v0.1") { query: Query }
enum join__Graph { A @join__graph(name: "a", url: "http://a.example") B @join__graph(name: "b", url: "http://b.example") }
` + body
}

// TestFindings holds each thing that Read refuses, with the text of the SDL
// that the finding points to.
func TestFindings(t *testing.T) {
	const noSet = ` in the subgraph "a" is no field set: `
	key := func(set string) string {
		return second(`type T @join__type(graph: A, key: "` + set + `") { id: ID! u: U n: Int f(x: Int): Int }
type U @join__type(graph: A) { id: ID! }`)
	}
	requires := func(set string) string {
		return second(`type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
id: ID! f(x: Int, y: Int!): Int @join__field(graph: A, external: true) @join__field(graph: B)
g: Int @join__field(graph: A, requires: "` + set + `") }`)
	}
	const requiresOf = `@requires of "T.g"` + noSet
	const requiresAt = `@join__field(graph: A, requires`
	field := func(directive string) string {
		return second("type T @join__type(graph: A) { f: Int " + directive + " }")
	}
	hiding := func(body string) string {
		return compose(`@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`, "type Query @join__type(graph: A) { t: Int }\n"+body, "a")
	}
	url := func(url string) string {
		return strings.Replace(second(""), "http://a.example/graphql", url, 1)
	}
	for _, tc := range []struct {
		name, sdl, message, at, hint string
	}{
		{"no document", ``, `the supergraph does not parse: the document is empty`, ``, ""},
		{"no GraphQL", `type Query {`, `the supergraph does not parse: `, ``, ""},
		{"a schema of one service", "type Query { t: Int }", `the document is no supergraph: it has no schema definition that links the join specification`, `type Query`, "compose the subgraphs outside Ruralz"},
		{"a schema without the join specification", `schema @link(url: "https://specs.apollo.dev/link/v1.0") { query: Query } type Query { t: Int }`, `the document is no supergraph: its schema definition links no join specification`, `schema @link`, "compose the subgraphs outside Ruralz"},
		{"a link to nothing", linked(`@link(as: "x")`), `@link names no specification`, `@link(as`, ""},
		{"a newer join specification", strings.Replace(linked(""), "join/v0.5", "join/v0.6", 1), `the supergraph links version "v0.6" of the specification "join", which Ruralz does not read`, `@link(url: "https://specs.apollo.dev/join`, "Ruralz reads v0.1, v0.2, v0.3, v0.4, v0.5"},
		{"a join specification without a version", strings.Replace(linked(""), "join/v0.5", "join", 1), `the supergraph links version "" of the specification "join", which Ruralz does not read`, `@link(url: "https://specs.apollo.dev/join`, "Ruralz reads"},
		{"two join specifications", linked(`@link(url: "https://specs.apollo.dev/join/v0.3")`), `the supergraph links the specification "join" twice`, `@link(url: "https://specs.apollo.dev/join/v0.3`, ""},
		{"a newer inaccessible specification", linked(`@link(url: "https://specs.apollo.dev/inaccessible/v0.3", for: SECURITY)`), `the supergraph links version "v0.3" of the specification "inaccessible", which Ruralz does not read`, `@link(url: "https://specs.apollo.dev/inaccessible`, "Ruralz reads v0.1, v0.2"},
		{"a newer context specification", linked(`@link(url: "https://specs.apollo.dev/context/v0.2", for: SECURITY)`), `the supergraph links version "v0.2" of the specification "context", which Ruralz does not read`, `@link(url: "https://specs.apollo.dev/context`, "Ruralz reads v0.1"},
		{"authenticated", linked(`@link(url: "https://specs.apollo.dev/authenticated/v0.1", for: SECURITY)`), `the supergraph restricts access with @authenticated, which Ruralz does not enforce`, `@link(url: "https://specs.apollo.dev/authenticated`, "guard the Route with auth and authz Policies"},
		{"requiresScopes", linked(`@link(url: "https://specs.apollo.dev/requiresScopes/v0.1", for: SECURITY)`), `the supergraph restricts access with @requiresScopes, which Ruralz does not enforce`, `@link(url: "https://specs.apollo.dev/requiresScopes`, "guard the Route"},
		{"policy", linked(`@link(url: "https://specs.apollo.dev/policy/v0.1", for: SECURITY)`), `the supergraph restricts access with @policy, which Ruralz does not enforce`, `@link(url: "https://specs.apollo.dev/policy`, "guard the Route"},
		{"source", linked(`@link(url: "https://specs.apollo.dev/source/v0.1", for: EXECUTION)`), `the supergraph has data sources that are no GraphQL services, by the specification "source"`, `@link(url: "https://specs.apollo.dev/source`, "Ruralz calls graphql Upstreams alone"},
		{"connect", linked(`@link(url: "https://specs.apollo.dev/connect/v0.2")`), `the supergraph has data sources that are no GraphQL services, by the specification "connect"`, `@link(url: "https://specs.apollo.dev/connect`, "Ruralz calls graphql Upstreams alone"},
		{"another specification that is needed", linked(`@link(url: "https://more.example/thing/v1.0", for: SECURITY)`), `the supergraph needs the specification "https://more.example/thing" for SECURITY, which Ruralz does not have`, `@link(url: "https://more.example/thing`, ""},
		{"the name of a specification that is not federation's", linked(`@link(url: "https://more.example/tag/v0.1", for: EXECUTION)`), `the supergraph needs the specification "https://more.example/tag" for EXECUTION, which Ruralz does not have`, `@link(url: "https://more.example/tag`, ""},

		{"an extension", second("extend type Query { u: Int }"), `the supergraph extends a definition, and a composed one has definitions alone`, "extend type Query", ""},
		{"a second schema definition", second("schema { query: Query }"), `the supergraph has a second schema definition`, "schema { query: Query }", ""},
		{"a type of GraphQL's own", second("type __Type @join__type(graph: A) { t: Int }"), `the type "__Type" has a name that GraphQL keeps for itself`, "type __Type", ""},
		{"a type defined twice", second("type T @join__type(graph: A) { t: Int } input T @join__type(graph: A) { t: Int }"), `the type "T" is defined twice`, "input T", ""},
		{"another name of the query type", strings.ReplaceAll(second(""), "query: Query", "query: Root"), `the query type of the supergraph is called "Root", and composition calls it Query`, "query: Root", ""},
		{"no query type", strings.ReplaceAll(second("type Mutation @join__type(graph: A) { t: Int }"), "query: Query\n", ""), `the supergraph has no query type`, "schema @link", ""},
		{"a root operation type that is not there", strings.Replace(second(""), "query: Query", "query: Query mutation: Mutation", 1), `the supergraph defines no object type "Mutation"`, "mutation: Mutation", ""},
		{"a root operation type that is no object type", strings.Replace(second("enum Mutation @join__type(graph: A) { T @join__enumValue(graph: A) }"), "query: Query", "query: Query mutation: Mutation", 1), `the supergraph defines no object type "Mutation"`, "mutation: Mutation", ""},
		{"an object type without a field", second("type T @join__type(graph: A)"), `the type "T" has no field`, "type T", ""},
		{"an interface without a field", second("interface N @join__type(graph: A)"), `the type "N" has no field`, "interface N", ""},
		{"an input object without a field", second("input I @join__type(graph: A)"), `the type "I" has no field`, "input I", ""},
		{"an enum without a value", second("enum E @join__type(graph: A)"), `the type "E" has no value`, "enum E", ""},
		{"a union without a member", second("union U @join__type(graph: A)"), `the type "U" has no member`, "union U", ""},
		{"a query type without a field", strings.Replace(second(""), "type Query", "type Query @join__type(graph: A) type Other", 1), `the type "Query" has no field`, "type Query", ""},
		{"a field of a type that is not there", second("type T @join__type(graph: A) { f: [Nothing!] }"), `"T.f" has the type "Nothing", which the supergraph does not define`, "f: [Nothing!]", ""},
		{"a field of an input type", second("type T @join__type(graph: A) { f: I } input I @join__type(graph: A) { a: Int }"), `"T.f" has the type "I", which is an input type`, "f: I", ""},
		{"an argument of an output type", second("type T @join__type(graph: A) { f(a: T): Int }"), `"T.f.a" takes a value of "T", which is no input type`, "a: T", ""},
		{"an input field of an output type", second("input I @join__type(graph: A) { a: Query }"), `"I.a" takes a value of "Query", which is no input type`, "a: Query", ""},
		{"an interface that is not there", second("type T implements N @join__type(graph: A) { f: Int }"), `"T" implements "N", which is no interface of the supergraph`, "N @join__type", ""},
		{"an interface that is none", second("type T implements Query @join__type(graph: A) { f: Int }"), `"T" implements "Query", which is no interface of the supergraph`, "Query @join__type(graph: A) { f", ""},
		{"an interface without a field of it", second("interface N @join__type(graph: A) { f: Int g: Int } type T implements N @join__type(graph: A) @join__implements(graph: A, interface: \"N\") { f: Int }"), `"T" implements "N" without its field "g"`, "N @join__type(graph: A) @join__implements", ""},
		{"a union of what is no object type", second("union U @join__type(graph: A) = Query | E enum E @join__type(graph: A) { V @join__enumValue(graph: A) }"), `the union "U" has the member "E", which is no object type of the supergraph`, "E enum", ""},

		{"no subgraphs", strings.Replace(second(""), "enum join__Graph", "enum join__Other", 1), `the supergraph lists no subgraph in the enum "join__Graph"`, `@link(url: "https://specs.apollo.dev/join`, ""},
		{"a subgraph without a name", strings.Replace(second(""), `name: "b", `, "", 1), `the subgraph "B" has no name, which @join__graph gives`, "B @join__graph", ""},
		{"two subgraphs of one name", strings.Replace(second(""), `name: "b"`, `name: "a"`, 1), `two subgraphs are called "a"`, "B @join__graph", ""},
		{"a subgraph that is not listed", second("type T @join__type(graph: C) { f: Int }"), `@join__type names the subgraph "C", which the supergraph does not list`, "@join__type(graph: C)", ""},
		{"a type without a subgraph", second("type T { f: Int }"), `the type "T" is in no subgraph: it has no @join__type`, "type T", ""},
		{"a field in a subgraph without its type", field("@join__field(graph: B)"), `"T.f" is in the subgraph "b", and its type is not`, "@join__field(graph: B)", ""},
		{"an interface in a subgraph without its type", second(`interface N @join__type(graph: A) { f: Int } type T implements N @join__type(graph: A) @join__implements(graph: B, interface: "N") { f: Int }`), `@join__implements speaks of "T" in the subgraph "b", which does not have the type`, "@join__implements", ""},
		{"a member in a subgraph without the union", second(`union U @join__type(graph: A) @join__unionMember(graph: B, member: "Query") = Query`), `@join__unionMember speaks of "U" in the subgraph "b", which does not have the type`, "@join__unionMember", ""},
		{"a value in a subgraph without the enum", second(`enum E @join__type(graph: A) { V @join__enumValue(graph: B) }`), `@join__enumValue speaks of "E" in the subgraph "b", which does not have the type`, "@join__enumValue", ""},
		{"an object type that stands for no interface", second(`type T @join__type(graph: A, key: "id", isInterfaceObject: true) { id: ID! }`), `"T" stands for an interface in the subgraph "a", and is none in the supergraph`, "@join__type(graph: A, key", ""},
		{"an argument that a newer composition writes", field("@join__field(graph: A, more: true)"), `@join__field has the argument "more", which Ruralz does not read`, "more: true", ""},
		{"a type of a field that is none", field(`@join__field(graph: A, type: "[Int")`), `"T.f" has a type in the subgraph "a" that is none: "[Int"`, "@join__field", ""},
		{"a type of a field that is not there", field(`@join__field(graph: A, type: "[Nothing]")`), `"T.f" has the type "Nothing" in the subgraph "a", which the supergraph does not define`, "@join__field", ""},
		{"a directive that composition hands on", second(`type T @join__type(graph: A) @join__directive(graphs: [A], name: "connect", args: {}) { f: Int }`), `a subgraph uses the directive "@connect", which Ruralz does not obey`, "@join__directive", ""},
		{"such a directive on a field", field(`@join__directive(graphs: [A], name: "connect__more", args: {})`), `a subgraph uses the directive "@connect__more", which Ruralz does not obey`, "@join__directive", ""},
		{"such a directive on the schema", linked(`@join__directive(graphs: [A], name: "source", args: {})`), `a subgraph uses the directive "@source", which Ruralz does not obey`, "@join__directive", ""},
		{"a gradual move", field(`@join__field(graph: A, override: "b", overrideLabel: "percent(5)")`), `"T.f" moves from one subgraph to another by the label "percent(5)", which Ruralz does not follow`, "@join__field", "finish the move"},
		{"a move by a label of another kind", field(`@join__field(graph: A, override: "b", overrideLabel: "beta")`), `"T.f" moves from one subgraph to another by the label "beta", which Ruralz does not follow`, "@join__field", "finish the move"},
		{"a field that no subgraph resolves", field(`@join__field(graph: A, external: true)`), `no subgraph resolves the field "T.f"`, "f: Int", ""},
		{"a root field that no subgraph resolves", strings.Replace(second(""), "t: Int @join__field(graph: A)", "t: Int @join__field(graph: A, external: true) u: Int", 1), `no subgraph resolves the field "Query.t"`, "t: Int", ""},
		{"a field of no subgraph", field(`@join__field`), `no subgraph resolves the field "T.f"`, "f: Int", ""},

		{"a key that is no selection", key("id }"), `the key of "T"` + noSet, "@join__type(graph: A, key", ""},
		{"a key of nothing", key(" "), `the key of "T"` + noSet + "it names no field", "@join__type(graph: A, key", ""},
		{"a key of a field that is not there", key("id no"), `the key of "T"` + noSet + `it names the field "no", which "T" does not have`, "@join__type(graph: A, key", ""},
		{"a key of a field of an object that is not there", key("u { n }"), `the key of "T"` + noSet + `it names the field "n", which "U" does not have`, "@join__type(graph: A, key", ""},
		{"a key of an object without a field of it", key("u"), `the key of "T"` + noSet + `it selects no field of "T.u"`, "@join__type(graph: A, key", ""},
		{"a key of fields of a scalar", key("n { id }"), `the key of "T"` + noSet + `it selects fields of "T.n", which has none`, "@join__type(graph: A, key", ""},
		{"a key of a field with arguments", key("f(x: 1)"), `the key of "T"` + noSet + `it names the field "f", which takes arguments`, "@join__type(graph: A, key", ""},
		{"a key of a field that takes arguments", key("f"), `the key of "T"` + noSet + `it names the field "f", which takes arguments`, "@join__type(graph: A, key", ""},
		{"a key with an alias", key("a: id"), `the key of "T"` + noSet + `it has an alias`, "@join__type(graph: A, key", ""},
		{"a key with a directive", key("id @skip(if: true)"), `the key of "T"` + noSet + `it has a directive`, "@join__type(graph: A, key", ""},
		{"a key with a variable", key("f(x: [$a])"), `the key of "T"` + noSet + `it has a variable`, "@join__type(graph: A, key", ""},
		{"a key with a spread", key("...F"), `the key of "T"` + noSet + `it spreads a fragment`, "@join__type(graph: A, key", ""},
		{"a key with an inline fragment on nothing", key("... { id }"), `the key of "T"` + noSet + `it has an inline fragment without a type`, "@join__type(graph: A, key", ""},
		{"a key with an inline fragment on a scalar", key("... on Int { id }"), `the key of "T"` + noSet + `it has an inline fragment on "Int", which is no type with fields`, "@join__type(graph: A, key", ""},
		{"a key of two documents", key("{ id } { n }"), `the key of "T"` + noSet, "@join__type(graph: A, key", ""},
		{"requires a field that is not there", requires("no"), requiresOf + `it names the field "no", which "T" does not have`, requiresAt, ""},
		{"requires an argument that is not there", requires("f(y: 1, z: 2)"), requiresOf + `it gives the field "f" the argument "z", which it does not take`, requiresAt, ""},
		{"requires without an argument", requires("f(x: 1)"), requiresOf + `it leaves out the argument "y" of the field "f"`, requiresAt, ""},
		{"requires one field with arguments and without", second(`type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
id: ID! f(x: Int): Int @join__field(graph: A, external: true) @join__field(graph: B)
g: Int @join__field(graph: A, requires: "f")
h: Int @join__field(graph: A, requires: "f(x: 1)") }`), `@requires of "T.h"` + noSet + `it names the field "f" with arguments and another @requires names it without, or the other way around, and Ruralz does not plan both`, `@join__field(graph: A, requires: "f(`, ""},
		{"provides a field that is not there", second(`type T @join__type(graph: A) { t: T @join__field(graph: A, provides: "no") }`), `@provides of "T.t"` + noSet + `it names the field "no", which "T" does not have`, "@join__field(graph: A, provides", ""},
		{"provides a field that takes arguments", second(`type T @join__type(graph: A) { f(x: Int): Int t: T @join__field(graph: A, provides: "f") }`), `@provides of "T.t"` + noSet + `it names the field "f", which takes arguments`, "@join__field(graph: A, provides", ""},
		{"provides fields of a scalar", field(`@join__field(graph: A, provides: "id")`), `"T.f" provides fields of its type, which has none`, "@join__field", ""},

		{"an argument from a context", compose(`@link(url: "https://specs.apollo.dev/context/v0.1", for: SECURITY)`, `type Query @join__type(graph: A) @context(name: "a__ctx") { t: Int f: Int @join__field(graph: A, contextArguments: [{context: "a__ctx", name: "x", type: "Int", selection: "{ t }"}]) }`, "a"), `"Query.f" takes an argument from a context that a type above it sets, which Ruralz does not support`, "@join__field", "give the field the value by an argument of clients or by @requires"},

		{"an interface of a subgraph that the type does not have", second(`interface N @join__type(graph: A) { f: Int } type T @join__type(graph: A) @join__implements(graph: A, interface: "N") { f: Int }`), `@join__implements names the type "N", which the type it is on does not implement in the supergraph`, "@join__implements", ""},
		{"a member of a subgraph that the union does not have", second(`union U @join__type(graph: A) @join__unionMember(graph: A, member: "S") @join__unionMember(graph: A, member: "T") = S type S @join__type(graph: A) { f: Int } type T @join__type(graph: A) { f: Int }`), `@join__unionMember names the type "T", which the type it is on does not have in the supergraph`, `@join__unionMember(graph: A, member: "T")`, ""},
		{"a type without an interface that one of its interfaces has", second(`interface N @join__type(graph: A) { f: Int } interface M implements N @join__type(graph: A) @join__implements(graph: A, interface: "N") { f: Int } type T implements M @join__type(graph: A) @join__implements(graph: A, interface: "M") { f: Int }`), `"T" implements "M", and not "N", which that implements`, "M @join__type(graph: A) @join__implements", ""},

		{"a URL that is none", url("http://a b.example/%zz"), `the subgraph "a" has a URL that Ruralz cannot call: it does not parse`, "A @join__graph", ""},
		{"a URL without a path of its own", url("mailto:a@a.example"), `the subgraph "a" has a URL that Ruralz cannot call: it has no path after its scheme`, "A @join__graph", ""},
		{"a URL with a path that leaves its place", url("http://a.example/x/../y"), `the subgraph "a" has a URL that Ruralz cannot call: its path is refused (`, "A @join__graph", ""},
		{"a query type that clients do not see", compose("", "type Query @join__type(graph: A) { t: Int @inaccessible }", "a"), `clients see no field of the query type: each one is @inaccessible`, "type Query", ""},

		{"a required argument that clients do not see", hiding("type T @join__type(graph: A) { f(a: Int, b: Int! @inaccessible): Int }"), `the argument "b" of "T.f" is required and @inaccessible, so no client could select the field`, "b: Int!", ""},
		{"a required argument of a type that clients do not see", hiding("type T @join__type(graph: A) { f(a: S!): Int } scalar S @join__type(graph: A) @inaccessible"), `the argument "a" of "T.f" is required and has the type "S", which clients do not see, so no client could select the field`, "a: S!", ""},
		{"a required input field that clients do not see", hiding("input I @join__type(graph: A) { a: Int b: [Int]! @inaccessible }"), `"I.b" is required and @inaccessible, so no client could give a value of "I"`, "b: [Int]!", ""},
		{"a required input field of a type that clients do not see", hiding("input I @join__type(graph: A) { a: Int b: J! } input J @join__type(graph: A) { c: Int @inaccessible }"), `"I.b" is required and has the type "J", which clients do not see, so no client could give a value of "I"`, "b: J!", ""},
		{"a required argument of a directive that clients do not see", hiding("directive @d(a: Int, b: Int! @inaccessible) on FIELD"), `the argument "b" of @d is required and @inaccessible, so no client could use the directive`, "b: Int!", ""},
		{"a required argument of a directive, of a type that clients do not see", hiding("directive @d(a: S!) on FIELD scalar S @join__type(graph: A) @inaccessible"), `the argument "a" of @d is required and has the type "S", which clients do not see, so no client could use the directive`, "a: S!", ""},
		{"a default value that clients do not see", hiding("type T @join__type(graph: A) { f(a: E = V): Int } enum E @join__type(graph: A) { U @join__enumValue(graph: A) V @join__enumValue(graph: A) @inaccessible }"), `the argument "a" of "T.f" has a default value with "V", which is @inaccessible`, "a: E = V", ""},
		{"a default value of a directive that clients do not see", hiding("directive @d(a: [E!] = [U, V]) on FIELD enum E @join__type(graph: A) { U @join__enumValue(graph: A) V @join__enumValue(graph: A) @inaccessible }"), `the argument "a" of @d has a default value with "V", which is @inaccessible`, "a: [E!] =", ""},
		{"a default value with a field that clients do not see", hiding("input I @join__type(graph: A) { a: Int b: I = {b: {c: 1}} c: Int @inaccessible }"), `"I.b" has a default value with "c", which is @inaccessible`, "b: I =", ""},
		{"a field that clients see by its interface alone", hiding(`interface N @join__type(graph: A) { f: Int } type T implements N @join__type(graph: A) @join__implements(graph: A, interface: "N") { f: Int @inaccessible g: Int }`), `"T.f" is @inaccessible, and clients see the field "N.f", which it implements`, "f: Int @inaccessible", ""},

		{"version 1, a key without an owner", first(`type Query { t: T @join__field(graph: A) } type T @join__type(graph: A, key: "id") { id: ID! }`), `the type "T" has a key, and no @join__owner names the subgraph it is of`, "type T", ""},
		{"version 1, a root field without a subgraph", first(`type Query { t: Int }`), `the supergraph does not say which subgraph has "Query.t"`, "t: Int", ""},
		{"version 1, a subgraph that is not listed", first(`type Query { t: Int @join__field(graph: C) }`), `@join__field names the subgraph "C", which the supergraph does not list`, "@join__field", ""},
		{"version 1, an argument of version 2", first(`type Query { t: Int @join__field(graph: A, external: true) }`), `@join__field has the argument "external", which Ruralz does not read`, "external: true", ""},
		{"version 1, a key that is no selection", first(`type Query { t: T @join__field(graph: A) } type T @join__owner(graph: A) @join__type(graph: A, key: "id") { ident: ID! }`), `the key of "T"` + noSet + `it names the field "id", which "T" does not have`, `@join__type(graph: A, key: "id")`, ""},
		{"version 1, provides fields of a scalar", first(`type Query { t: Int @join__field(graph: A, provides: "id") }`), `"Query.t" provides fields of its type, which has none`, "@join__field", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fs := Read(tc.sdl)
			if s != nil || len(fs) == 0 {
				t.Fatalf("Read(%s) = %v and no finding, want %q", tc.sdl, s, tc.message)
			}
			if len(fs) > 1 {
				t.Errorf("Read reports %d findings, want one: %v", len(fs), fs)
			}
			f := fs[0]
			if f.Code != Code || !strings.HasPrefix(f.Message, tc.message) || !strings.HasPrefix(f.Hint, tc.hint) || (tc.hint == "") != (f.Hint == "") {
				t.Errorf("Read reports %s %q with the hint %q, want %s %q with %q", f.Code, f.Message, f.Hint, Code, tc.message, tc.hint)
			}
			if at := textAt(tc.sdl, f.Position); !strings.HasPrefix(at, tc.at) {
				t.Errorf("the finding %q is at %q, want %q", f.Message, at, tc.at)
			}
		})
	}
}

// textAt returns the text of src from the position p on.
func textAt(src string, p syntax.Position) string {
	for i := range len(src) {
		if syntax.PositionOf(src, i) == p {
			return src[i:]
		}
	}
	return ""
}

// TestFindingsOfOneStep checks that Read reports the findings of the document
// in its order, all of those that one look at it shows, and no more than
// graphql.MaxFindings.
func TestFindingsOfOneStep(t *testing.T) {
	var body strings.Builder
	for i := range graphql.MaxFindings + 10 {
		fmt.Fprintf(&body, "type T%d @join__type(graph: A) { f: Nothing%d }\n", i, i)
	}
	_, fs := Read(second(body.String()))
	if len(fs) != graphql.MaxFindings {
		t.Fatalf("Read reports %d findings, want %d", len(fs), graphql.MaxFindings)
	}
	for i, f := range fs {
		if want := fmt.Sprintf(`"T%d.f" has the type "Nothing%d", which the supergraph does not define`, i, i); f.Message != want {
			t.Errorf("finding %d = %q, want %q", i, f.Message, want)
		}
	}
	_, fs = Read(second("type T { f: Int } type U @join__type(graph: C) { f: Int @join__field(graph: D) }"))
	var got []string
	for _, f := range fs {
		got = append(got, f.Message)
	}
	if want := `the type "T" is in no subgraph: it has no @join__type; @join__type names the subgraph "C", which the supergraph does not list; @join__field names the subgraph "D", which the supergraph does not list`; strings.Join(got, "; ") != want {
		t.Errorf("Read reports %q, want %q", got, want)
	}
}

// TestPassedOver checks that what only describes a graph is no finding.
func TestPassedOver(t *testing.T) {
	for name, sdl := range map[string]string{
		"tags":                            linked(`@link(url: "https://specs.apollo.dev/tag/v0.3")`),
		"cache tags":                      linked(`@link(url: "https://specs.apollo.dev/cacheTag/v0.1", for: EXECUTION)`),
		"a specification nobody needs":    linked(`@link(url: "https://more.example/thing/v1.0", import: ["@thing"])`),
		"a specification without a name":  linked(`@link(url: "https://more.example")`),
		"a newer cost specification":      linked(`@link(url: "https://specs.apollo.dev/cost/v0.9")`),
		"a link of a subgraph, handed on": linked(`@join__directive(graphs: [A], name: "link", args: {url: "https://more.example/thing/v1.0"})`),
		"a cache tag, handed on":          linked(`@join__directive(graphs: [A], name: "federation__cacheTag", args: {format: "t"})`),
		"a context that no field reads": compose(`@link(url: "https://specs.apollo.dev/context/v0.1", for: SECURITY)`,
			`type Query @join__type(graph: A) @context(name: "a__ctx") { t: Int @join__field(graph: A, contextArguments: []) }`, "a"),
	} {
		if s, fs := Read(sdl); s == nil || len(fs) > 0 {
			t.Errorf("Read of a supergraph with %s reports %v, want none", name, fs)
		}
	}
}

// TestCheck compares the subgraphs of a supergraph with those a Route maps.
func TestCheck(t *testing.T) {
	sdl := second("")
	s := mustRead(t, sdl)
	if fs := s.Check([]string{"b", "a"}); len(fs) > 0 {
		t.Errorf("Check of every subgraph = %v, want none", fs)
	}
	fs := s.Check([]string{"b", "c"})
	want := []graphql.Finding{
		{Code: Code, Subgraph: "a", Position: s.Subgraphs[0].Position, Message: `the subgraph "a" of the supergraph has no entry in graphql.subgraphs`, Hint: "map it to the graphql Upstream that serves it"},
		{Code: Code, Subgraph: "c", Message: `the supergraph has no subgraph "c"`, Hint: `it has "a", "b"`},
	}
	if len(fs) != len(want) || fs[0] != want[0] || fs[1] != want[1] {
		t.Errorf("Check = %v, want %v", fs, want)
	}
	if at := textAt(sdl, fs[0].Position); !strings.HasPrefix(at, "A @join__graph") {
		t.Errorf("the first finding is at %q, want at the subgraph", at)
	}

	var names []string
	for i := range 12 {
		names = append(names, fmt.Sprintf("g%d", i))
	}
	many := mustRead(t, compose("", "type Query @join__type(graph: G0) { t: Int }", names...))
	fs = many.Check(append([]string{"x"}, names...))
	if len(fs) != 1 || !strings.HasSuffix(fs[0].Hint, `"g9" and 2 more`) {
		t.Errorf("Check = %v, want the first ten names of twelve", fs)
	}
}

// TestQuote covers the bound on the names that a message quotes: 64
// characters, however many bytes they have.
func TestQuote(t *testing.T) {
	for _, tc := range []struct{ name, s, want string }{
		{"short", "a", `"a"`},
		{"64 characters", strings.Repeat("a", 64), `"` + strings.Repeat("a", 64) + `"`},
		{"65 characters", strings.Repeat("a", 65), `"` + strings.Repeat("a", 64) + `..."`},
		{"64 characters of two bytes", strings.Repeat("é", 64), `"` + strings.Repeat("é", 64) + `"`},
		{"65 characters of two bytes", strings.Repeat("é", 65), `"` + strings.Repeat("é", 64) + `..."`},
		{"a line break", "a\nb", `"a\nb"`},
	} {
		if got := quote(tc.s); got != tc.want {
			t.Errorf("%s: quote = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestCallPath holds the path that a subgraph is called at, by its URL.
func TestCallPath(t *testing.T) {
	for url, want := range map[string]string{
		"":                                  "/graphql",
		"http://a.example":                  "/graphql",
		"http://a.example/":                 "/",
		"http://a.example/query":            "/query",
		"https://u:p@a.example:8443/v1/g?t": "/v1/g",
		"http://a.example/a%2Fb/%C3%A9":     "/a%2Fb/%C3%A9",
		"/only/a/path":                      "/only/a/path",
	} {
		if got, err := callPath(url); err != nil || got != want {
			t.Errorf("callPath(%q) = %q, %v, want %q", url, got, err, want)
		}
	}
	for _, url := range []string{"http://a.example/x/../y", "http://a.example/%2e%2e/x", "http://a.example/a%00", "relative/path", "http://a.example:x/", "a.example:graphql"} {
		if got, err := callPath(url); err == nil {
			t.Errorf("callPath(%q) = %q, want an error", url, got)
		} else if strings.Contains(err.Error(), "example") {
			t.Errorf("callPath(%q) = %v, which holds the URL", url, err)
		}
	}
}
