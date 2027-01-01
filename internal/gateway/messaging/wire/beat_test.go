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
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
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
	c, broker := pair(t, anything)
	clk := clocktest.New(epoch())
	b := NewBeat(c, clk, Silence, []byte("ping"))
	t.Cleanup(b.Stop)
	return &heart{Beat: b, t: t, clk: clk, conn: c, broker: broker}
}

// after lets d pass, in which the Beat has to be due exactly at the end.
func (h *heart) after(d time.Duration) {
	h.t.Helper()
	h.clk.Advance(d - 1)
	select {
	case <-h.C():
		h.t.Fatalf("the heartbeat is due before %v", d)
	default:
	}
	h.clk.Advance(1)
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
	go func() { _, _ = io.WriteString(h.broker, "!") }()
	if _, err := h.conn.Read(make([]byte, 1)); err != nil {
		h.t.Fatal(err)
	}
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
}

// Whatever a broker says shows that it is there, and it need not wait for the
// ping.
func TestBeatCountsAnythingThatTheBrokerSays(t *testing.T) {
	t.Parallel()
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
}

// A ping goes out behind the messages that came before it. Its broker has the
// whole time to answer from then on.
func TestBeatCountsFromWhenThePingWentOut(t *testing.T) {
	t.Parallel()
	h := newHeart(t)
	h.conn.Send(func() {}, bytes.Repeat([]byte("x"), 3*piece))
	read(t, h.broker, 1)
	h.after(Silence) // The ping waits from here on.
	read(t, h.broker, piece)
	h.after(Silence) // One piece got on.
	read(t, h.broker, piece)
	h.after(Silence)
	h.clk.Advance(Silence - 5*time.Second)
	read(t, h.broker, piece-1)
	h.pinged()
	h.after(5 * time.Second)
	if err := h.conn.Err(); err != nil {
		t.Fatalf("the connection ended 5 s after the ping went out: %v", err)
	}
	h.after(Silence - 5*time.Second)
	h.ends(errSilent)
}

func TestBeatEndsAConnectionThatNobodyReads(t *testing.T) {
	t.Parallel()
	h := newHeart(t)
	stuck(t, h.conn, h.broker)
	h.after(Silence)
	h.says() // It speaks and does not listen.
	h.after(Silence)
	h.ends(errDeaf)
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
		{"a fault", func() error { panic("a fault") }, nil, func(err error) bool {
			var e *messaging.Error
			return errors.As(err, &e) && e.Kind == resilience.KindConnect && strings.Contains(err.Error(), "a fault")
		}},
		{"no answer", nil, func(clk *clocktest.Fake, _ context.CancelCauseFunc) { clk.Advance(time.Second) }, func(err error) bool {
			var e *messaging.Error
			return errors.As(err, &e) && e.Kind == resilience.KindConnect && errors.Is(err, errSlow)
		}},
		{"the end of the client", nil, func(_ *clocktest.Fake, cancel context.CancelCauseFunc) { cancel(gone) }, func(err error) bool { return errors.Is(err, gone) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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
	}
}
