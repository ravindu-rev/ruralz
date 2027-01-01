// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// Tests for a panic on a goroutine of a Pool: it ends the connection that the
// goroutine was for, or the one call, and nothing else
// (docs/architecture/03-data-plane.md "Goroutines").

// heard takes the faults that a Pool reports.
type heard chan goroutine.Fault

// hearing returns the option that has a Pool report to h.
func (h heard) hearing(o *Options) { o.Fault = func(f goroutine.Fault) { h <- f } }

// fault checks the next fault.
func (h heard) fault(t *testing.T) {
	t.Helper()
	select {
	case f := <-h:
		goroutinetest.Check(t, &f)
	case <-time.After(patience):
		t.Fatal("no fault was reported")
	}
}

// nothing checks that no fault was reported besides.
func (h heard) nothing(t *testing.T) {
	t.Helper()
	select {
	case f := <-h:
		t.Errorf("a fault was reported: %v", f)
	default:
	}
}

// brokenDial is a dial whose first connection panics once release is closed.
func brokenDial(o *Options, release <-chan struct{}) {
	var dials atomic.Int64
	dial := o.Dial
	o.Dial = func(ctx context.Context) (net.Conn, error) {
		if dials.Add(1) == 1 {
			<-release
			goroutinetest.Panic()
		}
		return dial(ctx)
	}
}

// waiting waits until n calls wait for a connection.
func (r *rig) waiting(t *testing.T, n int) {
	t.Helper()
	eventually(t, "the calls to wait for a connection", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.waiters) == n
	})
}

// wantUnopened fails unless err is that of a call whose connection did not open, which
// does not hold the panic: the log has it.
func wantUnopened(t *testing.T, err error) {
	t.Helper()
	if op, ok := errors.AsType[*net.OpError](err); !ok || op.Op != "dial" || !errors.Is(err, errFault) {
		t.Errorf("a call ended with %v, want a dial that failed", err)
	}
	if _, ok := errors.AsType[goroutine.Fault](err); ok {
		t.Error("the error of the call holds the panic")
	}
}

// TestPanicWhileAConnectionOpens: a panic is reported once, every call that waits for the
// connection fails as when nobody takes it, and the next one gets another connection.
func TestPanicWhileAConnectionOpens(t *testing.T) {
	s, h, release := server(t, mockgrpc.Config{Handler: mockgrpc.Echo}), make(heard, 1), make(chan struct{})
	r := newRig(t, s.Addr(), func(o *Options) {
		h.hearing(o)
		brokenDial(o, release)
	})
	errs := make(chan error, 2)
	for range cap(errs) {
		go func() {
			_, _, err := r.unary(t.Context(), &Call{}, nil, "m")
			errs <- err
		}()
	}
	r.waiting(t, cap(errs))
	close(release)
	for range cap(errs) {
		wantUnopened(t, <-errs)
	}
	h.fault(t)
	if _, got, err := r.unary(t.Context(), &Call{}, nil, "m"); got != "m" || err != nil {
		t.Errorf("the next call gave %q, %v", got, err)
	}
	h.nothing(t)
}

// brokenWait is a clock that panics, once, where a connection waits for the server's
// first frame.
type brokenWait struct {
	clock.Clock
	breaks atomic.Bool
}

func (c *brokenWait) AfterFunc(d time.Duration, f func()) clock.Timer {
	if c.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return c.Clock.AfterFunc(d, f)
}

// TestPanicOnAConnectionWithoutPreface: a panic between the dial and the server's first
// frame closes the connection too.
func TestPanicOnAConnectionWithoutPreface(t *testing.T) {
	s, h, clk := server(t, mockgrpc.Config{Handler: mockgrpc.Echo}), make(heard, 1), &brokenWait{}
	r := newRig(t, s.Addr(), func(o *Options) {
		clk.Clock, o.Clock = o.Clock, clk
		h.hearing(o)
	})
	clk.breaks.Store(true)
	_, _, err := r.unary(t.Context(), &Call{}, nil, "m")
	wantUnopened(t, err)
	h.fault(t)
	eventually(t, "the connection to close", func() bool {
		_, open := s.Connections()
		return open == 0
	})
	if _, got, err := r.unary(t.Context(), &Call{}, nil, "again"); got != "again" || err != nil {
		t.Errorf("the next call gave %q, %v", got, err)
	}
	h.nothing(t)
}

// brokenNow is a clock that panics, once, when somebody asks for the time after breaks
// was set.
type brokenNow struct {
	clock.Clock
	breaks atomic.Bool
}

func (c *brokenNow) Now() time.Time {
	if c.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return c.Clock.Now()
}

// TestPanicNobodyWaitsFor: a panic on the goroutine of a connection that no call
// waits for is reported, and ends the connection, which takes no call any more.
func TestPanicNobodyWaitsFor(t *testing.T) {
	// leave has the only call leave while its connection opens, which release goes on with.
	leave := func(t *testing.T, r *rig, release chan<- struct{}) {
		ctx, cancel := context.WithCancel(t.Context())
		gone := make(chan error, 1)
		go func() {
			_, _, err := r.unary(ctx, &Call{}, nil, "m")
			gone <- err
		}()
		r.waiting(t, 1)
		cancel()
		if err := <-gone; !errors.Is(err, context.Canceled) {
			t.Fatalf("the call ended with %v", err)
		}
		close(release)
	}
	for _, tc := range []struct {
		name string
		// dial changes the dial, which goes on at release.
		dial  func(o *Options, release <-chan struct{})
		cause func(t *testing.T, r *rig, clk *brokenNow, release chan<- struct{})
	}{
		{
			name: "as it opens", dial: brokenDial,
			cause: func(t *testing.T, r *rig, _ *brokenNow, release chan<- struct{}) { leave(t, r, release) },
		},
		{
			name: "as it joins the pool",
			dial: func(o *Options, release <-chan struct{}) {
				dial := o.Dial
				o.Dial = func(ctx context.Context) (net.Conn, error) {
					<-release
					return dial(ctx)
				}
			},
			cause: func(t *testing.T, r *rig, clk *brokenNow, release chan<- struct{}) {
				clk.breaks.Store(true)
				leave(t, r, release)
			},
		},
		{
			name: "at the end of its idle time", dial: func(*Options, <-chan struct{}) {},
			cause: func(t *testing.T, r *rig, clk *brokenNow, _ chan<- struct{}) {
				if _, got, err := r.unary(t.Context(), &Call{}, nil, "m"); got != "m" || err != nil {
					t.Fatalf("a call gave %q, %v", got, err)
				}
				clk.breaks.Store(true)
				r.clk.Advance(r.o.IdleTimeout)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, release := server(t, mockgrpc.Config{Handler: mockgrpc.Echo}), make(heard, 1), make(chan struct{})
			clk := &brokenNow{}
			r := newRig(t, s.Addr(), func(o *Options) {
				clk.Clock, o.Clock = o.Clock, clk
				h.hearing(o)
				tc.dial(o, release)
			})
			tc.cause(t, r, clk, release)
			h.fault(t)
			eventually(t, "the pool to be empty", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return len(r.members) == 0 && len(r.opening()) == 0
			})
			eventually(t, "the connection to close", func() bool {
				_, open := s.Connections()
				return open == 0
			})
			if _, got, err := r.unary(t.Context(), &Call{}, nil, "again"); got != "again" || err != nil {
				t.Errorf("the next call gave %q, %v", got, err)
			}
			h.nothing(t)
		})
	}
}

// TestPanicAtTheEndOfACall: a panic as the idle time of a connection begins is the fault
// of the call that ended, and the pool goes on with the next one.
func TestPanicAtTheEndOfACall(t *testing.T) {
	s, h, clk := server(t, mockgrpc.Config{Handler: mockgrpc.Echo}), make(heard, 1), &brokenNow{}
	r := newRig(t, s.Addr(), func(o *Options) {
		clk.Clock, o.Clock = o.Clock, clk
		h.hearing(o)
	})
	call := func(msg string) {
		t.Helper()
		if _, got, err := r.unary(t.Context(), &Call{}, nil, msg); got != msg || err != nil {
			t.Errorf("a call gave %q, %v", got, err)
		}
	}
	call("first")
	clk.breaks.Store(true)
	goroutinetest.Check(t, goroutinetest.Caught(func() { call("second") }))
	call("third")
	if n := r.dials.Load(); n != 1 {
		t.Errorf("the calls took %d connections, want the one", n)
	}
	h.nothing(t)
}

// brokenPurse is a purse that panics when a message waits for its memory.
type brokenPurse struct{ purse }

// Reserve implements Memory.
func (p *brokenPurse) Reserve(size, n int64) error {
	if size > 0 {
		return errSpent
	}
	return p.take(size, n)
}

// Await implements Memory.
func (*brokenPurse) Await(context.Context, int64, int64) error {
	goroutinetest.Panic()
	return nil
}

// TestPanicOfTheWaitForMemory: a panic while a message waits for its memory goes on
// where its call reads the message. The call gives back its place and its memory, and
// the connection goes on.
func TestPanicOfTheWaitForMemory(t *testing.T) {
	s, h := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		m, err := c.Recv()
		if err != nil {
			return err
		}
		if string(m) == "large" {
			m = []byte(noise(200_000))
		}
		return c.Send(m)
	}}), make(heard, 1)
	r := newRig(t, s.Addr(), h.hearing)
	for shape, call := range map[string]func(c *Call) error{
		"unary": func(c *Call) error {
			_, _, err := r.unary(t.Context(), c, nil, "large")
			return err
		},
		"streamed": func(c *Call) error {
			resp, err := r.stream(t.Context(), c, sending("large"))
			if err != nil {
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			_, err = next(resp.Body)
			return err
		},
	} {
		t.Run(shape, func(t *testing.T) {
			p := &brokenPurse{purse{limit: 1 << 30}}
			goroutinetest.Check(t, goroutinetest.Caught(func() { t.Errorf("the call went on with %v", call(&Call{Memory: p})) }))
			if held, _ := p.count(); held != 0 {
				t.Errorf("%d bytes are reserved after the call, want none", held)
			}
			r.mu.Lock()
			placed := 0
			for _, m := range r.members {
				placed += m.placed
			}
			r.mu.Unlock()
			if placed != 0 {
				t.Errorf("%d calls have a place on a connection, want none", placed)
			}
			if _, got, err := r.unary(t.Context(), &Call{}, nil, "m"); got != "m" || err != nil {
				t.Errorf("the next call gave %q, %v", got, err)
			}
		})
	}
	if n := r.dials.Load(); n != 1 {
		t.Errorf("the calls took %d connections, want the one", n)
	}
	h.nothing(t)
}

// brokenSocket is a socket whose writes panic once breaks is set.
type brokenSocket struct {
	socket
	breaks atomic.Bool
	shut   chan struct{}
	once   sync.Once
}

func (s *brokenSocket) Write(b []byte) (int, error) {
	if s.breaks.Load() {
		goroutinetest.Panic()
	}
	return s.socket.Write(b)
}

func (s *brokenSocket) Close() error {
	s.once.Do(func() { close(s.shut) })
	return nil
}

// TestPanicEndsTheConnection: a panic on a goroutine that serves a connection, or in
// the function of one of its timers, is reported once and closes the connection.
func TestPanicEndsTheConnection(t *testing.T) {
	for name, cause := range map[string]func(t *testing.T, c *conn, s *brokenSocket, clk *clocktest.Fake){
		"the reset behind a goodbye": func(t *testing.T, c *conn, s *brokenSocket, clk *clocktest.Fake) {
			bye := c.part(1, 0, clk, func() {})
			if !bye.hold() {
				t.Fatal("there is no reset to hold back")
			}
			if _, err := c.Write(newReset(1)); err != nil {
				t.Fatal(err)
			}
			s.breaks.Store(true)
			bye.Cut()
		},
		"the end of the time of a goodbye": func(_ *testing.T, c *conn, _ *brokenSocket, clk *clocktest.Fake) {
			c.part(1, 0, clk, goroutinetest.Panic)
			clk.Advance(GoodbyeTimeout)
		},
		"the leave to send a message": func(t *testing.T, c *conn, s *brokenSocket, _ *clocktest.Fake) {
			p := &purse{limit: 1 << 30, asked: make(chan int64), given: make(chan bool)}
			of := &call{Context: t.Context(), m: &member{c: c}, memory: p, cancel: func(error) {}}
			of.room.reading = true
			c.join(of)
			if _, err := c.Write(newWindowUpdate(1, streamWindow+1)); err != nil {
				t.Fatal(err)
			}
			<-p.asked
			s.breaks.Store(true)
			p.given <- true
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, h := &brokenSocket{shut: make(chan struct{})}, make(heard, 1)
			c := newConn(s, func() {}, func() {}, func(f goroutine.Fault) { h <- f })
			if _, err := c.Write([]byte(preface)); err != nil {
				t.Fatal(err)
			}
			cause(t, c, s, clocktest.New(time.Unix(0, 0)))
			h.fault(t)
			c.waits.Wait()
			if !closed(s.shut) {
				t.Error("the connection stays open")
			}
			h.nothing(t)
		})
	}
}
