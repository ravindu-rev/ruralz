// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// generation is a bundle whose Route sends calls to the Upstream at address and has a
// Policy, called name, add its name to every message for the client.
func generation(name, address string) bundle {
	return opaque(attached(name), address).hooked(name, "", func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		if c := x.Chunk(); c.ToClient() {
			if err := c.Replace([]byte(string(c.Data()) + " " + name)); err != nil {
				return filter.Undecided("", err)
			}
		}
		return filter.Next()
	}, phase.OnChunk)
}

// connections returns how many connections s has open.
func connections(s *mockgrpc.Server) int {
	_, open := s.Connections()
	return open
}

// TestHotReload: a stream that is open while the configuration changes goes on with
// the Policies and the Upstream it began with, and the calls after the change have the
// new ones. The connections to an Upstream that no Route has any more close behind its
// last call (docs/architecture/03-data-plane.md "Why no in-flight request is dropped").
func TestHotReload(t *testing.T) {
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			before, after := serve(t, mockgrpc.Echo), serve(t, mockgrpc.Echo)
			n := newNode(t, generation("before", before.Addr()))
			w := n.plain(2)
			old := n.chat(t, w, p)
			old.say("a")
			old.hear("a before")

			n.load(generation("after", after.Addr()))
			fresh := n.chat(t, w, p)
			fresh.say("b")
			fresh.hear("b after")
			old.say("c")
			old.hear("c before")
			if open := connections(before); open != 1 {
				t.Errorf("the Upstream of the open stream has %d connections", open)
			}

			if err := old.st.CloseRequest(); err != nil {
				t.Fatal(err)
			}
			if r := old.ended(); r.err != nil {
				t.Errorf("the stream of the first configuration ended with %v", r)
			}
			n.eventually("the connection to the first Upstream to close", func() bool { return connections(before) == 0 })
			fresh.say("d")
			fresh.hear("d after")
			if before.Calls() != 1 || after.Calls() != 1 {
				t.Errorf("the Upstreams had %d and %d calls, want one each", before.Calls(), after.Calls())
			}
		})
	}
}

// TestHotReloadKeepsConnections: a Hot Reload that leaves an Upstream as it is keeps
// its connections, and the calls after it use them.
func TestHotReloadKeepsConnections(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, generation("one", s.Addr()))
	c := n.plain(2).client(nativeGRPC)
	for i, name := range []string{"one", "two", "three", "four", "five"} {
		if i > 0 {
			n.load(generation(name, s.Addr()))
		}
		r := c.call(within(t), cartWatch, connect.StreamTypeServer, nil, "a")
		if r.err != nil || !slices.Equal(r.msgs, []string{"a " + name}) {
			t.Fatalf("a call after %d Hot Reloads ended with %v", i, r)
		}
	}
	if taken, open := s.Connections(); taken != 1 || open != 1 {
		t.Errorf("the Upstream took %d connections and has %d, want the one", taken, open)
	}
}

// held is an Upstream of the lifecycle tests, which keeps its calls open: Watch sends
// its message back at once and once again when more is closed, Chat says nothing, and
// Put gets its reply when reply is closed. A call of Get is over at once. The channels
// are closed, never sent to: the Upstream may not know yet that a call has ended, and
// such a call could take a value that is meant for another.
type held struct{ more, reply chan struct{} }

// newHeld returns a held Upstream.
func newHeld() held { return held{more: make(chan struct{}), reply: make(chan struct{})} }

// serve answers a call.
func (h held) serve(c *mockgrpc.Call) error {
	m, err := c.Recv()
	if err != nil {
		return err
	}
	next := h.reply
	switch c.Procedure {
	case cartGet:
		return c.Send(m)
	case cartWatch:
		if err := c.Send(m); err != nil {
			return err
		}
		next = h.more
	case cartChat:
		next = nil
	}
	for {
		select {
		case <-next:
		case <-c.Context().Done():
			return c.Context().Err()
		}
		if err := c.Send(m); err != nil || c.Procedure != cartWatch {
			return err
		}
		next = nil
	}
}

// open is a call that a held Upstream keeps open.
type open struct {
	name, path string
	// st is a stream that got its first message, nil for any other call, whose end
	// done receives.
	st   *connect.ServerStreamForClient[raw]
	done chan *reply
}

// party is a client in a protocol over a version of HTTP.
type party struct {
	w wire
	p speaks
}

// parties returns every client that n serves.
func (n *node) parties() []party {
	var all []party
	for _, p := range every() {
		for _, w := range n.wires() {
			if p != nativeGRPC || w.major != 3 {
				all = append(all, party{w, p})
			}
		}
	}
	return all
}

// begin has x open a call of Watch, whose first message it waits for, one of Chat and
// one of Put, and waits until the Upstream, s, has them.
func (n *node) begin(t *testing.T, s *mockgrpc.Server, x party) []*open {
	t.Helper()
	calls := s.Calls()
	// A client tells its server the deadline of its context, which would end the call
	// on the Node's clock.
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	context.AfterFunc(within(t), cancel)
	var all []*open
	for path, kind := range map[string]connect.StreamType{cartChat: connect.StreamTypeServer, cartPut: unaryKind} {
		o := &open{path: path, done: make(chan *reply, 1)}
		go func() { o.done <- x.w.client(x.p).call(ctx, path, kind, nil, item("pen", 1)) }()
		all = append(all, o)
	}
	st, err := x.w.client(x.p).of(cartWatch).CallServerStream(ctx, connect.NewRequest(&raw{[]byte(item("pen", 2))}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	all = append(all, &open{path: cartWatch, st: st})
	for _, o := range all {
		o.name = fmt.Sprintf("the call of %s in %s over %s", o.path, x.p, x.w.name)
	}
	all[2].receive(t)
	n.eventually("the Upstream to have the calls", func() bool { return s.Calls() == calls+3 })
	return all
}

// receive waits for the next message of a stream.
func (o *open) receive(t *testing.T) {
	t.Helper()
	if !o.st.Receive() {
		t.Fatalf("%s has no further message: %v", o.name, o.st.Err())
	}
}

// ended returns how the call ends, with the messages that still came.
func (o *open) ended() *reply {
	if o.st == nil {
		return <-o.done
	}
	r := &reply{}
	for o.st.Receive() {
		r.msgs = append(r.msgs, string(o.st.Msg().b))
	}
	r.ended(o.st.Err())
	return r
}

// cut checks that every call of the paths given among calls ends with UNAVAILABLE and
// code, and no further message, and that the access records say the same, those of
// Watch with the messages that it had.
func (n *node) cut(t *testing.T, calls []*open, code string, messages int64, paths ...string) {
	t.Helper()
	for _, path := range paths {
		those := slices.DeleteFunc(slices.Clone(calls), func(o *open) bool { return o.path != path })
		for _, o := range those {
			if r := o.ended(); r.code != connect.CodeUnavailable || r.message != titled(code) || len(r.msgs) > 0 {
				t.Errorf("%s ended with %v, want UNAVAILABLE %q", o.name, r, titled(code))
			}
		}
		var records []emit.AccessRecord
		n.eventually(fmt.Sprintf("%d records of %s", len(those), path), func() bool {
			records = slices.DeleteFunc(slices.Clone(n.access.Records()), func(r emit.AccessRecord) bool { return r.Path != path })
			return len(records) == len(those)
		})
		want := int64(0)
		if path == cartWatch {
			want = messages
		}
		for _, r := range records {
			if r.Status != int(connect.CodeUnavailable) || r.Code != code || r.MessagesOut != want {
				t.Errorf("an access record of %s has the status %d, the code %q and %d messages, want UNAVAILABLE, %s and %d", path, r.Status, r.Code, r.MessagesOut, code, want)
			}
		}
	}
}

// TestRetiredSnapshot: once two further configurations retired behind the one that a
// stream runs on, a third Hot Reload ends the stream at once: its client gets
// UNAVAILABLE with RZ-RT-014, behind the messages it has or as the whole answer, in
// each protocol and over every version of HTTP. A unary call has the grace period to
// finish, and ends with the same status when it does not
// (docs/architecture/07-multi-protocol.md "Termination per protocol").
func TestRetiredSnapshot(t *testing.T) {
	h := newHeld()
	s := serve(t, h.serve)
	b := cart(t, "  timeout: 10m\n", s.Addr())
	n := newNode(t, b)
	var old, kept []*open
	for _, x := range n.parties() {
		old = append(old, n.begin(t, s, x)...)
	}
	for range retire.DefaultK {
		n.load(b)
		kept = append(kept, n.begin(t, s, party{n.plain(2), nativeGRPC})...)
	}
	n.load(b)
	n.cut(t, old, "RZ-RT-014", 1, cartWatch, cartChat)
	if used, want := n.budget.StreamUsed(), int64(2*retire.DefaultK*body.Increment); used != want {
		t.Errorf("%d bytes are held for the streams that are left, want %d", used, want)
	}
	n.clk.Advance(retire.DefaultGrace)
	n.cut(t, old, "RZ-RT-014", 0, cartPut)

	// Those of the configurations behind it go on.
	close(h.reply)
	close(h.more)
	for _, o := range kept {
		switch o.path {
		case cartPut:
			if r := o.ended(); r.err != nil {
				t.Errorf("%s ended with %v although its configuration is kept", o.name, r)
			}
		case cartWatch:
			o.receive(t)
		}
	}
}

// ready is the readiness of a Node that drains.
type ready struct{}

// Drain implements drain.Readiness.
func (ready) Drain() {}

// Answered implements drain.Readiness.
func (ready) Answered() bool { return true }

// TestDrain: a Drain leaves the open calls of every protocol alone and sends new ones
// elsewhere, with a GOAWAY over HTTP/2 and HTTP/3. At its deadline those that are still
// open end with UNAVAILABLE and RZ-RT-016, a stream in its trailers behind the messages
// it has (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Long-lived
// WebSocket and SSE connections").
func TestDrain(t *testing.T) {
	h := newHeld()
	s := serve(t, h.serve)
	n := newNode(t, cart(t, "  timeout: 10m\n", s.Addr()))
	parties := n.parties()
	var calls []*open
	for _, x := range parties {
		calls = append(calls, n.begin(t, s, x)...)
	}

	d, err := drain.New(drain.Config{Readiness: ready{}, Listeners: n.set, Retirer: n.holder, GoAway: n.streams.Drain, Clock: n.clk, Rand: rand.NewPCG(5, 6)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		d.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-drained
	})
	d.Signal()
	n.clk.Advance(drain.AcceptWindow)
	n.eventually("the listeners to stop accepting", func() bool { return !n.set.Bound() })
	n.clk.Advance(drain.JitterWindow)
	for _, x := range parties {
		// The connection of the open calls is still there, but takes no more.
		n.eventually(fmt.Sprintf("a new call in %s over %s to go elsewhere", x.p, x.w.name), func() bool {
			r := x.w.client(x.p).call(within(t), cartGet, unaryKind, nil, item("pen", 3))
			return r.err != nil && !strings.Contains(r.message, "RZ-")
		})
	}
	close(h.more)
	for _, o := range calls {
		if o.st != nil {
			o.receive(t)
		}
	}

	n.clk.Advance(drain.Deadline - drain.JitterWindow)
	n.cut(t, calls, "RZ-RT-016", 2, cartWatch, cartChat, cartPut)
	n.clk.Advance(drain.FlushBound)
	select {
	case <-drained:
	case <-within(t).Done():
		t.Error("the Drain does not end")
	}
}
