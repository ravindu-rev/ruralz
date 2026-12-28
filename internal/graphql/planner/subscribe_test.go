// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

// delivers returns the Subscribe of a Leg whose subgraph has the events, and
// then ends with err. It checks that no event is sent after an error of next,
// and that the subscription ends with that.
func delivers(t testing.TB, err error, events ...string) subscribing {
	return func(_ context.Context, _ []byte, next func([]byte) error) error {
		for _, event := range events {
			if no := next([]byte(event)); no != nil {
				if again := next([]byte(event)); !errors.Is(again, no) {
					t.Errorf("another event gives %v, want %v", again, no)
				}
				return errors.New("closed")
			}
		}
		return err
	}
}

// TestSubscriptions runs subscriptions, each event of which the other
// subgraphs add to.
func TestSubscriptions(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-three"))
	w := newWorld(t, s)
	var opened []string
	p := New(mustGraph(t, s), func(g *supergraph.Subgraph) Leg {
		return Leg{Transport: w, Subscribe: func(_ context.Context, request []byte, next func([]byte) error) error {
			i := slices.IndexFunc(s.Subgraphs, func(of supergraph.Subgraph) bool { return of.Name == g.Name })
			opened = append(opened, g.Name+" "+string(request))
			for range 3 {
				if err := next(w.answer(i, request)); err != nil {
					return err
				}
			}
			return nil
		}}
	}, nil)
	const document = `subscription { lent { id book { title } borrower { name email } } }`
	c := mustCall(t, p, document, "")
	if c.Requests != 2 || !slices.Equal(c.Subgraphs, []int{0, 1, 2}) {
		t.Errorf("Plan takes %d requests for an event, of the subgraphs %v", c.Requests, c.Subgraphs)
	}
	var out client
	if err := c.Subscribe(t.Context(), newResolver(t), room(), out.takes); err != nil {
		t.Fatal(err)
	}
	want := `{"data":` + string(w.result(t, document, "")) + `}`
	if len(out.texts) != 3 {
		t.Errorf("the client has the results %q", out.texts)
	}
	for _, got := range out.texts {
		if !same(t, []byte(got), []byte(want)) {
			t.Errorf("an event has the result %s, want %s", got, want)
		}
	}
	for _, f := range w.faults {
		t.Error(f)
	}
	if want := `loans {"query":"subscription{lent {id book {__typename isbn} borrower {__typename id}}}"}`; !slices.Equal(opened, []string{want}) {
		t.Errorf("the subscription is opened by %q, want %q", opened, want)
	}
}

// withSubscriptions returns the supergraph sdl of a draft with subscriptions to
// each of the fields for queries that one subgraph alone resolves, or false
// for none.
func withSubscriptions(sdl string) (string, bool) {
	_, query, _ := strings.Cut(sdl, "type Query ")
	query, _, _ = strings.Cut(query, "\n}\n")
	head, fields, _ := strings.Cut(query, " {\n")
	var own []string
	for f := range strings.SplitSeq(fields, "\n") {
		if strings.Count(f, "@join__field(graph:") == 1 {
			own = append(own, f)
		}
	}
	sdl = strings.Replace(sdl, "{ query: Query", "{ subscription: Subscription query: Query", 1)
	return sdl + "type Subscription " + head + " {\n" + strings.Join(own, "\n") + "\n}\n", len(own) > 0
}

// TestSubscriptionsAnswer checks the plans of generated subscriptions on
// generated supergraphs by running them: the subgraphs are asked only for what
// they know, and the result for an event is the one of a service that has the
// whole graph. Few are refused.
func TestSubscriptionsAnswer(t *testing.T) {
	r := newResolver(t)
	_, values := variables()
	var all, added int
	var refused []string
	for seed := range 100 {
		sdl, some := withSubscriptions(newDraft(rand.New(rand.NewPCG(uint64(seed), 1)), false).sdl()) //nolint:gosec // The seeds are fixed, so that each run has the same supergraphs.
		if !some {
			continue
		}
		s := mustRead(t, sdl)
		w := newWorld(t, s)
		p := New(mustGraph(t, s), func(g *supergraph.Subgraph) Leg {
			i := slices.IndexFunc(s.Subgraphs, func(of supergraph.Subgraph) bool { return of.Name == g.Name })
			return Leg{Transport: w, Subscribe: func(_ context.Context, request []byte, next func([]byte) error) error {
				return next(w.answer(i, request))
			}}
		}, nil)
		for i := range 10 {
			all++
			a := &asker{r: rand.New(rand.NewPCG(uint64(seed), uint64(i)+2)), types: w.whole} //nolint:gosec // The seeds are fixed, so that each run has the same operations.
			document := a.subscription(4)
			c, err := p.Plan(t.Context(), mustOperation(t, document), []byte(values), wide(), memory())
			var e *graphql.Error
			if errors.As(err, &e) && e.Code == graphql.CodeRefused && e.Message == messageNoPlan {
				refused = append(refused, explained(err))
				continue
			}
			if err != nil {
				t.Fatalf("Plan(%s) = %v\n%s", document, explained(err), sdl)
			}
			if c.Requests > 0 {
				added++
			}
			w.faults = nil
			var out client
			if err := c.Subscribe(t.Context(), r, room(), out.takes); err != nil || len(out.texts) != 1 {
				t.Fatalf("%s has the results %q, %v\n%s", document, out.texts, explained(err), sdl)
			}
			if want := `{"data":` + string(w.result(t, document, values)) + `}`; !same(t, []byte(out.texts[0]), []byte(want)) || len(w.faults) > 0 {
				t.Fatalf("%s has the result %s, want %s, with the faults %q\n%s", document, out.texts[0], want, w.faults, sdl)
			}
		}
	}
	if all < 900 || added < 200 || len(refused) > all*3/100 {
		t.Errorf("%d of %d subscriptions ask others for their events, and %d are refused:\n%s", added, all, len(refused), strings.Join(refused, "\n"))
	}
}

// TestSubscriptionsShareNothing runs equal subscriptions at the same moment.
// Each has one of its own at the subgraph, and the requests for what others
// add to its events are its own.
func TestSubscriptionsShareNothing(t *testing.T) {
	eachItsOwn(t, `subscription { me { name mail } }`)
}

// TestEvents gives a client the results for the events of a subgraph: their
// data with what the other subgraph adds, and their errors before those of
// that.
func TestEvents(t *testing.T) {
	const user = `{"me":{"__typename":"User","id":"1","name":"n"}}`
	for _, tc := range []struct{ name, document, answer, event, want string }{
		{"data", `subscription { me { name } }`, ``, `{"data":` + user + `}`, `{"data":{"me":{"name":"n"}}}`},
		{"data that another subgraph adds to", `subscription { me { name mail } }`, mailAnswer, `{"data":` + user + `}`, userResult},
		{"errors with it", `subscription { me { name } }`, ``, `{"errors":[{"message":"m","path":["me","name"]}],"data":{"me":{"name":null}}}`, `{"errors":[{"message":"m","path":["me","name"]}],"data":{"me":{"name":null}}}`},
		{"errors after it", `subscription { me { name } }`, ``, ` { "data" : {"me":null} , "errors" : [ {"message":"m"} ] } `, `{"errors":[{"message":"m","path":["me"]}],"data":{"me":null}}`},
		{
			"errors of both", `subscription { me { name mail } }`, `{"errors":[{"message":"no mail","path":["_entities",0,"mail"]}],"data":{"_entities":[null]}}`, `{"errors":[{"message":"m","path":["me","name"]}],"data":` + user + `}`,
			`{"errors":[{"message":"m","path":["me","name"]},{"message":"no mail","path":["me","mail"]}],"data":{"me":{"name":"n","mail":null}}}`,
		},
		{"errors alone", `subscription { me { name mail } }`, ``, `{"errors":[{"message":"m"}]}`, `{"errors":[{"message":"m","path":["me"]}],"data":null}`},
		{"errors without data", `subscription { me { name mail } }`, ``, `{"errors":[{"message":"m"}],"data":null}`, `{"errors":[{"message":"m","path":["me"]}],"data":null}`},
		{"no errors", `subscription { me { name } }`, ``, `{"errors":[],"data":` + user + `}`, `{"data":{"me":{"name":"n"}}}`},
		{"null for errors", `subscription { me { name } }`, ``, `{"errors":null,"data":` + user + `,"extensions":{"a":1}}`, `{"data":{"me":{"name":"n"}}}`},
		{"no data", `subscription { me { name } }`, ``, `{"data":null}`, `{"data":{"me":null}}`},
		{"a member twice", `subscription { me { name } }`, ``, `{"data":{"me":{"name":"a","name":"b"}}}`, `{"data":{"me":{"name":"a"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mustCall(t, fixed(t, ``, tc.answer, delivers(t, nil, tc.event, tc.event)), tc.document, "")
			var out client
			if err := c.Subscribe(t.Context(), newResolver(t), room(), out.takes); err != nil || !slices.Equal(out.texts, []string{tc.want, tc.want}) {
				t.Errorf("the event %s has the results %q, %v\nwant %s twice", tc.event, out.texts, explained(err), tc.want)
			}
		})
	}
}

// TestSubscribeEnds says how a subscription is over, and has given only whole
// results by then.
func TestSubscribeEnds(t *testing.T) {
	reset := errors.New("connection reset")
	for _, tc := range []struct {
		name, answer string
		err          error
		event        string
		// results is how many there are, and cause what the error of an event
		// is for.
		results        int
		message, cause string
	}{
		{name: "the subgraph completes it", answer: mailAnswer, event: userAnswer, results: 1},
		{name: "the subgraph fails", answer: mailAnswer, event: userAnswer, results: 1, err: reset},
		{name: "an event that is no JSON", event: `{"data":{}`, message: messageEvent, cause: "jsonval: unexpected end of input at offset 10"},
		{name: "more than one value", event: `{"data":{}}{}`, message: messageEvent, cause: "jsonval: invalid character after top-level value at offset 11"},
		{name: "no object", event: `[{"data":{}}]`, message: messageEvent, cause: "it is no JSON object with data or errors"},
		{name: "neither data nor errors", event: `{"errors":null,"extensions":{"data":{}}}`, message: messageEvent, cause: "it is no JSON object with data or errors"},
		{name: "data that is no object", event: `{"data":[]}`, message: messageEvent, cause: "its data is no JSON object"},
		{name: "errors that are no list", event: `{"data":{},"errors":{"message":"m"}}`, message: messageEvent, cause: "its errors are no list"},
		{name: "answers that do not fit", answer: `{"data":{"_entities":[{"__typename":"User","name":{"n":1},"mail":"m"}]}}`, event: userAnswer, message: messageMerge, cause: `subgraph "b": the answer does not fit at "me"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mustCall(t, fixed(t, ``, tc.answer, delivers(t, tc.err, tc.event)), `subscription { me { name mail } }`, "")
			var out client
			err := c.Subscribe(t.Context(), newResolver(t), room(), out.takes)
			if len(out.texts) != tc.results {
				t.Errorf("Subscribe gives %q, want %d results", out.texts, tc.results)
			}
			if tc.message == "" {
				if !errors.Is(err, tc.err) {
					t.Errorf("Subscribe = %v, want %v", err, tc.err)
				}
				return
			}
			var e *graphql.Error
			if !errors.As(err, &e) || e.Code != graphql.CodeResult || e.Message != tc.message || !strings.HasPrefix(e.Cause.Error(), tc.cause) {
				t.Errorf("Subscribe = %v, want %s %s for %s", explained(err), graphql.CodeResult, tc.message, tc.cause)
			}
		})
	}
}

// TestSubscriptionErrors ends a subscription with errors of the subgraph. The
// client gets a list of what it may see of them, whose bytes are taken until
// the caller frees them.
func TestSubscriptionErrors(t *testing.T) {
	const list = `[{"message":"m"},{"message":"n"}]`
	for _, tc := range []struct{ name, errors, want, cause string }{
		{name: "errors", errors: ` [ {"message":"k_1"} , {"path":["me","name"],"message":"no name"} ] `, want: `[{"message":"k_1","path":["me"]},{"message":"no name","path":["me","name"]}]`},
		{name: "none", errors: `[ ]`, cause: "there is no error among them"},
		{name: "no list", errors: `{"message":"m"}`, cause: "its errors are no list"},
		{name: "no JSON", errors: `[{"message":m}]`, cause: "jsonval: invalid character at start of value"},
		{name: "nothing", errors: ``, cause: "jsonval: unexpected end of input"},
		{name: "two lists", errors: list + list, cause: "jsonval: invalid character after top-level value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := fmt.Errorf("the socket: %w", &Errors{List: []byte(tc.errors)})
			c := mustCall(t, fixed(t, ``, ``, delivers(t, sent, userAnswer)), `subscription { me { name } }`, "")
			var out client
			m := &bank{most: 1 << 20}
			b := graphql.NewEventBudget(1<<20, m)
			err := c.Subscribe(t.Context(), newResolver(t), b, out.takes)
			if len(out.texts) != 1 {
				t.Errorf("the client has the results %q, want one", out.texts)
			}
			var last *Errors
			var e *graphql.Error
			switch {
			case tc.cause != "":
				if !errors.As(err, &e) || e.Code != graphql.CodeResult || e.Message != messageErrors || !strings.HasPrefix(e.Cause.Error(), tc.cause) || m.held != 0 {
					t.Errorf("Subscribe = %v, with %d bytes held, want %s for %s with none", explained(err), m.held, messageErrors, tc.cause)
				}
			case !errors.As(err, &last) || string(last.List) != tc.want || errors.Is(err, sent):
				t.Errorf("Subscribe = %v with %v, want the errors %s", err, last, tc.want)
			case m.held < int64(len(tc.want)) || b.Used() != int64(len(tc.want)):
				t.Errorf("%d bytes are held and %d taken for the list, want its %d", m.held, b.Used(), len(tc.want))
			default:
				if b.Free(); m.held != 0 {
					t.Errorf("%d bytes are held after it", m.held)
				}
			}
		})
	}

	const want = `[{"message":"m","path":["me"]},{"message":"n","path":["me"]}]`
	c := mustCall(t, fixed(t, ``, ``, delivers(t, &Errors{List: []byte(list)})), `subscription { me { name } }`, "")
	for over := range 2 {
		m := &bank{most: 1 << 20}
		err := c.Subscribe(t.Context(), newResolver(t), graphql.NewEventBudget(int64(len(want)-over), m), nil)
		var last *Errors
		var e *graphql.Error
		if over == 0 && (!errors.As(err, &last) || string(last.List) != want) {
			t.Errorf("with room for the errors Subscribe = %v, want %s", explained(err), want)
		}
		if over == 1 && (!errors.As(err, &e) || e.Code != graphql.CodeChunk || m.held != 0) {
			t.Errorf("with one byte less Subscribe = %v, with %d bytes held, want the error %s with none", explained(err), m.held, graphql.CodeChunk)
		}
	}
}

// TestSubscribeStops ends a subscription on the side of the client.
func TestSubscribeStops(t *testing.T) {
	const event = `{"data":{"me":{"name":"n"}}}`
	const document = `subscription { me { name } }`
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	plan := func(document string, subscribe subscribing) *Call {
		t.Helper()
		return mustCall(t, New(graph, func(*supergraph.Subgraph) Leg { return Leg{Subscribe: subscribe} }, nil), document, "")
	}
	r, gone := newResolver(t), errors.New("the client is gone")
	c := plan(document, delivers(t, nil, event, event, event))
	for after := range 2 {
		var out client
		if err := c.Subscribe(t.Context(), r, room(), func(made *Result) error {
			if len(out.texts) == after {
				return gone
			}
			return out.takes(made)
		}); !errors.Is(err, gone) || len(out.texts) != after {
			t.Errorf("Subscribe = %v after %d results, want what the client returns after %d", err, len(out.texts), after)
		}
	}

	ctx, end := context.WithCancel(t.Context())
	var out client
	over := plan(document, func(ctx context.Context, _ []byte, next func([]byte) error) error {
		if err := next([]byte(event)); err != nil {
			return err
		}
		end()
		for _, late := range []string{event, `{"errors":[{"message":"m"}]}`} {
			if err := next([]byte(late)); !errors.Is(err, context.Canceled) {
				t.Errorf("an event after the end = %v", err)
			}
		}
		return ctx.Err()
	})
	if err := over.Subscribe(ctx, r, room(), out.takes); !errors.Is(err, context.Canceled) || len(out.texts) != 1 {
		t.Errorf("Subscribe gives %q, %v, want one result", out.texts, err)
	}
	if err := over.Subscribe(ctx, r, room(), out.takes); !errors.Is(err, context.Canceled) || len(out.texts) != 1 {
		t.Errorf("Subscribe once the request is over = %v", err)
	}

	if err := plan(document, nil).Subscribe(t.Context(), r, room(), out.takes); !errors.Is(err, errNoSubscriptions) || !strings.Contains(err.Error(), `subgraph "a"`) {
		t.Errorf("Subscribe at a subgraph that takes no subscriptions = %v", err)
	}
	if err := plan(`{ me { name } }`, delivers(t, nil)).Subscribe(t.Context(), r, room(), out.takes); !errors.Is(err, errNoSubscription) {
		t.Errorf("Subscribe for a query = %v", err)
	}
	if made, err := c.Resolve(t.Context(), r, room()); !errors.Is(err, errSubscription) || made != nil {
		t.Errorf("Resolve for a subscription = %v, %v", made, err)
	}
	if len(out.texts) != 1 {
		t.Errorf("the client has %q of what does not run", out.texts)
	}
}
