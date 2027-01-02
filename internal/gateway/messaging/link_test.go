// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// patience ends only a test that fails.
const patience = 30 * time.Second

func newClock() *clocktest.Fake {
	return clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
}

// armed waits until one timer of clk is armed.
func armed(t *testing.T, clk *clocktest.Fake) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	if err := clk.BlockUntil(ctx, 1); err != nil {
		t.Fatalf("%d timers are armed, want 1", clk.Pending())
	}
}

// draws is a rand.Source that always draws the same.
type draws uint64

func (d draws) Uint64() uint64 { return uint64(d) }

func TestPausesDoubleWithinTheirBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		pace Pace
		// low and high are the pauses after each try for the smallest and the
		// largest draw.
		low, high []time.Duration
	}{
		{
			"reconnect", Reconnect(),
			[]time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 15 * time.Second},
			[]time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second},
		},
		{
			"sign in again", SignInAgain(),
			[]time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second},
			[]time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute},
		},
	} {
		for i := range tc.low {
			if got := tc.pace.Pause(i+1, 0); got != tc.low[i] {
				t.Errorf("%s: shortest pause after try %d = %v, want %v", tc.name, i+1, got, tc.low[i])
			}
			if got := tc.pace.Pause(i+1, math.MaxUint64); got != tc.high[i] {
				t.Errorf("%s: longest pause after try %d = %v, want %v", tc.name, i+1, got, tc.high[i])
			}
		}
		if got := tc.pace.Pause(math.MaxInt, math.MaxUint64); got != tc.pace.Most {
			t.Errorf("%s: pause after very many tries = %v, want %v", tc.name, got, tc.pace.Most)
		}
	}
}

func TestTries(t *testing.T) {
	t.Parallel()
	type try struct {
		pace Pace
		held time.Duration
		want time.Duration
	}
	for name, tries := range map[string][]try{
		"ever slower": {
			{Reconnect(), 0, 250 * time.Millisecond}, {Reconnect(), 0, 500 * time.Millisecond}, {Reconnect(), 0, time.Second},
		},
		"another pace begins with its shortest pause": {
			{Reconnect(), 0, 250 * time.Millisecond},
			{SignInAgain(), 0, time.Second},
			{SignInAgain(), 0, 2 * time.Second},
			{Reconnect(), 0, 250 * time.Millisecond},
		},
		"so does a try that went well for longer than the pause before it": {
			{Reconnect(), 0, 250 * time.Millisecond},
			{Reconnect(), 0, 500 * time.Millisecond},
			{Reconnect(), 501 * time.Millisecond, 250 * time.Millisecond},
			{Reconnect(), 0, 500 * time.Millisecond},
		},
		"and not one that did so for no longer": {
			{Reconnect(), 0, 250 * time.Millisecond},
			{Reconnect(), 250 * time.Millisecond, 500 * time.Millisecond},
			{Reconnect(), 500 * time.Millisecond, time.Second},
		},
	} {
		var all Tries
		for i, try := range tries {
			if got := all.Next(try.pace, try.held, 0); got != try.want {
				t.Errorf("%s: pause after try %d = %v, want %v", name, i+1, got, try.want)
			}
		}
	}
}

// keeper runs Link.Keep with sessions that the test plays.
type keeper struct {
	clk    *clocktest.Fake
	link   *Link
	states chan State
	// began receives each session, whose end the test sends to it.
	began chan chan error
	up    chan func()
	done  chan struct{}
}

func keep(t *testing.T) (*keeper, context.CancelFunc) {
	t.Helper()
	k := &keeper{clk: newClock(), states: make(chan State, 64), began: make(chan chan error), up: make(chan func(), 1), done: make(chan struct{})}
	k.link = NewLink(&Connection{Clock: k.clk, Rand: draws(0), OnState: func(s State) { k.states <- s }})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		defer close(k.done)
		k.link.Keep(ctx, func(ctx context.Context, up func()) error {
			end := make(chan error)
			k.up <- up
			select {
			case k.began <- end:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case err := <-end:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	return k, cancel
}

// session waits for the next session and returns how to play it.
func (k *keeper) session(t *testing.T) (up func(), end func(error)) {
	t.Helper()
	select {
	case s := <-k.began:
		return <-k.up, func(err error) { s <- err }
	case <-time.After(patience):
		t.Fatal("no session began")
		return nil, nil
	}
}

// pause checks that the next session begins after exactly d.
func (k *keeper) pause(t *testing.T, d time.Duration) {
	t.Helper()
	armed(t, k.clk)
	k.clk.Advance(d - 1)
	if k.clk.Pending() != 1 {
		t.Fatalf("the pause is shorter than %v", d)
	}
	k.clk.Advance(1)
	if k.clk.Pending() != 0 {
		t.Fatalf("the pause is longer than %v", d)
	}
}

func (k *keeper) state(t *testing.T) State {
	t.Helper()
	select {
	case s := <-k.states:
		return s
	case <-time.After(patience):
		t.Fatal("no state was told")
		return State{}
	}
}

func refusedConnection() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
}

func TestKeepTriesAgainEverSlower(t *testing.T) {
	t.Parallel()
	k, _ := keep(t)
	for i, want := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
		_, end := k.session(t)
		end(refusedConnection())
		if i == 0 {
			if s := k.state(t); s.Connected || s.Err.Kind != resilience.KindConnect {
				t.Errorf("state = %+v, want a connect error", s)
			}
		}
		k.pause(t, want)
	}
	if len(k.states) != 0 {
		t.Errorf("the same reason was told %d more times", len(k.states))
	}
	// A connection begins again with the shortest pause once it lasted longer
	// than the pause before it.
	up, end := k.session(t)
	up()
	if s := k.state(t); !s.Connected || s.Err != nil {
		t.Errorf("state = %+v, want connected", s)
	}
	k.clk.Advance(time.Minute)
	end(errors.New("EOF"))
	if s := k.state(t); s.Connected || s.Err.Kind != resilience.KindReset {
		t.Errorf("state = %+v, want a reset", s)
	}
	k.pause(t, 250*time.Millisecond)
	// One that ends at once does not, so that a broker that drops everybody is
	// not asked at the fastest pace.
	up, end = k.session(t)
	up()
	end(nil)
	k.pause(t, 500*time.Millisecond)
}

func TestKeepSignsInAgainSlowly(t *testing.T) {
	t.Parallel()
	k, _ := keep(t)
	refuse := Refused(ReasonSignIn, errors.New("SASL_AUTHENTICATION_FAILED"))
	for i, want := range []time.Duration{time.Second, 2 * time.Second} {
		_, end := k.session(t)
		end(refuse)
		if i == 0 {
			if s := k.state(t); s.Err != refuse {
				t.Errorf("state = %+v, want the refusal", s)
			}
		}
		k.pause(t, want)
	}
	// Another reason has its own pace.
	_, end := k.session(t)
	end(refusedConnection())
	if s := k.state(t); s.Err.Kind != resilience.KindConnect {
		t.Errorf("state = %+v, want a connect error", s)
	}
	k.pause(t, 250*time.Millisecond)
}

func TestKeepEndsWithItsContext(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		when func(k *keeper, t *testing.T)
	}{
		{"within a session", func(k *keeper, t *testing.T) {
			up, _ := k.session(t)
			up()
			if s := k.state(t); !s.Connected {
				t.Errorf("state = %+v, want connected", s)
			}
		}},
		{"within a pause", func(k *keeper, t *testing.T) {
			_, end := k.session(t)
			end(refusedConnection())
			armed(t, k.clk)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			k, cancel := keep(t)
			tc.when(k, t)
			cancel()
			select {
			case <-k.done:
			case <-time.After(patience):
				t.Fatal("Keep outlives its context")
			}
			if err := k.link.Wait(t.Context(), time.Hour); !errors.Is(err, ErrClosed) {
				t.Errorf("Wait = %v, want ErrClosed", err)
			}
			k.link.Up()
			k.link.Down(Refused(ReasonSignIn, nil))
			for len(k.states) > 0 {
				if s := <-k.states; s.Err != nil && s.Err.Reason == ReasonSignIn {
					t.Error("a closed link still tells its state")
				}
			}
		})
	}
}

// brokenRand is a rand.Source that panics.
type brokenRand struct{}

func (brokenRand) Uint64() uint64 {
	goroutinetest.Panic()
	return 0
}

// TestKeepFault checks a panic in Keep: the link is closed, for a message that waits too,
// and the panic goes to OnFault, once, or on in Keep where nobody set that.
func TestKeepFault(t *testing.T) {
	t.Parallel()
	for name, with := range map[string]func(c *Connection){
		"at the clock":            func(c *Connection) { c.Clock = goroutinetest.OnUse(c.Clock, goroutinetest.PanicIn("(*Link).Keep(")) },
		"at the random numbers":   func(c *Connection) { c.Rand = brokenRand{} },
		"as it tells its state":   func(c *Connection) { c.OnState = func(State) { goroutinetest.Panic() } },
		"in a session of its own": func(c *Connection) { c.Addresses = []string{"panics"} },
	} {
		for _, told := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, OnFault %t", name, told), func(t *testing.T) {
				t.Parallel()
				clk, faults := newClock(), make(chan goroutine.Fault, 2)
				c := &Connection{Clock: clk, Rand: draws(0)}
				if told {
					c.OnFault = func(f goroutine.Fault) { faults <- f }
				}
				with(c)
				link := NewLink(c)
				waiting := make(chan error, 1)
				go func() { waiting <- link.Wait(t.Context(), time.Hour) }()
				armed(t, clk)

				fault := goroutinetest.Run(t, "Keep", func() {
					link.Keep(t.Context(), func(context.Context, func()) error {
						if len(c.Addresses) > 0 {
							goroutinetest.Panic()
						}
						return refusedConnection()
					})
				})()
				if told {
					if fault != nil || len(faults) != 1 {
						t.Fatalf("Keep ended with %v and told of %d panics, want one that it told of", fault, len(faults))
					}
					f := <-faults
					fault = &f
				}
				goroutinetest.Check(t, fault)
				goroutinetest.Within(t, "the link", func() {
					if err := <-waiting; !errors.Is(err, ErrClosed) {
						t.Errorf("Wait before the panic = %v, want ErrClosed", err)
					}
					if err := link.Wait(t.Context(), time.Hour); !errors.Is(err, ErrClosed) {
						t.Errorf("Wait after the panic = %v, want ErrClosed", err)
					}
				})
			})
		}
	}
}

func TestWait(t *testing.T) {
	t.Parallel()
	clk := newClock()
	link := NewLink(&Connection{Clock: clk})
	waiting := func(ctx context.Context) <-chan error {
		c := make(chan error, 1)
		go func() { c <- link.Wait(ctx, time.Second) }()
		return c
	}
	got := func(c <-chan error) error {
		select {
		case err := <-c:
			return err
		case <-time.After(patience):
			t.Fatal("Wait never returns")
			return nil
		}
	}

	// Before the first try has ended.
	w := waiting(t.Context())
	armed(t, clk)
	clk.Advance(time.Second)
	var e *Error
	if err := got(w); !errors.As(err, &e) || e.Kind != resilience.KindConnect || !errors.Is(err, errNoAnswer) {
		t.Errorf("Wait before the first answer = %v", err)
	}
	// With a reason.
	why := Refused(ReasonSignIn, errors.New("wrong password"))
	link.Down(why)
	w = waiting(t.Context())
	armed(t, clk)
	clk.Advance(time.Second)
	if err := got(w); !errors.Is(err, why) {
		t.Errorf("Wait = %v, want why there is no connection", err)
	}
	// With the end of its context.
	gone := errors.New("the client went away")
	ctx, cancel := context.WithCancelCause(t.Context())
	w = waiting(ctx)
	armed(t, clk)
	cancel(gone)
	if err := got(w); !errors.Is(err, gone) || Reached(err) {
		t.Errorf("Wait = %v, want the cause of its context for a message that is unsent", err)
	}
	// With a connection, and at once while there is one.
	w = waiting(t.Context())
	armed(t, clk)
	link.Up()
	if err := got(w); err != nil {
		t.Errorf("Wait = %v with a connection", err)
	}
	if err := link.Wait(ctx, 0); err != nil {
		t.Errorf("Wait = %v while connected", err)
	}
	// Once the connection is lost it waits again.
	link.Down(why)
	w = waiting(t.Context())
	armed(t, clk)
	link.Close()
	if err := got(w); !errors.As(err, &e) || e.Kind != resilience.KindConnect || !errors.Is(err, ErrClosed) {
		t.Errorf("Wait = %v, want ErrClosed", err)
	}
}

// lastMoment is a clock on which something happens just as a timer fires.
type lastMoment struct {
	*clocktest.Fake
	happens func()
}

func (c lastMoment) NewTimer(d time.Duration) clock.Timer {
	t := c.Fake.NewTimer(d)
	c.Advance(d)
	c.happens()
	return t
}

// A client that is connected when the time is up is no reason to give up, also
// when the end of the time is what Wait sees first.
func TestWaitTakesAConnectionAtTheLastMoment(t *testing.T) {
	t.Parallel()
	for range 100 { // Of two things that are ready, Go takes any.
		var link *Link
		link = NewLink(&Connection{Clock: lastMoment{newClock(), func() { link.Up() }}})
		if err := link.Wait(t.Context(), time.Second); err != nil {
			t.Fatalf("Wait = %v with a connection", err)
		}
	}
}

func TestReasons(t *testing.T) {
	t.Parallel()
	final := []Reason{ReasonUnknownTopic, ReasonNoStream, ReasonOtherStream, ReasonNotAllowed, ReasonTooLarge, ReasonUnsupported, ReasonInvalid}
	seen := map[string]Reason{}
	for r := ReasonNone + 1; r < numReasons; r++ {
		cause := errors.New("what the broker said")
		e := Refused(r, cause)
		if e.Final() != slices.Contains(final, r) {
			t.Errorf("%v: Final = %v", r, e.Final())
		}
		text := r.String()
		if other, twice := seen[text]; text == "" || twice {
			t.Errorf("reason %d has the text %q of reason %d", r, text, other)
		}
		seen[text] = r
		if want := "broker: refused: " + text + ": what the broker said"; e.Error() != want || !errors.Is(e, cause) {
			t.Errorf("Error = %q, want %q", e.Error(), want)
		}
	}
	if e := (&Error{Kind: resilience.KindReset}); e.Final() || e.Error() != "broker: reset" {
		t.Errorf("an error without a reason is %q, final %v", e.Error(), e.Final())
	}
}

func TestFailed(t *testing.T) {
	t.Parallel()
	gone := errors.New("the client went away")
	ended, cancel := context.WithCancelCause(t.Context())
	cancel(gone)
	known := Refused(ReasonQuota, nil)
	var e *Error
	if err := Failed(t.Context(), nil, resilience.StageExchange); err != nil {
		t.Errorf("Failed without a cause = %v", err)
	}
	if err := Failed(ended, errors.Join(errors.New("publish"), known), resilience.StageExchange); !errors.Is(err, known) || errors.Is(err, gone) {
		t.Errorf("Failed = %v, want the answer of the broker though the context ended", err)
	}
	if err := Failed(ended, errors.New("EOF"), resilience.StageExchange); !errors.Is(err, gone) || errors.As(err, &e) || !Reached(err) {
		t.Errorf("Failed = %v, want the cause of the context for a message that may have gone out", err)
	}
	for _, why := range []error{gone, &Error{Kind: resilience.KindTimeout, Err: gone}} {
		if err := Failed(ended, errors.Join(errors.New("publish"), Unsent(why)), resilience.StageExchange); !errors.Is(err, why) || Reached(err) {
			t.Errorf("Failed = %v, want %v for a message that is unsent", err, why)
		}
	}
	for stage, want := range map[resilience.Stage]resilience.Kind{
		resilience.StageDial: resilience.KindConnect, resilience.StageTLS: resilience.KindTLS, resilience.StageExchange: resilience.KindReset,
	} {
		if err := Failed(t.Context(), errors.New("EOF"), stage); !errors.As(err, &e) || e.Kind != want || !strings.HasSuffix(err.Error(), "EOF") {
			t.Errorf("Failed at stage %d = %v, want kind %v", stage, err, want)
		}
	}
}

// TestReached checks which errors say that no broker got the message, and which that
// none has it.
func TestReached(t *testing.T) {
	t.Parallel()
	gone := errors.New("the client went away")
	for _, tc := range []struct {
		name           string
		err            error
		reached, taken bool
	}{
		{"confirmed", nil, true, true},
		{"no connection", &Error{Kind: resilience.KindConnect, Err: errNoAnswer}, false, false},
		{"no TLS", &Error{Kind: resilience.KindTLS, Err: gone}, false, false},
		{"a refused sign-in", Refused(ReasonSignIn, nil), false, false},
		{"a refused message", Refused(ReasonQuota, nil), true, false},
		{"a message that is refused for good", fmt.Errorf("publish: %w", Refused(ReasonUnknownTopic, nil)), true, false},
		{"a refused message that the broker kept", &Error{Kind: resilience.KindRefused, Reason: ReasonReplicas, Kept: true}, true, true},
		{"a connection that ended", &Error{Kind: resilience.KindReset, Err: gone}, true, true},
		{"no answer in time", &Error{Kind: resilience.KindTimeout, Err: gone}, true, true},
		{"a context that ended", gone, true, true},
		{"a context that ended before the message went out", Unsent(gone), false, false},
		{"a context that ended for no answer in time before the message went out", Unsent(&Error{Kind: resilience.KindTimeout, Err: gone}), false, false},
	} {
		if got := Reached(tc.err); got != tc.reached {
			t.Errorf("Reached of %s = %t, want %t", tc.name, got, tc.reached)
		}
		if got := Taken(tc.err); got != tc.taken {
			t.Errorf("Taken of %s = %t, want %t", tc.name, got, tc.taken)
		}
	}
	if err := Unsent(gone); !errors.Is(err, gone) || err.Error() != "the message has not gone out: the client went away" {
		t.Errorf("Unsent = %q, want the cause and what it says", err)
	}
}
