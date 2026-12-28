// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// hashA is the hash of the document "{a}".
var hashA = Hash("{a}")

// wantRefusal fails the test unless err is an *Error with code whose message
// contains text.
func wantRefusal(t *testing.T, err error, code, text string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error = %v, want an *Error with %s", err, code)
	}
	if e.Code != code || !strings.Contains(e.Message, text) {
		t.Fatalf("error = %v, want %s and a message with %q", e, code, text)
	}
}

// TestDecodeBody checks what a JSON body says, member by member.
func TestDecodeBody(t *testing.T) {
	t.Parallel()
	hash := `{"persistedQuery":{"version":1,"sha256Hash":"` + hashA + `"}}`
	tests := []struct {
		name string
		body string
		want Request
	}{
		{"a document alone", `{"query":"{a}"}`, Request{Query: "{a}"}},
		{
			"every member, in any order, with spaces",
			` { "variables" : { "x" : [1, 2] } , "operationName" : "Q" , "extensions" : { "a" : 1 } , "query" : "query Q{a}" } `,
			Request{Query: "query Q{a}", OperationName: "Q", Variables: []byte(`{ "x" : [1, 2] }`), Extensions: []byte(`{ "a" : 1 }`)},
		},
		{"null members are absent ones", `{"query":"{a}","operationName":null,"variables":null,"extensions":null}`, Request{Query: "{a}"}},
		{"escapes are decoded", `{"query":"{a}\n# é 😀"}`, Request{Query: "{a}\n# é 😀"}},
		{"members that no request has are skipped", `{"id":[{"query":"x"}],"query":"{a}","query_id":"{b}"}`, Request{Query: "{a}"}},
		{"a hash alone", `{"extensions":` + hash + `}`, Request{Extensions: []byte(hash), Hash: hashA}},
		{"a hash with its document", `{"query":"{a}","extensions":` + hash + `}`, Request{Query: "{a}", Extensions: []byte(hash), Hash: hashA}},
		{"a null persistedQuery is none", `{"query":"{a}","extensions":{"persistedQuery":null}}`, Request{Query: "{a}", Extensions: []byte(`{"persistedQuery":null}`)}},
		{
			"a persistedQuery with members of its own",
			`{"extensions":{"persistedQuery":{"sha256Hash":"` + hashA + `","more":{"version":2},"version":1}}}`,
			Request{Extensions: []byte(`{"persistedQuery":{"sha256Hash":"` + hashA + `","more":{"version":2},"version":1}}`), Hash: hashA},
		},
		{"an empty object says nothing", `{}`, Request{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := DecodeBody([]byte(tt.body), nil)
			if err != nil {
				t.Fatalf("DecodeBody: %v", err)
			}
			wantRequest(t, r, &tt.want)
		})
	}
}

// wantRequest compares what clients see of two requests.
func wantRequest(t *testing.T, got, want *Request) {
	t.Helper()
	if got.Query != want.Query || got.OperationName != want.OperationName || got.Hash != want.Hash ||
		string(got.Variables) != string(want.Variables) || string(got.Extensions) != string(want.Extensions) {
		t.Errorf("request = %+v (variables %s, extensions %s), want %+v (variables %s, extensions %s)",
			got, got.Variables, got.Extensions, want, want.Variables, want.Extensions)
	}
}

// TestDecodeBodyRefusals checks each body that is no request: RZ-RT-028 for
// one that is not strict JSON, wherever it breaks and whatever else is wrong
// with it, and RZ-RT-033 for JSON that is no GraphQL request.
func TestDecodeBodyRefusals(t *testing.T) {
	t.Parallel()
	persisted := func(v string) string { return `{"extensions":{"persistedQuery":` + v + `}}` }
	tests := []struct {
		name string
		body string
		code string
		text string
	}{
		{"nothing", ``, CodeNotJSON, "strict JSON"},
		{"a cut object", `{"query":"{a}"`, CodeNotJSON, "strict JSON"},
		{"text after the object", `{"query":"{a}"} x`, CodeNotJSON, "strict JSON"},
		{"two objects", `{"query":"{a}"}{}`, CodeNotJSON, "strict JSON"},
		{"a member twice", `{"query":"{a}","query":"{b}"}`, CodeNotJSON, "duplicate"},
		{"a variable twice", `{"query":"{a}","variables":{"x":1,"x":2}}`, CodeNotJSON, "duplicate"},
		{"invalid UTF-8", "{\"query\":\"\xff\"}", CodeNotJSON, "UTF-8"},
		{"a lone surrogate", `{"query":"\ud800"}`, CodeNotJSON, "surrogate"},
		{"65 levels", `{"variables":{"x":` + strings.Repeat("[", 63) + strings.Repeat("]", 63) + `}}`, CodeNotJSON, "nest"},
		{"a wrong member before broken JSON", `{"query":1,"variables":{`, CodeNotJSON, "strict JSON"},
		{"a list, which is a batch", `[{"query":"{a}"}]`, CodeRefused, "one operation"},
		{"a string", `"{a}"`, CodeRefused, "no JSON object"},
		{"a query of another type", `{"query":["{a}"]}`, CodeRefused, "query is no string"},
		{"an operationName of another type", `{"query":"{a}","operationName":1}`, CodeRefused, "operationName is no string"},
		{"variables of another type", `{"query":"{a}","variables":"{}"}`, CodeRefused, "variables is no JSON object"},
		{"extensions of another type", `{"query":"{a}","extensions":[1]}`, CodeRefused, "extensions is no JSON object"},
		{"a persistedQuery of another type", persisted(`"x"`), CodeRefused, "persistedQuery"},
		{"a persistedQuery without a version", persisted(`{"sha256Hash":"` + hashA + `"}`), CodeRefused, "persistedQuery"},
		{"a persistedQuery of another version", persisted(`{"version":2,"sha256Hash":"` + hashA + `"}`), CodeRefused, "version 1"},
		{"a persistedQuery without a hash", persisted(`{"version":1}`), CodeRefused, "sha256Hash"},
		{"a hash in capitals", persisted(`{"version":1,"sha256Hash":"` + strings.ToUpper(hashA) + `"}`), CodeRefused, "lower-case"},
		{"a hash of 63 digits", persisted(`{"version":1,"sha256Hash":"` + hashA[1:] + `"}`), CodeRefused, "64"},
		{"a hash of another type", persisted(`{"version":1,"sha256Hash":{"a":1}}`), CodeRefused, "sha256Hash"},
		{"a query in capitals beside one", `{"query":"{a}","QUERY":"{b}"}`, CodeRefused, "in other letters"},
		{"a query in capitals before one", `{"Query":{"x":[1]},"query":"{a}"}`, CodeRefused, "in other letters"},
		{"an operationName in small letters", `{"query":"{a}","operationname":"B"}`, CodeRefused, "in other letters"},
		{"variables with a long s", `{"query":"{a}","variable\u017f":{}}`, CodeRefused, "in other letters"},
		{"extensions in capitals", `{"query":"{a}","Extensions":null}`, CodeRefused, "in other letters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := DecodeBody([]byte(tt.body), nil)
			if err == nil {
				t.Fatalf("DecodeBody = %+v, want a refusal", r)
			}
			wantRefusal(t, err, tt.code, tt.text)
		})
	}
}

// TestDecodeQuery checks the parameters of a GET, each as its member of a
// body says it.
func TestDecodeQuery(t *testing.T) {
	t.Parallel()
	hash := `{"persistedQuery":{"version":1,"sha256Hash":"` + hashA + `"}}`
	tests := []struct {
		name  string
		query string
		want  Request
	}{
		{"nothing", "", Request{}},
		{"a document", "query=" + url.QueryEscape("query Q { a(x: \"+&\") }"), Request{Query: `query Q { a(x: "+&") }`}},
		{"a plus sign is a space", "query=query+Q{a}", Request{Query: "query Q{a}"}},
		{"every parameter", "variables=%7B%22x%22%3A1%7D&operationName=Q&extensions=" + url.QueryEscape(hash) + "&query={a}", Request{Query: "{a}", OperationName: "Q", Variables: []byte(`{"x":1}`), Extensions: []byte(hash), Hash: hashA}},
		{"empty parameters are absent ones", "query=&operationName=&variables=&extensions", Request{}},
		{"null variables and extensions", "query={a}&variables=null&extensions=null", Request{Query: "{a}"}},
		{"other parameters are skipped", "a=1&query={a}&&b&a=2", Request{Query: "{a}"}},
		{"an escaped semicolon is a character of the document", "query={a(x:\"1%3B2\")}", Request{Query: `{a(x:"1;2")}`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := DecodeQuery(tt.query, nil)
			if err != nil {
				t.Fatalf("DecodeQuery(%q): %v", tt.query, err)
			}
			wantRequest(t, r, &tt.want)
		})
	}
}

// TestDecodeQueryRefusals checks the query strings that say no request, or
// two.
func TestDecodeQueryRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, query, text string }{
		{"a parameter twice", "query={a}&query={b}", "twice"},
		{"a parameter twice, spelled otherwise", "query={a}&%71uery={b}", "twice"},
		{"an empty parameter beside one", "query=&query={b}", "twice"},
		{"a parameter twice with one value", "query={a}&query={a}", "twice"},
		{"an invalid escape", "query={a}%zz", "not valid"},
		{"an invalid escape in a parameter of another name", "query={a}&x=%", "not valid"},
		{"an invalid escape in a name", "query={a}&%z=1", "not valid"},
		{"invalid UTF-8", "query=%ff", "not valid"},
		{"variables that are no JSON", "query={a}&variables={x:1}", "the parameter variables is not strict JSON"},
		{"variables with text after them", "query={a}&variables={}{}", "the parameter variables is not strict JSON"},
		{"variables of another type", "query={a}&variables=[]", "variables is no JSON object"},
		{"extensions that are no JSON", "query={a}&extensions={", "the parameter extensions is not strict JSON"},
		{"a persistedQuery that is none", "extensions=" + url.QueryEscape(`{"persistedQuery":{}}`), "persistedQuery"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := DecodeQuery(tt.query, nil)
			if err == nil {
				t.Fatalf("DecodeQuery(%q) = %+v, want a refusal", tt.query, r)
			}
			wantRefusal(t, err, CodeRefused, tt.text)
		})
	}
}

// typed returns the header section of a message with one Content-Type, or without
// one for an empty contentType.
func typed(contentType string) http.Header {
	if contentType == "" {
		return http.Header{}
	}
	return http.Header{"Content-Type": {contentType}}
}

// TestRead checks which HTTP requests carry a GraphQL request, and that one
// names its parts in one place only.
func TestRead(t *testing.T) {
	t.Parallel()
	const body = `{"query":"{a}"}`
	tests := []struct {
		name                          string
		method, contentType, rawQuery string
		body                          string
		want                          string // the document, or a text of the refusal's message
		refused                       bool
	}{
		{"a GET", http.MethodGet, "", "query={b}", "", "{b}", false},
		{"a GET with a body too", http.MethodGet, "application/json", "query={b}", body, "has a body too", true},
		{"a POST of application/json", http.MethodPost, "application/json; charset=utf-8", "", body, "{a}", false},
		{"a POST of another JSON media type", http.MethodPost, "application/graphql-request+json", "", body, "{a}", false},
		{"a POST with parameters of its own", http.MethodPost, "application/json", "tenant=1", body, "{a}", false},
		{"a POST of a form", http.MethodPost, "application/x-www-form-urlencoded", "", "query={a}", "JSON media type", true},
		{"a POST of application/graphql", http.MethodPost, "application/graphql", "", "{a}", "JSON media type", true},
		{"a POST without a media type", http.MethodPost, "", "", body, "JSON media type", true},
		{"a POST of UTF-8 in quotes", http.MethodPost, `application/json;Charset="UTF-8"`, "", body, "{a}", false},
		{"a POST of UTF-8 without its hyphen", http.MethodPost, "application/json; charset=utf8; v=1", "", body, "{a}", false},
		{"a POST of UTF-7", http.MethodPost, "application/json; charset=utf-7", "", body, "another charset", true},
		{"a POST of UTF-7, written with escapes", http.MethodPost, `application/json; CHARSET="\u\t\f-7"`, "", body, "another charset", true},
		{"a POST of two charsets", http.MethodPost, "application/json; charset=utf-8; charset=utf-16", "", body, "another charset", true},
		{"a POST of an extended charset", http.MethodPost, "application/json; charset*=UTF-8''utf-7", "", body, "another charset", true},
		{"a POST of an extended charset in capitals", http.MethodPost, "application/json; CHARSET*=UTF-8''utf-8", "", body, "another charset", true},
		{"a POST of a continued charset", http.MethodPost, "application/json; charset*0=utf-7", "", body, "another charset", true},
		{"a POST of a continued charset in capitals", http.MethodPost, "application/json; Charset*0=utf-8", "", body, "another charset", true},
		{"a POST of an extended charset in pieces", http.MethodPost, "application/json; charset*0*=UTF-8''ut; charset*1=f-7", "", body, "another charset", true},
		{"a POST of UTF-8 and an extended charset", http.MethodPost, "application/json; charset=utf-8; charset*=UTF-8''utf-16", "", body, "another charset", true},
		{"a POST of two media types", http.MethodPost, "application/json, text/plain", "", body, "JSON media type", true},
		{"a POST with a document in its query string", http.MethodPost, "application/json", "query={b}", body, "query string", true},
		{"a POST with an operationName there, spelled otherwise", http.MethodPost, "application/json", "operation%4eame=B", body, "query string", true},
		{"a POST with a query string that does not decode", http.MethodPost, "application/json", "x=%", body, "not valid", true},
		{"a PUT", http.MethodPut, "application/json", "", body, "a GET or a POST", true},
		{"a HEAD", http.MethodHead, "", "query={b}", "", "a GET or a POST", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r, err := Read(tt.method, typed(tt.contentType), tt.rawQuery, []byte(tt.body), nil)
			switch {
			case tt.refused && err == nil:
				t.Fatalf("Read = %+v, want a refusal", r)
			case tt.refused:
				wantRefusal(t, err, CodeRefused, tt.want)
			case err != nil:
				t.Fatalf("Read: %v", err)
			case r.Query != tt.want:
				t.Errorf("Read gives the document %q, want %q", r.Query, tt.want)
			}
		})
	}
}

// TestReadOneWay checks that a query string another reader may find a part of
// the request in is refused, for a GET as for a POST, and that names no reader
// takes for one pass.
func TestReadOneWay(t *testing.T) {
	t.Parallel()
	const semicolon, spelling, twice, named = "semicolon", "another spelling", "twice", "names a part"
	tests := []struct {
		name  string
		query string
		get   string // a text of the refusal of a GET whose document is {a}, empty when it passes
		post  string // the same of a POST
	}{
		{"a query after a semicolon", "x=1;query={b}", semicolon, semicolon},
		{"a semicolon in a parameter that names nothing", "x=1;y=2", semicolon, semicolon},
		{"a semicolon alone", ";", semicolon, semicolon},
		{"an operationName after a semicolon", "x;operationName=B", semicolon, semicolon},
		{"an escaped ampersand between HTML's", "x=1&amp;query={b}", semicolon, semicolon},
		{"an escaped semicolon in a value", "x=1%3Bquery={b}", "", ""},
		{"an escaped semicolon in a name", "x%3By=1", "", ""},

		{"a capital letter", "Query={b}", spelling, spelling},
		{"capitals alone", "OPERATIONNAME=B", spelling, spelling},
		{"small letters alone", "operationname=B", spelling, spelling},
		{"a letter that folds to an s", "variable%C5%BF={}", spelling, spelling},
		{"a list", "query[]={b}", spelling, spelling},
		{"a list, escaped", "query%5B%5D={b}", spelling, spelling},
		{"an element of a list", "query[0]={b}", spelling, spelling},
		{"a member of the variables", "variables[id]=1", spelling, spelling},
		{"a member of the variables after a point", "variables.id=1", spelling, spelling},
		{"a member of a member of the extensions", "extensions[persistedQuery][version]=1", spelling, spelling},
		{"a plus sign before the name", "+query={b}", spelling, spelling},
		{"a plus sign after the name", "query+={b}", spelling, spelling},
		{"an escaped space before the name", "%20query={b}", spelling, spelling},
		{"a tab after the name", "query%09={b}", spelling, spelling},
		{"a zero byte that ends the name for a reader in C", "query%00x={b}", spelling, spelling},
		{"a byte order mark before the name", "%EF%BB%BFquery={b}", spelling, spelling},
		{"a second question mark before the name", "?query={b}", spelling, spelling},
		{"two spellings at once", "+QUERY[]={b}", spelling, spelling},

		{"the name again", "query={b}", twice, named},
		{"the name again, escaped", "%71uery={b}", twice, named},
		{"the name again without a value", "query", twice, named},
		{"another part twice", "operationName=&operationName=", twice, named},

		{"a longer word", "querystring={b}&subquery={b}&query2={b}&queryé={b}", "", ""},
		{"a word with a hyphen or an underscore", "query-id=1&query_id=1&my_query=1&_query=1", "", ""},
		{"a part that is a value within another name", "x[query]={b}&x.query={b}", "", ""},
		{"a name without a word", "=1&%20=1&[]=1&...=1", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				query, body, want := "query={a}&"+tt.query, "", tt.get
				if method == http.MethodPost {
					query, body, want = tt.query, `{"query":"{a}"}`, tt.post
				}
				r, err := Read(method, typed("application/json"), query, []byte(body), nil)
				switch {
				case want != "" && err == nil:
					t.Errorf("Read of the %s with %q = %+v, want a refusal", method, query, r)
				case want != "":
					wantRefusal(t, err, CodeRefused, want)
				case err != nil:
					t.Errorf("Read of the %s with %q: %v", method, query, err)
				case r.Query != "{a}" || r.OperationName != "" || r.Variables != nil || r.Extensions != nil:
					t.Errorf("Read of the %s with %q = %+v, want {a} alone", method, query, r)
				}
			}
		})
	}
	// The case the semicolon rule is for on a GET alone: with it the document
	// would go on to the next ampersand for one reader and stop for another.
	_, err := Read(http.MethodGet, nil, "query={a};operationName=B", nil, nil)
	wantRefusal(t, err, CodeRefused, semicolon)
}

// TestCheckPost checks what the header section of a POST may say of its body: one
// media type on one line, where another reader could take another line, and no
// content coding, under which the body would be another text than the one read.
func TestCheckPost(t *testing.T) {
	t.Parallel()
	const json = "application/json"
	for _, tt := range []struct {
		name        string
		contentType []string
		coding      []string
		refused     string // a text of the refusal, empty for a header section that passes
	}{
		{"no media type", nil, nil, "JSON media type"},
		{"one media type", []string{json + "; charset=utf-8"}, nil, ""},
		{"one media type twice", []string{json, json}, nil, "JSON media type"},
		{"two media types", []string{"text/plain", json}, nil, "JSON media type"},
		{"no coding by name", []string{json}, []string{"identity"}, ""},
		{"a coding", []string{json}, []string{"gzip"}, "content coding"},
		{"a coding after identity", []string{json}, []string{"identity", "x-snappy"}, "content coding"},
		{"an empty coding", []string{json}, []string{""}, ""},
	} {
		h := http.Header{"Content-Type": tt.contentType, "Content-Encoding": tt.coding}
		err := CheckPost(h, "")
		switch {
		case tt.refused == "" && err != nil:
			t.Errorf("%s: CheckPost: %v", tt.name, err)
		case tt.refused != "" && err == nil:
			t.Errorf("%s: CheckPost passes it", tt.name)
		case tt.refused != "":
			wantRefusal(t, err, CodeRefused, tt.refused)
		}
	}
}

// TestAddedQuery checks what goes on of a query string beside the GraphQL
// request: what Policies wrote, whatever the client sent, and nothing that only
// the client did.
func TestAddedQuery(t *testing.T) {
	t.Parallel()
	const read = "query={a}&documentId=7&tenant=1"
	tests := []struct {
		name    string
		read    string
		now     string
		written string
		want    string
		refusal string // a text of the refusal's message
	}{
		{"the client's own", read, read, "", "", ""},
		{"a parameter set to the value that the client sent", read, read, "tenant=1", "tenant=1", ""},
		{"a parameter set to another value", read, "query={a}&documentId=7&tenant=2", "tenant=2", "tenant=2", ""},
		{"a parameter added beside the client's", read, read + "&tenant=2", "tenant=2", "tenant=2", ""},
		{"a parameter that the client did not send", read, read + "&key=s%20p%26q&k+2=%7e", "key=s%20p%26q&k+2=%7e", "key=s%20p%26q&k+2=%7e", ""},
		{"a parameter removed", read, "query={a}&documentId=7", "", "", ""},
		{"the whole query string", read, "query={a}&documentId=7&x&&y=2", "query={a}&documentId=7&x&&y=2", "documentId=7&x&y=2", ""},
		{"the whole query string in another order and spelling", "query={a}&variables={}", "variables=%7B%7D&x=1&%71uery=%7Ba%7D", "variables=%7B%7D&x=1&%71uery=%7Ba%7D", "x=1", ""},
		{"a POST", "tenant=1&documentId=7", "tenant=1&documentId=7&key=2", "tenant=1&key=2", "tenant=1&key=2", ""},
		{"parts alone", read, "query={a}", "query={a}", "", ""},
		{"no more than empty parameters", read, read + "&&", "&&", "", ""},

		{"another document", read, "query={b}&documentId=7&tenant=1", "query={b}", "", "not the one that was read"},
		{"another part", read, read + "&operationName=B", "operationName=B", "", "not the one that was read"},
		{"a part removed", "query={a}&extensions={}", "query={a}", "", "", "not the one that was read"},
		{"a part of a POST", "tenant=1", "tenant=1&variables={}", "variables={}", "", "not the one that was read"},
		{"an empty part in the place of none", read, read + "&extensions=", "extensions=", "", "not the one that was read"},
		{"a part with more behind it", read, "query={a}%20&documentId=7&tenant=1", "query={a}%20", "", "not the one that was read"},
		{"a part with less in it", read, "query={a&documentId=7&tenant=1", "query={a", "", "not the one that was read"},
		{"a part twice", read, read + "&query={a}", "query={a}", "", "twice"},
		{"a part in another spelling", read, read + "&Query={b}", "Query={b}", "", "another spelling"},
		{"a part in another spelling that is not in the query string", read, read, "query[]={b}", "", "another spelling"},
		{"a semicolon", read, read + "&x=1;query={b}", "x=1;query={b}", "", "semicolon"},
		{"a broken escape", read, read + "&x=%", "x=%", "", "not valid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := new(allocs.Ledger)
			got, held, err := AddedQuery(tt.now, tt.read, tt.written, m)
			if held != m.Reserved {
				t.Errorf("%d bytes are reserved, and AddedQuery holds %d", m.Reserved, held)
			}
			if tt.refusal != "" {
				if err == nil {
					t.Fatalf("AddedQuery = %q, want a refusal", got)
				}
				wantRefusal(t, err, CodeRefused, tt.refusal)
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("AddedQuery = %q, %v; want %q", got, err, tt.want)
			}
			if own := got != tt.written && got != ""; own != (held > 0) {
				t.Errorf("AddedQuery holds %d bytes for %q of %q", held, got, tt.written)
			}
		})
	}
}

// TestOtherReadersAgree reads query strings of every spelling the way servers
// of other kinds do. Of a GET that passes each finds the request that Read
// finds, and of a POST that passes none finds a part of one.
func TestOtherReadersAgree(t *testing.T) {
	t.Parallel()
	parts := []string{"query", "operationName", "variables", "extensions"}
	// A reader's way to split, and what it makes of a decoded name.
	readers := []struct {
		name  string
		split string
		key   func(string) string
	}{
		{"exact names", "&", func(k string) string { return k }},
		{"semicolons split too", "&;", func(k string) string { return k }},
		{"any case", "&", func(k string) string {
			for _, p := range parts {
				if strings.EqualFold(k, p) {
					return p
				}
			}
			return k
		}},
		{"names in C, with lists and objects", "&", func(k string) string {
			k, _, _ = strings.Cut(strings.TrimLeft(k, " "), "\x00")
			k, _, _ = strings.Cut(k, "[")
			return k
		}},
		{"trimmed names of a data binder", "&", func(k string) string {
			k, _, _ = strings.Cut(k, ".")
			return strings.TrimSpace(k)
		}},
	}
	read := func(split string, key func(string) string, raw string) map[string][]string {
		found := map[string][]string{}
		for _, p := range strings.FieldsFunc(raw, func(r rune) bool { return strings.ContainsRune(split, r) }) {
			k, v, _ := strings.Cut(p, "=")
			name, err := url.QueryUnescape(k)
			value, err2 := url.QueryUnescape(v)
			if name = key(name); err == nil && err2 == nil && slices.Contains(parts, name) {
				found[name] = append(found[name], value)
			}
		}
		return found
	}
	passed := 0
	for _, part := range append(parts, "tenant") {
		for _, spelling := range []string{"%s", "+%s", "%s+", "%%00%s", "%s%%00", "%s[]", "%s[a]", "%s.a", "x[%s]", "x.%s", "%s-id", "my_%s"} {
			for _, name := range []string{part, strings.ToUpper(part), strings.ToLower(part)} {
				for _, separator := range []string{"&", ";", "%26", "%3B"} {
					hidden := fmt.Sprintf(spelling, name) + "={b}"
					get, post := "query={a}"+separator+hidden, "x=1"+separator+hidden
					r, err := Read(http.MethodGet, nil, get, nil, nil)
					if err == nil {
						passed++
					}
					for _, other := range readers {
						if err == nil {
							want := map[string][]string{"query": {r.Query}}
							if r.OperationName != "" {
								want["operationName"] = []string{r.OperationName}
							}
							if got := read(other.split, other.key, get); !maps.EqualFunc(got, want, slices.Equal) {
								t.Errorf("a GET with %q says %v, and a reader with %s finds %v", get, want, other.name, got)
							}
						}
						if _, err := Read(http.MethodPost, typed("application/json"), post, []byte(`{"query":"{a}"}`), nil); err == nil {
							if got := read(other.split, other.key, post); len(got) != 0 {
								t.Errorf("a POST with %q passes, and a reader with %s finds %v", post, other.name, got)
							}
						}
					}
				}
			}
		}
	}
	if passed == 0 {
		t.Error("no query string passes")
	}
}
