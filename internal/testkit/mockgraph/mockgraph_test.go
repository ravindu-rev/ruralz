// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgraph

import (
	"encoding/json"
	"net/http"
	"testing"
)

// request is the body of a request with the document and the variables, a JSON text or
// nothing.
func request(document, variables string) []byte {
	if variables == "" {
		variables = "null"
	}
	return text(map[string]any{"query": document, "variables": json.RawMessage(variables)})
}

// TestAnswer checks what each kind of request comes to.
func TestAnswer(t *testing.T) {
	for _, tt := range []struct{ name, of, document, variables, want string }{
		{"a field with an argument", Books, `{ book(isbn: "1") { title author { name } } none: book(isbn: "9") { title } }`, "", `{"data":{"book":{"author":{"name":"Ada"},"title":"Notes"},"none":null}}`},
		{"a variable and its default", Books, `query($n: Int, $m: Int = 1) { a: books(take: $n) { isbn } b: books(take: $m) { isbn } c: books { isbn } }`, `{"n":2}`, `{"data":{"a":[{"isbn":"3"},{"isbn":"2"}],"b":[{"isbn":"3"}],"c":[{"isbn":"3"},{"isbn":"2"},{"isbn":"1"}]}}`},
		{"fragments", Books, `{ search(text: "a") { __typename ... on Item { isbn } ...P } } fragment P on Person { name }`, "", `{"data":{"search":[{"__typename":"Book","isbn":"1"},{"__typename":"Person","name":"Grace"}]}}`},
		{"one field asked for twice", Books, `{ book(isbn: "1") { size { height } size { width } } }`, "", `{"data":{"book":{"size":{"height":20,"width":12}}}}`},
		{"a mutation with an object", Books, `mutation($b: NewBook!) { addBook(book: $b) { isbn title } }`, `{"b":{"isbn":"9","title":"New"}}`, `{"data":{"addBook":{"isbn":"9","title":"New"}}}`},
		{"a field that fails", Books, `mutation { a: addBook(book: {isbn: "9", title: ""}) { title } }`, "", `{"data":{"a":null},"errors":[{"extensions":{"code":"NO_TITLE"},"message":"a book has a title","path":["a"]}]}`},
		{"a field that there is not", Books, `{ book(isbn: "1") { price } }`, "", `{"data":{"book":{"price":null}},"errors":[{"message":"Book has no field price","path":["book","price"]}]}`},
		{"entities", Loans, `query($r: [_Any!]!) { _entities(representations: $r) { ... on Book { postage(express: true) loans { id } } ... on Person { loans { id } } } }`, `{"r":[{"__typename":"Book","isbn":"1","weight":400,"size":{"height":20}},{"__typename":"Book","isbn":"3","weight":null},{"__typename":"Person","id":"p1"},{"__typename":"Place"}]}`, `{"data":{"_entities":[{"loans":[{"id":"l1"}],"postage":1200},{"loans":[],"postage":null},{"loans":[{"id":"l2"}]},null]}}`},
		{"who asks", People, `{ me { name email } }`, "", `{"data":{"me":{"email":"ada@library.example","name":"Ada"}}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := NewLibrary()[tt.of].Answer(http.Header{"Authorization": {"Bearer p1"}}, request(tt.document, tt.variables))
			if string(got) != tt.want {
				t.Errorf("Answer() = %s, want %s", got, tt.want)
			}
		})
	}
	for name, body := range map[string]string{"no JSON": "{", "no document": `{"query":"{ me"}`} {
		t.Run(name, func(t *testing.T) {
			var r struct{ Errors []struct{ Message string } }
			got := NewLibrary()[People].Answer(nil, []byte(body))
			if err := json.Unmarshal(got, &r); err != nil || len(r.Errors) != 1 || r.Errors[0].Message == "" {
				t.Errorf("Answer() = %s, want one error", got)
			}
		})
	}
}
