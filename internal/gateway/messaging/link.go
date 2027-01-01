// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"errors"
	"math/bits"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Pace spreads the tries of something that fails: the pause after the first try
// is between Least and twice that, each later one between twice as much as the
// one before, and the longest ones between half of Most and Most.
type Pace struct{ Least, Most time.Duration }

// Reconnect is the pace for a broker that does not answer (target).
func Reconnect() Pace { return Pace{Least: 250 * time.Millisecond, Most: 30 * time.Second} }

// SignInAgain is the pace for a broker that refuses the sign-in (target), slow
// enough that a wrong password locks no account.
func SignInAgain() Pace { return Pace{Least: time.Second, Most: time.Minute} }

// Pause returns the pause after try n, from 1, for one uniform draw.
func (p Pace) Pause(n int, draw uint64) time.Duration {
	least := p.Least
	for ; n > 1 && least < p.Most/2; n-- {
		least *= 2
	}
	least = min(least, p.Most/2)
	hi, _ := bits.Mul64(draw, uint64(least)+1) //nolint:gosec // G115: a pause is positive.
	return least + time.Duration(hi)           //nolint:gosec // G115: hi is at most least.
}

// Tries says how long to wait before the next try of something that fails. Its
// zero value has seen no try yet.
type Tries struct {
	pace  Pace
	n     int
	pause time.Duration
}

// Next returns the pause before the next try, for one uniform draw. held is how
// long the last try went well, and zero for one that never did. The pauses begin
// with the shortest one again at another pace, and after a try that went well for
// longer than the pause before it.
func (t *Tries) Next(pace Pace, held time.Duration, draw uint64) time.Duration {
	if pace != t.pace || held > t.pause {
		t.pace, t.n = pace, 0
	}
	t.n++
	t.pause = pace.Pause(t.n, draw)
	return t.pause
}

// Link is whether a client is connected, as the messages see it that wait for a
// connection. Its methods are safe for concurrent use.
type Link struct {
	clk     clock.Clock
	rand    rand.Source
	onState func(State)
	onFault func(goroutine.Fault)

	mu    sync.Mutex
	state State
	// up is closed while the client is connected, and closed once it connects
	// no more.
	up     chan struct{}
	closed chan struct{}
}

// NewLink returns the link of a client that is not connected yet.
func NewLink(c *Connection) *Link {
	return &Link{
		clk: c.Clock, rand: c.Rand, onState: c.OnState, onFault: c.OnFault,
		up: make(chan struct{}), closed: make(chan struct{}),
	}
}

// State returns the current state.
func (l *Link) State() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// Up says that the client is connected and signed in.
func (l *Link) Up() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state.Connected || l.isClosed() {
		return
	}
	close(l.up)
	l.set(State{Connected: true})
}

// Down says that the client has no connection, and why.
func (l *Link) Down(why *Error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isClosed() {
		return
	}
	was := l.state
	if was.Connected {
		l.up = make(chan struct{})
	}
	if was.Connected || was.Err == nil || was.Err.Kind != why.Kind || was.Err.Reason != why.Reason {
		l.set(State{Err: why})
		return
	}
	l.state.Err = why
}

// Close says that the client connects no more. Whoever waits for a connection
// gets ErrClosed.
func (l *Link) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.isClosed() {
		close(l.closed)
	}
}

// Fail closes the link over f, a panic after which nobody connects any more, and
// tells of it (Connection.OnFault). It is for a deferred goroutine.Catch of the
// goroutine that holds the connections of the client
// (docs/architecture/03-data-plane.md "Goroutines").
func (l *Link) Fail(f goroutine.Fault) {
	l.Close()
	if l.onFault == nil {
		f.Raise()
	}
	l.onFault(f)
}

func (l *Link) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

func (l *Link) set(s State) {
	l.state = s
	if l.onState != nil {
		l.onState(s)
	}
}

// Wait returns nil once the client is connected. After most it returns the
// *Error that keeps it from that, and when ctx ends first the cause of ctx, for a
// message that is Unsent.
func (l *Link) Wait(ctx context.Context, most time.Duration) error {
	l.mu.Lock()
	up, connected, closed := l.up, l.state.Connected, l.isClosed()
	l.mu.Unlock()
	switch {
	case closed:
		return &Error{Kind: resilience.KindConnect, Err: ErrClosed}
	case connected:
		return nil
	}
	t := l.clk.NewTimer(most)
	defer t.Stop()
	select {
	case <-l.closed:
		return &Error{Kind: resilience.KindConnect, Err: ErrClosed}
	case <-up:
		return nil
	case <-ctx.Done():
		return Unsent(context.Cause(ctx))
	case <-t.C():
	}
	switch s := l.State(); {
	case s.Connected: // It came at the last moment.
		return nil
	case s.Err != nil:
		return s.Err
	}
	return &Error{Kind: resilience.KindConnect, Err: errNoAnswer}
}

// Keep holds one connection until ctx ends, and then closes the link. session
// opens a connection, calls up once it is signed in, stays as long as the
// connection lasts and returns why it ended. Between two sessions Keep waits at
// the pace Reconnect, or SignInAgain after a refused sign-in, as Tries says with
// the time that the session was connected. A panic in it goes to Fail.
func (l *Link) Keep(ctx context.Context, session func(ctx context.Context, up func()) error) {
	defer goroutine.Catch(l.Fail)
	defer l.Close()
	var tries Tries
	for ctx.Err() == nil {
		var since atomic.Pointer[time.Time]
		err := session(ctx, func() {
			now := l.clk.Now()
			since.Store(&now)
			l.Up()
		})
		if ctx.Err() != nil {
			return
		}
		at := since.Load()
		why := Ended(ctx, err, at != nil)
		l.Down(why)
		pace, held := Reconnect(), time.Duration(0)
		if why.Reason == ReasonSignIn {
			pace = SignInAgain()
		}
		if at != nil {
			held = l.clk.Since(*at)
		}
		if l.clk.Sleep(ctx, tries.Next(pace, held, l.draw())) != nil {
			return
		}
	}
}

// errEnded is the cause of a session that ended without one.
var errEnded = errors.New("the connection ended")

// Ended returns why a session ended that was or was not connected: the *Error
// that err holds, or one with the kind that err says.
func Ended(ctx context.Context, err error, connected bool) *Error {
	var known *Error
	switch {
	case errors.As(err, &known):
		return known
	case err == nil:
		err = errEnded
	}
	stage := resilience.StageDial
	if connected {
		stage = resilience.StageExchange
	}
	return &Error{Kind: resilience.ClassifyStage(ctx, err, stage), Err: err}
}

func (l *Link) draw() uint64 {
	if l.rand == nil {
		return rand.Uint64() //nolint:gosec // G404: a pause needs a uniform draw, not an unpredictable one.
	}
	return l.rand.Uint64()
}
