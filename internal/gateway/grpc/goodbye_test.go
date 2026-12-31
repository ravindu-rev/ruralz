// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// Tests for the goodbye of an Upstream: the time that it has for the last message of a
// stream that a Policy ends behind it (docs/architecture/07-multi-protocol.md "The leg
// to a grpc Upstream").

// slow is an Upstream that reads nothing of a call before it may.
type slow struct {
	// early has it send its response headers before that.
	early bool
	may   chan struct{}
	over  chan ending
}

// ending is what an Upstream had of a call: the messages, and what came behind them.
type ending struct {
	got []string
	err error
}

func newSlow() *slow { return &slow{may: make(chan struct{}), over: make(chan ending, 1)} }

// serve answers a call with OK, once it is over.
func (s *slow) serve(c *mockgrpc.Call) error {
	var e ending
	defer func() { s.over <- e }()
	if s.early {
		if e.err = c.SendHeader(); e.err != nil {
			return e.err
		}
	}
	select {
	case <-s.may:
	case <-c.Context().Done():
		e.err = c.Context().Err()
		return e.err
	}
	for {
		m, err := c.Recv()
		if err != nil {
			e.err = cmp.Or(c.Context().Err(), err)
			return nil
		}
		e.got = append(e.got, string(m))
	}
}

// has waits until the call is over for the Upstream, which has to have had the messages
// given and then err.
func (s *slow) has(t *testing.T, err error, msgs ...string) {
	t.Helper()
	select {
	case e := <-s.over:
		if !slices.Equal(e.got, msgs) || !errors.Is(e.err, err) {
			t.Errorf("the Upstream had %q and %v, want %q and %v", e.got, e.err, msgs, err)
		}
	case <-within(t).Done():
		t.Fatal("the call is not over for the Upstream")
	}
}

// parting returns the Policy hook, which ends a stream behind a message that has "last"
// in it, with code or, without one, as if the stream were complete.
func (b bundle) parting(code string) bundle {
	return b.hooked("hook", "", func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		if c := x.Chunk(); strings.Contains(string(c.Data()), "last") {
			c.End(code)
		}
		return filter.Next()
	}, phase.OnChunk)
}

// bounds waits until want calls take an in-flight unit and a pin of the snapshot, and
// fails the test unless each of them has its place among the long-lived operations.
func (n *node) bounds(t *testing.T, want int64) {
	t.Helper()
	pins := n.holder.Active().Pins
	n.eventually("the requests to end", func() bool { return n.units.InUse() == want && pins.Count() == want })
	if got := n.units.LongLived(); got != want {
		t.Errorf("%d calls count as long-lived, want %d", got, want)
	}
}

// TestLastMessageReadLate: a client gets its answer as soon as a Policy ended its stream
// behind a message, with OK or with the code of the Policy, before and behind the
// response headers. An Upstream that is slower than that still gets every message and the
// end of them, and ends the call by itself.
func TestLastMessageReadLate(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		early      bool
		status     connect.Code
		message    string
	}{
		{name: "complete, before the response headers"},
		{name: "complete, behind the response headers", early: true},
		{name: "refused, before the response headers", code: "RZ-RT-017", status: connect.CodeInvalidArgument, message: titled("RZ-RT-017")},
		{name: "refused, behind the response headers", early: true, code: "RZ-RT-017", status: connect.CodeInvalidArgument, message: titled("RZ-RT-017")},
	} {
		for _, p := range every() {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				u := newSlow()
				u.early = tc.early
				n := newNode(t, opaque(attached("hook"), serve(t, u.serve).Addr()).parting(tc.code))
				st := n.chat(t, n.plain(2), p)
				st.say("first")
				if tc.early {
					_ = st.st.ResponseHeader()
				}
				st.say("last")
				if r := st.ended(); r.code != tc.status || r.message != tc.message || len(r.msgs) > 0 {
					t.Errorf("the call ended with %v, want %v %q", r, tc.status, tc.message)
				}
				if r := n.records(1)[0]; r.Status != int(tc.status) || r.Code != tc.code || r.MessagesIn != 2 {
					t.Errorf("the access record has the status %d, the code %q and %d messages, want %d, %q and 2", r.Status, r.Code, r.MessagesIn, tc.status, tc.code)
				}
				n.bounds(t, 1)
				close(u.may)
				u.has(t, io.EOF, "first", "last")
				n.bounds(t, 0)
			})
		}
	}
}

// TestGoodbyeIsBounded: a call that is over for its client counts for the ceilings of the
// Node until the goodbye of its Upstream is over, though the request of the client has
// long ended.
func TestGoodbyeIsBounded(t *testing.T) {
	u := newSlow()
	s := serve(t, u.serve)
	s.Handle(cartPut, mockgrpc.Echo)
	n := newNode(t, cart(t, attached("hook"), s.Addr()).parting(""))
	c := n.plain(1).client(connectRPC)
	last := item("last", 1)
	if r := c.call(within(t), cartWatch, connect.StreamTypeServer, nil, last); r.err != nil || len(r.msgs) > 0 {
		t.Fatalf("the call ended with %v, want OK", r)
	}
	// A connection of HTTP/1.1 has its requests one after the other, so the Node is done
	// with the first one when the second one has its answer.
	if r := c.call(within(t), cartPut, unaryKind, nil, item("pen", 1)); r.err != nil {
		t.Fatalf("the next call ended with %v", r)
	}
	n.bounds(t, 1)
	close(u.may)
	u.has(t, io.EOF, last)
	n.bounds(t, 0)
}

// TestGoodbyeIsCut: an Upstream that has not ended the call 5 s after the last message
// gets a reset, and at the Drain deadline it gets that at once.
func TestGoodbyeIsCut(t *testing.T) {
	for name, cut := range map[string]func(t *testing.T, n *node){
		"its time is up": func(t *testing.T, n *node) {
			n.clk.Advance(transport.GoodbyeTimeout - 1)
			n.bounds(t, 1)
			n.clk.Advance(1)
		},
		"the Drain deadline": func(t *testing.T, n *node) {
			if _, err := n.holder.EndAll(within(t), snapshot.EndDrain); err != nil {
				t.Error(err)
			}
		},
	} {
		for _, p := range every() {
			t.Run(name+" in "+string(p), func(t *testing.T) {
				u := newSlow()
				s := serve(t, u.serve)
				n := newNode(t, opaque(attached("hook"), s.Addr()).parting(""))
				st := n.chat(t, n.plain(2), p)
				st.say("last")
				if r := st.ended(); r.err != nil {
					t.Fatalf("the call ended with %v, want OK", r)
				}
				n.bounds(t, 1)
				// A server runs no handler for a call that is reset before it gets to that.
				n.eventually("the Upstream to have the call", func() bool { return s.Calls() == 1 })
				cut(t, n)
				u.has(t, context.Canceled)
				n.bounds(t, 0)
			})
		}
	}
}

// TestLastMessageFindsNoRoom: the answer of the client waits for a last message that has
// no room in the window of the stream, for 5 s at most. The Upstream gets a reset then.
func TestLastMessageFindsNoRoom(t *testing.T) {
	came, over := make(chan struct{}, 1), make(chan struct{}, 1)
	// It takes 1 MiB of a stream and reads nothing.
	addr := raws(t, func(_ http.ResponseWriter, r *http.Request) {
		came <- struct{}{}
		<-r.Context().Done()
		over <- struct{}{}
	})
	wait := func(t *testing.T, c <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-within(t).Done():
			t.Fatalf("waited in vain for %s", what)
		}
	}
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			n := newNode(t, opaque(attached("hook"), addr).parting(""))
			st := n.chat(t, n.plain(2), p)
			st.say(strings.Repeat("a", 700<<10))
			wait(t, came, "the call")
			// The State Store sweeps after 5 s, too. Once that is set, time goes on a little,
			// so that nothing else is due when the goodbye is over.
			at := n.clk.Now().Add(transport.GoodbyeTimeout)
			if err := n.clk.BlockUntilDue(within(t), at); err != nil {
				t.Fatal(err)
			}
			n.clk.Advance(time.Millisecond)
			at = at.Add(time.Millisecond)
			st.say("last " + strings.Repeat("b", 700<<10))
			if err := n.clk.BlockUntilDue(within(t), at); err != nil {
				t.Fatal(err)
			}
			answered := make(chan *reply, 1)
			go func() { answered <- st.ended() }()
			n.clk.Advance(transport.GoodbyeTimeout - 1)
			select {
			case r := <-answered:
				t.Fatalf("the call ended with %v before the message had room", r)
			default:
			}
			n.clk.Advance(1)
			if r := <-answered; r.err != nil || len(r.msgs) > 0 {
				t.Errorf("the call ended with %v, want OK", r)
			}
			wait(t, over, "the reset")
			n.bounds(t, 0)
		})
	}
}
