// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// Tests for the way of a client's messages to the attempts of its call: who waits
// for whom, and which attempt gets what
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").

// attempt is the transport.Sender of one attempt. It keeps what it is given.
type attempt struct {
	mu   sync.Mutex
	got  []string
	fail error
	// bye is what Last returns, and late what it was given.
	bye  *transport.Goodbye
	late func()
}

// Send implements transport.Sender.
func (a *attempt) Send(m []byte) error { return a.keep(string(m)) }

// Last implements transport.Sender.
func (a *attempt) Last(m []byte, late func()) (*transport.Goodbye, error) {
	a.late = late
	return a.bye, a.keep(string(m) + " and no more")
}

// CloseSend implements transport.Sender.
func (a *attempt) CloseSend() error { return a.keep("end") }

func (a *attempt) keep(s string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, s)
	return a.fail
}

// has fails the test unless the attempt was given want.
func (a *attempt) has(t *testing.T, want ...string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !slices.Equal(a.got, want) {
		t.Errorf("the attempt got %q, want %q", a.got, want)
	}
}

// waits runs f, which has to block, and returns what tells whether it is over.
func waits(t *testing.T, f func()) (over func() bool) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	over = func() bool {
		synctest.Wait()
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	if over() {
		t.Fatal("it does not wait")
	}
	return over
}

// TestUplinkWaitsForAnAttempt: no message passes its Policies before an attempt can
// take it, and none after its response headers until the response was committed. The
// last one goes out with what ends the call if it comes too late, and leaves the
// goodbye of the Upstream.
func TestUplinkWaitsForAnAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, a := newUplink(), &attempt{bye: &transport.Goodbye{}}
		in := false
		over := waits(t, func() { in = u.enter() })
		u.Start(a)
		if !over() || !in {
			t.Fatal("a message still waits once the attempt began")
		}
		u.leave()
		if err := u.send([]byte("one")); err != nil {
			t.Fatal(err)
		}
		u.Hold()
		over = waits(t, func() { in = u.enter() })
		u.resume()
		if !over() || !in {
			t.Fatal("a message still waits once the response was committed")
		}
		u.leave()
		late := false
		if bye, err := u.last([]byte("two"), func() { late = true }); err != nil || bye != a.bye {
			t.Fatalf("last() = %v, %v, want what the attempt returned", bye, err)
		}
		if a.late(); !late {
			t.Error("the attempt cannot say that the last message comes too late")
		}
		a.has(t, "one", "two and no more")
	})
}

// TestUplinkHoldsBehindThePolicies: an attempt goes on to its response Phases only
// once the message that is with the Policies has passed them. That message then
// waits for the next way that opens and does not pass them again.
func TestUplinkHoldsBehindThePolicies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, first, second := newUplink(), &attempt{}, &attempt{}
		u.Start(first)
		if !u.enter() {
			t.Fatal("no attempt waits for a message")
		}
		held := waits(t, u.Hold)
		u.leave()
		if !held() {
			t.Fatal("the attempt still waits, though the message passed the Policies")
		}
		var err error
		sent := waits(t, func() { err = u.send([]byte("one")) })
		u.Start(second)
		if !sent() || err != nil {
			t.Fatalf("the message did not go to the next attempt: %v", err)
		}
		first.has(t)
		second.has(t, "one")
	})
}

// TestUplinkRetries: another attempt may follow until the first message went out,
// and none afterwards, whether that message arrived or not.
func TestUplinkRetries(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail error
	}{{"a message that went out", nil}, {"a message that may have", errors.New("reset")}} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUplink()
			m := &messages{u}
			if m.ContentLength() != -1 || m.Buffered() != nil {
				t.Errorf("the length of the messages is %d and what is held of them %q", m.ContentLength(), m.Buffered())
			}
			for range 2 {
				b, err := m.Open()
				if err != nil || b != io.ReadCloser(u) || !m.Replayable() {
					t.Fatalf("Open() before a message = %v, %v", b, err)
				}
				u.Start(&attempt{fail: tc.fail})
				u.Hold()
				if err := b.Close(); err != nil {
					t.Fatal(err)
				}
			}
			u.resume()
			if err := u.send([]byte("one")); !errors.Is(err, tc.fail) {
				t.Errorf("send() = %v, want %v", err, tc.fail)
			}
			if b, err := m.Open(); b != nil || !errors.Is(err, snapshot.ErrNotReplayable) || m.Replayable() {
				t.Errorf("Open() after a message = %v, %v, want ErrNotReplayable", b, err)
			}
		})
	}
}

// TestUplinkFinish: the end of the client's messages goes to the attempt under way
// and to every one after it, also when the client sent none.
func TestUplinkFinish(t *testing.T) {
	first, second, third := &attempt{}, &attempt{}, &attempt{}
	u := newUplink()
	u.Start(first)
	u.Hold()
	first.has(t)
	u.finish()
	u.Start(second)
	u.Start(third)
	first.has(t, "end")
	second.has(t, "end")
	third.has(t, "end")

	early := newUplink()
	early.finish()
	early.Start(first)
	first.has(t, "end", "end")
}

// TestUplinkStop: the end of the call ends every wait, and nothing goes to the
// Upstream any more.
func TestUplinkStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u, a := newUplink(), &attempt{bye: &transport.Goodbye{}}
		in := true
		entered := waits(t, func() { in = u.enter() })
		var err error
		sent := waits(t, func() { err = u.send([]byte("one")) })
		u.stop()
		if !entered() || in {
			t.Error("a message may pass the Policies of a call that is over")
		}
		if !sent() || !errors.Is(err, errOver) {
			t.Errorf("send() of a call that is over = %v, want errOver", err)
		}
		u.Start(a)
		if bye, err := u.last([]byte("two"), func() {}); bye != nil || !errors.Is(err, errOver) || u.enter() {
			t.Errorf("last() of a call that is over = %v, %v, want errOver", bye, err)
		}
		// Nothing is with the Policies, so nobody keeps an attempt from its end.
		u.Hold()
		a.has(t)
		if n, err := u.Read(make([]byte, 1)); n != 0 || !errors.Is(err, errOver) {
			t.Errorf("Read() = %d, %v, want errOver", n, err)
		}
	})
}
