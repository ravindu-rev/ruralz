// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// How sessions of GraphQL operations end (docs/architecture/07-multi-protocol.md
// "Messages of a session"): each end has one close code, the operations end with their
// session, and nothing is left of either.

// waiting has the services of n hold each answer that they would give, until goOn is closed
// or the Node gives the request up. asked gets a value for each request that has come.
func (n *served) waiting() (asked <-chan sent, goOn chan struct{}) {
	came, goes, answer := make(chan sent, 16), make(chan struct{}), n.ups.answer
	n.ups.answer = func(s sent) reply {
		if s.header.Get("Upgrade") != "" {
			return answer(s)
		}
		came <- s
		select {
		case <-goes:
			return answer(s)
		case <-s.gone:
			return reply{err: context.Canceled}
		}
	}
	return came, goes
}

// givenUp waits until the Node has given up the request s.
func (n *served) givenUp(s sent) {
	n.t.Helper()
	select {
	case <-s.gone:
	case <-time.After(wspeer.Watchdog):
		n.t.Fatal("the service still has the request")
	}
}

// away has the session of g told that it has to go away, for the reason why, and waits
// until it knows: it ends so long after that, whatever it has in hand.
func (n *served) away(g *guest, why string) {
	n.t.Helper()
	g.idle()
	n.sendsAway(why)
}

// sendsAway is away for a session that reads nothing at the time.
func (n *served) sendsAway(why string) {
	n.t.Helper()
	// Nothing else is due so long from now then.
	n.clk.Advance(time.Second)
	goodbyes(n.kit, n.active)[why]()
	if err := n.clk.BlockUntilDue(n.t.Context(), n.clk.Now().Add(websocket.CloseTimeout)); err != nil {
		n.t.Fatal(err)
	}
}

// TestSessionEndedByTheNode covers how a session ends for the reasons that its Node has:
// what its client gets, what the service of a subscription on it hears, and what is
// recorded.
func TestSessionEndedByTheNode(t *testing.T) {
	for _, tt := range []struct {
		name, route string
		end         func(*served)
		// told is the close code of the client, and code that of the record. Where a
		// session is cut off, nobody is told anything.
		told, status int
		code         string
	}{
		{"its snapshot retires", "", func(n *served) { goodbyes(n.kit, n.active)[codeGrace]() }, 1001, 1001, ""},
		{"its Node drains", "", func(n *served) { goodbyes(n.kit, n.active)[codeDrain]() }, 1001, 1001, ""},
		{"the timeout of a Route that names none", "", func(n *served) { n.clk.Advance(time.Hour) }, 1001, 1001, ""},
		{"the timeout of its Route", "  timeout: 20s\n", func(n *served) { n.clk.Advance(20 * time.Second) }, 1001, 1001, ""},
		{"the end of the grace period", "", func(n *served) {
			for range retire.DefaultK {
				s, rec := n.publish(handlertest.Spec{}), &snapshot.PinnedRequest{}
				n.holder.Pin(0, rec)
				defer n.holder.Unpin(s, 0, rec)
			}
			n.publish(handlertest.Spec{})
			n.clk.Advance(retire.DefaultGrace)
			waitUntil(n.t, "the end of the session", func() bool { return pins(n.active) == 0 })
		}, wspeer.None, 1006, codeGrace},
		{"the Drain deadline", "", func(n *served) { n.ended(n.t.Context()) }, wspeer.None, 1006, codeDrain},
	} {
		for transport, lines := range transports() {
			t.Run(tt.name+" over "+transport, func(t *testing.T) {
				n := talks{route: tt.route, upstream: lines, quiet: true}.open(t)
				n.streaming()
				g := n.meet()
				g.tells(begins("a", watch))
				p := n.provider()
				p.gives(news)
				g.hears(gets("a", news))
				g.idle()
				p.idle()
				tt.end(n)
				if tt.told == wspeer.None {
					// There is no time for a goodbye.
					p.ends()
				} else {
					p.left()
				}
				g.ends(tt.told, "")
				g.wantRecord(tt.status, tt.code)
				waitUntil(t, "the end of every operation", func() bool { return n.units.InUse() == 0 && n.budget.Used() == 0 })
			})
		}
	}
}

// TestSessionGoesAway covers a session whose snapshot becomes closing or whose Node drains
// while its operations have something in hand: the answer to a query, and an event that
// waits for another subgraph. Each has 5 seconds to reach its client before the session
// ends, and no other operation begins.
func TestSessionGoesAway(t *testing.T) {
	const others = `{version}`
	for _, why := range []string{codeGrace, codeDrain} {
		for name, late := range map[string]bool{"in time": false, "that takes too long": true} {
			t.Run("a query "+name+" for "+why, func(t *testing.T) {
				n := talks{}.open(t)
				defer n.resting()()
				g := n.meet()
				lasting := g.subscribed("w")[0]
				asked, goOn := n.waiting()
				g.tells(begins("a", me))
				s := <-asked
				n.away(g, why)
				// Nobody reads what the client says from here on.
				g.Send(inText, begins("b", others))
				n.clk.Advance(5*time.Second - 1)
				if late {
					n.clk.Advance(1)
				} else {
					close(goOn)
					g.hears(gets("a", mine), ended("a"))
				}
				n.givenUp(s)
				lasting.left()
				g.ends(1001, "")
				if len(asked) != 0 {
					t.Errorf("the service was asked for %+v on a session that goes away", <-asked)
				}
				g.wantRecord(1001, "")
			})
			t.Run("an event "+name+" for "+why, func(t *testing.T) {
				l := reads(t, "")
				defer l.resting()()
				asked, goOn := make(chan sent, 1), make(chan struct{})
				l.instead[mockgraph.Books] = func(s sent) reply {
					asked <- s
					select {
					case <-goOn:
						return l.answer(s)
					case <-s.gone:
						return reply{err: context.Canceled}
					}
				}
				g := l.reader()
				g.tells(begins("a", lentWhole))
				s := l.socket()
				s.takes(t)
				s.gives(lentEvent)
				<-asked
				l.away(g, why)
				l.clk.Advance(5*time.Second - 1)
				if late {
					l.clk.Advance(1)
				} else {
					close(goOn)
					g.hears(gets("a", lentResult))
				}
				s.left()
				g.ends(1001, "")
				g.wantRecord(1001, "")
			})
		}
	}
}

// TestSessionQueryTimeout covers the time that a query on a session has: that of a request
// on its Route, from its own beginning. The client gets an error for it, and the session
// and its subscriptions go on, which have the time of the session.
func TestSessionQueryTimeout(t *testing.T) {
	const within = 15 * time.Second
	// Its Upstream has more time, and its only attempt has all that the query has.
	n := talks{upstream: "  timeout: 1m\n  retries: {attempts: 0}\n", quiet: true}.open(t)
	defer n.resting()()
	g := n.meet()
	lasting := g.subscribed("w")[0]
	g.idle()
	lasting.idle()
	n.clk.Advance(time.Minute)
	done := n.beside(t, g, lasting)
	asked, _ := n.waiting()
	g.tells(begins("a", me))
	s := <-asked
	n.clk.Advance(within - 1)
	select {
	case <-s.gone:
		t.Error("the query is given up before its time is over")
	default:
	}
	n.clk.Advance(1)
	g.hears(denied("a", "RZ-UP-003", "Gateway Timeout"))
	n.givenUp(s)
	done()
	// The Endpoint that gave no answer is out for so long.
	n.clk.Advance(30 * time.Second)
}

// TestSessionSlowClient covers a client that takes nothing for 30 seconds: its session ends
// for that, and so do its operations, whose services hear that nobody waits. The client has
// its time to take the message that is on its way and the close frame behind it.
func TestSessionSlowClient(t *testing.T) {
	for transport, lines := range transports() {
		t.Run(transport, func(t *testing.T) {
			n := talks{upstream: lines, quiet: true}.open(t)
			defer n.resting()()
			n.streaming()
			g := n.meet()
			g.idle()
			// The time of what the client has taken is over, and nothing else is due 30
			// seconds from now.
			n.clk.Advance(websocket.DefaultWriteTimeout + time.Second)
			g.tells(begins("a", watch))
			p := n.provider()
			p.idle()
			// Nor is the time of what the Node has written to the service.
			n.clk.Advance(time.Second)
			p.gives(news)
			ends := n.clk.Now().Add(websocket.DefaultWriteTimeout)
			if err := n.clk.BlockUntilDue(t.Context(), ends); err != nil {
				t.Fatal(err)
			}
			n.clk.Set(ends)
			p.left()
			g.hears(gets("a", news))
			g.ends(1013, "")
			g.wantRecord(1013, "")
		})
	}
}

// TestSessionClientVanishes covers a client whose connection breaks off, with a query, a
// subscription and a subscription over an event stream on their way: every service learns
// that nobody waits any more.
func TestSessionClientVanishes(t *testing.T) {
	for transport, lines := range transports() {
		t.Run(transport, func(t *testing.T) {
			n := talks{upstream: lines}.open(t)
			defer n.resting()()
			n.streaming()
			g := n.meet()
			g.tells(begins("w", watch))
			p := n.provider()
			p.gives(news)
			g.hears(gets("w", news))
			asked, _ := n.waiting()
			g.tells(begins("a", me))
			s := <-asked
			g.Leave()
			n.givenUp(s)
			p.left()
			<-g.over
			g.wantRecord(1006, "")
		})
	}
}

// TestSessionLetsGo covers a client that lets go of an operation while a result of it is on
// its way, here past a Policy: nothing of the operation goes out any more, its service
// learns that nobody waits, and the id is free at once.
func TestSessionLetsGo(t *testing.T) {
	for _, tt := range []struct{ name, document, result string }{{"a query", me, mine}, {"a subscription", watch, news}} {
		t.Run(tt.name, func(t *testing.T) {
			came, goOn := make(chan struct{}, 1), make(chan struct{})
			n := chunked("", func(c filter.Chunk) filter.Result {
				if string(c.Data()) != tt.result {
					return filter.Next()
				}
				came <- struct{}{}
				<-goOn
				return filter.Next()
			}).open(t)
			defer n.resting()()
			g := n.meet()
			g.tells(begins("a", tt.document))
			left := func() {}
			if tt.document == watch {
				s := n.socket()
				s.takes(t)
				s.gives(news)
				left = s.left
			}
			<-came
			g.tells(ended("a"))
			n.ups.answer = func(sent) reply { return jsonReply(`{"data":{"you":null}}`) }
			g.tells(begins("a", `{you{id}}`))
			g.hears(gets("a", `{"data":{"you":null}}`), ended("a"))
			close(goOn)
			left()
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
	t.Run("a query that its service has", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		g := n.meet()
		asked, goOn := n.waiting()
		g.tells(begins("a", me))
		s := <-asked
		g.tells(ended("a"), ended("a"), ended("b"))
		n.givenUp(s)
		close(goOn)
		g.tells(begins("a", me))
		g.hears(gets("a", mine), ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
}

// TestSessionMessageTooLarge covers a message of the client over limits.maxChunkBytes,
// which ends the session, and one of that size, which is served.
func TestSessionMessageTooLarge(t *testing.T) {
	sized := func(size int) string {
		at := func(n int) string {
			return messageOf("subscribe", "a", operation(me, `,"variables":{"x":"`+strings.Repeat("x", n)+`"}`))
		}
		return at(size - len(at(0)))
	}
	n := talks{edge: smallChunks}.open(t)
	defer n.resting()()
	g := n.meet()
	s := g.subscribed("w")[0]
	g.tells(sized(smallChunk))
	g.hears(gets("a", mine), ended("a"))
	g.Feed(g.Encode(inText, sized(smallChunk+1)))
	s.left()
	g.ends(1009, "")
	rec := n.last()
	if rec.Status != 1009 || rec.Code != "RZ-RT-013" || rec.MessagesIn != g.told || rec.MessagesOut != g.heard {
		t.Errorf("record = %+v, want an end for a message that is too large behind %d and %d messages", rec, g.told, g.heard)
	}
}

// TestSessionFault covers a fault of the Node in an operation: it ends the session, whose
// client is told so, and the other operations with it, and it is logged and counted as any
// fault of a request.
func TestSessionFault(t *testing.T) {
	const secret = "of the client"
	n := talks{}.open(t)
	defer n.resting()()
	g := n.meet()
	s := g.subscribed("w")[0]
	n.ups.answer = func(sent) reply { panic(secret) }
	g.tells(begins("a", me))
	s.left()
	g.ends(1011, "")
	if !n.logs.has("request handling panic recovered") || !n.logs.has("(*operation).run") || n.logs.has(secret) {
		t.Error("the log has no line of the fault with the stack of its goroutine, or it has the text of the panic")
	}
	if codes := n.node.Responses.Codes(); !slices.Equal(codes, []string{codeFault}) {
		t.Errorf("codes counted = %v, want RZ-RT-025", codes)
	}
	// The timer of the leg that has panicked runs until its deadline.
	n.clk.Advance(time.Minute)
}

// faultyCounter is a counter that cannot count.
type faultyCounter struct{}

// Add implements emit.Counter.
func (faultyCounter) Add(emit.Stripe, uint64) { goroutinetest.Panic() }

// TestSessionFaultAside covers a fault in what a session does beside its operations: each of
// its goroutines ends, and the Node holds nothing of it any more.
func TestSessionFaultAside(t *testing.T) {
	for _, tt := range []struct {
		name string
		// do brings the fault about, on a session with the subscription of s, and ends the
		// session.
		do func(n *served, clk *goroutinetest.Clock, ops operations, g *guest, s *socket)
	}{
		{"as it breaks the silence", func(n *served, clk *goroutinetest.Clock, _ operations, g *guest, s *socket) {
			clk.BreakWait()
			n.passes(usual)
			g.hears(sayPing)
			s.left()
			g.ends(1011, "")
		}},
		{"as it lets go of its operations", func(_ *served, _ *goroutinetest.Clock, ops operations, g *guest, s *socket) {
			ops.M.Operations.Results[emit.OperationCanceled] = faultyCounter{}
			g.Bye(1000, "")
			s.WantEnd()
			g.ends(1000, "")
		}},
		{"behind the fault of an operation", func(n *served, _ *goroutinetest.Clock, ops operations, g *guest, s *socket) {
			ops.M.Operations.Results[emit.OperationFailed] = faultyCounter{}
			n.ups.answer = func(sent) reply { panic("a fault") }
			g.tells(begins("a", me))
			s.left()
			g.ends(1011, "")
			// The timer of the leg that has panicked runs until its deadline.
			n.clk.Advance(time.Minute)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var clk *goroutinetest.Clock
			n := talks{clock: func(c clock.Clock) clock.Clock {
				clk = goroutinetest.NewClock(c)
				return clk
			}}.open(t)
			defer n.resting()()
			ops := n.operations("/graphql")
			g := n.meet()
			s := g.subscribed("w")[0]
			tt.do(n, clk, ops, g, s)
			if got := n.logs.with("request handling panic recovered"); len(got) != 1 || !strings.Contains(got[0], goroutinetest.Place) || strings.Contains(got[0], goroutinetest.Value) {
				t.Errorf("the log has %q, want one line of the fault with the stack of its goroutine", got)
			}
			if codes := n.node.Responses.Codes(); !slices.Equal(codes, []string{codeFault}) {
				t.Errorf("codes counted = %v, want RZ-RT-025", codes)
			}
		})
	}
}

// TestSubscribersShareNothing covers clients with the same subscription, on sessions and
// over Server-Sent Events: each has a connection of its own at the service, opened with its
// own credentials, gets the events of that alone, and ends for itself.
func TestSubscribersShareNothing(t *testing.T) {
	n := talks{}.open(t)
	defer n.resting()()
	eventFor := func(who string) string { return `{"data":{"news":{"text":"for ` + who + `"}}}` }
	guests := map[string]*guest{}
	providers := map[string]provider{}
	for _, who := range []string{"ada", "grace"} {
		g := n.meet("Authorization", "Bearer "+who)
		g.tells(begins("a", watch))
		guests[who], providers[who] = g, n.provider()
	}
	c := n.follow("/graphql", watch, "Authorization", "Bearer joan")
	providers["joan"] = n.provider()
	c.began()
	for who, p := range providers {
		if got := p.asked.header.Values("Authorization"); !slices.Equal(got, []string{"Bearer " + who}) {
			t.Errorf("the subscription of %s was opened with the credentials %q", who, got)
		}
	}
	for range 2 {
		providers["joan"].gives(eventFor("joan"))
		if got := c.next(); got != eventOf(eventFor("joan")) {
			t.Errorf("joan gets %q, want the own event", got)
		}
		for who, g := range guests {
			providers[who].gives(eventFor(who))
			g.hears(gets("a", eventFor(who)))
		}
	}
	guests["ada"].tells(ended("a"))
	providers["ada"].left()
	providers["joan"].completes()
	n.wantEvents(c, 2, eventOf(eventFor("joan"))+eventOf(eventFor("joan"))+lastEvent)
	providers["grace"].gives(eventFor("grace"))
	guests["grace"].hears(gets("a", eventFor("grace")))
	providers["grace"].completes()
	guests["grace"].hears(ended("a"))
	for _, g := range guests {
		g.leaves()
		g.wantRecord(1000, "")
	}
}

// TestSessionCredentials covers what a service gets of the client of a session: the header
// section of the handshake as the Policies have left it, for each operation, without what
// belongs to the connection. What a Policy has taken off is in none of its requests, and
// what the client says in connection_init goes neither to a service nor to a Policy.
func TestSessionCredentials(t *testing.T) {
	const secret = "the token of a client"
	seen := &notes{}
	n := talks{
		route: attached("own", "fields"), docs: []string{
			policy("fields", v1alpha1.PolicyTypeHeaders, `{request: {remove: [authorization, cookie], set: [{name: X-Subject, value: p1}]}}`, ""),
			pluginPolicy("own", "onRequestHeaders, onRequestBody", ""),
		},
		replace: plugins{"own": func(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
			b, _ := x.Message().Body(ctx)
			seen.add(strings.TrimSpace(p.String() + " " + string(b)))
			return filter.Next()
		}}.as(),
	}.open(t)
	defer n.resting()()
	g := n.join("/graphql", modern, "Authorization", "Bearer "+secret, "Cookie", "token="+secret, "X-Tenant", "acme")
	g.tells(`{"type":"connection_init","payload":{"authorization":"Bearer ` + secret + `"}}`)
	g.hears(sayAck)
	g.tells(begins("a", me))
	g.hears(gets("a", mine), ended("a"))
	query := n.one()
	s := g.subscribed("a")[0]
	s.completes()
	g.hears(ended("a"))
	for what, got := range map[string]sent{"a query": query, "a subscription": s.asked} {
		for field, values := range got.header {
			if strings.Contains(strings.Join(values, " "), secret) {
				t.Errorf("the service of %s gets %s: %q", what, field, values)
			}
		}
		if got.header.Get("X-Subject") != "p1" || got.header.Get("X-Tenant") != "acme" || strings.Contains(got.body, secret) {
			t.Errorf("the service of %s gets the header %v with %s", what, got.header, got.body)
		}
	}
	for _, field := range []string{"Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Protocol", "Sec-Websocket-Extensions"} {
		if v := query.header.Values(field); len(v) != 0 {
			t.Errorf("the request of a query has %s: %q of the handshake", field, v)
		}
	}
	seen.want(t, "of the session", "onRequestHeaders", "onRequestBody "+operation(me, ""), "onRequestBody "+operation(watch, ""))
	g.leaves()
	g.wantRecord(1000, "")
}

// TestSessionPersistedQueries covers automatic persisted queries on a session: a document
// that one operation has brought runs by its hash for the next one, a query and a
// subscription alike, as on any request to the Route.
func TestSessionPersistedQueries(t *testing.T) {
	n := talks{}.open(t)
	defer n.resting()()
	g := n.meet()
	byHash := func(document string) string { return messageOf("subscribe", "a", `{`+persisted(document)+`}`) }
	g.tells(byHash(me))
	g.hears(messageOf("error", "a", `[`+errorOf("PERSISTED_QUERY_NOT_FOUND", "PersistedQueryNotFound")+`]`))
	g.tells(messageOf("subscribe", "a", operation(me, ","+persisted(me))))
	g.hears(gets("a", mine), ended("a"))
	n.ups.take()
	g.tells(byHash(me))
	g.hears(gets("a", mine), ended("a"))
	if got := n.one(); !strings.Contains(got.body, me) {
		t.Errorf("the service got %s, want the document", got.body)
	}
	if res := n.ask("/graphql", `{`+persisted(me)+`}`); res.Code != http.StatusOK || res.Body.String() != mine {
		t.Errorf("a request by the hash is answered with %d %s", res.Code, res.Body)
	}
	for _, payload := range []string{operation(watch, ","+persisted(watch)), `{` + persisted(watch) + `}`} {
		g.tells(messageOf("subscribe", "a", payload))
		s := n.socket()
		if got := s.takes(t); !strings.Contains(got, watch) {
			t.Errorf("the service got %s, want the document", got)
		}
		s.completes()
		g.hears(ended("a"))
	}
	g.leaves()
	g.wantRecord(1000, "")
}

// TestSessionQuota covers a quota Policy on operations: each is charged as a request of its
// own, and settles at its own end with how that was, on a session and over Server-Sent
// Events.
func TestSessionQuota(t *testing.T) {
	quota := &charger{}
	n := talks{
		route: attached("keys", "calls"), docs: partner(2),
		replace: map[v1alpha1.PolicyType]filter.Factory{v1alpha1.PolicyTypeQuota: chargers{quota}},
	}.open(t)
	defer n.resting()()
	settled := func(what string, want ...filter.Final) {
		t.Helper()
		waitUntil(t, "the quota of "+what, func() bool { return quota.settled() >= len(want) })
		if got := quota.settle(); !slices.Equal(got, want) {
			t.Errorf("the quota of %s settles with %+v, want %+v", what, got, want)
		}
	}
	served := filter.Final{Status: http.StatusOK, Committed: true, UpstreamReached: true}
	g := n.meet("X-Api-Key", partnerKey)
	g.tells(begins("a", me))
	g.hears(gets("a", mine), ended("a"))
	settled("a query", served)
	g.tells(begins("a", "{me{"))
	g.hears(messageOf("error", "a", "["+errorAt("expected a selection, found the end of the document", 5)+"]"))
	settled("an operation that does not parse", filter.Final{Status: http.StatusBadRequest, Code: "RZ-RT-033", Committed: true})
	s := g.subscribed("a")[0]
	s.gives(news)
	g.hears(gets("a", news))
	if got := quota.settle(); len(got) != 0 {
		t.Errorf("the quota of a subscription settles with %+v while that goes on", got)
	}
	s.completes()
	g.hears(ended("a"))
	settled("a subscription", served)
	s = g.subscribed("a")[0]
	s.gives(news)
	g.hears(gets("a", news))
	s.Leave()
	g.hears(dropped)
	broken := served
	broken.Code = "RZ-UP-009"
	settled("a subscription that breaks off", broken)
	s = g.subscribed("a")[0]
	g.tells(ended("a"))
	s.left()
	settled("a subscription that its client lets go of before it has an event", filter.Final{UpstreamReached: true})
	answer := n.ups.answer
	n.ups.answer = func(sent) reply { return reply{err: errors.New("reset")} }
	g.tells(begins("a", me))
	g.hears(denied("a", "RZ-UP-007", "Bad Gateway"))
	settled("a query without an answer", filter.Final{Status: http.StatusBadGateway, Code: "RZ-UP-007", Committed: true, UpstreamReached: true})
	g.leaves()
	settled("the session", filter.Final{Status: http.StatusSwitchingProtocols, Committed: true, UpstreamReached: true})

	n.ups.answer = answer
	c := n.follow("/graphql", watch, "X-Api-Key", partnerKey)
	p := n.provider()
	c.began()
	p.gives(news)
	c.next()
	if got := quota.settle(); len(got) != 0 {
		t.Errorf("the quota of an event stream settles with %+v while that goes on", got)
	}
	p.completes()
	n.wantEvents(c, 1, eventOf(news)+lastEvent)
	settled("an event stream", served)
	if want := []string{"GET", "POST", "POST", "POST", "POST", "POST", "POST", "POST"}; !slices.Equal(quota.methods(), want) {
		t.Errorf("the quota was asked for %q, want %q", quota.methods(), want)
	}
}

// chargers is the Factory of a charger.
type chargers struct{ c *charger }

// Build implements filter.Factory.
func (f chargers) Build(context.Context, filter.BuildEnv) (filter.Filter, error) { return f.c, nil }

// settled returns how many calls of onLog there were since settle.
func (c *charger) settled() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.finals)
}

// settle returns the outcomes that onLog has shown since the last call.
func (c *charger) settle() []filter.Final {
	c.mu.Lock()
	defer c.mu.Unlock()
	got := c.finals
	c.finals = nil
	return got
}

// methods returns the methods of the requests that the charger was asked for.
func (c *charger) methods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	methods := make([]string, len(c.asked))
	for i, a := range c.asked {
		methods[i], _, _ = strings.Cut(a, " ")
	}
	return methods
}

// TestSubscribersLeaveNothing checks that some hundred clients, with operations of each kind
// on a session or with an event stream, whose subscriptions end in every way that a client
// or a service has, leave the Node with the goroutines and the memory that it had before.
func TestSubscribersLeaveNothing(t *testing.T) {
	const batches, atOnce = 8, 24
	// perClient is less than the reservation of one stream.
	const perClient = 8 << 10
	onSession := []func(g *guest, p provider){
		func(g *guest, p provider) {
			p.completes()
			g.hears(ended("s"))
			g.leaves()
		},
		func(g *guest, p provider) {
			g.Bye(1000, "")
			p.left()
			g.ends(1000, "")
		},
		func(g *guest, p provider) {
			g.Leave()
			p.left()
		},
		func(g *guest, p provider) {
			p.breaks()
			g.hears(denied("s", "RZ-UP-009", "Bad Gateway"))
			g.tells(begins("s", me))
			g.hears(gets("s", mine), ended("s"))
			g.leaves()
		},
		func(g *guest, p provider) {
			g.tells(begins("s", me))
			p.left()
			g.ends(4409, "Subscriber for s already exists")
		},
	}
	overStream := []func(leave func(), p provider){
		func(_ func(), p provider) { p.completes() },
		func(_ func(), p provider) { p.breaks() },
		func(leave func(), p provider) {
			leave()
			p.left()
		},
	}
	for transport, lines := range transports() {
		t.Run(transport, func(t *testing.T) {
			n := talks{upstream: lines}.open(t)
			n.streaming()
			batch := func(t *testing.T) {
				own := *n
				kit := *n.kit
				own.kit, kit.t = &kit, t
				guests, services := make([]*guest, atOnce), make([]provider, atOnce)
				for i := range guests {
					guests[i] = own.meet()
					guests[i].tells(begins("q", me))
					guests[i].hears(gets("q", mine), ended("q"))
					guests[i].tells(begins("s", watch))
					services[i] = own.provider()
				}
				for i, g := range guests {
					services[i].gives(news)
					g.hears(gets("s", news))
					onSession[i%len(onSession)](g, services[i])
					<-g.over
				}
				clients, leave := make([]*liveClient, atOnce), make([]func(), atOnce)
				for i := range clients {
					var ctx context.Context
					ctx, leave[i] = context.WithCancel(t.Context())
					defer leave[i]()
					clients[i] = own.liveDo(own.request(http.MethodPost, "/graphql", operation(watch, ""), "Content-Type", "application/json", "Accept", "text/event-stream").WithContext(ctx))
					services[i] = own.provider()
					clients[i].began()
				}
				for i, c := range clients {
					services[i].gives(news)
					c.next()
					overStream[i%len(overStream)](leave[i], services[i])
					c.ends()
				}
			}
			// settled has the test let go of what it keeps of the clients itself.
			settled := func() (goroutines int, bytes int64) {
				waitUntil(t, "the end of every request", func() bool { return n.units.InUse() == 0 && pins(n.active) == 0 })
				n.alog.Forget()
				n.tracer.Forget()
				n.ups.mu.Lock()
				n.ups.got = nil
				n.ups.mu.Unlock()
				return runtime.NumGoroutine(), heap()
			}
			t.Run("before", batch)
			goroutines, before := settled()
			for i := range batches {
				t.Run("batch "+strconv.Itoa(i), batch)
			}
			waitUntil(t, "the end of every goroutine", func() bool { return runtime.NumGoroutine() <= goroutines })
			if _, after := settled(); after-before > batches*2*atOnce*perClient {
				t.Errorf("the heap went from %d to %d bytes over %d clients", before, after, batches*2*atOnce)
			}
			if n.budget.Used() != 0 || n.units.LongLived() != 0 {
				t.Errorf("the Node holds %d bytes and %d places of the share", n.budget.Used(), n.units.LongLived())
			}
		})
	}
}
