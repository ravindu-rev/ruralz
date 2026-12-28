// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// ends checks that a call has ended with the error of the code about what a
// result is made of, and that it holds nothing of m any more.
func ends(t *testing.T, err error, code string, m *bank) {
	t.Helper()
	var e *graphql.Error
	if !errors.As(err, &e) || e.Code != code || e.Message != "the operation takes more from the subgraphs than one result may be made of" {
		t.Errorf("the operation ends with %v, want %s for what it takes from the subgraphs", explained(err), code)
	}
	if m.held != 0 {
		t.Errorf("%d bytes are held after it", m.held)
	}
}

// padded returns a GraphQL result with size bytes, those of text and a member
// that nothing reads.
func padded(text string, size int) string {
	const begin, end = `,"extensions":"`, `"}`
	return strings.TrimSuffix(text, "}") + begin + strings.Repeat("e", size-len(text)+1-len(begin)-len(end)) + end
}

// TestAnswersTogether gives an operation answers that have as many bytes as its
// result may have, all of them together, and then one more in any of them. An
// event counts as one, also where it has errors alone and no request follows.
func TestAnswersTogether(t *testing.T) {
	const size, most = 1000, 3000
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	const users = `{"data":{"x":{"__typename":"User","id":"1"},"y":{"__typename":"User","id":"2"}}}`
	for _, tc := range []struct {
		name, document, first string
		answers               int
	}{
		{"a query", `{ x: me { mail } y: me { mail } }`, users, 3},
		{"an event", `subscription { me { x: mail y: mail } }`, `{"data":{"me":{"__typename":"User","id":"1"}}}`, 2},
		{"an event with errors alone", `subscription { me { mail } }`, `{"errors":[{"message":"m"}]}`, 1},
	} {
		for large := range tc.answers + 1 {
			name := fmt.Sprintf("%s with more in answer %d", tc.name, large)
			if large == tc.answers {
				name = tc.name + " with room for all"
			}
			t.Run(name, func(t *testing.T) {
				text := func(n int, text string) string {
					have := most / tc.answers
					if n == large {
						have++
					}
					return padded(text, have)
				}
				c := mustCall(t, New(graph, func(of *supergraph.Subgraph) Leg {
					return Leg{
						Transport: answers(func(r *http.Request) (*http.Response, error) {
							if of.Name == "a" {
								return respond(r, []byte(text(0, tc.first))), nil
							}
							body, err := io.ReadAll(r.Body)
							if err != nil {
								return nil, err
							}
							n := 1
							if strings.Contains(string(body), `"id":"2"`) {
								n = 2
							}
							return respond(r, []byte(text(n, `{"data":{"_entities":[{"__typename":"User","mail":"m","x":"m","y":"m"}]}}`))), nil
						}),
						Subscribe: delivers(t, nil, text(0, tc.first)),
					}
				}, nil), tc.document, "")
				for code, budget := range budgets() {
					var got client
					m := &bank{most: 1 << 20}
					err := serve(t.Context(), newResolver(t), c, budget(most, m), got.takes)
					if large == tc.answers {
						if err != nil || len(got.texts) != 1 || m.held != 0 {
							t.Errorf("the operation has the results %q, %v, want one", got.texts, explained(err))
						}
						continue
					}
					ends(t, err, code, m)
					if len(got.texts) > 0 {
						t.Errorf("the client has the results %q", got.texts)
					}
				}
			})
		}
	}
}

// numbers has a list of numbers, which takes many times its text in memory.
const numbers = `
type Query @join__type(graph: A) @join__type(graph: B) { numbers: [Int] @join__field(graph: A) }
type Subscription @join__type(graph: A) { numbers: [Int] }`

// TestValuesInMemory gives an operation an answer that becomes four times as
// many bytes in memory as its result may have, and then one that becomes more.
func TestValuesInMemory(t *testing.T) {
	data := `{"numbers":[1` + strings.Repeat(",1", 999) + `]}`
	text := `{"data":` + data + `}`
	const takes = 2*valueBytes + memberBytes + 1000*valueBytes
	most := (takes + int64(len(data)) + 3) / 4
	if 4*int64(len(text)) > most {
		t.Fatalf("the text has %d bytes, which is too many for a bound of %d", len(text), most)
	}
	p := New(mustGraph(t, mustRead(t, compose(numbers, "a", "b"))), func(*supergraph.Subgraph) Leg {
		return Leg{Subscribe: delivers(t, nil, text), Transport: answers(func(r *http.Request) (*http.Response, error) {
			return respond(r, []byte(text)), nil
		})}
	}, nil)
	for _, document := range []string{`{ numbers }`, `subscription { numbers }`} {
		c := mustCall(t, p, document, "")
		for code, budget := range budgets() {
			var got client
			m := &bank{most: 1 << 20}
			if err := serve(t.Context(), newResolver(t), c, budget(most, m), got.takes); err != nil || len(got.texts) != 1 || got.texts[0] != text || m.held != 0 {
				t.Errorf("with room for the numbers %s has the results %q, %v", document, got.texts, explained(err))
			}
			ends(t, serve(t.Context(), newResolver(t), c, budget(most-1, m), got.takes), code, m)
		}
	}
}

// TestValuesOfRequests has requests that tell subgraphs of a long value. Each
// takes the memory for it, though the answer that has it came once.
func TestValuesOfRequests(t *testing.T) {
	const most = 100_000
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { me: User @join__field(graph: A) }
type User @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") {
  id: ID! name: String @join__field(graph: A) @join__field(graph: B, external: true) @join__field(graph: C, external: true)
  mail: String @join__field(graph: B, requires: "name") phone: String @join__field(graph: C, requires: "name") }`, "a", "b", "c"))
	user := `{"data":{"me":{"__typename":"User","id":"1","name":"` + strings.Repeat("n", most*8/10) + `"}}}`
	p := New(mustGraph(t, s), func(of *supergraph.Subgraph) Leg {
		answer := map[string]string{"a": user, "b": mailAnswer, "c": `{"data":{"_entities":[{"__typename":"User","phone":"p"}]}}`}[of.Name]
		return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) { return respond(r, []byte(answer)), nil })}
	}, nil)
	m := &bank{most: 10 * most}
	run := func(document string) (string, error) {
		made, err := mustCall(t, p, document, "").Resolve(t.Context(), newResolver(t), graphql.NewResultBudget(most, m))
		if err != nil {
			return "", err
		}
		return string(made.Text), nil
	}
	for document, want := range map[string]string{`{ me { mail } }`: `{"data":{"me":{"mail":"m"}}}`, `{ me { phone } }`: `{"data":{"me":{"phone":"p"}}}`} {
		if got, err := run(document); err != nil || got != want {
			t.Errorf("%s has the result %s, %v, want %s", document, got, explained(err), want)
		}
		m.held = 0
	}
	_, err := run(`{ me { mail phone } }`)
	ends(t, err, graphql.CodeResult, m)
}

// TestPlacesOfOneEntity has one user in all places of a list, and another in
// all places of a list that the user has. The answers are small, and the
// engine goes through nine million places for the names. It does not begin
// with that.
func TestPlacesOfOneEntity(t *testing.T) {
	const places = 3000
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { users: [User!] @join__field(graph: A) }
type User @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: A) friends: [User!] @join__field(graph: B) }`, "a", "b"))
	all := func(id string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(`{"__typename":"User","id":"`+id+`"},`, places), ",") + "]"
	}
	names := false
	p := New(mustGraph(t, s), func(of *supergraph.Subgraph) Leg {
		return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			switch {
			case of.Name == "b":
				return respond(r, []byte(`{"data":{"_entities":[{"__typename":"User","friends":`+all("2")+`}]}}`)), nil
			case strings.Contains(string(body), "_entities"):
				names = true
				return respond(r, []byte(`{"data":{"_entities":[{"__typename":"User","name":"n"}]}}`)), nil
			default:
				return respond(r, []byte(`{"data":{"users":`+all("1")+`}}`)), nil
			}
		})}
	}, nil)
	c, m := mustCall(t, p, `{ users { friends { name } } }`, ""), &bank{most: 1 << 30}
	before := allocated()
	_, err := c.Resolve(t.Context(), newResolver(t), graphql.NewResultBudget(10<<20, m))
	ends(t, err, graphql.CodeResult, m)
	if took := allocated() - before; names || took > 50<<20 {
		t.Errorf("the operation has allocated %d bytes, and asked for the names is %v, want an end before that", took, names)
	}
}

// TestMissingValues has a request without an answer, or with one that knows no
// entity, for objects that cannot be without a value. The engine writes an
// error for each of them, which counts toward the bound of what a result may be
// made of.
func TestMissingValues(t *testing.T) {
	const users = 1000
	all := listed(users, func(i int) string { return fmt.Sprintf(`{"__typename":"User","id":"%d"}`, i) })
	// least returns the smallest bound of a result that the operation runs with, for
	// users whose mail has the type mail.
	least := func(mail, answer string) int {
		t.Helper()
		sdl := strings.NewReplacer("[User!]", "[User]", "mail(x: Int = 5, y: [Int]): String", "mail(x: Int = 5, y: [Int]): "+mail).Replace(accounts)
		c := mustCall(t, New(mustGraph(t, mustRead(t, compose(sdl, "a", "b"))), func(of *supergraph.Subgraph) Leg {
			return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) {
				switch {
				case of.Name == "a":
					return respond(r, []byte(`{"data":{"users":[`+all+`]}}`)), nil
				case answer == "":
					return nil, errors.New("it is down")
				default:
					return respond(r, []byte(answer)), nil
				}
			})}
		}, nil), `{ users { mail } }`, "")
		r := newResolver(t)
		return sort.Search(1<<20, func(most int) bool {
			_, err := c.Resolve(t.Context(), r, graphql.NewResultBudget(int64(most), nil))
			var e *graphql.Error
			if err != nil && (!errors.As(err, &e) || e.Code != graphql.CodeResult) {
				t.Fatal(explained(err))
			}
			return err == nil
		})
	}
	for name, answer := range map[string]string{
		"no answer":   "",
		"no entities": `{"errors":[{"message":"m"}],"data":{"_entities":[` + strings.Repeat("null,", users-1) + `null]}}`,
	} {
		// What a result is made of may have four times as many bytes. The path of each
		// error has three steps.
		if more, want := least("String!", answer)-least("String", answer), users*(faultBytes+3*stepBytes)/4; more != want {
			t.Errorf("with %s the bound of the result is %d more where there must be a value, want %d", name, more, want)
		}
	}
}

// TestErrorsPastTheResult ends an operation before the engine makes the errors that are
// more than its result may have, and before the memory of them is held. Errors that the
// result does not have count nothing.
func TestErrorsPastTheResult(t *testing.T) {
	const most = 1 << 20
	graph := mustGraph(t, mustRead(t, compose(people, "a", "b")))
	for _, tt := range []struct {
		name, fields, item string
		items, errors      int64
	}{
		{"no value", "nick", `{"nick":null}`, 15_000, 15_000},
		{"another value", "size", `{"size":""}`, 13_000, 13_000},
		{"no object", "nick", `true`, 100_000, 100_000},
		{"an unknown value", "a: kind b: kind", `{"a":"x","b":"HIDDEN"}`, 8_000, 16_000},
	} {
		// An error has some eighty bytes in the result, and several hundred in memory.
		text := `{"data":{"users":[` + listed(int(tt.items), func(int) string { return tt.item }) + `]}}`
		for kind, c := range (&conversation{document: `{ users { ` + tt.fields + ` } }`, a: text}).planned(t, graph) {
			for code, budget := range budgets() {
				t.Run(tt.name+" for "+kind+" "+code, func(t *testing.T) {
					m, r := &highest{}, newResolver(t)
					before := allocated()
					err := serve(t.Context(), r, c, budget(most, m), func(*Result) error { return nil })
					took := allocated() - before
					var e *graphql.Error
					if !errors.As(err, &e) || e.Code != code || !strings.Contains(e.Message, "the result of the operation is larger than") {
						t.Errorf("the operation ends with %v, want %s for the result", explained(err), code)
					}
					if made := 500 * tt.errors; took > made || m.most > made || m.held != 0 {
						t.Errorf("the operation has allocated %d bytes, and held %d at most and %d after it, want less than the %d of the errors", took, m.most, m.held, made)
					}
				})
			}
		}
	}
	t.Run("errors that the result does not have", func(t *testing.T) {
		const users = 15_000
		text := `{"errors":[{"message":"m"}],"data":{"users":[` + listed(users, func(int) string { return `{"nick":null}` }) + `]}}`
		for kind, c := range (&conversation{document: `{ users { nick } }`, a: text}).planned(t, graph) {
			var got client
			if err := serve(t.Context(), newResolver(t), c, graphql.NewResultBudget(most, nil), got.takes); err != nil {
				t.Errorf("%s ends with %v", kind, explained(err))
				continue
			}
			want := `{"errors":[{"message":"m","path":["users"]}],"data":{"users":[` + listed(users, func(int) string { return "null" }) + `]}}`
			if len(got.texts) != 1 || got.texts[0] != want {
				t.Errorf("%s has the results %.300q, want %.300q", kind, got.texts, want)
			}
		}
	})
}

// highest is a Memory that knows how much it has had at a time.
type highest struct{ held, most int64 }

func (h *highest) Reserve(n int64) error {
	h.held += n
	h.most = max(h.most, h.held)
	return nil
}

func (h *highest) Release(n int64) { h.held -= n }

// people has users in one subgraph, and in another what only that knows of them. For
// a card it has to be told the name.
const people = `
type Query @join__type(graph: A) @join__type(graph: B) {
  me: User @join__field(graph: A) users: [User] @join__field(graph: A) numbers: [Int] @join__field(graph: A) rows: [[Int!]] @join__field(graph: A)
}
type Subscription @join__type(graph: A) { me: User users: [User] numbers: [Int] rows: [[Int!]] }
enum Kind @join__type(graph: A) { PLAIN @join__enumValue(graph: A) HIDDEN @join__enumValue(graph: A) @inaccessible }
type User @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
  id: ID! name: String @join__field(graph: A) @join__field(graph: B, external: true)
  nick: String! @join__field(graph: A) size: Int @join__field(graph: A) kind: Kind @join__field(graph: A)
  mail: String @join__field(graph: B) phone: String! @join__field(graph: B) card: String @join__field(graph: B, requires: "name")
}`

// conversation is a document for people with the answers of the two subgraphs, the first of
// which is the event of a subscription too.
type conversation struct{ name, document, a, b string }

// planned returns what runs the document, and a subscription for it.
func (c *conversation) planned(t *testing.T, g *Graph) map[string]*Call {
	t.Helper()
	text := map[string][]byte{"a": []byte(c.a), "b": []byte(c.b)}
	p := New(g, func(of *supergraph.Subgraph) Leg {
		return Leg{Subscribe: delivers(t, nil, c.a), Transport: answers(func(r *http.Request) (*http.Response, error) {
			return respond(r, text[of.Name]), nil
		})}
	}, nil)
	return map[string]*Call{"a query": mustCall(t, p, c.document, ""), "an event": mustCall(t, p, "subscription "+c.document, "")}
}

// listed returns n of what one returns for the numbers from 0 on, with commas between
// them.
func listed(n int, one func(i int) string) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(one(i))
	}
	return b.String()
}

// weighty returns documents whose results take the most memory for what they are, each
// by one part of the answers, and one as clients send them. Lists have n items, and
// long is a text of any length.
func weighty(n int, long string) []conversation {
	users := func(one func(i int) string) string { return `{"data":{"users":[` + listed(n, one) + `]}}` }
	user := func(i int) string { return fmt.Sprintf(`{"__typename":"User","id":"%d","name":"n"}`, i) }
	me := func(id, name, more string) string {
		return `{"data":{"me":{"__typename":"User","id":"` + id + `","name":"` + name + `"` + more + `}}}`
	}
	entities := func(n int, more string) string {
		return `{"data":{"_entities":[` + listed(n, func(int) string { return `{"__typename":"User",` + more + `}` }) + `]}}`
	}
	refused := func(errors string) string { return `{"errors":[` + errors + `],"data":{"_entities":[null]}}` }
	same := func(text string) string { return users(func(int) string { return text }) }
	const one, all, card = `{ me { name mail } }`, `{ users { name mail } }`, `{ users { name card } }`
	const nick, kind = `{ users { nick } }`, `{ users { a: kind b: kind c: kind } }`
	mails := entities(n, `"mail":"m"`)
	return []conversation{
		{"a common one", one, userAnswer, mailAnswer},
		{"a long text", one, me("1", long, ""), mailAnswer},
		{"a long text with an escape", one, me("1", `\n`+long, ""), mailAnswer},
		{"a long key", one, me(long, "n", ""), mailAnswer},
		{"a long key with an escape", one, me(`\n`+long, "n", ""), mailAnswer},
		{"a long text from the other", one, userAnswer, `{"data":{"_entities":[{"__typename":"User","mail":"` + long + `"}]}}`},
		{"many objects", all, users(user), mails},
		{"many objects with long keys", all, users(func(i int) string {
			return fmt.Sprintf(`{"__typename":"User","id":"%s%d","name":"n"}`, long[:300], i)
		}), mails},
		{"one object at many places", all, users(func(int) string { return user(1) }), mailAnswer},
		{"one object with a long key at many places", all, users(func(int) string {
			return `{"__typename":"User","id":"` + long[:1000] + `","name":"n"}`
		}), mailAnswer},
		{"objects that are left out", card, strings.TrimSuffix(users(func(i int) string {
			if i%2 == 0 {
				return fmt.Sprintf(`{"__typename":"User","id":"%d","name":null}`, i)
			}
			return user(i)
		}), "}") + `,"errors":[{"message":"m"}]}`, entities(n/2, `"card":"c"`)},
		{"numbers", `{ numbers }`, `{"data":{"numbers":[` + listed(10*n, func(int) string { return "1" }) + `]}}`, ``},

		{"members that nobody asked for", one, me("1", "n", ","+listed(10*n, func(i int) string { return fmt.Sprintf(`"a%d":1`, i) })), mailAnswer},
		{"names with an escape", one, me("1", "n", ","+listed(10*n, func(i int) string { return fmt.Sprintf(`"\na%d":1`, i) })), mailAnswer},
		{"objects that nobody asked for", one, me("1", "n", `,"l":[`+listed(10*n, func(int) string { return `{"a":{}}` })+`]`), mailAnswer},
		{"lists that nobody asked for", one, me("1", "n", `,"l":[`+listed(10*n, func(int) string { return `[]` })+`]`), mailAnswer},
		{"texts with an escape", one, me("1", "n", `,"l":[`+listed(10*n, func(int) string { return `"\n` + long[:33] + `"` })+`]`), mailAnswer},
		{"long texts with an escape", one, me("1", "n", `,"l":[`+listed(30, func(int) string { return `"\n` + long[:33_000] + `"` })+`]`), mailAnswer},
		{"a long name", one, me("1", "n", `,"`+long+`":1`), mailAnswer},
		{"a long name with an escape", one, me("1", "n", `,"\n`+long+`":1`), mailAnswer},
		{"extensions", one, strings.TrimSuffix(userAnswer, "}") + `,"extensions":{` + listed(10*n, func(i int) string { return fmt.Sprintf(`"a%d":1`, i) }) + `}}`, mailAnswer},

		{"many errors", one, userAnswer, refused(listed(10*n, func(int) string { return `{"message":"m","path":["_entities",0,"mail"]}` }))},
		{"an error with a long message", one, userAnswer, refused(`{"message":"` + long + `","path":["_entities",0,"mail"]}`)},
		{"an error with a long path", one, userAnswer, refused(`{"message":"m","path":["_entities",0,"` + long + `"]}`)},
		{"an answer that is no result", one, userAnswer, strings.Repeat("[", len(long))},

		{"no value where there has to be one", nick, same(`{"nick":null}`), ``},
		{"no value from the other", `{ users { phone } }`, users(user), entities(n, `"phone":null`)},
		{"no objects from the other", `{ users { phone } }`, users(user), `{"errors":[{"message":"m"}],"data":{"_entities":[` + listed(n, func(int) string { return "null" }) + `]}}`},
		{"no answer from the other", `{ users { phone } }`, users(user), ``},
		{"items that are no objects", nick, same(`true`), ``},
		{"objects of another type", nick, same(`{"__typename":"None"}`), ``},
		{"texts where there have to be numbers", `{ users { size } }`, same(`{"size":"` + long[:200] + `"}`), ``},
		{"a long text where there has to be a number", `{ me { size } }`, `{"data":{"me":{"size":"` + long + `"}}}`, ``},
		{"one with many escapes", `{ me { size } }`, `{"data":{"me":{"size":"` + strings.Repeat(`\"\u0001`, len(long)/8) + `"}}}`, ``},
		{"a long number where there has to be a text", `{ me { name } }`, `{"data":{"me":{"name":1` + strings.Repeat("0", len(long)) + `}}}`, ``},
		{"a long list where there has to be a text", `{ me { name } }`, `{"data":{"me":{"name":[` + listed(10*n, func(int) string { return `{"a":""}` }) + `]}}}`, ``},
		{"a long name of a type", nick, `{"data":{"users":[{"__typename":"` + long + `"}]}}`, ``},
		{"other values of an enum", kind, same(`{"a":"HIDDEN","b":"x","c":"PLAIN"}`), ``},
		{"a long value of an enum", kind, `{"data":{"users":[{"a":"` + long + `"}]}}`, ``},
		{"lists in lists with null", `{ rows }`, `{"data":{"rows":[` + listed(n, func(int) string { return `[null]` }) + `]}}`, ``},
	}
}

// TestResolveReservesFirst: whatever a result is made of is reserved before it is there,
// and while the client has the result, only that is.
func TestResolveReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector gives each small allocation a block of its own")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	// beside is what the engine and the transport have of their own for a result,
	// however large that is.
	const beside = 16 << 10
	graph := mustGraph(t, mustRead(t, compose(people, "a", "b")))
	for _, tt := range weighty(3000, strings.Repeat("x", 1<<20)) {
		for kind, c := range tt.planned(t, graph) {
			t.Run(tt.name+" for "+kind, func(t *testing.T) {
				r := newResolver(t)
				run := func(m *allocs.Ledger, next func(made *Result)) {
					t.Helper()
					if err := serve(t.Context(), r, c, graphql.NewResultBudget(1<<30, m), func(made *Result) error {
						next(made)
						return nil
					}); err != nil {
						t.Fatal(explained(err))
					}
					if m.Reserved != 0 {
						t.Errorf("%d bytes are reserved after it", m.Reserved)
					}
				}
				// The first times leave what the engine makes once.
				run(&allocs.Ledger{}, func(*Result) {})
				run(&allocs.Ledger{}, func(*Result) {})
				m := &allocs.Ledger{}
				m.Heap = allocs.Watch()
				run(m, func(made *Result) {
					m.Heap.Compare(m.Reserved)
					t.Logf("%d bytes of answers: %d reserved at most, and %d for the %d of the result", len(tt.a)+len(tt.b), m.Peak, m.Reserved, len(made.Text))
					if want := jsonval.AllocSize(int64(len(made.Text)), false); m.Reserved < want || m.Reserved > want*4/3+512 {
						t.Errorf("%d bytes are reserved while the client has the result, whose size is %d", m.Reserved, want)
					}
				})
				over := m.Heap.Over
				if c.opening != nil {
					// The event belongs to who sends it.
					over -= jsonval.AllocSize(int64(len(tt.a)), false)
				}
				if over > beside {
					t.Errorf("the heap was %d bytes above what was reserved", over)
				}
			})
		}
	}
}

// TestCallReserves: a request has reserved what it keeps of its plan, of its variables
// and of what it reads of the schema.
func TestCallReserves(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector gives each small allocation a block of its own")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	p := mustPlanner(t, mustRead(t, compose(accounts, "a", "b")), nil, nil)
	many := func(n int, field string) string {
		return listed(n, func(i int) string { return fmt.Sprintf("a%d: %s", i, field) })
	}
	numbers := `{"y":[1` + strings.Repeat(",1", 100_000) + `]}`
	for _, tt := range []struct{ name, document, values string }{
		{"a common one", `{ me { name mail } }`, ``},
		{"many fields", `{ me { ` + many(1000, "name") + ` } }`, ``},
		{"many requests", `{ ` + many(50, "me { name mail }") + ` }`, ``},
		{"a long variable", `query ($y: [Int]) { me(y: $y) { name mail(y: $y) } }`, numbers},
		{"a subscription with a long variable", `subscription ($y: [Int]) { me(y: $y) { name mail(y: $y) } }`, numbers},
		{"the schema", `{ ` + many(20, "__schema { types { name fields { name args { name } } } }") + ` }`, ``},
		{"many types", `{ ` + many(1000, `__type(name: "User") { name }`) + ` }`, ``},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := mustOperation(t, tt.document)
			var values []byte
			if tt.values != "" {
				values = []byte(tt.values)
			}
			plan := func(m *allocs.Ledger) (*Call, *graphql.Budget) {
				b := graphql.NewBudget(1<<30, m)
				c, err := p.Plan(t.Context(), o, values, wide(), b)
				if err != nil {
					t.Fatal(explained(err))
				}
				return c, b
			}
			// The first times leave what the engine makes once.
			plan(&allocs.Ledger{})
			plan(&allocs.Ledger{})
			m := &allocs.Ledger{}
			var b *graphql.Budget
			live := allocs.Held(func() any {
				var c *Call
				c, b = plan(m)
				return c
			})
			runtime.KeepAlive(o)
			runtime.KeepAlive(values)
			t.Logf("%d bytes are reserved for the %d that the request keeps", m.Reserved, live)
			// What the requests to subgraphs take is reserved before they are made.
			if reserved := m.Reserved - b.Used(); live > m.Reserved+2<<10 || reserved > 3*live+32<<10 {
				t.Errorf("%d bytes are reserved for the %d that the request keeps, and %d counted", m.Reserved, live, b.Used())
			}
			if b.Free(); m.Reserved != 0 {
				t.Errorf("%d bytes are reserved after Free", m.Reserved)
			}
		})
	}
}

// TestAnyLackOfMemory runs out of memory at each point where an operation asks
// for some, and ends with that and without anything held.
func TestAnyLackOfMemory(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(people, "a", "b")))
	for _, tt := range weighty(500, strings.Repeat("x", 100<<10)) {
		for kind, c := range tt.planned(t, graph) {
			t.Run(tt.name+" for "+kind, func(t *testing.T) {
				r, ended := newResolver(t), int64(0)
				all := &highest{}
				if err := serve(t.Context(), r, c, graphql.NewResultBudget(1<<30, all), func(*Result) error { return nil }); err != nil {
					t.Fatal(explained(err))
				}
				// The budget has some ahead where there is as much, so an operation that
				// takes little needs far less than its most.
				step, least := max(8<<10, all.most/50), all.most/2-32<<10
				for most := int64(0); ; most += step {
					m := &bank{most: most}
					var got client
					err := serve(t.Context(), r, c, graphql.NewResultBudget(1<<30, m), got.takes)
					if m.held != 0 {
						t.Fatalf("with %d bytes, %d are held after it", most, m.held)
					}
					if err == nil {
						if len(got.texts) != 1 || ended == 0 || most < least {
							t.Errorf("with %d of %d bytes there are %d results, after %d runs without one", most, all.most, len(got.texts), ended)
						}
						return
					}
					if ended++; !errors.Is(err, errNoMemory) || len(got.texts) > 0 {
						t.Fatalf("with %d of %d bytes it ends with %v, and %d results, want no memory", most, all.most, explained(err), len(got.texts))
					}
				}
			})
		}
	}
}

// TestNothingMoreIsSent ends an operation for an answer that is too large. The
// requests that are underway are over then, and no other one is sent, such as
// one for the next field of a mutation.
func TestNothingMoreIsSent(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	large := `{"data":{"set":{"__typename":"User","id":"1","name":"` + strings.Repeat("n", 1000) + `"}}}`
	t.Run("later", func(t *testing.T) {
		asked := 0
		c := mustCall(t, New(graph, func(*supergraph.Subgraph) Leg {
			return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) {
				asked++
				return respond(r, []byte(large)), nil
			})}
		}, nil), `mutation { set { name mail } b: set { name } }`, "")
		m := &bank{most: 1 << 20}
		_, err := c.Resolve(t.Context(), newResolver(t), graphql.NewResultBudget(1000, m))
		if ends(t, err, graphql.CodeResult, m); asked != 1 {
			t.Errorf("%d requests are sent, want 1 of %d", asked, c.Requests)
		}
	})
	t.Run("underway", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var over error
			c := mustCall(t, New(graph, func(of *supergraph.Subgraph) Leg {
				return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) {
					if of.Name == "a" {
						return respond(r, []byte(`{"data":{"x":{"__typename":"User","id":"1"},"y":{"__typename":"User","id":"2"}}}`)), nil
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					if strings.Contains(string(body), `"id":"1"`) {
						<-r.Context().Done()
						over = r.Context().Err()
						return nil, over
					}
					synctest.Wait()
					return respond(r, []byte(large)), nil
				})}
			}, nil), `{ x: me { mail } y: me { mail } }`, "")
			m := &bank{most: 1 << 20}
			_, err := c.Resolve(t.Context(), newResolver(t), graphql.NewResultBudget(1000, m))
			if ends(t, err, graphql.CodeResult, m); !errors.Is(over, context.Canceled) {
				t.Errorf("the other request ends with %v, want %v", over, context.Canceled)
			}
		})
	})
}

// scales is a Memory that compares what it holds with what is in use.
type scales struct {
	t                   *testing.T
	held, calls, before int64
	// last is the call that comes when all of a result is written, 0 for none
	// that is known.
	last int64
}

func (s *scales) Reserve(n int64) error {
	s.held += n
	if s.calls++; s.calls == s.last {
		s.weigh("the result is written")
	}
	return nil
}

func (s *scales) Release(n int64) { s.held -= n }

// weigh wants that s holds at least what is in use since before, and no more
// than some times of that.
func (s *scales) weigh(when string) {
	if s.last == 0 {
		return
	}
	took := inUse() - s.before
	s.t.Logf("when %s it takes %d bytes, and %d are held", when, took, s.held)
	if took > s.held || s.held > 3*took {
		s.t.Errorf("when %s it takes %d bytes, and %d are held", when, took, s.held)
	}
}

// TestMemoryIsEnough makes large results, and compares what is held for them
// with what they take: when an answer is in memory with the request that is
// made of it, and when the result is.
func TestMemoryIsEnough(t *testing.T) {
	const users = 5000
	list := func(id func(i int) int, more string) string {
		var b strings.Builder
		for i := range users {
			fmt.Fprintf(&b, `,{"__typename":"User","id":"%d"%s}`, id(i), more)
		}
		return `{"data":{"users":[` + b.String()[1:] + `]}}`
	}
	mails := func(n int, mail string) string {
		return `{"data":{"_entities":[` + strings.TrimSuffix(strings.Repeat(`{"__typename":"User",`+mail+`},`, n), ",") + `]}}`
	}
	own := func(i int) int { return i }
	long := strings.Repeat("long", 50)
	strict := strings.NewReplacer("[User!]", "[User]", "mail(x: Int = 5, y: [Int]): String", "mail(x: Int = 5, y: [Int]): String!").Replace(accounts)
	for _, tc := range []struct{ name, sdl, document, a, b string }{
		{"entities", accounts, `{ users { name mail } }`, list(own, `,"name":"n"`), mails(users, `"mail":"m"`)},
		{"entities with long texts", accounts, `{ users { name mail } }`, list(own, `,"name":"`+long+`"`), mails(users, `"mail":"`+long+`"`)},
		{"entities with many fields", accounts, `{ users { mail b: mail c: mail d: mail e: mail f: mail } }`, list(own, ``), mails(users, `"mail":"m","b":"m","c":"m","d":"m","e":"m","f":"m"`)},
		{"one entity", accounts, `{ users { name mail } }`, list(func(int) int { return 0 }, `,"name":"n"`), mails(1, `"mail":"m"`)},
		{"some entities", accounts, `{ users { name mail } }`, list(func(i int) int { return i % 100 }, `,"name":"n"`), mails(100, `"mail":"m"`)},
		{"entities without an answer", accounts, `{ users { name mail } }`, list(own, `,"name":"n"`), ``},
		{"entities that need one", strict, `{ users { name mail } }`, list(own, `,"name":"n"`), ``},
		{"numbers", numbers, `{ numbers }`, `{"data":{"numbers":[1` + strings.Repeat(",1", 50_000) + `]}}`, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := map[string][]byte{"a": []byte(tc.a), "b": []byte(tc.b)}
			m := &scales{t: t}
			c := mustCall(t, New(mustGraph(t, mustRead(t, compose(tc.sdl, "a", "b"))), func(of *supergraph.Subgraph) Leg {
				return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) {
					if of.Name == "b" {
						m.weigh("the second request is sent")
					}
					if len(text[of.Name]) == 0 {
						return nil, errors.New("it is down")
					}
					return respond(r, text[of.Name]), nil
				})}
			}, nil), tc.document, "")
			r := newResolver(t)
			run := func() {
				t.Helper()
				m.calls = 0
				b := graphql.NewResultBudget(1<<30, m)
				made, err := c.Resolve(t.Context(), r, b)
				if err != nil {
					t.Fatal(explained(err))
				}
				runtime.KeepAlive(made)
				b.Free()
			}
			// What the first runs leave in the pools of the engine is not of a
			// result.
			run()
			run()
			m.last, m.before = m.calls, inUse()
			run()
		})
	}
}
