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
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// patience ends only tests that fail.
const patience = 30 * time.Second

func anything([]byte) error { return nil }

// pair returns a Conn and the end of the broker. Nothing goes out before the
// broker reads it.
func pair(t *testing.T, check func(p []byte) error) (*Conn, net.Conn) {
	t.Helper()
	return pairOf(t, &messaging.Connection{}, check)
}

// pairOf is pair for a connection of a client with the settings set.
func pairOf(t *testing.T, set *messaging.Connection, check func(p []byte) error) (*Conn, net.Conn) {
	t.Helper()
	ours, theirs := net.Pipe()
	c := New(set, ours, ours, check)
	t.Cleanup(func() {
		_ = theirs.Close()
		_ = c.Close()
		wait(t, c.wrote, "the writer never returned")
	})
	return c, theirs
}

func wait(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(patience):
		t.Fatal(what)
	}
}

// read reads n bytes at the end of the broker.
func read(t *testing.T, from io.Reader, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(from, b); err != nil {
		t.Fatalf("read %q, %v", b, err)
	}
	return string(b)
}

// counter counts the calls of a free function.
type counter struct {
	n     atomic.Int32
	first chan struct{}
}

func newCounter() *counter { return &counter{first: make(chan struct{})} }

func (c *counter) free() {
	if c.n.Add(1) == 1 {
		close(c.first)
	}
}

// once checks that the parts of a frame were freed, and only once.
func (c *counter) once(t *testing.T, what string) {
	t.Helper()
	wait(t, c.first, what+" was never freed")
	if n := c.n.Load(); n != 1 {
		t.Errorf("%s was freed %d times", what, n)
	}
}

// stuck sends a frame whose first byte the broker reads, so that the writer
// stays at it and what comes after has no turn.
func stuck(t *testing.T, c *Conn, broker net.Conn) *counter {
	t.Helper()
	n := newCounter()
	c.Send(n.free, []byte("stuck"))
	read(t, broker, 1)
	return n
}

func TestFramesGoOutWholeAndInOrder(t *testing.T) {
	t.Parallel()
	c, broker := pair(t, anything)
	first := stuck(t, c, broker)
	var sent []*Frame
	n := newCounter()
	sent = append(sent, c.Send(n.free, []byte("a1"), nil, []byte("a2")))
	if _, err := c.Write([]byte("library")); err != nil {
		t.Fatal(err)
	}
	// A packet that the library writes in parts stays together, whatever
	// messages come meanwhile.
	c.Lock()
	_, _ = c.Write([]byte("p1"))
	later := make(chan *Frame)
	go func() { later <- c.Send(func() {}, []byte("b")) }()
	time.Sleep(time.Millisecond)
	_, _ = c.Write([]byte("p2"))
	c.Unlock()
	sent = append(sent, <-later)
	if got := read(t, broker, len("tucka1a2libraryp1p2b")); got != "tucka1a2libraryp1p2b" {
		t.Errorf("the broker got %q", got)
	}
	for _, f := range sent {
		wait(t, f.Sent(), "a frame that the broker has is not sent")
	}
	first.once(t, "the first frame")
	n.once(t, "the second frame")
}

func TestALargeFrameGoesOutWhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		large := bytes.Repeat([]byte("0123456789abcdef"), 3*turn/16)
		c.Send(func() {}, []byte("<"), large, []byte(">"))
		last := c.Send(func() {}, []byte("!"))
		if got, want := read(t, broker, len(large)+3), "<"+string(large)+">!"; got != want {
			t.Errorf("the broker got %d bytes that differ from the %d sent", len(got), len(want))
		}
		wait(t, last.Sent(), "the last frame is not sent")
	})
}

func TestWithdraw(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		first := newCounter()
		going := c.Send(first.free, []byte("stuck"))
		read(t, broker, 1)
		n := newCounter()
		waits := c.Send(n.free, []byte("never"))
		if !c.Withdraw(waits) {
			t.Error("a frame that had no turn cannot be taken back")
		}
		n.once(t, "a frame that was taken back")
		if c.Withdraw(going) {
			t.Error("a frame that is going out was taken back")
		}
		if first.n.Load() != 0 {
			t.Error("a frame was freed while the connection reads it")
		}
		c.Send(func() {}, []byte("next"))
		if got := read(t, broker, len("tucknext")); got != "tucknext" {
			t.Errorf("the broker got %q, want nothing of the frame that was taken back", got)
		}
		first.once(t, "the first frame")
		if c.Withdraw(going) {
			t.Error("a frame that went out was taken back")
		}
	})
}

func TestEveryFrameIsFreedWhenTheConnectionEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		going := stuck(t, c, broker)
		waits := newCounter()
		f := c.Send(waits.free, []byte("waits"))
		cause := errors.New("cut")
		c.Fail(cause)
		c.Wait()
		going.once(t, "the frame that was going out")
		waits.once(t, "the frame that waited")
		if !c.Withdraw(f) {
			t.Error("a frame that had no turn counts as sent")
		}
		waits.once(t, "the frame that waited")
		late := newCounter()
		if f := c.Send(late.free, []byte("late")); !c.Withdraw(f) {
			t.Error("a frame that came after the end counts as sent")
		}
		late.once(t, "a frame that came after the end")
		if _, err := c.Write([]byte("late")); !errors.Is(err, cause) {
			t.Errorf("Write after the end = %v, want the cause of the end", err)
		}
		if err := c.Flush(t.Context()); !errors.Is(err, cause) {
			t.Errorf("Flush after the end = %v, want the cause of the end", err)
		}
	})
}

func TestTheFirstCauseOfTheEndCounts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, _ := pair(t, anything)
		first := errors.New("first")
		if c.Err() != nil {
			t.Fatalf("Err before the end = %v", c.Err())
		}
		c.Fail(first)
		c.Fail(errors.New("second"))
		_ = c.Close()
		if !errors.Is(c.Err(), first) {
			t.Errorf("Err = %v, want the first cause", c.Err())
		}
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, first) {
			t.Errorf("Read after the end = %v, want the first cause", err)
		}
	})
}

func TestReadTellsWhenTheBrokerLeaves(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		_ = broker.Close()
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) || !errors.Is(err, errLeft) {
			t.Errorf("Read = %v, want that the broker closed the connection", err)
		}
		wait(t, c.Done(), "the connection has not ended")
	})
}

func TestReadChecksWhatTheBrokerSends(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		bad := errors.New("too much")
		var seen strings.Builder
		c, broker := pair(t, func(p []byte) error {
			seen.Write(p)
			if strings.Contains(seen.String(), "!") {
				return bad
			}
			return nil
		})
		go func() { _, _ = io.WriteString(broker, "ok"); _, _ = io.WriteString(broker, "no!") }()
		p := make([]byte, 8)
		if n, err := c.Read(p); err != nil || string(p[:n]) != "ok" {
			t.Errorf("Read = %q, %v", p[:n], err)
		}
		if n, err := c.Read(p); n != 0 || !errors.Is(err, bad) {
			t.Errorf("Read = %q, %v; want nothing of what the check refuses", p[:n], err)
		}
		if !errors.Is(c.Err(), bad) {
			t.Errorf("Err = %v, want what the check says", c.Err())
		}
	})
}

// The library answers the pings of a broker. One that sends them without reading
// the answers must not make the Node hold more and more of them.
func TestWriteIsBounded(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		stuck(t, c, broker)
		pong := make([]byte, 1<<10)
		writes := 0
		for ; writes < 1<<10; writes++ {
			if _, err := c.Write(pong); err != nil {
				if !errors.Is(err, errUnread) {
					t.Errorf("Write = %v", err)
				}
				break
			}
		}
		if most := unread/len(pong) + 1; writes != most {
			t.Errorf("%d writes went through, want %d", writes, most)
		}
		wait(t, c.Done(), "the connection goes on")
	})
}

// A single write of the library may be as long as it likes, such as a CONNECT
// with a long password, and room is there again once the broker has read.
func TestWriteTakesALongPacketAndMakesRoom(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		for range 3 {
			long := strings.Repeat("x", 2*unread)
			if _, err := io.WriteString(c, long); err != nil {
				t.Fatalf("Write = %v", err)
			}
			if got := read(t, broker, len(long)); got != long {
				t.Fatal("the broker got something else")
			}
			if err := c.Flush(t.Context()); err != nil {
				t.Fatalf("Flush = %v", err)
			}
		}
	})
}

func TestFlush(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		stuck(t, c, broker)
		flushed := make(chan error, 1)
		go func() { flushed <- c.Flush(t.Context()) }()
		select {
		case err := <-flushed:
			t.Fatalf("Flush = %v before the broker read all", err)
		case <-time.After(5 * time.Millisecond):
		}
		gone := errors.New("no more patience")
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(gone)
		if err := c.Flush(ctx); !errors.Is(err, gone) {
			t.Errorf("Flush = %v, want the cause of its context", err)
		}
		read(t, broker, len("tuck"))
		if err := <-flushed; err != nil {
			t.Errorf("Flush = %v", err)
		}
	})
}

// outer is a connection over another one, as TLS is, whose own farewell waits
// for the broker.
type outer struct {
	net.Conn
	closing sync.Once
	waits   chan struct{}
}

func (o *outer) NetConn() net.Conn { return o.Conn }

func (o *outer) Close() error {
	o.closing.Do(func() { close(o.waits) })
	buf := make([]byte, 1)
	_, err := o.Read(buf) // Ends with the connection below.
	_ = o.Conn.Close()
	return err
}

func TestFailWaitsForNoFarewell(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ours, theirs := net.Pipe()
		defer func() { _ = theirs.Close() }()
		o := &outer{Conn: ours, waits: make(chan struct{})}
		c := New(&messaging.Connection{}, o, o, anything)
		closed := make(chan struct{})
		go func() { defer close(closed); _ = c.Close() }()
		wait(t, o.waits, "Close says no farewell")
		failed := make(chan struct{})
		go func() { defer close(failed); c.Fail(errors.New("cut")) }()
		wait(t, failed, "Fail waits for the farewell")
		wait(t, closed, "Close goes on after the connection is cut")
		c.Wait()
	})
}

func TestDeliver(t *testing.T) {
	t.Parallel()
	gone := errors.New("the client went away")
	cut := errors.New("cut")
	refused := messaging.Refused(messaging.ReasonNotAllowed, errors.New("no"))
	reset := func(err error) bool {
		var e *messaging.Error
		return errors.As(err, &e) && e.Kind == resilience.KindReset && errors.Is(err, cut)
	}
	is := func(want error) func(error) bool { return func(err error) bool { return errors.Is(err, want) } }
	for _, tc := range []struct {
		name string
		// waits says that the message has no turn, because the broker does not read.
		waits bool
		// confirmed says that the message waits for an answer.
		confirmed bool
		then      func(c *Conn, cancel context.CancelCauseFunc, answer chan error)
		ok        func(err error) bool
		taken     bool
	}{
		{"confirmed", false, true, func(_ *Conn, _ context.CancelCauseFunc, a chan error) { a <- nil }, is(nil), true},
		{"refused", false, true, func(_ *Conn, _ context.CancelCauseFunc, a chan error) { a <- refused }, is(refused), true},
		{"refused before its turn", true, true, func(_ *Conn, _ context.CancelCauseFunc, a chan error) { a <- refused }, is(refused), false},
		{"written", false, false, func(*Conn, context.CancelCauseFunc, chan error) {}, is(nil), true},
		{"the context ends", false, true, func(_ *Conn, cancel context.CancelCauseFunc, _ chan error) { cancel(gone) }, is(gone), true},
		{"the context ends before its turn", true, true, func(_ *Conn, cancel context.CancelCauseFunc, _ chan error) { cancel(gone) }, is(gone), false},
		{"the context ends before it is written", true, false, func(_ *Conn, cancel context.CancelCauseFunc, _ chan error) { cancel(gone) }, is(gone), false},
		{"the connection ends", false, true, func(c *Conn, _ context.CancelCauseFunc, _ chan error) { c.Fail(cut) }, reset, true},
		{"the connection ends before its turn", true, true, func(c *Conn, _ context.CancelCauseFunc, _ chan error) { c.Fail(cut) }, is(ErrUnsent), false},
		{"confirmed before the connection ends", false, true, func(c *Conn, _ context.CancelCauseFunc, a chan error) { a <- nil; c.Fail(cut) }, is(nil), true},
		{"confirmed before the context ends", false, true, func(_ *Conn, cancel context.CancelCauseFunc, a chan error) { a <- nil; cancel(gone) }, is(nil), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c, broker := pair(t, anything)
				if tc.waits {
					stuck(t, c, broker)
				}
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				released := newCounter()
				hold := NewHold(released.free)
				var answer chan error
				if tc.confirmed {
					answer = make(chan error, 1)
				}
				type end struct {
					taken bool
					err   error
				}
				ended := make(chan end, 1)
				go func() {
					taken, err := c.Deliver(ctx, hold, answer, []byte("head "), []byte("value"))
					ended <- end{taken, err}
				}()
				if tc.waits {
					queued(t, c)
				} else if got := read(t, broker, len("head value")); got != "head value" {
					t.Errorf("the broker got %q", got)
				}
				tc.then(c, cancel, answer)
				got := <-ended
				if !tc.ok(got.err) || got.taken != tc.taken {
					t.Errorf("Deliver = %v, %v; want taken %v", got.taken, got.err, tc.taken)
				}
				if errors.Is(got.err, gone) && messaging.Reached(got.err) != tc.taken {
					t.Errorf("Deliver = %v, want an error that says whether the broker may have the message: %v", got.err, tc.taken)
				}
				if released.n.Load() != 0 {
					t.Error("the message was released while its publish goes on")
				}
				hold.Done()
				released.once(t, "the message")
			})
		})
	}
}

// queued waits until a frame waits for its turn.
func queued(t *testing.T, c *Conn) {
	t.Helper()
	for deadline := time.Now().Add(patience); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		n := len(c.queue)
		c.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the message never came to the connection")
		}
	}
}

// A message that the broker reads slowly stays with the connection after its
// publish has ended, and is released as soon as the connection is done with it.
func TestAMessageIsHeldWhileItIsWritten(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, broker := pair(t, anything)
		released := newCounter()
		hold := NewHold(released.free)
		ctx, cancel := context.WithCancelCause(t.Context())
		ended := make(chan error, 1)
		go func() {
			_, err := c.Deliver(ctx, hold, make(chan error), []byte("value"))
			hold.Done()
			ended <- err
		}()
		read(t, broker, 1)
		gone := errors.New("the client went away")
		cancel(gone)
		if err := <-ended; !errors.Is(err, gone) {
			t.Fatalf("Deliver = %v", err)
		}
		if released.n.Load() != 0 {
			t.Error("the message was released while the connection reads it")
		}
		read(t, broker, len("alue"))
		released.once(t, "the message")
	})
}

// faulty is a connection with a fault in its code.
type faulty struct{ net.Conn }

func (faulty) Read([]byte) (int, error)  { goroutinetest.Panic(); return 0, nil }
func (faulty) Write([]byte) (int, error) { goroutinetest.Panic(); return 0, nil }

func TestAFaultOfTheConnectionEndsItAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ours, theirs := net.Pipe()
		defer func() { _ = theirs.Close() }()
		set := &messaging.Connection{}
		panics := messagingtest.Hear(set)
		c := New(set, faulty{ours}, ours, anything)
		n := newCounter()
		f := c.Send(n.free, []byte("x"))
		wait(t, c.Done(), "the connection goes on")
		c.Wait()
		n.once(t, "the frame")
		if c.Withdraw(f) {
			t.Error("a frame that was going out was taken back")
		}
		goroutinetest.CheckError(t, c.Err())
		panics.Once(t, c.Err())
	})
}

// What a broker sends is read and checked on a goroutine of the library, and a
// message is let go of on that of the Conn. No request is there that a panic
// could end, so it would end the Node.
func TestAFaultBesideTheConnectionEndsItAlone(t *testing.T) {
	t.Parallel()
	for name, provoke := range map[string]func(t *testing.T, set *messaging.Connection, ours, broker net.Conn) *Conn{
		"while it is read": func(t *testing.T, set *messaging.Connection, ours, _ net.Conn) *Conn {
			c := New(set, ours, faulty{ours}, anything)
			getsNothing(t, c)
			return c
		},
		"in the check": func(t *testing.T, set *messaging.Connection, ours, broker net.Conn) *Conn {
			c := New(set, ours, ours, func([]byte) error { goroutinetest.Panic(); return nil })
			go func() { _, _ = io.WriteString(broker, "x") }()
			getsNothing(t, c)
			return c
		},
		"in what lets go of a message": func(t *testing.T, set *messaging.Connection, ours, broker net.Conn) *Conn {
			c := New(set, ours, ours, anything)
			c.Send(goroutinetest.Panic, []byte("x"))
			read(t, broker, 1)
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ours, broker := net.Pipe()
				defer func() { _ = broker.Close() }()
				set := &messaging.Connection{}
				panics := messagingtest.Hear(set)
				c := provoke(t, set, ours, broker)
				wait(t, c.Done(), "the connection goes on")
				wait(t, c.wrote, "the writer never returned")
				goroutinetest.CheckError(t, c.Err())
				panics.Once(t, c.Err())
			})
		})
	}
}

// fragile is a connection over another one, as TLS is, with a fault in its Close.
type fragile struct{ net.Conn }

func (f fragile) NetConn() net.Conn { return f.Conn }
func (fragile) Close() error        { goroutinetest.Panic(); return nil }

// The end of a connection may come from what has recovered a panic, which nobody would
// do for another one. So the end lets none out either, and tells of it.
func TestAFaultAtTheEndOfTheConnection(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(c *Conn, cause error) error{
		"Close": func(c *Conn, _ error) error { return c.Close() },
		"Fail":  func(c *Conn, cause error) error { c.Fail(cause); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ours, broker := net.Pipe()
				defer func() { _ = broker.Close() }()
				defer func() { _ = ours.Close() }()
				set := &messaging.Connection{}
				panics := messagingtest.Hear(set)
				c := New(set, fragile{ours}, ours, anything)
				err := end(c, errLeft)
				wait(t, c.Done(), "the connection goes on")
				wait(t, c.wrote, "the writer never returned")
				want := errLeft
				if name == "Close" {
					want = ErrClosed
					goroutinetest.CheckError(t, err)
				}
				if !errors.Is(c.Err(), want) {
					t.Errorf("Err = %v, want %v", c.Err(), want)
				}
				panics.Once(t, err, c.Err())
			})
		})
	}
}

// getsNothing reads as a library does and gets an error alone.
func getsNothing(t *testing.T, c *Conn) {
	t.Helper()
	if n, err := c.Read(make([]byte, 8)); n != 0 || err == nil {
		t.Errorf("Read = %d, %v; want an error alone", n, err)
	}
}

// Each frame that waits is let go of when the connection ends, also after one
// that fails at it.
func TestAFaultLeavesNoFrameBehind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		set := &messaging.Connection{}
		panics := messagingtest.Hear(set)
		c, broker := pairOf(t, set, anything)
		first := stuck(t, c, broker)
		c.Send(goroutinetest.Panic, []byte("x"))
		last := newCounter()
		c.Send(last.free, []byte("y"))
		c.Fail(errLeft)
		first.once(t, "the first frame")
		last.once(t, "the last frame")
		if !errors.Is(c.Err(), errLeft) {
			t.Errorf("Err = %v, want the first cause", c.Err())
		}
		panics.Once(t, c.Err()) // Though the connection had ended for another cause.
	})
}
