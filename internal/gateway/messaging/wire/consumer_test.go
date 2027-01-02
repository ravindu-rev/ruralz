// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// worker is a Consumer whose sessions and whose Work the test plays.
type worker struct {
	*Consumer[string]
	t   *testing.T
	clk *clocktest.Fake
	// sessions gets each session that begins, works each message that Work has,
	// and states what the consumer tells.
	sessions chan *shift
	works    chan *work
	states   chan messaging.State
	panics   *messagingtest.Panics

	mu sync.Mutex
	// owes is what Owes returns, where it is not broken, and all are the messages that
	// Work ever got.
	owes, broken bool
	all          []*work
}

// shift is a session that lasts until the test ends it.
type shift struct {
	ctx context.Context
	end chan error
}

// work is a message that Work has until the test ends it.
type work struct {
	*ingress.Delivery
	ctx context.Context
	end chan bool
}

// Session implements Reader.
func (w *worker) Session(ctx context.Context, _ *Consumer[string]) error {
	s := &shift{ctx: ctx, end: make(chan error, 1)}
	w.sessions <- s
	select {
	case err := <-s.end:
		if err != nil && err.Error() == "panic" {
			goroutinetest.Panic()
		}
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Owes implements Reader.
func (w *worker) Owes(*Consumer[string]) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.broken {
		goroutinetest.Panic()
	}
	return w.owes
}

func (w *worker) setOwes(owes bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.owes = owes
}

// zero always draws the same, so that each pause is the shortest one.
type zero struct{}

func (zero) Uint64() uint64 { return 0 }

func newWorker(t *testing.T) *worker {
	t.Helper()
	w := &worker{
		t: t, clk: clocktest.New(epoch()),
		sessions: make(chan *shift, 16), works: make(chan *work, 16), states: make(chan messaging.State, 64),
	}
	set := messaging.Connection{Clock: w.clk, Rand: zero{}, OnState: func(s messaging.State) { w.states <- s }}
	w.panics = messagingtest.Hear(&set)
	w.Consumer = Consume(&ingress.Subscription{
		Connection: set,
		Work: func(ctx context.Context, d *ingress.Delivery) bool {
			i := &work{Delivery: d, ctx: ctx, end: make(chan bool, 1)}
			w.mu.Lock()
			w.all = append(w.all, i)
			w.mu.Unlock()
			w.works <- i
			done := <-i.end
			if string(d.Value) == "panic" {
				goroutinetest.Panic()
			}
			return done
		},
	}, w)
	t.Cleanup(func() {
		w.setOwes(false)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		closed := w.closing(ctx)
		for over := time.After(patience); ; {
			select {
			case <-closed:
				return
			case <-time.After(time.Millisecond):
				w.release()
				w.clk.Pass(ingress.LeaveTime)
			case <-over:
				t.Error("the consumer never closed")
				return
			}
		}
	})
	return w
}

// release makes Work return the messages that a test left there.
func (w *worker) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, i := range w.all {
		select {
		case i.end <- false:
		default:
		}
	}
}

// closing calls Close beside the test.
func (w *worker) closing(ctx context.Context) <-chan struct{} {
	closed := make(chan struct{})
	go func() { defer close(closed); w.Close(ctx) }()
	return closed
}

// soon returns what comes from c.
func soon[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(patience):
		t.Fatalf("there was never %s", what)
		panic("unreachable")
	}
}

func (w *worker) session() *shift {
	w.t.Helper()
	return soon(w.t, w.sessions, "a session")
}

// take gives a message to Work, which has it then.
func (w *worker) take(value string) (*Job[string], *work) {
	w.t.Helper()
	j := w.Take(&ingress.Message{Value: []byte(value)}, value)
	if j == nil {
		w.t.Fatal("Take returns nothing")
	}
	return j, soon(w.t, w.works, "a message in Work")
}

// pause lets exactly d pass until the next session.
func (w *worker) pause(d time.Duration) *shift {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), patience)
	defer cancel()
	if err := w.clk.BlockUntilDue(ctx, w.clk.Now().Add(d)); err != nil {
		w.t.Fatalf("no session is due in %v", d)
	}
	w.clk.Pass(d - 1)
	select {
	case <-w.sessions:
		w.t.Fatalf("a session began before %v", d)
	case <-time.After(5 * time.Millisecond):
	}
	w.clk.Pass(1)
	return w.session()
}

// seen returns what Look sees once ok holds for it, with all that returned until
// then.
func (w *worker) seen(what string, ok func(s Sight[string]) bool) Sight[string] {
	w.t.Helper()
	var returned []*Job[string]
	for {
		s := w.Look()
		returned = append(returned, s.Returned...)
		if s.Returned = returned; ok(s) {
			return s
		}
		soon(w.t, w.Changed(), what)
	}
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// open reports an error if c is closed within a moment.
func open(t *testing.T, c <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-c:
		t.Errorf("it has ended, though %s", why)
	case <-time.After(20 * time.Millisecond):
	}
}

// A consumer opens one session after the other, at the pace that fits why the
// last one ended, and says each reason once.
func TestSessionsFollowEachOther(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		refused := messaging.Refused(messaging.ReasonConsumer, errors.New("no"))
		s := w.session()
		for _, tc := range []struct {
			err  error
			next time.Duration
			// told says that the state is another one.
			told bool
			want resilience.Kind
		}{
			{io.ErrUnexpectedEOF, 250 * time.Millisecond, true, resilience.KindConnect},
			{io.ErrUnexpectedEOF, 500 * time.Millisecond, false, 0},
			{refused, time.Second, true, resilience.KindRefused},
			{refused, 2 * time.Second, false, 0},
			{errors.New("panic"), 250 * time.Millisecond, true, resilience.KindConnect},
			{nil, 500 * time.Millisecond, false, 0},
		} {
			s.end <- tc.err
			if tc.told {
				st := soon(t, w.states, "a state")
				if st.Connected || st.Err == nil || st.Err.Kind != tc.want {
					t.Errorf("state = %+v after %v, want the kind %v", st, tc.err, tc.want)
				}
				messagingtest.Hides(t, goroutinetest.Value, st)
			}
			s = w.pause(tc.next)
		}
		if len(w.states) != 0 {
			t.Errorf("the consumer told %+v more", <-w.states)
		}
		w.panics.Once(t)
	})
}

// The pauses begin with the shortest one again after a session that took messages
// for longer than the pause before it, however often it went away meanwhile.
func TestASessionThatLasts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		w.session().end <- io.ErrUnexpectedEOF
		w.pause(250 * time.Millisecond).end <- io.ErrUnexpectedEOF
		s := w.pause(500 * time.Millisecond)
		soon(t, w.states, "why there is no session")
		w.Up()
		if st := soon(t, w.states, "a state"); !st.Connected || st.Err != nil {
			t.Errorf("state = %+v, want connected", st)
		}
		w.clk.Pass(400 * time.Millisecond)
		w.Down(messaging.Refused(messaging.ReasonQuota, errors.New("no more")))
		if st := soon(t, w.states, "a state"); st.Connected || st.Err.Reason != messaging.ReasonQuota {
			t.Errorf("state = %+v, want what Down was told", st)
		}
		w.Up()
		soon(t, w.states, "a state")
		w.clk.Pass(101 * time.Millisecond)
		s.end <- io.ErrUnexpectedEOF
		if st := soon(t, w.states, "a state"); st.Connected || st.Err.Kind != resilience.KindReset {
			t.Errorf("state = %+v, want that the connection ended", st)
		}
		w.pause(250 * time.Millisecond)
	})
}

func TestAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			why  *messaging.Error
			want messaging.Pace
		}{
			{messaging.Refused(messaging.ReasonSignIn, nil), messaging.SignInAgain()},
			{messaging.Refused(messaging.ReasonUnknownStream, nil), messaging.SignInAgain()},
			{messaging.Refused(messaging.ReasonBusy, nil), messaging.SignInAgain()},
			{&messaging.Error{Kind: resilience.KindConnect}, messaging.Reconnect()},
			{&messaging.Error{Kind: resilience.KindTLS}, messaging.Reconnect()},
			{&messaging.Error{Kind: resilience.KindReset}, messaging.Reconnect()},
		} {
			if got := Again(tc.why); got != tc.want {
				t.Errorf("Again(%v) = %v, want %v", tc.why, got, tc.want)
			}
		}
	})
}

// What Work returns comes back to the session with what the session keeps of it.
func TestWorkReturns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		w.session()
		a, inA := w.take("a")
		b, inB := w.take("b")
		c, inC := w.take("panic")
		if s := w.Look(); s.Working != 3 || len(s.Returned) != 0 || s.Paused || s.Leaving || s.Closing {
			t.Errorf("Look = %+v, want three messages in Work", s)
		}
		inA.end <- true
		inB.end <- false
		inC.end <- true
		s := w.seen("the messages back", func(s Sight[string]) bool { return s.Working == 0 })
		if len(s.Returned) != 3 || !slices.Contains(s.Returned, a) || !slices.Contains(s.Returned, b) || !slices.Contains(s.Returned, c) {
			t.Errorf("Look returns %v, want each message once", s.Returned)
		}
		if !a.Done || a.Err != nil || a.Of != "a" {
			t.Errorf("a = %+v, want that Work is done with it", a)
		}
		if b.Done || b.Err != nil || b.Of != "b" {
			t.Errorf("b = %+v, want that Work is not done with it", b)
		}
		if c.Done {
			t.Errorf("c = %+v, want that Work is not done with it after the panic", c)
		}
		goroutinetest.CheckError(t, c.Err)
		w.panics.Once(t, c.Err)
		if s := w.Look(); len(s.Returned) != 0 {
			t.Errorf("Look returns %v a second time", s.Returned)
		}
	})
}

// Another Node may have a message: Work learns it once, and the others go on.
func TestStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		w.session()
		a, inA := w.take("a")
		_, inB := w.take("b")
		a.Stop()
		a.Stop()
		if !isClosed(inA.Stop) || isClosed(inB.Stop) {
			t.Error("Stop did not end the one message and no other")
		}
		if inA.ctx.Err() != nil {
			t.Error("Stop ended the context of Work")
		}
		inA.end <- true
		w.seen("the message back", func(s Sight[string]) bool { return s.Working == 1 })
		a.Stop() // The alarm of a message may still go off.
	})
}

// The source stops for as long as one message waits, each of which counts once,
// whatever its Work says and however it ends.
func TestPause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		w.session()
		_, a := w.take("a")
		_, b := w.take("b")
		_, c := w.take("panic")
		paused := func(want bool, why string) {
			t.Helper()
			if s := w.Look(); s.Paused != want {
				t.Errorf("Paused = %t after %s", s.Paused, why)
			}
		}
		a.Pause(false)
		paused(false, "a message that never waited goes on")
		a.Pause(true)
		soon(t, w.Changed(), "a word of the pause")
		a.Pause(true)
		paused(true, "one message waits")
		b.Pause(true)
		a.Pause(false)
		a.Pause(false)
		paused(true, "the first of two messages goes on")
		b.Pause(false)
		paused(false, "the last one goes on")

		b.Pause(true)
		c.Pause(true)
		b.end <- true
		w.seen("one message back", func(s Sight[string]) bool { return s.Working == 2 })
		paused(true, "one message returns while another one waits")
		c.end <- false
		w.seen("another message back", func(s Sight[string]) bool { return s.Working == 1 })
		paused(false, "a panic in the last message that waits")
		b.Pause(true)
		paused(false, "a message that Work has returned")
	})
}

// Close wants each message back, and waits for Work and then for the session.
func TestCloseOfAConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		s := w.session()
		_, a := w.take("a")
		_, b := w.take("b")
		closed := w.closing(t.Context())
		soon(t, a.Stop, "the end of a message")
		soon(t, b.Stop, "the end of a message")
		if s := w.Look(); !s.Leaving || !s.Closing || s.Working != 2 {
			t.Errorf("Look = %+v, want that the source closes", s)
		}
		if j := w.Take(&ingress.Message{}, "c"); j != nil {
			t.Error("Work gets a message of a source that closes")
		}
		a.end <- true
		open(t, closed, "Work has a message")
		if b.ctx.Err() != nil {
			t.Error("the context of Work ended before that of Close")
		}
		b.end <- false
		open(t, closed, "the session has something to say")
		if s.ctx.Err() != nil {
			t.Error("the session ended before its time")
		}
		s.end <- nil
		soon(t, closed, "the end of Close")
		if len(w.states) != 0 {
			t.Errorf("the consumer told %+v of its end", <-w.states)
		}
		soon(t, w.closing(t.Context()), "the end of a second Close")
	})
}

// Close waits for Work no longer than its context, and for the session no longer
// than LeaveTime after that.
func TestCloseOfAConsumerGivesUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		s := w.session()
		w.Up()
		soon(t, w.states, "a state")
		_, a := w.take("a")
		ctx, cancel := context.WithCancel(t.Context())
		closed := w.closing(ctx)
		soon(t, a.Stop, "the end of a message")
		w.clk.Pass(time.Hour)
		if a.ctx.Err() != nil || s.ctx.Err() != nil {
			t.Error("the message has no time left before the end of the context")
		}
		cancel()
		soon(t, a.ctx.Done(), "the end of Work")
		a.end <- false
		wait, stop := context.WithTimeout(t.Context(), patience)
		defer stop()
		if err := w.clk.BlockUntilDue(wait, w.clk.Now().Add(ingress.LeaveTime)); err != nil {
			t.Fatal("nothing ends the session")
		}
		w.clk.Pass(ingress.LeaveTime - 1)
		open(t, closed, "the session has time left")
		w.clk.Pass(1)
		soon(t, closed, "the end of Close")
		if s.ctx.Err() == nil {
			t.Error("the session goes on after Close")
		}
		if len(w.states) != 0 {
			t.Errorf("the consumer told %+v of its end", <-w.states)
		}
	})
}

// Between two sessions a source that closes needs another one only when the
// broker has still to hear of a message.
func TestCloseBetweenTwoSessions(t *testing.T) {
	t.Parallel()
	t.Run("nothing to say", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			w := newWorker(t)
			w.session().end <- io.ErrUnexpectedEOF
			soon(t, w.states, "a state")
			soon(t, w.closing(t.Context()), "the end of Close")
			if len(w.sessions) != 0 {
				t.Error("the source opened another session")
			}
		})
	})
	t.Run("a message to confirm", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			w := newWorker(t)
			w.setOwes(true)
			s := w.session()
			_, a := w.take("a")
			s.end <- io.ErrUnexpectedEOF
			soon(t, w.states, "a state")
			closed := w.closing(t.Context())
			soon(t, a.Stop, "the end of a message")
			a.end <- true
			next := w.pause(250 * time.Millisecond)
			open(t, closed, "the broker has still to hear of a message")
			w.setOwes(false)
			next.end <- nil
			soon(t, closed, "the end of Close")
		})
	})
}

// A source that closes first works off what its broker has, where the session says that
// it does so. Work keeps what it has and gets more, until the session is through.
func TestCloseThatDrains(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		s := w.session()
		w.Drains(true)
		_, a := w.take("a")
		closed := w.closing(t.Context())
		if s := w.seen("the word that the source closes", func(s Sight[string]) bool { return s.Leaving }); s.Closing || s.Working != 1 {
			t.Errorf("Look = %+v, want that Work goes on", s)
		}
		_, b := w.take("b")
		a.end <- true
		w.seen("the first message back", func(s Sight[string]) bool { return s.Working == 1 })
		if isClosed(a.Stop) || isClosed(b.Stop) {
			t.Error("the source wants a message back that it has time for")
		}
		b.end <- true
		w.seen("the second message back", func(s Sight[string]) bool { return s.Working == 0 })
		open(t, closed, "the broker may have more")
		_, c := w.take("c")
		c.end <- true
		w.seen("the last message back", func(s Sight[string]) bool { return s.Working == 0 })
		if s.end <- nil; s.ctx.Err() != nil {
			t.Error("the session was ended before its time")
		}
		soon(t, closed, "the end of Close")
		if len(w.states) != 0 {
			t.Errorf("the consumer told %+v of its end", <-w.states)
		}
	})
}

// What keeps a source that closes from working off what its broker has: then it wants
// each message back at once, and Work gets no other one.
func TestWhatEndsTheDraining(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// before happens before Close, and after later. The source has the message a, and
		// beside it another one.
		before, after func(w *worker, s *shift, a *work, cancel func())
		// lost says that the session has ended, which is told.
		lost bool
	}{
		"a pause before":         {before: func(_ *worker, _ *shift, a *work, _ func()) { a.Pause(true) }},
		"a pause":                {after: func(_ *worker, _ *shift, a *work, _ func()) { a.Pause(true) }},
		"a message given back":   {after: func(_ *worker, _ *shift, a *work, _ func()) { a.end <- false }},
		"the end of the context": {after: func(_ *worker, _ *shift, _ *work, cancel func()) { cancel() }},
		"a word of the session":  {after: func(w *worker, _ *shift, _ *work, _ func()) { w.Drains(false) }},
		"the end of the session": {after: func(_ *worker, s *shift, _ *work, _ func()) { s.end <- io.ErrUnexpectedEOF }, lost: true},
		"a fault in Work": {after: func(w *worker, _ *shift, _ *work, _ func()) {
			_, bad := w.take("panic")
			bad.end <- true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				w := newWorker(t)
				s := w.session()
				w.Drains(true)
				_, a := w.take("a")
				_, beside := w.take("beside")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.before != nil {
					tc.before(w, s, a, cancel)
				}
				closed := w.closing(ctx)
				w.seen("the word that the source closes", func(s Sight[string]) bool { return s.Leaving })
				if tc.after != nil {
					open(t, beside.Stop, "nothing is in its way")
					tc.after(w, s, a, cancel)
				}
				soon(t, beside.Stop, "the end of the other message")
				if j := w.Take(&ingress.Message{}, "late"); j != nil {
					t.Error("Work gets another message")
				}
				if tc.lost {
					if st := soon(t, w.states, "a state"); st.Connected || st.Err == nil || !errors.Is(st.Err, io.ErrUnexpectedEOF) {
						t.Errorf("state = %+v, want why the session ended", st)
					}
				}
				open(t, closed, "Work has a message")
				beside.end <- true
				select {
				case a.end <- false:
				default: // Work has returned it.
				}
				if !tc.lost {
					w.seen("all messages back", func(s Sight[string]) bool { return s.Working == 0 })
					open(t, closed, "the session has something to say")
					s.end <- nil
				}
				soon(t, closed, "the end of Close")
				if len(w.sessions) != 0 {
					t.Error("the source opened another session")
				}
				if len(w.states) != 0 {
					t.Errorf("the consumer told %+v of its end", <-w.states)
				}
			})
		})
	}
}

// A message that the session wanted back says nothing about the next ones when Work
// returns it.
func TestAStoppedMessageWhileTheSourceDrains(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		s := w.session()
		w.Drains(true)
		j, a := w.take("a")
		_, b := w.take("b")
		j.Stop()
		closed := w.closing(t.Context())
		a.end <- false
		if s := w.seen("the message back", func(s Sight[string]) bool { return s.Leaving && s.Working == 1 }); s.Closing || isClosed(b.Stop) {
			t.Errorf("Look = %+v, want that Work goes on", s)
		}
		b.end <- true
		w.seen("the other message back", func(s Sight[string]) bool { return s.Working == 0 })
		s.end <- nil
		soon(t, closed, "the end of Close")
	})
}

// Each session says for itself whether it drains, and between two of them there is
// nothing to work off.
func TestEachSessionDrainsForItself(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		s := w.session()
		w.Drains(true)
		_, a := w.take("a")
		s.end <- io.ErrUnexpectedEOF
		soon(t, w.states, "a state")
		s = w.pause(250 * time.Millisecond)
		if isClosed(a.Stop) {
			t.Error("the end of a session ends a message of a source that does not close")
		}
		closed := w.closing(t.Context())
		soon(t, a.Stop, "the end of a message")
		a.end <- true
		w.seen("the message back", func(s Sight[string]) bool { return s.Working == 0 })
		s.end <- nil
		soon(t, closed, "the end of Close")

		w = newWorker(t)
		s = w.session()
		w.Drains(true)
		s.end <- io.ErrUnexpectedEOF
		soon(t, w.states, "a state")
		soon(t, w.closing(t.Context()), "the end of Close")
		if len(w.sessions) != 0 {
			t.Error("the source opened another session")
		}
	})
}

// What a session runs beside itself ends before Close returns, and a panic in it
// goes to who can end the connection.
func TestGo(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorker(t)
		s := w.session()
		failed, goes := make(chan error, 1), make(chan struct{})
		w.Go(goroutinetest.Panic, func(cause error) { failed <- cause })
		err := soon(t, failed, "a fault")
		goroutinetest.CheckError(t, err)
		w.panics.Once(t, err)
		w.Go(func() { <-goes }, func(error) {})
		closed := w.closing(t.Context())
		s.end <- nil
		open(t, closed, "something runs beside the session")
		close(goes)
		soon(t, closed, "the end of Close")
	})
}
