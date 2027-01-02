// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"io"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// reader is a Reader whose sessions end at once, each as it says.
type reader func() error

func (r reader) Session(context.Context, *Consumer[string]) error { return r() }
func (reader) Owes(*Consumer[string]) bool                        { return false }

// clients start a Publisher and a Consumer whose sessions are session, and return what
// closes them.
func clients() map[string]func(c messaging.Connection, session func() error) (closes func(context.Context)) {
	return map[string]func(messaging.Connection, func() error) func(context.Context){
		"publisher": func(c messaging.Connection, session func() error) func(context.Context) {
			return Start(&c, func(context.Context, *Publisher, func()) error { return session() }).Close
		},
		"consumer": func(c messaging.Connection, session func() error) func(context.Context) {
			s := &ingress.Subscription{Connection: c, Work: func(context.Context, *ingress.Delivery) bool { return true }}
			return Consume(s, reader(session)).Close
		},
	}
}

// brokenRand is a rand.Source that panics.
type brokenRand struct{}

func (brokenRand) Uint64() uint64 {
	goroutinetest.Panic()
	return 0
}

// A panic of the goroutine that calls the sessions goes to OnFault alone, once and with its
// own stack. No session follows, and Close returns.
func TestAFaultBetweenTwoSessions(t *testing.T) {
	t.Parallel()
	for client, start := range clients() {
		for place, with := range map[string]func(c *messaging.Connection){
			"at the random numbers": func(c *messaging.Connection) { c.Rand = brokenRand{} },
			"as it tells its state": func(c *messaging.Connection) { c.OnState = func(messaging.State) { goroutinetest.Panic() } },
		} {
			t.Run(client+", "+place, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					faults, sessions := make(chan goroutine.Fault, 2), make(chan struct{}, 2)
					c := messaging.Connection{
						Clock: clocktest.New(epoch()), Rand: zero{}, OnFault: func(f goroutine.Fault) { faults <- f },
					}
					panics := messagingtest.Hear(&c)
					with(&c)
					closes := start(c, func() error { sessions <- struct{}{}; return io.ErrUnexpectedEOF })
					f := soon(t, faults, "a fault")
					goroutinetest.Check(t, &f)
					goroutinetest.Within(t, "Close", func() { closes(t.Context()) })
					if len(faults) != 0 || panics.Count() != 0 || len(sessions) != 1 {
						t.Errorf("%d more panics were told, %d others and %d sessions began, want none, none and one", len(faults), panics.Count(), len(sessions))
					}
				})
			})
		}
	}
}

// A panic in a session is told once. The client is not connected because of it, which its
// state says without the value of the panic.
func TestAFaultOfTheFirstSession(t *testing.T) {
	t.Parallel()
	for client, start := range clients() {
		t.Run(client, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				states := make(chan messaging.State, 2)
				c := messaging.Connection{
					Clock: clocktest.New(epoch()), Rand: zero{}, OnState: func(s messaging.State) { states <- s },
					OnFault: func(f goroutine.Fault) { t.Errorf("the client ends with %v", f) },
				}
				panics := messagingtest.Hear(&c)
				closes := start(c, func() error { goroutinetest.Panic(); return nil })
				s := soon(t, states, "a state")
				if s.Connected || s.Err.Kind != resilience.KindConnect {
					t.Errorf("state = %+v, want a connect error", s)
				}
				goroutinetest.CheckError(t, s.Err)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				goroutinetest.Within(t, "Close", func() { closes(ctx) })
				panics.Once(t, s)
			})
		})
	}
}

// A panic of a source that closes, as it looks whether its broker has still to hear of a
// message, is told as any other one. The source waits for no other session then.
func TestAFaultInOwes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		w.mu.Lock()
		w.broken = true
		w.mu.Unlock()
		w.session().end <- io.ErrUnexpectedEOF
		st := soon(t, w.states, "a state")
		soon(t, w.closing(t.Context()), "the end of Close")
		if len(w.sessions) != 0 {
			t.Error("the source opened another session")
		}
		w.panics.Once(t, st)
	})
}
