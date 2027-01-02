// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

func epoch() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

// heart is a Beat whose clock the test moves.
type heart struct {
	*Beat
	t      *testing.T
	clk    *clocktest.Fake
	conn   *Conn
	broker net.Conn
}

func newHeart(t *testing.T) *heart {
	t.Helper()
	h := newDeafHeart(t)
	go func() {
		for h.conn.Err() == nil {
			_, _ = h.conn.Read(make([]byte, 1))
		}
	}()
	h.listens()
	return h
}

// newDeafHeart returns a heart whose library reads only when the test does.
func newDeafHeart(t *testing.T) *heart {
	t.Helper()
	c, broker := pair(t, anything)
	clk := clocktest.New(epoch())
	b := NewBeat(c, clk, Silence, []byte("ping"))
	t.Cleanup(b.Stop)
	return &heart{Beat: b, t: t, clk: clk, conn: c, broker: broker}
}

// listens waits until the library is in Read.
func (h *heart) listens() {
	h.t.Helper()
	for deadline := time.Now().Add(patience); h.conn.reads.Load()%2 == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatal("the library never reads")
		}
	}
}

// after lets d pass, in which the Beat has to be due exactly at the end.
func (h *heart) after(d time.Duration) {
	h.t.Helper()
	h.clk.Pass(d - 1)
	select {
	case <-h.C():
		h.t.Fatalf("the heartbeat is due before %v", d)
	default:
	}
	h.clk.Pass(1)
	select {
	case <-h.C():
		h.Next()
	default:
		h.t.Fatalf("the heartbeat is not due after %v", d)
	}
}

// says makes the broker say something that the library reads.
func (h *heart) says() {
	h.t.Helper()
	before := h.conn.heard.Load()
	if _, err := io.WriteString(h.broker, "!"); err != nil {
		h.t.Fatal(err)
	}
	for deadline := time.Now().Add(patience); h.conn.heard.Load() == before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatal("the library never heard the broker")
		}
	}
	h.listens()
}

// pinged waits until the broker has the ping and the Beat knows it.
func (h *heart) pinged() {
	h.t.Helper()
	if got := read(h.t, h.broker, len("ping")); got != "ping" {
		h.t.Fatalf("the broker got %q", got)
	}
	if err := h.conn.Flush(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *heart) ends(want error) {
	h.t.Helper()
	wait(h.t, h.conn.Done(), "the connection goes on")
	if !errors.Is(h.conn.Err(), want) {
		h.t.Errorf("Err = %v, want %v", h.conn.Err(), want)
	}
}

func TestBeatEndsASilentConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHeart(t)
		h.after(Silence)
		h.pinged()
		for range 3 {
			h.says()
			h.after(Silence)
			h.pinged()
		}
		if err := h.conn.Err(); err != nil {
			t.Fatalf("the connection to a broker that answers ended: %v", err)
		}
		h.after(Silence)
		h.ends(errSilent)
	})
}

// Whatever a broker says shows that it is there, and it need not wait for the
// ping.
func TestBeatCountsAnythingThatTheBrokerSays(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHeart(t)
		h.says()
		h.after(Silence)
		h.pinged()
		h.says()
		h.says()
		h.after(Silence)
		h.pinged()
		h.after(Silence)
		h.ends(errSilent)
	})
}

// A ping goes out behind the messages that came before it. Its broker has the
// whole time to answer from then on.
func TestBeatCountsFromWhenThePingWentOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHeart(t)
		h.conn.Send(func() {}, bytes.Repeat([]byte("x"), 3*piece))
		read(t, h.broker, 1)
		h.after(Silence) // The ping waits from here on.
		read(t, h.broker, piece)
		h.after(Silence) // One piece got on.
		read(t, h.broker, piece)
		h.after(Silence)
		h.clk.Pass(Silence - 5*time.Second)
		read(t, h.broker, piece-1)
		h.pinged()
		h.after(5 * time.Second)
		if err := h.conn.Err(); err != nil {
			t.Fatalf("the connection ended 5 s after the ping went out: %v", err)
		}
		h.after(Silence - 5*time.Second)
		h.ends(errSilent)
	})
}

func TestBeatEndsAConnectionThatNobodyReads(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHeart(t)
		stuck(t, h.conn, h.broker)
		h.after(Silence)
		h.says() // It speaks and does not listen.
		h.after(Silence)
		h.ends(errDeaf)
	})
}

// A ping that the client sends in another way serves as well. The Beat sends none
// until its next one is due, and the broker has the same time for an answer.
func TestBeatTakesAnotherPingForItsOwn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHeart(t)
		h.clk.Pass(Silence - time.Second)
		h.Pinged()
		h.says()
		h.after(Silence)
		h.pinged()
		h.clk.Pass(Silence - time.Second)
		h.Pinged()
		h.after(Silence)
		h.ends(errSilent)
	})
}

// The owner of a Beat that counts the pings learns of each one.
func TestBeatTellsWhetherItPinged(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHeart(t)
		h.clk.Pass(Silence)
		if !h.Next() {
			t.Error("Next = false for the first ping")
		}
		h.pinged()
		h.Pinged()
		h.clk.Pass(Silence - time.Second)
		if h.Next() {
			t.Error("Next = true before the broker had its time for an answer")
		}
		h.clk.Pass(time.Second)
		if h.Next() {
			t.Error("Next = true for a broker that says nothing any more")
		}
		h.ends(errSilent)
	})
}

// A library that does not read, since the client has as many messages as it may
// have, hears no answer. That is no sign of a silent broker, which still gets its
// pings; once the library reads again, the broker has the whole time to answer.
func TestBeatWaitsForALibraryThatDoesNotRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newDeafHeart(t)
		heard := make(chan error)
		read := func() {
			go func() {
				_, err := h.conn.Read(make([]byte, 1))
				heard <- err
			}()
			h.listens()
		}
		read()
		h.after(Silence)
		h.pinged()
		if _, err := io.WriteString(h.broker, "!"); err != nil {
			t.Fatal(err)
		}
		if err := <-heard; err != nil {
			t.Fatal(err)
		}
		for range 4 {
			h.after(Silence)
			h.pinged()
		}
		read()
		h.after(Silence)
		h.pinged()
		if err := h.conn.Err(); err != nil {
			t.Fatalf("the connection ended while the client did not listen: %v", err)
		}
		h.after(Silence)
		h.ends(errSilent)
		if err := <-heard; err == nil {
			t.Error("the client read something from a connection that had ended")
		}
	})
}

func TestExchange(t *testing.T) {
	t.Parallel()
	refused := messaging.Refused(messaging.ReasonSignIn, errors.New("no"))
	gone := errors.New("the client is closing")
	for _, tc := range []struct {
		name string
		// f answers at once; nil waits for the cut.
		f    func() error
		then func(clk *clocktest.Fake, cancel context.CancelCauseFunc)
		ok   func(err error) bool
	}{
		{"an answer", func() error { return nil }, nil, func(err error) bool { return err == nil }},
		{"a refusal", func() error { return refused }, nil, func(err error) bool { return errors.Is(err, refused) }},
		{"another error", func() error { return io.ErrUnexpectedEOF }, nil, func(err error) bool {
			var e *messaging.Error
			return errors.As(err, &e) && e.Kind == resilience.KindConnect && errors.Is(err, io.ErrUnexpectedEOF)
		}},
		{"a fault", func() error { goroutinetest.Panic(); return nil }, nil, func(err error) bool {
			var e *messaging.Error
			_, panicked := errors.AsType[goroutine.Fault](err)
			return errors.As(err, &e) && e.Kind == resilience.KindConnect && panicked && !strings.Contains(err.Error(), goroutinetest.Value)
		}},
		{"no answer", nil, func(clk *clocktest.Fake, _ context.CancelCauseFunc) { clk.Pass(time.Second) }, func(err error) bool {
			var e *messaging.Error
			return errors.As(err, &e) && e.Kind == resilience.KindConnect && errors.Is(err, errSlow)
		}},
		{"the end of the client", nil, func(_ *clocktest.Fake, cancel context.CancelCauseFunc) { cancel(gone) }, func(err error) bool { return errors.Is(err, gone) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				clk := clocktest.New(epoch())
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				cuts := make(chan error, 2)
				f := tc.f
				if f == nil {
					f = func() error {
						tc.then(clk, cancel)
						return <-cuts
					}
				}
				err := Exchange(ctx, &messaging.Connection{ConnectTimeout: time.Second, Clock: clk}, func(cause error) { cuts <- cause }, f)
				if !tc.ok(err) {
					t.Errorf("Exchange = %v", err)
				}
				if tc.f != nil && len(cuts) > 0 {
					t.Errorf("Exchange cut a connection that answered: %v", <-cuts)
				}
				if n := clk.Pending(); n != 0 {
					t.Errorf("%d timers stay", n)
				}
			})
		})
	}
}
