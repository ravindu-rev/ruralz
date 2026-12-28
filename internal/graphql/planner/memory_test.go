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
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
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
// error for each of them, which can take more memory than the object.
func TestMissingValues(t *testing.T) {
	const users = 1000
	var all strings.Builder
	for i := range users {
		fmt.Fprintf(&all, `,{"__typename":"User","id":"%d"}`, i)
	}
	// holds returns the most that an operation holds at a time, for users whose
	// mail has the type mail.
	holds := func(mail, answer string) int64 {
		t.Helper()
		sdl := strings.NewReplacer("[User!]", "[User]", "mail(x: Int = 5, y: [Int]): String", "mail(x: Int = 5, y: [Int]): "+mail).Replace(accounts)
		p := New(mustGraph(t, mustRead(t, compose(sdl, "a", "b"))), func(of *supergraph.Subgraph) Leg {
			return Leg{Transport: answers(func(r *http.Request) (*http.Response, error) {
				switch {
				case of.Name == "a":
					return respond(r, []byte(`{"data":{"users":[`+all.String()[1:]+`]}}`)), nil
				case answer == "":
					return nil, errors.New("it is down")
				default:
					return respond(r, []byte(answer)), nil
				}
			})}
		}, nil)
		m := &highest{}
		if _, err := mustCall(t, p, `{ users { mail } }`, "").Resolve(t.Context(), newResolver(t), graphql.NewResultBudget(1<<20, m)); err != nil {
			t.Fatal(explained(err))
		}
		return m.most
	}
	for name, answer := range map[string]string{
		"no answer":   "",
		"no entities": `{"errors":[{"message":"m"}],"data":{"_entities":[` + strings.Repeat("null,", users-1) + `null]}}`,
	} {
		// The path of each error has three steps.
		more, want := holds("String!", answer)-holds("String", answer), int64(users*(faultBytes+3*stepBytes))
		if step := int64(32 << 10); more < want-step || more > want+step {
			t.Errorf("with %s the operation holds %d bytes more where there must be a value, want %d", name, more, want)
		}
	}
}

// highest is a Memory that knows how much it has had at a time.
type highest struct{ held, most int64 }

func (h *highest) Reserve(n int64) error {
	h.held += n
	h.most = max(h.most, h.held)
	return nil
}

func (h *highest) Release(n int64) { h.held -= n }

// TestAnyLackOfMemory runs out of memory at each point where an operation asks
// for some, and ends with that and without anything held.
func TestAnyLackOfMemory(t *testing.T) {
	users := func(more string) string {
		var b strings.Builder
		for i := range 500 {
			fmt.Fprintf(&b, `,{"__typename":"User",%s"id":"%d"}`, more, i)
		}
		return "[" + b.String()[1:] + "]"
	}
	sdl := strings.Replace(accounts, "type Subscription @join__type(graph: A) { ", "type Subscription @join__type(graph: A) { users: [User!] ", 1)
	first := `{"data":{"users":` + users(`"name":"some name",`) + `}}`
	second := `{"errors":[{"message":"m"}],"data":{"_entities":` + users(`"mail":"some mail",`) + `}}`
	p := New(mustGraph(t, mustRead(t, compose(sdl, "a", "b"))), func(of *supergraph.Subgraph) Leg {
		answer := map[string]string{"a": first, "b": second}[of.Name]
		return Leg{Subscribe: delivers(t, nil, first), Transport: answers(func(r *http.Request) (*http.Response, error) {
			return respond(r, []byte(answer)), nil
		})}
	}, nil)
	for kind, document := range map[string]string{"a query": `{ users { name mail } }`, "an event": `subscription { users { name mail } }`} {
		t.Run(kind, func(t *testing.T) {
			c, r := mustCall(t, p, document, ""), newResolver(t)
			ended := 0
			for most := int64(0); ; most += 32 << 10 {
				m := &bank{most: most}
				var got client
				err := serve(t.Context(), r, c, graphql.NewResultBudget(1<<20, m), got.takes)
				if m.held != 0 {
					t.Fatalf("with %d bytes, %d are held after it", most, m.held)
				}
				if err == nil {
					if len(got.texts) != 1 || ended < 15 {
						t.Errorf("with %d bytes there are %d results, after %d runs without one", most, len(got.texts), ended)
					}
					return
				}
				if ended++; !errors.Is(err, errNoMemory) || len(got.texts) > 0 {
					t.Fatalf("with %d bytes it ends with %v, and %d results, want no memory", most, explained(err), len(got.texts))
				}
			}
		})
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
