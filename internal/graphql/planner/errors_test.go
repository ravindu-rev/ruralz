// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

// library has the same fields for a query and for a subscription. The library
// "a" has the books, "b" their pages and authors, and "c" what it works out
// from what the others say.
const library = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { shelf: Shelf @join__field(graph: A) other: Book @join__field(graph: A) news: String @join__field(graph: B) }
type Mutation @join__type(graph: A) @join__type(graph: B) { move: Shelf @join__field(graph: A) turn: Int @join__field(graph: B) }
type Subscription @join__type(graph: A) { shelf: Shelf }
type Shelf @join__type(graph: A) { label: String first: Book books: [Book] }
type Book @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") {
  id: ID! title: String! @join__field(graph: A) @join__field(graph: C, external: true) note: String @join__field(graph: A) @join__field(graph: C, external: true)
  pages: Int! @join__field(graph: B) weight: Int @join__field(graph: B) @join__field(graph: C, external: true)
  cost: Int @join__field(graph: C, requires: "weight") price: Int! @join__field(graph: C, requires: "weight") tag: Int @join__field(graph: C, requires: "note") stock: Int @join__field(graph: C) }`

// told runs a query on library in each of the ways in which a subgraph can say
// that something is wrong: with the answer to a request, with an event of a
// subscription and at the end of one. It returns the list of the errors that
// the client gets, each time as the only member beside the data.
func told(t *testing.T, graph *Graph, selections, list, data string) map[string]string {
	t.Helper()
	answer := `{"errors":` + list + `,"data":` + data + `}`
	p := func(subscribe subscribing) *Planner {
		return New(graph, func(*supergraph.Subgraph) Leg {
			return Leg{Subscribe: subscribe, Transport: answers(func(r *http.Request) (*http.Response, error) { return respond(r, []byte(answer)), nil })}
		}, nil)
	}
	r, out := newResolver(t), map[string]string{}
	for way, c := range map[string]*Call{
		"with an answer": mustCall(t, p(nil), selections, ""),
		"with an event":  mustCall(t, p(delivers(t, nil, answer)), "subscription "+selections, ""),
	} {
		var got client
		if err := serve(t.Context(), r, c, room(), got.takes); err != nil || len(got.texts) != 1 {
			t.Fatalf("%s the client has the results %q, %v", way, got.texts, explained(err))
		}
		out[way] = got.texts[0]
		if errs, ok := strings.CutPrefix(got.texts[0], `{"errors":`); ok {
			out[way], _, _ = strings.Cut(errs, `,"data":`)
		}
	}
	c := mustCall(t, p(delivers(t, &Errors{List: []byte(list)})), "subscription "+selections, "")
	var last *Errors
	if err := c.Subscribe(t.Context(), r, room(), nil); !errors.As(err, &last) {
		t.Fatalf("the subscription ends with %v", explained(err))
	}
	out["at the end"] = string(last.List)
	return out
}

// TestErrorsOfSubgraphs has a subgraph say the same of an error in each of the
// three ways that it can. The client gets the same of it each time: the
// message, the path by its own names as far as the result has it, and the
// code, and nothing that a service adds for its own people.
func TestErrorsOfSubgraphs(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(library, "a", "b", "c")))
	const books = `{ shelf { label books { title } } }`
	const some = `{"shelf":{"label":null,"books":[{"__typename":"Book","title":"t"}]}}`
	long, longer := strings.Repeat("long", 20), strings.Repeat("longer", 20)
	for _, tc := range []struct{ name, errors, want string }{
		{
			"with what is for the service alone",
			`{"message":"no label","locations":[{"line":1,"column":9}],"path":["shelf","label"],` +
				`"extensions":{"code":"NOT_FOUND","stacktrace":["Error: no label","at label (/srv/library/shelf.js:12:9)"],"serviceName":"a"},"service":"a","query":"{shelf{label}}"}`,
			`{"message":"no label","path":["shelf","label"],"extensions":{"code":"NOT_FOUND"}}`,
		},
		{"more than one", `{"message":"m","path":["shelf","label"]},{"message":"n","path":["shelf","books"]}`, `{"message":"m","path":["shelf","label"]},{"message":"n","path":["shelf","books"]}`},
		{"no path", `{"message":"m"}`, `{"message":"m","path":["shelf"]}`},
		{"an empty path", `{"message":"m","path":[]}`, `{"message":"m","path":["shelf"]}`},
		{"a path that is no list", `{"message":"m","path":"shelf.label"}`, `{"message":"m","path":["shelf"]}`},
		{"a path into a list", `{"message":"m","path":["shelf","books",0,"title"]}`, `{"message":"m","path":["shelf","books",0,"title"]}`},
		{"a path to a field that the client has not asked for", `{"message":"m","path":["shelf","books",0,"id"]}`, `{"message":"m","path":["shelf","books",0]}`},
		{"a path with something else in it", `{"message":"m","path":["shelf",{"label":["shelf"]},"label"]}`, `{"message":"m","path":["shelf"]}`},
		{"a path out of the result", `{"message":"m","path":["secret","label"]}`, `{"message":"m"}`},
		{"a name in place of a number", `{"message":"m","path":["shelf","books","title"]}`, `{"message":"m","path":["shelf","books"]}`},
		{"a number in place of a name", `{"message":"m","path":["shelf",0]}`, `{"message":"m","path":["shelf"]}`},
		{"a number below zero", `{"message":"m","path":["shelf","books",-1]}`, `{"message":"m","path":["shelf","books"]}`},
		{"part of a number", `{"message":"m","path":["shelf","books",0.5]}`, `{"message":"m","path":["shelf","books"]}`},
		{"a code that is a number", `{"message":"m","path":["shelf"],"extensions":{"code":404}}`, `{"message":"m","path":["shelf"],"extensions":{"code":404}}`},
		{"a code of another kind", `{"message":"m","path":["shelf"],"extensions":{"code":{"stack":"at x"}}}`, `{"message":"m","path":["shelf"]}`},
		{"a code that is null", `{"message":"m","path":["shelf"],"extensions":{"code":null}}`, `{"message":"m","path":["shelf"]}`},
		{"no code", `{"message":"m","path":["shelf"],"extensions":{"exception":{"code":"E"}}}`, `{"message":"m","path":["shelf"]}`},
		{"extensions of another kind", `{"message":"m","path":["shelf"],"extensions":["code","E"]}`, `{"message":"m","path":["shelf"]}`},
		{"extensions that are null", `{"message":"m","path":["shelf"],"extensions":null}`, `{"message":"m","path":["shelf"]}`},
		{"a message with escapes", `{"message":"\u00e9 \"x\"\n\/ é","path":["shelf"]}`, `{"message":"\u00e9 \"x\"\n\/ é","path":["shelf"]}`},
		{"an empty message", `{"message":"","path":["shelf"]}`, `{"message":"","path":["shelf"]}`},
		{"a message of another kind", `{"message":{"text":"m"},"path":["shelf"]}`, `{"message":"` + messageReported + `","path":["shelf"]}`},
		{"no message", `{"path":["shelf"],"extensions":{"code":"E"}}`, `{"message":"` + messageReported + `","path":["shelf"],"extensions":{"code":"E"}}`},
		{"what is no error", `"the shelf",1,null,["m"]`, strings.Repeat(`{"message":"`+messageReported+`","path":["shelf"]},`, 3) + `{"message":"` + messageReported + `","path":["shelf"]}`},
		{"the words by which the engine stands for a request", `{"message":"@0","path":["shelf"]},{"message":"Failed to fetch from Subgraph '@0' at Path 'x', Reason: r."}`, `{"message":"@0","path":["shelf"]},{"message":"Failed to fetch from Subgraph '@0' at Path 'x', Reason: r.","path":["shelf"]}`},
		{"the words of the engine for a null", `{"message":"Cannot return null for non-nullable field 'Query.shelf'.","path":["shelf"]}`, `{"message":"Cannot return null for non-nullable field 'Query.shelf'.","path":["shelf"]}`},
		{"a member that has its name twice", `{"message":"m","path":["other"],"path":["shelf"],"extensions":{"code":"D","code":"E"}}`, `{"message":"m","path":["shelf"],"extensions":{"code":"E"}}`},
		{"spaces", "{ \"message\" : \"m\" ,\n\t\"path\" : [ \"shelf\" , \"label\" ] }", `{"message":"m","path":["shelf","label"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for way, got := range told(t, graph, books, "["+tc.errors+"]", some) {
				if got != "["+tc.want+"]" {
					t.Errorf("%s the client has the errors %s\nwant [%s]", way, got, tc.want)
				}
			}
		})
	}
	t.Run("a path by the names of the plan", func(t *testing.T) {
		const list = `[{"message":"no k_2","path":["k_1","k_2",3,"k_3"]},{"message":"m","path":["` + `shelf","label"]}]`
		names := `{ ` + long + `: shelf { ` + longer + `: books { t` + long + `: title } } }`
		want := `[{"message":"no k_2","path":["` + long + `","` + longer + `",3,"t` + long + `"]},{"message":"m"}]`
		for way, got := range told(t, graph, names, list, `{"k_1":{"k_2":[]}}`) {
			if got != want {
				t.Errorf("%s the client has the errors %s\nwant %s", way, got, want)
			}
		}
	})
}

// shop answers for the library: a and b with one text, and c with the cost of
// each book that it is asked for, whose bodies it keeps.
type shop struct {
	a, b, c string
	asked   []string
	// about are the requests to c.
	about []string
}

// run returns what the client gets for the operation, and the reasons that the
// log gets.
func (s *shop) run(t *testing.T, graph *Graph, document string) (string, []error) {
	t.Helper()
	p := New(graph, func(of *supergraph.Subgraph) Leg {
		return Leg{
			Subscribe: delivers(t, nil, s.a),
			Transport: answers(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				s.asked = append(s.asked, of.Name)
				answer := map[string]string{"a": s.a, "b": s.b, "c": s.c}[of.Name]
				if of.Name == "c" {
					s.about = append(s.about, string(body))
				}
				if answer == "" {
					return nil, errors.New("down")
				}
				return respond(r, []byte(answer)), nil
			}),
		}
	}, nil)
	c := mustCall(t, p, document, "")
	var got string
	var causes []error
	if err := serve(t.Context(), newResolver(t), c, room(), func(made *Result) error {
		got, causes = string(made.Text), made.Causes
		if n := strings.Count(got, `{"message":`); made.Errors != n {
			t.Errorf("Errors = %d for %s", made.Errors, got)
		}
		return nil
	}); err != nil {
		t.Fatal(explained(err))
	}
	return got, causes
}

// TestErrorsOfEntities places the errors of requests for objects that another
// subgraph has given: at the object, by the names of the client, and at the
// list for those of a list.
func TestErrorsOfEntities(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(library, "a", "b", "c")))
	const one = `{"data":{"shelf":{"first":{"__typename":"Book","id":"1"}}}}`
	const two = `{"data":{"shelf":{"books":[{"__typename":"Book","id":"1"},{"__typename":"Book","id":"2"}]}}}`
	const none = `"data":{"_entities":[{"__typename":"Book","weight":null}]}}`
	const nones = `"data":{"_entities":[{"__typename":"Book","weight":null},{"__typename":"Book","weight":null}]}}`
	const down = `,"extensions":{"code":"RZ-RT-015"}}`
	for _, tc := range []struct{ name, document, a, b, want string }{
		{"of one object", `{ shelf { first { weight } } }`, one, `{"errors":[{"message":"m","path":["_entities",0,"weight"],"extensions":{"code":"E","stack":"s"}}],` + none, `{"message":"m","path":["shelf","first","weight"],"extensions":{"code":"E"}}`},
		{"by the names of the client", `{ s: shelf { f: first { w: weight } } }`, `{"data":{"s":{"f":{"__typename":"Book","id":"1"}}}}`, `{"errors":[{"message":"m","path":["_entities",0,"w"]}],` + strings.Replace(none, "weight", "w", 1), `{"message":"m","path":["s","f","w"]}`},
		{"of one object without a path", `{ shelf { first { weight } } }`, one, `{"errors":[{"message":"m"}],` + none, `{"message":"m","path":["shelf","first"]}`},
		{"with the path of another request", `{ shelf { first { weight } } }`, one, `{"errors":[{"message":"m","path":["shelf","label"]},{"message":"n","path":[0,"weight"]},{"message":"o","path":["_entities","weight"]}],` + none, `{"message":"m","path":["shelf","first"]},{"message":"n","path":["shelf","first"]},{"message":"o","path":["shelf","first"]}`},
		{"of one of a list", `{ shelf { books { weight } } }`, two, `{"errors":[{"message":"m","path":["_entities",1,"weight"]}],` + nones, `{"message":"m","path":["shelf","books"]}`},
		{"of a request that has failed", `{ shelf { first { weight } } }`, one, ``, `{"message":"` + messageNoAnswer + `","path":["shelf","first"]` + down},
		{"of a request for a list that has failed", `{ shelf { books { weight } } }`, two, ``, `{"message":"` + messageNoAnswer + `","path":["shelf","books"]` + down},
		{"of an answer with other objects", `{ shelf { books { weight } } }`, two, `{` + none, `{"message":"` + messageNoResult + `","path":["shelf","books"]` + down},
		{"of an answer without them", `{ shelf { first { weight } } }`, one, `{"data":{"_entities":null}}`, `{"message":"` + messageNoResult + `","path":["shelf","first"]` + down},
		{"of other objects with errors", `{ shelf { books { weight } } }`, two, `{"errors":[{"message":"m"}],` + none, `{"message":"m","path":["shelf","books"]}`},
	} {
		for _, kind := range []string{"", "subscription "} {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				got, _ := (&shop{a: tc.a, b: tc.b}).run(t, graph, kind+tc.document)
				list, _, _ := strings.Cut(strings.TrimPrefix(got, `{"errors":[`), `],"data":`)
				if list != tc.want {
					t.Errorf("the client has the errors %s\nwant %s", list, tc.want)
				}
			})
		}
	}
}

// TestEveryNullHasOneError gives a field that cannot be null and has no value
// an error of its own only where the request that was to give it has none.
func TestEveryNullHasOneError(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(library, "a", "b", "c")))
	const two = `{"data":{"shelf":{"books":[{"__typename":"Book","id":"1","title":"t"},{"__typename":"Book","id":"2","title":"u"}]}}}`
	null := func(path string) string {
		return `{"message":"` + messageNull + `","path":[` + path + `],"extensions":{"code":"RZ-RT-015"}}`
	}
	const down = `{"message":"` + messageNoAnswer + `","path":["shelf","books"],"extensions":{"code":"RZ-RT-015"}}`
	for _, tc := range []struct{ name, document, a, b, c, want string }{
		{
			"values that a subgraph leaves out", `{ shelf { books { pages } } }`, two,
			`{"data":{"_entities":[{"__typename":"Book","pages":null},{"__typename":"Book"}]}}`, ``,
			`{"errors":[` + null(`"shelf","books",0,"pages"`) + `,` + null(`"shelf","books",1,"pages"`) + `],"data":{"shelf":{"books":[null,null]}}}`,
		},
		{"a request that has failed", `{ shelf { books { pages } } }`, two, ``, ``, `{"errors":[` + down + `],"data":{"shelf":{"books":[null,null]}}}`},
		{
			"an answer with errors", `{ shelf { books { pages } } }`, two,
			`{"errors":[{"message":"m","path":["_entities",1,"pages"]}],"data":{"_entities":[{"__typename":"Book","pages":5},null]}}`, ``,
			`{"errors":[{"message":"m","path":["shelf","books"]}],"data":{"shelf":{"books":[{"pages":5},null]}}}`,
		},
		{
			"a value of another request beside one that has failed", `{ shelf { books { title weight } } }`,
			strings.Replace(two, `"title":"u"`, `"title":null`, 1), ``, ``,
			`{"errors":[` + down + `,` + null(`"shelf","books",1,"title"`) + `],"data":{"shelf":{"books":[{"title":"t","weight":null},null]}}}`,
		},
		{
			"a request that needs one that has failed", `{ shelf { books { price } } }`, two, ``, `{"data":{}}`,
			`{"errors":[` + down + `],"data":{"shelf":{"books":[null,null]}}}`,
		},
		{
			"an answer without the key of another request", `{ shelf { first { pages } } }`, `{"data":{"shelf":{"first":{"__typename":"Book","id":null}}}}`, ``, ``,
			`{"errors":[` + null(`"shelf","first","pages"`) + `],"data":{"shelf":{"first":null}}}`,
		},
		{
			"one with an error for the key", `{ shelf { first { pages } } }`, `{"errors":[{"message":"m","path":["shelf","first","id"]}],"data":{"shelf":{"first":{"__typename":"Book","id":null}}}}`, ``, ``,
			`{"errors":[{"message":"m","path":["shelf","first"]}],"data":{"shelf":{"first":null}}}`,
		},
	} {
		for _, kind := range []string{"", "subscription "} {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				if got, _ := (&shop{a: tc.a, b: tc.b, c: tc.c}).run(t, graph, kind+tc.document); got != tc.want {
					t.Errorf("the client has %s\nwant %s", got, tc.want)
				}
			})
		}
	}
}

// TestWrongValues has null in place of an object with a value of another kind
// than its field, and of one of a type that it cannot be, and says so in words
// that have nothing of either.
func TestWrongValues(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(library, "a", "b", "c")))
	for _, tc := range []struct{ name, a, path, data, cause string }{
		{"a string for a number", `{"shelf":{"first":{"__typename":"Book","id":"1","title":5}}}`, `"shelf","first","title"`, `{"shelf":{"first":null}}`, `String cannot represent non-string value, at ["shelf","first","title"]`},
		{"a list for an object", `{"shelf":["secret"]}`, `"shelf"`, `null`, `Object cannot represent non-object value., at ["shelf","shelf"]`},
		{"another type", `{"shelf":{"first":{"__typename":"Secret","title":"t"}}}`, `"shelf","first"`, `{"shelf":{"first":null}}`, `Subgraph 'a' returned invalid value 'Secret' for __typename field., at ["shelf","first"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, causes := (&shop{a: `{"data":` + tc.a + `}`}).run(t, graph, `{ shelf { first { __typename title } } }`)
			want := `{"errors":[{"message":"` + messageValue + `","path":[` + tc.path + `],"extensions":{"code":"RZ-RT-015"}}],"data":` + tc.data + `}`
			if got != want {
				t.Errorf("the client has %s\nwant %s", got, want)
			}
			if fmt.Sprint(causes) != "["+tc.cause+"]" {
				t.Errorf("the log gets %v\nwant %s", causes, tc.cause)
			}
		})
	}
}

// TestCauses keeps the first ten reasons for the log, however many errors there
// are.
func TestCauses(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(library, "a", "b", "c")))
	const users = 1000
	books := strings.Repeat(`,{"__typename":"Book","title":null}`, users)[1:]
	got, causes := (&shop{a: `{"data":{"shelf":{"books":[` + books + `]}}}`}).run(t, graph, `{ shelf { books { title } } }`)
	if n := strings.Count(got, messageNull); n != users || len(causes) != maxCauses {
		t.Errorf("there are %d errors, and %d reasons for the log, want %d and %d", n, len(causes), users, maxCauses)
	}
	_, causes = (&shop{a: `{"errors":[{"message":"secret"},{"message":"secret"}],"data":{"shelf":{"first":{"__typename":"Book","id":"1"}}}}`}).run(t, graph, `{ shelf { first { pages } } }`)
	if want := `[subgraph "a" has sent 2 errors subgraph "b": down]`; fmt.Sprint(causes) != want {
		t.Errorf("the log gets %v, want %s", causes, want)
	}
}

// TestNoNullOfAnError keeps from a subgraph the objects for which it would be
// told that a value is null, when it may be missing for an error. A service
// works out a wrong value from that. Where there is no error a null is a value
// like any other.
func TestNoNullOfAnError(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(library, "a", "b", "c")))
	const books = `"data":{"shelf":{"books":[{"__typename":"Book","id":"1","note":"x"},{"__typename":"Book","id":"2","note":null}]}}}`
	const two, noted = `{` + books, `{"errors":[{"message":"m","path":["shelf","books",1,"note"]}],` + books
	const one = `{"data":{"_entities":[{"__typename":"Book","cost":7}]}}`
	const both = `{"data":{"_entities":[{"__typename":"Book","cost":7},{"__typename":"Book","cost":8}]}}`
	weights := func(errors, first, second string) string {
		return `{` + errors + `"data":{"_entities":[{"__typename":"Book","weight":` + first + `},{"__typename":"Book","weight":` + second + `}]}}`
	}
	const failed = `"errors":[{"message":"m","path":["_entities",1,"weight"]}],`
	for _, tc := range []struct {
		name, document, a, b, c string
		// about are the books that c is asked for, nil for no request.
		about []string
		data  string
	}{
		{"a request that has failed", `{ shelf { books { cost } } }`, two, ``, both, nil, `[{"cost":null},{"cost":null}]`},
		{"an answer with an error", `{ shelf { books { cost } } }`, two, weights(failed, "5", "null"), one, []string{`{"__typename":"Book","weight":5,"id":"1"}`}, `[{"cost":7},{"cost":null}]`},
		{"one with an error for the first", `{ shelf { books { cost } } }`, two, weights(failed, "null", "5"), one, []string{`{"__typename":"Book","weight":5,"id":"2"}`}, `[{"cost":null},{"cost":7}]`},
		{"an answer with an error and all values", `{ shelf { books { cost } } }`, two, weights(failed, "4", "5"), both, []string{`{"__typename":"Book","weight":4,"id":"1"}`, `{"__typename":"Book","weight":5,"id":"2"}`}, `[{"cost":7},{"cost":8}]`},
		{"an answer without an error", `{ shelf { books { cost } } }`, two, weights("", "5", "null"), both, []string{`{"__typename":"Book","weight":5,"id":"1"}`, `{"__typename":"Book","weight":null,"id":"2"}`}, `[{"cost":7},{"cost":8}]`},
		{"an error of the first answer", `{ shelf { books { cost: tag } } }`, noted, ``, one, []string{`{"__typename":"Book","note":"x","id":"1"}`}, `[{"cost":7},{"cost":null}]`},
		{"an error of an event", `subscription { shelf { books { cost: tag } } }`, noted, ``, one, []string{`{"__typename":"Book","note":"x","id":"1"}`}, `[{"cost":7},{"cost":null}]`},
		{"an event without an error", `subscription { shelf { books { cost: tag } } }`, two, ``, both, []string{`{"__typename":"Book","note":"x","id":"1"}`, `{"__typename":"Book","note":null,"id":"2"}`}, `[{"cost":7},{"cost":8}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &shop{a: tc.a, b: tc.b, c: tc.c}
			got, _ := s.run(t, graph, tc.document)
			if _, data, _ := strings.Cut(got, `"data":`); data != `{"shelf":{"books":`+tc.data+`}}}` {
				t.Errorf("the client has %s, want the books %s", got, tc.data)
			}
			var want []string
			if tc.about != nil {
				want = []string{`"representations":[` + strings.Join(tc.about, ",") + `]}}`}
			}
			var about []string
			for _, body := range s.about {
				_, of, _ := strings.Cut(body, `"representations"`)
				about = append(about, `"representations"`+of)
			}
			if !slices.Equal(about, want) {
				t.Errorf("c is asked for %q, want %q", about, want)
			}
		})
	}
}

// TestLongNamesInErrors has a client that calls a field by a name of a
// megabyte, and a subgraph with an error for each of a thousand users. The
// errors would have the name a thousand times, and the bound of a result ends
// the operation long before that.
func TestLongNamesInErrors(t *testing.T) {
	const users, most = 1000, 8 << 20
	name := strings.Repeat("n", 1<<20)
	p := mustPlanner(t, mustRead(t, compose(accounts, "a", "b")), answers(func(r *http.Request) (*http.Response, error) {
		var list, failed []string
		for i := range users {
			list = append(list, `{"k_1":null}`)
			failed = append(failed, fmt.Sprintf(`{"message":"no name","path":["users",%d,"k_1"]}`, i))
		}
		return respond(r, []byte(`{"errors":[`+strings.Join(failed, ",")+`],"data":{"users":[`+strings.Join(list, ",")+`]}}`)), nil
	}), nil)
	c, r := mustCall(t, p, "{ users { "+name+": name } }", ""), newResolver(t)
	before := allocated()
	var e *graphql.Error
	if made, err := c.Resolve(t.Context(), r, graphql.NewResultBudget(most, nil)); !errors.As(err, &e) || e.Code != graphql.CodeResult || made != nil {
		t.Errorf("Resolve = %v, want %s", explained(err), graphql.CodeResult)
	}
	if took := allocated() - before; took > 8*most {
		t.Errorf("a result of at most %d bytes takes %d", most, took)
	}
}
