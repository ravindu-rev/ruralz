// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// line is a Session whose test says what becomes of each message.
type line struct {
	publish func(ctx context.Context, hold *Hold) error
	got     atomic.Int32

	once sync.Once
	cut  chan struct{}
	why  atomic.Pointer[messaging.Error]
}

func newLine(publish func(ctx context.Context, hold *Hold) error) *line {
	return &line{publish: publish, cut: make(chan struct{})}
}

func (l *line) Publish(ctx context.Context, _ *messaging.Message, hold *Hold) error {
	l.got.Add(1)
	return l.publish(ctx, hold)
}

func (l *line) Why() *messaging.Error { return l.why.Load() }

func (l *line) Cut(cause error) {
	l.once.Do(func() {
		l.why.Store(Broken(cause))
		close(l.cut)
	})
}

func confirmed(context.Context, *Hold) error { return nil }

// stay is a session that ends with its line.
func stay(ctx context.Context, p *Publisher, up func(), l *line) error {
	p.Use(l, up)
	return follow(ctx, p, l)
}

// follow waits for the end of the line that is in use.
func follow(ctx context.Context, p *Publisher, l *line) error {
	select {
	case <-ctx.Done():
		l.Cut(messaging.ErrClosed)
		return nil
	case <-l.cut:
		p.Drop(l)
		return l.Why()
	}
}

// bench is a Publisher with the states and the panics that it told.
type bench struct {
	*Publisher
	clk    *clocktest.Fake
	panics *messagingtest.Panics

	mu     sync.Mutex
	states []messaging.State
}

func start(t *testing.T, session func(ctx context.Context, p *Publisher, up func()) error) *bench {
	t.Helper()
	b := &bench{clk: clocktest.New(epoch())}
	set := &messaging.Connection{
		ConnectTimeout: time.Second, Clock: b.clk,
		OnState: func(s messaging.State) {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.states = append(b.states, s)
		},
	}
	b.panics = messagingtest.Hear(set)
	b.Publisher = Start(set, session)
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		b.Close(ctx)
	})
	return b
}

// await waits for the n-th state.
func (b *bench) await(t *testing.T, n int) messaging.State {
	t.Helper()
	for deadline := time.Now().Add(patience); ; time.Sleep(time.Millisecond) {
		b.mu.Lock()
		all := slices.Clone(b.states)
		b.mu.Unlock()
		if len(all) >= n {
			return all[n-1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("the client told %v, want %d states", all, n)
		}
	}
}

// publish sends a message and returns its error once the message is released.
func (b *bench) publish(ctx context.Context, t *testing.T) error {
	t.Helper()
	c := newCounter()
	_, err := b.Publish(ctx, &messaging.Message{}, c.free)
	c.once(t, "the message")
	return err
}

func kind(err error) resilience.Kind {
	var e *messaging.Error
	if !errors.As(err, &e) {
		return resilience.KindNone
	}
	return e.Kind
}

// A message of which nothing went out is no failure while another connection
// comes in time.
func TestAnUnsentMessageGoesOutOnTheNextConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		next := newLine(confirmed)
		first := newLine(nil)
		first.publish = func(context.Context, *Hold) error {
			first.Cut(errors.New("cut"))
			return ErrUnsent
		}
		lines := make(chan *line, 2)
		lines <- first
		lines <- next
		b := start(t, func(ctx context.Context, p *Publisher, up func()) error { return stay(ctx, p, up, <-lines) })
		b.await(t, 1)
		ended := make(chan error, 1)
		go func() { ended <- b.publish(t.Context(), t) }()
		if s := b.await(t, 2); s.Connected || s.Err.Kind != resilience.KindReset {
			t.Errorf("state = %+v, want a broken connection", s)
		}
		if err := b.clk.BlockUntil(t.Context(), 2); err != nil { // The message and the pause.
			t.Fatal(err)
		}
		b.clk.Pass(500 * time.Millisecond)
		if err := <-ended; err != nil {
			t.Errorf("Publish = %v", err)
		}
		if first.got.Load() != 1 || next.got.Load() != 1 {
			t.Errorf("the connections got %d and %d messages", first.got.Load(), next.got.Load())
		}
	})
}

// A connection that broke before the message came has not taken it along, so
// the message may go elsewhere, as after any error of kind connect.
func TestAMessageWithoutAConnectionIsNoReset(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := newLine(confirmed)
		b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
			if l.Why() != nil { // No other connection comes.
				<-ctx.Done()
				return nil //nolint:nilerr // The client is closed then, and the line broke before.
			}
			return stay(ctx, p, up, l)
		})
		b.await(t, 1)
		cause := errors.New("cut")
		l.Cut(cause)
		if s := b.await(t, 2); s.Err.Kind != resilience.KindReset {
			t.Fatalf("state = %+v, want a broken connection", s)
		}
		at := b.clk.Now().Add(time.Second)
		ended := make(chan error, 1)
		go func() { ended <- b.publish(t.Context(), t) }()
		if err := b.clk.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		b.clk.Pass(time.Second)
		if err := <-ended; kind(err) != resilience.KindConnect || !errors.Is(err, cause) {
			t.Errorf("Publish = %v, want an error of kind connect with the cause", err)
		}
	})
}

// The time that a message waits for a connection does not begin again with each
// connection that breaks.
func TestAMessageWaitsOnceForAConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
			l := newLine(nil)
			l.publish = func(context.Context, *Hold) error {
				l.Cut(errors.New("cut"))
				return ErrUnsent
			}
			return stay(ctx, p, up, l)
		})
		b.await(t, 1)
		begun := b.clk.Now()
		ended := make(chan error, 1)
		go func() { ended <- b.publish(t.Context(), t) }()
		for {
			select {
			case err := <-ended:
				if kind(err) != resilience.KindConnect {
					t.Errorf("Publish = %v, want an error of kind connect", err)
				}
				if d := b.clk.Since(begun); d < time.Second || d > 1100*time.Millisecond {
					t.Errorf("the message waited for %v, want the connect timeout", d)
				}
				return
			case <-time.After(5 * time.Millisecond):
				b.clk.Pass(50 * time.Millisecond)
			}
		}
	})
}

// A panic ends the session and the connection that it has, which the client tells
// as any other end, and the next session follows.
func TestAFaultOfASessionEndsItAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		session   func(ctx context.Context, p *Publisher, up func(), l *line) error
		connected bool
		kind      resilience.Kind
	}{
		{"before it is connected", func(context.Context, *Publisher, func(), *line) error {
			goroutinetest.Panic()
			return nil
		}, false, resilience.KindConnect},
		{"while it is connected", func(_ context.Context, p *Publisher, up func(), l *line) error {
			p.Use(l, up)
			goroutinetest.Panic()
			return nil
		}, true, resilience.KindReset},
		{"in what runs beside it", func(ctx context.Context, p *Publisher, up func(), l *line) error {
			p.Use(l, up)
			p.Go(goroutinetest.Panic)
			return follow(ctx, p, l)
		}, true, resilience.KindReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var n atomic.Int32
				first := newLine(confirmed)
				b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
					if n.Add(1) == 1 {
						return tc.session(ctx, p, up, first)
					}
					return stay(ctx, p, up, newLine(confirmed))
				})
				told := 1
				if tc.connected {
					if s := b.await(t, told); !s.Connected {
						t.Errorf("state = %+v, want the first connection", s)
					}
					wait(t, first.cut, "the connection of the session goes on")
					told++
				}
				away := b.await(t, told)
				if away.Connected || away.Err.Kind != tc.kind {
					t.Errorf("state = %+v, want the kind %v", away, tc.kind)
				}
				goroutinetest.CheckError(t, away.Err)
				if err := b.clk.BlockUntil(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				b.clk.Pass(500 * time.Millisecond)
				if s := b.await(t, told+1); !s.Connected {
					t.Errorf("state = %+v, want the next connection", s)
				}
				if err := b.publish(t.Context(), t); err != nil {
					t.Errorf("Publish = %v", err)
				}
				b.panics.Once(t, away)
			})
		})
	}
}

// The release of a message is code of whoever publishes. A panic in it is theirs,
// and the publisher still ends.
func TestAFaultOfAReleaseHoldsNothingUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
			return stay(ctx, p, up, newLine(confirmed))
		})
		func() {
			defer func() {
				if recover() == nil {
					t.Error("nobody hears of the fault")
				}
			}()
			_, _ = b.Publish(t.Context(), &messaging.Message{}, func() { panic("a fault") })
		}()
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			b.Close(t.Context())
		}()
		wait(t, closed, "Close never returned")
	})
}

// While a broker shuts down, a session goes over to the next connection without
// a word, and the end of the old one is no news.
func TestAnotherConnectionTakesOver(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		old, next := newLine(confirmed), newLine(confirmed)
		over, dropped := make(chan struct{}), make(chan struct{})
		b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
			p.Use(old, up)
			<-over
			p.Use(next, up)
			old.Cut(errors.New("the broker left"))
			p.Drop(old)
			close(dropped)
			return stay(ctx, p, up, next)
		})
		b.await(t, 1)
		if err := b.publish(t.Context(), t); err != nil {
			t.Errorf("Publish = %v", err)
		}
		close(over)
		wait(t, dropped, "the old connection was never dropped")
		if err := b.publish(t.Context(), t); err != nil {
			t.Errorf("Publish = %v", err)
		}
		if old.got.Load() != 1 || next.got.Load() != 1 {
			t.Errorf("the connections got %d and %d messages", old.got.Load(), next.got.Load())
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if len(b.states) != 1 {
			t.Errorf("the client told %v, want that it is connected once", b.states)
		}
	})
}

func TestCloseWaitsForWhatRunsBeside(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
			p.Go(func() { <-release })
			return stay(ctx, p, up, newLine(confirmed))
		})
		b.await(t, 1)
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			b.Close(t.Context())
		}()
		select {
		case <-closed:
			t.Error("Close returned while a goroutine of the client runs")
		case <-time.After(5 * time.Millisecond):
		}
		close(release)
		wait(t, closed, "Close never returned")
		b.Close(t.Context()) // Again, as its owner may.
		if err := b.publish(t.Context(), t); kind(err) != resilience.KindConnect || !errors.Is(err, messaging.ErrClosed) {
			t.Errorf("Publish after Close = %v, want ErrClosed", err)
		}
	})
}

// Close with an ended context cuts the connection, which ends the messages that
// wait on it and those that wait for one.
func TestCloseGivesUp(t *testing.T) {
	t.Parallel()
	for _, connected := range []bool{true, false} {
		name := "connected"
		if !connected {
			name = "not connected"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				l := newLine(nil)
				l.publish = func(context.Context, *Hold) error { <-l.cut; return l.Why() }
				b := start(t, func(ctx context.Context, p *Publisher, up func()) error {
					if !connected {
						<-ctx.Done()
						return nil
					}
					return stay(ctx, p, up, l)
				})
				want := 1
				if connected {
					b.await(t, 1)
					want = 0
				}
				ended := make(chan error, 1)
				go func() { ended <- b.publish(t.Context(), t) }()
				if err := b.clk.BlockUntil(t.Context(), want); err != nil {
					t.Fatal(err)
				}
				for connected && l.got.Load() == 0 {
					time.Sleep(time.Millisecond)
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				b.Close(ctx)
				if err := <-ended; !errors.Is(err, messaging.ErrClosed) {
					t.Errorf("Publish = %v, want that the client is closed", err)
				}
				b.mu.Lock()
				defer b.mu.Unlock()
				if told := len(b.states); told != 1-want {
					t.Errorf("the client told %v; the end of its connection is no news", b.states)
				}
			})
		})
	}
}
