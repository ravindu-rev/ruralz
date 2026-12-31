// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// caller is the key of a context for the credentials of who runs an operation.
type caller struct{}

// by returns the context of an operation of someone.
func by(t testing.TB, who string) context.Context {
	return context.WithValue(t.Context(), caller{}, who)
}

// gate holds the requests to the subgraphs of accounts until it is opened. No
// two of its answers are the same: each names the Route that the request is
// for and the credentials that it has, with a number.
type gate struct {
	mu    sync.Mutex
	asked int
	held  []chan struct{}
}

// wait returns the answer to a request in ctx, once the gate is opened.
func (g *gate) wait(ctx context.Context, route string) (string, error) {
	open := make(chan struct{})
	g.mu.Lock()
	g.asked++
	answer := fmt.Sprintf("%s %v %d", route, ctx.Value(caller{}), g.asked)
	g.held = append(g.held, open)
	g.mu.Unlock()
	select {
	case <-open:
		return answer, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// open lets go all requests that are there once nothing in the bubble of the
// test goes on without that, and returns how many they are.
func (g *gate) open() int {
	synctest.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	n := len(g.held)
	for _, open := range g.held {
		close(open)
	}
	g.held = nil
	return n
}

// legs are those of a Route whose requests all wait at g.
func (g *gate) legs(route string) func(*supergraph.Subgraph) Leg {
	return func(of *supergraph.Subgraph) Leg {
		return Leg{
			Transport: answers(func(r *http.Request) (*http.Response, error) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				answer, err := g.wait(r.Context(), route)
				if err != nil {
					return nil, err
				}
				switch {
				case of.Name == "b":
					answer = `{"_entities":[{"__typename":"User","mail":"` + answer + `"}]}`
				case strings.Contains(string(body), `"mutation`):
					answer = `{"set":{"__typename":"User","id":"1","name":"` + answer + `"}}`
				default:
					answer = `{"me":{"__typename":"User","id":"1","name":"` + answer + `"}}`
				}
				return respond(r, []byte(`{"data":`+answer+`}`)), nil
			}),
			Subscribe: func(ctx context.Context, _ []byte, next func([]byte) error) error {
				answer, err := g.wait(ctx, route)
				if err != nil {
					return err
				}
				return next([]byte(`{"data":{"me":{"__typename":"User","id":"1","name":"` + answer + `"}}}`))
			},
		}
	}
}

// eachItsOwn runs an operation over accounts twice at the same moment, and
// holds the requests until those of both are there. So each has requests of
// its own, though they are the same to the byte, and a result that is made of
// the answers to these.
func eachItsOwn(t *testing.T, document string) {
	for _, tc := range []struct {
		name            string
		routes, callers [2]string
	}{
		{"with different credentials", [2]string{"route", "route"}, [2]string{"ann", "ben"}},
		{"with the same credentials", [2]string{"route", "route"}, [2]string{"ann", "ann"}},
		{"on two Routes", [2]string{"route", "other"}, [2]string{"ann", "ann"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &gate{}
				graph, cache, r := mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), NewCache(CacheBytes, 1, nil), newResolver(t)
				planners := map[string]*Planner{}
				var clients [2]client
				for i := range clients {
					route := tc.routes[i]
					if planners[route] == nil {
						planners[route] = New(graph, g.legs(route), cache)
					}
					c := mustCall(t, planners[route], document, "")
					go func() {
						if err := serve(by(t, tc.callers[i]), r, c, room(), clients[i].takes); err != nil {
							t.Errorf("operation %d: %v", i, err)
						}
					}()
				}
				for turn := range 2 {
					if n := g.open(); n != 2 {
						t.Errorf("%d requests are there in turn %d, want one of each operation", n, turn)
					}
				}
				synctest.Wait()
				seen := map[string]bool{}
				for i := range clients {
					var got struct{ Data map[string]map[string]string }
					text := strings.Join(clients[i].texts, "")
					if err := json.Unmarshal([]byte(text), &got); err != nil {
						t.Fatalf("operation %d has the result %s: %v", i, text, err)
					}
					for _, user := range got.Data {
						for _, field := range []string{"name", "mail"} {
							answer := user[field]
							if !strings.HasPrefix(answer, tc.routes[i]+" "+tc.callers[i]+" ") {
								t.Errorf("operation %d has %s of the request %q, which is not its own", i, field, answer)
							}
							if seen[answer] {
								t.Errorf("the request %q gives more than one answer", answer)
							}
							seen[answer] = true
						}
					}
				}
				if len(seen) != 4 {
					t.Errorf("the results have the answers of %d requests, want 4", len(seen))
				}
			})
		})
	}
}

// TestOperationsShareNothing runs equal operations at the same moment.
func TestOperationsShareNothing(t *testing.T) {
	for name, document := range map[string]string{
		"queries":   `{ me { name mail } }`,
		"mutations": `mutation { set { name mail } }`,
	} {
		t.Run(name, func(t *testing.T) { eachItsOwn(t, document) })
	}
}

// trigger is what the engine starts for a subscription. It counts how often.
type trigger struct {
	resolve.SubscriptionDataSource
	mu     sync.Mutex
	starts int
}

// Start implements resolve.SubscriptionDataSource.
func (s *trigger) Start(_ *resolve.Context, _ http.Header, _ []byte, updater resolve.SubscriptionUpdater) error {
	s.mu.Lock()
	s.starts++
	s.mu.Unlock()
	updater.Update([]byte(`{"data":{"me":{"name":"n"}}}`), nil)
	return nil
}

// stream takes what the engine writes for a subscription.
type stream struct{ bytes.Buffer }

func (*stream) Flush() error     { return nil }
func (*stream) Complete()        {}
func (*stream) Heartbeat() error { return nil }
func (*stream) Error([]byte)     {}

// TestEngineShares says what the engine shares between operations of equal
// input, and that each of the two things in the context of a Call keeps apart
// what it is for: the hash that no other operation has all of it, and the
// options what a query has, whatever the hash. With neither, two operations
// have one request, one result, or one subscription.
func TestEngineShares(t *testing.T) {
	of := func(ctx context.Context, c *Call) *resolve.Context { return c.context(ctx, nil, room()) }
	plain := func(ctx context.Context, c *Call) *resolve.Context { return resolve.NewContext(of(ctx, c).Context()) } //nolint:contextcheck // of derives it from ctx.
	contexts := []struct {
		name string
		of   func(ctx context.Context, c *Call) *resolve.Context
	}{
		{"of a Call", of},
		{"with its options alone", func(ctx context.Context, c *Call) *resolve.Context {
			own := plain(ctx, c)
			own.ExecutionOptions = of(ctx, c).ExecutionOptions
			return own
		}},
		{"with its hash alone", func(ctx context.Context, c *Call) *resolve.Context {
			own := plain(ctx, c)
			own.SubgraphHeadersBuilder = of(ctx, c).SubgraphHeadersBuilder
			return own
		}},
		{"with neither", plain},
	}
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	for _, tc := range []struct {
		name string
		// run has the engine run c, and returns once it is over.
		run func(r *resolve.Resolver, ctx *resolve.Context, c *Call) error
		// requests is how many both have with each of the contexts.
		requests [4]int
	}{
		{"requests", func(r *resolve.Resolver, ctx *resolve.Context, c *Call) error {
			_, err := r.ResolveGraphQLResponse(ctx, c.response, nil, io.Discard)
			return err
		}, [4]int{2, 2, 2, 1}},
		{"results", func(r *resolve.Resolver, ctx *resolve.Context, c *Call) error {
			_, err := r.ArenaResolveGraphQLResponse(ctx, c.response, io.Discard)
			return err
		}, [4]int{2, 2, 2, 1}},
	} {
		for i, with := range contexts {
			t.Run(tc.name+" "+with.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					g := &gate{}
					c, r := mustCall(t, New(graph, g.legs("route"), nil), `{ me { name } }`, ""), newResolver(t)
					for range 2 {
						go func() {
							if err := tc.run(r.engine, with.of(t.Context(), c), c); err != nil {
								t.Error(err)
							}
						}()
					}
					if n := g.open(); n != tc.requests[i] {
						t.Errorf("two operations have %d requests, want %d", n, tc.requests[i])
					}
					synctest.Wait()
				})
			})
		}
	}
	for i, want := range [4]int{2, 1, 2, 1} {
		t.Run("subscriptions "+contexts[i].name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := mustCall(t, New(graph, (&gate{}).legs("route"), nil), `subscription { me { name } }`, "")
				source := &trigger{SubscriptionDataSource: &graphql_datasource.SubscriptionSource{}}
				subscription := &resolve.GraphQLSubscription{Response: c.response, Trigger: resolve.GraphQLSubscriptionTrigger{
					Source: source, InputTemplate: template(`{"body":{"query":"subscription{me {name}}"}}`),
					PostProcessing: resolve.PostProcessingConfiguration{SelectResponseDataPath: []string{"data"}, SelectResponseErrorsPath: []string{"errors"}},
				}}
				ctx, end := context.WithCancel(t.Context())
				r := newResolver(t)
				for range 2 {
					go func() {
						if err := r.engine.ResolveGraphQLSubscription(contexts[i].of(ctx, c), subscription, &stream{}, nil); err != nil {
							t.Error(err)
						}
					}()
				}
				synctest.Wait()
				if source.starts != want {
					t.Errorf("two operations have %d subscriptions, want %d", source.starts, want)
				}
				end()
				synctest.Wait()
			})
		})
	}
}

// TestContext looks at what the engine runs a Call with.
func TestContext(t *testing.T) {
	c := &Call{Plan: &Plan{sources: make([]*source, 3)}}
	seen := map[uint64]bool{}
	for range 100 {
		own := c.context(by(t, "ann"), nil, room())
		if o := own.ExecutionOptions; !o.DisableSubgraphRequestDeduplication || !o.DisableInboundRequestDeduplication || o.SkipLoader || o.IncludeQueryPlanInResponse {
			t.Fatalf("the engine runs an operation with the options %+v", o)
		}
		if of := runningIn(own.Context()); of.Call != c || len(of.answers) != 3 || own.Context().Value(caller{}) != "ann" {
			t.Fatal("the context has not the Call and the values of the caller")
		}
		headers, hash := own.SubgraphHeadersBuilder.HeadersForSubgraph("a")
		if headers != nil {
			t.Fatalf("the requests have the headers %v, which are for the transport to set", headers)
		}
		if all := own.SubgraphHeadersBuilder.HashAll(); hash == 0 || all != hash || seen[hash] {
			t.Fatalf("an operation has the hashes %d and %d, want one of its own", hash, all)
		}
		seen[hash] = true
	}
}

// recorder is a transport that keeps the requests with their bodies.
type recorder struct {
	mu     sync.Mutex
	to     http.RoundTripper
	sent   []*http.Request
	bodies []string
}

// RoundTrip implements http.RoundTripper.
func (s *recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.sent, s.bodies = append(s.sent, r), append(s.bodies, string(body))
	s.mu.Unlock()
	r = r.Clone(r.Context())
	r.Body = io.NopCloser(bytes.NewReader(body))
	return s.to.RoundTrip(r)
}

// TestRequestsOfOneOperation says when an operation that asks a subgraph for
// the same twice has one request, and when two: what is equal in the plan is
// one request, and the entities of one request that are equal are one there.
// What comes out equal only by its values is a request for each place, as many
// as Requests says.
func TestRequestsOfOneOperation(t *testing.T) {
	graph := mustGraph(t, mustRead(t, compose(accounts, "a", "b")))
	for _, tc := range []struct {
		name, document, values string
		// a and b are the answers of the subgraphs.
		a, b     string
		requests int
		bodies   []string
		want     string
	}{
		{
			"one field asked for twice", `{ me { mail } me { m: mail } }`, `{}`,
			`{"me":{"__typename":"User","id":"1"}}`, `{"_entities":[{"__typename":"User","mail":"x","m":"x"}]}`, 2,
			nil, `{"me":{"mail":"x","m":"x"}}`,
		},
		{
			"one entity many times in a list", `{ users { mail } }`, `{}`,
			`{"users":[{"__typename":"User","id":"1"},{"__typename":"User","id":"2"},{"__typename":"User","id":"1"}]}`,
			`{"_entities":[{"__typename":"User","mail":"x"},{"__typename":"User","mail":"y"}]}`, 2,
			[]string{`"representations":[{"__typename":"User","id":"1"},{"__typename":"User","id":"2"}]`},
			`{"users":[{"mail":"x"},{"mail":"y"},{"mail":"x"}]}`,
		},
		{
			"one entity at two places", `{ x: me { mail } y: me { mail } }`, `{}`,
			`{"x":{"__typename":"User","id":"1"},"y":{"__typename":"User","id":"1"}}`, `{"_entities":[{"__typename":"User","mail":"x"}]}`, 3,
			[]string{`"representations":[{"__typename":"User","id":"1"}]`, `"representations":[{"__typename":"User","id":"1"}]`},
			`{"x":{"mail":"x"},"y":{"mail":"x"}}`,
		},
		{
			"two variables of one value", `query ($p: Int, $q: Int) { me { a: mail(x: $p) b: mail(x: $q) } }`, `{"p":1,"q":1}`,
			`{"me":{"__typename":"User","id":"1"}}`, `{"_entities":[{"__typename":"User","a":"x","b":"x"}]}`, 2,
			nil, `{"me":{"a":"x","b":"x"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := &recorder{to: answers(func(r *http.Request) (*http.Response, error) {
				data := tc.a
				if r.URL.Host == "1"+hostEnd {
					data = tc.b
				}
				return respond(r, []byte(`{"data":`+data+`}`)), nil
			})}
			c := mustCall(t, New(graph, func(*supergraph.Subgraph) Leg { return Leg{Transport: sent} }, nil), tc.document, tc.values)
			got, err := resolved(t, newResolver(t), c)
			if err != nil {
				t.Fatal(err)
			}
			if !same(t, got, []byte(`{"data":`+tc.want+`}`)) {
				t.Errorf("the result is %s, want %s", got, tc.want)
			}
			if c.Requests != tc.requests || len(sent.bodies) != tc.requests {
				t.Errorf("there are %d requests, and Requests = %d, want %d: %q", len(sent.bodies), c.Requests, tc.requests, sent.bodies)
			}
			var entities []string
			for _, body := range sent.bodies {
				if i := strings.Index(body, `"representations":[`); i >= 0 && tc.bodies != nil {
					entities = append(entities, strings.TrimSuffix(body[i:], `}}`))
				}
			}
			if !slices.Equal(entities, tc.bodies) {
				t.Errorf("the entity requests have %q, want %q", entities, tc.bodies)
			}
		})
	}
}

// TestIntrospectionResult answers what is asked of the schema beside what the
// subgraphs have.
func TestIntrospectionResult(t *testing.T) {
	sent := &recorder{to: answers(func(r *http.Request) (*http.Response, error) {
		return respond(r, []byte(`{"data":{"me":{"name":"__schema"}}}`)), nil
	})}
	p := mustPlanner(t, mustRead(t, compose(accounts, "a", "b")), sent, nil)
	for _, tc := range []struct {
		document, want string
		requests       int
	}{
		{`{ __schema { queryType { name } } me { name } t: __type(name: "User") { kind } none: __type(name: "None") { kind } }`, `{"__schema":{"queryType":{"name":"Query"}},"me":{"name":"__schema"},"t":{"kind":"OBJECT"},"none":null}`, 1},
		{`{ __schema { subscriptionType { name } } __typename }`, `{"__schema":{"subscriptionType":{"name":"Subscription"}},"__typename":"Query"}`, 0},
	} {
		sent.bodies = nil
		got, err := resolved(t, newResolver(t), mustCall(t, p, tc.document, ""))
		if err != nil || !same(t, got, []byte(`{"data":`+tc.want+`}`)) || len(sent.bodies) != tc.requests {
			t.Errorf("%s has the result %s, %v, with %d requests, want %s with %d", tc.document, got, err, len(sent.bodies), tc.want, tc.requests)
		}
	}
}

// subscribing is how a Leg opens a subscription.
type subscribing = func(ctx context.Context, request []byte, next func([]byte) error) error

// fixed returns a Planner for accounts whose subgraphs have the one answer a
// and b, texts of GraphQL results, and whose subscriptions go by subscribe.
func fixed(t testing.TB, a, b string, subscribe subscribing) *Planner {
	t.Helper()
	return New(mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), func(of *supergraph.Subgraph) Leg {
		answer := map[string]string{"a": a, "b": b}[of.Name]
		return Leg{Subscribe: subscribe, Transport: answers(func(r *http.Request) (*http.Response, error) {
			return respond(r, []byte(answer)), nil
		})}
	}, nil)
}

// What the subgraphs of accounts have for a user, and what a client gets then.
const (
	userAnswer = `{"data":{"me":{"__typename":"User","id":"1","name":"n"}}}`
	mailAnswer = `{"data":{"_entities":[{"__typename":"User","mail":"m"}]}}`
	userResult = `{"data":{"me":{"name":"n","mail":"m"}}}`
)

// both has an operation of each kind whose result is userResult. A subscription
// has one with each event.
func both() map[string]string {
	return map[string]string{"a query": `{ me { name mail } }`, "an event": `subscription { me { name mail } }`}
}

// TestSlowClients has room for one result at a time, and a client that does not
// take its own. Another operation is run meanwhile, for nobody has a slot of
// the Resolver, or one of the engine, while a client is waited for.
func TestSlowClients(t *testing.T) {
	for slow, first := range both() {
		for quick, second := range both() {
			t.Run(quick+" beside "+slow, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p, r := fixed(t, userAnswer, mailAnswer, delivers(t, nil, userAnswer)), NewResolver(t.Context(), 1)
					one, two := mustCall(t, p, first, ""), mustCall(t, p, second, "")
					var late, soon client
					takes := make(chan struct{})
					go func() {
						if err := serve(t.Context(), r, one, room(), func(made *Result) error {
							<-takes
							return late.takes(made)
						}); err != nil {
							t.Errorf("the slow client has the error %v", err)
						}
					}()
					synctest.Wait()
					go func() {
						if err := serve(t.Context(), r, two, room(), soon.takes); err != nil {
							t.Errorf("the other client has the error %v", err)
						}
					}()
					synctest.Wait()
					if !slices.Equal(soon.texts, []string{userResult}) || len(late.texts) > 0 {
						t.Errorf("the other client has the results %q, and the slow one %q before it takes them, want one and none", soon.texts, late.texts)
					}
					close(takes)
					synctest.Wait()
					if !slices.Equal(late.texts, []string{userResult}) {
						t.Errorf("the slow client has the results %q, want one", late.texts)
					}
				})
			})
		}
	}
}

// TestMemoryComesBack makes results in a Memory that counts: it has the bytes
// of a result while the client takes it, and nothing else of the operation, and
// none of them once that is over, however it ends, or the next event begins.
func TestMemoryComesBack(t *testing.T) {
	gone, bug := errors.New("the client is gone"), errors.New("a bug")
	for _, tc := range []struct {
		name string
		// mail is the answer of b. It can end the request.
		mail func(end func(), r *http.Request) (*http.Response, error)
		// memory is how many bytes there are, 0 for enough, and most how many
		// a result may have.
		memory, most int64
		// next is what the client does with a result, nil for taking it.
		next func() error
		// err or code is that of the operation, and panics is set where it is
		// raised.
		err    error
		code   string
		panics bool
	}{
		{name: "a client that takes them"},
		{name: "a client that is gone", next: func() error { return gone }, err: gone},
		{name: "a writer that panics", next: func() error { panic(bug) }, err: bug, panics: true},
		{name: "a request that is over", mail: func(end func(), r *http.Request) (*http.Response, error) {
			end()
			return nil, r.Context().Err()
		}, err: context.Canceled},
		{name: "a transport that panics", mail: func(func(), *http.Request) (*http.Response, error) { panic(bug) }, err: bug, panics: true},
		{name: "answers that do not fit", mail: func(_ func(), r *http.Request) (*http.Response, error) {
			return respond(r, []byte(`{"data":{"_entities":[{"__typename":"User","name":{"n":1},"mail":"m"}]}}`)), nil
		}, code: graphql.CodeResult},
		{name: "answers that are too large", most: int64(len(userAnswer)) - 1, code: graphql.CodeResult},
		{name: "no memory", memory: 1, err: errNoMemory},
	} {
		for kind, document := range both() {
			t.Run(tc.name+" for "+kind, func(t *testing.T) {
				ctx, end := context.WithCancel(t.Context())
				defer end()
				m := &bank{most: cmp.Or(tc.memory, 1<<20)}
				p := New(mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), func(of *supergraph.Subgraph) Leg {
					return Leg{
						Transport: answers(func(r *http.Request) (*http.Response, error) {
							switch {
							case of.Name == "a":
								return respond(r, []byte(userAnswer)), nil
							case tc.mail != nil:
								return tc.mail(end, r)
							default:
								return respond(r, []byte(mailAnswer)), nil
							}
						}),
						Subscribe: func(_ context.Context, _ []byte, next func([]byte) error) error {
							for range 2 {
								if err := next([]byte(userAnswer)); err != nil {
									return err
								}
								if m.held != 0 {
									t.Errorf("%d bytes are held between two events", m.held)
								}
							}
							return nil
						},
					}
				}, nil)
				c, b := mustCall(t, p, document, ""), graphql.NewResultBudget(cmp.Or(tc.most, 1<<20), m)
				raised, err := func() (value any, err error) {
					defer func() { value = recover() }()
					return nil, serve(ctx, NewResolver(t.Context(), 1), c, b, func(made *Result) error { //nolint:contextcheck // a Resolver outlives its requests.
						if want := jsonval.AllocSize(int64(len(userResult)), false); string(made.Text) != userResult || m.held != want {
							t.Errorf("the client has the result %s, and %d bytes are held for it, want %s with %d", made.Text, m.held, userResult, want)
						}
						if tc.next != nil {
							return tc.next()
						}
						return nil
					})
				}()
				if tc.panics {
					err, _ = raised.(error)
				} else if raised != nil {
					t.Errorf("it panics with %v", raised)
				}
				var e *graphql.Error
				if tc.code != "" && (!errors.As(err, &e) || e.Code != tc.code) || tc.code == "" && !errors.Is(err, tc.err) {
					t.Errorf("it ends with %v, want %v%s", explained(err), tc.err, tc.code)
				}
				if m.held != 0 || b.Used() != 0 {
					t.Errorf("%d bytes are held after it, and %d taken, want none", m.held, b.Used())
				}
			})
		}
	}
}

// TestResolveEnds says how a query is over before it has a result.
func TestResolveEnds(t *testing.T) {
	t.Run("answers that do not fit", func(t *testing.T) {
		c := mustCall(t, fixed(t, userAnswer, `{"data":{"_entities":[{"__typename":"User","name":{"n":1},"mail":"m"}]}}`, nil), `{ me { name mail } }`, "")
		made, err := c.Resolve(t.Context(), newResolver(t), room())
		var e *graphql.Error
		if !errors.As(err, &e) || e.Code != graphql.CodeResult || e.Status() != http.StatusBadGateway || e.Message != messageMerge || made != nil {
			t.Fatalf("Resolve = %v, %v, want %s", made, explained(err), messageMerge)
		}
		if want := `subgraph "b": the answer does not fit at "me"`; !strings.HasPrefix(e.Cause.Error(), want) || !errors.Is(err, astjson.ErrMergeDifferentTypes) {
			t.Errorf("Resolve fails for %v, want what is wrong with %s", e.Cause, want)
		}
	})
	t.Run("before it begins", func(t *testing.T) {
		ctx, end := context.WithCancel(t.Context())
		end()
		g := &gate{}
		c := mustCall(t, New(mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), g.legs("route"), nil), `{ me { name } }`, "")
		if made, err := c.Resolve(ctx, newResolver(t), room()); !errors.Is(err, context.Canceled) || made != nil || g.asked > 0 {
			t.Errorf("Resolve = %v, %v after %d requests, want nothing after none", made, err, g.asked)
		}
	})
	t.Run("while it waits for its turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := &gate{}
			c := mustCall(t, New(mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), g.legs("route"), nil), `{ me { name } }`, "")
			// A Resolver of none has room for one.
			r := NewResolver(t.Context(), 0)
			clients, done := make([]client, 3), make(chan error, 3)
			run := func(i int, ctx context.Context) { done <- serve(ctx, r, c, room(), clients[i].takes) }
			go run(0, by(t, "ann"))
			synctest.Wait()
			ctx, end := context.WithCancel(by(t, "ben"))
			go run(1, ctx)
			synctest.Wait()
			end()
			if err := <-done; !errors.Is(err, context.Canceled) || len(clients[1].texts) > 0 {
				t.Errorf("the operation that is over has the result %q, %v, want none", clients[1].texts, err)
			}
			if n := g.open(); n != 1 {
				t.Errorf("%d operations run at one time, want 1", n)
			}
			if err := <-done; err != nil || !slices.Equal(clients[0].texts, []string{`{"data":{"me":{"name":"route ann 1"}}}`}) {
				t.Errorf("the first operation has the result %q, %v", clients[0].texts, err)
			}
			// The turn of the one that is over goes to the next.
			go run(2, by(t, "eve"))
			if n := g.open(); n != 1 {
				t.Errorf("%d operations run after the first two, want 1", n)
			}
			if err := <-done; err != nil || !slices.Equal(clients[2].texts, []string{`{"data":{"me":{"name":"route eve 2"}}}`}) {
				t.Errorf("the next operation has the result %q, %v", clients[2].texts, err)
			}
		})
	})
	t.Run("while a subgraph works", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := &gate{}
			c := mustCall(t, New(mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), g.legs("route"), nil), `{ me { name mail } }`, "")
			ctx, end := context.WithCancel(t.Context())
			r, done := newResolver(t), make(chan error, 1)
			var got client
			go func() { done <- serve(ctx, r, c, room(), got.takes) }()
			synctest.Wait()
			end()
			if err := <-done; !errors.Is(err, context.Canceled) || len(got.texts) > 0 || g.asked != 1 {
				t.Errorf("the operation has the result %q after %d requests, %v, want none after 1", got.texts, g.asked, err)
			}
		})
	})
}

// buggy is the body of an answer that panics at one of its calls.
type buggy struct {
	io.ReadCloser
	at  string
	bug error
}

func (b *buggy) Read(p []byte) (int, error) {
	if b.at == "a read of its answer" {
		panic(b.bug)
	}
	return b.ReadCloser.Read(p)
}

func (b *buggy) Close() error {
	if b.at == "the end of its answer" {
		panic(b.bug)
	}
	return b.ReadCloser.Close()
}

// TestPanics raises a panic of a transport where the result is asked for, also
// from a request that the engine sends in a goroutine of its own, and has the
// Resolver as it was after it.
func TestPanics(t *testing.T) {
	bug := errors.New("a bug")
	broken := ""
	p := New(mustGraph(t, mustRead(t, compose(accounts, "a", "b"))), func(of *supergraph.Subgraph) Leg {
		return Leg{
			Transport: answers(func(r *http.Request) (*http.Response, error) {
				if of.Name == "a" {
					return respond(r, []byte(`{"data":{"x":{"__typename":"User","id":"1"},"y":{"__typename":"User","id":"2"}}}`)), nil
				}
				if broken == "the transport" {
					panic(bug)
				}
				answer := respond(r, []byte(mailAnswer))
				if broken != "" {
					answer.Body = &buggy{ReadCloser: answer.Body, at: broken, bug: bug}
				}
				return answer, nil
			}),
			Subscribe: delivers(t, nil, userAnswer),
		}
	}, nil)
	r := NewResolver(t.Context(), 1)
	for document, want := range map[string]string{
		`{ x: me { mail } y: me { mail } }`: `{"data":{"x":{"mail":"m"},"y":{"mail":"m"}}}`,
		`subscription { me { mail } }`:      `{"data":{"me":{"mail":"m"}}}`,
	} {
		c := mustCall(t, p, document, "")
		run := func(to *client) (value any, err error) {
			defer func() { value = recover() }()
			return nil, serve(t.Context(), r, c, room(), to.takes)
		}
		for _, broken = range []string{"the transport", "a read of its answer", "the end of its answer"} {
			var got client
			value, _ := run(&got)
			if err, _ := value.(error); !errors.Is(err, bug) || !strings.Contains(err.Error(), "run_test.go") || len(got.texts) > 0 {
				t.Errorf("%s with a panic of %s has the result %q and panics with %v, want none and that panic", document, broken, got.texts, value)
			}
			// A caller can raise it again as its own, with the stack that it had.
			f, ok := value.(interface {
				Fault() (value any, stack []byte)
			})
			if !ok {
				t.Fatalf("%s with a panic of %s panics with a %T, which has no Fault", document, broken, value)
			}
			of, stack := f.Fault()
			if err, _ := of.(error); !errors.Is(err, bug) || !bytes.Contains(stack, []byte("run_test.go")) {
				t.Errorf("%s with a panic of %s has the fault %v at %s", document, broken, of, stack)
			}
		}
		broken = ""
		var got client
		if value, err := run(&got); value != nil || err != nil || !slices.Equal(got.texts, []string{want}) {
			t.Errorf("%s has the result %q, %v, %v, want %s", document, got.texts, err, value, want)
		}
	}
}
