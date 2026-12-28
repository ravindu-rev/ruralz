// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"strings"
	"testing"
)

// TestDerive holds what Read makes of each thing that a supergraph can say
// of its subgraphs. graphs names them; without it body is a whole document.
func TestDerive(t *testing.T) {
	for _, tc := range []struct {
		name, links, join, graphs, body, want string
	}{
		{
			name:   "a field of each subgraph and one of a single one",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { one: T @join__field(graph: A) both: T }
type T @join__type(graph: A) @join__type(graph: B) { x: Int y: Int @join__field(graph: B) }`,
			want: `
# a
root Query: one both
child T: x

# b
root Query: both
child T: x y
`,
		},
		{
			name:   "a key of two subgraphs",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! x: Int @join__field(graph: A) y: Int @join__field(graph: B) }`,
			want: `
# a
root Query: t
root T: id x
key T { id }
entities T

# b
root T: id y
key T { id }
entities T
`,
		},
		{
			name:   "keys of several fields, of fields in objects and in another order",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "b a") @join__type(graph: A, key: "{ o { y x } a }") @join__type(graph: B, key: "a, b") @join__type(graph: B, key: "a o { x } o { y }") { a: ID! b: ID! o: O z: Int @join__field(graph: B) }
type O @join__type(graph: A) @join__type(graph: B) { x: Int y: Int }`,
			want: `
# a
root Query: t
root T: a b o
child O: x y
key T { a b }
key T { a o { x y } }
entities T

# b
root T: a b o z
child O: x y
key T { a b }
key T { a o { x y } }
entities T
`,
		},
		{
			name:   "a key by an inline fragment",
			graphs: "a",
			body: `
type Query @join__type(graph: A) { t: T }
type T @join__type(graph: A, key: "o { ... on X { id } }") { o: U }
union U @join__type(graph: A) @join__unionMember(graph: A, member: "X") @join__unionMember(graph: A, member: "Y") = X | Y
type X @join__type(graph: A) { id: ID! }
type Y @join__type(graph: A) { id: ID! }`,
			want: `
# a
root Query: t
root T: o
child U
child X: id
child Y: id
key T { o { ... on X { id } } }
entities T
`,
		},
		{
			name:   "a key that resolves nothing",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id", resolvable: false) @join__type(graph: B, key: "id") { id: ID! x: Int @join__field(graph: B) }`,
			want: `
# a
root Query: t
root T: id
key T { id } source only

# b
root T: id x
key T { id }
entities T
`,
		},
		{
			name:   "keys of other subgraphs that a subgraph has the fields of",
			graphs: "a b c",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { t: T @join__field(graph: A) }
type T @join__type(graph: A) @join__type(graph: B, key: "id") @join__type(graph: C, key: "sku") { id: ID! @join__field(graph: A) @join__field(graph: B) sku: ID! @join__field(graph: A) @join__field(graph: C) x: Int @join__field(graph: B) y: Int @join__field(graph: C) }`,
			want: `
# a
root Query: t
root T: id sku
key T { id } source only
key T { sku } source only

# b
root T: id x
key T { id }
entities T

# c
root T: sku y
key T { sku }
entities T
`,
		},
		{
			name:   "a key of another subgraph with a field that is provided",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A, provides: "id") u: T @join__field(graph: A) }
type T @join__type(graph: A) @join__type(graph: B, key: "id") { id: ID! @join__field(graph: A, external: true) @join__field(graph: B) x: Int @join__field(graph: A) @join__field(graph: B) }`,
			want: `
# a
root Query: t u
root T: x | external id
key T { id } source only conditional
provides Query.t { id }

# b
root T: id x
key T { id }
entities T
`,
		},
		{
			name:   "a key with an external field that nothing provides",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A) @join__type(graph: B, key: "id") { id: ID! @join__field(graph: A, external: true) @join__field(graph: B) x: Int @join__field(graph: A) }`,
			want: `
# a
root Query: t
child T: x | external id

# b
root T: id
key T { id }
entities T
`,
		},
		{
			name:   "an own key with an external field",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: B) }
type T @join__type(graph: A, key: "o { id }") @join__type(graph: B, key: "o { id }") { o: O x: Int @join__field(graph: A) }
type O @join__type(graph: A) @join__type(graph: B) { id: ID! @join__field(graph: A, external: true) @join__field(graph: B) }`,
			want: `
# a
root T: o x
child O | external id
key T { o { id } } conditional
entities T

# b
root Query: t
root T: o
child O: id
key T { o { id } }
entities T
`,
		},
		{
			name:   "the key of an extension",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", extension: true) { id: ID! @join__field(graph: A) @join__field(graph: B, external: true) x: Int @join__field(graph: B) }`,
			want: `
# a
root Query: t
root T: id
key T { id }
entities T

# b
root T: id x
key T { id }
entities T
`,
		},
		{
			name:   "requires, of fields in objects and with arguments",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! w(unit: Unit = KG): Int @join__field(graph: A) @join__field(graph: B, external: true) o: O @join__field(graph: A) @join__field(graph: B, external: true) cost: Int @join__field(graph: B, requires: "o { x } w(unit: G)") }
type O @join__type(graph: A) @join__type(graph: B) { x: Int @join__field(graph: A) @join__field(graph: B, external: true) y: Int @join__field(graph: A) }
enum Unit @join__type(graph: A) @join__type(graph: B) { KG @join__enumValue(graph: A) @join__enumValue(graph: B) G @join__enumValue(graph: A) @join__enumValue(graph: B) }`,
			want: `
# a
root Query: t
root T: id w o
child O: x y
key T { id }
entities T

# b
root T: id cost | external w o
child O | external x
key T { id }
requires T.cost { o { x } w(unit: G) }
entities T
`,
		},
		{
			name:   "requires of a field that the subgraph's part of the document leaves out",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! w: Int @join__field(graph: A) cost: Int @join__field(graph: B, requires: "w") }`,
			want: `
# a
root Query: t
root T: id w
key T { id }
entities T

# b
root T: id cost | external w
key T { id }
requires T.cost { w }
entities T
`,
		},
		{
			name:   "provides",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { ts: [T] @join__field(graph: B, provides: "name o { x }") t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: A) @join__field(graph: B, external: true) o: O }
type O @join__type(graph: A) @join__type(graph: B) { x: Int @join__field(graph: A) @join__field(graph: B, external: true) y: Int @join__field(graph: A) }`,
			want: `
# a
root Query: t
root T: id name o
child O: x y
key T { id }
entities T

# b
root Query: ts
root T: id o | external name
child O | external x
key T { id }
provides Query.ts { name o { x } }
entities T
`,
		},
		{
			name:   "a field that moved and that its old subgraph still uses",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! x: Int @join__field(graph: A, usedOverridden: true) @join__field(graph: B, override: "a") y: Int @join__field(graph: A, requires: "x") }`,
			want: `
# a
root Query: t
root T: id y | external x
key T { id }
requires T.y { x }
entities T

# b
root T: id x
key T { id }
entities T
`,
		},
		{
			name:   "a gradual move that has not begun",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! x: Int @join__field(graph: A, overrideLabel: "percent(0)") @join__field(graph: B, override: "a", overrideLabel: "percent(0)") z: Int @join__field(graph: A) }`,
			want: `
# a
root Query: t
root T: id x z
key T { id }
entities T

# b
root T: id | external x
key T { id }
entities T
`,
		},
		{
			name:   "a gradual move that has not begun, of a field that is used",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! x: Int @join__field(graph: A, usedOverridden: true, overrideLabel: "percent(0)") @join__field(graph: B, override: "a", overrideLabel: "percent(0)") z: Int @join__field(graph: A) }`,
			want: `
# a
root Query: t
root T: id x z
key T { id }
entities T

# b
root T: id | external x
key T { id }
entities T
`,
		},
		{
			name:   "a gradual move that is over",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! x: Int @join__field(graph: A, overrideLabel: "percent( 100 )") @join__field(graph: B, override: "a", overrideLabel: "percent( 100 )") z: Int @join__field(graph: A) }`,
			want: `
# a
root Query: t
root T: id z | external x
key T { id }
entities T

# b
root T: id x
key T { id }
entities T
`,
		},
		{
			name:   "an interface with a key and an object type that stands for it",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { m: M @join__field(graph: A) top: [M] @join__field(graph: B) }
interface M @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! name: String @join__field(graph: A) stars: Int @join__field(graph: B) }
type X implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") { id: ID! name: String stars: Int @join__field x: Int }
type Y implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") { id: ID! name: String stars: Int @join__field }`,
			want: `
# a
root Query: m
root M: id name
root X: id name x
root Y: id name
key M { id }
key X { id }
key Y { id }
entity interface M: X Y
entities X Y

# b
root Query: top
root M: id stars
root X: id stars
root Y: id stars
key M { id }
key X { id }
key Y { id }
interface object M: X Y
entities M
`,
		},
		{
			name:   "the key of an interface before there were interface objects",
			join:   "v0.2",
			graphs: "a",
			body: `
type Query @join__type(graph: A) { m: M }
interface M @join__type(graph: A, key: "id") { id: ID! }
type X implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") { id: ID! }`,
			want: `
# a
root Query: m
root X: id
child M: id
key X { id }
entities X
`,
		},
		{
			name:   "an interface without a key and the fields it asks for",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { m: M @join__field(graph: A) }
interface M @join__type(graph: A) { id: ID! name: String }
type X implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: B) }`,
			want: `
# a
root Query: m
root X: id | external name
child M: id name
key X { id }
entities X

# b
root X: id name
key X { id }
entities X
`,
		},
		{
			name:   "an interface that implements another",
			graphs: "a",
			body: `
type Query @join__type(graph: A) { m: N }
interface M @join__type(graph: A) { id: ID! }
interface N implements M @join__type(graph: A) @join__implements(graph: A, interface: "M") { id: ID! n: Int }
type X implements N & M @join__implements(graph: A, interface: "N") @join__implements(graph: A, interface: "M") @join__type(graph: A) { id: ID! n: Int }`,
			want: `
# a
root Query: m
child M: id
child N: id n
child X: id n
`,
		},
		{
			name:   "a union with other members in each subgraph",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { a: U @join__field(graph: A) b: U @join__field(graph: B) }
union U @join__type(graph: A) @join__type(graph: B) @join__unionMember(graph: A, member: "X") @join__unionMember(graph: B, member: "X") @join__unionMember(graph: B, member: "Y") = X | Y
type X @join__type(graph: A) @join__type(graph: B) { x: Int }
type Y @join__type(graph: B) { y: Int }`,
			want: `
# a
root Query: a
child U
child X: x

# b
root Query: b
child U
child X: x
child Y: y
`,
		},
		{
			name:   "a union whose members the document does not place",
			join:   "v0.2",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { a: U @join__field(graph: A) b: U @join__field(graph: B) }
union U @join__type(graph: A) @join__type(graph: B) = X | Y
type X @join__type(graph: A) @join__type(graph: B) { x: Int }
type Y @join__type(graph: B) { y: Int }`,
			want: `
# a
root Query: a
child U
child X: x

# b
root Query: b
child U
child X: x
child Y: y
`,
		},
		{
			name:   "another type of a field in one subgraph",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { m: M @join__field(graph: A, type: "X!") @join__field(graph: B, type: "M") }
interface M @join__type(graph: B) { id: ID! }
type X implements M @join__implements(graph: B, interface: "M") @join__type(graph: A) @join__type(graph: B) { id: ID! }`,
			want: `
# a
root Query: m
child X: id

# b
root Query: m
child M: id
child X: id
`,
		},
		{
			name: "specifications under other names",
			body: `
schema @link(url: "https://specs.apollo.dev/link/v1.0") @link(url: "https://specs.apollo.dev/join/v0.3", as: "j", for: EXECUTION) @link(url: "https://specs.apollo.dev/inaccessible/v0.2", import: [{name: "@inaccessible", as: "@secret"}]) @link(url: "https://more.example/thing/v1.0", import: ["Thing", "@thing"]) { query: Query }
enum j__Graph { A @j__graph(name: "a", url: "") }
type Query @j__type(graph: A) { t: Int @j__field(graph: A) u: Int @secret v: Int @thing }
enum Thing { ONE }
scalar thing__Other`,
			want: `
# a
root Query: t u v
`,
		},
		{
			name:   "types that no subgraph is said to have",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { d(at: Date): Date @join__field(graph: B) }
scalar Date`,
			want: `
# a

# b
root Query: d
`,
		},
		{
			name:   "what is left without a meaning",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { a: T @join__field(graph: A) b: R @join__field(graph: B) }
type T @join__type(graph: A) { x: Int }
type R @join__type(graph: A) @join__type(graph: B) { t: S @join__field(graph: B) }
type S @join__type(graph: A) @join__type(graph: B) { x: Int @join__field(graph: B) }
union V @join__type(graph: A) @join__type(graph: B) @join__unionMember(graph: B, member: "S") = S`,
			want: `
# a
root Query: a
child T: x

# b
root Query: b
child R: t
child S: x
child V
`,
		},
		{
			name: "version 1, types that say nothing of their subgraphs",
			body: `
schema @core(feature: "https://specs.apollo.dev/core/v0.1") @core(feature: "https://specs.apollo.dev/join/v0.1") { query: Query }
enum join__Graph { A @join__graph(name: "a", url: "http://a.example") B @join__graph(name: "b", url: "http://b.example") }
type Query { n: N @join__field(graph: A) u(in: I): U @join__field(graph: B) }
interface N { id: ID! }
type X implements N { id: ID! x: Int }
type Y { y: V }
union U = X | Y
enum V { ONE }
input I { v: V not: I }
type Lost { l: Int }`,
			want: `
# a
root Query: n
child N: id
child X: id x

# b
root Query: u
child X: id x
child Y: y
child U
`,
		},
		{
			name:   "a field that leads back to the queries in a subgraph without one",
			graphs: "a b",
			body: `
type Query @join__type(graph: A) @join__type(graph: B) { x: Int @join__field(graph: A) }
type Mutation @join__type(graph: A) @join__type(graph: B) { add: Added @join__field(graph: B) }
type Added @join__type(graph: B) { ok: Boolean query: Query }`,
			want: `
# a
root Query: x

# b
root Mutation: add
child Added: ok query
`,
		},
		{
			name: "the same in version 1",
			body: `
schema @core(feature: "https://specs.apollo.dev/core/v0.1") @core(feature: "https://specs.apollo.dev/join/v0.1") { query: Query mutation: Mutation }
enum join__Graph { A @join__graph(name: "a", url: "http://a.example") B @join__graph(name: "b", url: "http://b.example") }
type Query { x: Int @join__field(graph: A) }
type Mutation { add: Added @join__field(graph: B) }
type Added { ok: Boolean query: Query }`,
			want: `
# a
root Query: x

# b
root Mutation: add
child Added: ok query
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sdl := tc.body
			if tc.graphs != "" {
				sdl = compose(tc.links, tc.body, strings.Fields(tc.graphs)...)
			}
			if tc.join != "" {
				sdl = strings.Replace(sdl, "/join/v0.5", "/join/"+tc.join, 1)
			}
			s := mustRead(t, sdl)
			var b strings.Builder
			for i := range s.Subgraphs {
				b.WriteString("\n# " + s.Subgraphs[i].Name + "\n" + dumpNodes(&s.Subgraphs[i]))
				validSchema(t, "the schema of "+s.Subgraphs[i].Name, s.Subgraphs[i].SDL, true)
			}
			if got := b.String(); got != tc.want {
				t.Errorf("Read found\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
