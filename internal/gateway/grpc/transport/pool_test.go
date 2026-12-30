// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// blocking returns a Handler that reports each call it got on in and answers
// once out lets it.
func blocking() (h mockgrpc.Handler, in chan int64, out chan struct{}) {
	in, out = make(chan int64, 100), make(chan struct{})
	return func(c *mockgrpc.Call) error {
		in <- c.Conn
		select {
		case <-out:
			return c.Send([]byte("done"))
		case <-c.Context().Done():
			return c.Context().Err()
		}
	}, in, out
}

// calls starts n unary calls and returns a function that waits for them, which
// must all succeed.
func (r *rig) calls(t *testing.T, n int) (wait func()) {
	t.Helper()
	var all sync.WaitGroup
	for range n {
		all.Go(func() {
			resp, _, err := r.unary(t.Context(), &Call{}, nil, "m")
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("a call returned %v, %v", resp, err)
			}
		})
	}
	return all.Wait
}

// TestSharedConnection checks that calls share a connection whose server names no
// limit, those that wait for the first one included.
func TestSharedConnection(t *testing.T) {
	h, in, out := blocking()
	r := newRig(t, server(t, mockgrpc.Config{Handler: h}).Addr(), nil)
	wait := r.calls(t, 20)
	for range 20 {
		if c := <-in; c != 1 {
			t.Errorf("a call came on connection %d, want 1", c)
		}
	}
	close(out)
	wait()
	if n := r.dials.Load(); n != 1 {
		t.Errorf("the pool opened %d connections, want 1", n)
	}
}

// TestStreamLimit checks that the pool opens another connection once every stream
// that the server allows on the others carries a call, and uses the oldest one
// with a place again.
func TestStreamLimit(t *testing.T) {
	h, in, out := blocking()
	r := newRig(t, server(t, mockgrpc.Config{Handler: h, MaxStreams: 2}).Addr(), nil)
	waits := make([]func(), 5)
	var on []int64
	for i := range waits {
		waits[i] = r.calls(t, 1)
		on = append(on, <-in)
	}
	if want := []int64{1, 1, 2, 2, 3}; !slices.Equal(on, want) {
		t.Errorf("the calls came on connections %v, want %v", on, want)
	}
	close(out)
	for _, wait := range waits {
		wait()
	}
	r.calls(t, 1)()
	if c := <-in; c != 1 {
		t.Errorf("the next call came on connection %d, want 1", c)
	}
	if n := r.dials.Load(); n != 3 {
		t.Errorf("the pool opened %d connections, want 3", n)
	}
}

// TestManyCallsAtOnce checks that calls which come before the server said how
// many streams it allows all find a connection.
func TestManyCallsAtOnce(t *testing.T) {
	h, in, out := blocking()
	r := newRig(t, server(t, mockgrpc.Config{Handler: h, MaxStreams: 3}).Addr(), nil)
	wait := r.calls(t, 10)
	on := map[int64]int{}
	for range 10 {
		on[<-in]++
	}
	for c, n := range on {
		if n > 3 {
			t.Errorf("connection %d carries %d calls, want at most 3", c, n)
		}
	}
	close(out)
	wait()
}

// TestRaisedLimit checks that a call which waits for another connection goes out
// on the first as soon as its server allows more streams.
func TestRaisedLimit(t *testing.T) {
	first := make(chan *peer, 1)
	streams := make(chan uint32, 2)
	hold := make(chan struct{})
	addr := listen(t, func(p *peer) {
		first <- p
		for {
			s, ok := p.call()
			if !ok {
				return
			}
			streams <- s
		}
	}, func(n int) []byte {
		if n > 0 {
			<-hold
		}
		return maxStreams(1)
	})
	r := newRig(t, addr, nil)
	t.Cleanup(func() { close(hold) })
	wait := r.calls(t, 1)
	p := <-first
	s := <-streams
	wait2 := r.calls(t, 1)
	eventually(t, "the second connection", func() bool { return r.dials.Load() == 2 })
	p.send(frame{kind: typeSettings, payload: maxStreams(2)})
	s2 := <-streams
	p.answer(s, mockgrpc.Frame(nil))
	p.answer(s2, mockgrpc.Frame(nil))
	wait()
	wait2()
}

// TestGoAway checks that the calls on a connection which the server closes go on
// while others open another.
func TestGoAway(t *testing.T) {
	type stream struct {
		p *peer
		s uint32
	}
	streams := make(chan stream, 4)
	ended := make(chan int, 4)
	r := newRig(t, listen(t, func(p *peer) {
		for {
			s, ok := p.call()
			if !ok {
				ended <- p.n
				return
			}
			streams <- stream{p, s}
		}
	}, nil), nil)
	wait := r.calls(t, 1)
	old := <-streams
	old.p.send(goAway(old.s))
	eventually(t, "the connection to leave the pool", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.members) == 0
	})
	wait2 := r.calls(t, 1)
	other := <-streams
	if other.p.n != 1 {
		t.Errorf("the call after GOAWAY came on connection %d, want 1", other.p.n)
	}
	other.p.answer(other.s, mockgrpc.Frame(nil))
	wait2()
	select {
	case n := <-ended:
		t.Errorf("connection %d ended with a call on it", n)
	default:
	}
	old.p.answer(old.s, mockgrpc.Frame(nil))
	wait()
	if n := <-ended; n != 0 {
		t.Errorf("connection %d ended, want 0", n)
	}
}

// TestIgnoredCall checks that a call the server took no notice of is sent again
// on another connection, at most three times in all.
func TestIgnoredCall(t *testing.T) {
	ways := map[string]func(p *peer, s uint32){
		"refused":            func(p *peer, s uint32) { p.send(refuse(s)) },
		"refused for good":   func(p *peer, s uint32) { p.send(refuse(s), goAway(s)) },
		"above the last one": func(p *peer, _ uint32) { p.send(goAway(0)) },
	}
	for name, ignore := range ways {
		for _, times := range []int{1, 2, 3} {
			t.Run(name, func(t *testing.T) {
				var mu sync.Mutex
				var on []int
				came := func(p *peer) int {
					mu.Lock()
					defer mu.Unlock()
					on = append(on, p.n)
					return len(on)
				}
				r := newRig(t, listen(t, func(p *peer) {
					for {
						s, ok := p.call()
						if !ok {
							return
						}
						if came(p) <= times {
							ignore(p, s)
							continue
						}
						p.answer(s, mockgrpc.Frame([]byte("done")))
					}
				}, nil), nil)
				_, body, err := r.unary(t.Context(), &Call{}, nil, strings.Repeat("m", 20_000))
				if times < maxTries && (err != nil || body != "done") {
					t.Errorf("a call that was ignored %d times returned %q, %v; want its answer", times, body, err)
				}
				if times == maxTries && err == nil {
					t.Errorf("a call that was ignored %d times returned %q, want an error", times, body)
				}
				mu.Lock()
				defer mu.Unlock()
				if want := []int{0, 1, 2}[:min(times+1, maxTries)]; !slices.Equal(on, want) {
					t.Errorf("the call came on connections %v, want %v", on, want)
				}
			})
		}
	}
}

// TestCallsBesideARefusedOne checks that a connection whose server refused a call
// goes on with those of others, one that waits behind the refused call included.
func TestCallsBesideARefusedOne(t *testing.T) {
	type stream struct {
		p *peer
		s uint32
	}
	streams := make(chan stream, 4)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	r := newRig(t, listen(t, func(p *peer) {
		for {
			s, ok := p.call()
			if !ok {
				return
			}
			streams <- stream{p, s}
		}
	}, func(n int) []byte {
		if n > 0 {
			<-hold
		}
		return maxStreams(1)
	}), nil)
	t.Cleanup(release)
	var on []int
	answer := func() {
		c := <-streams
		on = append(on, c.p.n)
		c.p.answer(c.s, mockgrpc.Frame(nil))
	}
	refused := r.calls(t, 1)
	c := <-streams
	c.p.send(refuse(c.s))
	eventually(t, "the refused call to ask for another connection", func() bool { return r.dials.Load() == 2 })
	beside := r.calls(t, 1)
	c = <-streams
	behind := r.calls(t, 1)
	eventually(t, "a call to wait behind the refused one", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.waiters) == 2
	})
	streams <- c
	answer()
	beside()
	answer()
	behind()
	release()
	answer()
	refused()
	if want := []int{0, 0, 1}; !slices.Equal(on, want) || r.dials.Load() != 2 {
		t.Errorf("the calls were answered on connections %v of %d, want %v of 2", on, r.dials.Load(), want)
	}
}

// breaking is a connection of which a Write that stops accepts gets stuck until cut.
// It then fails with the connection, or goes on when that was only slow.
type breaking struct {
	net.Conn
	stops func(b []byte) bool
	slow  bool
	armed atomic.Bool
	// stuck takes a signal when a Write got stuck.
	stuck, cut chan struct{}
}

func (c *breaking) Write(b []byte) (int, error) {
	if !c.armed.Load() || !c.stops(b) {
		return c.Conn.Write(b)
	}
	select {
	case c.stuck <- struct{}{}:
	default:
	}
	<-c.cut
	if c.slow {
		return c.Conn.Write(b)
	}
	_ = c.Close()
	return 0, net.ErrClosed
}

// every accepts each Write.
func every([]byte) bool { return true }

// opens reports whether one of the frames of b opens a stream.
func opens(b []byte) bool {
	for len(b) >= frameHeader {
		if b[3] == frameHeaders {
			return true
		}
		b = b[min(frameHeader+(int(b[0])<<16|int(b[1])<<8|int(b[2])), len(b)):]
	}
	return false
}

// breakable returns a pool that sent a call on c, its first connection, whose stops
// counts from then on, and the server's side of c. The server answers every call.
func breakable(t *testing.T, c *breaking) (*rig, *peer) {
	t.Helper()
	c.stuck, c.cut = make(chan struct{}, 1), make(chan struct{})
	peers := make(chan *peer, 2)
	r := newRig(t, listen(t, func(p *peer) {
		peers <- p
		for {
			s, ok := p.call()
			if !ok {
				return
			}
			p.answer(s, mockgrpc.Frame([]byte("done")))
		}
	}, nil), nil)
	open := r.o.Dial
	r.o.Dial = func(ctx context.Context) (net.Conn, error) {
		first, err := open(ctx)
		if err != nil || r.dials.Load() > 1 {
			return first, err
		}
		c.Conn = first
		return c, nil
	}
	r.calls(t, 1)()
	c.armed.Store(true)
	return r, <-peers
}

// open waits until the pool's one connection has a call.
func (r *rig) open(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	c := r.members[0].c
	r.mu.Unlock()
	eventually(t, "the call to have a stream", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.calls) == 1
	})
}

// TestCallsOnABrokenConnection checks that a call goes to another connection when the
// one it was given breaks before anything of the call was written, and that it fails when
// the server may have got it.
func TestCallsOnABrokenConnection(t *testing.T) {
	unary := func(r *rig) (string, error) {
		_, body, err := r.unary(t.Context(), &Call{}, nil, "m")
		return body, err
	}
	streamed := func(r *rig) (string, error) {
		resp, err := r.stream(t.Context(), &Call{}, sending())
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		return next(resp.Body)
	}
	for _, tt := range []struct {
		name string
		call func(r *rig) (string, error)
		// waits has the call wait behind another frame.
		waits bool
		conns int64
	}{
		{"a call that waits to be written", unary, true, 2},
		{"a stream that waits to be written", streamed, true, 2},
		{"a call that was written", unary, false, 1},
		{"a stream that was written", streamed, false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			first := &breaking{stops: opens}
			if tt.waits {
				first.stops = every
			}
			r, p := breakable(t, first)
			if tt.waits {
				p.send(ping())
				<-first.stuck
			}
			type result struct {
				body string
				err  error
			}
			done := make(chan result, 1)
			go func() {
				body, err := tt.call(r)
				done <- result{body, err}
			}()
			if tt.waits {
				r.open(t)
			} else {
				<-first.stuck
			}
			close(first.cut)
			got := <-done
			if tt.waits && (got.err != nil || got.body != "done") {
				t.Errorf("a call of which nothing was sent returned %q, %v; want its answer", got.body, got.err)
			}
			if !tt.waits && got.err == nil {
				t.Errorf("a call that its server may have got was answered with %q, want an error", got.body)
			}
			if n := r.dials.Load(); n != tt.conns {
				t.Errorf("the pool opened %d connections, want %d", n, tt.conns)
			}
		})
	}
}

// TestCallsEndedBeforeTheyWentOut checks that a connection stays in the pool when a call
// on it is ended by whoever made it before anything of the call was written.
func TestCallsEndedBeforeTheyWentOut(t *testing.T) {
	for name, call := range map[string]func(ctx context.Context, r *rig) error{
		"a call": func(ctx context.Context, r *rig) error {
			_, _, err := r.unary(ctx, &Call{}, nil, "m")
			return err
		},
		"a stream": func(ctx context.Context, r *rig) error {
			resp, err := r.stream(ctx, &Call{}, sending("m"))
			if err == nil {
				_ = resp.Body.Close()
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			first := &breaking{stops: every, slow: true}
			r, p := breakable(t, first)
			p.send(ping())
			<-first.stuck
			enough := errors.New("enough")
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() { done <- call(ctx, r) }()
			r.open(t)
			cancel(enough)
			if err := <-done; !errors.Is(err, enough) {
				t.Errorf("the call ended with %v, want the cause of its owner", err)
			}
			close(first.cut)
			r.calls(t, 1)()
			if n := r.dials.Load(); n != 1 {
				t.Errorf("the pool opened %d connections, want the first alone", n)
			}
		})
	}
}

// TestIdleConnection checks that a connection closes when no call came for the
// idle time, which every call begins again.
func TestIdleConnection(t *testing.T) {
	s := server(t, mockgrpc.Config{Handler: mockgrpc.Echo})
	r := newRig(t, s.Addr(), nil)
	open := func() int { _, n := s.Connections(); return n }
	r.calls(t, 1)()
	r.clk.Advance(89 * time.Second)
	r.calls(t, 1)()
	r.clk.Advance(89 * time.Second)
	if n := open(); n != 1 {
		t.Errorf("%d connections are open 89 s after the last call, want 1", n)
	}
	r.clk.Advance(time.Second)
	eventually(t, "the idle connection to close", func() bool { return open() == 0 })
	r.calls(t, 1)()
	if n := r.dials.Load(); n != 2 {
		t.Errorf("the pool opened %d connections, want 2", n)
	}
}

// TestIdleTimeOfABusyNode checks that the idle time counts from the end of the last
// call, also when time passes before the timer is armed.
func TestIdleTimeOfABusyNode(t *testing.T) {
	for _, calls := range []int{1, 2} {
		t.Run(fmt.Sprintf("after call %d", calls), func(t *testing.T) {
			s := server(t, mockgrpc.Config{Handler: mockgrpc.Echo})
			held := &clocktest.Held{}
			r := newRig(t, s.Addr(), func(o *Options) {
				held.Fake = o.Clock.(*clocktest.Fake)
				o.Clock = held
			})
			for range calls - 1 {
				r.calls(t, 1)()
			}
			held.Hold(1, 30*time.Second)
			r.calls(t, 1)()
			r.clk.Advance(60 * time.Second)
			eventually(t, "the idle connection to close", func() bool { _, n := s.Connections(); return n == 0 })
		})
	}
}

func TestCloseIdleConnections(t *testing.T) {
	h, in, out := blocking()
	s := server(t, mockgrpc.Config{Handler: h, MaxStreams: 1})
	r := newRig(t, s.Addr(), nil)
	first := r.calls(t, 1)
	<-in
	second := r.calls(t, 1)
	<-in
	out <- struct{}{}
	eventually(t, "a call to end", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.ContainsFunc(r.members, func(m *member) bool { return m.placed == 0 })
	})
	r.CloseIdleConnections()
	eventually(t, "the idle connection to close", func() bool { _, n := s.Connections(); return n == 1 })
	close(out)
	first()
	second()
}

// TestLostConnection checks that the pool replaces a connection that the server
// closed.
func TestLostConnection(t *testing.T) {
	var conns atomic.Int64
	r := newRig(t, listen(t, func(p *peer) {
		conns.Add(1)
		if s, ok := p.call(); ok {
			p.answer(s, mockgrpc.Frame(nil))
			// The client has the whole answer before the connection ends.
			p.send(ping())
			_, _ = p.next()
		}
	}, nil), nil)
	for i := range 3 {
		r.calls(t, 1)()
		eventually(t, "the connection to leave the pool", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(r.members) == 0
		})
		if n := conns.Load(); n != int64(i)+1 {
			t.Errorf("call %d used %d connections", i, n)
		}
	}
}

// TestConnectFailures checks that every call which waits for a connection learns
// why there is none.
func TestConnectFailures(t *testing.T) {
	refused := errors.New("refused")
	silent := listenRaw(t, func(net.Conn) {})
	tests := []struct {
		name    string
		addr    string
		dial    func(context.Context) (net.Conn, error)
		advance bool
		check   func(error) bool
	}{
		{
			name:  "no connection",
			dial:  func(context.Context) (net.Conn, error) { return nil, refused },
			check: func(err error) bool { return errors.Is(err, refused) },
		},
		{name: "a server that says nothing", addr: silent, advance: true, check: func(err error) bool { return errors.Is(err, errSilent) }},
		{
			name: "a server that closes the connection",
			addr: listenRaw(t, func(c net.Conn) { _ = c.Close() }),
		},
		{
			name: "a server of HTTP/1.1",
			addr: listenRaw(t, func(c net.Conn) {
				_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"))
				_, _ = c.Read(make([]byte, 100))
			}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, tt.addr, func(o *Options) {
				if tt.dial != nil {
					o.Dial = tt.dial
				}
			})
			errs := make(chan error, 3)
			for range cap(errs) {
				go func() {
					_, _, err := r.unary(t.Context(), &Call{}, nil, "m")
					errs <- err
				}()
			}
			if tt.advance {
				eventually(t, "the calls to wait", func() bool {
					r.mu.Lock()
					defer r.mu.Unlock()
					return len(r.waiters) == cap(errs)
				})
				if err := r.clk.BlockUntil(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				r.clk.Advance(time.Second)
			}
			for range cap(errs) {
				err := <-errs
				if err == nil {
					t.Fatal("a call succeeded")
				}
				var preface *PrefaceError
				if tt.check != nil && !tt.check(err) || tt.dial == nil && !errors.As(err, &preface) {
					t.Errorf("a call returned %v", err)
				}
			}
		})
	}
}

// listenRaw serves connections with serve and keeps them open until the test
// ends.
func listenRaw(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var open []net.Conn
	var all sync.WaitGroup
	all.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			open = append(open, c)
			mu.Unlock()
			all.Go(func() { serve(c) })
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range open {
			_ = c.Close()
		}
		mu.Unlock()
		all.Wait()
	})
	return ln.Addr().String()
}

// TestImpatientWaiter checks that a call whose client leaves does not wait for
// its connection, which then serves the next one.
func TestImpatientWaiter(t *testing.T) {
	s := server(t, mockgrpc.Config{Handler: mockgrpc.Echo})
	dial := make(chan struct{})
	r := newRig(t, s.Addr(), func(o *Options) {
		open := o.Dial
		o.Dial = func(ctx context.Context) (net.Conn, error) {
			<-dial
			if ctx.Err() != nil {
				t.Error("the connection was given up with the call that asked for it")
			}
			return open(ctx)
		}
	})
	ctx, cancel := context.WithCancelCause(t.Context())
	why := errors.New("left")
	cancel(why)
	if _, _, err := r.unary(ctx, &Call{}, nil, "m"); !errors.Is(err, why) || len(r.opening()) > 0 {
		t.Errorf("a call that was over before it began returned %v with %d connections, want %v and none", err, len(r.opening()), why)
	}

	ctx, cancel = context.WithCancelCause(t.Context())
	done := make(chan error)
	go func() {
		_, _, err := r.unary(ctx, &Call{}, nil, "m")
		done <- err
	}()
	eventually(t, "the call to wait", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.waiters) == 1
	})
	cancel(why)
	if err := <-done; !errors.Is(err, why) {
		t.Errorf("the call returned %v, want %v", err, why)
	}
	close(dial)
	r.calls(t, 1)()
	if n := r.dials.Load(); n != 1 {
		t.Errorf("the pool opened %d connections, want 1", n)
	}
}

// TestTrailerBeforeBrokenMessage checks that grpc-go's own words about a message
// are not taken for the server's status when the server's trailer is in already.
func TestTrailerBeforeBrokenMessage(t *testing.T) {
	compressed := mockgrpc.Frame([]byte("m"))
	compressed[0] = 1
	unknown := mockgrpc.Frame([]byte("m"))
	unknown[0] = 9
	for name, b := range map[string][]byte{
		"half a message":        mockgrpc.Frame([]byte("message"))[:8],
		"half a prefix":         {0, 0},
		"a compressed message":  compressed,
		"unknown flags":         unknown,
		"a message and a half":  append(mockgrpc.Frame([]byte("m")), 0, 0),
		"another after a wrong": append(slices.Clone(compressed), mockgrpc.Frame([]byte("m"))...),
	} {
		t.Run(name, func(t *testing.T) {
			read := make(chan struct{})
			var once sync.Once
			r := newRig(t, listen(t, func(p *peer) {
				s, ok := p.call()
				if !ok {
					return
				}
				p.send(headers(s), data(s, b), trailer(s, "0"), ping())
				for {
					f, ok := p.next()
					if !ok {
						return
					}
					if f.kind == framePing {
						once.Do(func() { close(read) })
					}
				}
			}, nil), nil)
			resp, body, err := r.unary(t.Context(), &Call{Headers: func() { <-read }}, nil, "")
			if err == nil {
				t.Errorf("the call returned %d %v %q, want an error", resp.StatusCode, resp.Header, body)
			}
		})
	}
}

// TestStatusBeforeRead checks that the server's status is found although all of
// its response came before the first read.
func TestStatusBeforeRead(t *testing.T) {
	read := make(chan struct{})
	r := newRig(t, listen(t, func(p *peer) {
		s, ok := p.call()
		if !ok {
			return
		}
		p.send(headers(s), trailer(s, "13"), ping())
		for {
			f, ok := p.next()
			if !ok {
				return
			}
			if f.kind == framePing {
				close(read)
				return
			}
		}
	}, nil), nil)
	resp, _, err := r.unary(t.Context(), &Call{Headers: func() { <-read }}, nil, "")
	if err != nil || resp.StatusCode != http.StatusInternalServerError || resp.Header.Get("Grpc-Status") != "13" {
		t.Errorf("the call returned %v, %v; want the server's status 13", resp, err)
	}
}
