// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// failing is the error of a Filter whose closed failure has code.
func failing(code string) policies {
	return func(filter.Chunk) error { return errcode.Wrap(code, errors.New("the Filter failed")) }
}

// subscribed has p see the messages of a session, of maxChunk bytes at most.
func subscribed(maxChunk int64, p policies) func(*rigOptions) {
	return func(o *rigOptions) { o.policies, o.maxChunk = p, maxChunk }
}

// TestSessionEnds checks how a session ends for each reason there is: what the
// client and the Upstream are told, and what is recorded
// (docs/architecture/07-multi-protocol.md "Session end").
func TestSessionEnds(t *testing.T) {
	away, again, internal := Close{Code: CodeGoingAway}, Close{Code: CodeTryAgain}, Close{Code: CodeInternal}
	none := Close{}
	broken := []byte{fin | 0x20 | text, 0x80, 1, 2, 3, 4}
	for _, tt := range []struct {
		name string
		mods []func(*rigOptions)
		// do is what happens, up to the close frames.
		do func(r *rig)
		// client and upstream are what each gets, nothing for a connection that
		// just ends.
		client, upstream Close
		status           Code
		code             string
	}{
		{
			name:   "the client closes",
			do:     func(r *rig) { r.client.bye(4001, "done") },
			client: Close{Code: 4001, Reason: "done"}, upstream: Close{Code: 4001, Reason: "done"}, status: 4001,
		},
		{
			name:   "the client closes without a code",
			do:     func(r *rig) { r.client.bye(CodeNoStatus, "") },
			client: Close{Code: CodeNoStatus}, upstream: Close{Code: CodeNoStatus}, status: CodeNoStatus,
		},
		{
			name:   "the client breaks the protocol",
			do:     func(r *rig) { r.client.Write(broken) },
			client: Close{Code: CodeProtocol}, upstream: away, status: CodeProtocol,
		},
		{
			name:   "the client sends a text that is none",
			do:     func(r *rig) { r.client.Send(fin|text, "\xff") },
			client: Close{Code: CodeInvalidData}, upstream: away, status: CodeInvalidData,
		},
		{
			name:   "the client vanishes",
			do:     func(r *rig) { r.client.Leave() },
			client: none, upstream: away, status: CodeLost,
		},
		{
			name: "the client vanishes inside a message",
			do: func(r *rig) {
				r.client.Send(text, "a")
				r.upstream.Want(text, "a")
				r.client.Leave()
			},
			client: none, upstream: away, status: CodeLost,
		},
		{
			name:   "the Upstream closes",
			do:     func(r *rig) { r.upstream.bye(CodeNormal, "done") },
			client: Close{Code: CodeNormal, Reason: "done"}, upstream: Close{Code: CodeNormal, Reason: "done"}, status: CodeNormal,
		},
		{
			name:   "the Upstream closes without a code",
			do:     func(r *rig) { r.upstream.bye(CodeNoStatus, "") },
			client: Close{Code: CodeNoStatus}, upstream: Close{Code: CodeNoStatus}, status: CodeNoStatus,
		},
		{
			name:   "the Upstream breaks the protocol",
			do:     func(r *rig) { r.upstream.Write([]byte{fin | 0x20 | text, 0}) },
			client: internal, upstream: Close{Code: CodeProtocol}, status: CodeInternal, code: codeUpstream,
		},
		{
			name:   "the Upstream sends a text that is none",
			do:     func(r *rig) { r.upstream.Send(fin|text, "\xff") },
			client: internal, upstream: Close{Code: CodeInvalidData}, status: CodeInternal, code: codeUpstream,
		},
		{
			name:   "the Upstream vanishes",
			do:     func(r *rig) { r.upstream.Leave() },
			client: internal, upstream: none, status: CodeInternal, code: codeUpstream,
		},
		{
			name: "the client takes nothing in time",
			do: func(r *rig) {
				r.upstream.Send(fin|text, "a")
				r.waitTimer(30 * time.Second)
				r.clk.Advance(30 * time.Second)
				r.client.Want(fin|text, "a")
			},
			client: again, upstream: away, status: CodeTryAgain,
		},
		{
			name: "the Upstream takes nothing in time",
			do: func(r *rig) {
				r.client.Send(fin|text, "a")
				r.waitTimer(30 * time.Second)
				r.clk.Advance(30 * time.Second)
				r.upstream.Want(fin|text, "a")
			},
			client: again, upstream: away, status: CodeTryAgain, code: codeUpstream,
		},
		{
			name:   "a message of the client over the cap",
			mods:   []func(*rigOptions){subscribed(4, func(filter.Chunk) error { return nil })},
			do:     func(r *rig) { r.client.Send(fin|text, "12345") },
			client: Close{Code: CodeTooLarge}, upstream: Close{Code: CodeTooLarge}, status: CodeTooLarge, code: "RZ-RT-013",
		},
		{
			name:   "a message of the Upstream over the cap",
			mods:   []func(*rigOptions){subscribed(4, func(filter.Chunk) error { return nil })},
			do:     func(r *rig) { r.upstream.Send(fin|binry, "12345") },
			client: Close{Code: CodeTooLarge}, upstream: Close{Code: CodeTooLarge}, status: CodeTooLarge, code: "RZ-RT-013",
		},
		{
			name:   "a Policy fails closed",
			mods:   []func(*rigOptions){subscribed(kib, failing("RZ-PLG-001"))},
			do:     func(r *rig) { r.client.Send(fin|text, "a") },
			client: internal, upstream: internal, status: CodeInternal, code: "RZ-PLG-001",
		},
		{
			name: "a Policy ends the session",
			mods: []func(*rigOptions){subscribed(kib, func(c filter.Chunk) error { c.End(""); return nil })},
			do: func(r *rig) {
				r.upstream.Send(fin|text, "last")
				r.client.Want(fin|text, "last")
			},
			client: Close{Code: CodeNormal}, upstream: Close{Code: CodeNormal}, status: CodeNormal,
		},
		{
			name: "a Policy ends the session with a code",
			mods: []func(*rigOptions){subscribed(kib, func(c filter.Chunk) error { c.End("RZ-RL-001"); return nil })},
			do: func(r *rig) {
				r.upstream.Send(fin|text, "last")
				r.client.Want(fin|text, "last")
			},
			client: internal, upstream: internal, status: CodeInternal, code: "RZ-RL-001",
		},
		{
			name:   "a Policy makes of a text what is none",
			mods:   []func(*rigOptions){subscribed(kib, func(c filter.Chunk) error { return c.Replace([]byte("\xff")) })},
			do:     func(r *rig) { r.client.Send(fin|text, "a") },
			client: internal, upstream: internal, status: CodeInternal, code: codeResult,
		},
		{
			name:   "the owner has the session go away",
			do:     func(r *rig) { r.owner.away <- "RZ-RT-016" },
			client: away, upstream: away, status: CodeGoingAway,
		},
		{
			name:   "the Route's deadline",
			do:     func(r *rig) { r.cancel(context.DeadlineExceeded) },
			client: away, upstream: away, status: CodeGoingAway,
		},
		{
			name:   "the client left the request",
			do:     func(r *rig) { r.cancel(context.Canceled) },
			client: none, upstream: away, status: CodeLost,
		},
		{
			name:   "a hard end",
			do:     func(r *rig) { r.owner.end("RZ-RT-014"); r.cancel(errors.New("ended")) },
			client: none, upstream: none, status: CodeLost, code: "RZ-RT-014",
		},
		{
			name:   "somebody ends it",
			do:     func(r *rig) { r.session.End(Both(4000, "RZ-RT-035")); r.session.End(Both(4999, "")) },
			client: Close{Code: 4000}, upstream: Close{Code: 4000}, status: 4000, code: "RZ-RT-035",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, tt.mods...)
			tt.do(r)
			r.client.wantGoodbye(tt.client)
			r.upstream.wantGoodbye(tt.upstream)
			r.wantEnd(tt.status, tt.code)
		})
	}
}

// TestSessionPasses checks a session that goes on: the messages of both peers
// arrive in order, each opcode as it was, and pings are answered on the hop they
// came on and go no further.
func TestSessionPasses(t *testing.T) {
	for _, p := range []policies{nil, func(filter.Chunk) error { return nil }} {
		r := newRig(t, subscribed(kib, p))
		r.client.Send(fin|ping, "client")
		r.client.Want(fin|pong, "client")
		r.client.Send(fin|text, "a question")
		r.upstream.Want(fin|text, "a question")
		r.upstream.Send(fin|ping, "")
		r.upstream.Want(fin|pong, "")
		r.upstream.Send(fin|pong, "unasked")
		r.upstream.Send(fin|binry, "\x00\xff")
		r.client.Want(fin|binry, "\x00\xff")
		r.upstream.Send(fin|text, "")
		r.client.Want(fin|text, "")
		r.client.bye(CodeNormal, "")
		r.client.wantGoodbye(Close{Code: CodeNormal})
		r.upstream.wantGoodbye(Close{Code: CodeNormal})
		r.wantEnd(CodeNormal, "")
		if r.in.count != 1 || r.out.count != 2 {
			t.Errorf("%d messages from the client and %d for it, want 1 and 2", r.in.count, r.out.count)
		}
	}
}

// TestSessionBothClose checks two peers that say goodbye at the same moment: one
// of them is first, both get its close frame, and nobody waits for more. Each peer
// reads while its own close frame is on the way, since the Node may write to it
// before it reads that, and the pipe between them holds nothing.
func TestSessionBothClose(t *testing.T) {
	r := newRig(t)
	for p, code := range map[peer]int{r.client: 4001, r.upstream: 4002} {
		p.Said()
		p.Feed(p.Encode(fin|closes, string(wspeer.ClosePayload(code, ""))))
	}
	first := r.client.Next()
	c, _ := readClose(first.Payload)
	if first.First != fin|closes || c.Code != 4001 && c.Code != 4002 {
		t.Fatalf("the client gets %v, want one of the two close frames", first)
	}
	r.upstream.wantGoodbye(c)
	r.wantEnd(c.Code, "")
}

// TestSessionCloseDeadline checks that a peer that does not do its part of a
// goodbye holds the session for no longer than the close-frame deadline: one that
// does not take its close frame, or answer it, and an Upstream that does not end
// the connection. The connection of a client that did its part ends at once all
// the same.
func TestSessionCloseDeadline(t *testing.T) {
	clientLeaves := func(r *rig) {
		r.client.wantGoodbye(Close{Code: CodeGoingAway})
		r.client.WantEnd()
	}
	for _, tt := range []struct {
		name string
		do   func(r *rig)
	}{
		{"the client takes no close frame", func(r *rig) { r.upstream.wantGoodbye(Close{Code: CodeGoingAway}) }},
		{"the client does not answer it", func(r *rig) {
			r.client.wantAway()
			r.upstream.wantGoodbye(Close{Code: CodeGoingAway})
		}},
		{"the Upstream takes no close frame", clientLeaves},
		{"the Upstream does not answer it", func(r *rig) {
			clientLeaves(r)
			r.upstream.wantAway()
		}},
		{"the Upstream does not end the connection", func(r *rig) {
			clientLeaves(r)
			r.upstream.wantAway()
			r.upstream.bye(CodeGoingAway, "")
		}},
		{"neither does anything", func(*rig) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.owner.away <- "RZ-RT-014"
			tt.do(r)
			// Until then the deadline of the messages in hand is due at the same time.
			waitFor(t, "goodbye of both hops", func() bool { return r.down.in.closing.Load() && r.up.in.closing.Load() })
			r.clk.Advance(CloseTimeout - 1)
			select {
			case e := <-r.done:
				t.Fatalf("the session ended with %+v before the deadline", e)
			default:
			}
			r.clk.Advance(1)
			r.wantEnd(CodeGoingAway, "")
			r.client.WantEnd()
			r.upstream.WantEnd()
		})
	}
}

// TestSessionHastyEnd checks an End that leaves the peers no time: each gets its close
// frame, and the end of the connection right behind it, without an answer.
func TestSessionHastyEnd(t *testing.T) {
	r := newRig(t)
	e := Both(4504, "")
	e.Hasty = true
	r.session.End(e)
	for _, p := range []peer{r.client, r.upstream} {
		p.WantClose(4504, "")
		p.WantEnd()
	}
	r.wantEnd(4504, "")
}

// TestSessionStalledForGood checks a peer that takes nothing of a write past the
// write bound and never comes back: the other learns at once, and both
// connections end after the close-frame deadline, with the write still blocked.
func TestSessionStalledForGood(t *testing.T) {
	r := newRig(t)
	r.upstream.Send(fin|text, "a")
	r.waitTimer(30 * time.Second)
	r.clk.Advance(30 * time.Second)
	r.upstream.wantGoodbye(Close{Code: CodeGoingAway})
	r.waitTimer(30*time.Second + CloseTimeout)
	r.clk.Advance(CloseTimeout)
	r.wantEnd(CodeTryAgain, "")
	if r.out.count != 1 {
		t.Errorf("%d messages came from the Upstream, want 1", r.out.count)
	}
}

// TestSessionGoesAwayBehindItsMessages checks a session asked to go away with a
// message in hand: the message still gets where it goes, the next one is not
// begun, and only then both peers get their close frames.
func TestSessionGoesAwayBehindItsMessages(t *testing.T) {
	for name, p := range map[string]policies{"copied": nil, "through a Policy": func(filter.Chunk) error { return nil }} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, subscribed(kib, p))
			until := func(what string, cond func(g *gate) bool) {
				t.Helper()
				waitFor(t, what, func() bool {
					g := r.session.gate
					g.mu.Lock()
					defer g.mu.Unlock()
					return cond(g)
				})
			}
			r.client.Send(text, "first ")
			if p == nil {
				r.upstream.Want(text, "first ")
			}
			until("message in hand", func(g *gate) bool { return g.inHand == 1 })
			r.owner.away <- "RZ-RT-016"
			until("shut gate", func(g *gate) bool { return g.shut })
			r.client.Feed(wireBytes(true, part{fin | cont, "half", 0}, part{fin | text, "never", 0}, part{fin | closes, string(wspeer.ClosePayload(1001, "")), 0}))
			if p == nil {
				r.upstream.Want(fin|cont, "half")
			} else {
				r.upstream.Want(fin|text, "first half")
			}
			r.upstream.wantGoodbye(Close{Code: CodeGoingAway})
			r.client.wantAway()
			r.wantEnd(CodeGoingAway, "")
			if r.in.count != 1 {
				t.Errorf("%d messages came from the client, want 1", r.in.count)
			}
		})
	}
}

// TestSessionWaitsForMessagesInHandOnlySoLong checks a peer that never finishes
// the message in hand of a session that has to go away: both get their close
// frames after the close-frame deadline, inside the message.
func TestSessionWaitsForMessagesInHandOnlySoLong(t *testing.T) {
	r := newRig(t)
	r.client.Send(text, "never ")
	r.upstream.Want(text, "never ")
	r.owner.away <- "RZ-RT-014"
	r.waitTimer(CloseTimeout)
	r.clk.Advance(CloseTimeout)
	r.client.wantGoodbye(Close{Code: CodeGoingAway})
	r.upstream.wantGoodbye(Close{Code: CodeGoingAway})
	r.wantEnd(CodeGoingAway, "")
}

// TestSessionPeerClosesWhileGoingAway checks a peer that says goodbye before a
// session that has to go away did: its close frame is the session's end.
func TestSessionPeerClosesWhileGoingAway(t *testing.T) {
	r := newRig(t)
	r.client.Send(text, "a")
	r.upstream.Want(text, "a")
	r.owner.away <- "RZ-RT-014"
	r.waitTimer(CloseTimeout)
	r.upstream.bye(4002, "restart")
	r.client.wantGoodbye(Close{Code: 4002, Reason: "restart"})
	r.upstream.wantGoodbye(Close{Code: 4002, Reason: "restart"})
	r.wantEnd(4002, "")
}

// deaf is a connection whose peer is gone while what it sent still waits to be
// read: every write fails.
type deaf struct {
	net.Conn
	writes atomic.Int32
}

// Write implements net.Conn.
func (d *deaf) Write([]byte) (int, error) {
	d.writes.Add(1)
	return 0, errors.New("connection reset by peer")
}

// TestSessionFindsTheGoodbyeBehindAFailedWrite checks a write that fails because
// its peer said goodbye and left: the session ends with what the peer said, once
// it is read, and as one whose peer is gone only when there is nothing.
func TestSessionFindsTheGoodbyeBehindAFailedWrite(t *testing.T) {
	gone := func(near net.Conn) net.Conn { return &deaf{Conn: near} }
	client := func(o *rigOptions) { o.client = gone }
	upstream := func(o *rigOptions) { o.upstream = gone }
	for _, tt := range []struct {
		name string
		mod  func(*rigOptions)
		// from sends what fails to be written, and to is the peer that left.
		from, to func(r *rig) peer
		// find is what the session finds of it.
		find   func(r *rig, p peer)
		told   Close
		status Code
		code   string
	}{
		{
			"the client had closed", client, (*rig).theUpstream, (*rig).theClient,
			func(_ *rig, p peer) { p.bye(4001, "bye") },
			Close{Code: 4001, Reason: "bye"},
			4001, "",
		},
		{
			"the client's connection ended", client, (*rig).theUpstream, (*rig).theClient,
			func(_ *rig, p peer) { p.Leave() },
			Close{Code: CodeGoingAway},
			CodeLost, "",
		},
		{
			"nothing more comes of the client", client, (*rig).theUpstream, (*rig).theClient,
			func(r *rig, _ peer) { r.clk.Advance(CloseTimeout) },
			Close{Code: CodeGoingAway},
			CodeLost, "",
		},
		{
			"the Upstream had closed", upstream, (*rig).theClient, (*rig).theUpstream,
			func(_ *rig, p peer) { p.bye(4002, "bye"); p.Leave() },
			Close{Code: 4002, Reason: "bye"},
			4002, "",
		},
		{
			"nothing more comes of the Upstream", upstream, (*rig).theClient, (*rig).theUpstream,
			func(r *rig, _ peer) { r.clk.Advance(CloseTimeout) },
			Close{Code: CodeInternal},
			CodeInternal, codeUpstream,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, tt.mod)
			tt.from(r).Send(fin|text, "a")
			r.waitTimer(CloseTimeout)
			tt.find(r, tt.to(r))
			tt.from(r).wantGoodbye(tt.told)
			r.wantEnd(tt.status, tt.code)
		})
	}
}

// theClient returns the client.
func (r *rig) theClient() peer { return r.client }

// theUpstream returns the Upstream.
func (r *rig) theUpstream() peer { return r.upstream }

// TestSessionHardEndWhileItCloses checks a hard end that comes while the peers
// still have time to answer: both connections end at once.
func TestSessionHardEndWhileItCloses(t *testing.T) {
	r := newRig(t)
	r.owner.away <- "RZ-RT-014"
	r.client.wantAway()
	r.upstream.wantAway()
	r.owner.end("RZ-RT-014")
	r.cancel(errors.New("the grace period is over"))
	r.wantEnd(CodeGoingAway, "")
	r.client.WantEnd()
	r.upstream.WantEnd()
}

// TestSessionHardEndAsItBeganToClose checks a hard end that came at the moment
// something else ended the session: the goodbye does not wait for peers that take
// nothing.
func TestSessionHardEndAsItBeganToClose(t *testing.T) {
	e, o := NewEngine(clocktest.New(epoch())), &owner{}
	client, _ := clientHop(t, e, pipeSettings())
	upstream, _ := upstreamHop(t, e, pipeSettings(), 0)
	s := e.NewSession(client, upstream, o)
	ctx, cancel := context.WithCancel(t.Context())
	o.end("RZ-RT-016")
	cancel()
	over := make(chan struct{})
	go func() {
		defer close(over)
		s.close(ctx, Both(CodeNormal, ""))
	}()
	await(t, over, "end of both hops")
}

// TestSessionClosesInPeaceWithoutItsRequest checks that the end of the request
// for another reason leaves the goodbye its time.
func TestSessionClosesInPeaceWithoutItsRequest(t *testing.T) {
	r := newRig(t)
	r.cancel(context.DeadlineExceeded)
	r.client.wantGoodbye(Close{Code: CodeGoingAway})
	r.upstream.wantGoodbye(Close{Code: CodeGoingAway})
	r.wantEnd(CodeGoingAway, "")
}

// TestSessionTaskFault checks a Task that panics: both peers get 1011, every
// other goroutine of the session ends, and the panic goes on with its stack, on
// the goroutine of the session.
func TestSessionTaskFault(t *testing.T) {
	r := newRig(t, func(o *rigOptions) {
		o.tasks = []Task{func(context.Context) End { panic("boom") }}
	})
	r.client.wantGoodbye(Close{Code: CodeInternal})
	r.upstream.wantGoodbye(Close{Code: CodeInternal})
	f, ok := await(t, r.fault, "panic").(snapshot.Fault)
	if !ok || f.Value != "boom" || len(f.Stack) == 0 {
		t.Errorf("the session panics with %+v, want the Task's fault", f)
	}
}

// faulty is a connection whose reads panic with what they read.
type faulty struct{ net.Conn }

// Read implements net.Conn.
func (f faulty) Read(p []byte) (int, error) {
	_, _ = f.Conn.Read(p)
	panic("boom")
}

// TestSessionHopFault checks a hop that panics in the loop and once more as it
// is closed: its peer gets its close frame and then the end of the connection,
// the other hop closes in peace, and the first panic goes on.
func TestSessionHopFault(t *testing.T) {
	broken := func(c net.Conn) net.Conn { return faulty{c} }
	for name, tt := range map[string]struct {
		mod         func(*rigOptions)
		peer, other func(*rig) peer
	}{
		"client":   {func(o *rigOptions) { o.client = broken }, (*rig).theClient, (*rig).theUpstream},
		"upstream": {func(o *rigOptions) { o.upstream = broken }, (*rig).theUpstream, (*rig).theClient},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, tt.mod)
			tt.peer(r).Send(fin|text, "a")
			tt.other(r).wantGoodbye(Close{Code: CodeInternal})
			tt.peer(r).wantGoodbye(Close{Code: CodeInternal})
			tt.peer(r).WantEnd()
			if f, ok := await(t, r.fault, "panic").(snapshot.Fault); !ok || f.Value != "boom" || !bytes.Contains(f.Stack, []byte("relay")) {
				t.Errorf("the session panics with %+v, want the fault of the relay", f)
			}
		})
	}
}

// TestSessionLoopFault checks a panic of the loop itself: every goroutine of the
// session ends as with one of a Task, and the panic goes on.
func TestSessionLoopFault(t *testing.T) {
	for _, tt := range []struct {
		name string
		// do has the loop use its clock, which is broken.
		do func(r *rig)
		// told is what both peers get, nothing for connections that just end.
		told Close
	}{
		{"as it begins to go away", func(r *rig) { r.owner.away <- "RZ-RT-014" }, Close{Code: CodeInternal}},
		{"as it closes the hops", func(r *rig) { r.session.End(Both(CodeNormal, "")) }, Close{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var clk *goroutinetest.Clock
			r := newRig(t, func(o *rigOptions) {
				o.clock = func(c clock.Clock) clock.Clock {
					clk = goroutinetest.NewClock(c)
					return clk
				}
			})
			clk.Break()
			tt.do(r)
			r.client.wantGoodbye(tt.told)
			r.upstream.wantGoodbye(tt.told)
			goroutinetest.Check(t, goroutine.Recovered(await(t, r.fault, "panic")))
		})
	}
}

// TestSessionGoesAwayBehindItsAnswers checks a session whose messages the Node itself
// answers, asked to go away with an answer on its way: the client gets the answer, no
// other one begins, and only then the session says goodbye.
func TestSessionGoesAwayBehindItsAnswers(t *testing.T) {
	e, o := NewEngine(clocktest.New(epoch())), &owner{away: make(chan string, 1)}
	client, far := clientHop(t, e, pipeSettings())
	s := e.NewSession(client, nil, o)
	begun, answer, refused := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
	done := make(chan End, 1)
	go func() {
		done <- s.Run(t.Context(), func(ctx context.Context) End {
			if !s.Enter() {
				t.Error("a session takes no answer in hand")
			}
			close(begun)
			<-answer
			refused <- s.Enter()
			if err := client.Write(ctx, true, []byte("the answer")); err != nil {
				t.Errorf("Write = %v", err)
			}
			s.Leave()
			<-ctx.Done()
			return End{}
		})
	}()
	await(t, begun, "answer in hand")
	o.away <- "RZ-RT-016"
	waitFor(t, "shut gate", func() bool {
		s.gate.mu.Lock()
		defer s.gate.mu.Unlock()
		return s.gate.shut
	})
	close(answer)
	far.Want(fin|text, "the answer")
	far.wantGoodbye(Close{Code: CodeGoingAway})
	if end := await(t, done, "end of the session"); end.Status != CodeGoingAway || end.Code != "" {
		t.Errorf("the session ended with %+v, want 1001", end)
	}
	if await(t, refused, "answer to another Enter") {
		t.Error("a session that goes away has taken another answer in hand")
	}
}

// arming is a clock that calls armed before it arms a timer of CloseTimeout.
type arming struct {
	clock.Clock
	armed func()
}

// NewTimer implements clock.Clock.
func (c arming) NewTimer(d time.Duration) clock.Timer {
	if d == CloseTimeout {
		c.armed()
	}
	return c.Clock.NewTimer(d)
}

// TestSessionBeginsNothingInItsLastTime checks a session asked to go away: from the
// moment on in which its last CloseTimeout runs, it takes nothing in hand any more.
func TestSessionBeginsNothingInItsLastTime(t *testing.T) {
	var s *Session
	began := make(chan bool, 1)
	e := NewEngine(arming{Clock: clocktest.New(epoch()), armed: func() {
		taken := s.Enter()
		if taken {
			s.Leave()
		}
		began <- taken
	}})
	client, far := clientHop(t, e, pipeSettings())
	o, done := &owner{away: make(chan string, 1)}, make(chan End, 1)
	s = e.NewSession(client, nil, o)
	go func() {
		done <- s.Run(t.Context(), func(ctx context.Context) End {
			<-ctx.Done()
			return End{}
		})
	}()
	o.away <- "RZ-RT-014"
	if await(t, began, "last time of the session") {
		t.Error("a session whose last time runs has taken a message in hand")
	}
	far.wantGoodbye(Close{Code: CodeGoingAway})
	if end := await(t, done, "end of the session"); end.Status != CodeGoingAway || end.Code != "" {
		t.Errorf("the session ended with %+v, want 1001", end)
	}
}

// TestSessionTasks checks the Tasks of a session that is not a direct one: one
// that has nothing left to do ends nothing, the last of them completes the
// session, and one that returns an End ends it for the others, whose context and
// hops end with it.
func TestSessionTasks(t *testing.T) {
	idle := func(context.Context) End { return End{} }
	t.Run("the last one", func(t *testing.T) {
		e, o := NewEngine(clocktest.New(epoch())), &owner{}
		client, far := clientHop(t, e, pipeSettings())
		done := make(chan End, 1)
		go func() {
			done <- e.NewSession(client, nil, o).Run(t.Context(), idle, func(ctx context.Context) End {
				if err := client.Write(ctx, true, []byte("all there is")); err != nil {
					t.Errorf("Write = %v", err)
				}
				return End{}
			})
		}()
		far.Want(fin|text, "all there is")
		far.wantGoodbye(Close{Code: CodeNormal})
		if end := await(t, done, "end of the session"); end.Status != CodeNormal || end.Code != "" {
			t.Errorf("the session ended with %+v, want 1000", end)
		}
	})
	t.Run("one that ends it", func(t *testing.T) {
		e, o := NewEngine(clocktest.New(epoch())), &owner{}
		upstream, far := upstreamHop(t, e, pipeSettings(), 0)
		ended := make(chan error, 2)
		done := make(chan End, 1)
		go func() {
			done <- e.NewSession(nil, upstream, o).Run(t.Context(),
				func(ctx context.Context) End {
					<-ctx.Done()
					ended <- context.Cause(ctx)
					return UpstreamEnd(context.Cause(ctx))
				},
				func(ctx context.Context) End { _, err := upstream.Next(ctx); ended <- err; return UpstreamEnd(err) },
				func(context.Context) End { return Both(CodeNormal, "") },
			)
		}()
		far.wantGoodbye(Close{Code: CodeNormal})
		if end := await(t, done, "end of the session"); end.Status != CodeNormal {
			t.Errorf("the session ended with %+v, want 1000", end)
		}
		for range 2 {
			if err := await(t, ended, "end of a Task"); !errors.Is(err, errClosing) {
				t.Errorf("a Task of a session that ended learns %v, want errClosing", err)
			}
		}
	})
}

// TestEndOfErrors checks what an error that no peer caused ends a session with.
func TestEndOfErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want End
	}{
		{"the session closes", errClosing, End{}},
		{"its context ended", context.Canceled, End{}},
		{"its deadline", context.DeadlineExceeded, End{}},
		{"an error nobody knows", io.ErrUnexpectedEOF, Both(CodeInternal, codeFault)},
		{"a code", errcode.Wrap("RZ-PLG-002", errors.New("late")), Both(CodeInternal, "RZ-PLG-002")},
	} {
		if got := ClientEnd(tt.err); got != tt.want {
			t.Errorf("ClientEnd of %s = %+v, want %+v", tt.name, got, tt.want)
		}
		if got := UpstreamEnd(tt.err); got != tt.want {
			t.Errorf("UpstreamEnd of %s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}
