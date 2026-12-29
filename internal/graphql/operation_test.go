// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// operationOf returns the operation of a request with the document and
// operationName, which must have one.
func operationOf(t *testing.T, document, name string) *Operation {
	t.Helper()
	o, err := (&Request{Query: document, OperationName: name}).Operation()
	if err != nil {
		t.Fatalf("Operation of %.80q: %v", document, err)
	}
	return o
}

// bodyOf returns the normalized request of o as a body.
func bodyOf(t *testing.T, o *Operation) string {
	t.Helper()
	b, _, err := o.Body(nil)
	if err != nil {
		t.Fatalf("Body: %v", err)
	}
	return string(b)
}

// queryOf returns the normalized request of o as a query string.
func queryOf(t *testing.T, o *Operation) string {
	t.Helper()
	q, _, err := o.QueryString("", nil)
	if err != nil {
		t.Fatalf("QueryString: %v", err)
	}
	return q
}

// TestOperationSelection checks which operation of its document a request
// runs, and the canonical text of that operation: with the fragments it
// uses, each once in the order of its first use, and nothing else.
func TestOperationSelection(t *testing.T) {
	t.Parallel()
	const two = "query A { a ...F } mutation B { b } fragment G on T { g } fragment F on T { f { ...G ...G } } fragment Unused on T { u }"
	tests := []struct {
		name           string
		document, pick string
		typ            syntax.OperationType
		own, text      string
	}{
		{"the only operation", "query A { a }", "", syntax.Query, "A", "query A{a}"},
		{"the only operation by its name", "query A { a }", "A", syntax.Query, "A", "query A{a}"},
		{"an anonymous operation", "{ a, b } # c", "", syntax.Query, "", "query{a b}"},
		{"an anonymous mutation", "mutation { a }", "", syntax.Mutation, "", "mutation{a}"},
		{"a subscription", "subscription S { a }", "S", syntax.Subscription, "S", "subscription S{a}"},
		{"the first of two", two, "A", syntax.Query, "A", "query A{a ...F}fragment F on T{f{...G ...G}}fragment G on T{g}"},
		{"the second of two", two, "B", syntax.Mutation, "B", "mutation B{b}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o := operationOf(t, tt.document, tt.pick)
			if o.Type() != tt.typ || o.Name() != tt.own || o.Text() != tt.text {
				t.Errorf("the operation is %s %q %q, want %s %q %q", o.Type(), o.Name(), o.Text(), tt.typ, tt.own, tt.text)
			}
		})
	}
}

// TestOperationRefusals checks the requests that run nothing, each with the
// place in the document the refusal is about.
func TestOperationRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		r    Request
		text string
		at   syntax.Position
	}{
		{"no document", Request{}, "neither a document nor the hash", syntax.Position{}},
		{"a syntax error", Request{Query: "{\n  a(\n}"}, "", syntax.Position{Line: 3, Column: 1}},
		{"fragments alone", Request{Query: "fragment F on T { a }"}, "no operation", syntax.Position{}},
		{"two operations and no name", Request{Query: "query A { a } query B { b }"}, "names none of them", syntax.Position{}},
		{"a name that no operation has", Request{Query: "query A { a }", OperationName: "a"}, "no operation of the name", syntax.Position{}},
		{"a name for an anonymous operation", Request{Query: "{ a }", OperationName: "A"}, "no operation of the name", syntax.Position{}},
		{"a fragment that is missing", Request{Query: "{\n  a\n  ...F\n}"}, "does not define", syntax.Position{Line: 3, Column: 3}},
		{"a missing fragment in a fragment", Request{Query: "{ ...F }\nfragment F on T { ...G }"}, "does not define", syntax.Position{Line: 2, Column: 19}},
		{"a fragment that spreads itself", Request{Query: "{ ...F }\nfragment F on T { a { ...F } }"}, "spreads itself", syntax.Position{Line: 2, Column: 23}},
		{"a cycle of three fragments", Request{Query: "{ ...F }\nfragment F on T { ...G }\nfragment G on T { ... on T { ...H } }\nfragment H on T { ...F }"}, "spreads itself", syntax.Position{Line: 4, Column: 19}},
		{"a mutation in a GET", Request{Query: "query Q { q } mutation M { m }", OperationName: "M", get: true}, "a GET runs no mutation", syntax.Position{Line: 1, Column: 15}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o, err := tt.r.Operation()
			if err == nil {
				t.Fatalf("Operation() = %q, want a refusal", o.Text())
			}
			wantRefusal(t, err, CodeRefused, tt.text)
			var e *Error
			if errors.As(err, &e); e.Position != tt.at {
				t.Errorf("the refusal is about %v, want %v", e.Position, tt.at)
			}
		})
	}
}

// TestOperationOfAGet checks that a GET runs queries and subscriptions, and
// the query of a document that also has a mutation.
func TestOperationOfAGet(t *testing.T) {
	t.Parallel()
	for _, q := range []string{"query={a}", "query=subscription{a}", "query=mutation+M{m}+query+Q{a}&operationName=Q"} {
		r, err := DecodeQuery(q, nil)
		if err != nil {
			t.Fatalf("DecodeQuery(%q): %v", q, err)
		}
		if _, err := r.Operation(); err != nil {
			t.Errorf("the operation of ?%s: %v", q, err)
		}
	}
	r, err := DecodeQuery("query=mutation{m}", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Operation()
	wantRefusal(t, err, CodeRefused, "a GET runs no mutation")
}

// TestCheckSingle checks which operations a Route answers with one result.
func TestCheckSingle(t *testing.T) {
	t.Parallel()
	const document = "query Q { q }\nmutation M { m }\nsubscription S { s }"
	for _, name := range []string{"Q", "M"} {
		if err := operationOf(t, document, name).CheckSingle(); err != nil {
			t.Errorf("CheckSingle of %s: %v", name, err)
		}
	}
	err := operationOf(t, document, "S").CheckSingle()
	wantRefusal(t, err, CodeRefused, "is a subscription")
	var e *Error
	if errors.As(err, &e); e.Position != (syntax.Position{Line: 3, Column: 1}) {
		t.Errorf("the refusal is about %v, want the subscription", e.Position)
	}
}

// TestCyclesOfUnusedFragments checks that a fragment no operation uses
// refuses nothing: it does not run.
func TestCyclesOfUnusedFragments(t *testing.T) {
	t.Parallel()
	o := operationOf(t, "{ a } fragment F on T { ...F ...Missing }", "")
	if o.Text() != "query{a}" {
		t.Errorf("Text() = %q", o.Text())
	}
}

// TestSize checks what the limits count.
func TestSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		document string
		want     Size
	}{
		{"one field", "{ a }", Size{Depth: 1, Fields: 1}},
		{"nested fields", "{ a { b { c } d } e }", Size{Depth: 3, Fields: 5}},
		{"__typename is a field", "{ a { __typename } }", Size{Depth: 2, Fields: 2}},
		{"aliases, one of the field's own name too", "{ x: a { b: b } c }", Size{Depth: 2, Aliases: 2, Fields: 3}},
		{"an inline fragment adds no level", "{ ... { ... on T { a } } ... @include(if: true) { b { c } } }", Size{Depth: 2, Fields: 3}},
		{"a fragment counts at each spread", "{ ...F a { ...F } } fragment F on T { x: b { c } }", Size{Depth: 3, Aliases: 2, Fields: 5}},
		{"fragments in fragments", "{ ...F ...G } fragment F on T { a { ...G } } fragment G on T { b { x: c } }", Size{Depth: 3, Aliases: 2, Fields: 5}},
		{"a skipped field counts", "{ a @skip(if: true) { b } }", Size{Depth: 2, Fields: 2}},
		{"what is below __schema has no levels", "{ a __schema { types { name } } }", Size{Depth: 1, Fields: 4, Introspection: true}},
		{"__type under an alias, in a fragment", `{ ...F } fragment F on Query { t: __type(name: "A") { name } }`, Size{Depth: 1, Aliases: 1, Fields: 2, Introspection: true}},
		{"aliases below __type", `{ __type(name: "A") { x: name y: fields { z: name } } }`, Size{Depth: 1, Lists: 1, Aliases: 3, Fields: 4, Introspection: true}},
		{"__schema at the level that it lies in", "{ a { b { __schema { types { name } } } } }", Size{Depth: 3, Fields: 5, Introspection: true}},
		{"a fragment below __type and beside it", `{ __type(name: "A") { ...F } a { ...F } } fragment F on T { b { c } }`, Size{Depth: 3, Fields: 6, Introspection: true}},
		{"a field aliased to __type reads no schema", "{ __type: a }", Size{Depth: 1, Aliases: 1, Fields: 1}},
		{"lists of a type in each other", `{ __type(name: "A") { fields { type { interfaces { name } } } possibleTypes { name } } }`, Size{Depth: 1, Lists: 2, Fields: 7, Introspection: true}},
		{"such fields outside introspection", "{ fields { interfaces { possibleTypes { inputFields } } } }", Size{Depth: 4, Fields: 4}},
		{"a fragment with such a field, below __type and outside", `{ __type(name: "A") { fields { ...F } } fields { ...F } } fragment F on T { fields { a } }`, Size{Depth: 3, Lists: 2, Fields: 7, Introspection: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := operationOf(t, tt.document, "").Size; got != tt.want {
				t.Errorf("the size of %s is %+v, want %+v", tt.document, got, tt.want)
			}
		})
	}
}

// TestAppendBody checks the normalized request: what Policies read and the
// Upstream gets.
func TestAppendBody(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, body, want, query string }{
		{
			"a document alone",
			`{"query":"{ a }"}`,
			`{"query":"query{a}"}`,
			"query=query%7Ba%7D",
		},
		{
			"every member, in its order and without spaces",
			`{"extensions": {"a": [1, 2.50]}, "variables": {"y": 1.0, "x": "\u00e9 /"}, "operationName": "Q", "query": "query Q($x: S) { a(x: $x) } query R { b }"}`,
			`{"query":"query Q($x:S){a(x:$x)}","operationName":"Q","variables":{"y":1.0,"x":"é /"},"extensions":{"a":[1,2.50]}}`,
			"query=query+Q%28%24x%3AS%29%7Ba%28x%3A%24x%29%7D&operationName=Q&variables=" + url.QueryEscape(`{"y":1.0,"x":"é /"}`) + "&extensions=" + url.QueryEscape(`{"a":[1,2.50]}`),
		},
		{
			"the operation's own name where the client gives none",
			`{"query":"query Q { a }"}`,
			`{"query":"query Q{a}","operationName":"Q"}`,
			"query=query+Q%7Ba%7D&operationName=Q",
		},
		{
			"persistedQuery goes, and what stands beside it stays",
			`{"query":"{a}","extensions":{"b":1,"persistedQuery":{"version":1,"sha256Hash":"` + hashA + `"},"c":{}}}`,
			`{"query":"query{a}","extensions":{"b":1,"c":{}}}`,
			"query=query%7Ba%7D&extensions=" + url.QueryEscape(`{"b":1,"c":{}}`),
		},
		{
			"extensions with persistedQuery alone go",
			`{"query":"{a}","extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + hashA + `"}}}`,
			`{"query":"query{a}"}`,
			"query=query%7Ba%7D",
		},
		{
			"empty extensions go, empty variables stay",
			`{"query":"{a}","extensions":{ },"variables":{ }}`,
			`{"query":"query{a}","variables":{}}`,
			"query=query%7Ba%7D&variables=%7B%7D",
		},
		{
			"members that no request has go",
			`{"query":"{a}","query_id":"{b}","id":7}`,
			`{"query":"query{a}"}`,
			"query=query%7Ba%7D",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := DecodeBody([]byte(tt.body), nil)
			if err != nil {
				t.Fatalf("DecodeBody: %v", err)
			}
			o, err := r.Operation()
			if err != nil {
				t.Fatalf("Operation: %v", err)
			}
			if got := bodyOf(t, o); got != tt.want {
				t.Errorf("Body = %s, want %s", got, tt.want)
			}
			if q := queryOf(t, o); q != tt.query {
				t.Errorf("QueryString = %s, want %s", q, tt.query)
			}
			if q, _, err := o.QueryString("a=%20&b", nil); err != nil || q != tt.query+"&a=%20&b" {
				t.Errorf("QueryString with parameters beside it = %s, %v", q, err)
			}
			// Another reader of the normalized request reads the same one,
			// from the body and from the query string.
			again, err := DecodeBody([]byte(tt.want), nil)
			if err != nil {
				t.Fatalf("DecodeBody of the normalized request: %v", err)
			}
			fromQuery, err := DecodeQuery(tt.query, nil)
			if err != nil {
				t.Fatalf("DecodeQuery of the normalized request: %v", err)
			}
			for _, r := range []*Request{again, fromQuery} {
				o, err := r.Operation()
				if err != nil {
					t.Fatalf("the operation of the normalized request: %v", err)
				}
				if b := bodyOf(t, o); b != tt.want {
					t.Errorf("the normalized request normalizes to %s, want %s", b, tt.want)
				}
			}
		})
	}
}

// TestDetach checks that an operation lets go of the body that it was read from: it has
// no variables and no extensions any more, nor has its request, and is itself as it was.
func TestDetach(t *testing.T) {
	t.Parallel()
	r, err := DecodeBody([]byte(`{"query":"query Q { a }","variables":{"x":1},"extensions":{"y":2}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	o, err := r.Operation()
	if err != nil {
		t.Fatal(err)
	}
	o.Detach()
	if o.Variables() != nil || r.Variables != nil || r.Extensions != nil {
		t.Errorf("the variables are %q and %q, the extensions %q", o.Variables(), r.Variables, r.Extensions)
	}
	if got, want := bodyOf(t, o), `{"query":"query Q{a}","operationName":"Q"}`; got != want {
		t.Errorf("Body = %s, want %s", got, want)
	}
}

// TestNormalizedRequestInProportion holds the requests whose normalized form
// is longest for what the client sent: characters that a block string holds
// as they are and that a string on one line escapes, once for the document
// and again for the JSON string or the URL around it, a name that
// operationName repeats, and numbers that get a point.
func TestNormalizedRequestInProportion(t *testing.T) {
	t.Parallel()
	const many = 5000
	for name, document := range map[string]string{
		"quotes":          `{a(b:"""` + strings.Repeat(`x"`, many) + `x""")}`,
		"backslashes":     `{a(b:"""` + strings.Repeat(`\`, many) + `x""")}`,
		"lines":           `{a(b:"""` + strings.Repeat("x\n", many) + `x""")}`,
		"tabs":            `{a(b:"""` + strings.Repeat("x\t", many) + `x""")}`,
		"escapes":         `{a(b:"` + strings.Repeat(`\u{1}`, many) + `")}`,
		"letters":         `{a(b:"` + strings.Repeat("é", many) + `")}`,
		"wide characters": `{a(b:"` + strings.Repeat("\U0001F600\u2028", many) + `")}`,
		"a long name":     `query ` + strings.Repeat("Q", many) + `{a}`,
		"exponents":       `{a(b:[` + strings.Repeat("1e1 ", many) + `])}`,
		"short names":     `{` + strings.Repeat("a ", many) + `}`,
		"spreads":         `{` + strings.Repeat("...F", many) + `}fragment F on T{a}`,
		"nothing":         `{a}`,
	} {
		body := `{"query":` + string(appendJSON(nil, document)) + `}`
		r, err := DecodeBody([]byte(body), nil)
		if err != nil {
			t.Fatalf("%s: DecodeBody: %v", name, err)
		}
		o, err := r.Operation()
		if err != nil {
			t.Fatalf("%s: Operation: %v", name, err)
		}
		if got, most := len(bodyOf(t, o)), 2*len(body)+64; got > most {
			t.Errorf("%s: Body writes %d bytes for a body of %d, want at most %d", name, got, len(body), most)
		}
		// The shortest query string leaves everything as it is that has no
		// meaning in one.
		query := "query=" + strings.NewReplacer("%", "%25", "+", "%2B", "&", "%26", "#", "%23", ";", "%3B", "\n", "%0A", "\t", "%09").Replace(document)
		if r, err = DecodeQuery(query, nil); err != nil {
			t.Fatalf("%s: DecodeQuery: %v", name, err)
		}
		if o, err = r.Operation(); err != nil {
			t.Fatalf("%s: Operation of the query string: %v", name, err)
		}
		if got, most := len(queryOf(t, o)), 6*len(query)+64; got > most {
			t.Errorf("%s: QueryString writes %d bytes for a query string of %d, want at most %d", name, got, len(query), most)
		}
	}
}

// TestDocumentTokens checks the token limit of a request's document at its
// edge.
func TestDocumentTokens(t *testing.T) {
	t.Parallel()
	document := func(tokens int) string { return "{" + strings.Repeat("a ", tokens-2) + "}" }
	operationOf(t, document(MaxTokens), "")
	_, err := (&Request{Query: document(MaxTokens + 1)}).Operation()
	wantRefusal(t, err, CodeRefused, "more than 15000 tokens")
}
