// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// echoed is a stream of the method Chat to an Upstream that sends every message back.
type echoed struct {
	t  *testing.T
	st *connect.BidiStreamForClient[raw, raw]
}

// chat opens a stream in the protocol p, which ends with the test at the latest.
func (n *node) chat(t *testing.T, w wire, p speaks, more ...connect.ClientOption) echoed {
	t.Helper()
	e := echoed{t, w.client(p, more...).of(cartChat).CallBidiStream(within(t))}
	t.Cleanup(e.close)
	return e
}

// say sends m.
func (e echoed) say(m string) {
	e.t.Helper()
	if err := e.st.Send(&raw{[]byte(m)}); err != nil {
		e.t.Fatal(err)
	}
}

// hear receives the next message, which is to be want.
func (e echoed) hear(want string) {
	e.t.Helper()
	if m, err := e.st.Receive(); err != nil {
		e.t.Fatalf("a message of %d bytes does not come back: %v", len(want), err)
	} else if string(m.b) != want {
		e.t.Fatalf("a message of %d bytes came back as %d others", len(want), len(m.b))
	}
}

// ended returns how the stream ends once nothing more comes.
func (e echoed) ended() *reply {
	e.t.Helper()
	r := &reply{}
	for {
		m, err := e.st.Receive()
		if err != nil {
			r.ended(err)
			return r
		}
		r.msgs = append(r.msgs, string(m.b))
	}
}

// close ends the stream from the side of the client.
func (e echoed) close() {
	_ = e.st.CloseRequest()
	_ = e.st.CloseResponse()
}

// TestStreamReservations: a call whose messages stream holds 32 KiB of the buffer
// budget from before its answer to its end, with no Policy on its messages too, and
// ends with RZ-RT-004 when the budget has none left. The streams have a share of
// their own, which the messages of unary calls do not take
// (docs/architecture/07-multi-protocol.md "Streams and chunks").
func TestStreamReservations(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	n := newNode(t, cart(t, "", s.Addr()))
	w, pen := n.plain(2), item("pen", 2)
	refused := titled("RZ-RT-004")
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			before := s.Calls()
			e := n.chat(t, w, p)
			e.say(pen)
			e.hear(pen)
			if used := n.budget.StreamUsed(); used != body.Increment {
				t.Errorf("an open stream holds %d bytes, want %d", used, body.Increment)
			}
			e.close()
			n.lastRecord()
			if used := n.budget.Used(); used != 0 {
				t.Errorf("%d bytes are held after the stream", used)
			}

			all := n.budget.Effective()
			if err := n.budget.ReserveStream(all, 0); err != nil {
				t.Fatal(err)
			}
			r := w.client(p).call(within(t), cartWatch, connect.StreamTypeServer, nil, pen)
			n.budget.ReleaseStream(all, 0)
			if r.code != connect.CodeUnavailable || r.message != refused || s.Calls() != before+1 {
				t.Errorf("a stream without room ended with %v after %d calls of the Upstream, want UNAVAILABLE %q", r, s.Calls()-before, refused)
			}

			n.budget.SetExternal(n.budget.Total() - n.budget.StreamShare())
			defer n.budget.SetExternal(0)
			if r := w.client(p).call(within(t), cartPut, unaryKind, nil, pen); r.code != connect.CodeUnavailable || r.message != refused {
				t.Errorf("a unary call without room ended with %v, want UNAVAILABLE %q", r, refused)
			}
			if r := w.client(p).call(within(t), cartWatch, connect.StreamTypeServer, nil, pen); r.err != nil || !slices.Equal(r.msgs, []string{pen}) {
				t.Errorf("a stream with room in the share ended with %v", r)
			}
		})
	}
}

// TestMessageWaitsForTheShare: a message that needs more than the stream holds waits
// until the budget has room, in either direction, and passes then. A short one that came
// compressed needs more for what it is decompressed with, and the clients get long ones
// compressed.
func TestMessageWaitsForTheShare(t *testing.T) {
	grows := func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if strings.HasPrefix(string(m), "grow") {
				m = []byte(strings.Repeat("g", 100<<10))
			}
			if err := c.Send(m); err != nil {
				return err
			}
		}
	}
	plain, zips := newNode(t, opaque("", serve(t, grows).Addr())), newNode(t, opaque("", serve(t, zipping(grows)).Addr()))
	big := strings.Repeat("b", 100<<10)
	for _, p := range every() {
		for _, tc := range []struct {
			name, sent, want string
			n                *node
			more             []connect.ClientOption
		}{
			{name: "of the client", sent: big, want: big, n: plain},
			{name: "of the Upstream", sent: "grow", want: strings.Repeat("g", 100<<10), n: plain},
			{name: "of the client, compressed", sent: strings.Repeat("c", 100), want: strings.Repeat("c", 100), n: plain, more: []connect.ClientOption{
				connect.WithSendGzip(), connect.WithCompressMinBytes(100),
			}},
			{name: "of the Upstream, compressed", sent: "small", want: "small", n: zips},
			{name: "of the Upstream, compressed to little", sent: "grow", want: strings.Repeat("g", 100<<10), n: zips},
		} {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				n := tc.n
				e := n.chat(t, n.plain(2), p, tc.more...)
				e.say("a")
				e.hear("a")
				rest := n.budget.Effective() - n.budget.Used()
				if err := n.budget.ReserveStream(rest, 0); err != nil {
					t.Fatal(err)
				}
				held := true
				release := func() {
					if held {
						held = false
						n.budget.ReleaseStream(rest, 0)
					}
				}
				defer release()
				// The Node takes no more of the message than it has room for.
				sent := make(chan error, 1)
				go func() { sent <- e.st.Send(&raw{[]byte(tc.sent)}) }()
				n.eventually("the message to wait for room", func() bool { return n.budget.Waiting() == 1 })
				release()
				e.hear(tc.want)
				if err := <-sent; err != nil {
					t.Error(err)
				}
				e.close()
				n.lastRecord()
				if used := n.budget.Used(); used != 0 {
					t.Errorf("%d bytes are held after the stream", used)
				}
			})
		}
	}
}

// TestLongLivedShare: a call whose messages stream counts in the share of long-lived
// operations from its start to its end, and is refused with RZ-RT-005 when that is
// full. A unary call does not count, and is served then too: one that the descriptors
// prove unary, and one in the unary form of Connect without them
// (docs/architecture/03-data-plane.md "Bounded resources").
func TestLongLivedShare(t *testing.T) {
	open := make(chan struct{})
	s := serve(t, func(c *mockgrpc.Call) error {
		if len(c.Metadata["wait"]) > 0 {
			select {
			case <-open:
			case <-c.Context().Done():
			}
		}
		return mockgrpc.Echo(c)
	})
	known, unknown := newNode(t, cart(t, "", s.Addr())), newNode(t, opaque("", s.Addr()))
	pen := item("pen", 2)
	for _, p := range every() {
		for _, tc := range []struct {
			name  string
			n     *node
			path  string
			kind  connect.StreamType
			share int64
		}{
			{"unary", known, cartPut, unaryKind, 0},
			{"server stream", known, cartWatch, connect.StreamTypeServer, 1},
			{"without descriptors", unknown, cartPut, unaryKind, map[bool]int64{true: 0, false: 1}[p == connectRPC]},
		} {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				c := tc.n.plain(2).client(p)
				calls := s.Calls()
				done := make(chan *reply, 1)
				go func() { done <- c.call(within(t), tc.path, tc.kind, http.Header{"Wait": {"a while"}}, pen) }()
				tc.n.eventually("the Upstream to have the call", func() bool { return s.Calls() > calls })
				if got := tc.n.units.LongLived(); got != tc.share {
					t.Errorf("the call holds %d units of the share, want %d", got, tc.share)
				}
				open <- struct{}{}
				if r := <-done; r.err != nil {
					t.Fatal(r)
				}
				tc.n.lastRecord()
				if got := tc.n.units.LongLived(); got != 0 {
					t.Errorf("%d units are held after the call", got)
				}

				taken := 0
				for tc.n.units.EnterLongLived(50) {
					taken++
				}
				r := c.call(within(t), tc.path, tc.kind, nil, pen)
				for range taken {
					tc.n.units.LeaveLongLived()
				}
				switch want := titled("RZ-RT-005"); {
				case tc.share == 0 && r.err != nil:
					t.Errorf("the call ended with %v next to a full share", r)
				case tc.share > 0 && (r.code != connect.CodeUnavailable || r.message != want):
					t.Errorf("the call ended with %v, want UNAVAILABLE %q", r, want)
				}
				if r := c.call(within(t), tc.path, tc.kind, nil, pen); r.err != nil {
					t.Errorf("the call after that ended with %v", r)
				}
			})
		}
	}
}

// TestMessagesOverTheCap: a message over limits.maxChunkBytes ends a stream behind
// the messages before it, with RZ-RT-013 in the end of the answer, whichever side
// sends it, and whether the Upstream compresses it or not. One at the cap passes.
func TestMessagesOverTheCap(t *testing.T) {
	const limit = 32 << 10
	at, over := strings.Repeat("m", limit), strings.Repeat("m", limit+1)
	ended := make(chan struct{}, 8)
	more := func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err == nil {
				if string(m) == "more" {
					m = []byte(over)
				}
				err = c.Send(m)
			}
			if err != nil {
				ended <- struct{}{}
				return err
			}
		}
	}
	limited := func(h mockgrpc.Handler) *node {
		b := opaque("", serve(t, h).Addr())
		b.gateway = "  limits: {maxChunkBytes: 32Ki}\n"
		return newNode(t, b)
	}
	plain, zips := limited(more), limited(zipping(more))
	for _, tc := range []struct {
		name, sent string
		n          *node
	}{{"of the client", over, plain}, {"of the Upstream", "more", plain}, {"of the Upstream, compressed", "more", zips}} {
		n := tc.n
		for _, w := range []wire{n.plain(2), n.secure(3)} {
			for _, p := range every() {
				if p == nativeGRPC && w.major == 3 {
					continue
				}
				t.Run(fmt.Sprintf("%s in %s over %s", tc.name, p, w.name), func(t *testing.T) {
					e := n.chat(t, w, p)
					e.say(at)
					e.hear(at)
					// The stream may be over before the whole message went out.
					_ = e.st.Send(&raw{[]byte(tc.sent)})
					if r := e.ended(); r.code != connect.CodeResourceExhausted || r.message != titled("RZ-RT-013") || len(r.msgs) > 0 {
						t.Errorf("the stream ended with %v, want RESOURCE_EXHAUSTED %q", r, titled("RZ-RT-013"))
					}
					select {
					case <-ended:
					case <-within(t).Done():
						t.Error("the Upstream never learns that the call is over")
					}
					rec := n.lastRecord()
					if rec.Status != int(connect.CodeResourceExhausted) || rec.Code != "RZ-RT-013" {
						t.Errorf("the access record has the status %d and the code %q", rec.Status, rec.Code)
					}
					if used := n.budget.Used(); used != 0 {
						t.Errorf("%d bytes are held after the stream", used)
					}
				})
			}
		}
	}
}

// TestDecompressedSize: a compressed message counts by what it decompresses to while
// it does: against limits.maxRequestBodyBytes for a unary call, against
// limits.maxChunkBytes on a stream, and against the buffer budget for both, so a few
// bytes never become many in the memory of the Node.
func TestDecompressedSize(t *testing.T) {
	const limit = 64 << 10
	// The Upstream may hear of a stream only once the client has the answer.
	var unary atomic.Int64
	s := serve(t, func(c *mockgrpc.Call) error {
		if c.Procedure == cartPut {
			unary.Add(1)
		}
		return mockgrpc.Echo(c)
	})
	b := cart(t, "", s.Addr())
	b.gateway = "  limits: {maxRequestBodyBytes: 64Ki, maxResponseBodyBytes: 64Ki, maxChunkBytes: 64Ki}\n"
	n := newNode(t, b)
	// The large one, far over every limit, is a kilobyte per megabyte.
	at, over, large := strings.Repeat("m", limit), strings.Repeat("m", limit+1), strings.Repeat("m", 32<<20)
	for _, p := range every() {
		for _, m := range []struct {
			name, path string
			unary      bool
			code       string
		}{{"unary", cartPut, true, "RZ-RT-003"}, {"stream", cartWatch, false, "RZ-RT-013"}} {
			short := p == connectRPC && m.unary
			fields := http.Header{}
			switch {
			case short:
				fields.Set("Content-Encoding", "gzip")
			case p == connectRPC:
				fields.Set("Connect-Content-Encoding", "gzip")
			default:
				fields.Set("Grpc-Encoding", "gzip")
			}
			post := func(t *testing.T, msg string) (connect.Code, string) {
				t.Helper()
				sent := gzipped(t, msg)
				if !short {
					sent = enveloped(1, sent)
				}
				code, message, _ := n.plain(2).post(t, m.path, p.media("proto", short), sent, fields).ended(t, p, short)
				return code, message
			}
			t.Run(m.name+" in "+string(p), func(t *testing.T) {
				if code, message := post(t, at); code != 0 {
					t.Errorf("a message at the limit ended with %v %q", code, message)
				}
				calls := unary.Load()
				for name, msg := range map[string]string{"over the limit": over, "far over it": large} {
					if code, message := post(t, msg); code != connect.CodeResourceExhausted || message != titled(m.code) {
						t.Errorf("a message %s ended with %v %q, want RESOURCE_EXHAUSTED %q", name, code, message, titled(m.code))
					}
				}
				if unary.Load() != calls {
					t.Error("a message over the limit reached the Upstream")
				}
				// The budget has room for the start of the message alone.
				n.budget.SetExternal(n.budget.Total() - n.budget.StreamShare() - body.Increment)
				defer n.budget.SetExternal(0)
				if m.unary {
					if code, message := post(t, at); code != connect.CodeUnavailable || message != titled("RZ-RT-004") {
						t.Errorf("a message that the budget has no room for ended with %v %q, want UNAVAILABLE %q", code, message, titled("RZ-RT-004"))
					}
				}
				n.lastRecord()
				if used := n.budget.Used(); used != 0 {
					t.Errorf("%d bytes are held after the calls", used)
				}
			})
		}
	}
}

// TestCompressedMemory: beside its message, a unary call takes what that is decompressed
// with while it is read, and the compressed form of its reply. A call that the budget
// has no room for in either is refused with RZ-RT-004, before its client has an answer.
func TestCompressedMemory(t *testing.T) {
	// The message takes two increments, and compression does not make it shorter.
	long := item(noise(body.Increment+body.Increment/4), 0)
	var n *node
	var behind atomic.Int64
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, _ []byte) ([]byte, error) {
		n.room(behind.Load())
		if c.Procedure == cartGet {
			return []byte(long), nil
		}
		return nil, nil
	}))
	n = newNode(t, cart(t, "", s.Addr()))
	for _, tc := range []struct {
		name, path, message string
		sends, accepts      bool
		// ahead and behind are what the budget needs until the Upstream has the call,
		// and from then on, -1 for a side that the case is not about.
		ahead, behind int64
	}{
		{"a message", cartPut, long, false, false, 2, -1},
		{"a compressed message", cartPut, long, true, false, 4, -1},
		{"a reply", cartGet, item("pen", 0), false, false, -1, 3},
		{"a reply that is compressed", cartGet, item("pen", 0), false, true, -1, 5},
	} {
		for _, p := range every() {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				short := p == connectRPC
				sent, accepted := codingFields(p, short)
				for less, want := range map[int64]connect.Code{1: connect.CodeUnavailable, 0: 0} {
					fields, msg, flags := http.Header{}, tc.message, byte(0)
					if tc.sends {
						fields.Set(sent, "gzip")
						msg, flags = gzipped(t, msg), 1
					}
					if tc.accepts {
						fields.Set(accepted, "gzip")
					}
					if !short {
						msg = enveloped(flags, msg)
					}
					ahead, after := tc.ahead, tc.behind
					if ahead > 0 {
						ahead -= less
					} else {
						after -= less
					}
					behind.Store(after)
					n.room(ahead)
					a := n.plain(2).post(t, tc.path, p.media("proto", short), msg, fields)
					n.room(-1)
					code, text, _ := a.ended(t, p, short)
					if code != want || want != 0 && text != titled("RZ-RT-004") {
						t.Errorf("with %d increments less than it needs the call ended with %v %q, want %v", less, code, text, want)
					}
					n.lastRecord()
					if used := n.budget.Used(); used != 0 {
						t.Errorf("%d bytes are held after the call", used)
					}
				}
			})
		}
	}
}

// TestUnreadMessages: on a Route where nothing reads messages, those of a Protobuf client
// are forwarded unread, so a message is charged alone, and a request that becomes one
// beside it. Where a rule reads request.body, its JSON form and what the rule reads of it
// are charged as well (docs/architecture/07-multi-protocol.md "Policies on calls").
func TestUnreadMessages(t *testing.T) {
	var n *node
	var held atomic.Int64
	s := serve(t, mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) {
		held.Store(n.budget.Used() / body.Increment)
		return nil, nil
	}))
	// The name takes two increments, whatever form it is in.
	name := strings.Repeat("n", body.Increment+body.Increment/4)
	for _, tc := range []struct {
		name, rule string
		// alone is what is charged of a call while the Upstream has it, and beside that
		// of a request that becomes one.
		alone, beside int64
	}{
		{"a rule that reads the path", `request.path != "/"`, 2, 4},
		{"a rule that reads the message", `request.body.name != ""`, 0, 0},
	} {
		check := func(b bundle, call func(w wire) error, want int64) {
			t.Helper()
			n = newNode(t, b.with(policyDoc("rule", "authz.cel", "{rule: '"+tc.rule+"'}", "")))
			if err := call(n.plain(2)); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := held.Load(); want > 0 && got != want || want == 0 && got <= 4 {
				t.Errorf("%s: %d increments are charged while the Upstream has the call, want %d", tc.name, got, want)
			}
		}
		b := cart(t, "", s.Addr())
		b.docs[1] = routeDoc("cart", "Put", "shop", attached("rule"))
		check(b, func(w wire) error {
			return w.client(nativeGRPC).call(within(t), cartPut, unaryKind, nil, item(name, 0)).err
		}, tc.alone)
		check(rest(t, attached("rule"), s.Addr()), func(w wire) error {
			if a := w.content(t, http.MethodPost, "/v1/items", mediaJSON, `{"name":"`+name+`"}`); a.status != http.StatusOK {
				return fmt.Errorf("the answer is a %d with %s", a.status, a.body)
			}
			return nil
		}, tc.beside)
	}
}
