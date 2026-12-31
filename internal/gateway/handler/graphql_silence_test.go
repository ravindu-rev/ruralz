// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// What a client gets of a session or an event stream that has nothing to say
// (docs/architecture/07-multi-protocol.md "Silence toward a client").

const (
	// usual is how long that lasts without a Policy.
	usual = 15 * time.Second

	// sayAlive is what a client of graphql-ws gets then, and aside that of an event stream.
	sayAlive = `{"type":"ka"}`
	aside    = ":\n\n"
)

// awaits waits until something is due once the time d has gone by, and returns when that is.
func (n *served) awaits(d time.Duration) time.Time {
	n.t.Helper()
	at := n.clk.Now().Add(d)
	if err := n.clk.BlockUntilDue(n.t.Context(), at); err != nil {
		n.t.Fatal(err)
	}
	return at
}

// passes has the time d go by, once something waits for just that.
func (n *served) passes(d time.Duration) {
	n.t.Helper()
	n.clk.Set(n.awaits(d))
}

// wantNext checks what the client c gets next.
func (n *served) wantNext(c *liveClient, want string) {
	n.t.Helper()
	if got := c.next(); got != want {
		n.t.Fatalf("the client gets %q, want %q", got, want)
	}
}

// TestSilentSession covers a session of graphql-transport-ws without a message: its client
// gets a ping 15 seconds after the last message that it got, again and again. What the
// client says, its pong too, breaks no silence of the Node.
func TestSilentSession(t *testing.T) {
	for way, of := range ways() {
		t.Run(way, func(t *testing.T) {
			n := of.open(t, attachments{})
			defer n.resting()()
			g := n.join(of.path, modern)
			g.tells(sayPing)
			g.hears(sayPong)
			g.idle()
			n.clk.Advance(time.Second)
			g.tells(sayInit)
			g.hears(sayAck)
			g.idle()
			// The silence has begun anew a second later.
			n.passes(usual - time.Second)
			n.passes(time.Second)
			g.hears(sayPing)
			g.tells(sayPong)
			g.idle()
			n.clk.Advance(usual / 2)
			g.tells(sayPong)
			g.idle()
			n.passes(usual - usual/2)
			g.hears(sayPing)

			g.tells(begins("a", lent))
			s := n.socket()
			s.takes(t)
			n.clk.Advance(usual / 2)
			s.gives(lentText)
			g.hears(gets("a", lentText))
			n.passes(usual - usual/2)
			n.passes(usual / 2)
			g.hears(sayPing)
			g.tells(sayPong)
			s.completes()
			g.hears(ended("a"))
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}

// TestSilentLegacySession covers a session of graphql-ws without a message, whose client gets
// a ka. The library of that protocol ends its session where it misses the ka that it expects
// after each one, whatever else it gets, so from the first silence on one comes in each
// interval.
func TestSilentLegacySession(t *testing.T) {
	for way, of := range ways() {
		t.Run(way, func(t *testing.T) {
			n := of.open(t, attachments{})
			defer n.resting()()
			g := n.join(of.path, legacy)
			// A session has an hour, where another request of the Route has as long as this
			// silence.
			n.awaits(time.Hour)
			n.passes(usual)
			g.hears(sayAlive)
			g.leaves()

			g = n.join(of.path, legacy)
			g.tells(sayInit)
			g.hears(sayAck)
			g.idle()
			n.clk.Advance(5 * time.Second)
			g.tells(starts(lent))
			s := n.socket()
			s.takes(t)
			s.gives(lentText)
			g.hears(yields(lentText))
			// The first ka waits for a silence.
			n.passes(usual - 5*time.Second)
			n.passes(5 * time.Second)
			g.hears(sayAlive)
			for range 2 {
				n.clk.Advance(5 * time.Second)
				s.gives(lentText)
				g.hears(yields(lentText))
				n.passes(usual - 5*time.Second)
				g.hears(sayAlive)
			}
			s.completes()
			g.hears(ended("a"))
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}

// TestSilentEvents covers an event stream without an event, over either transport of its
// service: the client gets a comment 15 seconds after the last bytes that it got. The
// comments count among the bytes of the response, and are no messages.
func TestSilentEvents(t *testing.T) {
	for way, of := range ways() {
		for transport, lines := range transports() {
			t.Run(way+" over "+transport, func(t *testing.T) {
				n := of.open(t, attachments{upstream: lines})
				defer n.resting()()
				n.streaming()
				c := n.follow(of.path, lent)
				p := n.provider()
				c.began()
				for range 2 {
					n.passes(usual)
					n.wantNext(c, aside)
				}
				n.clk.Advance(usual / 2)
				p.gives(lentText)
				n.wantNext(c, eventOf(lentText))
				n.passes(usual)
				n.wantNext(c, aside)
				p.completes()
				n.wantEvents(c, 1, aside+aside+eventOf(lentText)+aside+lastEvent)
			})
		}
	}
}

// TestSilenceOfAPolicy covers how long a client hears nothing by the validation.graphql
// Policies that apply to it: as long as the least that one of them sets, where one that
// leaves the field out has its default. It hears nothing at all where all of them have 0.
func TestSilenceOfAPolicy(t *testing.T) {
	const beside = "  slot: own\n"
	for _, tt := range []struct {
		name string
		// all and own are the configs of the Policies on the Gateway and on the Route, "" for
		// none.
		all, own string
		// more has further spec lines of the latter.
		more string
		// every is the interval, 0 for none.
		every time.Duration
	}{
		{"a shorter one", "", `{keepAlive: 2s}`, "", 2 * time.Second},
		{"a longer one", "", `{keepAlive: 1m}`, "", time.Minute},
		{"none", "", `{keepAlive: 0s}`, "", 0},
		{"nothing", "", `{maxDepth: 3}`, "", usual},
		{"a longer one in the place of the Gateway's", `{keepAlive: 2s}`, `{keepAlive: 1m}`, "", time.Minute},
		{"none in the place of the Gateway's", `{maxDepth: 3}`, `{keepAlive: 0s}`, "", 0},
		{"two", `{keepAlive: 20s}`, `{keepAlive: 1m}`, beside, 20 * time.Second},
		{"one and none", `{keepAlive: 0s}`, `{keepAlive: 1m}`, beside, time.Minute},
		{"a longer one and nothing", `{keepAlive: 20s}`, `{maxDepth: 3}`, beside, usual},
		{"a Policy that does not apply", "", `{keepAlive: 2s}`, "  when: \"'x-guest' in request.headers\"\n", usual},
	} {
		of := talks{}
		if tt.all != "" {
			of.docs, of.edge = append(of.docs, operationRules("all", tt.all, "")), attached("all")
		}
		if tt.own != "" {
			of.docs, of.route = append(of.docs, operationRules("own", tt.own, tt.more)), attached("own")
		}
		for _, protocol := range []string{modern, legacy} {
			t.Run(tt.name+", for "+protocol, func(t *testing.T) {
				n := of.open(t)
				defer n.resting()()
				g := n.join("/graphql", protocol)
				g.tells(sayInit)
				g.hears(sayAck)
				g.idle()
				if tt.every == 0 {
					n.clk.Advance(30 * time.Minute)
				} else {
					n.passes(tt.every)
					g.hears(map[string]string{modern: sayPing, legacy: sayAlive}[protocol])
				}
				if protocol == modern {
					g.tells(begins("a", me))
					g.hears(gets("a", mine), ended("a"))
				} else {
					g.tells(starts(me))
					g.hears(yields(mine), ended("a"))
				}
				g.leaves()
				g.wantRecord(1000, "")
			})
		}
		t.Run(tt.name+", for events", func(t *testing.T) {
			n := of.open(t)
			defer n.resting()()
			c := n.follow("/graphql", watch)
			p := n.provider()
			c.began()
			if tt.every == 0 {
				n.clk.Advance(30 * time.Minute)
			} else {
				n.passes(tt.every)
				n.wantNext(c, aside)
			}
			p.gives(news)
			n.wantNext(c, eventOf(news))
			p.completes()
			<-c.done
		})
	}
}

// TestSilenceBeforeTheAcknowledgment covers a client of graphql-transport-ws that takes its
// time to say connection_init: it gets no ping before that is acknowledged.
func TestSilenceBeforeTheAcknowledgment(t *testing.T) {
	// Nothing else is due at the ends of such silences, least of all the time to say
	// connection_init.
	const every = 1250 * time.Millisecond
	n := talks{route: attached("own"), docs: []string{operationRules("own", `{keepAlive: 1250ms}`, "")}}.open(t)
	defer n.resting()()
	g := n.join("/graphql", modern)
	// With its pong the session has begun.
	g.tells(sayPing)
	g.hears(sayPong)
	n.passes(every)
	// The next silence is under way before the acknowledgment breaks it.
	n.awaits(every)
	n.clk.Advance(time.Second)
	g.tells(sayInit)
	g.hears(sayAck)
	g.idle()
	n.passes(every - time.Second)
	n.passes(time.Second)
	g.hears(sayPing)
	g.leaves()
	g.wantRecord(1000, "")
}

// TestSilenceBehindAChunkPolicy covers results that a Policy keeps from their client, which
// break no silence: for the client nothing has happened.
func TestSilenceBehindAChunkPolicy(t *testing.T) {
	none := chunked("", func(c filter.Chunk) filter.Result {
		if err := c.Replace(nil); err != nil {
			return filter.Undecided("", err)
		}
		return filter.Next()
	})
	t.Run("a session", func(t *testing.T) {
		n := none.open(t)
		defer n.resting()()
		g := n.meet()
		g.tells(begins("a", watch))
		s := n.socket()
		s.takes(t)
		n.clk.Advance(10 * time.Second)
		s.gives(news)
		s.idle()
		n.passes(5 * time.Second)
		g.hears(sayPing)
		s.completes()
		g.hears(ended("a"))
		g.leaves()
		g.wantRecord(1000, "")
	})
	t.Run("events", func(t *testing.T) {
		n := none.open(t)
		defer n.resting()()
		c := n.follow("/graphql", watch)
		p := n.provider()
		c.began()
		n.clk.Advance(10 * time.Second)
		p.gives(news)
		p.idle()
		n.passes(5 * time.Second)
		n.wantNext(c, aside)
		p.completes()
		<-c.done
	})
}

// TestPongCostsNoOperation covers the pongs of a client whose session has a place for one
// operation and begins one in a second: they take neither, however many there are.
func TestPongCostsNoOperation(t *testing.T) {
	n := talks{route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 1, sessionOperationsPerSecond: 1}`, "")}}.open(t)
	defer n.resting()()
	g := n.meet()
	g.idle()
	n.passes(usual)
	g.hears(sayPing)
	for range 20 {
		g.tells(sayPong)
	}
	g.tells(begins("a", me))
	g.hears(gets("a", mine), ended("a"))
	g.tells(sayPong, begins("b", me))
	g.hears(denied("b", "RZ-RT-033", "the session begins more than 1 operations in a second"))
	g.leaves()
	g.wantRecord(1000, "")
}

// TestSilenceTakesATimer covers what the Node holds to break the silence of a client: one
// timer, and neither memory nor an in-flight unit. Of two Nodes that do the same, one leaves
// its clients in silence.
func TestSilenceTakesATimer(t *testing.T) {
	type held struct {
		bytes, units int64
		timers       int
	}
	holds := func(n *served) held { return held{n.budget.Used(), n.units.InUse(), n.clk.Pending()} }
	loud, quiet := talks{}.open(t), talks{quiet: true}.open(t)
	defer loud.resting()()
	defer quiet.resting()()
	rest := holds(quiet)
	if got := holds(loud); got != rest {
		t.Fatalf("the Nodes hold %+v and %+v before the first client, want the same", got, rest)
	}
	// settle waits until loud holds as much as quiet and more timers: one that a step has
	// left, such as that of a connection which has closed, stops a moment later.
	settle := func(what string, more int) {
		t.Helper()
		var got, want held
		defer func() {
			if t.Failed() {
				t.Logf("%s: the Node holds %+v, want %+v", what, got, want)
			}
		}()
		waitUntil(t, what, func() bool {
			got, want = holds(loud), holds(quiet)
			want.timers += more
			return got == want && (more > 0 || got == rest)
		})
	}
	talk := func(n *served) *guest {
		g := n.meet()
		g.idle()
		return g
	}
	g, h := talk(loud), talk(quiet)
	loud.awaits(usual)
	settle("one timer for the silence of a session", 1)
	g.leaves()
	h.leaves()
	settle("the end of both sessions", 0)
	listen := func(n *served) (ends func()) {
		c := n.follow("/graphql", watch)
		p := n.provider()
		c.began()
		p.gives(news)
		c.next()
		p.idle()
		return func() {
			p.completes()
			<-c.done
		}
	}
	endsLoud, endsQuiet := listen(loud), listen(quiet)
	loud.awaits(usual)
	settle("one timer for the silence of an event stream", 1)
	endsLoud()
	endsQuiet()
}

// TestSilenceEndsWithTheSession covers what a ping and a comment do not change: the timeout of
// the Route ends a session and an event stream that say nothing else.
func TestSilenceEndsWithTheSession(t *testing.T) {
	of := talks{route: "  timeout: 12s\n" + attached("own"), docs: []string{operationRules("own", `{keepAlive: 5s}`, "")}}
	t.Run("a session", func(t *testing.T) {
		n := of.open(t)
		defer n.resting()()
		g := n.meet()
		g.idle()
		for range 2 {
			n.passes(5 * time.Second)
			g.hears(sayPing)
			g.tells(sayPong)
			g.idle()
		}
		n.passes(2 * time.Second)
		g.ends(1001, "")
		g.wantRecord(1001, "")
	})
	t.Run("events", func(t *testing.T) {
		n := of.open(t)
		defer n.resting()()
		c := n.follow("/graphql", watch)
		p := n.provider()
		c.began()
		for range 2 {
			n.passes(5 * time.Second)
			n.wantNext(c, aside)
		}
		n.passes(2 * time.Second)
		p.left()
		got, aborted := c.ends()
		if before, d := errorEvent(t, got); aborted || before != aside+aside || d.Code != "RZ-UP-009" {
			t.Errorf("aborted %t, the client got %q and the problem %+v, want two comments and RZ-UP-009", aborted, before, d)
		}
	})
}

// TestSilenceGoesAway covers a session that has to go away while its client waits for the
// answer to a query, and that says nothing else then, however long the answer takes.
func TestSilenceGoesAway(t *testing.T) {
	for _, why := range []string{codeGrace, codeDrain} {
		for _, protocol := range []string{modern, legacy} {
			t.Run(protocol+" for "+why, func(t *testing.T) {
				n := talks{route: attached("own"), docs: []string{operationRules("own", `{keepAlive: 2s}`, "")}}.open(t)
				defer n.resting()()
				g := n.join("/graphql", protocol)
				g.tells(sayInit)
				g.hears(sayAck)
				asked, goOn := n.waiting()
				if protocol == modern {
					g.tells(begins("a", me))
				} else {
					g.tells(starts(me))
				}
				s := <-asked
				n.away(g, why)
				n.clk.Advance(4 * time.Second)
				close(goOn)
				if protocol == modern {
					g.hears(gets("a", mine), ended("a"))
				} else {
					g.hears(yields(mine), ended("a"))
				}
				n.givenUp(s)
				g.ends(1001, "")
				g.wantRecord(1001, "")
			})
		}
	}
}

// TestSilenceOfAClientThatIsGone covers a client that takes no ping and no comment: the Node
// learns so that nobody is there, 30 seconds later, and the service of its subscription hears
// it.
func TestSilenceOfAClientThatIsGone(t *testing.T) {
	t.Run("a session", func(t *testing.T) {
		n := talks{route: attached("own"), docs: []string{operationRules("own", `{keepAlive: 40s}`, "")}}.open(t)
		defer n.resting()()
		g := n.meet()
		s := g.subscribed("a")[0]
		g.idle()
		s.idle()
		// By then the time of what the client has taken is over, and nothing else is due 30
		// seconds later.
		n.passes(40 * time.Second)
		n.passes(websocket.DefaultWriteTimeout)
		s.left()
		g.hears(sayPing)
		g.ends(1013, "")
		g.wantRecord(1013, "")
	})
	t.Run("events", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		c := n.follow("/graphql", watch)
		p := n.provider()
		c.began()
		resume := c.stallFrom()
		defer resume()
		n.passes(usual)
		<-c.stalled
		n.clk.Advance(WriteWindow)
		p.left()
		if got, _ := c.ends(); got != "" {
			t.Errorf("the client got %q, want nothing", got)
		}
		n.wantStream("", 0, 0)
	})
}

// TestCommentsOfAService covers a service that keeps its own event stream busy with
// comments: they are between it and the Node, whose client gets those of the Node alone.
func TestCommentsOfAService(t *testing.T) {
	n := talks{upstream: overEvents}.open(t)
	defer n.resting()()
	n.streaming()
	c := n.follow("/graphql", watch)
	p := n.provider()
	c.began()
	for range 3 {
		n.clk.Advance(4 * time.Second)
		p.idle()
	}
	n.passes(3 * time.Second)
	n.wantNext(c, aside)
	p.gives(news)
	n.wantNext(c, eventOf(news))
	p.completes()
	n.wantEvents(c, 1, aside+eventOf(news)+lastEvent)
}

// TestNoCommentBeforeTheEvents covers what has no comments: a response that has not begun,
// since its service has yet to take the subscription, and one with the one result of a query.
func TestNoCommentBeforeTheEvents(t *testing.T) {
	n := talks{route: attached("own"), docs: []string{operationRules("own", `{keepAlive: 1s}`, "")}}.open(t)
	defer n.resting()()
	c := n.follow("/graphql", watch)
	s := n.socket()
	s.Want(inText, sayInit)
	s.Send(wspeer.Fin|wspeer.Pong, "")
	n.clk.Advance(3 * time.Second)
	s.Send(inText, sayAck)
	if f := s.Next(); !strings.Contains(string(f.Payload), `"subscribe"`) {
		t.Fatalf("the service got the frame %v, want an operation", f)
	}
	c.began()
	n.passes(time.Second)
	n.wantNext(c, aside)
	s.completes()
	n.wantEvents(c, 0, aside+lastEvent)

	asked, goOn := n.waiting()
	r := n.forEvents(http.MethodPost, "/graphql", me, eventsOnly)
	c = n.liveDo(r)
	<-asked
	n.clk.Advance(3 * time.Second)
	close(goOn)
	n.wantEvents(c, 1, eventOf(mine)+lastEvent)
}
