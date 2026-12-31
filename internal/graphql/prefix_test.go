// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// both are the Needs of Routes that compare the type and the name.
var both = Needs{Type: true, Name: true}

// hashOf returns the member extensions that names document by its hash.
func hashOf(document string) string {
	return `"extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + Hash(document) + `"}}`
}

// TestSelectBody checks what match.graphql sees of a whole body, and of the
// beginning of one that ends where the test cuts it with "|".
func TestSelectBody(t *testing.T) {
	t.Parallel()
	const known, two = "query Known{a}", "query A{a}mutation B{b}"
	docs := cacheOf(t, known, two)
	query := func(name string) Selector { return Selector{Type: syntax.Query, Name: name} }
	mutation := func(name string) Selector { return Selector{Type: syntax.Mutation, Name: name} }
	name, typ := Needs{Name: true}, Needs{Type: true}
	tests := []struct {
		name  string
		body  string
		needs Needs
		want  Selector
		code  string // a refusal instead
		text  string
	}{
		{"whole: a named query", `{"query":"query Q{a}"}`, both, query("Q"), "", ""},
		{"whole: an anonymous query", `{"query":"{a}"}`, both, query(""), "", ""},
		{"whole: the operation operationName names", `{"query":"` + two + `","operationName":"B"}`, both, mutation("B"), "", ""},
		{"whole: a subscription", `{"query":"subscription S{a}"}`, both, Selector{Type: syntax.Subscription, Name: "S"}, "", ""},
		{"whole: a known hash", `{` + hashOf(known) + `}`, both, query("Known"), "", ""},
		{"whole: a known hash of two operations with a name", `{` + hashOf(two) + `,"operationName":"B"}`, both, mutation("B"), "", ""},
		{"whole: a known hash of two operations without one", `{` + hashOf(two) + `}`, both, Selector{}, CodeRefused, "names none of them"},
		{"whole: an unknown hash", `{` + hashOf("{b}") + `}`, both, Selector{}, CodeQueryNotFound, "PersistedQueryNotFound"},
		{"whole: a document with the hash of another", `{"query":"{b}",` + hashOf(known) + `}`, both, Selector{}, CodeRefused, "names by its hash"},
		{"whole: neither document nor hash", `{"variables":{}}`, both, Selector{}, CodeRefused, "neither a document nor the hash"},
		{"whole: no operation of the name", `{"query":"{a}","operationName":"Q"}`, both, Selector{}, CodeRefused, "no operation of the name"},
		{"whole: a syntax error", `{"query":"{a"}`, both, Selector{}, CodeRefused, "expected"},
		{"whole: broken JSON", `{"query":"{a}"`, both, Selector{}, CodeNotJSON, "strict JSON"},
		{"whole: a batch", `[{"query":"{a}"}]`, both, Selector{}, CodeRefused, "one operation"},

		{"the name alone needs no document", `{"operationName":"Q","variables":{"x":|`, name, Selector{Name: "Q"}, "", ""},
		{"the name alone with a document that is none", `{"operationName":"Q","query":"?"}`, name, Selector{Name: "Q"}, "", ""},
		{"no name means the operation's own", `{"operationName":null,"query":"query Q{a}","variables":{|`, name, query("Q"), "", ""},
		{"no name and no document yet", `{"operationName":null,"variables":{|`, name, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"nothing compared, nothing read", `{"variables":|`, Needs{}, Selector{}, "", ""},
		{"the type with the name still to come", `{"query":"{a}","variables":|`, typ, query(""), "", ""},

		{"a whole document of one operation", `{"query":"query Q{a}","variables":{"x":|`, both, query("Q"), "", ""},
		{"a whole document of two and a name", `{"operationName":"B","query":"` + two + `",|`, both, mutation("B"), "", ""},
		{"a whole document of two and no name yet", `{"query":"` + two + `",|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"a whole document of two and no name at all", `{"operationName":null,"query":"` + two + `",|`, both, Selector{}, CodeRefused, "names none of them"},
		{"a whole document without the name", `{"operationName":"C","query":"` + two + `",|`, both, Selector{}, CodeRefused, "no operation of the name"},
		{"the operation in a cut document", `{"operationName":"Q","query":"query Q{a b|`, both, query("Q"), "", ""},
		{"the second operation in a cut document", `{"operationName":"B","query":"query A{a}mutation B {|`, both, mutation("B"), "", ""},
		{"an operation after a fragment in a cut document", `{"operationName":"Q","query":"fragment F on T{a}query Q{a|`, both, query("Q"), "", ""},
		{"the operation still to come", `{"operationName":"B","query":"query A{a}|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"a name that the cut may have shortened", `{"operationName":"Q","query":"query Q|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"an anonymous query in a cut document", `{"query":"{a|`, both, query(""), "", ""},
		{"an anonymous mutation in a cut document", `{"query":"mutation($x:Int){a|`, both, mutation(""), "", ""},
		{"a named operation of a cut document without a name yet", `{"query":"query Q{a|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"a named operation of a cut document without a name at all", `{"operationName":null,"query":"query Q{a|`, both, query("Q"), "", ""},
		{"a cut document that is none", `{"operationName":"Q","query":"query Q{a} }?|`, both, Selector{}, CodeRefused, "starts no token"},
		{"a name that is cut", `{"operationName":"Q|`, name, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"nothing yet", `|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},

		{"a known hash, a document may follow", `{` + hashOf(known) + `,"variables":{|`, both, query("Known"), "", ""},
		{"a known hash in cut extensions", strings.TrimSuffix(`{`+hashOf(known), `}`) + `,"x":|`, both, query("Known"), "", ""},
		{"an unknown hash, a document may follow", `{` + hashOf("{b}") + `,"variables":{|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"an unknown hash and no document", `{"query":null,` + hashOf("{b}") + `,"variables":{|`, both, Selector{}, CodeQueryNotFound, "PersistedQueryNotFound"},
		{"a known hash of two operations, a name may follow", `{` + hashOf(two) + `,|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"no document, a hash may follow", `{"query":"","variables":|`, both, Selector{}, CodeBeyondPrefix, "64 KiB"},
		{"no document and no hash", `{"query":"","extensions":{},"variables":|`, both, Selector{}, CodeRefused, "neither a document nor the hash"},

		{"a whole object, more may follow it", `{"query":"query Q{a}"} |`, both, query("Q"), "", ""},
		{"a whole object with text after it", `{"query":"query Q{a}"} x|`, both, Selector{}, CodeNotJSON, "strict JSON"},
		{"broken JSON before the cut", `{"query":"query Q{a}",}|`, both, Selector{}, CodeNotJSON, "strict JSON"},
		{"a wrong member before the cut", `{"query":"query Q{a}","variables":[],|`, both, Selector{}, CodeRefused, "variables"},
		{"a member twice before the cut", `{"query":"{a}","query":"{b}",|`, both, Selector{}, CodeNotJSON, "duplicate"},
		{"a batch, cut", `[{"query":"{a}|`, both, Selector{}, CodeRefused, "one operation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body, _, cut := strings.Cut(tt.body, "|")
			got, err := SelectBody(t.Context(), []byte(body), !cut, tt.needs, docs, nil)
			if tt.code != "" {
				if err == nil {
					t.Fatalf("SelectBody = %+v, want %s", got, tt.code)
				}
				wantRefusal(t, err, tt.code, tt.text)
				return
			}
			if err != nil {
				t.Fatalf("SelectBody: %v", err)
			}
			if got != tt.want {
				t.Errorf("SelectBody = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestCheckWhole checks the requests that go on as they came: what follows the
// beginning of a body never makes it another request than SelectBody saw, and what
// SelectQuery did not look at is looked at here. What that takes is reserved, and
// given back.
func TestCheckWhole(t *testing.T) {
	t.Parallel()
	seen := `{"operationName":"Seen","query":"query Seen{a}query Other{b}","variables":{"x":"` + strings.Repeat("x", PrefixBytes) + `"}`
	body := func(s string) func(m Memory) error {
		return func(m Memory) error { return CheckBody([]byte(s), m) }
	}
	query := func(s string) func(m Memory) error { return func(m Memory) error { return CheckQuery(s, m) } }
	tests := []struct {
		name  string
		check func(m Memory) error
		code  string // empty for a request that passes
		text  string
	}{
		{"a POST", body(seen + `}`), "", ""},
		{"a GET", query("query={a}&tenant=1"), "", ""},
		{"a hash alone", body(`{` + hashOf("{a}") + `}`), "", ""},
		{"a hash alone in a GET", query("extensions=" + url.QueryEscape(`{"persistedQuery":{"version":1,"sha256Hash":"`+Hash("{a}")+`"}}`)), "", ""},
		{"a second operationName", body(seen + `,"operationName":"Other"}`), CodeNotJSON, "duplicate"},
		{"a second operationName in other letters", body(seen + `,"operationname":"Other"}`), CodeRefused, "in other letters"},
		{"a second object", body(seen + `}{}`), CodeNotJSON, "strict JSON"},
		{"a document that is not GraphQL to its end", body(`{"query":"query Seen{a} ?"}`), CodeRefused, "starts no token"},
		{"a document that is not GraphQL to its end in a GET", query("query=query Seen{a} ?"), CodeRefused, "starts no token"},
		{"a document with the hash of another", body(`{"query":"query Seen{a}",` + hashOf("{b}") + `}`), CodeRefused, "names by its hash"},
		{"nothing to run", body(`{}`), CodeRefused, "neither a document nor the hash"},
		{"nothing to run in a GET", query("tenant=1"), CodeRefused, "neither a document nor the hash"},
		{"an operationName that the document does not have", body(`{"operationName":"Other","query":"query Seen{a}"}`), CodeRefused, "operationName"},
		{"a mutation in a GET", query("query=mutation{a}"), CodeRefused, "runs no mutation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := &allocs.Ledger{Refusal: errNoRoom}
			err := tt.check(l)
			if l.Calls == 0 && tt.code == "" || l.Reserved != 0 {
				t.Errorf("%d bytes stay reserved after %d reservations", l.Reserved, l.Calls)
			}
			for after := 1; after < l.Calls; after++ {
				m := &allocs.Ledger{After: after, Refusal: errNoRoom}
				if err := tt.check(m); err != errNoRoom || m.Reserved != 0 { //nolint:errorlint // the error of the memory itself, not one that wraps it
					t.Fatalf("with room for %d of %d reservations: %v, %d reserved", after, l.Calls, err, m.Reserved)
				}
			}
			switch {
			case tt.code == "" && err != nil:
				t.Errorf("the check fails: %v", err)
			case tt.code != "" && err == nil:
				t.Errorf("the check passes the request, want %s", tt.code)
			case tt.code != "":
				wantRefusal(t, err, tt.code, tt.text)
			}
		})
	}
}

// TestSelectBodyWithoutTheStore checks that a store that fails is a hash it
// does not know: the client sends the document.
func TestSelectBodyWithoutTheStore(t *testing.T) {
	t.Parallel()
	down := errors.New("no connection")
	_, err := SelectBody(t.Context(), []byte(`{`+hashOf("{a}")+`}`), true, both, failingStore{down}, nil)
	wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
	if !errors.Is(err, down) {
		t.Errorf("the error %v does not lead to the store's", err)
	}
	_, err = SelectBody(t.Context(), []byte(`{`+hashOf("{a}")+`}`), true, both, nil, nil)
	wantRefusal(t, err, CodeQueryNotFound, "PersistedQueryNotFound")
}

// TestSelectQuery checks what match.graphql sees of a GET.
func TestSelectQuery(t *testing.T) {
	t.Parallel()
	docs := cacheOf(t, "query Known{a}")
	extensions := "extensions=%7B%22persistedQuery%22%3A%7B%22version%22%3A1%2C%22sha256Hash%22%3A%22"
	tests := []struct {
		name  string
		query string
		needs Needs
		want  Selector
		code  string
		text  string
	}{
		{"a query", "query=query+Q{a}", both, Selector{Type: syntax.Query, Name: "Q"}, "", ""},
		{"a query of two", "query=query+Q{a}mutation+M{b}&operationName=Q", both, Selector{Type: syntax.Query, Name: "Q"}, "", ""},
		{"a known hash", extensions + Hash("query Known{a}") + "%22%7D%7D", both, Selector{Type: syntax.Query, Name: "Known"}, "", ""},
		{"an unknown hash", extensions + hashA + "%22%7D%7D", both, Selector{}, CodeQueryNotFound, "PersistedQueryNotFound"},
		{"a mutation", "query=mutation{a}", both, Selector{}, CodeRefused, "a GET runs no mutation"},
		{"a name without a document", "operationName=Q", both, Selector{}, CodeRefused, "neither a document nor the hash"},
		{"a name and an empty document", "query=&operationName=Q", both, Selector{}, CodeRefused, "neither a document nor the hash"},
		{"variables alone", "variables=null", both, Selector{}, CodeRefused, "neither a document nor the hash"},
		{"extensions without a hash", "extensions=%7B%7D", both, Selector{}, CodeRefused, "neither a document nor the hash"},
		{"a parameter twice", "query={a}&query={a}", both, Selector{}, CodeRefused, "twice"},
		{"an empty parameter twice", "query=&query=", both, Selector{}, CodeRefused, "twice"},
		{"a part in another spelling", "Query=", both, Selector{}, CodeRefused, "another spelling"},
		{"a semicolon", "tenant=1;query={a}", both, Selector{}, CodeRefused, "semicolon"},
		{"a broken escape", "tenant=%zz", both, Selector{}, CodeRefused, "not valid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := SelectQuery(t.Context(), tt.query, tt.needs, docs, nil)
			if tt.code != "" {
				if err == nil {
					t.Fatalf("SelectQuery = %+v, want %s", got, tt.code)
				}
				wantRefusal(t, err, tt.code, tt.text)
				return
			}
			if err != nil {
				t.Fatalf("SelectQuery: %v", err)
			}
			if got != tt.want {
				t.Errorf("SelectQuery = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestSelectQueryWithoutOperation: a GET whose query string has no part of a GraphQL
// request carries no operation, whatever the Routes compare, and an empty part is none.
func TestSelectQueryWithoutOperation(t *testing.T) {
	t.Parallel()
	for _, query := range []string{"", "tenant=1&page=2", "query", "query=", "query=&operationName=&variables=&extensions=", "&&", "query_id=7&x[query]=a"} {
		for _, needs := range []Needs{{}, {Type: true}, {Name: true}, both} {
			l := &allocs.Ledger{Refusal: errNoRoom}
			got, err := SelectQuery(t.Context(), query, needs, nil, l)
			if !errors.Is(err, ErrNoOperation) || refusedBy(err) || got != (Selector{}) || l.Reserved != 0 {
				t.Errorf("SelectQuery(%q) for %+v = %+v, %v with %d bytes reserved, want ErrNoOperation and none", query, needs, got, err, l.Reserved)
			}
		}
	}
	// One that has a part carries one, also where a Route compares nothing of it.
	if got, err := SelectQuery(t.Context(), "operationName=Q", Needs{}, nil, nil); err != nil || got.Name != "Q" {
		t.Errorf("SelectQuery of an operationName = %+v, %v, want the operation Q", got, err)
	}
}

// fullSelector reads a whole body the long way, as the Route's checks do,
// and returns what match.graphql compares.
func fullSelector(ctx context.Context, body []byte, docs Store) (Selector, error) {
	r, err := DecodeBody(body, nil)
	if err != nil {
		return Selector{}, err
	}
	a, err := Admit(ctx, r, docs)
	if err != nil {
		return Selector{}, err
	}
	return Selector{Type: a.Operation().Type(), Name: a.Operation().Name()}, nil
}

// checkPrefix fails the test when the answer for the first n bytes of body
// is neither the one for the whole body nor that more is needed, although
// the whole body is a request that runs.
func checkPrefix(t *testing.T, body []byte, n int, needs Needs, docs Store) {
	t.Helper()
	full, err := fullSelector(t.Context(), body, docs)
	if err != nil {
		return
	}
	got, err := SelectBody(t.Context(), body[:n], n == len(body), needs, docs, nil)
	var e *Error
	if errors.As(err, &e) && e.Code == CodeBeyondPrefix && n < len(body) {
		return
	}
	if err != nil {
		t.Fatalf("the first %d bytes of %q are refused, and the whole runs: %v", n, body, err)
	}
	if needs.Type && got.Type != full.Type || needs.Name && got.Name != full.Name {
		t.Fatalf("the first %d bytes of %q give %+v, and the whole gives %+v", n, body, got, full)
	}
}

// prefixSeeds are bodies whose members, strings and documents meet every
// decision of the reader at some split.
func prefixSeeds() []string {
	const known = "query Known{a}"
	return []string{
		`{"query":"{a}"}`,
		`{"operationName":"Q","variables":{"a":[1,2,{"b":null}]},"query":"query Q($a:[Int]={x:1}){a(b:\"}{\")@c(d:$a){e}}"}`,
		`{"query":"query A{a}mutation B{b}fragment F on T{f}","operationName":"B","extensions":{}}`,
		`{"query":"query \u0041{a # } é 😀\n}\n mutation \n B { b }","operationName":"\u0042"}`,
		`{"query":"\ud83d\ude00"}`,
		`{"query":"{a(b:\"\ud83d\ude00\"\u002c c: \"\"\"x\\\"\"\"y\"\"\")}","variables":{"\ud83d\ude00":"\\"}}`,
		`{` + hashOf(known) + `,"variables":{}}`,
		`{` + hashOf(known) + `,"query":"` + known + `"}`,
		`{` + hashOf(known) + `,"query":"{b}"}`,
		`{` + hashOf("{a}") + `,"query":"{a}","operationName":null}`,
		`{"query":null,` + hashOf(known) + `,"operationName":"Known"}`,
		"{\"query\":\"subscription S{a#é\xf0\x9f\x98\x80\\r}\\n}\"}  ",
		`{"operationName":"","query":"query Q{a}query R{b}"}`,
		`[{"query":"{a}"}]`,
		`{"query":"{a}","variables":{"x":1,"x":2}}`,
	}
}

// TestSelectBodyAtEverySplit cuts each seed after each of its bytes, inside
// characters and escapes too, and compares the answer with that of the whole
// body.
func TestSelectBodyAtEverySplit(t *testing.T) {
	t.Parallel()
	docs := cacheOf(t, "query Known{a}")
	for _, body := range prefixSeeds() {
		for n := range len(body) + 1 {
			for _, needs := range []Needs{both, {Name: true}, {Type: true}} {
				checkPrefix(t, []byte(body), n, needs, docs)
			}
		}
	}
}

// FuzzSelectBody checks the property of the prefix reader: whatever a body
// is and wherever it is cut, the answer for its beginning is the answer of
// the full parser for the whole or that more is needed, and the reader ends.
func FuzzSelectBody(f *testing.F) {
	for i, body := range prefixSeeds() {
		f.Add([]byte(body), uint(i*7), true, i%2 == 0)
	}
	f.Fuzz(func(t *testing.T, body []byte, split uint, typ, name bool) {
		if len(body) > PrefixBytes {
			return
		}
		docs := NewCache(CacheBytes)
		_ = docs.Register(t.Context(), Hash("query Known{a}"), "query Known{a}")
		n := int(split % uint(len(body)+1))
		checkPrefix(t, body, n, Needs{Type: typ, Name: name}, docs)
	})
}
