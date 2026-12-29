// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What the metrics of a Route tell of the operations of its GraphQL sessions
// (docs/architecture/07-multi-protocol.md "End of an operation").

// operations is what the metrics of a Route have of the operations of its sessions.
type operations struct{ *handlertest.RouteHandles }

// operations has the Route on path record from here on what the test can read.
func (n *served) operations(path string) operations {
	n.t.Helper()
	of := operations{handlertest.NewRoute()}
	for _, rt := range n.active.Routes {
		if rt.Name == strings.TrimPrefix(path, "/") {
			rt.Metrics = of.M
			return of
		}
	}
	n.t.Fatalf("no Route on %s", path)
	return of
}

// text tells how many operations came to each result, and the seconds that those of each
// type took, the shortest first, such as "completed=2 query=[0 3]".
func (of operations) text() string {
	var got []string
	for i, result := range catalog.SessionOperationResults() {
		if v := of.Operations[i].Value(); v != 0 {
			got = append(got, result+"="+strconv.FormatInt(v, 10))
		}
	}
	for i, typ := range catalog.SessionOperationTypes() {
		var seconds []float64
		for _, v := range of.Lasted[i].Values() {
			seconds = append(seconds, float64(v)/float64(time.Second))
		}
		if slices.Sort(seconds); len(seconds) != 0 {
			got = append(got, fmt.Sprintf("%s=%v", typ, seconds))
		}
	}
	return strings.Join(got, " ")
}

// want checks the text of the operations.
func (of operations) want(t *testing.T, want string) {
	t.Helper()
	if got := of.text(); got != want {
		t.Errorf("the operations count as %q, want %q", got, want)
	}
}

// TestSessionOperationResults covers what becomes of an operation on a session, of a Route
// to a service and of one with a supergraph: it is completed where it has come to its end,
// refused where no service was to get it, failed where something kept it from its end since,
// and canceled where its client has let go of it, or of the session. All but a refused one
// have the time that they took.
func TestSessionOperationResults(t *testing.T) {
	const none = `[{"message":"no loans","path":["lent"]}]`
	for _, tt := range []struct {
		name string
		attachments
		docs []string
		// play has the client say what it says, and over is set where the session is over by
		// then.
		play func(n *served, g *guest)
		over bool
		want string
	}{
		{name: "a query", play: func(n *served, g *guest) {
			asked, goOn := n.waiting()
			g.tells(begins("a", overdue))
			<-asked
			n.clk.Advance(2 * time.Second)
			close(goOn)
			g.hears(gets("a", overdueText), ended("a"))
		}, want: "completed=1 query=[2]"},
		{name: "a subscription", play: func(n *served, g *guest) {
			g.tells(begins("a", lent))
			s := n.socket()
			s.takes(n.t)
			n.clk.Advance(3 * time.Second)
			s.gives(lentText)
			g.hears(gets("a", lentText))
			s.completes()
			g.hears(ended("a"))
		}, want: "completed=1 subscription=[3]"},
		{name: "a subscription that its service has ended with errors", play: func(n *served, g *guest) {
			g.tells(begins("a", lent))
			s := n.socket()
			s.takes(n.t)
			s.Send(inText, messageOf("error", "1", none))
			s.WantGoodbye(1000, "")
			g.hears(messageOf("error", "a", none))
		}, want: "completed=1 subscription=[0]"},
		{name: "a document that does not parse", play: func(_ *served, g *guest) {
			g.tells(begins("a", "{overdue{"))
			g.hears(messageOf("error", "a", "["+errorAt("expected a selection, found the end of the document", 10)+"]"))
		}, want: "refused=1"},
		{name: "an operation that a Policy denies", attachments: attachments{route: attached("rule")}, docs: []string{policy("rule", v1alpha1.PolicyTypeAuthzCEL, `{rule: "!request.body.query.contains('overdue')"}`, "")}, play: func(_ *served, g *guest) {
			g.tells(begins("a", overdue))
			g.hears(denied("a", "RZ-AUTH-010", "Forbidden"))
		}, want: "refused=1"},
		{name: "a subscription whose events a Policy could not read", attachments: attachments{route: attached("hidden")}, docs: []string{policy("hidden", v1alpha1.PolicyTypeTransformResponse, hides, "")}, play: func(_ *served, g *guest) {
			g.tells(begins("a", lent))
			g.hears(denied("a", "RZ-RT-012", "Response Policy failed"))
		}, want: "refused=1"},
		{name: "a query that takes too long", attachments: attachments{route: attached("quiet"), upstream: "  timeout: 1m\n  retries: {attempts: 0}\n"}, docs: []string{operationRules("quiet", `{keepAlive: 0s}`, "")}, play: func(n *served, g *guest) {
			asked, _ := n.waiting()
			g.tells(begins("a", overdue))
			s := <-asked
			n.clk.Advance(15 * time.Second)
			g.hears(denied("a", "RZ-UP-003", "Gateway Timeout"))
			n.givenUp(s)
			g.leaves()
			<-g.over
			// The Endpoint that gave no answer is out for so long.
			n.clk.Advance(30 * time.Second)
		}, over: true, want: "failed=1 query=[15]"},
		{name: "a subscription whose service breaks off", play: func(n *served, g *guest) {
			g.tells(begins("a", lent))
			s := n.socket()
			s.takes(n.t)
			n.clk.Advance(time.Second)
			s.Leave()
			g.hears(dropped)
		}, want: "failed=1 subscription=[1]"},
		{name: "a query that its client lets go of", play: func(n *served, g *guest) {
			asked, _ := n.waiting()
			g.tells(begins("a", overdue))
			s := <-asked
			n.clk.Advance(time.Second)
			g.tells(ended("a"))
			n.givenUp(s)
		}, want: "canceled=1 query=[1]"},
		{name: "a subscription that its client lets go of", play: func(n *served, g *guest) {
			g.tells(begins("a", lent))
			s := n.socket()
			s.takes(n.t)
			n.clk.Advance(time.Second)
			g.tells(ended("a"))
			s.left()
		}, want: "canceled=1 subscription=[1]"},
		{name: "operations that end with their session", play: func(n *served, g *guest) {
			g.tells(begins("a", lent))
			s := n.socket()
			s.takes(n.t)
			asked, _ := n.waiting()
			g.tells(begins("b", overdue))
			q := <-asked
			g.Bye(1000, "")
			s.left()
			n.givenUp(q)
			g.ends(1000, "")
		}, over: true, want: "canceled=2 query=[0] subscription=[0]"},
	} {
		for way, of := range ways() {
			t.Run(tt.name+", "+way, func(t *testing.T) {
				n := of.open(t, tt.attachments, tt.docs...)
				defer n.resting()()
				ops := n.operations(of.path)
				g := n.join(of.path, modern)
				g.tells(sayInit)
				g.hears(sayAck)
				tt.play(n, g)
				if !tt.over {
					g.leaves()
				}
				<-g.over
				ops.want(t, tt.want)
			})
		}
	}
}

// TestSessionOperationReasons covers further reasons of a result: what a service and a Policy
// have to say to an operation, the bounds of the session and of the Node, a fault, and what
// is no operation at all.
func TestSessionOperationReasons(t *testing.T) {
	const none, stop = `[{"message":"not for you"}]`, "RZ-RL-003"
	plugin := func(at phase.Phase, res *filter.Response) talks {
		return talks{
			route: attached("own"), docs: []string{pluginPolicy("own", at.String(), "")},
			replace: plugins{"own": replies(at, res, ofMe)}.as(),
		}
	}
	atService := plugin(phase.OnUpstreamRequest, &filter.Response{Status: http.StatusForbidden, Code: "RZ-PLG-002"})
	atService.route, atService.upstream = "", atService.route
	// asks has the client ask for me, and hear what answers.
	asks := func(answers ...string) func(*served, *guest) {
		return func(_ *served, g *guest) {
			g.tells(begins("a", me))
			g.hears(answers...)
		}
	}
	for _, tt := range []struct {
		name string
		talks
		// protocol is that of the session, modern for "".
		protocol string
		play     func(n *served, g *guest)
		// over is set where the session is over by then.
		over bool
		want string
	}{
		{name: "a mutation", play: func(_ *served, g *guest) {
			g.tells(begins("a", "mutation{pay}"))
			g.hears(gets("a", mine), ended("a"))
		}, want: "completed=1 mutation=[0]"},
		{name: "a result with errors alone", talks: talks{answer: func(sent) reply { return jsonReply(`{"errors":` + none + `}`) }}, play: asks(messageOf("error", "a", none)), want: "completed=1 query=[0]"},
		{name: "a Policy that has the result", talks: plugin(phase.OnRequestBody, &filter.Response{Status: http.StatusOK, Body: []byte(mine)}), play: asks(gets("a", mine), ended("a")), want: "completed=1 query=[0]"},
		{name: "a Policy that ends the operation behind its result", talks: chunked("", func(c filter.Chunk) filter.Result { c.End(""); return filter.Next() }), play: asks(gets("a", mine), ended("a")), want: "completed=1 query=[0]"},

		{name: "a Policy with errors", talks: plugin(phase.OnRequestBody, &filter.Response{Status: http.StatusOK, Body: []byte(`{"errors":` + none + `}`)}), play: asks(messageOf("error", "a", none)), want: "refused=1"},
		{name: "a hash that the Node does not know", play: func(_ *served, g *guest) {
			g.tells(messageOf("subscribe", "a", `{`+persisted(me)+`}`))
			g.hears(messageOf("error", "a", `[`+errorOf("PERSISTED_QUERY_NOT_FOUND", "PersistedQueryNotFound")+`]`))
		}, want: "refused=1"},
		{name: "the bounds of a session", talks: talks{route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 1, sessionOperationsPerSecond: 1}`, "")}}, play: func(_ *served, g *guest) {
			s := g.subscribed("w")[0]
			g.tells(begins("a", me))
			g.hears(denied("a", "RZ-RT-033", "the session has 1 operations, as many as it may have at once"))
			s.completes()
			g.hears(ended("w"))
			g.tells(begins("a", me))
			g.hears(denied("a", "RZ-RT-033", "the session begins more than 1 operations in a second"))
		}, want: "completed=1 refused=2 subscription=[0]"},
		{name: "no in-flight unit", talks: talks{units: 2, edge: "  limits:\n    maxLongLivedPercent: 100\n"}, play: func(_ *served, g *guest) {
			s := g.subscribed("w")[0]
			g.tells(begins("a", me))
			g.hears(denied("a", "RZ-RT-005", "Node at capacity"))
			s.completes()
			g.hears(ended("w"))
		}, want: "completed=1 refused=1 subscription=[0]"},
		{name: "no memory", play: func(n *served, g *guest) {
			giveBack := n.spend()
			g.tells(begins("a", me))
			g.hears(denied("a", "RZ-RT-004", "Buffer budget exhausted"))
			giveBack()
		}, want: "refused=1"},

		{name: "a Policy of the Upstream", talks: atService, play: asks(denied("a", "RZ-PLG-002", "Forbidden")), want: "failed=1 query=[0]"},
		{name: "a service out of reach", talks: talks{answer: func(sent) reply { return reply{err: errors.New("reset")} }}, play: asks(denied("a", "RZ-UP-004", "Bad Gateway")), want: "failed=1 query=[0]"},
		{name: "a service without a result", talks: talks{answer: func(sent) reply { return jsonReply(`{}`) }}, play: asks(denied("a", "RZ-RT-015", "the answer to the operation is no GraphQL result: it has neither data nor errors")), want: "failed=1 query=[0]"},
		{name: "a Policy that ends the operation with a code", talks: chunked("", func(c filter.Chunk) filter.Result { c.End(stop); return filter.Next() }), play: asks(gets("a", mine), denied("a", stop, "Too Many Requests")), want: "failed=1 query=[0]"},
		{name: "a Policy that cannot decide", talks: chunked("", func(filter.Chunk) filter.Result { return filter.Undecided("", errors.New("no decision")) }), play: asks(denied("a", "RZ-PLG-001", "Bad Gateway")), want: "failed=1 query=[0]"},
		{name: "a fault", play: func(n *served, g *guest) {
			s := g.subscribed("w")[0]
			n.ups.answer = func(sent) reply { panic("a fault") }
			g.tells(begins("a", me))
			s.left()
			g.ends(1011, "")
			// The timer of the leg that has panicked runs until its deadline.
			n.clk.Advance(time.Minute)
		}, over: true, want: "failed=1 canceled=1 query=[0] subscription=[0]"},

		{name: "an id again in the old protocol", protocol: legacy, play: func(n *served, g *guest) {
			g.tells(starts(watch))
			first := n.socket()
			first.takes(n.t)
			n.clk.Advance(time.Second)
			g.tells(starts(watch))
			first.left()
			second := n.socket()
			second.takes(n.t)
			second.completes()
			g.hears(ended("a"))
		}, want: "completed=1 canceled=1 subscription=[0 1]"},
		{name: "one that waits for a place when the session goes away", talks: talks{route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 1}`, "")}}, play: func(n *served, g *guest) {
			// Two that are over for their client hold their places until their services have said
			// goodbye.
			for range 2 {
				s := g.subscribed("a")[0]
				g.tells(ended("a"))
				s.Want(inText, ended("1"))
				s.WantClose(1000, "")
			}
			g.hands(begins("a", watch))
			n.sendsAway(codeDrain)
			n.clk.Advance(4 * time.Second)
			g.ends(1001, "")
		}, over: true, want: "canceled=3 subscription=[0 0]"},

		{name: "messages that ask for none", play: func(_ *served, g *guest) {
			g.tells(sayPing)
			g.hears(sayPong)
			g.tells(ended("a"))
			s := g.subscribed("a")[0]
			g.tells(begins("a", me))
			s.left()
			g.ends(4409, "Subscriber for a already exists")
		}, over: true, want: "canceled=1 subscription=[0]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			ops := n.operations("/graphql")
			g := n.join("/graphql", map[string]string{"": modern}[tt.protocol]+tt.protocol)
			g.tells(sayInit)
			g.hears(sayAck)
			tt.play(n, g)
			if !tt.over {
				g.leaves()
			}
			<-g.over
			ops.want(t, tt.want)
		})
	}
}

// TestSessionOperationCountsAtItsEnd covers when an operation counts, which is before its
// client can know of the end, so the goodbye that its service takes is no part of its time;
// and that only the operations of sessions count, and none of a request.
func TestSessionOperationCountsAtItsEnd(t *testing.T) {
	n := talks{}.open(t)
	defer n.resting()()
	ops := n.operations("/graphql")
	if res := n.ask("/graphql", operation(me, "")); res.Code != http.StatusOK {
		t.Fatalf("answered %d %s", res.Code, res.Body)
	}
	c := n.follow("/graphql", watch)
	p := n.provider()
	c.began()
	p.completes()
	n.wantEvents(c, 0, lastEvent)
	ops.want(t, "")

	g := n.meet()
	s := g.subscribed("a")[0]
	g.idle()
	n.clk.Advance(3 * time.Second)
	ops.want(t, "")
	s.Send(inText, ended("1"))
	g.hears(ended("a"))
	ops.want(t, "completed=1 subscription=[3]")
	n.clk.Advance(time.Second)
	s.WantGoodbye(1000, "")
	g.tells(messageOf("subscribe", "a", `{}`))
	g.hears(denied("a", "RZ-RT-033", "the request has neither a document nor the hash of one"))
	ops.want(t, "completed=1 refused=1 subscription=[3]")
	n.ups.answer = func(sent) reply { return reply{err: errors.New("reset")} }
	g.tells(begins("a", me))
	g.hears(denied("a", "RZ-UP-004", "Bad Gateway"))
	const all = "completed=1 refused=1 failed=1 query=[0] subscription=[3]"
	ops.want(t, all)
	g.leaves()
	<-g.over
	ops.want(t, all)
}
