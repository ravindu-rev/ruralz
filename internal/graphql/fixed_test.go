// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// fixedOf returns the fixed operation of document.
func fixedOf(t *testing.T, document string) *Fixed {
	t.Helper()
	f, err := ParseFixed(document)
	if err != nil {
		t.Fatalf("ParseFixed(%q): %v", document, err)
	}
	return f
}

// TestParseFixed checks the documents a Route may send for its clients.
func TestParseFixed(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, document, text string }{
		{"a query", "query GetProduct($id: ID!) { product(id: $id) { id name } }", "query GetProduct($id:ID!){product(id:$id){id name}}"},
		{"an anonymous query", "{ a }", "query{a}"},
		{"a mutation", "mutation M($x: [In!]!) { m(x: $x) { ok } }", "mutation M($x:[In!]!){m(x:$x){ok}}"},
		{"fragments", "{ ...F } fragment F on Query { a }", "query{...F}fragment F on Query{a}"},
		{
			"a variable in each place that may have one",
			"query($a: Int, $b: Boolean!, $c: S, $d: S) @q(x: $a) { f(in: {x: [$a, {y: $c}]}) @skip(if: $b) { ... @include(if: $b) { ...F @d(x: $d) } } } fragment F on T @f(x: $c) { g(x: $a) }",
			"query($a:Int$b:Boolean!$c:S$d:S)@q(x:$a){f(in:{x:[$a{y:$c}]})@skip(if:$b){...@include(if:$b){...F@d(x:$d)}}}fragment F on T@f(x:$c){g(x:$a)}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := fixedOf(t, tt.document).Operation().Text(); got != tt.text {
				t.Errorf("the operation is %q, want %q", got, tt.text)
			}
		})
	}
}

// TestParseFixedRefusals checks the documents that no Route sends, each with
// the place of the fault.
func TestParseFixedRefusals(t *testing.T) {
	t.Parallel()
	at := func(line, column int) syntax.Position { return syntax.Position{Line: line, Column: column} }
	tests := []struct {
		name     string
		document string
		text     string
		at       syntax.Position
	}{
		{"a syntax error", "{ a( }", "", at(1, 6)},
		{"nothing", "", "", at(1, 1)},
		{"a fragment alone", "fragment F on T { a }", "no operation", at(0, 0)},
		{"two operations", "query A { a }\nquery B { b }", "more than one operation", at(2, 1)},
		{"a subscription", "\n  subscription { a }", "is a subscription", at(2, 3)},
		{"a missing fragment", "{ ...F }", "does not define", at(1, 3)},
		{"a cycle", "{ ...F } fragment F on T { ...F }", "spreads itself", at(1, 28)},
		{"an undeclared variable in an argument", "query($a: Int) {\n f(x: $b) }", "does not declare", at(2, 7)},
		{"an undeclared variable in a list", "{ f(x: [1, $b]) }", "does not declare", at(1, 12)},
		{"an undeclared variable in an object", "{ f(x: {y: $b}) }", "does not declare", at(1, 12)},
		{"an undeclared variable in a field's directive", "{ f @skip(if: $b) }", "does not declare", at(1, 15)},
		{"an undeclared variable in a nested field", "{ f { g(x: $b) } }", "does not declare", at(1, 12)},
		{"an undeclared variable in the operation's directive", "query @d(x: $b) { f }", "does not declare", at(1, 13)},
		{"an undeclared variable in a fragment", "{ ...F } fragment F on T { f(x: $b) }", "does not declare", at(1, 33)},
		{"an undeclared variable in a fragment's directive", "{ ...F } fragment F on T @d(x: $b) { f }", "does not declare", at(1, 32)},
		{"tokens past the limit", "{" + strings.Repeat("a ", MaxTokens) + "}", "15000 tokens", at(1, 2*MaxTokens)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseFixed(tt.document)
			if err == nil {
				t.Fatal("ParseFixed takes the document")
			}
			wantRefusal(t, err, CodeRefused, tt.text)
			var e *Error
			if errors.As(err, &e); e.Position != tt.at {
				t.Errorf("the refusal is about %v, want %v", e.Position, tt.at)
			}
		})
	}
}

// TestFixedVariables checks which variables an operation declares and which
// it cannot run without.
func TestFixedVariables(t *testing.T) {
	t.Parallel()
	f := fixedOf(t, `query($a: ID!, $b: ID, $c: Int! = 1, $d: [Int!]!, $e: [Int!]) { f }`)
	for name, want := range map[string]bool{"a": true, "c": true, "e": true, "f": false, "A": false, "": false} {
		if f.Declares(name) != want {
			t.Errorf("Declares(%q) = %t", name, !want)
		}
	}
	if got := strings.Join(f.Required(), " "); got != "a d" {
		t.Errorf("Required() = %q, want a d", got)
	}
}

// missOf returns the Miss of target in f as a text: the place of the segment, the type
// that it does not fit, and the response keys there. It is empty for a target that names
// something.
func missOf(t *testing.T, f *Fixed, target string, types Types) string {
	t.Helper()
	path, err := jsonval.ParseDotPath(target)
	if err != nil {
		t.Fatalf("ParseDotPath(%s): %v", target, err)
	}
	no := f.Miss(path, types)
	if no == nil {
		return ""
	}
	text := strconv.Itoa(no.At)
	if no.In != nil {
		text += " in " + no.In.String()
	}
	if len(no.Keys) > 0 {
		text += ": " + strings.Join(no.Keys, " ")
	}
	return text
}

// TestMiss checks which targets name something that a document selects, where no types
// are known: by the alias of a field or its name without one, in fragments too, with a
// number or "*" for the elements of what may be a list, and anything below a field
// without selections. Of any other target it gives the segment that names nothing, and
// what is there.
func TestMiss(t *testing.T) {
	t.Parallel()
	f := fixedOf(t, `query Q {
		product { id title: name reviews { body author { id } } }
		found: search { __typename ... on Book { isbn ...Shown } ... on Film { minutes ...Shown } }
		...More
	}
	fragment More on Query { product { price } stock }
	fragment Shown on Item { label { text } }`)
	const root, product, found = ": product found stock", ": id title reviews price", ": __typename isbn label minutes"
	for _, tt := range []struct{ target, want string }{
		{"product", ""},
		{"product.id", ""},
		{"product.title", ""},
		{"product.price", ""},
		{"product.reviews.body", ""},
		{"product.reviews.0.body", ""},
		{"product.reviews.*.author.id", ""},
		{"product.0.reviews.*.*.body", ""},
		{"product.*", ""},
		{"found.isbn", ""},
		{"found.*.minutes", ""},
		{"found.7.label.text", ""},
		{"found.__typename", ""},
		{"stock", ""},
		{`stock.of\.it.2.*.\*`, ""},
		{"id", "0" + root},
		{"search", "0" + root},
		{"data.product", "0" + root},
		{"*", "0" + root},
		{"*.product", "0" + root},
		{"0.product", "0" + root},
		{"product.name", "1" + product},
		{"product.0.name", "2" + product},
		{"product.Title", "1" + product},
		{"product.99999999999999999999", "1" + product},
		{`product.\*`, "1" + product},
		{"product.reviews.*.title", "3: body author"},
		{"product.reviews.*.author.name", "4: id"},
		{"found.body", "1" + found},
		{`found.label\.text`, "1" + found},
	} {
		if got := missOf(t, f, tt.target, nil); got != tt.want {
			t.Errorf("Miss(%s) = %q, want %q", tt.target, got, tt.want)
		}
	}
	if no := f.Miss(nil, nil); no != nil {
		t.Errorf("without a target Miss() = %+v, want nil", no)
	}
}

// schemaTypes are the types of a schema document, as those of a supergraph.
type schemaTypes map[string]*syntax.Definition

// typesOf returns the types of the schema sdl.
func typesOf(t *testing.T, sdl string) schemaTypes {
	t.Helper()
	s, err := syntax.ParseSchema(sdl)
	if err != nil {
		t.Fatalf("ParseSchema: %v", err)
	}
	types := schemaTypes{}
	for i := range s.Definitions {
		types[s.Definitions[i].Name] = &s.Definitions[i]
	}
	return types
}

// RootType returns the type of that name, as Query for a query.
func (s schemaTypes) RootType(t syntax.OperationType) string {
	for name := range s {
		if strings.EqualFold(name, string(t)) {
			return name
		}
	}
	return ""
}

// FieldType reads the definition of on.
func (s schemaTypes) FieldType(on, name string) *syntax.Type {
	d := s[on]
	if d == nil {
		return nil
	}
	if name == "__typename" {
		return &syntax.Type{Name: "String", NonNull: true}
	}
	for i := range d.Fields {
		if d.Fields[i].Name == name {
			return d.Fields[i].Type
		}
	}
	return nil
}

// PlainType takes a scalar without a definition for one of GraphQL itself.
func (s schemaTypes) PlainType(name string) bool {
	return s[name] == nil || s[name].Kind == syntax.EnumDefinition
}

// missSchema is what the operations of TestMissByTypes run on.
const missSchema = `
type Query {
  me: User users: [User!]! matrix: [[Cell!]!]! grid: [[Int]] search: [Found!]
  node: Node nodes: [Node] meta: JSON metas: [JSON!]
}
type Mutation { rename(to: String): User renameAll(to: String): [User!] }
interface Node { id: ID! tags: [String] owner: User }
type User implements Node { id: ID! tags: [String] owner: User name: String! friends: [User] role: Role roles: [Role!]! }
type Film implements Node { id: ID! tags: [String] owner: User minutes: Int cast: [User] }
union Found = User | Film
type Cell { value: Float at: [Int!] }
enum Role { ADMIN GUEST }
scalar JSON
`

// TestMissByTypes checks which targets name something once the types of the fields are
// known. A list has elements alone, and one of lists has lists; an object has fields
// alone, whether its type is an object type, an interface or a union, and wherever a
// fragment selects them; a scalar of GraphQL itself and an enum have nothing in them,
// and another scalar may have anything.
func TestMissByTypes(t *testing.T) {
	t.Parallel()
	query := fixedOf(t, `query Q {
		me { id name role roles friends { name } }
		people: users { ...Person owner { name } }
		matrix { value at }
		grid
		search { __typename ... on User { name friends { name } } ... on Film { minutes cast { name } } ...Tagged }
		node { id tags ... @include(if: true) { owner { id } } ... on Film { cast { id } } }
		nodes { owner { friends { id } } }
		meta
		metas
	}
	fragment Person on User { label: name marks: tags owner { ...Owner } }
	fragment Owner on Node { id tags }
	fragment Tagged on Node { tags }`)
	mutation := fixedOf(t, `mutation($to: String) { rename(to: $to) { name } all: renameAll(to: $to) { name } }`)
	for _, tt := range []struct {
		name string
		f    *Fixed
		// targets has what is wrong with each target.
		targets map[string]string
	}{
		{"an object", query, map[string]string{
			"me": "", "me.id": "", "me.name": "",
			"me.0":      "1 in User: id name role roles friends",
			"me.*":      "1 in User: id name role roles friends",
			"me.*.name": "1 in User: id name role roles friends",
			"me.title":  "1: id name role roles friends",
		}},
		{"a list", query, map[string]string{
			"me.friends": "", "me.friends.0": "", "me.friends.*": "", "me.friends.0.name": "", "me.friends.*.name": "",
			"me.friends.name":                 "2 in [User]",
			"me.friends.99999999999999999999": "2 in [User]",
			`me.friends.\*`:                   "2 in [User]",
			"me.friends.title":                "2 in [User]",
			"me.friends.0.0":                  "3 in User: name",
			"me.friends.*.*":                  "3 in User: name",
			"me.friends.*.title":              "3: name",
		}},
		{"a list of lists", query, map[string]string{
			"matrix": "", "matrix.0": "", "matrix.0.1": "", "matrix.*.*.value": "", "matrix.0.*.at.1": "", "grid.0.1": "", "grid.*.*": "",
			"matrix.value":          "1 in [[Cell!]!]!",
			"matrix.0.value":        "2 in [Cell!]!",
			"matrix.*.value":        "2 in [Cell!]!",
			"matrix.0.1.2":          "3 in Cell!: value at",
			"matrix.*.*.*":          "3 in Cell!: value at",
			"matrix.0.1.at.2.value": "5 in Int!",
			"grid.0.value":          "2 in [Int]",
			"grid.0.1.2":            "3 in Int",
		}},
		{"a plain value", query, map[string]string{
			"me.roles.0": "", "me.role": "",
			"me.name.first":       "2 in String!",
			"me.name.0":           "2 in String!",
			"me.name.*":           "2 in String!",
			"me.id.of.it":         "2 in ID!",
			"me.role.ADMIN":       "2 in Role",
			"me.roles.ADMIN":      "2 in [Role!]!",
			"me.roles.0.ADMIN":    "3 in Role!",
			"me.friends.*.name.0": "4 in String!",
		}},
		{"an alias, and a fragment", query, map[string]string{
			"people.*.label": "", "people.*.marks.0": "", "people.0.owner.name": "", "people.0.owner.id": "", "people.0.owner.tags.*": "",
			"people.label":          "1 in [User!]!",
			"people.*.label.first":  "3 in String!",
			"people.*.marks.first":  "3 in [String]",
			"people.*.tags":         "2: label marks owner",
			"people.0.owner.0.id":   "3 in User: id tags name",
			"people.0.owner.id.0":   "4 in ID!",
			"people.0.owner.tags.a": "4 in [String]",
			"users.0":               "0: me people matrix grid search node nodes meta metas",
		}},
		{"a union", query, map[string]string{
			"search.*.name": "", "search.*.minutes": "", "search.*.cast.*.name": "", "search.0.friends.1.name": "", "search.0.tags.0": "", "search.0.__typename": "",
			"search.name":           "1 in [Found!]",
			"search.0.1":            "2 in Found!: __typename name friends minutes cast tags",
			"search.*.cast.name":    "3 in [User]",
			"search.*.minutes.0":    "3 in Int",
			"search.*.tags.first":   "3 in [String]",
			"search.*.__typename.0": "3 in String!",
			"search.*.id":           "2: __typename name friends minutes cast tags",
		}},
		{"an interface", query, map[string]string{
			"node.id": "", "node.tags.0": "", "node.cast.*.id": "", "node.owner.id": "", "nodes.*.owner.friends.*.id": "",
			"node.0":                   "1 in Node: id tags owner cast",
			"node.id.0":                "2 in ID!",
			"node.tags.first":          "2 in [String]",
			"node.owner.0":             "2 in User: id",
			"node.cast.id":             "2 in [User]",
			"nodes.owner":              "1 in [Node]",
			"nodes.*.owner.friends.id": "4 in [User]",
		}},
		{"a scalar of the schema", query, map[string]string{
			"meta": "", "meta.any": "", "meta.0": "", "meta.*.any.0.thing": "", "metas.0": "", "metas.*.any": "", "metas.0.1.any": "",
			"metas.any": "1 in [JSON!]",
		}},
		{"a mutation", mutation, map[string]string{
			"rename.name": "", "all.*.name": "",
			"rename.0":           "1 in User: name",
			"all.name":           "1 in [User!]",
			"rename.name.length": "2 in String!",
		}},
		{"the data itself", query, map[string]string{
			"0":    "0: me people matrix grid search node nodes meta metas",
			"*.me": "0: me people matrix grid search node nodes meta metas",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			types := typesOf(t, missSchema)
			for target, want := range tt.targets {
				if got := missOf(t, tt.f, target, types); got != want {
					t.Errorf("Miss(%s) = %q, want %q", target, got, want)
				}
			}
		})
	}
}

// TestMissWithoutAFit checks targets in documents that do not fit the types, which have
// a finding of their own: where they do not, only what the document itself says counts.
func TestMissWithoutAFit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, document string
		targets        map[string]string
	}{
		{"a field that its type does not have", "{ me { nick { a } name } }", map[string]string{
			"me.nick.a": "", "me.nick.0.a": "", "me.nick.a.0.b": "",
			"me.nick.b":   "2: a",
			"me.name.a":   "2 in String!",
			"me.nick.*.b": "3: a",
		}},
		{"fields of a plain value", "{ me { name { a } } }", map[string]string{
			"me.name.a": "", "me.name.0.a": "",
			"me.name.b": "2: a",
		}},
		{"an object without its fields", "{ me users }", map[string]string{
			"me.name": "", "me.0": "", "users.0.name": "",
			"users.name": "1 in [User!]!",
		}},
		{"a fragment on a type that there is not", "{ me { ... on Person { names { a } } } }", map[string]string{
			"me.names.a": "", "me.names.0.a": "",
			"me.0": "1 in User: names",
		}},
		{"a response key of an object and of a list", "{ x: me { name } x: users { name } }", map[string]string{
			"x.name": "", "x.0.name": "",
			"x.*.id":   "2: name",
			"x.name.0": "2 in String!",
		}},
		{"a response key of a list, of an object and of a list", "{ x: users { name } x: me { name } x: users { id } }", map[string]string{
			"x.name": "", "x.0.id": "",
		}},
		{"a response key of plain values and of others", "{ node { ... on User { x: name } ... on Film { x: owner { id } } } node { y: id y: meta } }", map[string]string{
			"node.x.id": "", "node.x.0": "", "node.y.any": "",
		}},
		{"an operation that the schema does not have", "mutation { me { name } }", map[string]string{
			"me.0.name": "", "me.name.first": "",
			"me.id": "1: name",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			types := typesOf(t, missSchema)
			if strings.HasPrefix(tt.document, "mutation") {
				delete(types, "Mutation")
			}
			f := fixedOf(t, tt.document)
			for target, want := range tt.targets {
				if got := missOf(t, f, target, types); got != want {
					t.Errorf("Miss(%s) = %q, want %q", target, got, want)
				}
			}
		})
	}
}

// TestMissInExplosiveDocument checks a target in a document whose fragments double 600
// times: every level is walked once, with types and without.
func TestMissInExplosiveDocument(t *testing.T) {
	t.Parallel()
	f := fixedOf(t, strings.ReplaceAll(explosive(600), "y:a", "x:a"))
	for _, types := range []Types{nil, typesOf(t, "type Query { a: T } type T { a: T }")} {
		for last, want := range map[string]string{"a": "", "b": "599: a"} {
			if got := missOf(t, f, strings.Repeat("x.", 599)+last, types); got != want {
				t.Errorf("Miss of 599 levels and %s = %q, want %q", last, got, want)
			}
		}
	}
}

// TestWriteRequest checks the body a fixed operation sends: the canonical
// text, its name and the variables in the order of their names.
func TestWriteRequest(t *testing.T) {
	t.Parallel()
	f := fixedOf(t, "query GetProduct($id: ID!, $n: Int) { product(id: $id, n: $n) { name } }")
	written := func(text string) func(*jsonval.Buffer) { return func(b *jsonval.Buffer) { b.AppendText(text) } }
	tests := []struct {
		name      string
		variables func(*jsonval.Buffer)
		want      string
	}{
		{"variables", written(`{"id":"a\"é","n":3}`), `"variables":{"id":"a\"é","n":3}`},
		{"none given", written(`{}`), `"variables":{}`},
		{"none", nil, `"variables":{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out jsonval.Buffer
			out.AppendByte('x')
			if f.WriteRequest(&out, tt.variables); out.Err() != nil {
				t.Fatalf("WriteRequest: %v", out.Err())
			}
			b := out.Bytes()
			want := `x{"query":"query GetProduct($id:ID!$n:Int){product(id:$id n:$n){name}}","operationName":"GetProduct",` + tt.want + `}`
			if string(b) != want {
				t.Errorf("WriteRequest writes %s, want %s", b, want)
			}
			if _, err := DecodeBody(b[1:], nil); err != nil {
				t.Errorf("the request is none: %v", err)
			}
		})
	}
	var out jsonval.Buffer
	if fixedOf(t, "{a}").WriteRequest(&out, nil); out.Err() != nil || string(out.Bytes()) != `{"query":"query{a}","variables":{}}` {
		t.Errorf("WriteRequest of an anonymous query writes %s, %v", out.Bytes(), out.Err())
	}
	failure := errors.New("no JSON")
	out.Reset(nil, 0)
	if f.WriteRequest(&out, func(b *jsonval.Buffer) { b.Fail(failure) }); !errors.Is(out.Err(), failure) {
		t.Errorf("WriteRequest = %v, want the error of the variables", out.Err())
	}
}

// TestReadResult checks what a fixed operation answers for each result and
// target.
func TestReadResult(t *testing.T) {
	t.Parallel()
	const failed = "has errors, and no value"
	tests := []struct {
		name    string
		body    string
		target  string
		want    string
		partial bool
		refused string
	}{
		{"all of data", `{"data": {"a": 1.50} }`, "", `{"a": 1.50}`, false, ""},
		{"a member", `{"extensions":{},"data":{"a":0,"product":{"id":"1"}}}`, "product", `{"id":"1"}`, false, ""},
		{"a nested member", `{"data":{"a":{"b":{"c":[1,2]}}}}`, "a.b.c", `[1,2]`, false, ""},
		{"a member with a dot in its name", `{"data":{"a.b":1}}`, `a\.b`, `1`, false, ""},
		{"a member of an escaped name", `{"data":{"\u0061":1}}`, "a", `1`, false, ""},
		{"an element", `{"data":{"a":[1,{"b":2}]}}`, "a.1.b", `2`, false, ""},
		{"a member with a number for its name", `{"data":{"0":7}}`, "0", `7`, false, ""},
		{"every element", `{"data":{"a":[{"b":1},{"b":null},{"c":2},null,{"b":[3]}]}}`, "a.*.b", `[1,null,[3]]`, false, ""},
		{"every element as it is", `{"data":{"a":[1, null]}}`, "a.*", `[1,null]`, false, ""},
		{"every element of every element, in one list", `{"data":{"a":[{"b":[1,2]},{"b":null},{"b":[3]}]}}`, "a.*.b.*", `[1,2,3]`, false, ""},
		{"every element of an empty list", `{"data":{"a":[]}}`, "a.*.b", `[]`, false, ""},

		{"null", `{"data":{"a":null}}`, "a", `null`, false, ""},
		{"null above the target", `{"data":{"a":null}}`, "a.b.c", `null`, false, ""},
		{"null where a list is expected", `{"data":{"a":null}}`, "a.*.b", `null`, false, ""},
		{"no member", `{"data":{}}`, "a", `null`, false, ""},
		{"no element", `{"data":{"a":[1]}}`, "a.1", `null`, false, ""},
		{"a member of a list", `{"data":{"a":[1]}}`, "a.b", `null`, false, ""},
		{"a member of a number", `{"data":{"a":1}}`, "a.b", `null`, false, ""},
		{"every element of an object", `{"data":{"a":{"b":1}}}`, "a.*", `null`, false, ""},
		{"no data at all", `{"data":null}`, "", `null`, false, ""},

		{"a value beside errors", `{"errors":[{"message":"x"}],"data":{"a":1,"b":null}}`, "a", `1`, true, ""},
		{"all of data beside errors", `{"data":{"a":null},"errors":[{"message":"x"}]}`, "", `{"a":null}`, true, ""},
		{"an empty list beside errors", `{"data":{"a":[],"b":null},"errors":[{"message":"x"}]}`, "a.*.b", `[]`, true, ""},
		{"null beside errors", `{"data":{"a":null},"errors":[{"message":"x"}]}`, "a", "", false, failed},
		{"null above the target beside errors", `{"data":{"a":null},"errors":[{"message":"x"}]}`, "a.b", "", false, failed},
		{"null where a list is expected beside errors", `{"data":{"a":null},"errors":[{"message":"x"}]}`, "a.*.b", "", false, failed},
		{"nothing beside errors", `{"data":{},"errors":[{"message":"x"}]}`, "a", "", false, failed},
		{"data that is null beside errors", `{"errors":[{"message":"x"}],"data":null}`, "", "", false, failed},
		{"errors alone", `{"errors":[{"message":"x"}]}`, "", "", false, failed},
		{"errors of another type", `{"errors":"x","data":null}`, "", "", false, failed},
		{"an empty list of errors", `{"errors":[ ],"data":{"a":1}}`, "a", `1`, false, ""},
		{"null errors", `{"errors":null,"data":{"a":1}}`, "a", `1`, false, ""},

		{"neither data nor errors", `{"message":"x"}`, "", "", false, "neither data nor errors"},
		{"a list", `[{"data":{}}]`, "", "", false, "neither data nor errors"},
		{"broken JSON", `{"data":{"a":1}`, "a", "", false, "not strict JSON"},
		{"broken JSON after the target", `{"data":{"a":1},"extensions":{"b":1,"b":2}}`, "a", "", false, "not strict JSON"},
		{"text after the result", `{"data":{"a":1}}}`, "a", "", false, "not strict JSON"},
		{"nothing at all", ``, "", "", false, "not strict JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var target jsonval.DotPath
			if tt.target != "" {
				var err error
				if target, err = jsonval.ParseDotPath(tt.target); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ReadResult([]byte(tt.body), target, nil)
			if tt.refused != "" {
				if err == nil {
					t.Fatalf("ReadResult = %s, want a failure", got.Value)
				}
				wantRefusal(t, err, CodeResult, tt.refused)
				return
			}
			if err != nil {
				t.Fatalf("ReadResult: %v", err)
			}
			if string(got.Value) != tt.want || got.Partial != tt.partial {
				t.Errorf("ReadResult = %s, partial %t, want %s, partial %t", got.Value, got.Partial, tt.want, tt.partial)
			}
		})
	}
}

// TestReadResultManyElements checks the memory that a list of short values takes:
// that of their text, and nothing for each of them.
func TestReadResultManyElements(t *testing.T) {
	const n = 1 << 20
	body := []byte(`{"data":{"a":[1` + strings.Repeat(",1", n-1) + `]}}`)
	target, err := jsonval.ParseDotPath("a.*")
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := ReadResult(body, target, nil)
	runtime.ReadMemStats(&after)
	if err != nil || len(got.Value) != 2*n+1 {
		t.Fatalf("ReadResult = %d bytes, %v, want %d", len(got.Value), err, 2*n+1)
	}
	if took := after.TotalAlloc - before.TotalAlloc; took > 8*uint64(len(body)) {
		t.Errorf("ReadResult took %d bytes for an answer of %d", took, len(body))
	}
}
