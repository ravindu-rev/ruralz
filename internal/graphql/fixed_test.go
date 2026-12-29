// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"runtime"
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

// TestUnselected checks which targets name something that a document selects: by the
// alias of a field or its name without one, in fragments too, with a number or "*" for
// the elements of what may be a list, and anything below a field without selections.
// Of any other target it gives the segment that names nothing, and what is there.
func TestUnselected(t *testing.T) {
	t.Parallel()
	f := fixedOf(t, `query Q {
		product { id title: name reviews { body author { id } } }
		found: search { __typename ... on Book { isbn ...Shown } ... on Film { minutes ...Shown } }
		...More
	}
	fragment More on Query { product { price } stock }
	fragment Shown on Item { label { text } }`)
	const root, product, found = "product found stock", "id title reviews price", "__typename isbn label minutes"
	for _, tt := range []struct {
		target string
		at     int // -1 for a target that names something
		keys   string
	}{
		{"product", -1, ""},
		{"product.id", -1, ""},
		{"product.title", -1, ""},
		{"product.price", -1, ""},
		{"product.reviews.body", -1, ""},
		{"product.reviews.0.body", -1, ""},
		{"product.reviews.*.author.id", -1, ""},
		{"product.0.reviews.*.*.body", -1, ""},
		{"product.*", -1, ""},
		{"found.isbn", -1, ""},
		{"found.*.minutes", -1, ""},
		{"found.7.label.text", -1, ""},
		{"found.__typename", -1, ""},
		{"stock", -1, ""},
		{`stock.of\.it.2.*.\*`, -1, ""},
		{"id", 0, root},
		{"search", 0, root},
		{"data.product", 0, root},
		{"*", 0, root},
		{"*.product", 0, root},
		{"0.product", 0, root},
		{"product.name", 1, product},
		{"product.0.name", 2, product},
		{"product.Title", 1, product},
		{"product.99999999999999999999", 1, product},
		{`product.\*`, 1, product},
		{"product.reviews.*.title", 3, "body author"},
		{"product.reviews.*.author.name", 4, "id"},
		{"found.body", 1, found},
		{`found.label\.text`, 1, found},
	} {
		target, err := jsonval.ParseDotPath(tt.target)
		if err != nil {
			t.Fatalf("ParseDotPath(%s): %v", tt.target, err)
		}
		if at, keys := f.Unselected(target); at != tt.at || strings.Join(keys, " ") != tt.keys {
			t.Errorf("Unselected(%s) = %d, %q, want %d, %q", tt.target, at, keys, tt.at, tt.keys)
		}
	}
	if at, keys := f.Unselected(nil); at != -1 || keys != nil {
		t.Errorf("without a target Unselected() = %d, %q, want -1", at, keys)
	}
}

// TestUnselectedInExplosiveDocument checks a target in a document whose fragments double
// 600 times: every level is walked once.
func TestUnselectedInExplosiveDocument(t *testing.T) {
	t.Parallel()
	f := fixedOf(t, strings.ReplaceAll(explosive(600), "y:a", "x:a"))
	for last, want := range map[string]int{"a": -1, "b": 599} {
		target, err := jsonval.ParseDotPath(strings.Repeat("x.", 599) + last)
		if err != nil {
			t.Fatal(err)
		}
		if at, keys := f.Unselected(target); at != want || want >= 0 && strings.Join(keys, " ") != "a" {
			t.Errorf("Unselected of 599 levels and %s = %d, %q, want %d", last, at, keys, want)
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
