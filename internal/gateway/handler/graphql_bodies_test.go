// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Policies that read the body of a response, on each form in which a client may ask
// for an operation (docs/architecture/07-multi-protocol.md "Subscriptions"): what such a
// Policy hides from a client over HTTP, no other form shows.

// The operations of these tests: a query and a subscription, whose answers both have the
// day when a book is due. The Policy hidden has another word for it.
const (
	overdue     = "query{overdue{id due}}"
	overdueText = `{"data":{"overdue":[{"id":"l1","due":"2026-10-01"}]}}`
	lent        = "subscription{lent{id due}}"
	lentText    = `{"data":{"lent":{"id":"l1","due":"2026-10-01"}}}`
	due, hides  = "2026-10-01", `{replace: [{path: "data.overdue.*.due", pattern: "2026.*", replacement: hidden}, {path: data.lent.due, pattern: "2026.*", replacement: hidden}]}`
)

// without returns the result of the query as the Policy hidden leaves it.
func without() string { return strings.ReplaceAll(overdueText, due, "hidden") }

// attachments are the spec lines of the Gateway, of the Route and of the Upstream that
// answers the operations of these tests.
type attachments struct{ edge, route, upstream string }

// attachedTo returns those that attach the Policy named policy to one of the three.
func attachedTo(scope, policy string) (a attachments) {
	switch scope {
	case "Gateway":
		a.edge = attached(policy)
	case "Route":
		a.route = attached(policy)
	case "Upstream":
		a.upstream = attached(policy)
	}
	return a
}

// ways are the two ways to serve the operations of these tests, each with the path of
// its Route: at the one Upstream of a Route, and out of a supergraph.
func ways() map[string]struct {
	path string
	open func(t *testing.T, a attachments, docs ...string) *served
} {
	return map[string]struct {
		path string
		open func(t *testing.T, a attachments, docs ...string) *served
	}{
		"pass-through": {"/graphql", func(t *testing.T, a attachments, docs ...string) *served {
			t.Helper()
			return talks{edge: a.edge, route: a.route, upstream: a.upstream, docs: docs, answer: func(sent) reply { return jsonReply(overdueText) }}.open(t)
		}},
		"federation": {"/library", func(t *testing.T, a attachments, docs ...string) *served {
			t.Helper()
			l := newLibrary(t, nil, func(o *kitOptions) { o.start = beyondDeadlines() })
			l.serve(bundle{supergraph: version2, edge: a.edge, route: a.route, upstreams: map[string]string{"loans": a.upstream}, docs: docs})
			return l.served
		}},
	}
}

// failure returns the entry of an access record for the Policy hidden, whose failureMode
// was applied in the Phase at.
func failure(at phase.Phase, mode v1alpha1.FailureMode) emit.FailureModeEntry {
	return emit.FailureModeEntry{Policy: "hidden", Phase: at, Mode: string(mode)}
}

// wantUnasked checks that a client over Server-Sent Events is refused the subscription
// document, whose events a Policy could not read, before any service hears of it.
func (n *served) wantUnasked(path, document string, fields ...string) {
	n.t.Helper()
	n.ups.take()
	res := n.ask(path, operation(document, ""), append([]string{"Accept", "text/event-stream"}, fields...)...)
	wantProblem(n.t, res, http.StatusBadGateway, "RZ-RT-012")
	if got := n.ups.take(); len(got) != 0 {
		n.t.Errorf("the services got %+v for a subscription that is refused", got)
	}
}

// TestBodyPolicyOnEachForm covers a transform.response Policy that hides a field, on the
// Gateway, on the Route and on the Upstream: the client of a session gets the result of a
// query as the client over HTTP does, without the field. The events of a subscription are
// no response body, on a session and over Server-Sent Events, so there the Policy cannot
// decide: closed, the client is refused before any service hears of it, and the session
// goes on; open, the subscription runs without the Policy, which the records of the Node
// say.
func TestBodyPolicyOnEachForm(t *testing.T) {
	const closed, open = v1alpha1.FailureModeClosed, v1alpha1.FailureModeOpen
	refused := denied("b", "RZ-RT-012", "Response Policy failed")
	for way, of := range ways() {
		for scope, at := range map[string]phase.Phase{"Gateway": phase.OnResponse, "Route": phase.OnResponse, "Upstream": phase.OnUpstreamResponseBody} {
			for _, mode := range []v1alpha1.FailureMode{closed, open} {
				t.Run(way+" on the "+scope+" "+string(mode), func(t *testing.T) {
					n := of.open(t, attachedTo(scope, "hidden"), policy("hidden", v1alpha1.PolicyTypeTransformResponse, hides, "  failureMode: "+string(mode)+"\n"))
					defer n.resting()()
					if res := n.ask(of.path, operation(overdue, "")); res.Code != http.StatusOK || res.Body.String() != without() {
						t.Errorf("a query over HTTP is answered with %d %s, want 200 %s", res.Code, res.Body, without())
					}
					if f := n.last().FailureModes; len(f) != 0 {
						t.Errorf("the Policy failed as %+v on a query over HTTP", f)
					}
					n.ups.take()

					g := n.join(of.path, modern)
					g.tells(sayInit)
					g.hears(sayAck)
					g.tells(begins("a", overdue))
					g.hears(gets("a", without()), ended("a"))
					if got := n.ups.take(); len(got) != 1 || got[0].header.Get("Upgrade") != "" {
						t.Errorf("the services got %d requests for a query, want one", len(got))
					}
					g.tells(begins("b", lent))
					if mode == closed {
						g.hears(refused)
						if got := n.ups.take(); len(got) != 0 {
							t.Errorf("the services got %+v for a subscription that is refused", got)
						}
					} else {
						s := n.socket()
						s.takes(t)
						s.gives(lentText)
						g.hears(gets("b", lentText))
						s.completes()
						g.hears(ended("b"))
					}
					g.tells(begins("b", overdue))
					g.hears(gets("b", without()), ended("b"))
					g.leaves()
					want := []emit.FailureModeEntry{failure(at, mode)}
					if rec := g.wantRecord(1000, ""); !slices.Equal(rec.FailureModes, want) {
						t.Errorf("the record of the session has the failures %+v, want %+v", rec.FailureModes, want)
					}

					if mode == closed {
						n.wantUnasked(of.path, lent)
					} else {
						c := n.follow(of.path, lent)
						p := n.provider()
						p.gives(lentText)
						p.completes()
						n.wantEvents(c, 1, eventOf(lentText)+lastEvent)
					}
					if rec := n.last(); !slices.Equal(rec.FailureModes, want) {
						t.Errorf("the record of the event stream has the failures %+v, want %+v", rec.FailureModes, want)
					}
				})
			}
		}
	}
}

// TestSignedResult covers an auth.jwt-sign Policy: the result of a query on a session has
// the token that the client over HTTP gets, never the claims in its place, and there is no
// subscription on its Route, whose events would have none.
func TestSignedResult(t *testing.T) {
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "RURALZ_SECRET_SIGNING_KEY"
	env := map[string]string{secret: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
	exp := strconv.FormatInt(beyondDeadlines().Add(time.Hour).Unix(), 10)
	token := func(claims string) string {
		text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte(claims))
		return text + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(text)))
	}
	claims := `{"sub":"1","exp":` + exp + `}`
	for name, tt := range map[string]struct{ config, answer, want string }{
		"claims of the service": {`paths: [data.me]`, `{"data":{"me":` + claims + `}}`, `{"data":{"me":"` + token(claims) + `"}}`},
		"claims of the Policy": {
			`target: extensions.token, claims: "{'exp': ` + exp + `, 'id': response.body.data.me.id}"`, mine,
			`{"data":{"me":{"id":"1"}},"extensions":{"token":"` + token(`{"exp":`+exp+`,"id":"1"}`) + `"}}`,
		},
		"nothing to sign": {`paths: [data.you]`, mine, mine},
	} {
		t.Run(name, func(t *testing.T) {
			config := `{algorithm: EdDSA, signingKey: {secretRef: {provider: env, name: ` + secret + `}}, ` + tt.config + `}`
			n := talks{
				route: attached("sign"), docs: []string{policy("sign", v1alpha1.PolicyTypeAuthJWTSign, config, "")}, env: env,
				answer: func(sent) reply { return jsonReply(tt.answer) },
			}.open(t)
			defer n.resting()()
			if res := n.ask("/graphql", operation(me, "")); res.Code != http.StatusOK || res.Body.String() != tt.want {
				t.Errorf("a query over HTTP is answered with %d %s, want 200 %s", res.Code, res.Body, tt.want)
			}
			g := n.meet()
			g.tells(begins("a", me))
			g.hears(gets("a", tt.want), ended("a"))
			n.ups.take()
			g.tells(begins("a", watch))
			g.hears(denied("a", "RZ-RT-012", "Response Policy failed"))
			if got := n.ups.take(); len(got) != 0 {
				t.Errorf("the service got %+v for a subscription that is refused", got)
			}
			// Claims that the Policy does not sign are none for the client either.
			n.ups.answer = func(sent) reply { return jsonReply(strings.ReplaceAll(tt.answer, exp, "null")) }
			if strings.Contains(tt.answer, exp) {
				g.tells(begins("a", me))
				g.hears(denied("a", "RZ-RT-012", "Response Policy failed"))
			}
			g.leaves()
			g.wantRecord(1000, "")
			n.wantUnasked("/graphql", watch)
		})
	}
}

// rewrites returns the Filter of a Policy that puts to in the place of each from, in the
// body of the message at hand or in the chunk.
func rewrites(from, to string) func(context.Context, phase.Phase, filter.Exchange) filter.Result {
	return func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
		in := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(from), []byte(to)) }
		var err error
		if p == phase.OnChunk {
			err = x.Chunk().Replace(in(x.Chunk().Data()))
		} else {
			var b []byte
			if b, err = x.Message().Body(ctx); err == nil {
				err = x.Message().SetBody(ctx, in(b))
			}
		}
		if err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	}
}

// TestPluginOfABody covers a Plugin at the Upstream that reads the body of a response and
// changes it: it sees the answer to a query of a session as it sees that to a request. On
// a subscription it has no body to read. Under failureMode open it misses that Phase alone
// and sees the events in onChunk, so that one Plugin can do its work on both forms.
func TestPluginOfABody(t *testing.T) {
	const from, to = `"rain"`, `"sun"`
	brightened := strings.ReplaceAll(news, from, to)
	for _, mode := range []v1alpha1.FailureMode{v1alpha1.FailureModeClosed, v1alpha1.FailureModeOpen} {
		t.Run(string(mode), func(t *testing.T) {
			n := talks{
				upstream: attached("own"), docs: []string{pluginPolicy("own", "onUpstreamResponseBody, onChunk", "  failureMode: "+string(mode)+"\n")},
				replace: plugins{"own": rewrites(from, to)}.as(), answer: func(sent) reply { return jsonReply(news) },
			}.open(t)
			defer n.resting()()
			if res := n.ask("/graphql", operation("query{news{text}}", "")); res.Code != http.StatusOK || res.Body.String() != brightened {
				t.Errorf("a query over HTTP is answered with %d %s, want 200 %s", res.Code, res.Body, brightened)
			}
			g := n.meet()
			g.tells(begins("a", "query{news{text}}"))
			g.hears(gets("a", brightened), ended("a"))
			if mode == v1alpha1.FailureModeClosed {
				g.tells(begins("a", watch))
				g.hears(denied("a", "RZ-RT-012", "Response Policy failed"))
			} else {
				s := g.subscribed("a")[0]
				s.gives(news)
				g.hears(gets("a", brightened))
				s.completes()
				g.hears(ended("a"))
			}
			g.leaves()
			g.wantRecord(1000, "")
			if mode == v1alpha1.FailureModeClosed {
				n.wantUnasked("/graphql", watch)
				return
			}
			c := n.follow("/graphql", watch)
			p := n.provider()
			p.gives(news)
			p.completes()
			n.wantEvents(c, 1, eventOf(brightened)+lastEvent)
		})
	}
}

// TestPoliciesOfAResultInOrder covers the way of the answer to a query on a session: the
// Policies of the Upstream read it first, then those of the Route and of the Gateway in
// onResponse, and last the ones that wait for chunks. Each of them changes what the one
// before has left, and nothing else.
func TestPoliciesOfAResultInOrder(t *testing.T) {
	step := func(from, to string) string {
		return `{replace: [{path: data.me.id, pattern: "` + from + `", replacement: "` + to + `"}]}`
	}
	n := talks{
		edge: attached("fourth"), route: attached("third", "fifth"), upstream: attached("first", "second"),
		docs: []string{
			pluginPolicy("first", "onUpstreamResponseBody", ""),
			policy("second", v1alpha1.PolicyTypeTransformResponse, step("2", "3"), ""),
			policy("third", v1alpha1.PolicyTypeTransformResponse, step("3", "4"), "  slot: third\n"),
			policy("fourth", v1alpha1.PolicyTypeTransformResponse, step("4", "5"), ""),
			pluginPolicy("fifth", "onChunk", ""),
		},
		replace: plugins{"first": rewrites("1", "2"), "fifth": rewrites("5", "6")}.as(),
	}.open(t)
	defer n.resting()()
	g := n.meet()
	g.tells(begins("a", me))
	g.hears(gets("a", `{"data":{"me":{"id":"6"}}}`), ended("a"))
	g.leaves()
	g.wantRecord(1000, "")
}

// TestResultPolicies covers what a Policy that reads a response body may make of the
// answer to a query, one with data and one with errors alone: another result, the end of
// the operation with a response of its own, or nothing where it cannot decide. The client
// gets a GraphQL result, or an error that says why there is none.
func TestResultPolicies(t *testing.T) {
	const changed, other, none = `{"data":{"masked":true}}`, `[{"message":"masked"}]`, `[{"message":"not for you"}]`
	sets := func(text string) func(context.Context, filter.Exchange) filter.Result {
		return func(ctx context.Context, x filter.Exchange) filter.Result {
			if err := x.Message().SetBody(ctx, []byte(text)); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		}
	}
	puts := func(r filter.Response) func(context.Context, filter.Exchange) filter.Result {
		return func(_ context.Context, x filter.Exchange) filter.Result {
			x.ReplaceResponse(&r)
			return filter.Next()
		}
	}
	fails := func(context.Context, filter.Exchange) filter.Result {
		return filter.Undecided("", errors.New("no decision"))
	}
	spoiled := []string{denied("a", "RZ-PLG-007", "Bad Gateway")}
	for _, tt := range []struct {
		name  string
		do    func(context.Context, filter.Exchange) filter.Result
		extra string
		// hears is what the client gets, "" for the answer of the service.
		hears []string
	}{
		{"that lets it pass", func(context.Context, filter.Exchange) filter.Result { return filter.Next() }, "", nil},
		{"that changes it", sets(changed), "", []string{gets("a", changed), ended("a")}},
		{"that has errors for it", sets(`{"errors":` + other + `}`), "", []string{messageOf("error", "a", other)}},
		{"that makes something else of it", sets(`{"masked":true}`), "", spoiled},
		{"that leaves no JSON", sets("masked"), "", spoiled},
		{"that leaves no errors", sets(`{"errors":[]}`), "", spoiled},
		{"that leaves nothing", sets(""), "", spoiled},
		{"that makes too much of it", sets(resultOf(smallChunk + 1)), "", []string{tooLarge}},
		{"that puts a result in its place", puts(filter.Response{Status: http.StatusOK, Body: []byte(changed)}), "", []string{gets("a", changed), ended("a")}},
		{"that puts errors in its place", puts(filter.Response{Status: http.StatusForbidden, Code: "RZ-PLG-002", Body: []byte(`{"errors":` + other + `}`)}), "", []string{messageOf("error", "a", other)}},
		{"that puts an error in its place", puts(filter.Response{Status: http.StatusForbidden, Code: "RZ-PLG-002", Detail: "not today"}), "", []string{denied("a", "RZ-PLG-002", "Forbidden: not today")}},
		{"that cannot decide", fails, "", []string{denied("a", "RZ-RT-012", "Response Policy failed")}},
		{"that cannot decide and fails open", fails, "  failureMode: open\n", nil},
	} {
		for _, answer := range []struct{ name, text, hears string }{
			{"data", mine, gets("a", mine)},
			{"errors alone", `{"errors":` + none + `}`, messageOf("error", "a", none)},
		} {
			t.Run(tt.name+", "+answer.name, func(t *testing.T) {
				n := talks{
					edge: smallChunks, route: attached("own"), docs: []string{policy("own", v1alpha1.PolicyTypeTransformResponse, hides, tt.extra)},
					replace: map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeTransformResponse: plugins{"own": func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
						if b, _ := x.Message().Body(ctx); string(b) != answer.text || x.Message().Status() != http.StatusOK {
							t.Errorf("the Policy sees %d %s, want the answer of the service", x.Message().Status(), b)
						}
						return tt.do(ctx, x)
					}}},
					answer: func(sent) reply { return jsonReply(answer.text) },
				}.open(t)
				defer n.resting()()
				g := n.meet()
				g.tells(begins("a", me))
				if tt.hears != nil {
					g.hears(tt.hears...)
				} else if g.hears(answer.hears); answer.text == mine {
					g.hears(ended("a"))
				}
				// The session and the id are there for the next one.
				g.tells(sayPing)
				g.hears(sayPong)
				g.leaves()
				g.wantRecord(1000, "")
			})
		}
	}
	t.Run("without a result", func(t *testing.T) {
		n := talks{
			route: attached("own"), docs: []string{policy("own", v1alpha1.PolicyTypeTransformResponse, hides, "")},
			replace: map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeTransformResponse: plugins{"own": func(context.Context, phase.Phase, filter.Exchange) filter.Result {
				t.Error("the Policy sees an answer that is no result")
				return filter.Next()
			}}},
			answer: func(sent) reply { return jsonReply(`{"ok":true}`) },
		}.open(t)
		defer n.resting()()
		g := n.meet()
		g.tells(begins("a", me))
		g.hears(noResult)
		g.leaves()
		g.wantRecord(1000, "")
	})
}

// TestBodyPolicyWhen covers the spec.when of a Policy that reads a response body. It is
// asked for each operation, which is a POST of its own to the Policies. One that leaves the
// operation out has nothing to decide on a subscription, so that runs under closed as well;
// and what one says that reads the response, nobody knows for a subscription, so that is
// refused.
func TestBodyPolicyWhen(t *testing.T) {
	masked := strings.ReplaceAll(mine, `"1"`, `"hidden"`)
	const masks = `{replace: [{path: data.me.id, pattern: "1", replacement: hidden}]}`
	for name, tt := range map[string]struct {
		when string
		// applies is set where the Policy has a part in the operations.
		applies bool
	}{
		"of the method of an operation":  {"request.method == 'POST'", true},
		"of the method of the handshake": {"request.method == 'GET'", false},
		"of a field that there is not":   {"'x-raw' in request.headers", false},
		"of a field of the handshake":    {"request.headers['x-tenant'] == 'acme'", true},
		"that fails":                     {"request.headers['x-raw'] == 'yes'", true},
		"of the response":                {"response.status == 200", true},
	} {
		t.Run(name, func(t *testing.T) {
			n := talks{route: attached("own"), docs: []string{policy("own", v1alpha1.PolicyTypeTransformResponse, masks, `  when: "`+tt.when+"\"\n")}}.open(t)
			defer n.resting()()
			g := n.meet("X-Tenant", "acme")
			want := mine
			if tt.applies {
				want = masked
			}
			if res := n.ask("/graphql", operation(me, ""), "X-Tenant", "acme"); res.Body.String() != want {
				t.Errorf("a query over HTTP is answered with %s, want %s", res.Body, want)
			}
			g.tells(begins("a", me))
			g.hears(gets("a", want), ended("a"))
			if tt.applies {
				g.tells(begins("a", watch))
				g.hears(denied("a", "RZ-RT-012", "Response Policy failed"))
			} else {
				s := g.subscribed("a")[0]
				s.gives(news)
				g.hears(gets("a", news))
				s.completes()
				g.hears(ended("a"))
			}
			g.leaves()
			g.wantRecord(1000, "")
			if tt.applies {
				n.wantUnasked("/graphql", watch, "X-Tenant", "acme")
				return
			}
			c := n.follow("/graphql", watch, "X-Tenant", "acme")
			p := n.provider()
			p.gives(news)
			p.completes()
			n.wantEvents(c, 1, eventOf(news)+lastEvent)
		})
	}
}

// TestHeaderPolicyOfASession covers a transform.response Policy that reads no body: it runs
// on the response to the handshake, once, and on that with an event stream, and keeps no
// subscription from its client.
func TestHeaderPolicyOfASession(t *testing.T) {
	n := talks{route: attached("own"), docs: []string{
		policy("own", v1alpha1.PolicyTypeTransformResponse, `{set: [{target: header, name: x-status, valueExpression: "string(response.status)"}]}`, ""),
	}}.open(t)
	defer n.resting()()
	g := n.meet()
	if got := g.w.Header()["X-Status"]; !slices.Equal(got, []string{"101"}) {
		t.Errorf("the handshake is answered with X-Status %q, want that of its own status", got)
	}
	g.tells(begins("a", me))
	g.hears(gets("a", mine), ended("a"))
	s := g.subscribed("a")[0]
	s.gives(news)
	g.hears(gets("a", news))
	s.completes()
	g.hears(ended("a"))
	g.leaves()
	if rec := g.wantRecord(1000, ""); len(rec.FailureModes) != 0 {
		t.Errorf("the Policy failed as %+v", rec.FailureModes)
	}
	c := n.follow("/graphql", watch)
	p := n.provider()
	p.gives(news)
	p.completes()
	if rec := n.wantEvents(c, 1, eventOf(news)+lastEvent); len(rec.FailureModes) != 0 {
		t.Errorf("the Policy failed as %+v", rec.FailureModes)
	}
	if got := c.hdr["X-Status"]; !slices.Equal(got, []string{"200"}) {
		t.Errorf("the event stream has X-Status %q, want that of its own status", got)
	}
}

// TestResultOverTheBodyLimit covers limits.maxResponseBodyBytes, which holds for a result
// on a session that a Policy reads as it does for a response that one reads: of the Route,
// and of the Upstream.
func TestResultOverTheBodyLimit(t *testing.T) {
	const limited = "  limits:\n    maxResponseBodyBytes: 1024\n"
	reads := []string{policy("own", v1alpha1.PolicyTypeTransformResponse, hides, "")}
	for name, tt := range map[string]struct {
		talks
		size  int
		hears func(result string) []string
	}{
		"of the size that a Policy may read":      {talks{edge: limited, route: attached("own"), docs: reads}, 1024, func(r string) []string { return []string{gets("a", r), ended("a")} }},
		"over it, for a Policy of the Route":      {talks{edge: limited, route: attached("own"), docs: reads}, 1025, func(string) []string { return []string{denied("a", "RZ-UP-010", "Bad Gateway")} }},
		"over it, for a Policy of the Upstream":   {talks{edge: limited, upstream: attached("own"), docs: reads}, 1025, func(string) []string { return []string{denied("a", "RZ-UP-010", "Bad Gateway")} }},
		"over it, where no Policy reads the body": {talks{edge: limited}, 1025, func(r string) []string { return []string{gets("a", r), ended("a")} }},
	} {
		t.Run(name, func(t *testing.T) {
			text := resultOf(tt.size)
			tt.answer = func(sent) reply { return jsonReply(text) }
			n := tt.open(t)
			defer n.resting()()
			g := n.meet()
			g.tells(begins("a", me))
			g.hears(tt.hears(text)...)
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}

// TestBodyPolicyOfASubgraph covers the Policies of the subgraphs of a federated
// subscription, on a session and over Server-Sent Events: the one with the events has no
// body to read, and refuses it, while the others are asked for a part of each event with a
// request, whose answer their Policies read as any other.
func TestBodyPolicyOfASubgraph(t *testing.T) {
	const (
		document = "subscription{lent{id book{title}}}"
		event    = `{"data":{"lent":{"id":"l1","book":{"__typename":"Book","isbn":"1"}}}}`
		masked   = `{"data":{"lent":{"id":"l1","book":{"title":"hidden"}}}}`
		masks    = `{replace: [{path: "data._entities.*.title", pattern: ".*", replacement: hidden}]}`
	)
	l := newLibrary(t, nil, func(o *kitOptions) { o.start = beyondDeadlines() })
	l.serve(bundle{supergraph: version2, upstreams: map[string]string{"books": attached("own")}, docs: []string{policy("own", v1alpha1.PolicyTypeTransformResponse, masks, "")}})
	defer l.resting()()
	g := l.join("/library", modern)
	g.tells(sayInit)
	g.hears(sayAck)
	g.tells(begins("a", document))
	s := l.socket()
	s.takes(t)
	for range 2 {
		s.gives(event)
		g.hears(gets("a", masked))
	}
	s.completes()
	g.hears(ended("a"))
	g.leaves()
	if rec := g.wantRecord(1000, ""); len(rec.FailureModes) != 0 {
		t.Errorf("a Policy failed as %+v", rec.FailureModes)
	}
	c := l.follow("/library", document)
	p := l.provider()
	c.began()
	for range 2 {
		p.gives(event)
		c.next()
	}
	p.completes()
	if rec := l.wantEvents(c, 2, eventOf(masked)+eventOf(masked)+lastEvent); len(rec.FailureModes) != 0 {
		t.Errorf("a Policy failed as %+v", rec.FailureModes)
	}
}
