// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// inTurn is the field of an Upstream whose Endpoints get the calls in turn.
const inTurn = "  loadBalancing: {algorithm: round-robin}\n"

// TestRetryBeforeTheFirstMessage: a call whose attempt fails before a message of its
// client went out goes to another Endpoint. The message of a unary call is kept for
// that, and a stream has one more attempt as long as its client has not said
// anything (docs/architecture/07-multi-protocol.md "Method types, retries and
// balancing").
func TestRetryBeforeTheFirstMessage(t *testing.T) {
	live := serve(t, mockgrpc.Echo)
	pen, ink := item("pen", 2), item("ink", 1)

	t.Run("an Endpoint that is down", func(t *testing.T) {
		b := cart(t, "")
		b.docs[0] = upstreamDoc("shop", described(shopSet(t))+inTurn+"  retries: {attempts: 2}\n", closedAddr(t), live.Addr())
		for _, p := range every() {
			for _, m := range []struct {
				name, path string
				kind       connect.StreamType
				msgs       []string
			}{
				{"unary", cartPut, unaryKind, []string{pen}},
				{"stream", cartChat, connect.StreamTypeBidi, []string{pen, ink}},
			} {
				t.Run(m.name+" in "+string(p), func(t *testing.T) {
					n := newNode(t, b)
					attempts := 0
					// The first pick of the first call may be the Endpoint that is there.
					for i := 0; i < 2 && attempts < 2; i++ {
						r := n.plain(2).client(p).call(within(t), m.path, m.kind, nil, m.msgs...)
						if r.err != nil || !slices.Equal(r.msgs, m.msgs) {
							t.Fatalf("the call ended with %v, want %q", r, m.msgs)
						}
						rec := n.lastRecord()
						if attempts = rec.Attempts; rec.Endpoint != live.Addr() {
							t.Errorf("the record names the Endpoint %s, want %s", rec.Endpoint, live.Addr())
						}
					}
					if attempts != 2 {
						t.Errorf("the last call made %d attempts, want 2", attempts)
					}
				})
			}
		}
	})

	t.Run("a stream that is reset while its client is silent", func(t *testing.T) {
		var tries atomic.Int64
		address := raws(t, func(w http.ResponseWriter, r *http.Request) {
			if tries.Add(1)%2 == 1 {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status")
			w.WriteHeader(http.StatusOK)
			rc := http.NewResponseController(w)
			for m := make([]byte, 1<<10); rc.Flush() == nil; {
				n, err := r.Body.Read(m)
				if err != nil {
					break
				}
				_, _ = w.Write(m[:n])
			}
			w.Header().Set("Grpc-Status", "0")
		})
		b := cart(t, "")
		b.docs[0] = upstreamDoc("shop", described(shopSet(t))+"  retries: {attempts: 1, retryOn: 'error != null'}\n", address)
		n := newNode(t, b)
		for _, p := range every() {
			t.Run(string(p), func(t *testing.T) {
				before := tries.Load()
				st := n.plain(2).client(p).of(cartChat).CallBidiStream(within(t))
				// The client opens the call and waits with its first message.
				if err := st.Send(nil); err != nil {
					t.Fatal(err)
				}
				n.eventually("a second attempt", func() bool { return tries.Load() == before+2 })
				for _, want := range []string{pen, ink} {
					if err := st.Send(&raw{[]byte(want)}); err != nil {
						t.Fatal(err)
					}
					if m, err := st.Receive(); err != nil || string(m.b) != want {
						t.Fatalf("the message %q came back as %v, %v", want, m, err)
					}
				}
				_ = st.CloseRequest()
				_ = st.CloseResponse()
				if rec := n.lastRecord(); rec.Attempts != 2 {
					t.Errorf("the call made %d attempts, want 2", rec.Attempts)
				}
			})
		}
	})
}

// TestRetryAfterTheFirstMessage: once a message of a stream went out no attempt
// follows a failed one, whatever retryOn says, since another Endpoint could not get
// it again. A unary call is sent again.
func TestRetryAfterTheFirstMessage(t *testing.T) {
	var got atomic.Int64
	address := raws(t, func(_ http.ResponseWriter, r *http.Request) {
		var m [5]byte
		if _, err := io.ReadFull(r.Body, m[:]); err == nil {
			got.Add(1)
		}
		panic(http.ErrAbortHandler)
	})
	b := cart(t, "")
	b.docs[0] = upstreamDoc("shop", described(shopSet(t))+"  retries: {attempts: 2, retryOn: 'error != null'}\n", address)
	n := newNode(t, b)
	for _, p := range every() {
		for _, m := range []struct {
			name, path string
			kind       connect.StreamType
			attempts   int
			code       string
		}{
			{"unary", cartPut, unaryKind, 3, "RZ-UP-007"},
			{"stream", cartWatch, connect.StreamTypeServer, 1, "RZ-UP-004"},
		} {
			t.Run(m.name+" in "+string(p), func(t *testing.T) {
				got.Store(0)
				r := n.plain(2).client(p).call(within(t), m.path, m.kind, nil, item("pen", 2))
				if r.code != connect.CodeUnavailable || r.message != titled(m.code) {
					t.Errorf("the call ended with %v, want UNAVAILABLE %q", r, titled(m.code))
				}
				if rec := n.lastRecord(); rec.Attempts != m.attempts || got.Load() != int64(m.attempts) {
					t.Errorf("the call made %d attempts and its message went out %d times, want %d", rec.Attempts, got.Load(), m.attempts)
				}
			})
		}
	}
}

// TestBalancing: the balancer of the Upstream picks an Endpoint for each call, not
// for a connection: two calls that a client makes at once on one connection go to
// two Endpoints.
func TestBalancing(t *testing.T) {
	a, b := serve(t, mockgrpc.Echo), serve(t, mockgrpc.Echo)
	shop := cart(t, "")
	shop.docs[0] = upstreamDoc("shop", described(shopSet(t))+inTurn, a.Addr(), b.Addr())
	n := newNode(t, shop)
	pen := item("pen", 2)
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			var conns notes
			ctx := httptrace.WithClientTrace(within(t), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { conns.add(i.Conn.LocalAddr().String()) }})
			c := n.plain(2).client(p)
			beforeA, beforeB := a.Calls(), b.Calls()
			var streams []*connect.BidiStreamForClient[raw, raw]
			for range 2 {
				st := c.of(cartChat).CallBidiStream(ctx)
				if err := st.Send(&raw{[]byte(pen)}); err != nil {
					t.Fatal(err)
				}
				if m, err := st.Receive(); err != nil || string(m.b) != pen {
					t.Fatalf("the message came back as %v, %v", m, err)
				}
				streams = append(streams, st)
			}
			if gotA, gotB := a.Calls()-beforeA, b.Calls()-beforeB; gotA != 1 || gotB != 1 {
				t.Errorf("the Endpoints got %d and %d of two streams, want 1 and 1", gotA, gotB)
			}
			for _, st := range streams {
				_ = st.CloseRequest()
				_ = st.CloseResponse()
			}
			for range 4 {
				if r := c.call(ctx, cartPut, unaryKind, nil, pen); r.err != nil {
					t.Fatal(r)
				}
			}
			if gotA, gotB := a.Calls()-beforeA, b.Calls()-beforeB; gotA != 3 || gotB != 3 {
				t.Errorf("the Endpoints got %d and %d of two streams and four unary calls, want 3 and 3", gotA, gotB)
			}
			used := conns.take()
			if len(used) != 6 || len(slices.Compact(used)) != 1 {
				t.Errorf("the calls went over the connections %q, want one for all", used)
			}
		})
	}
}

// TestTimeouts: a call has the time that its client gives it, or that of the Route
// when that is shorter, on the clock of the Node. The Upstream learns of it in
// grpc-timeout, and the client gets DEADLINE_EXCEEDED once it is over
// (docs/architecture/07-multi-protocol.md "Metadata and status").
func TestTimeouts(t *testing.T) {
	var given atomic.Int64
	s := serve(t, func(c *mockgrpc.Call) error {
		given.Store(int64(c.Timeout))
		<-c.Context().Done()
		return c.Context().Err()
	})
	b := cart(t, "  timeout: 10s\n", s.Addr())
	b.docs[0] = upstreamDoc("shop", described(shopSet(t))+"  retries: {attempts: 0}\n", s.Addr())
	n := newNode(t, b)
	for _, p := range every() {
		for _, m := range []struct {
			name, path string
			unary      bool
		}{{"unary", cartPut, true}, {"stream", cartWatch, false}} {
			for _, tc := range []struct {
				name, grpc, connect string
				want                time.Duration
			}{
				{"no time of the client", "", "", 10 * time.Second},
				{"a shorter one", "1500m", "1500", 1500 * time.Millisecond},
				{"a longer one", "1H", "3600000", 10 * time.Second},
				{"none left", "0n", "0", 0},
			} {
				t.Run(fmt.Sprintf("%s in %s, %s", m.name, p, tc.name), func(t *testing.T) {
					fields := http.Header{}
					switch {
					case tc.grpc == "":
					case p == connectRPC:
						fields.Set("Connect-Timeout-Ms", tc.connect)
					default:
						fields.Set("Grpc-Timeout", tc.grpc)
					}
					short := p == connectRPC && m.unary
					body := item("pen", 2)
					if !short {
						body = enveloped(0, body)
					}
					calls := s.Calls()
					done := make(chan *answer, 1)
					go func() { done <- n.plain(2).post(t, m.path, p.media("proto", short), body, fields) }()
					want := outcome{code: "RZ-UP-003"}
					if tc.want == 0 {
						want.code = "RZ-RT-007"
					} else {
						n.eventually("the Upstream to have the call", func() bool { return s.Calls() > calls })
						n.eventually("the time that it has", func() bool { return given.Load() != 0 })
						// The Node's clock stands still, but that of the Upstream does not.
						if d := time.Duration(given.Swap(0)); d > tc.want || d < tc.want-patience/4 {
							t.Errorf("the Upstream has %v, want %v", d, tc.want)
						}
						n.clk.Advance(tc.want)
					}
					var a *answer
					select {
					case a = <-done:
					case <-time.After(patience):
						t.Fatal("the call does not end with its time")
					}
					if code, message, msgs := a.ended(t, p, short); code != connect.CodeDeadlineExceeded || message != want.text() || len(msgs) > 0 {
						t.Errorf("the call ended with %v %q after %q, want DEADLINE_EXCEEDED %q", code, message, msgs, want.text())
					}
				})
			}
		}
	}
}

// TestDeadlineOfAStream: the time of a call covers its whole stream, however busy it
// is, and ends it behind the message in hand.
func TestDeadlineOfAStream(t *testing.T) {
	over := make(chan error, 8)
	s := serve(t, func(c *mockgrpc.Call) error {
		for {
			m, err := c.Recv()
			if err != nil {
				over <- err
				return err
			}
			if err := c.Send(m); err != nil {
				over <- err
				return err
			}
		}
	})
	n := newNode(t, cart(t, "  timeout: 10s\n", s.Addr()))
	for _, p := range every() {
		t.Run(string(p), func(t *testing.T) {
			st := n.plain(2).client(p).of(cartChat).CallBidiStream(within(t))
			for i := range 3 {
				want := item("turn", int64(i+1))
				if err := st.Send(&raw{[]byte(want)}); err != nil {
					t.Fatal(err)
				}
				if m, err := st.Receive(); err != nil || string(m.b) != want {
					t.Fatalf("message %d came back as %v, %v", i+1, m, err)
				}
				n.clk.Advance(3 * time.Second)
			}
			n.clk.Advance(time.Second)
			r := &reply{}
			_, err := st.Receive()
			r.ended(err)
			if r.code != connect.CodeDeadlineExceeded || r.message != titled("RZ-UP-003") {
				t.Errorf("the stream ended with %v, want DEADLINE_EXCEEDED %q", r, titled("RZ-UP-003"))
			}
			_ = st.CloseRequest()
			_ = st.CloseResponse()
			select {
			case err := <-over:
				if err == nil {
					t.Error("the call ended for the Upstream with no error")
				}
			case <-within(t).Done():
				t.Error("the Upstream never learns that the call is over")
			}
			if rec := n.lastRecord(); rec.Status != int(connect.CodeDeadlineExceeded) || rec.Code != "RZ-UP-003" || rec.MessagesOut != 3 {
				t.Errorf("the access record is %+v", rec)
			}
		})
	}
}
